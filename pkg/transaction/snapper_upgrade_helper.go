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

package transaction

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/suse/elemental/v3/pkg/btrfs"
	"github.com/suse/elemental/v3/pkg/chroot"
	"github.com/suse/elemental/v3/pkg/fstab"
	"github.com/suse/elemental/v3/pkg/merge"
	"github.com/suse/elemental/v3/pkg/rsync"
	"github.com/suse/elemental/v3/pkg/snapper"
	"github.com/suse/elemental/v3/pkg/sys/vfs"
)

// mergeVolumes configures snapper and performs a three way merge of snapshotted customizable paths
func (sc snapperBackend) mergeVolumes(trans *Transaction) (err error) {
	sc.s.Logger().Info("Configure snapper")
	err = sc.configureSnapper(trans)
	if err != nil {
		return fmt.Errorf("configuring snapper: %w", err)
	}

	sc.s.Logger().Info("Starting 3 way merge of snapshotted rw volumes")
	err = sc.merge(trans)
	if err != nil {
		return fmt.Errorf("merging content of snapshotted rw volumes: %w", err)
	}
	return nil
}

// configureSnapper sets the snapper configuration for root and any snapshotted volume.
func (sc snapperBackend) configureSnapper(trans *Transaction) error {
	err := sc.configureSnapperRoot(trans)
	if err != nil {
		return err
	}
	err = sc.configureRWVolumes(trans)
	if err != nil {
		return fmt.Errorf("configuring snapshotted subvolumes: %w", err)
	}
	return nil
}

// configureRWVolumes sets the configuration for the nested snapshotted paths
func (sc snapperBackend) configureRWVolumes(trans *Transaction) error {
	callback := func() error {
		for _, rwVol := range sc.partitions.GetSnapshottedVolumes() {
			err := sc.snap.CreateConfig("/", rwVol.Path)
			if err != nil {
				return fmt.Errorf("creating config for '%s': %w", rwVol.Path, err)
			}

			config := snapper.ConfigName(rwVol.Path)
			description := fmt.Sprintf("stock %s contents", rwVol.Path)
			metadata := map[string]string{"stock": "true"}

			_, err = sc.snap.CreateSnapshot("/", config, 0, false, description, metadata)
			if err != nil {
				return fmt.Errorf("creating snapshot '%s': %w", rwVol.Path, err)
			}

			if _, ok := trans.Merges[rwVol.Path]; ok {
				trans.Merges[rwVol.Path].New = filepath.Join(trans.Path, rwVol.Path)
			}
		}
		return nil
	}
	return chroot.ChrootedCallback(sc.s, trans.Path, nil, callback, chroot.WithoutDefaultBinds())
}

// merge runs a 3 way merge for snapshotted RW volumes.
// User changes are always applied over OS changes. When both sides modified the
// same file, user version wins and the conflict is reported to the user.
func (sc snapperBackend) merge(trans *Transaction) (err error) {
	var status, tmpDir string

	for _, rwVol := range sc.partitions.GetSnapshottedVolumes() {
		m := trans.Merges[rwVol.Path]
		if m == nil {
			continue
		}

		tmpDir, err = vfs.TempDir(sc.s.FS(), "", "snapStatus")
		if err != nil {
			return fmt.Errorf("failed creating temporary directory to store snapper output: %w", err)
		}
		defer func() {
			e := sc.s.FS().RemoveAll(tmpDir)
			if err == nil {
				err = e
			}
		}()

		status = filepath.Join(tmpDir, fmt.Sprintf("snap_status_%s", snapper.ConfigName(rwVol.Path)))
		err = sc.customChangesStatus(rwVol.Path, m, status)
		if err != nil {
			return err
		}

		conflicts, err := sc.applyCustomChanges(status, rwVol.Path, m)
		if err != nil {
			return err
		}
		if len(conflicts) > 0 {
			conflictSummary := merge.FormatConflictSummary(rwVol.Path, conflicts)
			sc.s.Logger().Warn("%s", conflictSummary)
		}
	}
	return nil
}

// customChangesStatus checks the status between the old stock content and the current customized content
// and stores the result in the given output file
func (sc snapperBackend) customChangesStatus(volPath string, merge *Merge, output string) (err error) {
	oldID, err := snapshotIDFromPath(merge.Old)
	if err != nil {
		return err
	}

	modifiedID, err := snapshotIDFromPath(merge.Modified)
	if err != nil {
		return err
	}

	root, err := rootFromMerge(volPath, merge)
	if err != nil {
		return err
	}

	err = sc.snap.Status(root, snapper.ConfigName(volPath), output, oldID, modifiedID)
	if err != nil {
		return err
	}

	return nil
}

// userChangeTypeFromSnapper maps snapper's status prefix character to a
// ChangeType. Returns "" for prefixes that don't represent a merge-relevant
// user change (which the caller should skip).
func userChangeTypeFromSnapper(c string) merge.ChangeType {
	switch c {
	case "+":
		return merge.ChangeTypeAdded
	case "-":
		return merge.ChangeTypeDeleted
	case "c", "t", ".":
		return merge.ChangeTypeModified
	}
	return ""
}

// applyCustomChanges reads the given snapper status file, applies each user
// change to the new snapshot, and reports files the new image also touches (conflicts).
//
// For each user-changed file it attempts to detect changes from the old snapshot --
// at this point m.New still holds the pristine new-image content, so that diff
// IS the OS defaults delta for that path. Deletes are buffered and applied
// after the scan so their side-effects can't disturb later per-file checks.
// Non-deletes are appended to the rsync files-from list as before.
func (sc snapperBackend) applyCustomChanges(status, rwVolPath string, m *Merge) (conflicts []merge.Conflict, err error) {
	sc.s.Logger().Debug("rw volume path: %s", rwVolPath)
	statusF, err := sc.s.FS().OpenFile(status, os.O_RDONLY, vfs.FilePerm)
	if err != nil {
		return nil, err
	}
	defer func() {
		e := statusF.Close()
		if err == nil && e != nil {
			err = fmt.Errorf("failed closing status file: %w", e)
		}
	}()

	syncFiles := filepath.Join(filepath.Dir(status), fmt.Sprintf("sync_%s", snapper.ConfigName(rwVolPath)))
	syncF, err := sc.s.FS().OpenFile(syncFiles, os.O_CREATE|os.O_WRONLY, vfs.FilePerm)
	if err != nil {
		return nil, fmt.Errorf("failed opening modified files list: %w", err)
	}

	r := regexp.MustCompile(`(([-+ct.])[p.][u.][g.][x.][a.])\s+(.*)`)

	var pendingDeletes []string
	scanner := bufio.NewScanner(statusF)
	for scanner.Scan() {
		line := scanner.Text()
		match := r.FindStringSubmatch(line)
		if len(match) == 0 {
			continue
		}
		if strings.HasPrefix(match[1], "....") {
			// Ignore extended attributes changes because the stock snapshot used
			// for comparison was taken before SELinux relabelling, hence this is
			// likely to list almost every single file.
			continue
		}

		userChange := userChangeTypeFromSnapper(match[2])
		if userChange == "" {
			continue
		}

		// Per-file OS delta check. m.New is still pristine here: rsync runs
		// after this loop and deletes are buffered, so no earlier iteration
		// can have mutated the path we're about to inspect.
		relPath := strings.TrimPrefix(match[3], rwVolPath)

		// .snapshots is snapper's own metadata store and a subvolume boundary,
		// never user or OS content to merge. Skip it so it can't be reported as
		// a bogus conflict or added to the sync list (consistent with the rsync exclude below).
		snapshotsDir := "/" + snapper.SnapshotsPath
		if relPath == snapshotsDir || strings.HasPrefix(relPath, snapshotsDir+"/") {
			continue
		}

		osChange, ferr := merge.FileChange(sc.s.FS(), filepath.Join(m.Old, relPath), filepath.Join(m.New, relPath))
		if ferr != nil {
			sc.s.Logger().Warn("Could not compute OS change for %s: %v", relPath, ferr)
		} else if osChange != "" {
			conflicts = append(conflicts, merge.Conflict{
				Path: relPath, UserChange: userChange, OSChange: osChange,
			})
		}

		if userChange == merge.ChangeTypeDeleted {
			pendingDeletes = append(pendingDeletes, relPath)
			continue
		}
		if _, err = fmt.Fprintln(syncF, relPath); err != nil { // #nosec G705
			_ = syncF.Close()
			return nil, err
		}
	}
	if err = syncF.Close(); err != nil {
		return nil, fmt.Errorf("failed closing modified files list: %w", err)
	}

	for _, rel := range pendingDeletes {
		if err = sc.s.FS().RemoveAll(filepath.Join(m.New, rel)); err != nil {
			return nil, err
		}
	}

	// Ensure rsync gets the raw path in testing environments
	if s, e := sc.s.FS().RawPath(syncFiles); e == nil {
		syncFiles = s
	}
	syncFlags := append(rsync.DefaultFlags(), "--files-from", syncFiles)

	sync := rsync.NewRsync(sc.s, rsync.WithContext(sc.ctx), rsync.WithFlags(syncFlags...))
	if err = sync.SyncData(m.Modified, m.New, snapper.SnapshotsPath); err != nil {
		return nil, err
	}

	slices.SortFunc(conflicts, func(a, b merge.Conflict) int {
		return strings.Compare(a.Path, b.Path)
	})
	return conflicts, nil
}

// snapshotIDFromPath determines the snapshot ID form the snapshot root path
func snapshotIDFromPath(path string) (int, error) {
	r := regexp.MustCompile(`.*/.snapshots/(\d+)/snapshot$`)
	match := r.FindStringSubmatch(path)
	if match == nil {
		return 0, fmt.Errorf("could not determine snapshot ID to diff")
	}
	id, _ := strconv.Atoi(match[1])
	return id, nil
}

// rootFromMerge determines the snapper root based on the merge snapshots paths
func rootFromMerge(volPath string, merge *Merge) (string, error) {
	r := regexp.MustCompile(fmt.Sprintf(`(.*)%s/.snapshots/\d+/snapshot$`, volPath))
	matchOld := r.FindStringSubmatch(merge.Old)
	if matchOld == nil {
		return "", fmt.Errorf("could not determine snapper root for path %s", merge.Old)
	}
	matchModified := r.FindStringSubmatch(merge.Modified)
	if matchModified == nil {
		return "", fmt.Errorf("could not determine snapper root for path %s", merge.Modified)
	}
	if matchModified[1] != matchOld[1] {
		return "", fmt.Errorf("could not determine snapper root, inconsistent merge")
	}
	return matchModified[1], nil
}

// updateFstab updates the fstab file with the given transaction data
func (sc snapperBackend) updateFstab(trans *Transaction) error {
	var oldLines, newLines []fstab.Line
	for _, part := range sc.partitions {
		if part.Hidden {
			continue
		}
		for _, rwVol := range part.RWVolumes {
			if !rwVol.Snapshotted {
				continue
			}
			subVol := filepath.Join(btrfs.TopSubVol, fmt.Sprintf(snapshotPathTmpl, trans.ID), rwVol.Path)
			opts := rwVol.MountOpts
			oldLines = append(oldLines, fstab.Line{MountPoint: rwVol.Path})
			newLines = append(newLines, fstab.Line{
				Device:     fmt.Sprintf("PARTUUID=%s", part.UUID),
				MountPoint: rwVol.Path,
				Options:    append(opts, fmt.Sprintf("subvol=%s", subVol)),
				FileSystem: part.FileSystem.String(),
			})
		}
	}
	fstabFile := filepath.Join(trans.Path, fstab.File)
	return fstab.Update(sc.s, fstabFile, oldLines, newLines)
}
