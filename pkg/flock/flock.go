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

package flock

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"github.com/suse/elemental/v3/pkg/sys"
	"github.com/suse/elemental/v3/pkg/sys/vfs"
)

// DefaultFileLock is the location of the lock marker file. Defined under /run
// to ensure it does not survive a reboot it case it get stale for some reason.
const DefaultFileLock = "/run/elemental/lock.json"

// Marker is the state an in progress of the current process, holds unformatted metadata in case
// some context needs to be exchanged across processes.
type Marker struct {
	// Metadata is a placeholder for additional informative data
	Metadata map[string]any `json:"metadata,omitempty"`

	// PID of the process owning the flock, informative only, liveness is
	// determined by the file lock.
	PID int `json:"pid"`
}

// MarkerLock represents the held marker of an in progress transaction.
type FLock struct {
	path     string
	f        *os.File
	s        *sys.System
	metadata map[string]any
}

type Opt func(f *FLock)

// WithPath sets the path of the file lock to use
func WithPath(path string) Opt {
	return func(f *FLock) {
		f.path = path
	}
}

// WithSystem sets the sys.System abstraction to use
func WithSystem(s *sys.System) Opt {
	return func(f *FLock) {
		f.s = s
	}
}

func WithMetadata(m map[string]any) Opt {
	return func(f *FLock) {
		f.metadata = m
	}
}

// newFlock returns a new FLock instance with the provided options applied
func newFlock(opts ...Opt) (flock *FLock, err error) {
	flock = &FLock{}

	for _, o := range opts {
		o(flock)
	}

	if flock.s == nil {
		flock.s, err = sys.NewSystem()
		if err != nil {
			return nil, fmt.Errorf("initalizing the System abstraction for the FLock instance: %w", err)
		}
	}

	if flock.path == "" {
		flock.path = DefaultFileLock
	}
	err = vfs.MkdirAll(flock.s.FS(), filepath.Dir(flock.path), vfs.DirPerm)
	if err != nil {
		return nil, fmt.Errorf("creating the directory for the file lock: %w", err)
	}

	return flock, nil
}

// AcquireMarker creates the marker file with the given content and holds an exclusive
// flock on it until Release is called
func AcquireMarker(opts ...Opt) (flock *FLock, err error) {
	flock, err = newFlock(opts...)
	if err != nil {
		return nil, err
	}

	f, err := flock.s.FS().OpenFile(flock.path, os.O_CREATE|os.O_RDWR, vfs.FilePerm)
	if err != nil {
		return nil, fmt.Errorf("opening file lock %q: %w", flock.path, err)
	}

	err = flock.s.Syscall().Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, fmt.Errorf("file lock %q is already taken by another process", flock.path)
		}
		return nil, fmt.Errorf("locking file %q: %w", flock.path, err)
	}
	flock.f = f
	defer func() {
		if err != nil {
			err = errors.Join(err, flock.Release())
		}
	}()

	marker := Marker{
		PID:      os.Getpid(),
		Metadata: flock.metadata,
	}
	markerData, err := json.Marshal(marker)
	if err != nil {
		return nil, fmt.Errorf("marshalling file lock %q contents: %w", flock.path, err)
	}

	err = flock.f.Truncate(0)
	if err != nil {
		return nil, fmt.Errorf("truncating file lock %q contents: %w", flock.path, err)
	}

	_, err = flock.f.WriteAt(markerData, 0)
	if err != nil {
		return nil, fmt.Errorf("writing file lock %q contents: %w", flock.path, err)
	}
	err = flock.f.Sync()
	if err != nil {
		return nil, fmt.Errorf("synchronizing file lock %q contents: %w", flock.path, err)
	}

	return flock, nil
}

// Release removes the marker file and drops the lock
func (f *FLock) Release() error {
	if f == nil || f.f == nil {
		return nil
	}

	// Remove before unlocking so a new lock never has its marker removed by us.
	err := f.s.FS().Remove(f.path)
	if errors.Is(err, os.ErrNotExist) {
		err = nil
	}
	// Closing the file drops the flock.
	err = errors.Join(err, f.f.Close())
	f.f = nil
	return err
}

func (f *FLock) Path() string {
	return f.path
}

// ReadMarker returns the marker of the current flock. It returns nil without
// error if there is no marker or if it is stale (not locked by any live process).
func ReadMarker(s *sys.System, path string) (*Marker, error) {
	f, err := s.FS().OpenFile(path, os.O_RDONLY, vfs.FilePerm)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, fmt.Errorf("opening marker '%s': %w", path, err)
	}
	defer f.Close()

	err = s.Syscall().Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB)
	if err == nil {
		// Lock obtained, hence the owner is gone, the marker is stale
		_ = s.Syscall().Flock(int(f.Fd()), syscall.LOCK_UN)
		return nil, nil
	} else if !errors.Is(err, syscall.EWOULDBLOCK) {
		return nil, fmt.Errorf("checking marker lock '%s': %w", path, err)
	}

	m := &Marker{}
	if err = json.NewDecoder(f).Decode(m); err != nil {
		return nil, fmt.Errorf("decoding marker '%s': %w", path, err)
	}
	return m, nil
}
