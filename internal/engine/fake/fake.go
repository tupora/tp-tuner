// SPDX-License-Identifier: FSL-1.1-ALv2

// Package fake is a deterministic in-memory adapter for tests. Its defaults
// look like a small, untuned PostgreSQL 16 server.
package fake

import (
	"context"
	"time"

	"github.com/tupora/tp-tuner/internal/engine"
	"github.com/tupora/tp-tuner/internal/recommend"
)

// Adapter returns the values held in its fields.
type Adapter struct {
	Info     engine.InspectResult
	Snapshot engine.Snapshot
	Config   engine.Config
	Err      error // returned by every method when set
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

// CurrentConfig returns a.Config.
func (a *Adapter) CurrentConfig(context.Context) (engine.Config, error) {
	return a.Config, a.Err
}

// Apply reports that applying is not implemented.
func (a *Adapter) Apply(context.Context, []recommend.Recommendation) error {
	return engine.ErrNotImplemented
}
