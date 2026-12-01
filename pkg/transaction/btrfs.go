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
// implementations (e.g. snapper or tukit). Everything else is shared in btrfsT.
type btrfsBackend interface {
	// createSnapshot creates a new snapshot based on the given baseID and returns its ID and path.
	// A baseID of 0 means this is the very first snapshot.
	createSnapshot(baseID int) (id int, path string, err error)
	// prepareSnapshottedVol prepares the given snapshotted RW volume for the transaction and
	// registers any required merge in trans.Merges.
	prepareSnapshottedVol(baseID int, part *deployment.Partition, rwVol deployment.RWVolume, trans *Transaction) error
	// finalize does the backend specific steps to make the transaction the new default.
	finalize(trans *Transaction) error
	// abort does the backend specific steps to discard the given transaction.
	abort(trans *Transaction) error
	// mergeVolumes configures the backend and runs the three way merge of snapshotted RW volumes.
	mergeVolumes(trans *Transaction) error
	// updateFstab updates an already existing fstab file for the given transaction.
	updateFstab(trans *Transaction) error
	// fstabSnapshottedVol returns the subvolume to use in the fstab entry of the given snapshotted
	// RW volume. It returns false if no entry is required.
	fstabSnapshottedVol(trans *Transaction, rwVol deployment.RWVolume) (string, bool)
	// extraFstabLines returns any additional backend specific fstab entry.
	extraFstabLines() []fstab.Line
	// syncExcludes returns the paths to exclude from the image sync for the given RW volume,
	// on top of the common ones.
	syncExcludes(rwVol deployment.RWVolume, fullSync bool) []string
}

// btrfsT is a transaction implementation (it implements both Interface and UpgradeHelper) for
// btrfs snapshot based transactions. The backend specific logic is delegated to a btrfsBackend.
type btrfsT struct {
	ctx          context.Context
	s            *sys.System
	partitions   deployment.Partitions
	cleanStack   *cleanstack.CleanStack
	snap         *snapper.Snapper
	maxSnapshots int

	defaultID    int
	activeID     int
	rootDir      string
	hwPartitions block.PartitionList

	backend btrfsBackend
}

var _ Interface = (*btrfsT)(nil)
var _ UpgradeHelper = (*btrfsT)(nil)

func newBtrfs(ctx context.Context, s *sys.System) *btrfsT {
	return &btrfsT{
		ctx:          ctx,
		s:            s,
		cleanStack:   cleanstack.NewCleanStack(),
		snap:         snapper.New(s),
		maxSnapshots: maxSnapshots,
	}
}

// checkCancelled returns the given error if not nil, otherwise it returns the context error if any.
func (b *btrfsT) checkCancelled(err error) error {
	if err != nil {
		return err
	}
	return b.ctx.Err()
}

// Init checks initial snapshotter configuration and sets it if needed
func (b *btrfsT) Init(d deployment.Deployment) (uh UpgradeHelper, err error) {
	defer func() { err = b.checkCancelled(err) }()

	for _, disk := range d.Disks {
		b.partitions = append(b.partitions, disk.Partitions...)
	}

	if ok, err := b.isInitiated(d); ok {
		return b, nil
	} else if err != nil {
		return nil, fmt.Errorf("determining snapshots state: %w", err)
	}
	err = b.snap.InitRootVolumes(b.rootDir)
	if err != nil {
		return nil, fmt.Errorf("initializing root snapper volumes: %w", err)
	}
	return b, nil
}

// Start starts a transaction and returns the work in progress transaction object.
func (b *btrfsT) Start() (trans *Transaction, err error) {
	defer func() { err = b.checkCancelled(err) }()

	b.s.Logger().Info("Starting a btrfs snapshotter transaction")

	if len(b.hwPartitions) == 0 {
		return nil, fmt.Errorf("uninitialized snapshotter")
	}

	b.s.Logger().Info("Creating new snapshot")
	trans, err = b.createNewSnapshot(b.defaultID)
	if err != nil {
		return nil, fmt.Errorf("creating new snapshot: %w", err)
	}

	b.s.Logger().Info("Setting RW subvolumes")
	err = b.preparePartitions(b.defaultID, trans)
	if err != nil {
		err = fmt.Errorf("preparing partitions: %w", err)
		return trans, b.Rollback(trans, err)
	}

	return trans, nil
}

// Commit closes the current transaction
func (b *btrfsT) Commit(trans *Transaction, cleanup func() error) (err error) {
	defer func() { err = b.checkCancelled(err) }()

	if trans.status != started {
		return fmt.Errorf("transaction '%d' is not started", trans.ID)
	}
	b.s.Logger().Info("Committing transaction")

	err = b.backend.finalize(trans)
	if err != nil {
		return err
	}

	// Default snapshot is already set, hence from now on the transaction can't be rolledback
	// anymore.
	trans.status = committed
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

// Rollback closes the given in progress transaction by deleting the
// associated resources. This is a cleanup method in case occurs during a transaction.
func (b *btrfsT) Rollback(trans *Transaction, e error) (err error) {
	if trans.status == committed {
		b.s.Logger().Warn("cannot rollback a committed transaction")
		return e
	}
	b.s.Logger().Error("Closing transaction due to a failure: %v", e)
	err = b.cleanStack.Cleanup(e)
	err = errors.Join(err, b.backend.abort(trans))
	trans.status = failed
	return err
}

// GetActiveSnapshotIDs returns the IDs of the existing snapshots.
func (b *btrfsT) GetActiveSnapshotIDs() ([]int, error) {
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

// SyncImageContent syncs the given image tree to given transaction. For the first transaction all content
// is synced regardless if some paths are under a persistent path or not. On upgrades it only syncs the immutable
// content and snapshotted paths.
func (b *btrfsT) SyncImageContent(imgSrc *deployment.ImageSource, trans *Transaction, opts ...unpack.Opt) (err error) {
	defer func() { err = b.checkCancelled(err) }()
	if trans.status != started {
		return fmt.Errorf("given transaction '%d' is not started", trans.ID)
	}
	var unpacker unpack.Interface

	b.s.Logger().Info("Unpacking image source: %s", imgSrc.String())
	unpacker, err = unpack.NewUnpacker(b.s, imgSrc, opts...)
	if err != nil {
		return fmt.Errorf("initializing unpacker: %w", err)
	}
	// The very first transaction requires full synchronization (e.g. /var, /etc, etc.).
	// Its ID is 1.
	digest, err := unpacker.SynchedUnpack(b.ctx, trans.Path, b.syncSnapshotExcludes(trans.ID == 1), b.syncSnapshotDeleteExcludes())
	if err != nil {
		return fmt.Errorf("unpacking image to '%s': %w", trans.Path, err)
	}
	imgSrc.SetDigest(digest)

	return nil
}

// Merge performs a three way merge of snapshotted customizable paths
func (b *btrfsT) Merge(trans *Transaction) (err error) {
	defer func() { err = b.checkCancelled(err) }()
	if trans.status != started {
		return fmt.Errorf("transaction '%d' is not started", trans.ID)
	}
	return b.backend.mergeVolumes(trans)
}

// UpdateFstab creates the fstab file or updates it if it already exists.
func (b *btrfsT) UpdateFstab(trans *Transaction) (err error) {
	defer func() { err = b.checkCancelled(err) }()
	if trans.status != started {
		return fmt.Errorf("transaction '%d' is not started", trans.ID)
	}

	b.s.Logger().Info("Updating fstab")
	if ok, _ := vfs.Exists(b.s.FS(), filepath.Join(trans.Path, fstab.File)); ok {
		return b.backend.updateFstab(trans)
	}

	err = b.createFstab(trans)
	if err != nil {
		return fmt.Errorf("creating fstab: %w", err)
	}
	return nil
}

// Lock sets the main transaction snapshot to readonly mode
func (b *btrfsT) Lock(trans *Transaction) (err error) {
	defer func() { err = b.checkCancelled(err) }()
	if trans.status != started {
		return fmt.Errorf("transaction '%d' is not started", trans.ID)
	}

	b.s.Logger().Info("Setting new snapshot as read-only")
	err = b.snap.SetPermissions(trans.Path, trans.ID, false)
	if err != nil {
		return fmt.Errorf("configuring new snapshot as read-only: %w", err)
	}
	return nil
}

// GenerateKernelCmdline generates the kernel cmdline needed to boot into the snapshot generated by the passed in transaction.
func (b *btrfsT) GenerateKernelCmdline(trans *Transaction) string {
	return fmt.Sprintf("rootfstype=btrfs rootflags=subvol=@/.snapshots/%d/snapshot", trans.ID)
}

// isInitiatied checks if the current instance is already initiated.
func (b *btrfsT) isInitiated(d deployment.Deployment) (bool, error) {
	if b.defaultID > 0 {
		return true, nil
	}
	err := b.probe(d)
	if err != nil {
		return false, err
	}
	return b.defaultID > 0, nil
}

// probe analyses the current host and finds the current system partition and
// the root of the current snapshot.
func (b *btrfsT) probe(d deployment.Deployment) (err error) {
	blockDev := lsblk.NewLsDevice(b.s)
	b.hwPartitions, err = blockDev.GetAllPartitions()
	if err != nil {
		return fmt.Errorf("probing host partitions: %w", err)
	}

	sysPart := d.GetSystemPartition()
	if sysPart == nil {
		return fmt.Errorf("no system partition defined in deployment")
	}

	part := b.hwPartitions.GetByUUIDNameOrLabel(sysPart.UUID, sysPart.Role.String(), sysPart.Label)
	if part == nil {
		return fmt.Errorf("system partition not found: %+v", sysPart)
	}

	mountPoints, err := b.s.Mounter().GetMountPoints(part.Path)
	if err != nil {
		return fmt.Errorf("getting mount points: %w", err)
	} else if len(mountPoints) == 0 {
		return fmt.Errorf("no mountpoints found for device '%s'", part.Path)
	}

	r := regexp.MustCompile(fmt.Sprintf(`%s/.snapshots/\d+/snapshot$`, btrfs.TopSubVol))
	for _, mnt := range mountPoints {
		for _, opt := range mnt.Opts {
			if r.Match([]byte(opt)) {
				b.rootDir = mnt.Path
			}
		}
	}

	if b.rootDir != "" {
		snaps, err := b.snap.ListSnapshots(b.rootDir, "root")
		if err != nil {
			return fmt.Errorf("listing snapshots: %w", err)
		}
		b.defaultID = snaps.GetDefault()
		b.activeID = snaps.GetActive()
	} else {
		// Assume a freshly formatted partition
		// setting root over top level volume
		b.rootDir = filepath.Join(mountPoints[0].Path, btrfs.TopSubVol)
	}

	return nil
}

// createNewSnapshot creates a new snapshot based on the given baseID. In case basedID == 0, this method
// assumes it will be creating the first snapshot.
func (b *btrfsT) createNewSnapshot(baseID int) (*Transaction, error) {
	id, path, err := b.backend.createSnapshot(baseID)
	if err != nil {
		return nil, err
	}
	return &Transaction{
		ID:     id,
		Path:   path,
		Merges: map[string]*Merge{},
		status: started,
	}, nil
}

// mountPartition mounts the given partition to the given mount point. In addition it also
// sets the umount cleanup task.
func (b *btrfsT) mountPartition(part *deployment.Partition, mountPoint string) error {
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
func (b *btrfsT) mountVol(part *deployment.Partition, volumePath, mountPoint string) error {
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
// expected locations of the new snapshot for the given in progress transaction.
func (b *btrfsT) preparePartitions(baseID int, trans *Transaction) error {
	for _, part := range b.partitions {
		if part.Role != deployment.System && part.MountPoint != "" {
			err := b.mountPartition(part, filepath.Join(trans.Path, part.MountPoint))
			if err != nil {
				return err
			}
		}
		for _, rwVol := range part.RWVolumes {
			volumePath := filepath.Join(trans.Path, rwVol.Path)
			err := vfs.MkdirAll(b.s.FS(), filepath.Dir(volumePath), vfs.DirPerm)
			if err != nil {
				return fmt.Errorf("creating subvolume path for '%s': %w", rwVol.Path, err)
			}
			if rwVol.Snapshotted {
				err = b.backend.prepareSnapshottedVol(baseID, part, rwVol, trans)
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
func (b *btrfsT) syncSnapshotExcludes(fullSync bool) []string {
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
func (b *btrfsT) syncSnapshotDeleteExcludes() []string {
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
func (b *btrfsT) configureSnapperRoot(trans *Transaction) error {
	err := b.snap.ConfigureRoot(trans.Path, b.maxSnapshots)
	if err != nil {
		return fmt.Errorf("setting root configuration: %w", err)
	}

	src := filepath.Join(trans.Path, "../../")
	target := filepath.Join(trans.Path, snapper.SnapshotsPath)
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
func (b *btrfsT) createFstab(trans *Transaction) error {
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
				subVol, ok = b.backend.fstabSnapshottedVol(trans, rwVol)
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

	return fstab.Write(b.s, filepath.Join(trans.Path, fstab.File), fstabLines)
}
