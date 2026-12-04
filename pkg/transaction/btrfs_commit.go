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
	"errors"
	"fmt"
)

// Commit closes the current transaction
func (b *btrfsTrans) Commit(cleanup func() error) (err error) {
	defer func() { err = b.checkCancelled(err) }()

	if b.status != started {
		return fmt.Errorf("transaction '%d' is not started", b.id)
	}
	b.s.Logger().Info("Committing transaction")

	b.s.Logger().Info("Creating post-transaction snapshots")
	err = b.createPostSnapshots(b.path)
	if err != nil {
		return fmt.Errorf("creating post transaction snapshots: %w", err)
	}

	b.s.Logger().Info("Setting new default snapshot")
	err = b.backend.commit(b.id, b.path)
	if err != nil {
		return fmt.Errorf("setting new default snapshot: %w", err)
	}
	// Default snapshot is already set, hence from now on the transaction can't be rolledback
	// anymore.
	b.status = committed
	if cleanup != nil {
		b.cleanStack.Push(cleanup)
	}
	b.cleanStack.Push(func() error { return b.snap.Cleanup(b.rootDir, b.maxSnapshots) })

	err = b.cleanStack.Cleanup(err)
	if err != nil {
		b.s.Logger().Error("transaction cleanup procedure failed after committing")
	}
	b.s.Logger().Info("Transaction closed")

	return err
}

// Rollback closes the given in progress transaction by deleting the
// associated resources. This is a cleanup method in case occurs during a transaction.
func (b *btrfsTrans) Rollback(e error) (err error) {
	if b.status == committed {
		b.s.Logger().Warn("cannot rollback a committed transaction")
		return e
	}
	b.s.Logger().Error("Closing transaction due to a failure: %v", e)
	err = b.cleanStack.Cleanup(e)
	err = errors.Join(err, b.backend.abort(b.id, b.path))
	b.status = failed
	return err
}
