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
	source          string
	window          string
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
			return report.Render(cmd.OutOrStdout(), o.format, r)
		},
	}
	cmd.Flags().StringVar(&o.format, "format", report.FormatTable, "output format: table, json or md")
	o.addFlags(cmd)
	return cmd
}

// addFlags registers the analysis flags, which recommend, diff and apply
// share.
func (o *recommendOptions) addFlags(cmd *cobra.Command) {
	f := cmd.Flags()
	f.StringVar(&o.profile, "profile", rules.ProfileAuto, "workload profile: auto, oltp, olap or mixed")
	f.StringVar(&o.host.RAM, "ram", "", "RAM of the database host, for example 16GB")
	f.IntVar(&o.host.CPUs, "cpus", 0, "CPU count of the database host")
	f.StringVar(&o.host.Storage, "storage", "", "storage type of the database host: ssd, nvme or hdd")
	f.BoolVar(&o.allowDurability, "allow-durability-tradeoffs", false, "allow recommendations that trade durability for speed")
	f.StringVar(&o.source, "source", sourceLive,
		"where metrics come from: live, snapshots or prometheus")
	f.StringVar(&o.window, "window", "", "history to analyze with --source snapshots or prometheus (default "+defaultWindow+")")
}

// validate checks the analysis flags and fills in the default window.
func (o *recommendOptions) validate(cmd *cobra.Command) error {
	profiles := []string{rules.ProfileAuto, rules.ProfileOLTP, rules.ProfileOLAP, rules.ProfileMixed}
	if !slices.Contains(profiles, o.profile) {
		return fmt.Errorf("unknown profile %q (want %s)", o.profile, strings.Join(profiles, ", "))
	}
	sources := []string{sourceLive, sourceSnapshots, sourcePrometheus}
	if !slices.Contains(sources, o.source) {
		return fmt.Errorf("unknown source %q (want %s)", o.source, strings.Join(sources, ", "))
	}
	switch {
	case o.source == sourceLive && cmd.Flags().Changed("window"):
		return fmt.Errorf("--window applies to history only: --source %s reads the counters as they are now; "+
			"use --source %s or %s", sourceLive, sourceSnapshots, sourcePrometheus)
	case o.source != sourceLive && !cmd.Flags().Changed("window"):
		o.window = defaultWindow
	}
	return nil
}

// maxAllowance limits how much of a sampling interval guardSpan adds.
const maxAllowance = 15 * time.Minute

// guardSpan is the span of history the guardrails judge. Samples a sampling
// interval apart rarely add up to exactly the minimum window, so a span that
// misses it by no more than that counts as the minimum. Reports still show the
// span the data covers.
func guardSpan(snap engine.Snapshot) time.Duration {
	if snap.Covered < safety.MinWindow && snap.Covered+min(snap.Sampling, maxAllowance) >= safety.MinWindow {
		return safety.MinWindow
	}
	return snap.Covered
}

// analysis is a report together with what apply needs to carry it out.
type analysis struct {
	report  recommend.Report
	adapter engine.Adapter // still connected
	close   func()
	info    engine.InspectResult
	conf    engine.Config  // the raw settings the advice is based on
	guard   safety.Context // what the guardrails judged by

	snapshot engine.Snapshot
	history  *historyInput // nil when the metrics were read live
	analyzed time.Time     // when they were read
}

// analyze runs adapter, host info, rules and safety guardrails for a target.
func analyze(ctx context.Context, name string, t config.Target, o recommendOptions) (recommend.Report, error) {
	a, err := analyzeOpen(ctx, name, t, o)
	if err != nil {
		return recommend.Report{}, err
	}
	a.close()
	return a.report, nil
}

// analyzeOpen is analyze that stays connected. The caller closes the result.
func analyzeOpen(ctx context.Context, name string, t config.Target, o recommendOptions) (result *analysis, err error) {
	catalog, err := knobs.Load(t.Engine)
	if err != nil {
		return nil, err
	}
	// An empty PostgreSQL host falls back to PGHOST or a service file, which
	// may name a remote server.
	address := t.Host
	if t.Engine == postgres.Name {
		address, err = postgres.TargetHost(engine.Params{
			Host: t.Host, Port: t.Port, User: t.User, Database: t.Database, SSLMode: t.SSLMode,
		})
		if err != nil {
			return nil, err
		}
	}
	// Resolved before connecting so that missing flags fail fast.
	host, warnings, err := hostinfo.Resolve(hostinfo.Target{Engine: t.Engine, Host: address}, o.host, hostinfo.Info{})
	if err != nil {
		return nil, err
	}
	// Opened before connecting so that a bad source fails fast.
	var hist *historyInput
	if o.source != sourceLive {
		if hist, err = openHistory(o.source, name, t, o.window); err != nil {
			return nil, err
		}
		defer hist.close()
	}
	a, done, err := connect(ctx, t)
	if err != nil {
		return nil, err
	}
	// The caller closes a successful analysis.
	defer func() {
		if result == nil {
			done()
		}
	}()

	info, err := a.Inspect(ctx)
	if err != nil {
		return nil, err
	}
	conf, err := a.CurrentConfig(ctx)
	if err != nil {
		return nil, err
	}
	// The settings are always read live; the metrics may come from history.
	read := a.Collect
	if hist != nil {
		read = func(ctx context.Context) (engine.Snapshot, error) {
			return hist.read(ctx, info.Server, info.Predecessors)
		}
	}
	snap, err := read(ctx)
	if err != nil {
		return nil, err
	}
	for _, p := range info.MissingPrivileges {
		warnings = append(warnings, fmt.Sprintf("missing %s: %s", p.Name, p.Detail))
	}
	warnings = append(warnings, info.Warnings...)
	if info.Topology.Role == engine.RoleReplica {
		warnings = append(warnings, "target is a replica: these recommendations apply to this server only, "+
			"statistics reflect its own read workload, and the primary needs its own run")
	}
	warnings = append(warnings, snap.Warnings...)

	in := rules.Input{
		Version: info.Version, Snapshot: snap, Config: conf,
		HostInfo: host, Catalog: catalog, Profile: o.profile,
	}
	recs := rules.Run(t.Engine, in)
	warnings = append(warnings, rules.Warnings(t.Engine, in)...)

	current := make(map[string]safety.Setting, len(conf.Settings))
	for setting, s := range conf.Settings {
		current[setting] = safety.Setting{Value: s.Value, Unit: s.Unit}
	}
	// For history the guardrails judge the span the data covers, not the age
	// of the server or the window that was asked for. It is passed as the
	// observation window, with an uptime that does not limit it, so that a
	// short span is not reported as a short server uptime.
	uptime, window := snap.Uptime, snap.Window
	if snap.Covered > 0 {
		uptime, window = max(snap.Uptime, safety.MinWindow), guardSpan(snap)
	}
	guard := safety.Context{
		Catalog: catalog, Version: info.Version, Host: host, Current: current,
		RAMRatio: t.RAMRatio, Uptime: uptime, Window: window,
		ManagedService: info.ManagedService, AllowDurability: o.allowDurability,
		SourceWindows: rules.SourceWindows(t.Engine, in), OldestWindows: snap.OldestWindows,
	}
	recs, guardWarnings := safety.Apply(recs, guard)

	return &analysis{
		report: recommend.Report{
			Target: name, Engine: t.Engine, Version: info.Version,
			GeneratedAt:     now().UTC().Truncate(time.Second),
			Warnings:        append(warnings, guardWarnings...),
			Recommendations: recs,
		},
		adapter: a, close: done, info: info, conf: conf, guard: guard,
		snapshot: snap, history: hist, analyzed: time.Now(),
	}, nil
}
