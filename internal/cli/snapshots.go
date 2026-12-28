// SPDX-License-Identifier: FSL-1.1-ALv2

package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/tupora/tp-tuner/internal/report"
	"github.com/tupora/tp-tuner/internal/store"
)

func init() { Register(newSnapshotsCmd) }

// snapshotList is the JSON output of "snapshots".
type snapshotList struct {
	Target         string         `json:"target"`
	Count          int            `json:"count"`
	CoveredSeconds float64        `json:"covered_seconds"`
	Snapshots      []snapshotInfo `json:"snapshots"`
}

type snapshotInfo struct {
	CollectedAt   time.Time `json:"collected_at"`
	UptimeSeconds float64   `json:"uptime_seconds"`
	Metrics       int       `json:"metrics"`
}

func newSnapshotsCmd() *cobra.Command {
	var window, format string
	cmd := &cobra.Command{
		Use:   "snapshots <target>",
		Short: "List the stored snapshots of a target",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if format != report.FormatTable && format != report.FormatJSON {
				return fmt.Errorf("unknown format %q (want %s or %s)", format, report.FormatTable, report.FormatJSON)
			}
			span, err := durationFlag("window", window, false)
			if err != nil {
				return err
			}
			if _, err := loadTarget(args[0]); err != nil {
				return err
			}
			path, err := store.DefaultPath()
			if err != nil {
				return err
			}
			s, err := store.Open(path)
			if err != nil {
				return err
			}
			defer func() { _ = s.Close() }()
			to := now()
			infos, err := s.List(cmd.Context(), args[0], to.Add(-span), to)
			if err != nil {
				return err
			}

			list := snapshotList{Target: args[0], Count: len(infos), Snapshots: []snapshotInfo{}}
			var covered time.Duration
			if len(infos) > 0 {
				covered = infos[len(infos)-1].CollectedAt.Sub(infos[0].CollectedAt)
				list.CoveredSeconds = covered.Seconds()
			}
			for _, i := range infos {
				list.Snapshots = append(list.Snapshots, snapshotInfo{
					CollectedAt: i.CollectedAt, UptimeSeconds: i.Uptime.Seconds(), Metrics: i.Metrics,
				})
			}
			if format == report.FormatJSON {
				enc := json.NewEncoder(cmd.OutOrStdout())
				enc.SetIndent("", "  ")
				return enc.Encode(list)
			}
			return writeSnapshotTable(cmd.OutOrStdout(), list, covered)
		},
	}
	f := cmd.Flags()
	f.StringVar(&window, "window", defaultWindow, "how far back to list, for example 24h or 7d")
	f.StringVar(&format, "format", report.FormatTable, "output format: table or json")
	return cmd
}

func writeSnapshotTable(out io.Writer, list snapshotList, covered time.Duration) error {
	if list.Count > 0 {
		w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
		if _, err := fmt.Fprintln(w, "COLLECTED AT\tUPTIME\tMETRICS"); err != nil {
			return err
		}
		for _, s := range list.Snapshots {
			uptime := time.Duration(s.UptimeSeconds * float64(time.Second)).Round(time.Second)
			if _, err := fmt.Fprintf(w, "%s\t%s\t%d\n",
				s.CollectedAt.Format(time.RFC3339), uptime, s.Metrics); err != nil {
				return err
			}
		}
		if err := w.Flush(); err != nil {
			return err
		}
	}
	_, err := fmt.Fprintf(out, "%d snapshot(s) of %s covering %s\n", list.Count, list.Target, covered.Round(time.Second))
	return err
}
