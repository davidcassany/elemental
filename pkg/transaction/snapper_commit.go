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
func (sn *snapperTrans) Commit(cleanup func() error) (err error) {
	defer func() { err = sn.checkCancelled(err) }()

	if sn.status != started {
		return fmt.Errorf("transaction '%d' is not started", sn.id)
	}
	sn.s.Logger().Info("Committing transaction")

	sn.s.Logger().Info("Creating post-transaction snapshots")
	err = sn.createPostSnapshots(sn.path)
	if err != nil {
		return fmt.Errorf("creating post transaction snapshots: %w", err)
	}

	sn.s.Logger().Info("Setting new default snapshot")
	err = sn.snap.SetDefault(sn.path, sn.id, map[string]string{updateProgress: ""})
	if err != nil {
		return fmt.Errorf("setting new default snapshot: %w", err)
	}
	// Default snapshot is already set, hence from now on the transaction can't be rolledback
	// anymore.
	sn.status = committed
	if cleanup != nil {
		sn.cleanStack.Push(cleanup)
	}
	sn.cleanStack.Push(func() error { return sn.snap.Cleanup(sn.rootDir, sn.maxSnapshots) })

	err = sn.cleanStack.Cleanup(err)
	if err != nil {
		sn.s.Logger().Error("transaction cleanup procedure failed after committing")
	}
	sn.s.Logger().Info("Transaction closed")

	return err
}

// Rollback closes the given in progress transaction by deleting the
// associated resources. This is a cleanup method in case occurs during a transaction.
func (sn *snapperTrans) Rollback(e error) (err error) {
	if sn.status == committed {
		sn.s.Logger().Warn("cannot rollback a committed transaction")
		return e
	}
	sn.s.Logger().Error("Closing transaction due to a failure: %v", e)
	err = sn.cleanStack.Cleanup(e)
	err = errors.Join(err, sn.snap.DeleteByPath(sn.path))
	sn.status = failed
	return err
}
