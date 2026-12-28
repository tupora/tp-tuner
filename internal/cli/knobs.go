// SPDX-License-Identifier: FSL-1.1-ALv2

package cli

import (
	"fmt"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/tupora/tp-tuner/internal/knobs"
	"github.com/tupora/tp-tuner/internal/recommend"
)

func init() { Register(newKnobsCmd) }

func newKnobsCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "knobs",
		Short: "Show the knob catalog",
	}
	var engineName string
	list := &cobra.Command{
		Use:   "list",
		Short: "List the knobs tp-tuner knows for an engine",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			catalog, err := knobs.Load(engineName)
			if err != nil {
				return err
			}
			w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
			_, _ = fmt.Fprintln(w, "NAME\tVERSIONS\tUNIT\tRELOAD\tMIN\tMAX\tRISK\tAPPLY")
			for _, k := range catalog.Knobs {
				versions := k.MinVersion + "+"
				if k.MaxVersion != "" {
					versions = k.MinVersion + "-" + k.MaxVersion
				}
				_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
					k.Name, versions, dash(k.Unit), k.Reload, bound(k.Min), bound(k.Max), k.Risk, k.ApplyMethod)
			}
			return w.Flush()
		},
	}
	list.Flags().StringVar(&engineName, "engine", "", "database engine, for example postgres")
	cobra.CheckErr(list.MarkFlagRequired("engine"))
	cmd.AddCommand(list)
	return cmd
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func bound(v *float64) string {
	if v == nil {
		return "-"
	}
	return recommend.FormatNumber(*v)
}
