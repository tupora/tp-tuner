// SPDX-License-Identifier: FSL-1.1-ALv2

package mysql

import (
	"strings"
	"testing"
	"time"

	"github.com/tupora/tp-tuner/internal/recommend"
	"github.com/tupora/tp-tuner/internal/rules"
	"github.com/tupora/tp-tuner/internal/safety"
)

func TestMaxConnectionsRule(t *testing.T) {
	const knob = "max_connections"
	checkRules(t, []ruleCase{
		// max(140 * 1.25, 151 * 1.25), rounded up to ten.
		{name: "nearly full", knob: knob, want: "190", conf: recommend.ConfidenceMedium},
		{name: "refused", knob: knob, want: "190", conf: recommend.ConfidenceHigh,
			edit: metrics(map[string]float64{"status.Connection_errors_max_connections": 4})},
		{name: "headroom", knob: knob, edit: metrics(map[string]float64{"status.Max_used_connections": 100})},
		{name: "barely used", knob: knob, want: "200", conf: recommend.ConfidenceLow,
			edit: func(in *rules.Input) {
				set(in, knob, "1000")
				setMetrics(in, map[string]float64{"status.Max_used_connections": 100})
			}},
		{name: "barely used floor", knob: knob, want: "151",
			edit: func(in *rules.Input) {
				set(in, knob, "1000")
				setMetrics(in, map[string]float64{"status.Max_used_connections": 3})
			}},
		{name: "large but used", knob: knob,
			edit: func(in *rules.Input) {
				set(in, knob, "1000")
				setMetrics(in, map[string]float64{"status.Max_used_connections": 250})
			}},
		{name: "no status", knob: knob, edit: func(in *rules.Input) { in.Snapshot.Metrics = nil }},
	})
}

func TestThreadCacheRule(t *testing.T) {
	const knob = "thread_cache_size"
	checkRules(t, []ruleCase{
		{name: "churn", knob: knob, want: "140", conf: recommend.ConfidenceMedium},
		{name: "heavy churn", knob: knob, want: "140", conf: recommend.ConfidenceHigh,
			edit: metrics(map[string]float64{"status.Threads_created": 6000})},
		{name: "limited by max_connections", knob: knob, want: "151",
			edit: settings(knob, "100")},
		{name: "little churn", knob: knob, edit: metrics(map[string]float64{"status.Threads_created": 500})},
		{name: "few connections", knob: knob,
			edit: metrics(map[string]float64{"status.Connections": 90, "status.Threads_created": 80})},
		{name: "only the warm-up", knob: knob,
			edit: metrics(map[string]float64{"status.Connections": 200, "status.Threads_created": 100})},
		{name: "never shrinks", knob: knob, edit: settings(knob, "200")},
	})
}

func TestThreadCacheZeroIsWithheld(t *testing.T) {
	in := fixture(t)
	set(&in, "thread_cache_size", "0")
	rec, ok := run(t, in)["thread_cache_size"]
	if !ok {
		t.Fatal("no recommendation from the rule")
	}
	out, warnings := safety.Apply([]recommend.Recommendation{rec}, safety.Context{
		Catalog: in.Catalog, Version: in.Version, Host: in.HostInfo, Uptime: in.Snapshot.Uptime,
	})
	all := strings.Join(warnings, "\n")
	if len(out) != 0 || !strings.Contains(all, "thread_cache_size: change to 140 withheld because the setting is currently 0") {
		t.Fatalf("out = %+v, warnings = %v", out, warnings)
	}
}

func TestTableOpenCacheRule(t *testing.T) {
	const knob = "table_open_cache"
	checkRules(t, []ruleCase{
		{name: "full", knob: knob, want: "8000", conf: recommend.ConfidenceMedium},
		{name: "many misses", knob: knob, want: "8000", conf: recommend.ConfidenceHigh,
			edit: metrics(map[string]float64{"status.Table_open_cache_misses": 5000})},
		{name: "no overflows", knob: knob, edit: metrics(map[string]float64{"status.Table_open_cache_overflows": 0})},
		{name: "not full", knob: knob, edit: metrics(map[string]float64{"status.Open_tables": 3000})},
		{name: "few misses", knob: knob, edit: metrics(map[string]float64{"status.Table_open_cache_misses": 50})},
		// (10161 - 10 - 151) / 2
		{name: "file limit", knob: knob, want: "5000", edit: settings("open_files_limit", "10161")},
		{name: "no room in the file limit", knob: knob, edit: settings("open_files_limit", "5000")},
	})

	in := fixture(t)
	set(&in, "open_files_limit", "10161")
	if got := run(t, in)[knob]; len(got.Notes) != 1 || len(got.Evidence) != 4 {
		t.Errorf("record = %+v", got)
	}
}

func TestTmpTableRule(t *testing.T) {
	const tmp, heap = "tmp_table_size", "max_heap_table_size"
	checkRules(t, []ruleCase{
		{name: "spilling", knob: tmp, want: "32", conf: recommend.ConfidenceHigh},
		{name: "spilling heap", knob: heap, want: "32"},
		{name: "some spills", knob: tmp, want: "32", conf: recommend.ConfidenceMedium,
			edit: metrics(map[string]float64{"status.Created_tmp_disk_tables": 300})},
		{name: "small sample", knob: tmp, want: "32", conf: recommend.ConfidenceLow,
			edit: metrics(map[string]float64{"status.Created_tmp_tables": 100, "status.Created_tmp_disk_tables": 90})},
		{name: "few spills", knob: tmp, edit: metrics(map[string]float64{"status.Created_tmp_disk_tables": 100})},
		{name: "few tables", knob: tmp,
			edit: metrics(map[string]float64{"status.Created_tmp_tables": 99, "status.Created_tmp_disk_tables": 99})},
		// Only the smaller of the two limits the in-memory tables.
		{name: "heap larger", knob: heap, edit: settings(heap, "67108864")},
		{name: "heap larger raises tmp", knob: tmp, want: "32", edit: settings(heap, "67108864")},
		// 8 GB / 64 = 128 MB.
		{name: "RAM ceiling", knob: tmp,
			edit: func(in *rules.Input) { set(in, tmp, "134217728"); set(in, heap, "134217728") }},
		{name: "unknown RAM ceiling", knob: tmp, want: "256",
			edit: func(in *rules.Input) {
				in.HostInfo.RAMBytes = 0
				set(in, tmp, "209715200")
				set(in, heap, "209715200")
			}},
	})

	in := fixture(t)
	setMetrics(&in, map[string]float64{"statement_digests.sum_created_tmp_disk_tables": 7})
	got := run(t, in)[tmp]
	if got.Current != "16" || got.Unit != "MB" || len(got.Evidence) != 3 ||
		got.Evidence[2].Metric != "statement_digests.sum_created_tmp_disk_tables" ||
		len(got.Notes) != 1 || !strings.Contains(got.Notes[0], "temptable_max_ram") {
		t.Errorf("record = %+v", got)
	}
}

// ruleKnobs is every knob a MySQL rule can emit.
var ruleKnobs = []string{
	"innodb_buffer_pool_size", "innodb_redo_log_capacity", "innodb_log_file_size",
	"innodb_io_capacity", "innodb_io_capacity_max", "max_connections",
	"thread_cache_size", "table_open_cache", "tmp_table_size", "max_heap_table_size",
}

func TestRuleKnobsAreInTheCatalog(t *testing.T) {
	emitted := map[string]bool{}
	for _, v := range []string{"8.0.28", "8.0.36", "8.4.3"} {
		in := fixture(t)
		in.Version = v
		for knob := range run(t, in) {
			emitted[knob] = true
		}
	}
	for _, knob := range ruleKnobs {
		if !emitted[knob] {
			t.Errorf("no fixture emits %s", knob)
		}
		delete(emitted, knob)
		for _, v := range []string{"8.0", "8.4"} {
			if k, ok := fixture(t).Catalog.Get(knob, v); !ok || k.Durability {
				t.Errorf("%s on %s: in catalog %v, durability %v", knob, v, ok, k.Durability)
			}
		}
	}
	if len(emitted) != 0 {
		t.Errorf("rules emit knobs that are not listed: %v", emitted)
	}
}

func TestMaxConnectionsRefusedAloneDoesNotRaise(t *testing.T) {
	checkRules(t, []ruleCase{{name: "old refusal, peak far below the limit", knob: "max_connections",
		edit: metrics(map[string]float64{
			"status.Max_used_connections": 100, "status.Connection_errors_max_connections": 4,
		})}})
}

func TestMaxConnectionsNotLoweredOnShortWindow(t *testing.T) {
	const knob = "max_connections"
	large := func(uptime, window time.Duration) func(*rules.Input) {
		return func(in *rules.Input) {
			set(in, knob, "1000")
			setMetrics(in, map[string]float64{"status.Max_used_connections": 100})
			in.Snapshot.Uptime, in.Snapshot.Window = uptime, window
		}
	}
	checkRules(t, []ruleCase{
		{name: "flushed a minute ago", knob: knob, edit: large(720*time.Hour, time.Minute)},
		{name: "young server", knob: knob, edit: large(time.Hour, 0)},
		{name: "flushed two days ago", knob: knob, want: "200", edit: large(720*time.Hour, 48*time.Hour)},
	})
	in := fixture(t)
	large(720*time.Hour, 48*time.Hour)(&in)
	windows := map[string]string{}
	for _, e := range run(t, in)[knob].Evidence {
		windows[e.Metric] = e.Window
	}
	// Only the peak is reset by FLUSH STATUS.
	if windows["status.Max_used_connections"] != "since statistics reset 48h0m0s ago" ||
		windows["status.Connection_errors_max_connections"] != "since server start 720h0m0s ago" {
		t.Errorf("windows = %v", windows)
	}
}

func TestMaxConnectionsOpenFilesLimit(t *testing.T) {
	const knob = "max_connections"
	checkRules(t, []ruleCase{
		{name: "limits the raise", knob: knob, want: "180", edit: settings("open_files_limit", "990")},
		{name: "blocks the raise", knob: knob, edit: settings("open_files_limit", "961")},
		// 90 connections, fewer than the current 151: never a reduction.
		{name: "already past the limit", knob: knob, edit: settings("open_files_limit", "900")},
	})
	in := fixture(t)
	set(&in, "open_files_limit", "990")
	if got := run(t, in)[knob]; len(got.Notes) != 2 || !strings.Contains(got.Notes[1], "open_files_limit") {
		t.Errorf("notes = %v", got.Notes)
	}
}

func TestTmpTableRuleByEngine(t *testing.T) {
	const tmp, heap = "tmp_table_size", "max_heap_table_size"
	tempTable := func(edit ...func(*rules.Input)) func(*rules.Input) {
		return func(in *rules.Input) {
			set(in, "internal_tmp_mem_storage_engine", "TempTable")
			for _, e := range edit {
				e(in)
			}
		}
	}
	checkRules(t, []ruleCase{
		{name: "TempTable", knob: tmp, want: "32", edit: tempTable()},
		{name: "TempTable ignores max_heap_table_size", knob: heap, edit: tempTable()},
		{name: "TempTable with a small heap limit", knob: tmp, want: "128",
			edit: tempTable(settings(tmp, "67108864"))},
		{name: "within temptable_max_ram", knob: tmp, want: "24",
			edit: tempTable(settings("temptable_max_ram", "25165824"))},
		{name: "TempTable before 8.0.28", knob: tmp, edit: tempTable(version("8.0.27"))},
		{name: "TempTable on 8.0.28", knob: tmp, want: "32", edit: tempTable(version("8.0.28"))},
		{name: "MEMORY before 8.0.28", knob: heap, want: "32", edit: version("8.0.27")},
	})
}
