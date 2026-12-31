// SPDX-License-Identifier: FSL-1.1-ALv2

package mysql

import (
	"fmt"
	"maps"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/tupora/tp-tuner/internal/engine"
	"github.com/tupora/tp-tuner/internal/history"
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
		{name: "churn", knob: knob, want: "18", conf: recommend.ConfidenceMedium},
		{name: "heavy churn", knob: knob, want: "18", conf: recommend.ConfidenceHigh,
			edit: metrics(map[string]float64{"status.Threads_created": 6000})},
		{name: "limited by max_connections", knob: knob, want: "151",
			edit: settings(knob, "100")},
		{name: "little churn", knob: knob, edit: metrics(map[string]float64{"status.Threads_created": 500})},
		{name: "few connections", knob: knob,
			edit: metrics(map[string]float64{"status.Connections": 90, "status.Threads_created": 80})},
		{name: "only the warm-up", knob: knob,
			edit: metrics(map[string]float64{"status.Connections": 200, "status.Threads_created": 100})},
		// Twice the size, not the peak of 140, which the 2x cap would cut.
		{name: "no jump to the peak", knob: knob, want: "100", edit: settings(knob, "50")},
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
		// (10161 - 10 - 190) / 2, rounded down: the same run raises max_connections.
		{name: "file limit", knob: knob, want: "4980", edit: settings("open_files_limit", "10161")},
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
			in.Snapshot.Uptime = uptime
			if window > 0 {
				in.Snapshot.Windows = map[string]time.Duration{flushSource: window}
			}
		}
	}
	checkRules(t, []ruleCase{
		{name: "flushed this second", knob: knob, edit: large(720*time.Hour, time.Second)},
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

// A flush lowers confidence only where the advice rests on the flushed peak.
func TestFlushLowersOnlyItsOwnConfidence(t *testing.T) {
	in := fixture(t)
	in.Snapshot.Windows = map[string]time.Duration{flushSource: time.Hour}
	recs := run(t, in)
	out, warnings := safety.Apply([]recommend.Recommendation{recs["max_connections"], recs["table_open_cache"]},
		safety.Context{Catalog: in.Catalog, Version: in.Version, Host: in.HostInfo,
			Uptime: in.Snapshot.Uptime, Window: in.Snapshot.Window, SourceWindows: in.Snapshot.Windows})
	if len(out) != 2 || out[0].Confidence != recommend.ConfidenceLow || out[1].Confidence != recommend.ConfidenceMedium {
		t.Fatalf("out = %+v", out)
	}
	if !strings.Contains(strings.Join(warnings, "\n"), "observation window of Max_used_connections is 1h0m0s") {
		t.Errorf("warnings = %q", warnings)
	}
}

// setChanged records, as CurrentConfig does, that the setting was set age
// before the snapshot was taken.
func setChanged(in *rules.Input, name string, age time.Duration) {
	in.Config = engine.Config{Settings: maps.Clone(in.Config.Settings)}
	in.Config.Settings[name+changedAtSuffix] = engine.Setting{
		Value:   in.Snapshot.CollectedAt.Add(-age).Format(time.RFC3339Nano),
		Context: age.String(),
	}
}

// changed is a server up for 72 hours whose named settings were set that long
// ago.
func changed(age time.Duration, values map[string]float64, names ...string) func(*rules.Input) {
	return func(in *rules.Input) {
		setMetrics(in, values)
		for _, name := range names {
			setChanged(in, name, age)
		}
	}
}

func spills(disk, total float64) map[string]float64 {
	return map[string]float64{"status.Created_tmp_disk_tables": disk, "status.Created_tmp_tables": total}
}

func TestTmpTableRuleSinceChange(t *testing.T) {
	const tmp, heap = "tmp_table_size", "max_heap_table_size"
	checks := []ruleCase{
		{name: "just changed", knob: tmp, edit: changed(time.Minute, spills(600, 2000), tmp)},
		// Half the period at this value: the ratio since is at least 0.8.
		{name: "still spilling", knob: tmp, want: "32", conf: recommend.ConfidenceHigh,
			edit: changed(36*time.Hour, spills(1800, 2000), tmp)},
		// At least 0.2, where the measured 0.6 alone would be high confidence.
		{name: "confidence from the bound", knob: tmp, want: "32", conf: recommend.ConfidenceMedium,
			edit: changed(36*time.Hour, spills(1200, 2000), tmp)},
		{name: "all bad, immediately again", knob: tmp, edit: changed(time.Second, spills(2000, 2000), tmp)},
		// 99 and 100 events expected under the current value.
		{name: "all bad, too few events", knob: tmp, edit: changed(36*time.Hour, spills(198, 198), tmp)},
		{name: "all bad, enough events", knob: tmp, want: "32", conf: recommend.ConfidenceLow,
			edit: changed(36*time.Hour, spills(200, 200), tmp)},
		// With the MEMORY engine the newer of the two values counts.
		{name: "one of two just changed", knob: tmp, edit: func(in *rules.Input) {
			changed(36*time.Hour, spills(1800, 2000), tmp)(in)
			changed(time.Minute, nil, heap)(in)
		}},
	}
	// Spills stopped at the change: the ratio is the share of time before it.
	for _, hours := range []int{1, 12, 36, 60, 71} {
		before := float64(72-hours) / 72
		checks = append(checks, ruleCase{name: fmt.Sprintf("stopped %d hours ago", hours), knob: tmp,
			edit: changed(time.Duration(hours)*time.Hour, spills(math.Floor(72000*before), 72000), tmp)})
	}
	checkRules(t, checks)
}

func TestCacheRulesSinceChange(t *testing.T) {
	const thread, table = "thread_cache_size", "table_open_cache"
	lookups := func(misses, hits float64) map[string]float64 {
		return map[string]float64{"status.Table_open_cache_misses": misses, "status.Table_open_cache_hits": hits}
	}
	threads := func(created float64) map[string]float64 {
		return map[string]float64{"status.Threads_created": created}
	}
	checkRules(t, []ruleCase{
		{name: "thread cache just changed", knob: thread, edit: changed(time.Minute, threads(2000), thread)},
		{name: "thread cache still churning", knob: thread, want: "18", conf: recommend.ConfidenceHigh,
			edit: changed(36*time.Hour, threads(9000), thread)},
		{name: "thread cache, all bad at once", knob: thread, edit: changed(time.Second, threads(10000), thread)},
		{name: "table cache just changed", knob: table, edit: changed(time.Minute, lookups(500, 9500), table)},
		{name: "table cache still missing", knob: table, want: "8000", conf: recommend.ConfidenceHigh,
			edit: changed(36*time.Hour, lookups(9000, 1000), table)},
		{name: "table cache, all bad at once", knob: table, edit: changed(time.Second, lookups(10000, 0), table)},
		{name: "table cache, too few lookups since", knob: table, edit: changed(36*time.Hour, lookups(198, 0), table)},
		{name: "table cache, enough lookups since", knob: table, want: "8000",
			edit: changed(36*time.Hour, lookups(200, 0), table)},
		// An unchanged cache has no minimum, as before.
		{name: "table cache unchanged, few lookups", knob: table, want: "8000", edit: metrics(lookups(50, 0))},
	})
}

// A bound that would turn an increase into a reduction, or the reverse, drops
// the recommendation.
func TestBuildDoesNotReverseAChange(t *testing.T) {
	in := fixture(t)
	for _, p := range []proposal{
		// Below the minimum of 128 MB and going down.
		{knob: "innodb_buffer_pool_size", current: 96, want: 64},
		// Above the maximum of 16384 and going up.
		{knob: "thread_cache_size", current: 20000, want: 30000},
	} {
		if got := build(in, p); len(got) != 0 {
			t.Errorf("%+v: %+v", p, got)
		}
	}
}

// A history gives the peak of its last sample. A reduction is judged by the
// highest one in the window, a raise by the last.
func TestMaxConnectionsByTheHighestPeak(t *testing.T) {
	const knob, peak = "max_connections", "status.Max_used_connections"
	samples := func(current string, values ...float64) rules.Input {
		in := fixture(t)
		set(&in, knob, current)
		end := in.Snapshot.CollectedAt
		s := history.Series{Kinds: engine.MetricKinds(Name)}
		for i, v := range values {
			ago := time.Duration(len(values)-1-i) * 24 * time.Hour
			m := map[string]float64{"status.Connection_errors_max_connections": 0}
			if v >= 0 {
				m[peak] = v
			}
			s.Samples = append(s.Samples, history.Sample{At: end.Add(-ago), Uptime: 720*time.Hour - ago, Metrics: m})
		}
		a, err := history.Analyze(s)
		if err != nil {
			t.Fatal(err)
		}
		in.Snapshot = a.View()
		return in
	}

	got := run(t, samples("1000", 100, 240, 100))
	if rec, ok := got[knob]; !ok || rec.Recommended != "480" {
		t.Fatalf("lowered by the highest peak: %+v", rec)
	}
	e := evidenceOf(got[knob])[peak]
	if e.Value != "240" || e.Window != "highest of the samples since 2026-01-02 00:00 UTC" {
		t.Errorf("evidence = %+v", e)
	}
	if rec, ok := run(t, samples("1000", 100, 250, 100))[knob]; ok {
		t.Errorf("used too much to lower: %+v", rec)
	}
	// The raise is sized by the last sample: the peak of 300 would give 380.
	if rec, ok := run(t, samples("151", 100, 300, 140))[knob]; !ok || rec.Recommended != "190" {
		t.Errorf("raised by the last peak: %+v", rec)
	}
	// A negative value is a snapshot without the peak, which the window of the
	// highest one does not reach back to.
	e = evidenceOf(run(t, samples("1000", -1, 240, 100))[knob])[peak]
	if e.Value != "240" || e.Window != "highest of the samples since 2026-01-03 00:00 UTC" {
		t.Errorf("evidence without an early peak = %+v", e)
	}
	// The old peak of 140 would raise a limit of 151 again on every run.
	if rec, ok := run(t, samples("151", 100, 140, 100))[knob]; ok {
		t.Errorf("raised on an old peak: %+v", rec)
	}
}

// Without the count of refused connections, none may have been refused.
func TestMaxConnectionsNotLoweredWithoutRefusedCount(t *testing.T) {
	const knob = "max_connections"
	large := func(refused float64, known bool) func(*rules.Input) {
		return func(in *rules.Input) {
			set(in, knob, "1000")
			setMetrics(in, map[string]float64{"status.Max_used_connections": 100,
				"status.Connection_errors_max_connections": refused})
			if !known {
				delete(in.Snapshot.Metrics, "status.Connection_errors_max_connections")
			}
		}
	}
	checkRules(t, []ruleCase{
		{name: "none refused", knob: knob, want: "200", edit: large(0, true)},
		{name: "some refused", knob: knob, edit: large(4, true)},
		{name: "unknown", knob: knob, edit: large(0, false)},
	})
}

// FLUSH STATUS restarts the peak but not Threads_created, which still counts
// the first filling of the server.
func TestThreadCacheWarmUpAfterAFlush(t *testing.T) {
	const knob = "thread_cache_size"
	flushed := func(created float64) func(*rules.Input) {
		return func(in *rules.Input) {
			in.Snapshot.Windows = map[string]time.Duration{flushSource: time.Hour}
			setMetrics(in, map[string]float64{"status.Max_used_connections": 20,
				"status.Connections": 1000, "status.Threads_created": created})
		}
	}
	checkRules(t, []ruleCase{
		// Up to max_connections of 151.
		{name: "may be the first filling", knob: knob, edit: flushed(140)},
		{name: "more than ever fit", knob: knob, want: "18", edit: flushed(152)},
		// 150 connections, before the limit of 151 was lowered to 100.
		{name: "limit lowered since the peak", knob: knob, edit: func(in *rules.Input) {
			flushed(140)(in)
			set(in, "max_connections", "100")
			setMetrics(in, map[string]float64{"status.Max_used_connections": 150})
		}},
		{name: "not flushed", knob: knob, want: "18", edit: metrics(map[string]float64{
			"status.Max_used_connections": 20, "status.Connections": 1000, "status.Threads_created": 140})},
	})
}

// The same run may raise max_connections, whose descriptors the table cache
// then has to leave free.
func TestTableOpenCacheCountsTheRaisedConnections(t *testing.T) {
	const knob = "table_open_cache"
	in := fixture(t)
	set(&in, "open_files_limit", "10161")
	set(&in, "max_connections", "1000")
	setMetrics(&in, map[string]float64{"status.Max_used_connections": 900})
	got := run(t, in)
	// (10161 - 10 - 1250) / 2, rounded down.
	if got["max_connections"].Recommended != "1250" || got[knob].Recommended != "4450" {
		t.Errorf("max_connections = %+v, table_open_cache = %+v", got["max_connections"], got[knob])
	}
	// A reduction frees nothing until it is applied.
	setMetrics(&in, map[string]float64{"status.Max_used_connections": 100})
	got = run(t, in)
	// (10161 - 10 - 1000) / 2, rounded down.
	if got["max_connections"].Recommended != "200" || got[knob].Recommended != "4575" {
		t.Errorf("max_connections = %+v, table_open_cache = %+v", got["max_connections"], got[knob])
	}
}
