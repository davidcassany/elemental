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

	"github.com/suse/elemental/v3/pkg/sys"
	"github.com/suse/elemental/v3/pkg/tukit"
)

// NewTukitT returns a btrfs Transactioner relying on tukit to open, close and abort
// the transactions. Everything else is shared with the snapper transactioner.
func NewTukitT(ctx context.Context, s *sys.System) Transactioner {
	bc := newBtrfsContext(ctx, s)
	bc.backend = tukitBackend{btrfsContext: bc, tk: tukit.New(s)}
	return &snapperT{btrfsContext: bc}
}

// tukitBackend is the btrfsBackend relying on tukit to manage the transaction snapshots.
// The very first transaction (install time) is not a tukit transaction, as there is
// not a system to open it from, it is created and deleted as the snapper one.
type tukitBackend struct {
	*btrfsContext
	tk *tukit.Tukit
}

func (t tukitBackend) open(baseID int, desc string) (int, error) {
	return t.tk.Open(t.ctx, baseID, desc)
}

// commit closes the tukit transaction.
// TODO investigate if tukit cleanup command makes sense after commit, as the transaction
// still relies on snapper to prune old snapshots, it is unclear what tukit deletes and
// under which criteria.
func (t tukitBackend) commit(id int, path string) error {
	if id == 1 {
		return t.snap.SetDefault(path, id, map[string]string{updateProgress: ""})
	}
	return t.tk.Close(t.ctx, id)
}

func (t tukitBackend) abort(id int, path string) error {
	if id > 1 {
		// TODO delete snapshotted paths first.
		return t.tk.Abort(t.ctx, id)
	}
	return t.snap.DeleteByPath(path)
}
