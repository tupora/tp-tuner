// SPDX-License-Identifier: FSL-1.1-ALv2

package cli

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/tupora/tp-tuner/internal/config"
	"github.com/tupora/tp-tuner/internal/engine"
	"github.com/tupora/tp-tuner/internal/engine/postgres"
	"github.com/tupora/tp-tuner/internal/hostinfo"
	"github.com/tupora/tp-tuner/internal/knobs"
	"github.com/tupora/tp-tuner/internal/recommend"
	"github.com/tupora/tp-tuner/internal/report"
	"github.com/tupora/tp-tuner/internal/rules"
	"github.com/tupora/tp-tuner/internal/safety"
)

func init() { Register(newRecommendCmd) }

// now is replaced in tests.
var now = time.Now

type recommendOptions struct {
	format          string
	profile         string
	host            hostinfo.Flags
	allowDurability bool
}

func newRecommendCmd() *cobra.Command {
	var o recommendOptions
	cmd := &cobra.Command{
		Use:   "recommend <target>",
		Short: "Analyze a target and print recommendations",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := report.ValidFormat(o.format); err != nil {
				return err
			}
			profiles := []string{rules.ProfileAuto, rules.ProfileOLTP, rules.ProfileOLAP, rules.ProfileMixed}
			if !slices.Contains(profiles, o.profile) {
				return fmt.Errorf("unknown profile %q (want %s)", o.profile, strings.Join(profiles, ", "))
			}
			t, err := loadTarget(args[0])
			if err != nil {
				return err
			}
			r, err := analyze(cmd.Context(), args[0], t, o)
			if err != nil {
				return err
			}
			return report.Render(cmd.OutOrStdout(), o.format, r)
		},
	}
	f := cmd.Flags()
	f.StringVar(&o.format, "format", report.FormatTable, "output format: table, json or md")
	f.StringVar(&o.profile, "profile", rules.ProfileAuto, "workload profile: auto, oltp, olap or mixed")
	f.StringVar(&o.host.RAM, "ram", "", "RAM of the database host, for example 16GB")
	f.IntVar(&o.host.CPUs, "cpus", 0, "CPU count of the database host")
	f.StringVar(&o.host.Storage, "storage", "", "storage type of the database host: ssd, nvme or hdd")
	f.BoolVar(&o.allowDurability, "allow-durability-tradeoffs", false, "allow recommendations that trade durability for speed")
	return cmd
}

// analyze runs adapter, host info, rules and safety guardrails for a target.
func analyze(ctx context.Context, name string, t config.Target, o recommendOptions) (recommend.Report, error) {
	var r recommend.Report
	catalog, err := knobs.Load(t.Engine)
	if err != nil {
		return r, err
	}
	// An empty PostgreSQL host falls back to PGHOST or a service file, which
	// may name a remote server.
	address := t.Host
	if t.Engine == postgres.Name {
		address, err = postgres.TargetHost(engine.Params{
			Host: t.Host, Port: t.Port, User: t.User, Database: t.Database, SSLMode: t.SSLMode,
		})
		if err != nil {
			return r, err
		}
	}
	// Resolved before connecting so that missing flags fail fast.
	host, warnings, err := hostinfo.Resolve(hostinfo.Target{Engine: t.Engine, Host: address}, o.host, hostinfo.Info{})
	if err != nil {
		return r, err
	}
	a, done, err := connect(ctx, t)
	if err != nil {
		return r, err
	}
	defer done()

	info, err := a.Inspect(ctx)
	if err != nil {
		return r, err
	}
	conf, err := a.CurrentConfig(ctx)
	if err != nil {
		return r, err
	}
	snap, err := a.Collect(ctx)
	if err != nil {
		return r, err
	}
	for _, p := range info.MissingPrivileges {
		warnings = append(warnings, fmt.Sprintf("missing %s: %s", p.Name, p.Detail))
	}
	if info.Topology.Role == engine.RoleReplica {
		warnings = append(warnings, "target is a replica: these recommendations apply to this server only, "+
			"statistics reflect its own read workload, and the primary needs its own run")
	}
	warnings = append(warnings, snap.Warnings...)

	recs := rules.Run(t.Engine, rules.Input{
		Version: info.Version, Snapshot: snap, Config: conf,
		HostInfo: host, Catalog: catalog, Profile: o.profile,
	})

	current := make(map[string]safety.Setting, len(conf.Settings))
	for setting, s := range conf.Settings {
		current[setting] = safety.Setting{Value: s.Value, Unit: s.Unit}
	}
	recs, guardWarnings := safety.Apply(recs, safety.Context{
		Catalog: catalog, Version: info.Version, Host: host, Current: current,
		RAMRatio: t.RAMRatio, Uptime: snap.Uptime, Window: snap.Window,
		ManagedService: info.ManagedService, AllowDurability: o.allowDurability,
		SourceWindows: snap.Windows,
	})

	return recommend.Report{
		Target: name, Engine: t.Engine, Version: info.Version,
		GeneratedAt:     now().UTC().Truncate(time.Second),
		Warnings:        append(warnings, guardWarnings...),
		Recommendations: recs,
	}, nil
}
