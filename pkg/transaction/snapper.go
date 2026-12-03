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
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"

	"github.com/suse/elemental/v3/pkg/block"
	"github.com/suse/elemental/v3/pkg/block/lsblk"
	"github.com/suse/elemental/v3/pkg/btrfs"
	"github.com/suse/elemental/v3/pkg/cleanstack"
	"github.com/suse/elemental/v3/pkg/deployment"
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

// snapperT is a Transactioner for btrfs snapshot based transactions. The backend specific
// logic is delegated to a btrfsBackend.
type snapperT struct {
	*btrfsContext
}

var _ Transactioner = (*snapperT)(nil)

func NewSnapperT(ctx context.Context, s *sys.System) Transactioner {
	bc := newBtrfsContext(ctx, s)
	bc.backend = snapperBackend{btrfsContext: bc}
	return &snapperT{btrfsContext: bc}
}

// Start starts a transaction for this snapper instance and returns the work in progress transaction object.
func (sn *snapperT) Start(d *deployment.Deployment) (trans Transaction, err error) {
	defer func() { err = sn.checkCancelled(err) }()

	sn.s.Logger().Info("Starting a btrfs transaction")

	err = sn.init(d)
	if err != nil {
		return nil, err
	}

	tr := &snapperTrans{
		btrfsContext: sn.btrfsContext,
		merges:       map[string]*Merge{},
		cleanStack:   cleanstack.NewCleanStack(),
		status:       started,
	}

	sn.s.Logger().Info("Creating new snapshot")
	tr.id, tr.path, err = sn.createSnapshot(sn.defaultID)
	if err != nil {
		return nil, fmt.Errorf("creating new snapshot: %w", err)
	}

	sn.s.Logger().Info("Setting RW subvolumes")
	err = tr.preparePartitions(sn.defaultID)
	if err != nil {
		err = fmt.Errorf("preparing partitions: %w", err)
		return trans, tr.Rollback(err)
	}

	return tr, nil
}

// init checks initial snapshotter configuration and sets it if needed
func (sn *snapperT) init(d *deployment.Deployment) (err error) {
	for _, disk := range d.Disks {
		sn.partitions = append(sn.partitions, disk.Partitions...)
	}

	if ok, err := sn.isInitiated(d); ok {
		return nil
	} else if err != nil {
		return fmt.Errorf("determining snapshots state: %w", err)
	}
	err = sn.snap.InitRootVolumes(sn.rootDir)
	if err != nil {
		return fmt.Errorf("initializing root snapper volumes: %w", err)
	}
	return nil
}

// isInitiatied checks if the current snapperT instance is already initiated.
// Does nothing if it is already initiated or initiates it if it is not.
func (sn *snapperT) isInitiated(d *deployment.Deployment) (bool, error) {
	if sn.defaultID > 0 {
		return true, nil
	}
	err := sn.probe(d)
	if err != nil {
		return false, err
	}
	return sn.defaultID > 0, nil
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

// snapperTrans is a Transaction implementation for btrfs snapshot based transactions.
type snapperTrans struct {
	*btrfsContext
	id         int
	path       string
	merges     map[string]*Merge
	status     transactionState
	cleanStack *cleanstack.CleanStack
}

var _ Transaction = (*snapperTrans)(nil)

func (sn *snapperTrans) ID() int {
	return sn.id
}

func (sn *snapperTrans) Path() string {
	return sn.path
}

// Lock sets the main transaction snapshot to readonly mode
func (sn *snapperTrans) Lock() (err error) {
	defer func() { err = sn.checkCancelled(err) }()
	if sn.status != started {
		return fmt.Errorf("transaction '%d' is not started", sn.id)
	}

	sn.s.Logger().Info("Setting new snapshot as read-only")
	err = sn.snap.SetPermissions(sn.path, sn.id, false)
	if err != nil {
		return fmt.Errorf("configuring new snapshot as read-only: %w", err)
	}
	return nil
}

func (sn *snapperTrans) GetActiveSnapshotIDs() ([]int, error) {
	snaps, err := sn.snap.ListSnapshots(sn.rootDir, "root")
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
func (sn *snapperTrans) GenerateKernelCmdline() string {
	return fmt.Sprintf("rootfstype=btrfs rootflags=subvol=@/.snapshots/%d/snapshot", sn.id)
}

// mountPartition mounts the given partition to the given mount point. In addition it also
// sets the umount cleanup task.
func (sn *snapperTrans) mountPartition(part *deployment.Partition, mountPoint string) error {
	err := vfs.MkdirAll(sn.s.FS(), mountPoint, vfs.DirPerm)
	if err != nil {
		return fmt.Errorf("creating partition mountpoint path '%s': %w", mountPoint, err)
	}
	bPart := sn.hwPartitions.GetByUUID(part.UUID)
	if bPart == nil {
		return fmt.Errorf("partition '%s' not found", part.UUID)
	}
	err = sn.s.Mounter().Mount(bPart.Path, mountPoint, "", []string{"rw"})
	if err != nil {
		return fmt.Errorf("mounting partition at '%s': %w", mountPoint, err)
	}
	sn.cleanStack.Push(func() error { return sn.s.Mounter().Unmount(mountPoint) })
	return nil
}

// mountPartitionToTempDir mounts the given partition to a temporary directory. In addition
// it also sets the umount cleanup task and the temporary directory removal task.
func (sn *snapperTrans) mountPartitionToTempDir(part *deployment.Partition) (string, error) {
	mountPoint, err := vfs.TempDir(sn.s.FS(), "", "elemental_"+part.Role.String())
	if err != nil {
		return "", fmt.Errorf("creating a temporary directory: %w", err)
	}
	sn.cleanStack.PushSuccessOnly(func() error { return sn.s.FS().RemoveAll(mountPoint) })

	err = sn.mountPartition(part, mountPoint)
	if err != nil {
		return "", err
	}

	return mountPoint, nil
}

// mountVol mounts the given volume from the given partition. In addition it also sets
// the umount cleanup task.
func (sn *snapperTrans) mountVol(part *deployment.Partition, volumePath, mountPoint string) error {
	bPart := sn.hwPartitions.GetByUUID(part.UUID)
	if bPart == nil {
		return fmt.Errorf("partition '%s' not found", part.UUID)
	}
	err := vfs.MkdirAll(sn.s.FS(), mountPoint, vfs.DirPerm)
	if err != nil {
		return fmt.Errorf("creating mountpoint at '%s': %w", mountPoint, err)
	}
	err = sn.s.Mounter().Mount(
		bPart.Path, mountPoint, "",
		[]string{"rw", fmt.Sprintf("subvol=%s", filepath.Join(btrfs.TopSubVol, volumePath))},
	)
	if err != nil {
		return fmt.Errorf("mounting rw volume at '%s': %w", mountPoint, err)
	}
	sn.cleanStack.Push(func() error { return sn.s.Mounter().Unmount(mountPoint) })
	return nil
}

// createSnapshottedVolWithMerge creates a new snapshotted rw volume with all the associated snapshots required
// for a 3 way merge process. It returns a new Merge struct.
func (sn *snapperTrans) createSnapshottedVolWithMerge(root string, target string, rwVol deployment.RWVolume) (*Merge, error) {
	snaps, err := sn.snap.ListSnapshots(root, snapper.ConfigName(rwVol.Path))
	if err != nil {
		return nil, fmt.Errorf("listing snapshots for rw volume '%s': %w", rwVol.Path, err)
	}
	stock := snaps.GetWithUserdata("stock", strconv.FormatBool(true))
	if len(stock) != 1 {
		return nil, fmt.Errorf("inconsistent number of stock rw snapshots for subvolume '%s': %d", rwVol.Path, len(stock))
	}
	preID, err := sn.snap.CreateSnapshot(
		root, snapper.ConfigName(rwVol.Path), 0, false,
		fmt.Sprintf("pre-transaction %s snapshot", rwVol.Path), map[string]string{"pre-transaction": strconv.FormatBool(true)},
	)
	if err != nil {
		return nil, fmt.Errorf("creating the pre-transaction snapshot for volume '%s': %w", rwVol.Path, err)
	}
	oldStockPath := filepath.Join(root, rwVol.Path, fmt.Sprintf(snapshotPathTmpl, stock[0]))
	err = btrfs.CreateSnapshot(sn.s, target, oldStockPath, !rwVol.NoCopyOnWrite)
	if err != nil {
		return nil, fmt.Errorf("creating the snapshotted volume '%s': %w", rwVol.Path, err)
	}
	return &Merge{
		Old:      oldStockPath,
		Modified: filepath.Join(root, rwVol.Path, fmt.Sprintf(snapshotPathTmpl, preID)),
	}, nil
}

// createSnapshottedVol creates a new snapshotted rw volume, if there is a base snapshot as reference it creates
// a mergeable volume and if no base snapshot is defined (e.g. install time) it just creates a new volume.
func (sn *snapperTrans) createSnapshottedVol(baseID int, rwVol deployment.RWVolume, path string, basePath string) (*Merge, error) {
	fullVolPath := filepath.Join(path, rwVol.Path)
	err := sn.s.FS().RemoveAll(fullVolPath)
	if err != nil {
		return nil, fmt.Errorf("clearing the new subvolume path '%s': %w", fullVolPath, err)
	}
	if baseID > 0 {
		merge, err := sn.createSnapshottedVolWithMerge(basePath, fullVolPath, rwVol)
		if err != nil {
			return nil, fmt.Errorf("creating volume with merge: %w", err)
		}
		return merge, nil
	}
	err = btrfs.CreateSubvolume(sn.s, fullVolPath, !rwVol.NoCopyOnWrite)
	if err != nil {
		return nil, fmt.Errorf("creating subvolume: %w", err)
	}
	return nil, nil
}

// createPostSnapshots creates post transaction snapshots of RW volumes. These are the snapshots which include
// the changes applied by the transaction close hook callback.
func (sn *snapperTrans) createPostSnapshots(root string) (err error) {
	for _, rwVol := range sn.partitions.GetSnapshottedVolumes() {
		_, err = sn.snap.CreateSnapshot(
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
func (sn *snapperTrans) preparePartitions(baseID int) error {
	for _, part := range sn.partitions {
		if part.Role != deployment.System && part.MountPoint != "" {
			err := sn.mountPartition(part, filepath.Join(sn.path, part.MountPoint))
			if err != nil {
				return err
			}
		}
		for _, rwVol := range part.RWVolumes {
			volumePath := filepath.Join(sn.path, rwVol.Path)
			err := vfs.MkdirAll(sn.s.FS(), filepath.Dir(volumePath), vfs.DirPerm)
			if err != nil {
				return fmt.Errorf("creating snapshotted subvolume path for '%s': %w", rwVol.Path, err)
			}
			if rwVol.Snapshotted {
				rootPath := sn.path
				basePath := filepath.Join(sn.rootDir, fmt.Sprintf(snapshotPathTmpl, baseID))
				if part.Role != deployment.System {
					tmpDir, err := sn.mountPartitionToTempDir(part)
					if err != nil {
						return fmt.Errorf("mounting partition '%s' to temp dir: %w", part.UUID, err)
					}
					rootPath = filepath.Join(tmpDir, fmt.Sprintf(snapshotPathTmpl, sn.id))
					basePath = filepath.Join(tmpDir, fmt.Sprintf(snapshotPathTmpl, baseID))
				}
				sn.s.Logger().Debug("Creating snapshotted subvolume for '%s'", rwVol.Path)
				merge, err := sn.createSnapshottedVol(baseID, rwVol, rootPath, basePath)
				if err != nil {
					return fmt.Errorf("creating snapshotted subvolume '%s': %w", rwVol.Path, err)
				}
				if merge != nil {
					sn.merges[rwVol.Path] = merge
				}
				if part.Role != deployment.System {
					err = sn.mountVol(part, filepath.Join(fmt.Sprintf(snapshotPathTmpl, sn.ID()), rwVol.Path), volumePath)
					if err != nil {
						return fmt.Errorf("mounting partition '%s': %w", part.UUID, err)
					}
				}
			} else {
				err = sn.mountVol(part, rwVol.Path, volumePath)
				if err != nil {
					return fmt.Errorf("mounting partition '%s': %w", part.UUID, err)
				}
			}
		}
	}
	return nil
}

// createSnapshot creates a new snapshot to start a transaction with it
func (sn *snapperT) createSnapshot(baseID int) (int, string, error) {
	var newID int
	var err error

	if baseID == 0 {
		newID, err = sn.snap.FirstRootSnapshot(sn.rootDir, map[string]string{updateProgress: "yes"})
	} else {
		desc := fmt.Sprintf("snapshot from %d", baseID)
		newID, err = sn.backend.open(baseID, desc)
	}
	if err != nil {
		return 0, "", err
	}
	return newID, filepath.Join(sn.rootDir, fmt.Sprintf(snapshotPathTmpl, newID)), nil
}

// snapperBackend is the btrfsBackend relying on snapper to manage the root snapshots.
type snapperBackend struct {
	*btrfsContext
}

func (sn snapperBackend) open(baseID int, desc string) (int, error) {
	return sn.snap.CreateSnapshot(sn.rootDir, "", baseID, true, desc, map[string]string{updateProgress: "yes"})
}

func (sn snapperBackend) commit(id int, path string) error {
	return sn.snap.SetDefault(path, id, map[string]string{updateProgress: ""})
}

func (sn snapperBackend) abort(_ int, path string) error {
	return sn.snap.DeleteByPath(path)
}
