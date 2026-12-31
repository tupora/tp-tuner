// SPDX-License-Identifier: FSL-1.1-ALv2

// Package fake is a deterministic in-memory adapter for tests. Its defaults
// look like a small, untuned PostgreSQL 16 server.
package fake

import (
	"context"
	"fmt"
	"maps"
	"strconv"
	"time"

	"github.com/tupora/tp-tuner/internal/engine"
)

// Adapter returns the values held in its fields. Set and Restore change
// Config and Persisted.
type Adapter struct {
	Info     engine.InspectResult
	Snapshot engine.Snapshot
	Config   engine.Config
	Err      error // returned by every reading method when set

	Persisted    map[string]string // stored values, as by ALTER SYSTEM
	Problems     map[string]string // State reports these
	PreflightErr error
	// OnPreflight runs in Preflight, after the analysis has read the server.
	OnPreflight func()
	// What RestorePreflight returns, and what it was last given.
	RestoreWarning string
	RestoreRefusal error
	RestoreOwned   engine.Owned
	StateErr       map[string]error
	// SetErr and RestoreErr make Set and Restore of a setting fail without
	// changing it.
	SetErr, RestoreErr map[string]error
	// OnSet is called before Set changes anything.
	OnSet func(ctx context.Context, name, value string)
	// Calls records the Set and Restore calls, such as "set work_mem 8192".
	Calls []string
	// StoredAges is the age State reports for a persisted value. Set stores
	// one as just written.
	StoredAges map[string]time.Duration
	// Chunks and Busy are reported by State. Short makes Set and Restore leave
	// the running value that much below the one asked for.
	// Changed and Reloaded are reported by State, as for a value set at runtime
	// and one from a configuration file.
	Changed, Reloaded map[string]time.Duration
	Chunks, Short     map[string]int64
	Busy              map[string]string
}

var _ engine.Adapter = (*Adapter)(nil)

// New returns an adapter with fixed sample data.
func New() *Adapter {
	uptime := 72 * time.Hour
	return &Adapter{
		Info: engine.InspectResult{
			Version:  "16.4",
			Topology: engine.Topology{Role: engine.RolePrimary, Replicas: 1},
			Uptime:   uptime,
		},
		Snapshot: engine.Snapshot{
			CollectedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
			Uptime:      uptime,
			Collectors:  []string{"pg_stat_database", "pg_stat_checkpointer", "pg_stat_wal"},
			Metrics: map[string]float64{
				"pg_stat_database.blks_hit":          900_000,
				"pg_stat_database.blks_read":         100_000,
				"pg_stat_database.temp_files":        200,
				"pg_stat_database.temp_bytes":        4 << 30,
				"pg_stat_database.xact_commit":       500_000,
				"pg_stat_database.tup_returned":      5_000_000,
				"pg_stat_database.tup_updated":       300_000,
				"pg_stat_database.tup_deleted":       50_000,
				"pg_stat_checkpointer.num_timed":     60,
				"pg_stat_checkpointer.num_requested": 40,
				"pg_stat_wal.wal_bytes":              20 << 30,
			},
		},
		Config: engine.Config{Settings: map[string]engine.Setting{
			"shared_buffers":                   {Value: "16384", Unit: "8kB", Context: "postmaster"},
			"effective_cache_size":             {Value: "524288", Unit: "8kB", Context: "user"},
			"work_mem":                         {Value: "4096", Unit: "kB", Context: "user"},
			"maintenance_work_mem":             {Value: "65536", Unit: "kB", Context: "user"},
			"max_connections":                  {Value: "100", Context: "postmaster"},
			"max_wal_size":                     {Value: "1024", Unit: "MB", Context: "sighup"},
			"checkpoint_completion_target":     {Value: "0.5", Context: "sighup"},
			"random_page_cost":                 {Value: "4", Context: "user"},
			"effective_io_concurrency":         {Value: "1", Context: "user", Max: "1000"},
			"autovacuum_max_workers":           {Value: "3", Context: "postmaster"},
			"autovacuum_vacuum_scale_factor":   {Value: "0.2", Context: "sighup"},
			"autovacuum_analyze_scale_factor":  {Value: "0.1", Context: "sighup"},
			"autovacuum_vacuum_cost_limit":     {Value: "-1", Context: "sighup"},
			"vacuum_cost_limit":                {Value: "200", Context: "user"},
			"max_worker_processes":             {Value: "8", Context: "postmaster"},
			"max_parallel_workers":             {Value: "8", Context: "user"},
			"max_parallel_workers_per_gather":  {Value: "2", Context: "user"},
			"max_parallel_maintenance_workers": {Value: "2", Context: "user"},
			"fsync":                            {Value: "on", Context: "sighup"},
			"synchronous_commit":               {Value: "on", Context: "user"},
			"full_page_writes":                 {Value: "on", Context: "sighup"},
		}},
	}
}

// Inspect returns a.Info.
func (a *Adapter) Inspect(context.Context) (engine.InspectResult, error) {
	return a.Info, a.Err
}

// Collect returns a.Snapshot.
func (a *Adapter) Collect(context.Context) (engine.Snapshot, error) {
	return a.Snapshot, a.Err
}

// CurrentConfig returns a copy of a.Config, so that later changes do not show
// in it.
func (a *Adapter) CurrentConfig(context.Context) (engine.Config, error) {
	return engine.Config{Settings: maps.Clone(a.Config.Settings)}, a.Err
}

// Preflight calls a.OnPreflight and returns a.PreflightErr.
func (a *Adapter) Preflight(context.Context) error {
	if a.OnPreflight != nil {
		a.OnPreflight()
	}
	return a.PreflightErr
}

// RestorePreflight keeps own in a.RestoreOwned and returns a.RestoreWarning
// and a.RestoreRefusal.
func (a *Adapter) RestorePreflight(_ context.Context, own engine.Owned) (string, error) {
	a.RestoreOwned = own
	return a.RestoreWarning, a.RestoreRefusal
}

// State returns the running and the persisted value.
func (a *Adapter) State(_ context.Context, name string) (engine.SettingState, error) {
	if err := a.StateErr[name]; err != nil {
		return engine.SettingState{}, err
	}
	s, ok := a.Config.Settings[name]
	if !ok {
		return engine.SettingState{}, fmt.Errorf("no setting %s", name)
	}
	state := engine.SettingState{Live: s.Value, Problem: a.Problems[name], Chunk: a.Chunks[name], Busy: a.Busy[name],
		ReloadedAge: a.Reloaded[name]}
	if age, ok := a.Changed[name]; ok {
		state.Changed, state.StoredAge = true, age
	}
	if p, ok := a.Persisted[name]; ok {
		state.Persisted, state.StoredAge = &p, a.StoredAges[name]
	}
	return state, nil
}

// SetStatement renders like PostgreSQL.
func (a *Adapter) SetStatement(name, value string) (string, error) {
	return fmt.Sprintf("ALTER SYSTEM SET %q TO '%s'", name, value), nil
}

func (a *Adapter) put(name, live string) {
	if short := a.Short[name]; short != 0 {
		if n, err := strconv.ParseInt(live, 10, 64); err == nil {
			live = strconv.FormatInt(n-short, 10)
		}
	}
	s := a.Config.Settings[name]
	s.Value = live
	a.Config.Settings[name] = s
}

// Set stores and applies value.
func (a *Adapter) Set(ctx context.Context, name, value string) error {
	if a.OnSet != nil {
		a.OnSet(ctx, name, value)
	}
	a.Calls = append(a.Calls, "set "+name+" "+value)
	if err := a.SetErr[name]; err != nil {
		return err
	}
	if a.Persisted == nil {
		a.Persisted = map[string]string{}
	}
	a.Persisted[name] = value
	if a.StoredAges == nil {
		a.StoredAges = map[string]time.Duration{}
	}
	a.StoredAges[name] = time.Nanosecond
	a.put(name, value)
	return nil
}

// Restore brings back an earlier state.
func (a *Adapter) Restore(_ context.Context, name string, to engine.SettingState) error {
	a.Calls = append(a.Calls, "restore "+name+" "+to.Live)
	if err := a.RestoreErr[name]; err != nil {
		return err
	}
	if to.Persisted == nil {
		delete(a.Persisted, name)
	} else {
		if a.Persisted == nil {
			a.Persisted = map[string]string{}
		}
		a.Persisted[name] = *to.Persisted
	}
	a.put(name, to.Live)
	return nil
}
