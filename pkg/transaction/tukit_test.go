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

package transaction_test

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/suse/elemental/v3/pkg/log"
	"github.com/suse/elemental/v3/pkg/sys"
	"github.com/suse/elemental/v3/pkg/sys/mounter"
	"github.com/suse/elemental/v3/pkg/sys/vfs"
	"github.com/suse/elemental/v3/pkg/transaction"
)

// partitionMounter emulates the content of mounted partitions, mounting hides the content
// of the mount point and unmounting leaves it empty again. The onMount callback can be
// used to define the content of the partition.
type partitionMounter struct {
	mounter.Interface
	onMount func(target string)
}

func (m *partitionMounter) Mount(source, target, fstype string, options []string) error {
	err := m.Interface.Mount(source, target, fstype, options)
	if err != nil {
		return err
	}
	m.empty(target)
	if m.onMount != nil {
		m.onMount(target)
	}
	return nil
}

func (m *partitionMounter) Unmount(target string) error {
	m.empty(target)
	return m.Interface.Unmount(target)
}

func (m *partitionMounter) empty(target string) {
	entries, _ := tfs.ReadDir(target)
	for _, e := range entries {
		Expect(tfs.RemoveAll(filepath.Join(target, e.Name()))).To(Succeed())
	}
}

var pm *partitionMounter

// initPartitionMounter sets the system to use a partitionMounter on top of the host mocks
func initPartitionMounter() {
	pm = &partitionMounter{Interface: mount}
	system, err := sys.NewSystem(
		sys.WithFS(tfs), sys.WithLogger(log.New(log.WithDiscardAll())), sys.WithSyscall(syscall),
		sys.WithRunner(runner), sys.WithMounter(pm),
	)
	Expect(err).NotTo(HaveOccurred())
	s = system
}

var _ = Describe("TukitTransaction", Label("transaction"), func() {
	// initTukit sets a tukit transactioner on top of the host mocks
	initTukit := func() {
		initPartitionMounter()
		sn = transaction.NewTukitT(ctx, s)
	}
	BeforeEach(func() {
		snapperContextMock()
	})
	AfterEach(func() {
		cleanup()
	})
	Describe("running upgrade transaction", func() {
		const (
			snapshot = "/.snapshots/5/snapshot"
			dataTmp  = "/tmp/elemental_generic"
		)
		var trans transaction.Transaction
		BeforeEach(func() {
			initSnapperUpgrade("/")
			initTukit()
			sideEffects["tukit"] = func(args ...string) ([]byte, error) {
				if slices.Contains(args, "open") {
					return []byte("New snapshot 5\n"), nil
				}
				return runner.ReturnValue, runner.ReturnError
			}
			sideEffects["snapper"] = func(args ...string) ([]byte, error) {
				if slices.Contains(args, "create") {
					return []byte("2\n"), nil
				}
				if slices.Contains(args, "root") && slices.Contains(args, "list") {
					return []byte(upgradeSnapList), nil
				}
				if slices.Contains(args, "etc") && slices.Contains(args, "list") {
					return []byte(etcSnaps), nil
				}
				if slices.Contains(args, "home") && slices.Contains(args, "list") {
					return []byte(homeSnaps), nil
				}
				return runner.ReturnValue, runner.ReturnError
			}

			var err error
			trans, err = sn.Start(d)
			Expect(err).NotTo(HaveOccurred())
			Expect(trans.ID()).To(Equal(5))
			Expect(trans.Path()).To(Equal(snapshot))
			// The transaction is opened by tukit based on the default snapshot
			Expect(runner.MatchMilestones([][]string{
				{"snapper", "--no-dbus", "-c", "root", "--jsonout", "list"},
				{"tukit", "--continue=4", "--description=snapshot from 4", "open"},
				//{"btrfs", "subvolume", "snapshot"},
			})).To(Succeed())
			Expect(runner.IncludesCmds([][]string{
				{"snapper", "--no-dbus", "create"},
			})).NotTo(Succeed())
			runner.ClearCmds()
		})
		It("closes the tukit transaction on commit", func() {
			Expect(trans.Commit(nil)).To(Succeed())
			Expect(runner.MatchMilestones([][]string{
				{"snapper", "--no-dbus", "--root", snapshot, "-c", "etc", "create", "--print-number"},
				{"tukit", "close", "5"},
			})).To(Succeed())
			Expect(runner.IncludesCmds([][]string{
				{"snapper", "--no-dbus", "--root", snapshot, "modify", "--default"},
			})).NotTo(Succeed())
		})
		It("fails to close the tukit transaction", func() {
			sideEffects["tukit"] = func(args ...string) ([]byte, error) {
				return []byte("close failure"), fmt.Errorf("tukit failed")
			}
			err := trans.Commit(nil)
			Expect(err).To(MatchError(ContainSubstring("closing transaction 5")))
		})
		It("aborts the tukit transaction on rollback", func() {
			Expect(trans.Rollback(fmt.Errorf("some error"))).To(MatchError("some error"))
			Expect(runner.IncludesCmds([][]string{{"tukit", "abort", "5"}})).To(Succeed())
			Expect(runner.IncludesCmds([][]string{{"btrfs", "subvolume", "delete"}})).NotTo(Succeed())
		})
		Describe("with snapshotted volumes created", func() {
			BeforeEach(func() {
				Expect(vfs.MkdirAll(tfs, filepath.Join(snapshot, "etc"), vfs.DirPerm)).To(Succeed())
				pm.onMount = func(target string) {
					Expect(vfs.MkdirAll(tfs, filepath.Join(target, ".snapshots/5/snapshot/home"), vfs.DirPerm)).To(Succeed())
				}
			})
			It("deletes the snapshotted volumes before aborting the tukit transaction", func() {
				Expect(trans.Rollback(fmt.Errorf("some error"))).To(MatchError("some error"))
				Expect(runner.MatchMilestones([][]string{
					// nested volume in the system partition, the snapshot has to be writable
					{"btrfs", "property", "set", "-ts", snapshot, "ro", "false"},
					{"btrfs", "subvolume", "delete", "-c", "-R", snapshot + "/etc"},
					// volume in another partition, the snapshot path is not a subvolume
					{"btrfs", "subvolume", "delete", "-c", "-R", dataTmp + "/.snapshots/5/snapshot/home"},
					{"tukit", "abort", "5"},
				})).To(Succeed())
				Expect(runner.IncludesCmds([][]string{
					{"btrfs", "property", "set", "-ts", dataTmp + "/.snapshots/5/snapshot", "ro"},
				})).NotTo(Succeed())
				Expect(vfs.Exists(tfs, dataTmp)).To(BeFalse())
			})
			It("aborts the tukit transaction even if deleting volumes fails", func() {
				sideEffects["btrfs"] = func(args ...string) ([]byte, error) {
					if slices.Contains(args, "delete") && strings.HasSuffix(args[len(args)-1], "/home") {
						return nil, fmt.Errorf("delete failed")
					}
					return runner.ReturnValue, runner.ReturnError
				}
				err := trans.Rollback(fmt.Errorf("some error"))
				Expect(err).To(MatchError(ContainSubstring("deleting subvolume '" + dataTmp + "/.snapshots/5/snapshot/home'")))
				Expect(runner.IncludesCmds([][]string{
					{"btrfs", "subvolume", "delete", "-c", "-R", snapshot + "/etc"},
					{"tukit", "abort", "5"},
				})).To(Succeed())
			})
			It("fails to find the partition of a snapshotted volume", func() {
				sideEffects["lsblk"] = nil
				pm.onMount = func(string) {}
				d.Disks[0].Partitions[2].UUID = "unknown"
				err := trans.Rollback(fmt.Errorf("some error"))
				Expect(err).To(MatchError(ContainSubstring("partition 'unknown' not found")))
				Expect(runner.IncludesCmds([][]string{{"tukit", "abort", "5"}})).To(Succeed())
			})
		})
	})
	Describe("running install transaction", func() {
		It("creates and deletes the first snapshot without tukit", func() {
			initSnapperInstall("/some/root")
			initTukit()
			trans := startInstallTransaction()
			Expect(runner.IncludesCmds([][]string{{"tukit"}})).NotTo(Succeed())

			Expect(trans.Rollback(fmt.Errorf("some error"))).To(MatchError("some error"))
			Expect(runner.IncludesCmds([][]string{{"btrfs", "subvolume", "delete"}})).To(Succeed())
			Expect(runner.IncludesCmds([][]string{{"tukit"}})).NotTo(Succeed())
		})
	})
})
