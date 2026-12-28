// SPDX-License-Identifier: FSL-1.1-ALv2

package mysql

import (
	"context"
	"fmt"
	"time"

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

const performanceSchemaOff = "performance_schema is OFF: statement digests, wait summaries and sys views were not read; " +
	"set performance_schema=ON in my.cnf and restart to get them"

type collector struct {
	name       string
	sql        string
	since      [3]int // oldest version with the source
	perfSchema bool   // needs performance_schema=ON
	keyed      bool   // one row per metric, in the columns name and count
}

var collectors = []collector{
	{name: "innodb_metrics", sql: innodbMetricsSQL, since: [3]int{8, 0, 0}, keyed: true},
	{name: "statement_digests", sql: digestsSQL, since: [3]int{8, 0, 0}, perfSchema: true},
	{name: "waits", sql: waitsSQL, since: [3]int{8, 0, 0}, perfSchema: true},
	{name: "sys", sql: sysSQL, since: [3]int{8, 0, 0}, perfSchema: true},
	{name: "redo_log_files", sql: redoLogFilesSQL, since: [3]int{8, 0, 30}, perfSchema: true},
}

// Collect reads the statistics available on the server's version. Metrics are
// keyed "<source>.<name>". SHOW GLOBAL STATUS is required; a failure in any
// other source is reported as a warning.
func (a *Adapter) Collect(ctx context.Context) (engine.Snapshot, error) {
	v, err := a.version(ctx)
	if err != nil {
		return engine.Snapshot{}, err
	}
	snap := engine.Snapshot{Metrics: map[string]float64{}, CollectedAt: a.now().UTC()}
	warn := func(name string, err error) {
		snap.Warnings = append(snap.Warnings, fmt.Sprintf("could not read %s: %s", name, firstLine(err)))
	}

	status, err := a.q.Query(ctx, statusSQL)
	if err != nil {
		return engine.Snapshot{}, fmt.Errorf("read status: %w", err)
	}
	for _, r := range status {
		if n, ok := number(r["Value"]); ok {
			snap.Metrics["status."+text(r["Variable_name"])] = n
		}
	}
	snap.Uptime = seconds(snap.Metrics["status.Uptime"])
	// FLUSH STATUS starts some counters again.
	if since := seconds(snap.Metrics["status.Uptime_since_flush_status"]); since > 0 && since < snap.Uptime-time.Second {
		snap.Window = since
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
			warn(c.name, err)
			continue
		}
		snap.Collectors = append(snap.Collectors, c.name)
	}
	if w := a.openFilesWarning(ctx, snap.Metrics["status.Max_used_connections"]); w != "" {
		snap.Warnings = append(snap.Warnings, w)
	}
	return snap, ctx.Err()
}

// openFilesWarning reports a nearly reached connection limit that cannot be
// raised, because there is then no recommendation to carry the note.
func (a *Adapter) openFilesWarning(ctx context.Context, used float64) string {
	vars, err := a.variables(ctx)
	if err != nil {
		return ""
	}
	limit, okLimit := number(vars["max_connections"])
	files, okFiles := number(vars["open_files_limit"])
	if !okLimit || !okFiles || files <= 0 || used < nearlyFull*limit || limit < files-openFilesReserve {
		return ""
	}
	return fmt.Sprintf("max_connections: no raise, open_files_limit %.0f allows at most %.0f connections; "+
		"raise open_files_limit first", files, max(files-openFilesReserve, 0))
}

// collect reads one source into metrics.
func (a *Adapter) collect(ctx context.Context, c collector, metrics map[string]float64) error {
	if c.keyed {
		rows, err := a.q.Query(ctx, c.sql)
		if err != nil {
			return err
		}
		for _, r := range rows {
			if n, ok := number(r["count"]); ok {
				metrics[c.name+"."+text(r["name"])] = n
			}
		}
		return nil
	}
	row, err := a.one(ctx, c.sql)
	if err != nil {
		return err
	}
	for column, value := range row {
		if n, ok := number(value); ok {
			metrics[c.name+"."+column] = n
		}
	}
	return nil
}

func seconds(n float64) time.Duration {
	return time.Duration(max(n, 0) * float64(time.Second))
}
