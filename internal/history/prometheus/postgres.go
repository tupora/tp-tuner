// SPDX-License-Identifier: FSL-1.1-ALv2

package prometheus

import "github.com/tupora/tp-tuner/internal/engine"

func init() { Register(postgresMapping{}) }

// postgresMapping covers prometheus-community/postgres_exporter. The names
// were checked against the source of v0.21.1.
//
// Two collectors it needs are off by default: --collector.postmaster for the
// start time, and --collector.stat_checkpointer for the checkpoint counters of
// PostgreSQL 17 and later. pg_stat_wal, pg_stat_io and pg_stat_statements are
// left unmapped: the default exporter does not expose them in this form.
type postgresMapping struct{}

func (postgresMapping) Engine() string { return "postgres" }

func (postgresMapping) Uptime() Query {
	return Query{
		Metric: "server.start_time", Series: []string{"pg_postmaster_start_time_seconds"},
		Aggregate: Max, Kind: engine.MetricGauge, Hint: "postgres_exporter needs --collector.postmaster",
	}
}

func (postgresMapping) ServerID() (Query, bool) { return Query{}, false }

func (postgresMapping) Queries() []Query {
	counter := func(metric string, required bool, series ...string) Query {
		return Query{Metric: metric, Series: series, Aggregate: Sum, Kind: engine.MetricCounter, Required: required}
	}
	// pg_stat_database has one series per database. The other metrics have no
	// labels of their own.
	database := func(column string, required bool) Query {
		q := counter("pg_stat_database."+column, required, "pg_stat_database_"+column)
		q.Drop = []string{"datid", "datname"}
		return q
	}
	return []Query{
		database("blks_hit", true),
		database("blks_read", true),
		database("xact_commit", true),
		database("xact_rollback", false),
		database("temp_files", false),
		database("temp_bytes", false),
		database("tup_returned", false),
		database("tup_fetched", false),
		database("tup_inserted", false),
		database("tup_updated", false),
		database("tup_deleted", false),
		database("deadlocks", false),
		// Exporters before 0.11 had no _total suffix.
		counter("pg_stat_bgwriter.checkpoints_timed", false,
			"pg_stat_bgwriter_checkpoints_timed_total", "pg_stat_bgwriter_checkpoints_timed"),
		counter("pg_stat_bgwriter.checkpoints_req", false,
			"pg_stat_bgwriter_checkpoints_req_total", "pg_stat_bgwriter_checkpoints_req"),
		counter("pg_stat_checkpointer.num_timed", false, "pg_stat_checkpointer_num_timed_total"),
		counter("pg_stat_checkpointer.num_requested", false, "pg_stat_checkpointer_num_requested_total"),
	}
}
