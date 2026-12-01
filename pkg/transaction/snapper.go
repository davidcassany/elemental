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
	"strconv"

	"github.com/suse/elemental/v3/pkg/btrfs"
	"github.com/suse/elemental/v3/pkg/deployment"
	"github.com/suse/elemental/v3/pkg/fstab"
	"github.com/suse/elemental/v3/pkg/snapper"
	"github.com/suse/elemental/v3/pkg/sys"
	"github.com/suse/elemental/v3/pkg/sys/vfs"
)

const (
	snapshotPathTmpl = ".snapshots/%d/snapshot"
	updateProgress   = "update-in-progress"
	maxSnapshots     = 8
)

// snapperBackend is the btrfsBackend implementation based on snapper. Snapshotted RW volumes
// are managed as independent snapper configurations and merged using snapper status.
type snapperBackend struct {
	*btrfsT
}

var _ btrfsBackend = snapperBackend{}

// NewSnapper returns a snapper based transaction implementation.
func NewSnapper(ctx context.Context, s *sys.System) Interface {
	b := newBtrfs(ctx, s)
	b.backend = snapperBackend{b}
	return b
}

func (sn snapperBackend) createSnapshot(baseID int) (int, string, error) {
	var newID int
	var err error

	if baseID == 0 {
		newID, err = sn.snap.FirstRootSnapshot(sn.rootDir, map[string]string{updateProgress: "yes"})
	} else {
		desc := fmt.Sprintf("snapshot created from parent snapshot %d", baseID)
		newID, err = sn.snap.CreateSnapshot(sn.rootDir, "", baseID, true, desc, map[string]string{updateProgress: "yes"})
	}
	if err != nil {
		return 0, "", err
	}
	return newID, filepath.Join(sn.rootDir, fmt.Sprintf(snapshotPathTmpl, newID)), nil
}

func (sn snapperBackend) prepareSnapshottedVol(baseID int, part *deployment.Partition, rwVol deployment.RWVolume, trans *Transaction) error {
	volumePath := filepath.Join(trans.Path, rwVol.Path)
	rootPath := trans.Path
	basePath := filepath.Join(sn.rootDir, fmt.Sprintf(snapshotPathTmpl, baseID))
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
	return nil
}

func (sn snapperBackend) finalize(trans *Transaction) error {
	sn.s.Logger().Info("Creating post-transaction snapshots")
	err := sn.createPostSnapshots(trans.Path)
	if err != nil {
		return fmt.Errorf("creating post transaction snapshots: %w", err)
	}

	sn.s.Logger().Info("Setting new default snapshot")
	err = sn.snap.SetDefault(trans.Path, trans.ID, map[string]string{updateProgress: ""})
	if err != nil {
		return fmt.Errorf("setting new default snapshot: %w", err)
	}
	return nil
}

func (sn snapperBackend) abort(trans *Transaction) error {
	return sn.snap.DeleteByPath(trans.Path)
}

func (sn snapperBackend) fstabSnapshottedVol(trans *Transaction, rwVol deployment.RWVolume) (string, bool) {
	return filepath.Join(btrfs.TopSubVol, fmt.Sprintf(snapshotPathTmpl, trans.ID), rwVol.Path), true
}

func (sn snapperBackend) extraFstabLines() []fstab.Line {
	return nil
}

func (sn snapperBackend) syncExcludes(rwVol deployment.RWVolume, fullSync bool) []string {
	if rwVol.Snapshotted {
		return []string{filepath.Join(rwVol.Path, snapper.SnapshotsPath)}
	}
	if !fullSync {
		return []string{rwVol.Path}
	}
	return nil
}

// mountPartitionToTempDir mounts the given partition to a temporary directory. In addition
// it also sets the umount cleanup task and the temporary directory removal task.
func (sn snapperBackend) mountPartitionToTempDir(part *deployment.Partition) (string, error) {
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

// createSnapshottedVolWithMerge creates a new snapshotted rw volume with all the associated snapshots required
// for a 3 way merge process. It returns a new Merge struct.
func (sn snapperBackend) createSnapshottedVolWithMerge(root string, target string, rwVol deployment.RWVolume) (*Merge, error) {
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
	err = btrfs.CreateSnapshot(sn.s, target, oldStockPath, !rwVol.NoCopyOnWrite, false)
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
func (sn snapperBackend) createSnapshottedVol(baseID int, rwVol deployment.RWVolume, path string, basePath string) (*Merge, error) {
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
func (sn snapperBackend) createPostSnapshots(root string) (err error) {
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
