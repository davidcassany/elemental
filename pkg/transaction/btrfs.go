/*
Copyright © 2022-2026 SUSE LLC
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
	"strconv"

	"github.com/suse/elemental/v3/pkg/block"
	"github.com/suse/elemental/v3/pkg/block/lsblk"
	"github.com/suse/elemental/v3/pkg/btrfs"
	"github.com/suse/elemental/v3/pkg/cleanstack"
	"github.com/suse/elemental/v3/pkg/deployment"
	"github.com/suse/elemental/v3/pkg/flock"
	"github.com/suse/elemental/v3/pkg/snapper"
	"github.com/suse/elemental/v3/pkg/sys"
	"github.com/suse/elemental/v3/pkg/sys/vfs"
)

const (
	snapshotPathTmpl = ".snapshots/%d/snapshot"
	updateProgress   = "update-in-progress"
	maxSnapshots     = 8
)

// btrfsContext is the configuration and the probed state of the host, shared by the transactioner
// and all the transactions it starts.
type btrfsContext struct {
	ctx          context.Context
	s            *sys.System
	snap         *snapper.Snapper
	backend      btrfsBackend
	maxSnapshots int

	lock         *flock.FLock
	partitions   deployment.Partitions
	hwPartitions block.PartitionList
	rootDir      string
	defaultID    int
	activeID     int
}

// checkCancelled returns the given error if not nil, otherwise it returns the context error if any.
func (bc *btrfsContext) checkCancelled(err error) error {
	if err != nil {
		return err
	}
	return bc.ctx.Err()
}

// btrfsBackend implements the operations of a btrfs transaction that depend on the tool
// managing the root snapshots, the rest of the transaction logic is shared.
type btrfsBackend interface {
	// open creates the snapshot a transaction starts with, based on the given snapshot.
	open(baseID int, desc string) (int, error)
	// commit makes the snapshot of the given transaction the new default one.
	commit(id int, path string) error
	// abort deletes the snapshot of the given transaction.
	abort(id int, path string) error
}

func newBtrfsContext(ctx context.Context, s *sys.System) *btrfsContext {
	return &btrfsContext{
		ctx:          ctx,
		s:            s,
		snap:         snapper.New(s),
		maxSnapshots: maxSnapshots,
	}
}

// btrfsT is a Transactioner for btrfs snapshot based transactions. The backend specific
// logic is delegated to a btrfsBackend.
type btrfsT struct {
	*btrfsContext
}

var _ Transactioner = (*btrfsT)(nil)

// Start starts a transaction for this snapper instance and returns the work in progress transaction object.
func (b *btrfsT) Start(d *deployment.Deployment) (trans Transaction, err error) {
	defer func() { err = b.checkCancelled(err) }()

	b.s.Logger().Info("Starting a btrfs transaction")

	b.lock, err = flock.AcquireMarker(flock.WithSystem(b.s))
	if err != nil {
		return nil, fmt.Errorf("getting transaction lock: %w", err)
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, b.lock.Release())
		}
	}()

	err = b.init(d)
	if err != nil {
		return nil, err
	}

	tr := &btrfsTrans{
		btrfsContext: b.btrfsContext,
		merges:       map[string]*Merge{},
		cleanStack:   cleanstack.NewCleanStack(),
		status:       started,
	}
	tr.cleanStack.Push(func() error { return b.lock.Release() })

	b.s.Logger().Info("Creating new snapshot")
	tr.id, tr.path, err = b.createSnapshot(b.defaultID)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("creating new snapshot: %w", err), tr.cleanStack.Cleanup(nil))
	}

	b.s.Logger().Info("Setting RW subvolumes")
	err = tr.preparePartitions(b.defaultID)
	if err != nil {
		err = fmt.Errorf("preparing partitions: %w", err)
		return trans, tr.Rollback(err)
	}

	return tr, nil
}

// init checks initial snapshotter configuration and sets it if needed
func (b *btrfsT) init(d *deployment.Deployment) (err error) {
	for _, disk := range d.Disks {
		b.partitions = append(b.partitions, disk.Partitions...)
	}

	if ok, err := b.isInitiated(d); ok {
		return nil
	} else if err != nil {
		return fmt.Errorf("determining snapshots state: %w", err)
	}
	err = b.snap.InitRootVolumes(b.rootDir)
	if err != nil {
		return fmt.Errorf("initializing root snapper volumes: %w", err)
	}
	return nil
}

// isInitiatied checks if the current btrfsT instance is already initiated.
// Does nothing if it is already initiated or initiates it if it is not.
func (b *btrfsT) isInitiated(d *deployment.Deployment) (bool, error) {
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
func (bc *btrfsContext) probe(d *deployment.Deployment) (err error) {
	bc.rootDir, bc.defaultID, bc.activeID = "", 0, 0
	blockDev := lsblk.NewLsDevice(bc.s)
	bc.hwPartitions, err = blockDev.GetAllPartitions()
	if err != nil {
		return fmt.Errorf("probing host partitions: %w", err)
	}

	sysPart := d.GetSystemPartition()
	if sysPart == nil {
		return fmt.Errorf("no system partition defined in deployment")
	}

	part := bc.hwPartitions.GetByUUIDNameOrLabel(sysPart.UUID, sysPart.Role.String(), sysPart.Label)
	if part == nil {
		return fmt.Errorf("system partition not found: %+v", sysPart)
	}

	mountPoints, err := bc.s.Mounter().GetMountPoints(part.Path)
	if err != nil {
		return fmt.Errorf("getting mount points: %w", err)
	} else if len(mountPoints) == 0 {
		return fmt.Errorf("no mountpoints found for device '%s'", part.Path)
	}

	r := regexp.MustCompile(fmt.Sprintf(`%s/.snapshots/\d+/snapshot$`, btrfs.TopSubVol))
	for _, mnt := range mountPoints {
		for _, opt := range mnt.Opts {
			if r.Match([]byte(opt)) {
				bc.rootDir = mnt.Path
			}
		}
	}

	if bc.rootDir != "" {
		snaps, err := bc.snap.ListSnapshots(bc.rootDir, "root")
		if err != nil {
			return fmt.Errorf("listing snapshots: %w", err)
		}
		bc.defaultID = snaps.GetDefault()
		bc.activeID = snaps.GetActive()
	} else {
		// Assume a freshly formatted partition
		// setting root over top level volume
		bc.rootDir = filepath.Join(mountPoints[0].Path, btrfs.TopSubVol)
	}

	return nil
}

// btrfsTrans is a Transaction implementation for btrfs snapshot based transactions.
type btrfsTrans struct {
	*btrfsContext
	id         int
	path       string
	merges     map[string]*Merge
	status     transactionState
	cleanStack *cleanstack.CleanStack
}

var _ Transaction = (*btrfsTrans)(nil)

func (b *btrfsTrans) ID() int {
	return b.id
}

func (b *btrfsTrans) Path() string {
	return b.path
}

// Lock sets the main transaction snapshot to readonly mode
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

func (b *btrfsTrans) GetActiveSnapshotIDs() ([]int, error) {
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

// GenerateKernelCmdline generates the kernel cmdline needed to boot into the snapshot generated by the current transaction
func (b *btrfsTrans) GenerateKernelCmdline() string {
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

// mountPartitionToTempDir mounts the given partition to a temporary directory. In addition
// it also sets the umount cleanup task and the temporary directory removal task.
func (b *btrfsTrans) mountPartitionToTempDir(part *deployment.Partition) (string, error) {
	mountPoint, err := vfs.TempDir(b.s.FS(), "", "elemental_"+part.Role.String())
	if err != nil {
		return "", fmt.Errorf("creating a temporary directory: %w", err)
	}
	b.cleanStack.PushSuccessOnly(func() error { return b.s.FS().RemoveAll(mountPoint) })

	err = b.mountPartition(part, mountPoint)
	if err != nil {
		return "", err
	}

	return mountPoint, nil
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

// createSnapshottedVolWithMerge creates a new snapshotted rw volume with all the associated snapshots required
// for a 3 way merge process. It returns a new Merge struct.
func (b *btrfsTrans) createSnapshottedVolWithMerge(root string, target string, rwVol deployment.RWVolume) (*Merge, error) {
	snaps, err := b.snap.ListSnapshots(root, snapper.ConfigName(rwVol.Path))
	if err != nil {
		return nil, fmt.Errorf("listing snapshots for rw volume '%s': %w", rwVol.Path, err)
	}
	stock := snaps.GetWithUserdata("stock", strconv.FormatBool(true))
	if len(stock) != 1 {
		return nil, fmt.Errorf("inconsistent number of stock rw snapshots for subvolume '%s': %d", rwVol.Path, len(stock))
	}
	preID, err := b.snap.CreateSnapshot(
		root, snapper.ConfigName(rwVol.Path), 0, false,
		fmt.Sprintf("pre-transaction %s snapshot", rwVol.Path), map[string]string{"pre-transaction": strconv.FormatBool(true)},
	)
	if err != nil {
		return nil, fmt.Errorf("creating the pre-transaction snapshot for volume '%s': %w", rwVol.Path, err)
	}
	oldStockPath := filepath.Join(root, rwVol.Path, fmt.Sprintf(snapshotPathTmpl, stock[0]))

	// TODO this volume creation is what tukit expects to be created as part of a snapper create call
	// through a snapper plugin.

	// err = btrfs.CreateSnapshot(b.s, target, oldStockPath, !rwVol.NoCopyOnWrite)
	// if err != nil {
	// 	return nil, fmt.Errorf("creating the snapshotted volume '%s': %w", rwVol.Path, err)
	// }
	return &Merge{
		Old:      oldStockPath,
		Modified: filepath.Join(root, rwVol.Path, fmt.Sprintf(snapshotPathTmpl, preID)),
	}, nil
}

// createSnapshottedVol creates a new snapshotted rw volume, if there is a base snapshot as reference it creates
// a mergeable volume and if no base snapshot is defined (e.g. install time) it just creates a new volume.
func (b *btrfsTrans) createSnapshottedVol(baseID int, rwVol deployment.RWVolume, path string, basePath string) (*Merge, error) {
	fullVolPath := filepath.Join(path, rwVol.Path)

	// TODO Cannot clear the path if the subvolume is already created by a plugin

	// err := b.s.FS().RemoveAll(fullVolPath)
	// if err != nil {
	// 	return nil, fmt.Errorf("clearing the new subvolume path '%s': %w", fullVolPath, err)
	// }
	if baseID > 0 {
		merge, err := b.createSnapshottedVolWithMerge(basePath, fullVolPath, rwVol)
		if err != nil {
			return nil, fmt.Errorf("creating volume with merge: %w", err)
		}
		return merge, nil
	}

	// TODO this volume creation is what tukit expects to be created as part of a snapper create call
	// through a snapper plugin.

	// err = btrfs.CreateSubvolume(b.s, fullVolPath, !rwVol.NoCopyOnWrite)
	// if err != nil {
	// 	return nil, fmt.Errorf("creating subvolume: %w", err)
	// }
	return nil, nil
}

// createPostSnapshots creates post transaction snapshots of RW volumes. These are the snapshots which include
// the changes applied by the transaction close hook callback.
func (b *btrfsTrans) createPostSnapshots(root string) (err error) {
	for _, rwVol := range b.partitions.GetSnapshottedVolumes() {
		_, err = b.snap.CreateSnapshot(
			root, snapper.ConfigName(rwVol.Path), 0, false,
			fmt.Sprintf("post-transaction %s snapshot", rwVol.Path),
			map[string]string{"post-transaction": strconv.FormatBool(true)},
		)
		if err != nil {
			return err
		}
	}
	return nil
}

// preparePartitions essentially prepares all the volumes and partitions to be mounted at the
// expected locations of the new snapshot for the given in progress transaction.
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
				return fmt.Errorf("creating snapshotted subvolume path for '%s': %w", rwVol.Path, err)
			}
			if rwVol.Snapshotted {
				rootPath := b.path
				basePath := filepath.Join(b.rootDir, fmt.Sprintf(snapshotPathTmpl, baseID))
				if part.Role != deployment.System {
					tmpDir, err := b.mountPartitionToTempDir(part)
					if err != nil {
						return fmt.Errorf("mounting partition '%s' to temp dir: %w", part.UUID, err)
					}
					rootPath = filepath.Join(tmpDir, fmt.Sprintf(snapshotPathTmpl, b.id))
					basePath = filepath.Join(tmpDir, fmt.Sprintf(snapshotPathTmpl, baseID))
				}
				b.s.Logger().Debug("Creating snapshotted subvolume for '%s'", rwVol.Path)
				merge, err := b.createSnapshottedVol(baseID, rwVol, rootPath, basePath)
				if err != nil {
					return fmt.Errorf("creating snapshotted subvolume '%s': %w", rwVol.Path, err)
				}
				if merge != nil {
					b.merges[rwVol.Path] = merge
				}
				if part.Role != deployment.System {
					err = b.mountVol(part, filepath.Join(fmt.Sprintf(snapshotPathTmpl, b.ID()), rwVol.Path), volumePath)
					if err != nil {
						return fmt.Errorf("mounting partition '%s': %w", part.UUID, err)
					}
				}
			} else {
				err = b.mountVol(part, rwVol.Path, volumePath)
				if err != nil {
					return fmt.Errorf("mounting partition '%s': %w", part.UUID, err)
				}
			}
		}
	}
	return nil
}

// createSnapshot creates a new snapshot to start a transaction with it
func (b *btrfsT) createSnapshot(baseID int) (int, string, error) {
	var newID int
	var err error

	if baseID == 0 {
		newID, err = b.snap.FirstRootSnapshot(b.rootDir, map[string]string{updateProgress: "yes"})
	} else {
		desc := fmt.Sprintf("snapshot from %d", baseID)
		newID, err = b.backend.open(baseID, desc)
	}
	if err != nil {
		return 0, "", err
	}
	return newID, filepath.Join(b.rootDir, fmt.Sprintf(snapshotPathTmpl, newID)), nil
}

// deleteNestedVolumes deletes the snapshotted volumes of the system partition, which are nested
// in the snapshot of the transaction at the given path.
func (bc *btrfsContext) deleteNestedVolumes(path string) (err error) {
	for _, part := range bc.partitions {
		if part.Role != deployment.System {
			continue
		}
		paths := bc.existingVolumes(path, part.RWVolumes.SnapshottedVolumes())
		if len(paths) == 0 {
			continue
		}
		// The snapshot is read-only if the transaction was already locked, a volume can't be
		// deleted from a read-only parent
		if e := btrfs.SetReadOnly(bc.s, path, false); e != nil {
			return errors.Join(err, e)
		}
		err = errors.Join(err, bc.deleteSubvolumes(paths))
	}
	return err
}

// deleteOtherPartitionVolumes deletes the snapshotted volumes of the given transaction that
// are in partitions other than the system one. The partitions are expected to be unmounted
// from the transaction, hence they are temporarily mounted.
func (bc *btrfsContext) deleteOtherPartitionVolumes(id int) (err error) {
	for _, part := range bc.partitions {
		if part.Role == deployment.System {
			continue
		}
		err = errors.Join(err, bc.deletePartitionVolumes(part, id))
	}
	return err
}

// deletePartitionVolumes deletes the given volumes of the transaction, including the
// transaction directory, from the given partition.
func (bc *btrfsContext) deletePartitionVolumes(part *deployment.Partition, id int) (err error) {
	vols := part.RWVolumes.SnapshottedVolumes()
	if len(vols) == 0 {
		return nil
	}

	bPart := bc.hwPartitions.GetByUUID(part.UUID)
	if bPart == nil {
		return fmt.Errorf("partition '%s' not found", part.UUID)
	}
	mountPoint, err := vfs.TempDir(bc.s.FS(), "", "elemental_"+part.Role.String())
	if err != nil {
		return fmt.Errorf("creating a temporary directory: %w", err)
	}
	defer func() {
		// Not a recursive removal on purpose, if the partition is still mounted it must not be wiped
		if e := bc.s.FS().Remove(mountPoint); e != nil {
			err = errors.Join(err, fmt.Errorf("removing temporary directory '%s': %w", mountPoint, e))
		}
	}()
	err = bc.s.Mounter().Mount(bPart.Path, mountPoint, "", []string{"rw"})
	if err != nil {
		return fmt.Errorf("mounting partition '%s': %w", part.UUID, err)
	}
	defer func() {
		if e := bc.s.Mounter().Unmount(mountPoint); e != nil {
			err = errors.Join(err, fmt.Errorf("unmounting '%s': %w", mountPoint, e))
		}
	}()

	// The transaction directory and its snapshot path are plain directories in these partitions
	trDir := filepath.Join(mountPoint, filepath.Dir(fmt.Sprintf(snapshotPathTmpl, id)))
	snapshot := filepath.Join(mountPoint, fmt.Sprintf(snapshotPathTmpl, id))
	err = bc.deleteSubvolumes(bc.existingVolumes(snapshot, vols))
	if err != nil {
		return err
	}
	err = bc.s.FS().RemoveAll(trDir)
	if err != nil {
		return fmt.Errorf("removing transaction directory '%s': %w", trDir, err)
	}
	return nil
}

// existingVolumes returns the paths of the given volumes under the given root which exist,
// non existing ones are skipped, e.g. the transaction failed before creating them.
func (bc *btrfsContext) existingVolumes(root string, vols deployment.RWVolumes) []string {
	var paths []string

	vols.DeepestFirst()

	for _, rwVol := range vols {
		volPath := filepath.Join(root, rwVol.Path)
		if ok, _ := vfs.Exists(bc.s.FS(), volPath); ok {
			paths = append(paths, volPath)
		}
	}
	return paths
}

// deleteSubvolumes deletes all the given subvolumes, even if some deletion fails.
func (bc *btrfsContext) deleteSubvolumes(paths []string) (err error) {
	for _, path := range paths {
		bc.s.Logger().Debug("Deleting snapshotted subvolume '%s'", path)
		if e := btrfs.DeleteSubvolume(bc.s, path); e != nil {
			err = errors.Join(err, fmt.Errorf("deleting subvolume '%s': %w", path, e))
		}
	}
	return err
}
