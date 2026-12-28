// SPDX-License-Identifier: FSL-1.1-ALv2

package mysql

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/tupora/tp-tuner/internal/engine"
)

var (
	// metricName matches a metric a source file names in full.
	metricName  = regexp.MustCompile(`"((?:status|innodb_metrics|statement_digests|waits|sys|redo_log_files)\.\w+)"`)
	columnAlias = regexp.MustCompile(`AS ([a-z_]+)`)
)

// A metric that is read but not in the table is never collected, so the rule
// reading it would be silently dead.
func TestEveryMetricReadHasAKind(t *testing.T) {
	kinds := engine.MetricKinds(Name)
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	read := 0
	for _, f := range files {
		if f == "kinds.go" || strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range metricName.FindAllStringSubmatch(string(b), -1) {
			read++
			if kinds[m[1]] == "" {
				t.Errorf("%s reads %s, which is not in the table", f, m[1])
			}
		}
	}
	if read < 20 {
		t.Errorf("found only %d metrics, is the pattern still right?", read)
	}
	// These names are built from the query's list.
	_, list, _ := strings.Cut(variableAgesSQL, "VARIABLE_NAME IN (")
	names := regexp.MustCompile(`'(\w+)'`).FindAllStringSubmatch(list, -1)
	if len(names) == 0 {
		t.Fatal("no setting found in variableAgesSQL")
	}
	for _, m := range names {
		if kinds[changedMetric+m[1]] != engine.MetricGauge {
			t.Errorf("%s is not in the table", changedMetric+m[1])
		}
	}
}

// Collect keeps exactly the table: every entry can be emitted, and the
// hundreds of other values the server reports are left out.
func TestCollectKeepsTheTable(t *testing.T) {
	q := server("8.4.3")
	for name := range metricKinds {
		if status, ok := strings.CutPrefix(name, "status."); ok && status != "Uptime" {
			q.results[statusSQL] = append(q.results[statusSQL], variable(status, "1"))
		}
	}
	q.results[statusSQL] = append(q.results[statusSQL], variable("Aborted_clients", "3"))
	q.results[innodbMetricsSQL] = rows{
		{"name": "log_lsn_checkpoint_age", "count": int64(1)},
		{"name": "log_max_modified_age_async", "count": int64(1)},
		{"name": "lock_deadlocks", "count": int64(1)},
	}
	for _, sql := range []string{digestsSQL, waitsSQL, sysSQL, redoLogFilesSQL} {
		row := map[string]any{}
		for _, m := range columnAlias.FindAllStringSubmatch(sql, -1) {
			row[m[1]] = int64(1)
		}
		q.results[sql] = rows{row}
	}
	for _, name := range []string{"max_heap_table_size", "table_open_cache", "thread_cache_size", "tmp_table_size"} {
		q.results[variableAgesSQL] = append(q.results[variableAgesSQL], map[string]any{"name": name, "age": int64(5)})
	}
	q.results[variablesSQL] = append(q.results[variablesSQL], variable("internal_tmp_mem_storage_engine", "MEMORY"),
		variable("tmp_table_size", "33554432"), variable("max_heap_table_size", "33554432"))

	snap, err := adapter(q).Collect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for name := range snap.Metrics {
		if metricKinds[name] == "" {
			t.Errorf("%s has no declared kind", name)
		}
	}
	for name := range metricKinds {
		if _, ok := snap.Metrics[name]; !ok {
			t.Errorf("declared metric %s is never collected", name)
		}
	}
}

// The kinds that a delta would get wrong.
func TestMetricKinds(t *testing.T) {
	for name, want := range map[string]engine.MetricKind{
		"status.Innodb_os_log_written":          engine.MetricCounter,
		"status.Threads_created":                engine.MetricCounter,
		"status.Max_used_connections":           engine.MetricGauge,
		"status.Open_tables":                    engine.MetricGauge,
		"status.Uptime":                         engine.MetricGauge,
		"status.Uptime_since_flush_status":      engine.MetricGauge,
		"status.Innodb_buffer_pool_pages_free":  engine.MetricGauge,
		"status.Innodb_redo_log_current_lsn":    engine.MetricGauge,
		"status.Innodb_redo_log_checkpoint_lsn": engine.MetricGauge,
		"innodb_metrics.log_lsn_checkpoint_age": engine.MetricGauge,
		"statement_digests.sum_rows_examined":   engine.MetricGauge,
		"waits.data_file_io_timer_wait":         engine.MetricGauge,
		changedMetric + "tmp_table_size":        engine.MetricGauge,
	} {
		if got := engine.MetricKinds(Name)[name]; got != want {
			t.Errorf("%s is %q, want %q", name, got, want)
		}
	}
}
