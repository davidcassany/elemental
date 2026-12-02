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
	"fmt"
	"path/filepath"

	"github.com/suse/elemental/v3/pkg/btrfs"
)

const mergeTool = "/usr/libexec/transactional-update-sync-etc-state"

// mergeVolumes creates the stock snapshots of snapshotted volumes and merges them using the tukit merge tool.
func (tc tukitBackend) mergeVolumes() error {
	err := tc.createStockSnapshot()
	if err != nil {
		return fmt.Errorf("creating stock contents snapshot: %w", err)
	}

	tc.s.Logger().Info("Configure snapper")
	err = tc.configureSnapperRoot()
	if err != nil {
		return fmt.Errorf("configuring snapper: %w", err)
	}

	err = tc.merge()
	if err != nil {
		return fmt.Errorf("merging transaction %d: %w", tc.id, err)
	}

	return nil
}

func (tc tukitBackend) createStockSnapshot() error {
	var err error
	for _, rwVol := range tc.partitions.GetSnapshottedVolumes() {
		base := filepath.Join(tc.path, rwVol.Path)
		snapshot := filepath.Join(tc.path, fmt.Sprintf(stockTmpl, filepath.Base(rwVol.Path)))

		err = tc.s.FS().RemoveAll(snapshot)
		if err != nil {
			return fmt.Errorf("removing any pre-existing stock %q", rwVol.Path)
		}

		err = btrfs.CreateSnapshot(tc.s, snapshot, base, true, true)
		if err != nil {
			return fmt.Errorf("creating stock snapshot for %q: %w", rwVol.Path, err)
		}
		tc.cleanStack.PushErrorOnly(func() error {
			btrfs.DeleteSubvolume(tc.s, snapshot)
			return nil
		})
	}
	return nil
}

func (tc tukitBackend) merge() error {
	for path, merge := range tc.merges {
		if merge == nil {
			tc.s.Logger().Warn("ignoring invalid merge for %q", path)
			continue
		}
		out, err := tc.s.Runner().RunContext(tc.ctx, mergeTool, "--keep-syncpoint", merge.Modified, merge.New, merge.Old)
		if err != nil {
			return fmt.Errorf("merging %q:\n%q\n%w", path, out, err)
		}
		// TODO cleanup transactional-update.comparewith
	}
	return nil
}
