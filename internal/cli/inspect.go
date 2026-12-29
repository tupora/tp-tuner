// SPDX-License-Identifier: FSL-1.1-ALv2

package cli

import (
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

func init() { Register(newInspectCmd) }

func newInspectCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "inspect <target>",
		Short: "Check connectivity, version, topology, managed service and privileges",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			t, err := loadTarget(args[0])
			if err != nil {
				return err
			}
			a, done, err := connect(cmd.Context(), t)
			if err != nil {
				return err
			}
			defer done()
			info, err := a.Inspect(cmd.Context())
			if err != nil {
				return err
			}

			managed := info.ManagedService
			if managed == "" {
				managed = "none detected"
			}
			out := cmd.OutOrStdout()
			_, err = fmt.Fprintf(out, "Target:          %s (%s)\nConnection:      ok\nVersion:         %s\n"+
				"Role:            %s\nReplicas:        %d\nUptime:          %s\nManaged service: %s\n",
				args[0], t.Engine, info.Version, info.Topology.Role, info.Topology.Replicas,
				info.Uptime.Round(time.Second), managed)
			if err != nil {
				return err
			}
			heading := "Missing privileges:"
			if len(info.MissingPrivileges) == 0 {
				heading += " none"
			}
			if _, err := fmt.Fprintln(out, heading); err != nil {
				return err
			}
			for _, p := range info.MissingPrivileges {
				if _, err := fmt.Fprintf(out, "  - %s: %s\n", p.Name, p.Detail); err != nil {
					return err
				}
			}
			if len(info.Warnings) > 0 {
				_, err = fmt.Fprintf(out, "Warnings:\n  - %s\n", strings.Join(info.Warnings, "\n  - "))
			}
			return err
		},
	}
}
