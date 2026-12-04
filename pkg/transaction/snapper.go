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

	"github.com/suse/elemental/v3/pkg/sys"
)

// NewSnapperT returns a snapper Transactioner relying on snapper to create, set default and remove
// snapshots. Everything else is shared with the snapper transactioner.
func NewSnapperT(ctx context.Context, s *sys.System) Transactioner {
	bc := newBtrfsContext(ctx, s)
	bc.backend = snapperBackend{btrfsContext: bc}
	return &btrfsT{btrfsContext: bc}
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

// abort deletes the snapshot of the transaction, including the nested volumes, and the
// snapshotted volumes in other partitions.
func (sn snapperBackend) abort(id int, path string) error {
	return errors.Join(sn.deleteOtherPartitionVolumes(id), sn.snap.DeleteByPath(path))
}
