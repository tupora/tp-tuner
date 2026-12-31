// SPDX-License-Identifier: FSL-1.1-ALv2

package prometheus

import (
	"fmt"
	"strings"

	"github.com/tupora/tp-tuner/internal/engine"
)

func init() { Register(mysqlMapping{}) }

// mysqlMapping covers prometheus/mysqld_exporter. The names were checked
// against v0.21.0 with MySQL 8.0 and 8.4.
//
// Two collectors it needs are off by default:
// --collect.info_schema.innodb_metrics for the checkpoint age, and
// --collect.perf_schema.eventsstatementssum for the statement sums. The kinds
// are those the snapshot source declares, so that the rules get the same view
// from both.
type mysqlMapping struct{}

func (mysqlMapping) Engine() string { return "mysql" }

// Uptime is taken from the time of the scrape that saw it, not of the grid
// point. Uptime is only as fresh as that scrape, so grid time minus Uptime
// would move by up to a scrape interval, past what history tolerates, and
// report restarts that never happened. A collector that delays the reading of
// Uptime by 5s more than before still does.
//
// It is required: MySQL zeroes its counters on restart, and across an unseen
// one a delta is wrong without having to be negative. It comes from the same
// collector as every other status value.
func (mysqlMapping) Uptime() Query {
	return Query{
		Metric: "server.start_time", Series: []string{"mysql_global_status_uptime"},
		Aggregate: Max, Kind: engine.MetricGauge, Required: true,
		Expr: func(name, selector string) string {
			u := name + "{" + selector + "}"
			// A sample uptime of zero would mean unknown, as in a live read.
			return fmt.Sprintf("timestamp(%s) - clamp_min(%s, 1)", u, u)
		},
	}
}

// ServerID is server_id, from the global_variables collector. It tells apart
// servers that were started too close together for the start time to.
func (mysqlMapping) ServerID() (Query, bool) {
	return Query{
		Metric: "server.id", Series: []string{"mysql_global_variables_server_id"},
		Aggregate: Max, Kind: engine.MetricGauge,
	}, true
}

func (mysqlMapping) Queries() []Query {
	query := func(metric, series string, kind engine.MetricKind) Query {
		aggregate := Max
		if kind == engine.MetricCounter {
			aggregate = Sum
		}
		return Query{Metric: metric, Series: []string{series}, Aggregate: aggregate, Kind: kind}
	}
	// status maps a SHOW GLOBAL STATUS value the exporter names after itself.
	status := func(name string, kind engine.MetricKind) Query {
		return query("status."+name, "mysql_global_status_"+strings.ToLower(name), kind)
	}
	counter := func(name string) Query { return status(name, engine.MetricCounter) }
	gauge := func(name string) Query { return status(name, engine.MetricGauge) }
	required := func(q Query) Query {
		q.Required = true
		return q
	}

	refused := query("status.Connection_errors_max_connections",
		"mysql_global_status_connection_errors_total", engine.MetricCounter)
	refused.Expr = labelled("error", "max_connections")

	// The exporter groups the page counts by state. It leaves out the total,
	// which InnoDB makes the sum of these three.
	free := query("status.Innodb_buffer_pool_pages_free",
		"mysql_global_status_buffer_pool_pages", engine.MetricGauge)
	free.Expr = labelled("state", "free")
	total := query("status.Innodb_buffer_pool_pages_total",
		"mysql_global_status_buffer_pool_pages", engine.MetricGauge)
	total.Expr = pagesTotal

	// Aged from the scrape to the grid point, like the uptime. Otherwise the
	// scrape lag would pass for a FLUSH STATUS.
	flushAge := gauge("Uptime_since_flush_status")
	flushAge.Expr = func(name, selector string) string {
		f := name + "{" + selector + "}"
		return fmt.Sprintf("%s + (time() - timestamp(%s))", f, f)
	}

	out := []Query{
		required(counter("Innodb_buffer_pool_read_requests")),
		required(counter("Innodb_buffer_pool_reads")),
		required(counter("Connections")),
		refused,
		counter("Created_tmp_disk_tables"),
		counter("Created_tmp_tables"),
		counter("Innodb_buffer_pool_wait_free"),
		counter("Innodb_os_log_written"),
		counter("Table_open_cache_hits"),
		counter("Table_open_cache_misses"),
		counter("Table_open_cache_overflows"),
		counter("Threads_created"),
		query("status.Innodb_buffer_pool_pages_dirty",
			"mysql_global_status_buffer_pool_dirty_pages", engine.MetricGauge),
		free,
		total,
		gauge("Innodb_redo_log_capacity_resized"),
		gauge("Innodb_redo_log_checkpoint_lsn"),
		gauge("Innodb_redo_log_current_lsn"),
		gauge("Max_used_connections"),
		gauge("Open_tables"),
		gauge("Threads_connected"),
		flushAge,
	}
	for _, name := range []string{"max_heap_table_size", "table_open_cache", "thread_cache_size", "tmp_table_size"} {
		out = append(out, query("variables."+name, "mysql_global_variables_"+name, engine.MetricGauge))
	}
	for _, name := range []string{"log_lsn_checkpoint_age", "log_max_modified_age_async"} {
		// The subsystem of both is log, and their type value adds no suffix.
		q := query("innodb_metrics."+name, "mysql_info_schema_innodb_metrics_log_"+name, engine.MetricGauge)
		q.Hint = "innodb_metrics.* need mysqld_exporter --collect.info_schema.innodb_metrics " +
			"and innodb_monitor_enable in MySQL"
		out = append(out, q)
	}
	digests := query("statement_digests.sum_created_tmp_disk_tables",
		"mysql_perf_schema_events_statements_sum_created_tmp_disk_tables", engine.MetricGauge)
	digests.Hint = "statement_digests.* need mysqld_exporter --collect.perf_schema.eventsstatementssum"
	return append(out, digests)
}

// labelled narrows a metric by a label. The matcher goes first: the selector
// may be empty, and PromQL allows a trailing comma.
func labelled(label, value string) func(name, selector string) string {
	return func(name, selector string) string {
		return fmt.Sprintf("%s{%s=%q,%s}", name, label, value, selector)
	}
}

// pagesTotal adds up the pages of the buffer pool. Unlike a sum over the
// states, this has no value when one is missing, rather than too small a total.
// With compressed pages InnoDB's misc count can underflow to about 2^64, so
// sums that a float64 cannot hold exactly are dropped.
func pagesTotal(name, selector string) string {
	pages := func(state string) string { return labelled("state", state)(name, selector) }
	return fmt.Sprintf("(%s + ignoring(state) %s + ignoring(state) %s) < %d",
		pages("data"), pages("free"), pages("misc"), int64(1)<<53)
}

// Metrics a rule reads that the exporter cannot give would be listed here, with
// the reason. There are none: it lacks only the page total, which is a sum.
var mysqlUnavailable = map[string]string{}

// mysqlUnread lists the declared metrics that no rule reads, so that they are
// not fetched. The reason is the same within each group.
var mysqlUnread = func() map[string]string {
	out := map[string]string{
		"status.Uptime": "rules read the uptime of the snapshot, which comes from the start time",
	}
	group := func(reason, source string, names ...string) {
		for _, name := range names {
			out[source+"."+name] = reason
		}
	}
	group("no rule reads this digest sum", "statement_digests",
		"digests", "count_star", "sum_timer_wait", "sum_rows_examined", "sum_rows_sent",
		"sum_created_tmp_tables", "sum_sort_merge_passes", "sum_no_index_used")
	group("no rule reads wait summaries", "waits",
		"redo_log_io_count", "redo_log_io_timer_wait", "data_file_io_count", "data_file_io_timer_wait",
		"table_io_count", "table_io_timer_wait", "table_lock_count", "table_lock_timer_wait")
	group("no rule reads the memory total", "sys", "memory_total_allocated")
	group("no rule reads the redo log files", "redo_log_files", "files", "bytes")
	return out
}()
