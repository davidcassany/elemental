/*
Copyright © 2025-2026 SUSE LLC
SPDX-License-Identifier: Apache-2.0

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package transaction

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"

	"github.com/suse/elemental/v3/pkg/block"
	"github.com/suse/elemental/v3/pkg/block/lsblk"
	"github.com/suse/elemental/v3/pkg/btrfs"
	"github.com/suse/elemental/v3/pkg/cleanstack"
	"github.com/suse/elemental/v3/pkg/deployment"
	"github.com/suse/elemental/v3/pkg/fstab"
	"github.com/suse/elemental/v3/pkg/snapper"
	"github.com/suse/elemental/v3/pkg/sys"
	"github.com/suse/elemental/v3/pkg/sys/vfs"
	"github.com/suse/elemental/v3/pkg/unpack"
)

// btrfsBackend holds the parts of a btrfs snapshot based transaction that differ between
// implementations (e.g. snapper or tukit). Everything else is shared in btrfsTrans. A backend
// is created per transaction and operates on the state of the transaction it belongs to.
type btrfsBackend interface {
	// createSnapshot creates a new snapshot based on the given baseID and returns its ID and path.
	// A baseID of 0 means this is the very first snapshot.
	createSnapshot(baseID int) (id int, path string, err error)
	// prepareSnapshottedVol prepares the given snapshotted RW volume for the transaction and
	// registers any required merge.
	prepareSnapshottedVol(baseID int, part *deployment.Partition, rwVol deployment.RWVolume) error
	// finalize does the backend specific steps to make the transaction the new default.
	finalize() error
	// abort does the backend specific steps to discard the transaction.
	abort() error
	// mergeVolumes configures the backend and runs the three way merge of snapshotted RW volumes.
	mergeVolumes() error
	// updateFstab updates an already existing fstab file.
	updateFstab() error
	// fstabSnapshottedVol returns the subvolume to use in the fstab entry of the given snapshotted
	// RW volume. It returns false if no entry is required.
	fstabSnapshottedVol(rwVol deployment.RWVolume) (string, bool)
	// extraFstabLines returns any additional backend specific fstab entry.
	extraFstabLines() []fstab.Line
	// syncExcludes returns the paths to exclude from the image sync for the given RW volume,
	// on top of the common ones.
	syncExcludes(rwVol deployment.RWVolume, fullSync bool) []string
}

// btrfsEnv is the configuration and the probed state of the host, shared by the transactioner
// and all the transactions it starts.
type btrfsEnv struct {
	ctx          context.Context
	s            *sys.System
	snap         *snapper.Snapper
	maxSnapshots int

	partitions   deployment.Partitions
	hwPartitions block.PartitionList
	rootDir      string
	defaultID    int
	activeID     int
}

// checkCancelled returns the given error if not nil, otherwise it returns the context error if any.
func (e *btrfsEnv) checkCancelled(err error) error {
	if err != nil {
		return err
	}
	return e.ctx.Err()
}

// probe analyses the current host and finds the current system partition and
// the root of the current snapshot.
func (e *btrfsEnv) probe(d deployment.Deployment) (err error) {
	e.rootDir, e.defaultID, e.activeID = "", 0, 0
	blockDev := lsblk.NewLsDevice(e.s)
	e.hwPartitions, err = blockDev.GetAllPartitions()
	if err != nil {
		return fmt.Errorf("probing host partitions: %w", err)
	}

	sysPart := d.GetSystemPartition()
	if sysPart == nil {
		return fmt.Errorf("no system partition defined in deployment")
	}

	part := e.hwPartitions.GetByUUIDNameOrLabel(sysPart.UUID, sysPart.Role.String(), sysPart.Label)
	if part == nil {
		return fmt.Errorf("system partition not found: %+v", sysPart)
	}

	mountPoints, err := e.s.Mounter().GetMountPoints(part.Path)
	if err != nil {
		return fmt.Errorf("getting mount points: %w", err)
	} else if len(mountPoints) == 0 {
		return fmt.Errorf("no mountpoints found for device '%s'", part.Path)
	}

	r := regexp.MustCompile(fmt.Sprintf(`%s/.snapshots/\d+/snapshot$`, btrfs.TopSubVol))
	for _, mnt := range mountPoints {
		for _, opt := range mnt.Opts {
			if r.Match([]byte(opt)) {
				e.rootDir = mnt.Path
			}
		}
	}

	if e.rootDir != "" {
		snaps, err := e.snap.ListSnapshots(e.rootDir, "root")
		if err != nil {
			return fmt.Errorf("listing snapshots: %w", err)
		}
		e.defaultID = snaps.GetDefault()
		e.activeID = snaps.GetActive()
	} else {
		// Assume a freshly formatted partition
		// setting root over top level volume
		e.rootDir = filepath.Join(mountPoints[0].Path, btrfs.TopSubVol)
	}

	return nil
}

// btrfsT is a Transactioner for btrfs snapshot based transactions. The backend specific
// logic is delegated to a btrfsBackend, which is created for each started transaction.
type btrfsT struct {
	*btrfsEnv
	newBackend func(*btrfsTrans) btrfsBackend
}

var _ Transactioner = (*btrfsT)(nil)

func newBtrfs(ctx context.Context, s *sys.System, newBackend func(*btrfsTrans) btrfsBackend) *btrfsT {
	return &btrfsT{
		btrfsEnv: &btrfsEnv{
			ctx:          ctx,
			s:            s,
			snap:         snapper.New(s),
			maxSnapshots: maxSnapshots,
		},
		newBackend: newBackend,
	}
}

// init probes the host and initializes the root volumes if this is a fresh install.
func (b *btrfsT) init(d deployment.Deployment) error {
	b.partitions = nil
	for _, disk := range d.Disks {
		b.partitions = append(b.partitions, disk.Partitions...)
	}

	err := b.probe(d)
	if err != nil {
		return fmt.Errorf("determining snapshots state: %w", err)
	}
	if b.defaultID > 0 {
		return nil
	}
	err = b.snap.InitRootVolumes(b.rootDir)
	if err != nil {
		return fmt.Errorf("initializing root snapper volumes: %w", err)
	}
	return nil
}

// Start probes the host, opens a new transaction and returns the work in progress transaction object.
func (b *btrfsT) Start(d deployment.Deployment) (trans Transaction, err error) {
	defer func() { err = b.checkCancelled(err) }()

	b.s.Logger().Info("Starting a btrfs snapshotter transaction")

	err = b.init(d)
	if err != nil {
		return nil, err
	}

	if len(b.hwPartitions) == 0 {
		return nil, fmt.Errorf("uninitialized snapshotter")
	}

	tr := &btrfsTrans{
		btrfsEnv:   b.btrfsEnv,
		merges:     map[string]*Merge{},
		cleanStack: cleanstack.NewCleanStack(),
		status:     started,
	}
	tr.backend = b.newBackend(tr)

	b.s.Logger().Info("Creating new snapshot")
	tr.id, tr.path, err = tr.backend.createSnapshot(b.defaultID)
	if err != nil {
		return nil, fmt.Errorf("creating new snapshot: %w", err)
	}

	b.s.Logger().Info("Setting RW subvolumes")
	err = tr.preparePartitions(b.defaultID)
	if err != nil {
		err = fmt.Errorf("preparing partitions: %w", err)
		return tr, tr.Rollback(err)
	}

	return tr, nil
}

// btrfsTrans is a Transaction implementation for btrfs snapshot based transactions.
type btrfsTrans struct {
	*btrfsEnv
	id         int
	path       string
	merges     map[string]*Merge
	status     transactionState
	cleanStack *cleanstack.CleanStack
	backend    btrfsBackend
}

var _ Transaction = (*btrfsTrans)(nil)

func (b *btrfsTrans) ID() int {
	return b.id
}

func (b *btrfsTrans) Path() string {
	return b.path
}

// Commit closes the current transaction
func (b *btrfsTrans) Commit(cleanup func() error) (err error) {
	defer func() { err = b.checkCancelled(err) }()

	if b.status != started {
		return fmt.Errorf("transaction '%d' is not started", b.id)
	}
	b.s.Logger().Info("Committing transaction")

	err = b.backend.finalize()
	if err != nil {
		return err
	}

	// Default snapshot is already set, hence from now on the transaction can't be rolledback
	// anymore.
	b.status = committed
	if cleanup != nil {
		b.cleanStack.Push(cleanup)
	}
	b.cleanStack.Push(func() error { return b.snap.Cleanup(b.rootDir, b.maxSnapshots) })

	err = b.cleanStack.Cleanup(err)
	if err != nil {
		b.s.Logger().Error("transaction cleanup procedure failed after committing")
	}
	b.s.Logger().Info("Transaction closed")

	return err
}

// Rollback closes the transaction by deleting the associated resources. This is a cleanup
// method in case a failure occurs during a transaction.
func (b *btrfsTrans) Rollback(e error) (err error) {
	if b.status == committed {
		b.s.Logger().Warn("cannot rollback a committed transaction")
		return e
	}
	b.s.Logger().Error("Closing transaction due to a failure: %v", e)
	err = b.cleanStack.Cleanup(e)
	err = errors.Join(err, b.backend.abort())
	b.status = failed
	return err
}

// ActiveSnapshotIDs returns the IDs of the existing snapshots.
func (b *btrfsTrans) ActiveSnapshotIDs() ([]int, error) {
	snaps, err := b.snap.ListSnapshots(b.rootDir, "root")
	if err != nil {
		return nil, fmt.Errorf("listing snapshots: %w", err)
	}

	snapIDs := make([]int, len(snaps))

	for i := range snaps {
		snapIDs[i] = snaps[i].Number
	}

	return snapIDs, nil
}

// SyncImageContent syncs the given image tree to the transaction. For the first transaction all content
// is synced regardless if some paths are under a persistent path or not. On upgrades it only syncs the immutable
// content and snapshotted paths.
func (b *btrfsTrans) SyncImageContent(imgSrc *deployment.ImageSource, opts ...unpack.Opt) (err error) {
	defer func() { err = b.checkCancelled(err) }()
	if b.status != started {
		return fmt.Errorf("given transaction '%d' is not started", b.id)
	}
	var unpacker unpack.Interface

	b.s.Logger().Info("Unpacking image source: %s", imgSrc.String())
	unpacker, err = unpack.NewUnpacker(b.s, imgSrc, opts...)
	if err != nil {
		return fmt.Errorf("initializing unpacker: %w", err)
	}
	// The very first transaction requires full synchronization (e.g. /var, /etc, etc.).
	// Its ID is 1.
	digest, err := unpacker.SynchedUnpack(b.ctx, b.path, b.syncSnapshotExcludes(b.id == 1), b.syncSnapshotDeleteExcludes())
	if err != nil {
		return fmt.Errorf("unpacking image to '%s': %w", b.path, err)
	}
	imgSrc.SetDigest(digest)

	return nil
}

// Merge performs a three way merge of snapshotted customizable paths
func (b *btrfsTrans) Merge() (err error) {
	defer func() { err = b.checkCancelled(err) }()
	if b.status != started {
		return fmt.Errorf("transaction '%d' is not started", b.id)
	}
	return b.backend.mergeVolumes()
}

// UpdateFstab creates the fstab file or updates it if it already exists.
func (b *btrfsTrans) UpdateFstab() (err error) {
	defer func() { err = b.checkCancelled(err) }()
	if b.status != started {
		return fmt.Errorf("transaction '%d' is not started", b.id)
	}

	b.s.Logger().Info("Updating fstab")
	if ok, _ := vfs.Exists(b.s.FS(), filepath.Join(b.path, fstab.File)); ok {
		return b.backend.updateFstab()
	}

	err = b.createFstab()
	if err != nil {
		return fmt.Errorf("creating fstab: %w", err)
	}
	return nil
}

// Lock sets the transaction snapshot to readonly mode
func (b *btrfsTrans) Lock() (err error) {
	defer func() { err = b.checkCancelled(err) }()
	if b.status != started {
		return fmt.Errorf("transaction '%d' is not started", b.id)
	}

	b.s.Logger().Info("Setting new snapshot as read-only")
	err = b.snap.SetPermissions(b.path, b.id, false)
	if err != nil {
		return fmt.Errorf("configuring new snapshot as read-only: %w", err)
	}
	return nil
}

// KernelCmdline generates the kernel cmdline needed to boot into the transaction snapshot.
func (b *btrfsTrans) KernelCmdline() string {
	return fmt.Sprintf("rootfstype=btrfs rootflags=subvol=@/.snapshots/%d/snapshot", b.id)
}

// mountPartition mounts the given partition to the given mount point. In addition it also
// sets the umount cleanup task.
func (b *btrfsTrans) mountPartition(part *deployment.Partition, mountPoint string) error {
	err := vfs.MkdirAll(b.s.FS(), mountPoint, vfs.DirPerm)
	if err != nil {
		return fmt.Errorf("creating partition mountpoint path '%s': %w", mountPoint, err)
	}
	bPart := b.hwPartitions.GetByUUID(part.UUID)
	if bPart == nil {
		return fmt.Errorf("partition '%s' not found", part.UUID)
	}
	err = b.s.Mounter().Mount(bPart.Path, mountPoint, "", []string{"rw"})
	if err != nil {
		return fmt.Errorf("mounting partition at '%s': %w", mountPoint, err)
	}
	b.cleanStack.Push(func() error { return b.s.Mounter().Unmount(mountPoint) })
	return nil
}

// mountVol mounts the given volume from the given partition. In addition it also sets
// the umount cleanup task.
func (b *btrfsTrans) mountVol(part *deployment.Partition, volumePath, mountPoint string) error {
	bPart := b.hwPartitions.GetByUUID(part.UUID)
	if bPart == nil {
		return fmt.Errorf("partition '%s' not found", part.UUID)
	}
	err := vfs.MkdirAll(b.s.FS(), mountPoint, vfs.DirPerm)
	if err != nil {
		return fmt.Errorf("creating mountpoint at '%s': %w", mountPoint, err)
	}
	err = b.s.Mounter().Mount(
		bPart.Path, mountPoint, "",
		[]string{"rw", fmt.Sprintf("subvol=%s", filepath.Join(btrfs.TopSubVol, volumePath))},
	)
	if err != nil {
		return fmt.Errorf("mounting rw volume at '%s': %w", mountPoint, err)
	}
	b.cleanStack.Push(func() error { return b.s.Mounter().Unmount(mountPoint) })
	return nil
}

// preparePartitions essentially prepares all the volumes and partitions to be mounted at the
// expected locations of the new snapshot for the in progress transaction.
func (b *btrfsTrans) preparePartitions(baseID int) error {
	for _, part := range b.partitions {
		if part.Role != deployment.System && part.MountPoint != "" {
			err := b.mountPartition(part, filepath.Join(b.path, part.MountPoint))
			if err != nil {
				return err
			}
		}
		for _, rwVol := range part.RWVolumes {
			volumePath := filepath.Join(b.path, rwVol.Path)
			err := vfs.MkdirAll(b.s.FS(), filepath.Dir(volumePath), vfs.DirPerm)
			if err != nil {
				return fmt.Errorf("creating subvolume path for '%s': %w", rwVol.Path, err)
			}
			if rwVol.Snapshotted {
				err = b.backend.prepareSnapshottedVol(baseID, part, rwVol)
				if err != nil {
					return err
				}
				continue
			}
			err = b.mountVol(part, rwVol.Path, volumePath)
			if err != nil {
				return fmt.Errorf("mounting partition '%s': %w", part.UUID, err)
			}
		}
	}
	return nil
}

// syncSnapshotExcludes sets the excluded directories for the image source sync.
// non snapshotted rw volumes are excluded on upgrades, but included for the very first
// snapshots at installation time.
func (b *btrfsTrans) syncSnapshotExcludes(fullSync bool) []string {
	excludes := []string{filepath.Join("/", snapper.SnapshotsPath)}
	for _, part := range b.partitions {
		if !fullSync && part.Role != deployment.System && part.MountPoint != "" {
			excludes = append(excludes, part.MountPoint)
		}
		for _, rwVol := range part.RWVolumes {
			excludes = append(excludes, b.backend.syncExcludes(rwVol, fullSync)...)
		}
	}
	return excludes
}

// syncSnapshotDeleteExcludes sets the protected paths at sync destination. RW volume
// paths can't be deleted as part of sync, as they are likely to be mountpoints.
func (b *btrfsTrans) syncSnapshotDeleteExcludes() []string {
	excludes := []string{filepath.Join("/", snapper.SnapshotsPath)}
	for _, part := range b.partitions {
		if part.Role != deployment.System && part.MountPoint != "" {
			excludes = append(excludes, part.MountPoint)
		}
		for _, rwVol := range part.RWVolumes {
			excludes = append(excludes, rwVol.Path)
		}
	}
	return excludes
}

// configureSnapperRoot sets the snapper configuration for root and bind mounts the snapshots
// volume inside the transaction.
func (b *btrfsTrans) configureSnapperRoot() error {
	err := b.snap.ConfigureRoot(b.path, b.maxSnapshots)
	if err != nil {
		return fmt.Errorf("setting root configuration: %w", err)
	}

	src := filepath.Join(b.path, "../../")
	target := filepath.Join(b.path, snapper.SnapshotsPath)
	err = vfs.MkdirAll(b.s.FS(), target, vfs.DirPerm)
	if err != nil {
		return fmt.Errorf("creating snapshots dir: %w", err)
	}

	err = b.s.Mounter().Mount(src, target, "", []string{"bind"})
	if err != nil {
		return fmt.Errorf("mounting snapshots volume: %w", err)
	}

	b.cleanStack.Push(func() error { return b.s.Mounter().Unmount(target) })
	return nil
}

// createFstab creates the fstab file with the given transaction data
func (b *btrfsTrans) createFstab() error {
	var fstabLines []fstab.Line
	for _, part := range b.partitions {
		if part.Hidden {
			continue
		}
		if part.MountPoint != "" {
			var line fstab.Line

			opts := part.MountOpts
			if part.Role == deployment.System {
				line.FsckOrder = 1
			} else {
				line.FsckOrder = 2
			}
			if len(opts) == 0 {
				opts = []string{"defaults"}
			}
			line.Device = fmt.Sprintf("PARTUUID=%s", part.UUID)
			line.MountPoint = part.MountPoint
			line.Options = opts
			line.FileSystem = part.FileSystem.String()
			fstabLines = append(fstabLines, line)
		}
		for _, rwVol := range part.RWVolumes {
			var subVol string
			var line fstab.Line

			if rwVol.Snapshotted {
				var ok bool
				subVol, ok = b.backend.fstabSnapshottedVol(rwVol)
				if !ok {
					continue
				}
			} else {
				subVol = filepath.Join(btrfs.TopSubVol, rwVol.Path)
			}
			opts := rwVol.MountOpts
			opts = append(opts, fmt.Sprintf("subvol=%s", subVol))
			line.Device = fmt.Sprintf("PARTUUID=%s", part.UUID)
			line.MountPoint = rwVol.Path
			line.Options = opts
			line.FileSystem = part.FileSystem.String()
			fstabLines = append(fstabLines, line)
		}
		if part.Role == deployment.System {
			var line fstab.Line
			subVol := filepath.Join(btrfs.TopSubVol, snapper.SnapshotsPath)
			line.Device = fmt.Sprintf("PARTUUID=%s", part.UUID)
			line.MountPoint = filepath.Join("/", snapper.SnapshotsPath)
			line.Options = []string{fmt.Sprintf("subvol=%s", subVol)}
			line.FileSystem = part.FileSystem.String()
			fstabLines = append(fstabLines, line)
		}
	}
	fstabLines = append(fstabLines, b.backend.extraFstabLines()...)

	return fstab.Write(b.s, filepath.Join(b.path, fstab.File), fstabLines)
}
