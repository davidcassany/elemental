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
package cmd

import (
	"context"
	"fmt"

	"github.com/urfave/cli/v3"
)

// SnapperPluginArgs are the positional arguments snapper passes to its plugins:
// <action> <subvolume> <fstype> [<number>]
type SnapperPluginFlags struct {
	Action    string
	Subvolume string
	FSType    string
	Number    string
}

var SnapperPluginArgs SnapperPluginFlags

// NewSnapperPluginCommand returns the hidden command executed by the snapper plugin shim
// installed at /usr/lib/snapper/plugins. It is not meant to be used by users.
func NewSnapperPluginCommand(appName string, action func(context.Context, *cli.Command) error) *cli.Command {
	return &cli.Command{
		Name:      "snapper-plugin",
		Usage:     "Snapper plugin entry point, for internal use only",
		UsageText: fmt.Sprintf("%s snapper-plugin ACTION SUBVOLUME FSTYPE [NUMBER]", appName),
		Hidden:    true,
		Before: func(ctx context.Context, c *cli.Command) (context.Context, error) {
			if c.Args().Len() < 1 {
				return ctx, cli.Exit("Error: missing plugin action", 1)
			}
			SnapperPluginArgs = SnapperPluginFlags{
				Action:    c.Args().Get(0),
				Subvolume: c.Args().Get(1),
				FSType:    c.Args().Get(2),
				Number:    c.Args().Get(3),
			}
			return ctx, nil
		},
		Action: action,
	}
}
