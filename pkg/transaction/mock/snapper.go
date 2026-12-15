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

package mock

import (
	"github.com/suse/elemental/v3/pkg/deployment"
	"github.com/suse/elemental/v3/pkg/transaction"
	"github.com/suse/elemental/v3/pkg/unpack"
)

var _ transaction.Transactioner = (*Transactioner)(nil)
var _ transaction.Transaction = (*Transaction)(nil)

// Transactioner is a mock of transaction.Transactioner, it starts the configured Trans.
type Transactioner struct {
	StartErr error
	Trans    *Transaction
}

func NewTransactioner() *Transactioner {
	return &Transactioner{Trans: &Transaction{}}
}

func (t *Transactioner) Start(_ *deployment.Deployment) (transaction.Transaction, error) {
	if t.StartErr != nil {
		return nil, t.StartErr
	}
	return t.Trans, nil
}

// Transaction is a mock of transaction.Transaction.
type Transaction struct {
	TransID           int
	TransPath         string
	SrcDigest         string
	KernelCmdline     string
	ActiveSnapshotIDs []int
	SyncErr           error
	MergeErr          error
	LockErr           error
	ApplyConfigErr    error
	CommitErr         error
	RollbackErr       error
	ActiveSnapshotErr error
	rollbackCalled    bool
}

func (t *Transaction) ID() int {
	return t.TransID
}

func (t *Transaction) Path() string {
	return t.TransPath
}

func (t *Transaction) SyncImage(imgSrc *deployment.ImageSource, _ ...unpack.Opt) error {
	imgSrc.SetDigest(t.SrcDigest)
	return t.SyncErr
}

func (t *Transaction) Merge() error {
	return t.MergeErr
}

func (t *Transaction) Lock() error {
	return t.LockErr
}

func (t *Transaction) ApplyConfig(config func() error) error {
	if t.ApplyConfigErr != nil {
		return t.ApplyConfigErr
	}
	if config != nil {
		return config()
	}
	return nil
}

func (t *Transaction) Commit(cleanup func() error) error {
	if t.CommitErr != nil {
		return t.CommitErr
	}
	if cleanup != nil {
		return cleanup()
	}
	return nil
}

func (t *Transaction) Rollback(_ error) error {
	t.rollbackCalled = true
	return t.RollbackErr
}

func (t *Transaction) RollbackCalled() bool {
	return t.rollbackCalled
}

func (t *Transaction) GenerateKernelCmdline() string {
	return t.KernelCmdline
}

func (t *Transaction) GetActiveSnapshotIDs() ([]int, error) {
	return t.ActiveSnapshotIDs, t.ActiveSnapshotErr
}
