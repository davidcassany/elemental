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

// Package tukit is a thin Go wrapper around the tukit binary
// (https://github.com/openSUSE/transactional-update).
package tukit

import (
	"context"
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/suse/elemental/v3/pkg/sys"
)

const binary = "tukit"

// Transaction identifies an open tukit transaction.
type Transaction struct {
	ID   int
	Path string // root of the transaction snapshot
}

type Tukit struct {
	s *sys.System
}

func New(s *sys.System) *Tukit {
	return &Tukit{s: s}
}

// Open starts a new transaction based on the given snapshot. If base is 0 the
// current default snapshot is used.
func (t Tukit) Open(ctx context.Context, base int) (*Transaction, error) {
	args := []string{}
	if base > 0 {
		args = append(args, "--continue="+strconv.Itoa(base))
	}
	args = append(args, "open")
	out, err := t.run(ctx, args...)
	if err != nil {
		return nil, fmt.Errorf("opening transaction: %w", err)
	}
	trans, err := parseOpen(out)
	if err != nil {
		return nil, fmt.Errorf("parsing 'tukit open' output: %w", err)
	}
	return trans, nil
}

// Call runs the given command in a chroot of the transaction snapshot,
// sharing the host namespaces (tukit call).
func (t Tukit) Call(ctx context.Context, trans *Transaction, command string, args ...string) ([]byte, error) {
	return t.runIn(ctx, trans, "call", command, args)
}

// Execute runs the given command in an isolated environment of the transaction
// snapshot (tukit execute).
func (t Tukit) Execute(ctx context.Context, trans *Transaction, command string, args ...string) ([]byte, error) {
	return t.runIn(ctx, trans, "execute", command, args)
}

// Close finalizes the transaction and sets the snapshot as the new default.
func (t Tukit) Close(ctx context.Context, trans *Transaction) error {
	if _, err := t.run(ctx, continueArg(trans), "close"); err != nil {
		return fmt.Errorf("closing transaction %d: %w", trans.ID, err)
	}
	return nil
}

// Abort discards the transaction and its snapshot.
func (t Tukit) Abort(ctx context.Context, trans *Transaction) error {
	if _, err := t.run(ctx, continueArg(trans), "abort"); err != nil {
		return fmt.Errorf("aborting transaction %d: %w", trans.ID, err)
	}
	return nil
}

// Rollback sets the given snapshot as the default one, if id is 0 the
// previous one is used.
func (t Tukit) Rollback(ctx context.Context, id int) error {
	args := []string{"rollback"}
	if id > 0 {
		args = append(args, strconv.Itoa(id))
	}
	if _, err := t.run(ctx, args...); err != nil {
		return fmt.Errorf("rolling back: %w", err)
	}
	return nil
}

func (t Tukit) runIn(ctx context.Context, trans *Transaction, verb, command string, cmdArgs []string) ([]byte, error) {
	args := append([]string{continueArg(trans), verb, command}, cmdArgs...)
	out, err := t.run(ctx, args...)
	if err != nil {
		return out, fmt.Errorf("running '%s' in transaction %d: %w", command, trans.ID, err)
	}
	return out, nil
}

func (t Tukit) run(ctx context.Context, args ...string) ([]byte, error) {
	out, err := t.s.Runner().RunContext(ctx, binary, args...)
	if err != nil {
		return out, fmt.Errorf("%s: %w", strings.TrimSpace(string(out)), err)
	}
	return out, nil
}

func continueArg(trans *Transaction) string {
	return "--continue=" + strconv.Itoa(trans.ID)
}

var openIDRe = regexp.MustCompile(`(?m)^(?:.*\D)?(\d+)\s*$`)

// parseOpen extracts the new transaction ID from the 'tukit open' output
// (the last line holding a number) and derives the snapshot path.
// TODO: verify against the output format of the tukit version in use.
func parseOpen(out []byte) (*Transaction, error) {
	m := openIDRe.FindAllSubmatch(out, -1)
	if len(m) == 0 {
		return nil, fmt.Errorf("no transaction ID found in output %q", strings.TrimSpace(string(out)))
	}
	id, err := strconv.Atoi(string(m[len(m)-1][1]))
	if err != nil {
		return nil, err
	}
	return &Transaction{ID: id, Path: filepath.Join("/.snapshots", strconv.Itoa(id), "snapshot")}, nil
}
