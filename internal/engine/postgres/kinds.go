// SPDX-License-Identifier: FSL-1.1-ALv2

package postgres

import "github.com/tupora/tp-tuner/internal/engine"

func init() { engine.RegisterMetricKinds(Name, metricKinds) }

const (
	counterKind = engine.MetricCounter
	gaugeKind   = engine.MetricGauge
)

// metricKinds declares every metric Collect can emit.
var metricKinds = map[string]engine.MetricKind{
	"pg_stat_database.blks_hit":          counterKind,
	"pg_stat_database.blks_read":         counterKind,
	"pg_stat_database.temp_files":        counterKind,
	"pg_stat_database.temp_bytes":        counterKind,
	"pg_stat_database.xact_commit":       counterKind,
	"pg_stat_database.xact_rollback":     counterKind,
	"pg_stat_database.tup_returned":      counterKind,
	"pg_stat_database.tup_fetched":       counterKind,
	"pg_stat_database.tup_inserted":      counterKind,
	"pg_stat_database.tup_updated":       counterKind,
	"pg_stat_database.tup_deleted":       counterKind,
	"pg_stat_database.deadlocks":         counterKind,
	"pg_stat_database.stats_age_seconds": gaugeKind,

	"pg_stat_bgwriter.checkpoints_timed":  counterKind,
	"pg_stat_bgwriter.checkpoints_req":    counterKind,
	"pg_stat_bgwriter.buffers_checkpoint": counterKind,
	"pg_stat_bgwriter.buffers_clean":      counterKind,
	"pg_stat_bgwriter.buffers_backend":    counterKind,

	"pg_stat_checkpointer.num_timed":       counterKind,
	"pg_stat_checkpointer.num_requested":   counterKind,
	"pg_stat_checkpointer.buffers_written": counterKind,

	"pg_stat_wal.wal_records":      counterKind,
	"pg_stat_wal.wal_fpi":          counterKind,
	"pg_stat_wal.wal_bytes":        counterKind,
	"pg_stat_wal.wal_buffers_full": counterKind,

	"pg_stat_io.reads":     counterKind,
	"pg_stat_io.writes":    counterKind,
	"pg_stat_io.extends":   counterKind,
	"pg_stat_io.hits":      counterKind,
	"pg_stat_io.evictions": counterKind,

	// The pg_stat_statements sums are gauges, not counters: they add up a
	// bounded table whose entries are evicted, so they can go down on a busy
	// server without any restart or reset.
	"pg_stat_statements.statements":        gaugeKind,
	"pg_stat_statements.calls":             gaugeKind,
	"pg_stat_statements.shared_blks_hit":   gaugeKind,
	"pg_stat_statements.shared_blks_read":  gaugeKind,
	"pg_stat_statements.temp_blks_written": gaugeKind,
}
