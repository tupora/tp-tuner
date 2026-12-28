// SPDX-License-Identifier: FSL-1.1-ALv2

package mysql

import "github.com/tupora/tp-tuner/internal/engine"

func init() {
	engine.RegisterMetricKinds(Name, metricKinds)
}

// metricKinds lists every metric Collect keeps. SHOW GLOBAL STATUS and
// INNODB_METRICS return hundreds of values, so only those the rules, evidence
// and warnings read, and the fixed columns the collectors select, are here. A
// kind is never derived from a name: a wrong guess would turn a level into a
// delta, or the reverse, without anyone noticing.
var metricKinds = map[string]engine.MetricKind{
	"status.Connection_errors_max_connections": engine.MetricCounter,
	"status.Connections":                       engine.MetricCounter,
	"status.Created_tmp_disk_tables":           engine.MetricCounter,
	"status.Created_tmp_tables":                engine.MetricCounter,
	"status.Innodb_buffer_pool_read_requests":  engine.MetricCounter,
	"status.Innodb_buffer_pool_reads":          engine.MetricCounter,
	"status.Innodb_buffer_pool_wait_free":      engine.MetricCounter,
	"status.Innodb_os_log_written":             engine.MetricCounter,
	"status.Table_open_cache_hits":             engine.MetricCounter,
	"status.Table_open_cache_misses":           engine.MetricCounter,
	"status.Table_open_cache_overflows":        engine.MetricCounter,
	"status.Threads_created":                   engine.MetricCounter,

	"status.Innodb_buffer_pool_pages_dirty":   engine.MetricGauge,
	"status.Innodb_buffer_pool_pages_free":    engine.MetricGauge,
	"status.Innodb_buffer_pool_pages_total":   engine.MetricGauge,
	"status.Innodb_redo_log_capacity_resized": engine.MetricGauge,
	"status.Innodb_redo_log_checkpoint_lsn":   engine.MetricGauge,
	"status.Innodb_redo_log_current_lsn":      engine.MetricGauge,
	"status.Max_used_connections":             engine.MetricGauge, // a high-water mark
	"status.Open_tables":                      engine.MetricGauge,
	"status.Uptime":                           engine.MetricGauge,
	"status.Uptime_since_flush_status":        engine.MetricGauge,

	"innodb_metrics.log_lsn_checkpoint_age":     engine.MetricGauge,
	"innodb_metrics.log_max_modified_age_async": engine.MetricGauge,

	// Sums over performance_schema summary tables are gauges although they
	// grow: monitoring tools TRUNCATE those tables, and as counters each
	// truncation would drop the whole interval.
	"statement_digests.digests":                     engine.MetricGauge,
	"statement_digests.count_star":                  engine.MetricGauge,
	"statement_digests.sum_timer_wait":              engine.MetricGauge,
	"statement_digests.sum_rows_examined":           engine.MetricGauge,
	"statement_digests.sum_rows_sent":               engine.MetricGauge,
	"statement_digests.sum_created_tmp_tables":      engine.MetricGauge,
	"statement_digests.sum_created_tmp_disk_tables": engine.MetricGauge,
	"statement_digests.sum_sort_merge_passes":       engine.MetricGauge,
	"statement_digests.sum_no_index_used":           engine.MetricGauge,
	"waits.redo_log_io_count":                       engine.MetricGauge,
	"waits.redo_log_io_timer_wait":                  engine.MetricGauge,
	"waits.data_file_io_count":                      engine.MetricGauge,
	"waits.data_file_io_timer_wait":                 engine.MetricGauge,
	"waits.table_io_count":                          engine.MetricGauge,
	"waits.table_io_timer_wait":                     engine.MetricGauge,
	"waits.table_lock_count":                        engine.MetricGauge,
	"waits.table_lock_timer_wait":                   engine.MetricGauge,

	"sys.memory_total_allocated": engine.MetricGauge,
	"redo_log_files.files":       engine.MetricGauge,
	"redo_log_files.bytes":       engine.MetricGauge,

	// The ages of the settings changedMetric records.
	changedMetric + "max_heap_table_size": engine.MetricGauge,
	changedMetric + "table_open_cache":    engine.MetricGauge,
	changedMetric + "thread_cache_size":   engine.MetricGauge,
	changedMetric + "tmp_table_size":      engine.MetricGauge,
}
