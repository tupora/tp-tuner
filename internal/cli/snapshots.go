// SPDX-License-Identifier: FSL-1.1-ALv2

package cli

import (
	"cmp"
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
	Servers        []serverInfo   `json:"servers"`
	Snapshots      []snapshotInfo `json:"snapshots"`
}

// serverInfo is one server, or one address of it, that a target's snapshots
// were taken from.
type serverInfo struct {
	ID       string `json:"server_id"`
	Endpoint string `json:"endpoint"`
	Role     string `json:"role"`
	Count    int    `json:"count"`
}

type snapshotInfo struct {
	CollectedAt   time.Time `json:"collected_at"`
	UptimeSeconds float64   `json:"uptime_seconds"`
	Metrics       int       `json:"metrics"`
	ServerID      string    `json:"server_id"`
	Endpoint      string    `json:"endpoint"`
	Role          string    `json:"role"`
	Instance      string    `json:"instance"`
}

// servers counts the snapshots per server, in the order they first appear.
func servers(infos []store.Info) []serverInfo {
	out := []serverInfo{}
	at := map[serverInfo]int{}
	for _, i := range infos {
		key := serverInfo{ID: i.Server.ID, Endpoint: i.Server.Endpoint, Role: i.Server.Role}
		n, ok := at[key]
		if !ok {
			n = len(out)
			at[key], out = n, append(out, key)
		}
		out[n].Count++
	}
	return out
}

// differOnlyInRole reports whether the entries share the identifier and the
// address. That does not make them one server: PostgreSQL physical replicas
// share the identifier.
func differOnlyInRole(servers []serverInfo) bool {
	for _, s := range servers {
		if s.ID != servers[0].ID || s.Endpoint != servers[0].Endpoint {
			return false
		}
	}
	return true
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

			list := snapshotList{Target: args[0], Count: len(infos), Servers: servers(infos), Snapshots: []snapshotInfo{}}
			var covered time.Duration
			if len(infos) > 0 {
				covered = infos[len(infos)-1].CollectedAt.Sub(infos[0].CollectedAt)
				list.CoveredSeconds = covered.Seconds()
			}
			for _, i := range infos {
				list.Snapshots = append(list.Snapshots, snapshotInfo{
					CollectedAt: i.CollectedAt, UptimeSeconds: i.Uptime.Seconds(), Metrics: i.Metrics,
					ServerID: i.Server.ID, Endpoint: i.Server.Endpoint, Role: i.Server.Role, Instance: i.Server.Instance,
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
		if _, err := fmt.Fprintln(w, "COLLECTED AT\tUPTIME\tMETRICS\tROLE\tENDPOINT"); err != nil {
			return err
		}
		for _, s := range list.Snapshots {
			uptime := time.Duration(s.UptimeSeconds * float64(time.Second)).Round(time.Second)
			if _, err := fmt.Fprintf(w, "%s\t%s\t%d\t%s\t%s\n",
				s.CollectedAt.Format(time.RFC3339), uptime, s.Metrics, s.Role, s.Endpoint); err != nil {
				return err
			}
		}
		if err := w.Flush(); err != nil {
			return err
		}
	}
	if _, err := fmt.Fprintf(out, "%d snapshot(s) of %s covering %s\n",
		list.Count, list.Target, covered.Round(time.Second)); err != nil {
		return err
	}
	if len(list.Servers) < 2 {
		return nil
	}
	heading := fmt.Sprintf("these snapshots come from %d servers or addresses; recommend uses only those of "+
		"the server it connects to and, for MySQL, of the primary it took over from", len(list.Servers))
	if differOnlyInRole(list.Servers) {
		heading = fmt.Sprintf("these snapshots were taken in %d roles; recommend uses only those taken in "+
			"the role that the server it connects to has", len(list.Servers))
	}
	if _, err := fmt.Fprintf(out, "warning: %s:\n", heading); err != nil {
		return err
	}
	for _, s := range list.Servers {
		if _, err := fmt.Fprintf(out, "  %s %s, server ID %s: %d snapshot(s)\n",
			s.Role, s.Endpoint, cmp.Or(s.ID, "unknown"), s.Count); err != nil {
			return err
		}
	}
	return nil
}
