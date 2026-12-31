// SPDX-License-Identifier: FSL-1.1-ALv2

package postgres

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/tupora/tp-tuner/internal/engine"
	"github.com/tupora/tp-tuner/internal/safety"
)

const (
	uptimeSQL = `SELECT extract(epoch FROM now() - pg_postmaster_start_time())::float8 AS uptime_seconds`

	databaseSQL = `SELECT coalesce(sum(blks_hit), 0)::float8 AS blks_hit,
       coalesce(sum(blks_read), 0)::float8 AS blks_read,
       coalesce(sum(temp_files), 0)::float8 AS temp_files,
       coalesce(sum(temp_bytes), 0)::float8 AS temp_bytes,
       coalesce(sum(xact_commit), 0)::float8 AS xact_commit,
       coalesce(sum(xact_rollback), 0)::float8 AS xact_rollback,
       coalesce(sum(tup_returned), 0)::float8 AS tup_returned,
       coalesce(sum(tup_fetched), 0)::float8 AS tup_fetched,
       coalesce(sum(tup_inserted), 0)::float8 AS tup_inserted,
       coalesce(sum(tup_updated), 0)::float8 AS tup_updated,
       coalesce(sum(tup_deleted), 0)::float8 AS tup_deleted,
       coalesce(sum(deadlocks), 0)::float8 AS deadlocks,
       CASE WHEN bool_or(stats_reset IS NULL AND datid <> 0
                         AND xact_commit + xact_rollback + blks_hit + blks_read > 0)
                 AND coalesce(max(stats_reset) FILTER (WHERE datid <> 0)
                              <= now() - interval '24 hours', true) THEN 0
            ELSE coalesce(extract(epoch FROM now() - max(stats_reset) FILTER (WHERE datid <> 0)), 0)
       END::float8 AS stats_age_seconds,
       CASE WHEN coalesce(bool_or(stats_reset IS NULL) FILTER (WHERE datid <> 0
                         AND xact_commit + xact_rollback + blks_hit + blks_read > 0), true) THEN 0
            ELSE extract(epoch FROM now() - min(stats_reset) FILTER (WHERE datid <> 0
                         AND xact_commit + xact_rollback + blks_hit + blks_read > 0))
       END::float8 AS oldest_age_seconds,
       coalesce(extract(epoch FROM now() - max(stats_reset)
           FILTER (WHERE datname = current_database())), 0)::float8 AS current_age_seconds
FROM pg_stat_database`

	// Before PostgreSQL 17 checkpoint counters live in pg_stat_bgwriter.
	bgwriterSQL = `SELECT checkpoints_timed::float8 AS checkpoints_timed,
       checkpoints_req::float8 AS checkpoints_req,
       buffers_checkpoint::float8 AS buffers_checkpoint,
       buffers_clean::float8 AS buffers_clean,
       buffers_backend::float8 AS buffers_backend,
       coalesce(extract(epoch FROM now() - stats_reset), 0)::float8 AS stats_age_seconds,
       coalesce(extract(epoch FROM stats_reset), 0)::float8 AS reset_at
FROM pg_stat_bgwriter`

	checkpointerSQL = `SELECT num_timed::float8 AS num_timed,
       num_requested::float8 AS num_requested,
       buffers_written::float8 AS buffers_written,
       coalesce(extract(epoch FROM now() - stats_reset), 0)::float8 AS stats_age_seconds,
       coalesce(extract(epoch FROM stats_reset), 0)::float8 AS reset_at
FROM pg_stat_checkpointer`

	// Only columns present in every version from 14 on.
	walSQL = `SELECT wal_records::float8 AS wal_records,
       wal_fpi::float8 AS wal_fpi,
       wal_bytes::float8 AS wal_bytes,
       wal_buffers_full::float8 AS wal_buffers_full,
       coalesce(extract(epoch FROM now() - stats_reset), 0)::float8 AS stats_age_seconds,
       coalesce(extract(epoch FROM stats_reset), 0)::float8 AS reset_at
FROM pg_stat_wal`

	ioSQL = `SELECT coalesce(sum(reads), 0)::float8 AS reads,
       coalesce(sum(writes), 0)::float8 AS writes,
       coalesce(sum(extends), 0)::float8 AS extends,
       coalesce(sum(hits), 0)::float8 AS hits,
       coalesce(sum(evictions), 0)::float8 AS evictions,
       coalesce(extract(epoch FROM now() - max(stats_reset)), 0)::float8 AS stats_age_seconds,
       coalesce(extract(epoch FROM max(stats_reset)), 0)::float8 AS reset_at
FROM pg_stat_io`

	statementsSchemaSQL = `SELECT n.nspname AS schema
FROM pg_extension e JOIN pg_namespace n ON n.oid = e.extnamespace
WHERE e.extname = 'pg_stat_statements'`

	// %s is the schema-qualified, quoted view name.
	statementsSQLFormat = `SELECT count(*)::float8 AS statements,
       coalesce(sum(calls), 0)::float8 AS calls,
       coalesce(sum(shared_blks_hit), 0)::float8 AS shared_blks_hit,
       coalesce(sum(shared_blks_read), 0)::float8 AS shared_blks_read,
       coalesce(sum(temp_blks_written), 0)::float8 AS temp_blks_written
FROM %s`
)

// ageColumn is the age of a view's statistics. It becomes Snapshot.Windows.
// For pg_stat_database it is zero, meaning unknown, when any database with
// activity has no stats_reset, unless another was reset under 24h ago: that
// age is known to be young and must not be hidden. datid 0, the shared
// catalogs, takes no part: it is not a database, and a reset of one of its
// tables' counters stamps it while the databases keep their age.
const ageColumn = "stats_age_seconds"

// oldestAgeColumn is how long ago the earliest of the databases with activity
// was reset, zero when one of them never was. It becomes
// Snapshot.OldestWindows.
const oldestAgeColumn = "oldest_age_seconds"

// resetColumn is when a cluster-wide view was reset, in seconds since the
// epoch. It is what recognizes crash recovery; see crashAge.
const resetColumn = "reset_at"

// currentAgeColumn is the age of the current database's statistics. It becomes
// Snapshot.Window, so that a reset of another database only affects what rests
// on the summed counters.
const currentAgeColumn = "current_age_seconds"

type collector struct {
	name     string
	sql      string
	minMajor int
	maxMajor int // zero means no upper bound
}

var collectors = []collector{
	{name: "pg_stat_bgwriter", sql: bgwriterSQL, minMajor: 13, maxMajor: 16},
	{name: "pg_stat_checkpointer", sql: checkpointerSQL, minMajor: 17},
	{name: "pg_stat_wal", sql: walSQL, minMajor: 14},
	{name: "pg_stat_io", sql: ioSQL, minMajor: 16},
}

// crashAge returns the age of statistics that all began at one moment under
// 24h ago. Since PostgreSQL 15 a crash discards every statistic and leaves the
// databases without a stats_reset, while the postmaster start time does not
// change. What shows it is that crash recovery, like initdb, stamps the
// cluster-wide views with one timestamp.
//
// A view reset by hand has its own moment. pg_stat_reset_shared() without an
// argument (17 and later) takes a timestamp per kind, usually microseconds
// apart; should they all agree, low confidence for 24h is acceptable. The
// limit: after a view is reset by hand, an earlier crash is no longer seen.
func crashAge(moments []float64, age time.Duration) (time.Duration, bool) {
	if len(moments) < 2 || slices.Min(moments) != slices.Max(moments) {
		return 0, false
	}
	return age, age > 0 && age < safety.MinWindow
}

// Collect reads the statistics views available on the server's version.
// Metrics are keyed "<view>.<column>". pg_stat_database is required; a
// failure in any other view is reported as a warning.
func (a *Adapter) Collect(ctx context.Context) (engine.Snapshot, error) {
	v, err := a.version(ctx)
	if err != nil {
		return engine.Snapshot{}, err
	}
	snap := engine.Snapshot{Metrics: map[string]float64{}, Windows: map[string]time.Duration{},
		OldestWindows: map[string]time.Duration{}, CollectedAt: a.now().UTC()}
	up, err := a.one(ctx, uptimeSQL)
	if err != nil {
		return engine.Snapshot{}, fmt.Errorf("read uptime: %w", err)
	}
	snap.Uptime = seconds(up["uptime_seconds"])
	if snap.Server, err = a.identity(ctx); err != nil {
		return engine.Snapshot{}, err
	}

	var moments []float64 // of the cluster-wide views
	var momentAge time.Duration

	add := func(name, sql string) error {
		row, err := a.one(ctx, sql)
		if err != nil {
			return err
		}
		if age, ok := row[ageColumn]; ok {
			snap.Windows[name] = seconds(age)
		}
		if age, ok := row[oldestAgeColumn]; ok {
			snap.OldestWindows[name] = seconds(age)
		}
		if age, ok := row[currentAgeColumn]; ok {
			snap.Window = seconds(age)
		}
		if at, ok := number(row[resetColumn]); ok {
			moments = append(moments, at)
			momentAge = seconds(row[ageColumn])
		}
		for column, value := range row {
			// Only the database age was ever a metric.
			if column == currentAgeColumn || column == oldestAgeColumn || column == resetColumn || column == ageColumn && name != "pg_stat_database" {
				continue
			}
			if n, ok := number(value); ok {
				snap.Metrics[name+"."+column] = n
			}
		}
		snap.Collectors = append(snap.Collectors, name)
		return nil
	}
	warn := func(name string, err error) {
		snap.Warnings = append(snap.Warnings, fmt.Sprintf("could not read %s: %s", name, firstLine(err)))
	}

	if err := add("pg_stat_database", databaseSQL); err != nil {
		return engine.Snapshot{}, fmt.Errorf("read pg_stat_database: %w", err)
	}

	view, err := a.statementsView(ctx)
	switch {
	case err != nil:
		warn("pg_stat_statements", err)
	case view != "":
		if err := add("pg_stat_statements", fmt.Sprintf(statementsSQLFormat, view)); err != nil {
			warn("pg_stat_statements", err)
		}
	}

	for _, c := range collectors {
		if v.major < c.minMajor || (c.maxMajor != 0 && v.major > c.maxMajor) {
			continue
		}
		if err := add(c.name, c.sql); err != nil {
			warn(c.name, err)
		}
	}

	// A database whose start is unknown is as young as what a crash left.
	if age, ok := crashAge(moments, momentAge); ok && v.major >= 15 {
		if snap.Windows["pg_stat_database"] == 0 {
			snap.Windows["pg_stat_database"] = age
		}
		if snap.Window == 0 {
			snap.Window = age
		}
	}
	return snap, ctx.Err()
}

// statementsView returns the qualified pg_stat_statements view, or "" when
// the extension is not installed.
func (a *Adapter) statementsView(ctx context.Context) (string, error) {
	rows, err := a.q.Query(ctx, statementsSchemaSQL)
	if err != nil || len(rows) == 0 {
		return "", err
	}
	return pgx.Identifier{text(rows[0]["schema"]), "pg_stat_statements"}.Sanitize(), nil
}

func firstLine(err error) string {
	line, _, _ := strings.Cut(err.Error(), "\n")
	return line
}
