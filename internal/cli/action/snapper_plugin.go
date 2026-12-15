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
package action

import (
	"context"

	"github.com/urfave/cli/v3"

	cmdpkg "github.com/suse/elemental/v3/internal/cli/cmd"
	"github.com/suse/elemental/v3/pkg/flock"
	"github.com/suse/elemental/v3/pkg/sys"
)

// SnapperPlugin handles the snapper plugin hooks. It never fails the snapper call unless
// an elemental transaction is in progress and the hook processing fails, in any other
// case it is a no-op.
func SnapperPlugin(_ context.Context, cmd *cli.Command) error {
	args := &cmdpkg.SnapperPluginArgs
	system := cmd.Root().Metadata["system"].(*sys.System)
	logger := system.Logger()

	marker, err := flock.ReadMarker(system, flock.DefaultFileLock)
	if err != nil {
		return err
	}
	if marker == nil {
		// Not within an elemental transaction, leave snapper alone.
		logger.Debug("No transaction in progress, ignoring snapper action '%s'", args.Action)
		return nil
	}

	switch args.Action {
	case "create-snapshot":
		// TODO create the snapshotted volumes nested in the new snapshot (args.Number)
		// described by marker.Volumes, reusing the logic of the btrfs transaction.
		logger.Debug("create-snapshot hook for snapshot '%s' of '%s'", args.Number, args.Subvolume)
	default:
		logger.Debug("Unhandled snapper action '%s'", args.Action)
	}
	return nil
}
