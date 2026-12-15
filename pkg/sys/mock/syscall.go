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
	"errors"
	"syscall"
)

// FakeSyscall is a test helper method to track calls to syscall
// It can also fail on Chroot command
type Syscall struct {
	chrootHistory []string // Track calls to chroot
	ErrorOnChroot bool
	ErrorOnFlock  bool
	locked        bool // tracks flock was called with syscall.LOCK_SH
}

// Chroot will store the chroot call
// It can return a failure if ErrorOnChroot is true
func (f *Syscall) Chroot(path string) error {
	f.chrootHistory = append(f.chrootHistory, path)
	if f.ErrorOnChroot {
		return errors.New("chroot error")
	}
	return nil
}

func (f *Syscall) Chdir(_ string) error {
	return nil
}

func (f *Syscall) Flock(fd int, how int) error {
	if f.ErrorOnFlock || fd == 0 {
		return errors.New("flock error")
	}

	switch {
	case how&syscall.LOCK_EX != 0 && !f.locked:
		f.locked = true
	case how&syscall.LOCK_UN != 0 && f.locked:
		f.locked = false
	case (how&syscall.LOCK_SH != 0 || how&syscall.LOCK_EX != 0) && f.locked:
		return syscall.EWOULDBLOCK
	}

	return nil
}

// WasChrootCalledWith is a helper method to check if Chroot was called with the given path
func (f *Syscall) WasChrootCalledWith(path string) bool {
	for _, c := range f.chrootHistory {
		if c == path {
			return true
		}
	}
	return false
}
