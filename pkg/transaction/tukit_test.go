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
	"slices"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/suse/elemental/v3/pkg/transaction"
)

var _ = Describe("TukitTransaction", Label("transaction"), func() {
	BeforeEach(func() {
		snapperContextMock()
	})
	AfterEach(func() {
		cleanup()
	})
	Describe("running upgrade transaction", func() {
		var trans transaction.Transaction
		BeforeEach(func() {
			initSnapperUpgrade("/")
			sn = transaction.NewTukitT(ctx, s)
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
			Expect(trans.Path()).To(Equal("/.snapshots/5/snapshot"))
			// The transaction is opened by tukit based on the default snapshot
			Expect(runner.MatchMilestones([][]string{
				{"snapper", "--no-dbus", "-c", "root", "--jsonout", "list"},
				{"tukit", "--continue=4", "--description=snapshot from 4", "open"},
				{"btrfs", "subvolume", "snapshot"},
			})).To(Succeed())
			Expect(runner.IncludesCmds([][]string{
				{"snapper", "--no-dbus", "create"},
			})).NotTo(Succeed())
			runner.ClearCmds()
		})
		It("closes the tukit transaction on commit", func() {
			Expect(trans.Commit(nil)).To(Succeed())
			Expect(runner.MatchMilestones([][]string{
				{"snapper", "--no-dbus", "--root", "/.snapshots/5/snapshot", "-c", "etc", "create", "--print-number"},
				{"tukit", "close", "5"},
			})).To(Succeed())
			Expect(runner.IncludesCmds([][]string{
				{"snapper", "--no-dbus", "--root", "/.snapshots/5/snapshot", "modify", "--default"},
			})).NotTo(Succeed())
		})
		It("fails to close the tukit transaction", func() {
			sideEffects["tukit"] = func(args ...string) ([]byte, error) {
				return []byte("close failure"), fmt.Errorf("tukit failed")
			}
			err := trans.Commit(nil)
			Expect(err).To(MatchError(ContainSubstring("setting new default snapshot: closing transaction 5")))
		})
		It("aborts the tukit transaction on rollback", func() {
			Expect(trans.Rollback(fmt.Errorf("some error"))).To(MatchError("some error"))
			Expect(runner.IncludesCmds([][]string{{"tukit", "abort", "5"}})).To(Succeed())
			Expect(runner.IncludesCmds([][]string{{"btrfs", "subvolume", "delete"}})).NotTo(Succeed())
		})
	})
	Describe("running install transaction", func() {
		It("creates and deletes the first snapshot without tukit", func() {
			initSnapperInstall("/some/root")
			sn = transaction.NewTukitT(ctx, s)
			trans := startInstallTransaction()
			Expect(runner.IncludesCmds([][]string{{"tukit"}})).NotTo(Succeed())

			Expect(trans.Rollback(fmt.Errorf("some error"))).To(MatchError("some error"))
			Expect(runner.IncludesCmds([][]string{{"btrfs", "subvolume", "delete"}})).To(Succeed())
			Expect(runner.IncludesCmds([][]string{{"tukit"}})).NotTo(Succeed())
		})
	})
})
