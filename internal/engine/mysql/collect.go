// SPDX-License-Identifier: FSL-1.1-ALv2

package mysql

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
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
	// variableAgesSQL reads how long ago the settings whose rules rest on
	// ratios since server start were set. The server computes the age, so time
	// zones do not matter.
	variableAgesSQL = `SELECT VARIABLE_NAME AS name, UNIX_TIMESTAMP(NOW()) - UNIX_TIMESTAMP(SET_TIME) AS age
FROM performance_schema.variables_info
WHERE SET_TIME IS NOT NULL
  AND VARIABLE_NAME IN ('max_heap_table_size', 'table_open_cache', 'thread_cache_size', 'tmp_table_size')`

	// changedMetric prefixes the age in seconds of a setting changed since
	// server start.
	changedMetric = "variables_info.changed_"

	startupSlack = 5 * time.Second

	// tmpLimitDefault is what tmp_table_size and max_heap_table_size start as.
	tmpLimitDefault = "16777216"
)

const performanceSchemaOff = "performance_schema is OFF: statement digests, wait summaries and sys views were not read; " +
	"set performance_schema=ON in my.cnf and restart to get them"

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
	snap.Uptime = seconds(snap.Metrics["status.Uptime"])
	// FLUSH STATUS starts a few counters again, and only those. Zero seconds
	// means within this second; the age stays above zero, which would mean
	// that the start is unknown.
	if v, ok := snap.Metrics["status.Uptime_since_flush_status"]; ok && seconds(v) < snap.Uptime-time.Second {
		snap.Windows = map[string]time.Duration{flushSource: max(seconds(v), time.Second)}
	}
	snap.Collectors = append(snap.Collectors, "status")

	perfSchema := true
	if row, err := a.one(ctx, performanceSchemaSQL); err != nil {
		warn("performance_schema", err)
	} else if text(row["Value"]) != "ON" {
		perfSchema = false
		if !a.performanceSchemaReported {
			snap.Warnings = append(snap.Warnings, performanceSchemaOff)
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
	if w := openFilesWarning(vars, snap.Metrics["status.Max_used_connections"]); w != "" {
		snap.Warnings = append(snap.Warnings, w)
	}
	a.recentChanges(ctx, v, vars, &snap)
	return snap, ctx.Err()
}

// openFilesWarning reports a nearly reached connection limit that cannot be
// raised, because there is then no recommendation to carry the note.
func openFilesWarning(vars map[string]string, used float64) string {
	limit, okLimit := number(vars["max_connections"])
	files, okFiles := number(vars["open_files_limit"])
	if !okLimit || !okFiles || files <= 0 || used < nearlyFull*limit || limit < files-openFilesReserve {
		return ""
	}
	return fmt.Sprintf("max_connections: no raise, open_files_limit %.0f allows at most %.0f connections; "+
		"raise open_files_limit first", files, max(files-openFilesReserve, 0))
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

// recentChanges records how long ago the settings judged by ratios since
// server start were set, and warns when that holds a raise back. Without
// SELECT on variables_info nothing is recorded.
func (a *Adapter) recentChanges(ctx context.Context, v serverVersion, vars map[string]string, snap *engine.Snapshot) {
	rows, err := a.q.Query(ctx, variableAgesSQL)
	if err != nil {
		return
	}
	memoryEngine := strings.EqualFold(vars["internal_tmp_mem_storage_engine"], "MEMORY")
	var latestTmp string // the temporary table limit set last
	for _, r := range rows {
		name := text(r["name"])
		n, ok := number(r["age"])
		// Values set while starting up are as old as the server.
		if !ok || seconds(n) >= snap.Uptime-startupSlack {
			continue
		}
		if name == "max_heap_table_size" && !memoryEngine {
			continue
		}
		if name == "tmp_table_size" || name == "max_heap_table_size" {
			// SET SESSION moves SET_TIME too, and any application may run it. A
			// global value still at its default was not changed by it.
			if vars[name] == tmpLimitDefault {
				continue
			}
			if latestTmp == "" || n < snap.Metrics[changedMetric+latestTmp] {
				latestTmp = name
			}
		}
		snap.Metrics[changedMetric+name] = n
	}

	warn := func(name, since string, r ratio, ok bool) {
		if _, changed := snap.Metrics[changedMetric+name]; !changed || !ok {
			return
		}
		names := []string{name}
		if since != "" && memoryEngine {
			names = []string{"tmp_table_size", "max_heap_table_size"}
		}
		if _, held := r.since(shareSince(*snap, names...)); held {
			return
		}
		snap.Warnings = append(snap.Warnings, fmt.Sprintf("%s: set%s %s ago, after the statistics began, so they "+
			"do not yet show that the current value falls short; no raise until there is more time at this value, "+
			"or after a server restart", name, since, seconds(snap.Metrics[changedMetric+name]).Round(time.Second)))
	}
	if memoryEngine || v.atLeast(8, 0, 28) {
		r, ok := tmpRatio(snap.Metrics)
		// The server records GLOBAL and SESSION changes alike.
		warn(latestTmp, " (GLOBAL or SESSION)", r, ok)
	}
	r, ok := threadRatio(snap.Metrics)
	warn("thread_cache_size", "", r, ok)
	if size, known := number(vars["table_open_cache"]); known {
		r, ok = tableRatio(snap.Metrics, size)
		warn("table_open_cache", "", r, ok)
	}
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
