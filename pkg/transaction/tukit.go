/*
Copyright © 2026 SUSE LLC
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
	"github.com/suse/elemental/v3/pkg/snapper"
	"github.com/suse/elemental/v3/pkg/sys"
	"github.com/suse/elemental/v3/pkg/sys/vfs"
	"github.com/suse/elemental/v3/pkg/tukit"
)

// errTukitNotImplemented is returned by the not yet implemented parts of the tukit transaction.
//var errTukitNotImplemented = errors.New("not implemented")

type tukitContext struct {
	ctx          context.Context
	s            *sys.System
	partitions   deployment.Partitions
	cleanStack   *cleanstack.CleanStack
	snap         *snapper.Snapper
	tukit        *tukit.Tukit
	maxSnapshots int
}

// checkCancelled returns the given error if not nil, otherwise it returns the context error if any.
func (tc tukitContext) checkCancelled(err error) error {
	if err != nil {
		return err
	}
	return tc.ctx.Err()
}

// tukitT is a transaction.Interface implementation based on tukit
// (https://github.com/openSUSE/transactional-update).
type tukitT struct {
	tukitContext
	defaultID    int
	activeID     int
	rootDir      string
	hwPartitions block.PartitionList
}

// NewTukit returns a tukit based transaction implementation.
func NewTukit(ctx context.Context, s *sys.System) Interface {
	return &tukitT{
		tukitContext: tukitContext{
			ctx:          ctx,
			s:            s,
			cleanStack:   cleanstack.NewCleanStack(),
			snap:         snapper.New(s),
			tukit:        tukit.New(s),
			maxSnapshots: maxSnapshots,
		},
	}
}

// Init checks the initial tukit configuration and sets it up if needed.
func (t *tukitT) Init(d deployment.Deployment) (uh UpgradeHelper, err error) {
	defer func() { err = t.checkCancelled(err) }()
	t.s.Logger().Info("Initializing tukit transactioner context")

	for _, disk := range d.Disks {
		t.partitions = append(t.partitions, disk.Partitions...)
	}

	// probe the host (system partition, current and default snapshot IDs)
	// and initialize the root volumes if this is a fresh install.
	// TODO: figure out how to extract this part for the snapper transaction, code
	// duplicatiom form snapper implemenetation.
	if ok, err := t.isInitiated(d); ok {
		return t.tukitContext, nil
	} else if err != nil {
		return nil, fmt.Errorf("checking layout state: %w", err)
	}

	err = t.snap.InitRootVolumes(t.rootDir)
	if err != nil {
		return nil, fmt.Errorf("initializing subvolumes: %w", err)
	}

	return t.tukitContext, nil
}

// Start opens a new tukit transaction and returns the work in progress transaction object.
func (t *tukitT) Start() (trans *Transaction, err error) {
	defer func() { err = t.checkCancelled(err) }()

	t.s.Logger().Info("Starting a tukit transaction")

	if len(t.hwPartitions) == 0 {
		return nil, fmt.Errorf("uninitialized transactioner")
	}

	t.s.Logger().Info("Creating new snapshot")
	trans, err = t.createNewSnapshot(t.defaultID)
	if err != nil {
		return nil, fmt.Errorf("creating new snapshot: %w", err)
	}

	t.s.Logger().Info("Setting RW subvolumes")
	err = t.preparePartitions(t.defaultID, trans)
	if err != nil {
		err = fmt.Errorf("preparing partitions: %w", err)
		return trans, t.Rollback(trans, err)
	}

	return trans, nil
}

// Commit closes the given transaction.
func (t *tukitT) Commit(trans *Transaction, cleanup func() error) (err error) {
	defer func() { err = t.checkCancelled(err) }()

	if trans.status != started {
		return fmt.Errorf("transaction '%d' is not started", trans.ID)
	}

	t.s.Logger().Info("Committing transaction")

	// TODO should have kept the tukit Transaction instead?
	err = t.tukit.Close(t.ctx, &tukit.Transaction{ID: trans.ID, Path: trans.Path})
	if err != nil {
		return fmt.Errorf("closing current transaction: %w", err)
	}

	// Default snapshot is already set, hence from now on the transaction can't be rolledback
	// anymore.
	trans.status = committed
	if cleanup != nil {
		t.cleanStack.Push(cleanup)
	}
	t.cleanStack.Push(func() error { return t.snap.Cleanup(t.rootDir, t.maxSnapshots) })

	err = t.cleanStack.Cleanup(err)
	if err != nil {
		t.s.Logger().Error("transaction cleanup procedure failed after committing")
	}
	t.s.Logger().Info("Transaction closed")

	return err
}

// Rollback aborts the given in progress transaction and deletes its associated resources.
// TODO consider abort should run even if the context is cancelled
func (t *tukitT) Rollback(trans *Transaction, e error) (err error) {
	if trans.status == committed {
		t.s.Logger().Warn("cannot rollback a committed transaction")
		return e
	}
	t.s.Logger().Error("Closing transaction due to a failure: %v", e)
	err = t.cleanStack.Cleanup(e)
	err = errors.Join(err, t.tukit.Abort(t.ctx, &tukit.Transaction{ID: trans.ID, Path: trans.Path}))
	trans.status = failed
	return err
}

// GetActiveSnapshotIDs returns the IDs of the existing snapshots.
func (t *tukitT) GetActiveSnapshotIDs() ([]int, error) {
	snaps, err := t.snap.ListSnapshots(t.rootDir, "root")
	if err != nil {
		return nil, fmt.Errorf("listing snapshots: %w", err)
	}

	snapIDs := make([]int, len(snaps))

	for i := range snaps {
		snapIDs[i] = snaps[i].Number
	}

	return snapIDs, nil
}

// isInitiatied checks if the current snapper instance is already initiated.
// Does nothing if it is already initiated or initiates it if it is not.
func (t *tukitT) isInitiated(d deployment.Deployment) (bool, error) {
	if t.defaultID > 0 {
		return true, nil
	}
	err := t.probe(d)
	if err != nil {
		return false, err
	}
	return t.defaultID > 0, nil
}

// probe analyses the current host and finds the current system partition and
// the root of the current snapshot.
// TODO code duplication from snapper implementation, figure out a way to share the logic
func (t *tukitT) probe(d deployment.Deployment) (err error) {
	blockDev := lsblk.NewLsDevice(t.s)
	t.hwPartitions, err = blockDev.GetAllPartitions()
	if err != nil {
		return fmt.Errorf("probing host partitions: %w", err)
	}

	sysPart := d.GetSystemPartition()
	if sysPart == nil {
		return fmt.Errorf("no system partition defined in deployment")
	}

	part := t.hwPartitions.GetByUUIDNameOrLabel(sysPart.UUID, sysPart.Role.String(), sysPart.Label)
	if part == nil {
		return fmt.Errorf("system partition not found: %+v", sysPart)
	}

	mountPoints, err := t.s.Mounter().GetMountPoints(part.Path)
	if err != nil {
		return fmt.Errorf("getting mount points: %w", err)
	} else if len(mountPoints) == 0 {
		return fmt.Errorf("no mountpoints found for device '%s'", part.Path)
	}

	r := regexp.MustCompile(fmt.Sprintf(`%s/.snapshots/\d+/snapshot$`, btrfs.TopSubVol))
	for _, mnt := range mountPoints {
		for _, opt := range mnt.Opts {
			if r.Match([]byte(opt)) {
				t.rootDir = mnt.Path
			}
		}
	}

	// TODO: Is it possible to achieve the same without having to call Snapper?
	if t.rootDir != "" {
		snaps, err := t.snap.ListSnapshots(t.rootDir, "root")
		if err != nil {
			return fmt.Errorf("listing snapshots: %w", err)
		}
		t.defaultID = snaps.GetDefault()
		t.activeID = snaps.GetActive()
	} else {
		// Assume a freshly formatted partition
		// setting root over top level volume
		t.rootDir = filepath.Join(mountPoints[0].Path, btrfs.TopSubVol)
	}

	return nil
}

// createNewSnapshot creates a new snapshot based on the given baseID. In case basedID == 0, this method
// assumes it will be creating the first snapshot.
func (t *tukitT) createNewSnapshot(baseID int) (*Transaction, error) {
	var newID int
	var err error
	var path string

	if baseID == 0 {
		newID, err = t.snap.FirstRootSnapshot(t.rootDir, map[string]string{updateProgress: "yes"})
		if err != nil {
			return nil, err
		}
		path = filepath.Join(t.rootDir, fmt.Sprintf(snapshotPathTmpl, newID))
		// TODO handle /etc management for the first case
	} else {
		tt, err := t.tukit.Open(t.ctx, 0)
		if err != nil {
			return nil, fmt.Errorf("opening a new tukit transaction: %w", err)
		}
		newID = tt.ID
		path = tt.Path
	}

	return &Transaction{
		ID:     newID,
		Path:   path,
		Merges: map[string]*Merge{},
		status: started,
	}, nil
}

// mountPartition mounts the given partition to the given mount point. In addition it also
// sets the umount cleanup task.
// TODO code duplication from snapper implementation, figure out a way to share the logic
func (t *tukitT) mountPartition(part *deployment.Partition, mountPoint string) error {
	err := vfs.MkdirAll(t.s.FS(), mountPoint, vfs.DirPerm)
	if err != nil {
		return fmt.Errorf("creating partition mountpoint path '%s': %w", mountPoint, err)
	}
	bPart := t.hwPartitions.GetByUUID(part.UUID)
	if bPart == nil {
		return fmt.Errorf("partition '%s' not found", part.UUID)
	}
	err = t.s.Mounter().Mount(bPart.Path, mountPoint, "", []string{"rw"})
	if err != nil {
		return fmt.Errorf("mounting partition at '%s': %w", mountPoint, err)
	}
	t.cleanStack.Push(func() error { return t.s.Mounter().Unmount(mountPoint) })
	return nil
}

// mountPartitionToTempDir mounts the given partition to a temporary directory. In addition
// it also sets the umount cleanup task and the temporary directory removal task.
// TODO code duplication from snapper implementation, figure out a way to share the logic
// TODO unused method, if it remains like that it should be removed
func (t *tukitT) mountPartitionToTempDir(part *deployment.Partition) (string, error) {
	mountPoint, err := vfs.TempDir(t.s.FS(), "", "elemental_"+part.Role.String())
	if err != nil {
		return "", fmt.Errorf("creating a temporary directory: %w", err)
	}
	t.cleanStack.PushSuccessOnly(func() error { return t.s.FS().RemoveAll(mountPoint) })

	err = t.mountPartition(part, mountPoint)
	if err != nil {
		return "", err
	}

	return mountPoint, nil
}

// mountVol mounts the given volume from the given partition. In addition it also sets
// the umount cleanup task.
// TODO code duplication from snapper implementation, figure out a way to share the logic
func (t *tukitT) mountVol(part *deployment.Partition, volumePath, mountPoint string) error {
	bPart := t.hwPartitions.GetByUUID(part.UUID)
	if bPart == nil {
		return fmt.Errorf("partition '%s' not found", part.UUID)
	}
	err := vfs.MkdirAll(t.s.FS(), mountPoint, vfs.DirPerm)
	if err != nil {
		return fmt.Errorf("creating mountpoint at '%s': %w", mountPoint, err)
	}
	err = t.s.Mounter().Mount(
		bPart.Path, mountPoint, "",
		[]string{"rw", fmt.Sprintf("subvol=%s", filepath.Join(btrfs.TopSubVol, volumePath))},
	)
	if err != nil {
		return fmt.Errorf("mounting rw volume at '%s': %w", mountPoint, err)
	}
	t.cleanStack.Push(func() error { return t.s.Mounter().Unmount(mountPoint) })
	return nil
}

// preparePartitions essentially prepares all the volumes and partitions to be mounted at the
// expected locations of the new snapshot for the given in progress transaction.
func (t *tukitT) preparePartitions(baseID int, trans *Transaction) error {
	for _, part := range t.partitions {
		if part.Role != deployment.System && part.MountPoint != "" {
			err := t.mountPartition(part, filepath.Join(trans.Path, part.MountPoint))
			if err != nil {
				return err
			}
		}

		// TODO ignoring snapshotted volumes entirely, do we need other snapshotted voludes other then /etc?
		// TODO mounting RW volumes is actually needed|wanted?
		for _, rwVol := range part.RWVolumes {
			volumePath := filepath.Join(trans.Path, rwVol.Path)
			err := vfs.MkdirAll(t.s.FS(), filepath.Dir(volumePath), vfs.DirPerm)
			if err != nil {
				return fmt.Errorf("creating snapshotted subvolume path for '%s': %w", rwVol.Path, err)
			}
			/*if rwVol.Snapshotted {
				rootPath := trans.Path
				basePath := filepath.Join(t.rootDir, fmt.Sprintf(snapshotPathTmpl, baseID))
				if part.Role != deployment.System {
					tmpDir, err := sn.mountPartitionToTempDir(part)
					if err != nil {
						return fmt.Errorf("mounting partition '%s' to temp dir: %w", part.UUID, err)
					}
					rootPath = filepath.Join(tmpDir, fmt.Sprintf(snapshotPathTmpl, trans.ID))
					basePath = filepath.Join(tmpDir, fmt.Sprintf(snapshotPathTmpl, baseID))
				}
				sn.s.Logger().Debug("Creating snapshotted subvolume for '%s'", rwVol.Path)
				merge, err := sn.createSnapshottedVol(baseID, rwVol, rootPath, basePath)
				if err != nil {
					return fmt.Errorf("creating snapshotted subvolume '%s': %w", rwVol.Path, err)
				}
				if merge != nil {
					trans.Merges[rwVol.Path] = merge
				}
				if part.Role != deployment.System {
					err = sn.mountVol(part, filepath.Join(fmt.Sprintf(snapshotPathTmpl, trans.ID), rwVol.Path), volumePath)
					if err != nil {
						return fmt.Errorf("mounting partition '%s': %w", part.UUID, err)
					}
				}
			} else {*/
			err = t.mountVol(part, rwVol.Path, volumePath)
			if err != nil {
				return fmt.Errorf("mounting partition '%s': %w", part.UUID, err)
			}
			//}
		}
	}
	return nil
}
