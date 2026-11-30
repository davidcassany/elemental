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

	"github.com/suse/elemental/v3/pkg/deployment"
	"github.com/suse/elemental/v3/pkg/unpack"
)

// SyncImageContent syncs the given image tree to the given transaction.
func (tc tukitContext) SyncImageContent(imgSrc *deployment.ImageSource, trans *Transaction, opts ...unpack.Opt) (err error) {
	defer func() { err = tc.checkCancelled(err) }()
	if trans.status != started {
		return fmt.Errorf("given transaction '%d' is not started", trans.ID)
	}

	// TODO: unpack the image into trans.Path and set the image digest.
	return fmt.Errorf("syncing image content: %w", errTukitNotImplemented)
}

// Merge performs a three way merge of snapshotted customizable paths.
func (tc tukitContext) Merge(trans *Transaction) (err error) {
	defer func() { err = tc.checkCancelled(err) }()
	if trans.status != started {
		return fmt.Errorf("transaction '%d' is not started", trans.ID)
	}

	// TODO: merge the snapshotted RW volumes, if tukit handles /etc this might be a no-op.
	return fmt.Errorf("merging snapshotted volumes: %w", errTukitNotImplemented)
}

// UpdateFstab updates the fstab file of the transaction.
func (tc tukitContext) UpdateFstab(trans *Transaction) (err error) {
	defer func() { err = tc.checkCancelled(err) }()
	if trans.status != started {
		return fmt.Errorf("transaction '%d' is not started", trans.ID)
	}

	// TODO: create or update trans.Path/etc/fstab.
	return fmt.Errorf("updating fstab: %w", errTukitNotImplemented)
}

// Lock sets the transaction snapshot to read-only mode.
func (tc tukitContext) Lock(trans *Transaction) (err error) {
	defer func() { err = tc.checkCancelled(err) }()
	if trans.status != started {
		return fmt.Errorf("transaction '%d' is not started", trans.ID)
	}

	// TODO: likely a no-op as 'tukit close' sets the snapshot read-only.
	return fmt.Errorf("locking transaction: %w", errTukitNotImplemented)
}

// GenerateKernelCmdline returns the kernel command line for the given transaction.
func (tc tukitContext) GenerateKernelCmdline(trans *Transaction) string {
	// TODO: build the cmdline (root device, rootflags subvol, etc.).
	return ""
}
