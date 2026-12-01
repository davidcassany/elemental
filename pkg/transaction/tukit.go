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
	"fmt"
	"path/filepath"

	"github.com/suse/elemental/v3/pkg/btrfs"
	"github.com/suse/elemental/v3/pkg/deployment"
	"github.com/suse/elemental/v3/pkg/fstab"
	"github.com/suse/elemental/v3/pkg/sys"
	"github.com/suse/elemental/v3/pkg/tukit"
)

const stockTmpl = ".%s.stock"
const syncSuffix = ".syncpoint"

// tukitBackend is the btrfsBackend implementation based on tukit
// (https://github.com/openSUSE/transactional-update).
type tukitBackend struct {
	*btrfsT
	tukit *tukit.Tukit
}

var _ btrfsBackend = tukitBackend{}

// NewTukit returns a tukit based transaction implementation.
func NewTukit(ctx context.Context, s *sys.System) Interface {
	b := newBtrfs(ctx, s)
	b.backend = tukitBackend{btrfsT: b, tukit: tukit.New(s)}
	return b
}

func (t tukitBackend) createSnapshot(baseID int) (int, string, error) {
	if baseID == 0 {
		newID, err := t.snap.FirstRootSnapshot(t.rootDir, map[string]string{updateProgress: "yes"})
		if err != nil {
			return 0, "", err
		}
		path := filepath.Join(t.rootDir, fmt.Sprintf(snapshotPathTmpl, newID))
		err = btrfs.CreateSubvolume(t.s, filepath.Join(path, "etc"), true)
		if err != nil {
			return 0, "", fmt.Errorf("creating /etc subvolume: %w", err)
		}
		return newID, path, nil
	}

	tt, err := t.tukit.Open(t.ctx, 0)
	if err != nil {
		return 0, "", fmt.Errorf("opening a new tukit transaction: %w", err)
	}
	return tt.ID, tt.Path, nil
}

func (t tukitBackend) prepareSnapshottedVol(baseID int, _ *deployment.Partition, rwVol deployment.RWVolume, trans *Transaction) error {
	if baseID > 0 {
		trans.Merges[rwVol.Path] = &Merge{
			Old:      filepath.Join("/", fmt.Sprintf(snapshotPathTmpl, baseID), fmt.Sprintf(stockTmpl, filepath.Base(rwVol.Path))),
			Modified: filepath.Join(trans.Path, rwVol.Path, filepath.Base(rwVol.Path)+syncSuffix),
			New:      filepath.Join(trans.Path, rwVol.Path),
		}
	}
	return nil
}

func (t tukitBackend) finalize(trans *Transaction) error {
	if trans.ID == 1 {
		err := t.snap.SetDefault(trans.Path, trans.ID, map[string]string{})
		if err != nil {
			return fmt.Errorf("setting new default snapshot: %w", err)
		}
		return nil
	}

	// TODO this shouldn't be needed
	err := t.snap.SetPermissions(trans.Path, trans.ID, true)
	if err != nil {
		return fmt.Errorf("configuring new snapshot as read-only: %w", err)
	}
	err = t.tukit.Close(t.ctx, &tukit.Transaction{ID: trans.ID, Path: trans.Path})
	if err != nil {
		return fmt.Errorf("closing current transaction: %w", err)
	}
	return nil
}

func (t tukitBackend) abort(trans *Transaction) error {
	if trans.ID == 1 {
		return t.snap.DeleteByPath(trans.Path)
	}
	return t.tukit.Abort(t.ctx, &tukit.Transaction{ID: trans.ID, Path: trans.Path})
}

// updateFstab does nothing, there is no need to update fstab on tukit transactions.
func (t tukitBackend) updateFstab(*Transaction) error {
	return nil
}

// fstabSnapshottedVol returns false as snapshotted volumes are not part of fstab on tukit transactions.
func (t tukitBackend) fstabSnapshottedVol(*Transaction, deployment.RWVolume) (string, bool) {
	return "", false
}

func (t tukitBackend) extraFstabLines() []fstab.Line {
	return []fstab.Line{{
		Device:     "/etc",
		MountPoint: "/etc",
		FileSystem: "none",
		Options:    []string{"bind", "x-initrd.mount"},
		DumpFreq:   0, FsckOrder: 0,
	}}
}

func (t tukitBackend) syncExcludes(rwVol deployment.RWVolume, fullSync bool) []string {
	if !fullSync {
		return []string{rwVol.Path}
	}
	return nil
}
