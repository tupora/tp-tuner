// SPDX-License-Identifier: FSL-1.1-ALv2

package cli

import (
	"github.com/spf13/cobra"

	"github.com/tupora/tp-tuner/internal/change"
	"github.com/tupora/tp-tuner/internal/report"
)

func init() { Register(newDiffCmd) }

func newDiffCmd() *cobra.Command {
	var o recommendOptions
	cmd := &cobra.Command{
		Use:   "diff <target>",
		Short: "Show current against recommended values",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := o.validate(cmd); err != nil {
				return err
			}
			t, err := loadTarget(args[0])
			if err != nil {
				return err
			}
			an, err := analyzeOpen(cmd.Context(), args[0], t, o)
			if err != nil {
				return err
			}
			an.close()
			r := an.report
			if w := change.StandbyWarning(an.info.Topology.Replicas, knobNames(r.Recommendations)); w != "" {
				r.Warnings = append(r.Warnings, w)
			}
			return report.Diff(cmd.OutOrStdout(), r, change.How)
		},
	}
	o.addFlags(cmd)
	return cmd
}
