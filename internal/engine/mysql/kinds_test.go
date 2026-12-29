// SPDX-License-Identifier: FSL-1.1-ALv2

package mysql

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"slices"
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

// Every entry is pinned: a counter taken for a level, or the reverse, changes
// what a history reports without failing anything else.
func TestMetricKinds(t *testing.T) {
	counters := []string{
		"status.Connection_errors_max_connections",
		"status.Connections",
		"status.Created_tmp_disk_tables",
		"status.Created_tmp_tables",
		"status.Innodb_buffer_pool_read_requests",
		"status.Innodb_buffer_pool_reads",
		"status.Innodb_buffer_pool_wait_free",
		"status.Innodb_os_log_written",
		"status.Table_open_cache_hits",
		"status.Table_open_cache_misses",
		"status.Table_open_cache_overflows",
		"status.Threads_created",
	}
	kinds := engine.MetricKinds(Name)
	for name, got := range kinds {
		want := engine.MetricGauge
		if slices.Contains(counters, name) {
			want = engine.MetricCounter
		}
		if got != want {
			t.Errorf("%s is %q, want %q", name, got, want)
		}
	}
	for _, name := range counters {
		if _, ok := kinds[name]; !ok {
			t.Errorf("%s is not in the table", name)
		}
	}
}
