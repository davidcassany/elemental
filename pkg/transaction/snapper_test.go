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

package transaction_test

import (
	"fmt"
	"path/filepath"
	"slices"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/suse/elemental/v3/pkg/btrfs"
	sysrunner "github.com/suse/elemental/v3/pkg/sys/runner"
	"github.com/suse/elemental/v3/pkg/sys/vfs"
	"github.com/suse/elemental/v3/pkg/transaction"
)

const snapperStatus = `{
-..... /etc/deletedFile
+..... /etc/createdFile
c..... /etc/modifiedFile
....x. /etc/relabelledFile
c..... /etc/.snapshots/4/info.xml
`

var _ = Describe("SnapperTransaction", Label("transaction"), func() {
	var root string
	BeforeEach(func() {
		snapperContextMock()
	})
	AfterEach(func() {
		cleanup()
	})
	Describe("running install transaction", func() {
		BeforeEach(func() {
			root = "/some/root"
			initSnapperInstall(root)
		})
		Describe("transaction started", func() {
			var trans transaction.Transaction
			BeforeEach(func() {
				trans = startInstallTransaction()
			})
			It("commits the current transaction", func() {
				sideEffects["snapper"] = func(args ...string) ([]byte, error) {
					if slices.Contains(args, "create") {
						return []byte("2\n"), nil
					}
					if slices.Contains(args, "list") {
						return []byte(installSnapList), nil
					}
					return runner.ReturnValue, runner.ReturnError
				}
				Expect(trans.Commit(nil)).To(Succeed())
				Expect(runner.MatchMilestones([][]string{
					{"snapper", "--no-dbus", "--root", "/some/root/@/.snapshots/1/snapshot", "modify", "--default"},
				})).To(Succeed())
			})
			It("commit fails if the callback returns error", func() {
				commitCallback := func() error {
					return fmt.Errorf("commit callback failed")
				}
				sideEffects["snapper"] = func(args ...string) ([]byte, error) {
					if slices.Contains(args, "create") {
						return []byte("2\n"), nil
					}
					if slices.Contains(args, "list") {
						return []byte(installSnapList), nil
					}
					return runner.ReturnValue, runner.ReturnError
				}
				Expect(trans.Commit(commitCallback)).To(MatchError(ContainSubstring("commit callback failed")))
			})
			It("commits a transaction with error if context is cancelled", func() {
				sideEffects["snapper"] = func(args ...string) ([]byte, error) {
					if slices.Contains(args, "create") {
						return []byte("2\n"), nil
					}
					if slices.Contains(args, "list") {
						return []byte(installSnapList), nil
					}
					return runner.ReturnValue, runner.ReturnError
				}
				cancel()
				err := trans.Commit(nil)
				Expect(err).To(HaveOccurred())
				Expect(err).To(MatchError("context canceled"))
				Expect(runner.MatchMilestones([][]string{
					{"snapper", "--no-dbus", "--root", "/some/root/@/.snapshots/1/snapshot", "modify", "--default"},
				})).To(Succeed())
			})
			It("fails to set default snapshot", func() {
				sideEffects["snapper"] = func(args ...string) ([]byte, error) {
					if slices.Contains(args, "create") {
						return []byte("2\n"), nil
					}
					if slices.Contains(args, "--default") {
						return []byte("error setting default\n"), fmt.Errorf("failed setting default")
					}
					return runner.ReturnValue, runner.ReturnError
				}
				err = trans.Commit(nil)
				Expect(err).To(HaveOccurred())
				Expect(err).To(MatchError("setting new default snapshot: failed setting default"))
			})
			It("fails to commit a transaction that is not started", func() {
				sideEffects["snapper"] = func(args ...string) ([]byte, error) {
					if slices.Contains(args, "create") {
						return []byte("2\n"), nil
					}
					if slices.Contains(args, "list") {
						return []byte(installSnapList), nil
					}
					return runner.ReturnValue, runner.ReturnError
				}
				Expect(trans.Commit(nil)).To(Succeed())
				err := trans.Commit(nil)
				Expect(err).To(HaveOccurred())
				Expect(err).To(MatchError("transaction '1' is not started"))
			})
		})
		It("returns error if context is cancelled", func() {
			sideEffects["snapper"] = func(args ...string) ([]byte, error) {
				if slices.Contains(args, "create") {
					return []byte("1\n"), nil
				}
				return runner.ReturnValue, runner.ReturnError
			}
			cancel()
			_, err = sn.Start(d)

			Expect(err).To(HaveOccurred())
			Expect(err).To(MatchError("context canceled"))
			//Expect(runner.MatchMilestones([][]string{
			//	{"btrfs", "subvolume", "create"},
			//})).To(Succeed())
			Expect(mount.IsMountPoint("/some/root/@/.snapshots/1/snapshot/var")).To(BeTrue())
		})
		// It("fails to create etc subvolume", func() {
		// 	sideEffects["btrfs"] = func(args ...string) ([]byte, error) {
		// 		if slices.Contains(args, "/some/root/@/.snapshots/1/snapshot/etc") {
		// 			return []byte{}, fmt.Errorf("failed creating /etc")
		// 		}
		// 		return runner.ReturnValue, runner.ReturnError
		// 	}
		// 	_, err = sn.Start(d)

		// 	Expect(err).To(HaveOccurred())
		// 	Expect(err.Error()).To(ContainSubstring("preparing partitions: creating snapshotted subvolume '/etc': creating subvolume"))
		// 	Expect(err.Error()).To(ContainSubstring("failed creating /etc"))
		// 	Expect(runner.MatchMilestones([][]string{
		// 		{"btrfs", "subvolume", "create"},
		// 		{"btrfs", "property", "set", "-ts", "/some/root/@/.snapshots/1/snapshot", "ro", "false"},
		// 		{"btrfs", "subvolume", "delete", "-c", "-R"},
		// 	})).To(Succeed())
		// })
	})
	Describe("running upgrade transaction", func() {
		var trans transaction.Transaction
		BeforeEach(func() {
			root = "/"
			initSnapperUpgrade(root)
		})
		Describe("starts an upgrade transaction", func() {
			BeforeEach(func() {
				trans = startUpgradeTransaction()
			})
			It("commits a transaction", func() {
				sideEffects["snapper"] = func(args ...string) ([]byte, error) {
					if slices.Contains(args, "create") {
						if slices.Contains(args, "etc") || slices.Contains(args, "home") {
							return []byte("2\n"), nil
						}
					}
					if slices.Contains(args, "list") {
						return []byte(installSnapList), nil
					}
					return runner.ReturnValue, runner.ReturnError
				}
				Expect(trans.Commit(nil)).To(Succeed())
				Expect(runner.MatchMilestones([][]string{
					{"snapper", "--no-dbus", "--root", "/.snapshots/5/snapshot", "modify", "--default"},
				})).To(Succeed())
			})
		})
		It("it fails to start a transaction if it does not find previous snapshotted volumes", func() {
			sideEffects["snapper"] = func(args ...string) ([]byte, error) {
				if slices.Contains(args, "create") {
					return []byte("5\n"), nil
				}
				if slices.Contains(args, "root") && slices.Contains(args, "list") {
					return []byte(upgradeSnapList), nil
				}
				return runner.ReturnValue, runner.ReturnError
			}
			trans, err = sn.Start(d)
			Expect(err).To(HaveOccurred())
			Expect(err).To(MatchError("preparing partitions: creating snapshotted subvolume '/etc': " +
				"creating volume with merge: listing snapshots for rw volume '/etc': " +
				"unmarshalling snapshots: unexpected end of JSON input"))
			Expect(runner.MatchMilestones([][]string{
				{"snapper", "--no-dbus", "--root", "/.snapshots/4/snapshot", "-c", "etc", "--jsonout", "list"},
			})).To(Succeed())
		})
	})
	It("fails to start snapper transaction if it can't list snapshots", func() {
		Expect(mount.Mount("/dev/sda2", "/", "", []string{"ro", "subvol=@/.snapshots/4/snapshot"})).To(Succeed())
		sideEffects["lsblk"] = func(args ...string) ([]byte, error) {
			return []byte(lsblkJson), nil
		}
		sn = transaction.NewSnapperT(ctx, s)
		_, err = sn.Start(d)
		Expect(err).To(HaveOccurred())
		Expect(err).To(MatchError("determining snapshots state: listing snapshots: " +
			"unmarshalling snapshots: unexpected end of JSON input"))
		Expect(runner.CmdsMatch([][]string{
			{"lsblk", "-p", "-b", "-n", "-J", "--output"},
			{"snapper", "--no-dbus", "-c", "root", "--jsonout", "list"},
		})).To(Succeed())
	})
	It("fails to start snapper transaction if it does not detect partitions", func() {
		sn = transaction.NewSnapperT(ctx, s)
		_, err = sn.Start(d)
		Expect(err).To(HaveOccurred())
		Expect(err).To(MatchError("determining snapshots state: probing host partitions: unexpected end of JSON input"))
		Expect(runner.CmdsMatch([][]string{{
			"lsblk", "-p", "-b", "-n", "-J", "--output",
		}})).To(Succeed())
	})
	It("returns error if context is cancelled", func() {
		mount.Mount("/dev/sda2", "/some/root", "", []string{"subvol=@"})
		sideEffects["lsblk"] = func(args ...string) ([]byte, error) {
			return []byte(lsblkJson), nil
		}
		sn = transaction.NewSnapperT(ctx, s)
		cancel()
		_, err = sn.Start(d)
		Expect(err).To(HaveOccurred())
		Expect(err).To(MatchError("context canceled"))
		Expect(runner.MatchMilestones([][]string{
			{"lsblk", "-p", "-b", "-n", "-J", "--output"},
			{"/usr/lib/snapper/installation-helper", "--root-prefix", "/some/root"},
		})).To(Succeed())
	})
})

var _ = Describe("SnapperTransaction operations", Label("transaction"), func() {
	var root string
	var trans transaction.Transaction
	BeforeEach(func() {
		snapperContextMock()
	})
	AfterEach(func() {
		cleanup()
	})
	Describe("an install transaction", func() {
		// seedInstallMergeFS lays down the snapper config templates required to merge
		// the install transaction.
		seedInstallMergeFS := func() {
			snapshotP := ".snapshots/1/snapshot"
			snTemplate := "/usr/share/snapper/config-templates/default"
			snSysConf := filepath.Join(root, btrfs.TopSubVol, snapshotP, "/etc/sysconfig/snapper")
			template := filepath.Join(root, btrfs.TopSubVol, snapshotP, snTemplate)
			configsDir := filepath.Join(root, btrfs.TopSubVol, snapshotP, "/etc/snapper/configs")

			Expect(vfs.MkdirAll(tfs, configsDir, vfs.DirPerm)).To(Succeed())
			Expect(vfs.MkdirAll(tfs, filepath.Dir(template), vfs.DirPerm)).To(Succeed())
			Expect(tfs.WriteFile(template, []byte{}, vfs.FilePerm)).To(Succeed())
			Expect(vfs.MkdirAll(tfs, filepath.Dir(snSysConf), vfs.DirPerm)).To(Succeed())
			Expect(tfs.WriteFile(snSysConf, []byte{}, vfs.FilePerm)).To(Succeed())
		}

		BeforeEach(func() {
			root = "/some/root"
			initSnapperInstall(root)
			trans = startInstallTransaction()
		})
		It("Syncs the source image", func() {
			Expect(trans.SyncImage(imgsrc)).To(Succeed())
			Expect(runner.CmdsMatch([][]string{
				{"rsync", "--info=progress2", "--human-readable"},
			})).To(Succeed())
		})
		It("fails to sync the source image", func() {
			sideEffects["rsync"] = func(args ...string) ([]byte, error) {
				return []byte{}, fmt.Errorf("rsync error")
			}
			err := trans.SyncImage(imgsrc)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("unpacking image to "))
			Expect(err.Error()).To(ContainSubstring("rsync error"))
			Expect(runner.CmdsMatch([][]string{
				{"rsync", "--info=progress2", "--human-readable"},
			})).To(Succeed())
		})
		It("configures snapper and merges RW volumes", func() {
			seedInstallMergeFS()

			sideEffects["snapper"] = func(args ...string) ([]byte, error) {
				if slices.Contains(args, "create") {
					return []byte("2\n"), nil
				}
				return []byte{}, nil
			}

			Expect(trans.Merge()).To(Succeed())
			// Snapper configuration is done before merging
			Expect(runner.MatchMilestones([][]string{
				{"snapper", "--no-dbus", "-c", "etc", "create-config", "--fstype", "btrfs", "/etc"},
				{"snapper", "--no-dbus", "-c", "etc", "create", "--print-number"},
				{"snapper", "--no-dbus", "-c", "home", "create-config", "--fstype", "btrfs", "/home"},
				{"snapper", "--no-dbus", "-c", "home", "create", "--print-number"},
			})).To(Succeed())
			// No merge is executed on first (install) transaction
			Expect(runner.MatchMilestones([][]string{
				{"rsync"},
			})).NotTo(Succeed())
		})
		It("fails to create snapper configuration if templates are not found", func() {
			err = trans.Merge()
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("configuring snapper: setting root configuration: " +
				"finding default snapper configuration template: failed to find file matching"))
		})
		It("creates fstab", func() {
			seedInstallMergeFS()
			sideEffects["snapper"] = func(args ...string) ([]byte, error) {
				if slices.Contains(args, "create") {
					return []byte("2\n"), nil
				}
				return []byte{}, nil
			}

			fstab := filepath.Join(trans.Path(), transaction.FstabFile)
			ok, _ := vfs.Exists(tfs, fstab)
			Expect(ok).To(BeFalse())
			Expect(trans.Merge()).To(Succeed())
			ok, _ = vfs.Exists(tfs, fstab)
			Expect(ok).To(BeTrue())
			data, err := tfs.ReadFile(fstab)
			Expect(err).NotTo(HaveOccurred())
			Expect(string(data)).To(Not(ContainSubstring("PARTUUID=d7dd841f-aeaa-4fe3-a383-8913f4e8d4de")))
		})
		It("fails to write the fstab file", func() {
			seedInstallMergeFS()
			sideEffects["snapper"] = func(args ...string) ([]byte, error) {
				if slices.Contains(args, "create") {
					return []byte("2\n"), nil
				}
				return []byte{}, nil
			}
			// A directory at the fstab path makes the fstab update fail
			Expect(vfs.MkdirAll(tfs, filepath.Join(trans.Path(), transaction.FstabFile), vfs.DirPerm)).To(Succeed())

			err := trans.Merge()
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("setting fstab file"))
		})
		It("locks the current transaction", func() {
			Expect(trans.Lock()).To(Succeed())
			Expect(runner.CmdsMatch([][]string{
				{"snapper", "--no-dbus", "--root", "/some/root/@/.snapshots/1/snapshot", "modify", "--read-only"},
			})).To(Succeed())
		})
		It("fails to lock the current transaction", func() {
			sideEffects["snapper"] = func(args ...string) ([]byte, error) {
				return []byte{}, fmt.Errorf("snapper error")
			}
			err := trans.Lock()
			Expect(err).To(HaveOccurred())
			Expect(err).To(MatchError("configuring new snapshot as read-only: snapper error"))
			Expect(runner.CmdsMatch([][]string{
				{"snapper", "--no-dbus", "--root", "/some/root/@/.snapshots/1/snapshot", "modify", "--read-only"},
			})).To(Succeed())
		})
	})
	Describe("an upgrade transaction", func() {
		// seedUpgradeMergeFS lays down the snapper config templates, status
		// files, and the old/modified/new /etc trees the merge logic reads.
		// Returns the /etc merge so callers can assert on its New tree.
		//
		// The snapper status fixture reports four /etc entries: a created,
		// a modified, a deleted, and an xattr-only (relabelled) file. The
		// old and new stock trees are seeded so per-file merge.FileChange
		// lookups see realistic content:
		//   - modifiedFile: in old and new with different content (OS delta)
		//   - deletedFile:  in old and new (OS keeps a differing version)
		//   - relabelledFile: xattr-only user diff, filtered out
		//   - createdFile:  absent from old and new (user added it fresh)
		//   - .snapshots/4/info.xml: in old and new with different content (would
		//     be an OS-delta conflict if not skipped as snapper metadata)
		seedUpgradeMergeFS := func() *transaction.Merge {
			snapshotP := ".snapshots/5/snapshot"
			snTemplate := "/usr/share/snapper/config-templates/default"
			snSysConf := filepath.Join(root, snapshotP, "/etc/sysconfig/snapper")
			template := filepath.Join(root, snapshotP, snTemplate)
			configsDir := filepath.Join(root, snapshotP, "/etc/snapper/configs")
			snapshotP1 := ".snapshots/1/snapshot"
			snapshotP5 := ".snapshots/5/snapshot"
			newEtc := filepath.Join(root, snapshotP, "etc")
			newHome := filepath.Join(root, snapshotP, "home")
			etcStatus := "/tmp/snapStatus/snap_status_etc"
			homeStatus := "/tmp/snapStatus/snap_status_home"

			Expect(vfs.MkdirAll(tfs, configsDir, vfs.DirPerm)).To(Succeed())
			Expect(vfs.MkdirAll(tfs, filepath.Dir(template), vfs.DirPerm)).To(Succeed())
			Expect(tfs.WriteFile(template, []byte{}, vfs.FilePerm)).To(Succeed())
			Expect(vfs.MkdirAll(tfs, filepath.Dir(snSysConf), vfs.DirPerm)).To(Succeed())
			Expect(tfs.WriteFile(snSysConf, []byte{}, vfs.FilePerm)).To(Succeed())
			Expect(vfs.MkdirAll(tfs, filepath.Dir(etcStatus), vfs.DirPerm)).To(Succeed())
			Expect(tfs.WriteFile(etcStatus, []byte(snapperStatus), vfs.FilePerm)).To(Succeed())
			Expect(tfs.WriteFile(homeStatus, []byte{}, vfs.FilePerm)).To(Succeed())

			// The merge trees are not exposed by the transaction, hence they are
			// derived from the known snapshots layout: stock snapshot 1 and
			// pre-transaction snapshot 5 of the volumes under snapshot 4.
			etcRoot := filepath.Join(root, ".snapshots/4/snapshot")
			homeRoot := "/tmp/elemental_generic/.snapshots/4/snapshot"
			etcMerge := &transaction.Merge{
				Old:      filepath.Join(etcRoot, "etc", snapshotP1),
				Modified: filepath.Join(etcRoot, "etc", snapshotP5),
				New:      newEtc,
			}
			homeMerge := &transaction.Merge{
				Old:      filepath.Join(homeRoot, "home", snapshotP1),
				Modified: filepath.Join(homeRoot, "home", snapshotP5),
				New:      newHome,
			}

			// Customized files (the modified tree rsync copies from).
			Expect(vfs.MkdirAll(tfs, etcMerge.Modified, vfs.DirPerm)).To(Succeed())
			Expect(tfs.WriteFile(filepath.Join(etcMerge.Modified, "createdFile"), []byte("custom created file"), vfs.FilePerm)).To(Succeed())
			Expect(tfs.WriteFile(filepath.Join(etcMerge.Modified, "modifiedFile"), []byte("custom modified file"), vfs.FilePerm)).To(Succeed())
			Expect(tfs.WriteFile(filepath.Join(etcMerge.Modified, "relabelledFile"), []byte("custom relabelled file"), vfs.FilePerm)).To(Succeed())
			Expect(tfs.WriteFile(filepath.Join(etcMerge.Modified, "unmodifiedFile"), []byte("non modified file"), vfs.FilePerm)).To(Succeed())
			Expect(vfs.MkdirAll(tfs, homeMerge.Modified, vfs.DirPerm)).To(Succeed())

			// Old stock (the pre-upgrade /etc baseline).
			Expect(vfs.MkdirAll(tfs, etcMerge.Old, vfs.DirPerm)).To(Succeed())
			Expect(tfs.WriteFile(filepath.Join(etcMerge.Old, "modifiedFile"), []byte("old defaults modified file"), vfs.FilePerm)).To(Succeed())
			Expect(tfs.WriteFile(filepath.Join(etcMerge.Old, "deletedFile"), []byte("old deletedFile content"), vfs.FilePerm)).To(Succeed())
			Expect(tfs.WriteFile(filepath.Join(etcMerge.Old, "relabelledFile"), []byte("relabelled file content"), vfs.FilePerm)).To(Succeed())
			Expect(vfs.MkdirAll(tfs, filepath.Join(etcMerge.Old, ".snapshots/4"), vfs.DirPerm)).To(Succeed())
			Expect(tfs.WriteFile(filepath.Join(etcMerge.Old, ".snapshots/4/info.xml"), []byte("old snapshot metadata"), vfs.FilePerm)).To(Succeed())
			Expect(vfs.MkdirAll(tfs, homeMerge.Old, vfs.DirPerm)).To(Succeed())

			// New defaults already unpacked into the new snapshot tree.
			Expect(vfs.MkdirAll(tfs, newEtc, vfs.DirPerm)).To(Succeed())
			Expect(tfs.WriteFile(filepath.Join(newEtc, "deletedFile"), []byte("to be deleted file"), vfs.FilePerm)).To(Succeed())
			Expect(tfs.WriteFile(filepath.Join(newEtc, "modifiedFile"), []byte("new defaults modified file"), vfs.FilePerm)).To(Succeed())
			Expect(tfs.WriteFile(filepath.Join(newEtc, "relabelledFile"), []byte("new defaults relabelled file"), vfs.FilePerm)).To(Succeed())
			Expect(tfs.WriteFile(filepath.Join(newEtc, "unmodifiedFile"), []byte("new defaults non modified file"), vfs.FilePerm)).To(Succeed())
			Expect(vfs.MkdirAll(tfs, filepath.Join(newEtc, ".snapshots/4"), vfs.DirPerm)).To(Succeed())
			Expect(tfs.WriteFile(filepath.Join(newEtc, ".snapshots/4/info.xml"), []byte("new snapshot metadata"), vfs.FilePerm)).To(Succeed())
			Expect(vfs.MkdirAll(tfs, newHome, vfs.DirPerm)).To(Succeed())

			return etcMerge
		}

		BeforeEach(func() {
			root = "/"
			initSnapperUpgrade(root)
			trans = startUpgradeTransaction()
		})
		It("configures snapper and merges RW volumes", func() {
			// Run a real rsync process to check the content merge works as
			// intended (byte-for-byte precedence of customizations).
			realRunner := sysrunner.NewRunner()
			sideEffects["rsync"] = func(args ...string) ([]byte, error) {
				return realRunner.Run("rsync", args...)
			}

			etcMerge := seedUpgradeMergeFS()

			Expect(trans.Merge()).To(Succeed())

			Expect(runner.MatchMilestones([][]string{
				{"snapper", "--no-dbus", "-c", "etc", "create-config", "--fstype", "btrfs", "/etc"},
				{"snapper", "--no-dbus", "-c", "etc", "create", "--print-number"},
				{"snapper", "--no-dbus", "-c", "home", "create-config", "--fstype", "btrfs", "/home"},
				{"snapper", "--no-dbus", "-c", "home", "create", "--print-number"},
				{
					"snapper", "--no-dbus", "--root", "/.snapshots/4/snapshot", "-c", "etc",
					"status", "--output", "/tmp/snapStatus/snap_status_etc", "1..5",
				},
				{"rsync"},
				{
					"snapper", "--no-dbus", "--root", "/tmp/elemental_generic/.snapshots/4/snapshot",
					"-c", "home", "status", "--output", "/tmp/snapStatus/snap_status_home", "1..5",
				},
				{"rsync"},
			})).To(Succeed())

			// Verify customizations take precendence over new defaults
			Expect(tfs.ReadFile(filepath.Join(etcMerge.New, "modifiedFile"))).To(Equal([]byte("custom modified file")))
			Expect(tfs.ReadFile(filepath.Join(etcMerge.New, "createdFile"))).To(Equal([]byte("custom created file")))

			// Verify files modifying only extended attributes are ignored
			Expect(tfs.ReadFile(filepath.Join(etcMerge.New, "relabelledFile"))).To(Equal([]byte("new defaults relabelled file")))

			// Verify deleted files have also precedence over new defaults
			Expect(vfs.Exists(tfs, filepath.Join(etcMerge.New, "deletedFile"))).To(BeFalse())

			// Verify unmodified files are not copied over
			Expect(tfs.ReadFile(filepath.Join(etcMerge.New, "unmodifiedFile"))).To(Equal([]byte("new defaults non modified file")))
		})
		It("detects and reports merge conflicts", func() {
			// No real rsync override here: conflict detection runs before
			// rsync and is independent of it, so the default mock (which
			// succeeds) keeps this test platform-independent.
			_ = seedUpgradeMergeFS()

			Expect(trans.Merge()).To(Succeed())

			logs := logBuf.String()
			Expect(logs).To(ContainSubstring("Merge conflicts detected for /etc (2 file(s))"))
			Expect(logs).To(ContainSubstring("/deletedFile — user: deleted, OS: modified"),
				"user-deleted while the new image still ships a differing version")
			Expect(logs).To(ContainSubstring("/modifiedFile — user: modified, OS: modified"),
				"touched by both sides (user modification vs OS content change)")
			Expect(logs).NotTo(ContainSubstring("/createdFile"),
				"absent from old and new, so it has no OS delta")
			Expect(logs).NotTo(ContainSubstring("/relabelledFile"),
				"filtered out (xattr only)")
			Expect(logs).NotTo(ContainSubstring(".snapshots/4/info.xml"),
				"snapper metadata under .snapshots is skipped even with an OS delta")
			Expect(logs).NotTo(ContainSubstring("Merge conflicts detected for /home"),
				"/home was empty status, so no conflicts to report")
		})
		It("updates fstab", func() {
			_ = seedUpgradeMergeFS()
			fstab := filepath.Join(root, ".snapshots/5/snapshot/etc/fstab")
			Expect(tfs.WriteFile(fstab, []byte("PARTUUID=dafsd  /etc  btrfs defaults... 0 0"), vfs.FilePerm)).To(Succeed())
			Expect(trans.Merge()).To(Succeed())
			data, err := tfs.ReadFile(fstab)
			Expect(err).NotTo(HaveOccurred())
			Expect(string(data)).To(ContainSubstring("subvol=@/.snapshots/5/snapshot/etc"))
			Expect(string(data)).To(Not(ContainSubstring("PARTUUID=d7dd841f-aeaa-4fe3-a383-8913f4e8d4de")))
		})
	})
})

var _ = Describe("SnapperTransaction rollback", Label("transaction"), func() {
	const (
		snapshot = "/.snapshots/5/snapshot"
		dataTmp  = "/tmp/elemental_generic"
	)
	var trans transaction.Transaction
	BeforeEach(func() {
		snapperContextMock()
		initSnapperUpgrade("/")
		initPartitionMounter()
		sn = transaction.NewSnapperT(ctx, s)
		trans = startUpgradeTransaction()
		// Snapshotted volume created in a partition other than the system one
		pm.onMount = func(target string) {
			Expect(vfs.MkdirAll(tfs, filepath.Join(target, ".snapshots/5/snapshot/home"), vfs.DirPerm)).To(Succeed())
		}
	})
	AfterEach(func() {
		cleanup()
	})
	It("deletes the snapshot and the snapshotted volumes in other partitions", func() {
		Expect(trans.Rollback(fmt.Errorf("some error"))).To(MatchError("some error"))
		Expect(runner.MatchMilestones([][]string{
			{"btrfs", "subvolume", "delete", "-c", "-R", dataTmp + "/.snapshots/5/snapshot/home"},
			{"btrfs", "subvolume", "delete", "-c", "-R", snapshot},
		})).To(Succeed())
		// Nested volumes are deleted by snapper backend together with the snapshot
		Expect(runner.IncludesCmds([][]string{{"btrfs", "subvolume", "delete", "-c", "-R", snapshot + "/etc"}})).NotTo(Succeed())
		Expect(vfs.Exists(tfs, dataTmp)).To(BeFalse())
	})
	It("deletes the snapshot even if deleting volumes in other partitions fails", func() {
		sideEffects["btrfs"] = func(args ...string) ([]byte, error) {
			if slices.Contains(args, "delete") && filepath.Base(args[len(args)-1]) == "home" {
				return nil, fmt.Errorf("delete failed")
			}
			return runner.ReturnValue, runner.ReturnError
		}
		err := trans.Rollback(fmt.Errorf("some error"))
		Expect(err).To(MatchError(ContainSubstring("deleting subvolume '" + dataTmp + "/.snapshots/5/snapshot/home'")))
		Expect(runner.IncludesCmds([][]string{{"btrfs", "subvolume", "delete", "-c", "-R", snapshot}})).To(Succeed())
	})
	It("does not touch other partitions if no volume was created", func() {
		pm.onMount = nil
		Expect(trans.Rollback(fmt.Errorf("some error"))).To(MatchError("some error"))
		Expect(runner.IncludesCmds([][]string{{"btrfs", "subvolume", "delete", "-c", "-R", snapshot}})).To(Succeed())
		Expect(runner.IncludesCmds([][]string{{"btrfs", "subvolume", "delete", "-c", "-R", dataTmp}})).NotTo(Succeed())
	})
})
