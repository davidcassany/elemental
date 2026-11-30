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

package bootloader_test

import (
	"errors"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/suse/elemental/v3/pkg/bootloader"
	"github.com/suse/elemental/v3/pkg/log"
	"github.com/suse/elemental/v3/pkg/sys"
	sysmock "github.com/suse/elemental/v3/pkg/sys/mock"
	"github.com/suse/elemental/v3/pkg/sys/vfs"
)

var _ = Describe("SystemdBoot tests", Label("bootloader", "systemd-boot"), func() {
	const (
		esp     = "/target/dir/boot"
		kernels = esp + "/opensuse-tumbleweed"
	)
	var tfs vfs.FS
	var s *sys.System
	var cleanup func()
	var sdb *bootloader.SystemdBoot
	var i bootloader.InstallCtx
	BeforeEach(func() {
		var err error
		tfs, cleanup, err = sysmock.TestFS(nil)
		Expect(err).NotTo(HaveOccurred())
		s, err = sys.NewSystem(sys.WithFS(tfs), sys.WithLogger(log.New(log.WithDiscardAll())))
		Expect(err).NotTo(HaveOccurred())
		sdb = bootloader.NewSystemdBoot(s)

		root := "/target/dir"
		Expect(vfs.MkdirAll(tfs, root+"/usr/lib/systemd/boot/efi", vfs.DirPerm)).To(Succeed())
		Expect(tfs.WriteFile(root+"/usr/lib/systemd/boot/efi/systemd-bootx64.efi", []byte("sdboot"), vfs.FilePerm)).To(Succeed())
		Expect(vfs.MkdirAll(tfs, root+"/etc", vfs.DirPerm)).To(Succeed())
		Expect(tfs.WriteFile(root+"/etc/os-release", []byte("ID=opensuse-tumbleweed\nPRETTY_NAME=\"openSUSE Tumbleweed\""), vfs.FilePerm)).To(Succeed())
		kdir := root + "/usr/lib/modules/6.14.4-1-default"
		Expect(vfs.MkdirAll(tfs, kdir, vfs.DirPerm)).To(Succeed())
		for _, f := range []string{"vmlinuz", ".vmlinuz.hmac", "initrd"} {
			Expect(tfs.WriteFile(kdir+"/"+f, []byte(f), vfs.FilePerm)).To(Succeed())
		}
		i = bootloader.InstallCtx{
			RootDir: root, Target: esp, EntryID: "1",
			KernelCmdline: "cmdline", RecKernelCmdline: "rec-cmdline",
		}
	})
	AfterEach(func() { cleanup() })

	It("installs EFI binaries, loader config, kernel and entries", func() {
		Expect(sdb.Install(i)).To(Succeed())
		for _, p := range []string{
			esp + "/EFI/BOOT/bootx64.efi",
			esp + "/EFI/systemd/systemd-bootx64.efi",
			kernels + "/6.14.4-1-default/vmlinuz",
			kernels + "/6.14.4-1-default/initrd",
		} {
			Expect(vfs.Exists(tfs, p)).To(BeTrue(), p)
		}
		conf, err := tfs.ReadFile(esp + "/loader/loader.conf")
		Expect(err).NotTo(HaveOccurred())
		Expect(string(conf)).To(ContainSubstring("default active.conf"))

		entry, err := tfs.ReadFile(esp + "/loader/entries/1.conf")
		Expect(err).NotTo(HaveOccurred())
		Expect(string(entry)).To(Equal("title openSUSE Tumbleweed (1)\nlinux /opensuse-tumbleweed/6.14.4-1-default/vmlinuz\n" +
			"initrd /opensuse-tumbleweed/6.14.4-1-default/initrd\noptions cmdline\n"))
		rec, err := tfs.ReadFile(esp + "/loader/entries/recovery.conf")
		Expect(err).NotTo(HaveOccurred())
		Expect(string(rec)).To(ContainSubstring("options rec-cmdline"))
		Expect(vfs.Exists(tfs, esp+"/loader/entries/active.conf")).To(BeTrue())
	})
	It("does not overwrite an existing recovery entry", func() {
		Expect(sdb.Install(i)).To(Succeed())
		i.RecKernelCmdline = "other"
		i.EntryID = "2"
		Expect(sdb.Install(i)).To(Succeed())
		rec, err := tfs.ReadFile(esp + "/loader/entries/recovery.conf")
		Expect(err).NotTo(HaveOccurred())
		Expect(string(rec)).To(ContainSubstring("options rec-cmdline"))
	})
	It("prunes entries and kernels not in use", func() {
		Expect(sdb.Install(i)).To(Succeed())
		// simulate an old entry using an old kernel
		Expect(vfs.MkdirAll(tfs, kernels+"/6.1.0-old", vfs.DirPerm)).To(Succeed())
		Expect(tfs.WriteFile(esp+"/loader/entries/0.conf",
			[]byte("title old\nlinux /opensuse-tumbleweed/6.1.0-old/vmlinuz\n"), vfs.FilePerm)).To(Succeed())

		Expect(sdb.Prune(i.RootDir, esp, []int{1})).To(Succeed())
		Expect(vfs.Exists(tfs, esp+"/loader/entries/0.conf")).To(BeFalse())
		Expect(vfs.Exists(tfs, kernels+"/6.1.0-old")).To(BeFalse())
		Expect(vfs.Exists(tfs, esp+"/loader/entries/1.conf")).To(BeTrue())
		Expect(vfs.Exists(tfs, esp+"/loader/entries/active.conf")).To(BeTrue())
		Expect(vfs.Exists(tfs, esp+"/loader/entries/recovery.conf")).To(BeTrue())
		Expect(vfs.Exists(tfs, kernels+"/6.14.4-1-default/vmlinuz")).To(BeTrue())
	})
	It("installs live media", func() {
		i.Target = "/live"
		Expect(sdb.InstallLive(i)).To(Succeed())
		Expect(vfs.Exists(tfs, "/live/EFI/BOOT/bootx64.efi")).To(BeTrue())
		Expect(vfs.Exists(tfs, "/live/boot/opensuse-tumbleweed/6.14.4-1-default/vmlinuz")).To(BeTrue())
		entry, err := tfs.ReadFile("/live/loader/entries/active.conf")
		Expect(err).NotTo(HaveOccurred())
		Expect(string(entry)).To(ContainSubstring("linux /boot/opensuse-tumbleweed/6.14.4-1-default/vmlinuz"))
	})
	It("does not support netboot", func() {
		Expect(errors.Is(sdb.InstallNetboot(i), errors.ErrUnsupported)).To(BeTrue())
	})
})
