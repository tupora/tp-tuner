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
			r, err := analyze(cmd.Context(), args[0], t, o)
			if err != nil {
				return err
			}
			return report.Diff(cmd.OutOrStdout(), r, change.How)
		},
	}
	o.addFlags(cmd)
	return cmd
}
