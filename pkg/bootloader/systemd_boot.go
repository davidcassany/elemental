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

package bootloader

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/suse/elemental/v3/pkg/sys"
	"github.com/suse/elemental/v3/pkg/sys/platform"
	"github.com/suse/elemental/v3/pkg/sys/vfs"
)

const (
	sdBootEntriesDir = "loader/entries"
	sdBootLoaderConf = "loader/loader.conf"
	sdBootEntryExt   = ".conf"
)

var _ Bootloader = (*SystemdBoot)(nil)

// SystemdBoot is a Bootloader implementation based on systemd-boot. Boot entries are
// written as Boot Loader Specification Type #1 snippets to the ESP, at loader/entries.
type SystemdBoot struct {
	s *sys.System
	// g is only used to share the kernel/initrd installation logic with the grub implementation
	g *Grub
}

func NewSystemdBoot(s *sys.System) *SystemdBoot {
	return &SystemdBoot{s: s, g: NewGrub(s)}
}

// Install installs systemd-boot binaries, the loader config, the kernel and initrd and the
// boot entries (the given entry ID, the default 'active' entry and optionally a 'recovery' one).
func (b *SystemdBoot) Install(i InstallCtx) error {
	err := b.installEFI(i.RootDir, i.Target)
	if err != nil {
		return fmt.Errorf("installing systemd-boot EFI applications: %w", err)
	}

	err = b.writeLoaderConf(i.Target)
	if err != nil {
		return fmt.Errorf("writing loader config: %w", err)
	}

	entry, err := b.g.installKernelInitrd(i.RootDir, i.Target, "", i.InitrdExtensions...)
	if err != nil {
		return fmt.Errorf("installing kernel+initrd: %w", err)
	}

	displayName := entry.DisplayName
	entries := []*grubBootEntry{
		{
			Linux: entry.Linux, Initrd: entry.Initrd, CmdLine: i.KernelCmdline,
			DisplayName: fmt.Sprintf("%s (%s)", displayName, i.EntryID), ID: i.EntryID,
		},
		{
			Linux: entry.Linux, Initrd: entry.Initrd, CmdLine: i.KernelCmdline,
			DisplayName: displayName, ID: DefaultBootID,
		},
	}
	if i.RecKernelCmdline != "" {
		recoveryExists, _ := vfs.Exists(b.s.FS(), b.entryPath(i.Target, RecoveryBootID))
		// do not update the recovery entry if it already exists
		if !recoveryExists {
			entries = append(entries, &grubBootEntry{
				Linux: entry.Linux, Initrd: entry.Initrd, CmdLine: i.RecKernelCmdline,
				DisplayName: fmt.Sprintf("%s (%s)", displayName, RecoveryBootID), ID: RecoveryBootID,
			})
		}
	}

	for _, e := range entries {
		err = b.writeEntry(i.Target, e)
		if err != nil {
			return err
		}
	}
	return nil
}

// InstallLive installs systemd-boot, kernel, initrd and a single boot entry for live media.
func (b *SystemdBoot) InstallLive(i InstallCtx) error {
	b.s.Logger().Info("Preparing systemd-boot bootloader for live media")

	err := b.installEFI(i.RootDir, i.Target)
	if err != nil {
		return fmt.Errorf("installing systemd-boot EFI applications: %w", err)
	}

	err = b.writeLoaderConf(i.Target)
	if err != nil {
		return fmt.Errorf("writing loader config: %w", err)
	}

	entry, err := b.g.installKernelInitrd(i.RootDir, i.Target, liveBootPath)
	if err != nil {
		return fmt.Errorf("installing kernel+initrd: %w", err)
	}
	entry.ID = DefaultBootID
	entry.CmdLine = i.KernelCmdline

	return b.writeEntry(i.Target, &entry)
}

// InstallNetboot is not supported, systemd-boot can't load its kernel and initrd over the network.
func (b *SystemdBoot) InstallNetboot(_ InstallCtx) error {
	return fmt.Errorf("systemd-boot netboot: %w", errors.ErrUnsupported)
}

// Prune removes the boot entries (and their kernels) of snapshots not listed in keepSnapshotIDs.
// The default and recovery entries are always preserved.
func (b *SystemdBoot) Prune(rootPath, espDir string, keepSnapshotIDs []int) error {
	b.s.Logger().Info("Pruning old boot artifacts in %s", espDir)

	entriesDir := filepath.Join(espDir, sdBootEntriesDir)
	files, err := b.s.FS().ReadDir(entriesDir)
	if err != nil {
		return fmt.Errorf("reading entries dir '%s': %w", entriesDir, err)
	}

	activeKernels := map[string]bool{}
	for _, f := range files {
		name, ok := strings.CutSuffix(f.Name(), sdBootEntryExt)
		if f.IsDir() || !ok {
			continue
		}

		if name != DefaultBootID && name != RecoveryBootID {
			id, err := strconv.Atoi(name)
			if err != nil {
				b.s.Logger().Warn("Failed parsing snapshot ID '%s': %s", name, err.Error())
				continue
			}
			if !slices.Contains(keepSnapshotIDs, id) {
				err = b.s.FS().Remove(filepath.Join(entriesDir, f.Name()))
				if err != nil {
					return fmt.Errorf("removing entry '%s': %w", f.Name(), err)
				}
				continue
			}
		}

		vars, err := b.readEntry(filepath.Join(entriesDir, f.Name()))
		if err != nil {
			return err
		}
		activeKernels[filepath.Base(filepath.Dir(vars["linux"]))] = true
	}

	osID, _, err := b.g.readIDAndName(rootPath)
	if err != nil {
		return fmt.Errorf("reading OS release: %w", err)
	}

	kernelDir := filepath.Join(espDir, osID)
	dirs, err := b.s.FS().ReadDir(kernelDir)
	if err != nil {
		return fmt.Errorf("reading sub-directories: %w", err)
	}
	for _, d := range dirs {
		if !d.IsDir() || activeKernels[d.Name()] {
			continue
		}
		path := filepath.Join(kernelDir, d.Name())
		if err = b.s.FS().RemoveAll(path); err != nil {
			return fmt.Errorf("removing old kernel '%s': %w", path, err)
		}
	}
	return nil
}

func (b *SystemdBoot) entryPath(espDir, id string) string {
	return filepath.Join(espDir, sdBootEntriesDir, id+sdBootEntryExt)
}

// writeEntry writes a BLS type #1 entry for the given boot entry.
func (b *SystemdBoot) writeEntry(espDir string, e *grubBootEntry) error {
	err := vfs.MkdirAll(b.s.FS(), filepath.Join(espDir, sdBootEntriesDir), vfs.DirPerm)
	if err != nil {
		return fmt.Errorf("creating entries dir: %w", err)
	}

	content := fmt.Sprintf("title %s\nlinux %s\ninitrd %s\noptions %s\n", e.DisplayName, e.Linux, e.Initrd, e.CmdLine)
	path := b.entryPath(espDir, e.ID)
	err = b.s.FS().WriteFile(path, []byte(content), vfs.FilePerm)
	if err != nil {
		return fmt.Errorf("writing entry '%s': %w", path, err)
	}
	return nil
}

// readEntry parses the "key value" lines of a BLS entry.
func (b *SystemdBoot) readEntry(path string) (map[string]string, error) {
	data, err := b.s.FS().ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading entry '%s': %w", path, err)
	}
	vars := map[string]string{}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, _ := strings.Cut(line, " ")
		vars[k] = strings.TrimSpace(v)
	}
	return vars, nil
}

func (b *SystemdBoot) writeLoaderConf(espDir string) error {
	path := filepath.Join(espDir, sdBootLoaderConf)
	err := vfs.MkdirAll(b.s.FS(), filepath.Dir(path), vfs.DirPerm)
	if err != nil {
		return err
	}
	// TODO make editor configurable and default to no
	conf := fmt.Sprintf("default %s%s\ntimeout 5\neditor yes\n", DefaultBootID, sdBootEntryExt)
	return b.s.FS().WriteFile(path, []byte(conf), vfs.FilePerm)
}

// installEFI copies the systemd-boot binary to the removable media path and to the systemd-boot specific one.
func (b *SystemdBoot) installEFI(rootPath, espDir string) error {
	b.s.Logger().Info("Installing systemd-boot EFI applications")

	suffix, bootFile := systemdBootNames(b.s.Platform())
	src := filepath.Join(rootPath, "usr", "lib", "systemd", "boot", "efi", "systemd-boot"+suffix+".efi")

	for _, target := range []string{
		filepath.Join(espDir, "EFI", "BOOT", bootFile),
		filepath.Join(espDir, "EFI", "systemd", "systemd-boot"+suffix+".efi"),
	} {
		err := vfs.MkdirAll(b.s.FS(), filepath.Dir(target), vfs.DirPerm)
		if err != nil {
			return fmt.Errorf("creating dir '%s': %w", filepath.Dir(target), err)
		}
		err = vfs.CopyFile(b.s.FS(), src, target)
		if err != nil {
			return fmt.Errorf("copying file '%s': %w", src, err)
		}
	}
	return nil
}

// systemdBootNames returns the systemd-boot architecture suffix (x64, aa64, riscv64)
// and the default removable media boot file name for the given platform.
func systemdBootNames(p *platform.Platform) (string, string) {
	switch p.Arch {
	case platform.ArchAarch64, platform.ArchArm64:
		return "aa64", "bootaa64.efi"
	case platform.ArchRiscv64:
		return "riscv64", "bootriscv64.efi"
	default:
		return "x64", "bootx64.efi"
	}
}
