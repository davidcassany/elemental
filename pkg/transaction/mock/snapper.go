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

package mock

import (
	"github.com/suse/elemental/v3/pkg/deployment"
	"github.com/suse/elemental/v3/pkg/transaction"
	"github.com/suse/elemental/v3/pkg/unpack"
)

// Transactioner is a transaction.Transactioner mock, it starts the configured Trans.
type Transactioner struct {
	StartErr error
	Trans    *Transaction
}

var _ transaction.Transactioner = (*Transactioner)(nil)

func NewTransactioner() *Transactioner {
	return &Transactioner{Trans: &Transaction{}}
}

func (t Transactioner) Start(_ deployment.Deployment) (transaction.Transaction, error) {
	if t.StartErr != nil {
		return nil, t.StartErr
	}
	return t.Trans, nil
}

// Transaction is a transaction.Transaction mock. Errors set on it are returned by the
// corresponding method.
type Transaction struct {
	TransID        int
	TransPath      string
	SrcDigest      string
	KernelCmd      string
	ActiveIDs      []int
	SyncError      error
	MergeError     error
	FstabError     error
	LockError      error
	CommitErr      error
	RollbackErr    error
	rollbackCalled bool
}

var _ transaction.Transaction = (*Transaction)(nil)

func (t *Transaction) ID() int {
	return t.TransID
}

func (t *Transaction) Path() string {
	return t.TransPath
}

func (t *Transaction) SyncImageContent(imgSrc *deployment.ImageSource, _ ...unpack.Opt) error {
	imgSrc.SetDigest(t.SrcDigest)
	return t.SyncError
}

func (t *Transaction) Merge() error {
	return t.MergeError
}

func (t *Transaction) UpdateFstab() error {
	return t.FstabError
}

func (t *Transaction) Lock() error {
	return t.LockError
}

func (t *Transaction) KernelCmdline() string {
	return t.KernelCmd
}

func (t *Transaction) ActiveSnapshotIDs() ([]int, error) {
	return t.ActiveIDs, nil
}

func (t *Transaction) Commit(_ func() error) error {
	return t.CommitErr
}

func (t *Transaction) Rollback(_ error) error {
	t.rollbackCalled = true
	return t.RollbackErr
}

func (t *Transaction) RollbackCalled() bool {
	return t.rollbackCalled
}
