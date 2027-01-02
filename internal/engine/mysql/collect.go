// SPDX-License-Identifier: FSL-1.1-ALv2

package mysql

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/tupora/tp-tuner/internal/engine"
)

const (
	statusSQL = `SHOW GLOBAL STATUS`

	performanceSchemaSQL = `SHOW GLOBAL VARIABLES LIKE 'performance_schema'`

	innodbMetricsSQL = `SELECT NAME AS name, COUNT AS count
FROM information_schema.INNODB_METRICS
WHERE STATUS = 'enabled'`

	digestsSQL = `SELECT COUNT(*) AS digests,
       COALESCE(SUM(COUNT_STAR), 0) AS count_star,
       COALESCE(SUM(SUM_TIMER_WAIT), 0) AS sum_timer_wait,
       COALESCE(SUM(SUM_ROWS_EXAMINED), 0) AS sum_rows_examined,
       COALESCE(SUM(SUM_ROWS_SENT), 0) AS sum_rows_sent,
       COALESCE(SUM(SUM_CREATED_TMP_TABLES), 0) AS sum_created_tmp_tables,
       COALESCE(SUM(SUM_CREATED_TMP_DISK_TABLES), 0) AS sum_created_tmp_disk_tables,
       COALESCE(SUM(SUM_SORT_MERGE_PASSES), 0) AS sum_sort_merge_passes,
       COALESCE(SUM(SUM_NO_INDEX_USED), 0) AS sum_no_index_used
FROM performance_schema.events_statements_summary_by_digest`

	waitsSQL = `SELECT
       COALESCE(SUM(IF(EVENT_NAME = 'wait/io/file/innodb/innodb_log_file', COUNT_STAR, 0)), 0) AS redo_log_io_count,
       COALESCE(SUM(IF(EVENT_NAME = 'wait/io/file/innodb/innodb_log_file', SUM_TIMER_WAIT, 0)), 0) AS redo_log_io_timer_wait,
       COALESCE(SUM(IF(EVENT_NAME = 'wait/io/file/innodb/innodb_data_file', COUNT_STAR, 0)), 0) AS data_file_io_count,
       COALESCE(SUM(IF(EVENT_NAME = 'wait/io/file/innodb/innodb_data_file', SUM_TIMER_WAIT, 0)), 0) AS data_file_io_timer_wait,
       COALESCE(SUM(IF(EVENT_NAME LIKE 'wait/io/table/%', COUNT_STAR, 0)), 0) AS table_io_count,
       COALESCE(SUM(IF(EVENT_NAME LIKE 'wait/io/table/%', SUM_TIMER_WAIT, 0)), 0) AS table_io_timer_wait,
       COALESCE(SUM(IF(EVENT_NAME LIKE 'wait/lock/table/%', COUNT_STAR, 0)), 0) AS table_lock_count,
       COALESCE(SUM(IF(EVENT_NAME LIKE 'wait/lock/table/%', SUM_TIMER_WAIT, 0)), 0) AS table_lock_timer_wait
FROM performance_schema.events_waits_summary_global_by_event_name`

	// The sys views over INNODB_BUFFER_PAGE are left alone: they scan the
	// whole buffer pool, which is too expensive on a production server.
	sysSQL = `SELECT total_allocated AS memory_total_allocated FROM sys.x$memory_global_total`

	redoLogFilesSQL = `SELECT COUNT(*) AS files, COALESCE(SUM(END_LSN - START_LSN), 0) AS bytes
FROM performance_schema.innodb_redo_log_files`
)

const (
	performanceSchemaUnread = "performance_schema is OFF: statement digests, wait summaries, redo log files and sys views were not read; "
	performanceSchemaOff    = performanceSchemaUnread + selfManagedPerfSchema + " to get them"
)

type collector struct {
	name       string
	sql        string
	since      [3]int   // oldest version with the source
	perfSchema bool     // needs performance_schema=ON
	grants     []string // any of which explains a refusal
	keyed      bool     // one row per metric, in the columns name and count
}

var collectors = []collector{
	{name: "innodb_metrics", sql: innodbMetricsSQL, since: [3]int{8, 0, 0}, keyed: true, grants: []string{grantProcess}},
	{name: "statement_digests", sql: digestsSQL, since: [3]int{8, 0, 0}, perfSchema: true, grants: []string{grantPerfSchema}},
	{name: "waits", sql: waitsSQL, since: [3]int{8, 0, 0}, perfSchema: true, grants: []string{grantPerfSchema}},
	{name: "sys", sql: sysSQL, since: [3]int{8, 0, 0}, perfSchema: true, grants: []string{grantSys, grantPerfSchema}},
	{name: "redo_log_files", sql: redoLogFilesSQL, since: [3]int{8, 0, 30}, perfSchema: true, grants: []string{grantPerfSchema}},
}

// Collect reads the statistics available on the server's version. Metrics are
// keyed "<source>.<name>", and only those in metricKinds are kept. SHOW GLOBAL
// STATUS and the server's identity are required; a failure in any other source
// is reported as a warning.
func (a *Adapter) Collect(ctx context.Context) (engine.Snapshot, error) {
	v, err := a.version(ctx)
	if err != nil {
		return engine.Snapshot{}, err
	}
	snap := engine.Snapshot{Metrics: map[string]float64{}, CollectedAt: a.now().UTC()}
	vars, err := a.variables(ctx)
	if err != nil {
		return engine.Snapshot{}, err
	}
	snap.Server, _ = a.identity(ctx, v, vars)
	// These let a history tell how long the current value was in effect.
	for _, name := range judgedByRatios {
		keep(snap.Metrics, variablePrefix+name, vars[name])
	}
	warn := func(name string, err error) {
		snap.Warnings = append(snap.Warnings, fmt.Sprintf("could not read %s: %s", name, firstLine(err)))
	}

	status, err := a.q.Query(ctx, statusSQL)
	if err != nil {
		return engine.Snapshot{}, fmt.Errorf("read status: %w", err)
	}
	for _, r := range status {
		keep(snap.Metrics, "status."+text(r["Variable_name"]), r["Value"])
	}
	// Zero is a server in its first second, not one whose uptime is unknown,
	// which would hide the restart from a history.
	if v, ok := snap.Metrics["status.Uptime"]; ok {
		snap.Uptime = max(seconds(v), time.Second)
	}
	// FLUSH STATUS starts a few counters again, and only those. Zero seconds
	// means within this second; the age stays above zero, which would mean
	// that the start is unknown.
	if v, ok := snap.Metrics["status.Uptime_since_flush_status"]; ok && seconds(v) < snap.Uptime-time.Second {
		snap.Windows = map[string]time.Duration{flushSource: max(seconds(v), time.Second)}
	}
	snap.Collectors = append(snap.Collectors, "status")
	// The page total follows the variable, so it repeats a size not held.
	if shown, ok := vars[bufferPool]; ok {
		check := a.checkPool(ctx, shown)
		why := check.unverified
		if check.held > 0 {
			keep(snap.Metrics, "status.Innodb_buffer_pool_pages_total", check.pages)
			why = poolDiffers(shown, check.held, check.size)
		}
		// CurrentConfig on this adapter may have said it already.
		if why != "" && !a.poolReported {
			snap.Warnings = append(snap.Warnings, why)
		}
	}

	perfSchema := true
	if row, err := a.one(ctx, performanceSchemaSQL); err != nil {
		warn("performance_schema", err)
	} else if text(row["Value"]) != "ON" {
		perfSchema = false
		if !a.performanceSchemaReported {
			snap.Warnings = append(snap.Warnings, performanceSchemaUnread+
				enablePerfSchema(detectManaged(vars, a.host), "to get them"))
		}
	}

	for _, c := range collectors {
		if !v.atLeast(c.since[0], c.since[1], c.since[2]) || (c.perfSchema && !perfSchema) {
			continue
		}
		if err := a.collect(ctx, c, snap.Metrics); err != nil {
			// Inspect has already named the grant and what it costs.
			if !accessDenied(err) || !a.named(c.grants) {
				warn(c.name, err)
			}
			continue
		}
		snap.Collectors = append(snap.Collectors, c.name)
	}
	return snap, ctx.Err()
}

// named reports whether Inspect named one of the grants as missing.
func (a *Adapter) named(grants []string) bool {
	return slices.ContainsFunc(grants, func(g string) bool { return a.missingGrants[g] })
}

// accessDenied reports whether the server refused for lack of a privilege.
func accessDenied(err error) bool {
	var e *mysql.MySQLError
	if !errors.As(err, &e) {
		return false
	}
	switch e.Number {
	// Database, table, column and global privileges, and an invoker's view
	// over tables the user cannot read.
	case 1044, 1142, 1143, 1227, 1356:
		return true
	}
	return false
}

// collect reads one source into metrics.
func (a *Adapter) collect(ctx context.Context, c collector, metrics map[string]float64) error {
	if c.keyed {
		rows, err := a.q.Query(ctx, c.sql)
		if err != nil {
			return err
		}
		for _, r := range rows {
			keep(metrics, c.name+"."+text(r["name"]), r["count"])
		}
		return nil
	}
	row, err := a.one(ctx, c.sql)
	if err != nil {
		return err
	}
	for column, value := range row {
		keep(metrics, c.name+"."+column, value)
	}
	return nil
}

// keep records a numeric value of a metric that is in metricKinds.
func keep(metrics map[string]float64, name string, value any) {
	if n, ok := number(value); ok && metricKinds[name] != "" {
		metrics[name] = n
	}
}

func seconds(n float64) time.Duration {
	return time.Duration(max(n, 0) * float64(time.Second))
}
