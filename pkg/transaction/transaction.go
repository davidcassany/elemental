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
	"fmt"

	"github.com/suse/elemental/v3/pkg/block/lsblk"
	"github.com/suse/elemental/v3/pkg/deployment"
	"github.com/suse/elemental/v3/pkg/sys"
	"github.com/suse/elemental/v3/pkg/unpack"
)

type transactionState int

const FstabFile = "/etc/fstab"

const (
	started transactionState = iota + 1
	committed
	failed
)

func New(ctx context.Context, s *sys.System, name string) (Transactioner, error) {
	switch name {
	case "snapper":
		return NewSnapper(ctx, s), nil
	case "tukit":
		return NewTukit(ctx, s), nil
	case "overwrite":
		return NewOverwrite(ctx, s, lsblk.NewLsDevice(s)), nil
	}

	return nil, fmt.Errorf("unknown snapshotter '%s'", name)
}

type Merge struct {
	Old      string // old unmodified tree
	New      string // new base tree where modifications should be applied
	Modified string // modified tree on top of the old tree
}

// Transactioner starts transactions. Implementations (e.g. snapper, tukit or overwrite) take care of
// probing and initializing the host as part of Start.
type Transactioner interface {
	Start(deployment.Deployment) (Transaction, error)
}

// Transaction is a work in progress transaction. A transaction is either committed or rolled back,
// once it is committed it can't be rolled back anymore.
type Transaction interface {
	// ID returns the transaction identifier.
	ID() int
	// Path returns the root path of the transaction.
	Path() string

	// SyncImageContent syncs the given image source into the transaction.
	SyncImageContent(*deployment.ImageSource, ...unpack.Opt) error
	// Merge merges the user changes of persistent paths into the transaction.
	Merge() error
	// UpdateFstab creates or updates the fstab file of the transaction.
	UpdateFstab() error
	// Lock sets the transaction as read-only.
	Lock() error
	// KernelCmdline returns the kernel command line needed to boot into the transaction.
	KernelCmdline() string
	// ActiveSnapshotIDs returns the IDs of the existing snapshots.
	ActiveSnapshotIDs() ([]int, error)

	// Commit closes the transaction. The given cleanup function, if not nil, is executed
	// after the transaction is committed.
	Commit(cleanup func() error) error
	// Rollback aborts the transaction and deletes its associated resources.
	Rollback(error) error
}
