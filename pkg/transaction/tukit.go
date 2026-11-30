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

	"github.com/suse/elemental/v3/pkg/cleanstack"
	"github.com/suse/elemental/v3/pkg/deployment"
	"github.com/suse/elemental/v3/pkg/sys"
)

// errTukitNotImplemented is returned by the not yet implemented parts of the tukit transaction.
var errTukitNotImplemented = errors.New("not implemented")

type tukitContext struct {
	ctx        context.Context
	s          *sys.System
	partitions deployment.Partitions
	cleanStack *cleanstack.CleanStack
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
}

// NewTukit returns a tukit based transaction implementation.
func NewTukit(ctx context.Context, s *sys.System) Interface {
	return &tukitT{
		tukitContext: tukitContext{
			ctx:        ctx,
			s:          s,
			cleanStack: cleanstack.NewCleanStack(),
		},
	}
}

// Init checks the initial tukit configuration and sets it up if needed.
func (t *tukitT) Init(d deployment.Deployment) (uh UpgradeHelper, err error) {
	defer func() { err = t.checkCancelled(err) }()

	for _, disk := range d.Disks {
		t.partitions = append(t.partitions, disk.Partitions...)
	}

	// TODO: probe the host (system partition, current and default snapshot IDs)
	// and initialize the root volumes if this is a fresh install.
	return t.tukitContext, nil
}

// Start opens a new tukit transaction and returns the work in progress transaction object.
func (t *tukitT) Start() (trans *Transaction, err error) {
	defer func() { err = t.checkCancelled(err) }()

	t.s.Logger().Info("Starting a tukit transaction")

	// TODO: run 'tukit open' (parse the new snapshot ID, build the snapshot path)
	// and prepare the extra partitions/RW volumes on top of the new snapshot.
	return nil, fmt.Errorf("starting tukit transaction: %w", errTukitNotImplemented)
}

// Commit closes the given transaction.
func (t *tukitT) Commit(trans *Transaction, cleanup func() error) (err error) {
	defer func() { err = t.checkCancelled(err) }()

	if trans.status != started {
		return fmt.Errorf("transaction '%d' is not started", trans.ID)
	}

	// TODO: run 'tukit close', set trans.status = committed and run the clean stack.
	return fmt.Errorf("committing tukit transaction: %w", errTukitNotImplemented)
}

// Rollback aborts the given in progress transaction and deletes its associated resources.
func (t *tukitT) Rollback(trans *Transaction, e error) (err error) {
	if trans.status == committed {
		t.s.Logger().Warn("cannot rollback a committed transaction")
		return e
	}
	t.s.Logger().Error("Closing transaction due to a failure: %v", e)
	err = t.cleanStack.Cleanup(e)
	// TODO: run 'tukit abort' for the given transaction.
	trans.status = failed
	return err
}

// GetActiveSnapshotIDs returns the IDs of the existing snapshots.
func (t *tukitT) GetActiveSnapshotIDs() ([]int, error) {
	// TODO: list snapshots via tukit/snapper.
	return nil, fmt.Errorf("listing snapshots: %w", errTukitNotImplemented)
}
