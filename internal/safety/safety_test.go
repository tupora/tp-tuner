// SPDX-License-Identifier: FSL-1.1-ALv2

package safety

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tupora/tp-tuner/internal/hostinfo"
	"github.com/tupora/tp-tuner/internal/knobs"
	"github.com/tupora/tp-tuner/internal/recommend"
)

func testContext(t *testing.T) Context {
	t.Helper()
	catalog, err := knobs.Load("postgres")
	if err != nil {
		t.Fatal(err)
	}
	return Context{
		Catalog: catalog, Version: "16.4", Uptime: 72 * time.Hour,
		Host: hostinfo.Info{RAMBytes: 8 << 30},
		Current: map[string]Setting{
			"shared_buffers":         {Value: "16384", Unit: "8kB"},
			"max_connections":        {Value: "100"},
			"work_mem":               {Value: "4096", Unit: "kB"},
			"autovacuum_max_workers": {Value: "3"},
			"maintenance_work_mem":   {Value: "65536", Unit: "kB"},
		},
	}
}

func rec(knob, current, recommended, unit string) recommend.Recommendation {
	return recommend.Recommendation{
		Knob: knob, Current: current, Recommended: recommended, Unit: unit,
		Confidence: recommend.ConfidenceHigh, ApplyMethod: recommend.ApplyAlterSystem,
	}
}

func contains(warnings []string, substr string) bool {
	return strings.Contains(strings.Join(warnings, "\n"), substr)
}

func TestMemoryBudget(t *testing.T) {
	c := testContext(t)
	// 8 GB * 0.75 = 6144 MB. 2048 + 100*64 + 3*64 = 8640 MB, so work_mem
	// gives way: (6144 - 2048 - 192) MB / 100 = 39976 kB.
	in := []recommend.Recommendation{
		rec("shared_buffers", "128", "2048", "MB"),
		rec("work_mem", "4096", "65536", "kB"),
	}
	out, _ := guardMemory(append([]recommend.Recommendation(nil), in...), c)
	if len(out) != 2 || out[0].Recommended != "2048" || out[1].Recommended != "39976" {
		t.Fatalf("out = %+v", out)
	}
	if len(out[1].Notes) != 1 {
		t.Fatalf("notes = %v", out[1].Notes)
	}

	// With a small ratio the work_mem increase is dropped entirely and
	// shared_buffers is scaled back too.
	c.RAMRatio = 0.1 // 819.2 MB
	out, warnings := guardMemory(append([]recommend.Recommendation(nil), in...), c)
	if len(out) != 1 || out[0].Knob != "shared_buffers" || out[0].Recommended != "227" {
		t.Fatalf("out = %+v", out)
	}
	if !contains(warnings, "work_mem: increase dropped") {
		t.Fatalf("warnings = %v", warnings)
	}

	// A current configuration that is already over budget is reported.
	c.RAMRatio = 0.05
	_, warnings = guardMemory(nil, c)
	if !contains(warnings, "above the") {
		t.Fatalf("warnings = %v", warnings)
	}

	c.Host.RAMBytes = 0
	_, warnings = guardMemory(in, c)
	if !contains(warnings, "host RAM is unknown") {
		t.Fatalf("warnings = %v", warnings)
	}
}

func TestCap(t *testing.T) {
	out, warnings := guardCap([]recommend.Recommendation{
		rec("shared_buffers", "128", "2048", "MB"),
		rec("random_page_cost", "4", "1.1", ""),
		rec("work_mem", "4096", "6000", "kB"),
		rec("autovacuum_vacuum_cost_limit", "-1", "400", ""),
		rec("synchronous_commit", "on", "off", ""),
		rec("effective_io_concurrency", "0", "200", ""),
		rec("max_parallel_workers_per_gather", "1", "0", ""),
		rec("max_parallel_workers", "0", "0", ""),
		rec("autovacuum_work_mem", "-1", "-1", "kB"),
	}, Context{})
	want := []string{"256", "2", "6000", "off", "0", "-1"}
	if len(out) != len(want) {
		t.Fatalf("out = %+v", out)
	}
	for i, r := range out {
		if r.Recommended != want[i] {
			t.Errorf("%s = %s, want %s", r.Knob, r.Recommended, want[i])
		}
	}
	if len(out[0].Notes) != 1 || len(out[2].Notes) != 0 {
		t.Errorf("notes: %v / %v", out[0].Notes, out[2].Notes)
	}
	for _, warning := range []string{
		"autovacuum_vacuum_cost_limit: change to 400 withheld because the setting is currently -1",
		"effective_io_concurrency: change to 200 withheld because the setting is currently 0 (usually switched off on purpose)",
		"max_parallel_workers_per_gather: no change possible",
	} {
		if !contains(warnings, warning) {
			t.Errorf("warnings = %v, want %q", warnings, warning)
		}
	}
	if len(warnings) != 3 {
		t.Errorf("warnings = %v", warnings)
	}
}

func TestWindow(t *testing.T) {
	for _, c := range []Context{
		{Uptime: time.Hour},
		{},
		{Uptime: 100 * time.Hour, Window: time.Hour},
	} {
		out, warnings := guardWindow([]recommend.Recommendation{rec("work_mem", "1", "2", "kB")}, c)
		if out[0].Confidence != recommend.ConfidenceLow || !contains(warnings, "under 24h") {
			t.Errorf("%+v: %v %v", c, out[0].Confidence, warnings)
		}
	}
	out, warnings := guardWindow([]recommend.Recommendation{rec("work_mem", "1", "2", "kB")}, Context{Uptime: 24 * time.Hour})
	if out[0].Confidence != recommend.ConfidenceHigh || warnings != nil {
		t.Errorf("%v %v", out[0].Confidence, warnings)
	}
}

func TestDurability(t *testing.T) {
	c := testContext(t)
	in := func() []recommend.Recommendation {
		return []recommend.Recommendation{
			rec("fsync", "on", "off", ""), rec("synchronous_commit", "on", "off", ""),
			rec("full_page_writes", "on", "off", ""), rec("work_mem", "4096", "8192", "kB"),
		}
	}
	out, warnings := guardDurability(in(), c)
	if len(out) != 1 || out[0].Knob != "work_mem" || len(warnings) != 3 {
		t.Fatalf("out = %+v, warnings = %v", out, warnings)
	}
	c.AllowDurability = true
	if out, _ := guardDurability(in(), c); len(out) != 4 {
		t.Fatalf("out = %+v", out)
	}
}

func TestManaged(t *testing.T) {
	out, warnings := guardManaged([]recommend.Recommendation{rec("work_mem", "1", "2", "kB")}, Context{ManagedService: "Amazon RDS"})
	if out[0].ApplyMethod != recommend.ApplyAdviceOnly || !contains(warnings, "Amazon RDS") {
		t.Fatalf("out = %+v, warnings = %v", out, warnings)
	}
}

func TestApplyDoesNotModifyInput(t *testing.T) {
	c := testContext(t)
	c.Uptime = time.Hour
	in := []recommend.Recommendation{rec("fsync", "on", "off", ""), rec("shared_buffers", "128", "2048", "MB")}
	out, _ := Apply(in, c)
	if len(out) != 1 || out[0].Recommended != "256" {
		t.Fatalf("out = %+v", out)
	}
	if in[0].Knob != "fsync" || in[1].Recommended != "2048" || in[1].Confidence != recommend.ConfidenceHigh {
		t.Fatalf("input modified: %+v", in)
	}
}

// resting returns a high confidence recommendation whose evidence comes from
// the named statistics views.
func resting(knob string, sources ...string) recommend.Recommendation {
	r := rec(knob, "1", "2", "MB")
	for _, s := range sources {
		r.Evidence = append(r.Evidence, recommend.Evidence{Metric: s + ".x", Source: s})
	}
	return r
}

func TestSourceWindow(t *testing.T) {
	c := Context{Uptime: 72 * time.Hour, SourceWindows: map[string]time.Duration{
		"pg_stat_checkpointer": time.Hour,
		"pg_stat_wal":          48 * time.Hour,
	}}
	out, warnings := guardWindow([]recommend.Recommendation{
		resting("max_wal_size", "pg_stat_wal", "pg_stat_checkpointer"),
		resting("checkpoint_completion_target", "pg_stat_checkpointer"),
		resting("work_mem", "pg_stat_wal"),
		resting("effective_cache_size"),
	}, c)
	for i, want := range []recommend.Confidence{
		recommend.ConfidenceLow, recommend.ConfidenceLow, recommend.ConfidenceHigh, recommend.ConfidenceHigh,
	} {
		if out[i].Confidence != want {
			t.Errorf("%s: confidence = %s, want %s", out[i].Knob, out[i].Confidence, want)
		}
	}
	want := []string{"observation window of pg_stat_checkpointer is 1h0m0s, under 24h: confidence lowered to low"}
	if !slices.Equal(warnings, want) {
		t.Errorf("warnings = %q, want %q", warnings, want)
	}
}

func TestSourceWindowUnknownStart(t *testing.T) {
	const (
		high   = recommend.ConfidenceHigh
		medium = recommend.ConfidenceMedium
		low    = recommend.ConfidenceLow
		capped = "start of pg_stat_database statistics is unknown: confidence capped at medium"
		young  = "observation window of pg_stat_wal is 1h0m0s, under 24h: confidence lowered to low"
	)
	c := Context{Uptime: 72 * time.Hour, SourceWindows: map[string]time.Duration{
		"pg_stat_database": 0,
		"pg_stat_wal":      time.Hour,
	}}
	for _, tc := range []struct {
		name     string
		in, want recommend.Confidence
		sources  []string
		warnings []string
	}{
		{"high is capped", high, medium, []string{"pg_stat_database"}, []string{capped}},
		{"medium stays", medium, medium, []string{"pg_stat_database"}, []string{capped}},
		{"low is not raised", low, low, []string{"pg_stat_database"}, []string{capped}},
		{"not cited", high, high, nil, nil},
		{"unknown then young", high, low, []string{"pg_stat_database", "pg_stat_wal"}, []string{capped, young}},
		{"young then unknown", high, low, []string{"pg_stat_wal", "pg_stat_database"}, []string{young, capped}},
	} {
		r := resting("work_mem", tc.sources...)
		r.Confidence = tc.in
		out, warnings := guardWindow([]recommend.Recommendation{r}, c)
		if out[0].Confidence != tc.want {
			t.Errorf("%s: confidence = %s, want %s", tc.name, out[0].Confidence, tc.want)
		}
		if !slices.Equal(warnings, tc.warnings) {
			t.Errorf("%s: warnings = %q, want %q", tc.name, warnings, tc.warnings)
		}
	}
}

// A short or unknown server observation wins over the cap for unknown starts.
func TestYoungServerWithUnknownStart(t *testing.T) {
	unknown := map[string]time.Duration{"pg_stat_database": 0}
	for _, c := range []Context{
		{SourceWindows: unknown},
		{Uptime: time.Hour, SourceWindows: unknown},
		{Uptime: 72 * time.Hour, Window: time.Hour, SourceWindows: unknown},
	} {
		out, _ := guardWindow([]recommend.Recommendation{resting("work_mem", "pg_stat_database")}, c)
		if out[0].Confidence != recommend.ConfidenceLow {
			t.Errorf("%+v: confidence = %s", c, out[0].Confidence)
		}
	}
}

// The warning names whichever of the two periods is the short one.
func TestWindowWarningNamesTheLimit(t *testing.T) {
	for _, tc := range []struct {
		c    Context
		want string
	}{
		{Context{Uptime: time.Hour}, "server uptime is 1h0m0s, under 24h: confidence lowered to low"},
		{Context{Uptime: time.Hour, Window: 2 * time.Hour}, "server uptime is 1h0m0s, under 24h: confidence lowered to low"},
		{Context{Uptime: 100 * time.Hour, Window: time.Hour}, "observation window is 1h0m0s, under 24h: confidence lowered to low"},
		{Context{}, "server uptime is unknown, treated as under 24h: confidence lowered to low"},
		{Context{Window: time.Hour}, "server uptime is unknown, treated as under 24h: confidence lowered to low"},
	} {
		_, warnings := guardWindow(nil, tc.c)
		if !slices.Equal(warnings, []string{tc.want}) {
			t.Errorf("%+v: warnings = %q, want %q", tc.c, warnings, tc.want)
		}
	}
}

// Before PostgreSQL 17 an autovacuum worker uses at most 1 GB.
func TestMemoryBudgetWorkerCap(t *testing.T) {
	// 8 GB * 0.75 = 6144 MB, work_mem asks for more than what is left.
	for _, tc := range []struct {
		version, autovacuumMem, maintenanceMem, want string
	}{
		// (6144 - 128 - 3*1024) MB / 100 = 30146 kB.
		{"16.4", "2097152", "65536", "30146"},
		{"16.4", "-1", "2097152", "30146"},
		// (6144 - 128 - 3*2048) MB is below zero: the increase is dropped.
		{"17.2", "2097152", "65536", ""},
		{"17.2", "-1", "2097152", ""},
		{"", "2097152", "65536", ""},
	} {
		c := testContext(t)
		c.Version = tc.version
		c.Current["autovacuum_work_mem"] = Setting{Value: tc.autovacuumMem, Unit: "kB"}
		c.Current["maintenance_work_mem"] = Setting{Value: tc.maintenanceMem, Unit: "kB"}
		out, _ := guardMemory([]recommend.Recommendation{rec("work_mem", "4096", "65536", "kB")}, c)
		var got string
		if len(out) == 1 {
			got = out[0].Recommended
		}
		if got != tc.want {
			t.Errorf("%+v: work_mem = %q, want %q", tc, got, tc.want)
		}
	}
}

// An increase of maintenance_work_mem counts only up to the cap: above it,
// it costs nothing more.
func TestMemoryBudgetWorkerCapWeight(t *testing.T) {
	grow := func(current, workMemKB string) (string, int) {
		c := testContext(t)
		c.Current["maintenance_work_mem"] = Setting{Value: current, Unit: "kB"}
		c.Current["work_mem"] = Setting{Value: workMemKB, Unit: "kB"}
		out, warnings := guardMemory([]recommend.Recommendation{rec("maintenance_work_mem", "64", "2047", "MB")}, c)
		if len(out) != 1 {
			return "", len(warnings)
		}
		return out[0].Recommended, len(warnings)
	}
	// 128 + 100*20 + 3*1024 = 5200 MB fits in 6144 MB.
	if got, warnings := grow("65536", "20480"); got != "2047" || warnings != 0 {
		t.Errorf("fits: %q, %d warnings", got, warnings)
	}
	// 128 + 100*40 = 4128 MB leaves 672 MB for each of the 3 workers.
	if got, _ := grow("65536", "40960"); got != "672" {
		t.Errorf("scaled below the cap: %q, want 672", got)
	}
	// Already at the cap, so more costs nothing even over budget.
	if got, _ := grow("1048576", "61440"); got != "2047" {
		t.Errorf("at the cap: %q, want 2047", got)
	}
}

func TestMemoryBudgetWarningNamesTheExcess(t *testing.T) {
	review := func(set map[string]string) string {
		c := testContext(t)
		c.Version = "17.2"
		c.Current["autovacuum_work_mem"] = Setting{Value: "-1", Unit: "kB"}
		for name, value := range set {
			c.Current[name] = Setting{Value: value, Unit: c.Current[name].Unit}
		}
		_, warnings := guardMemory(nil, c)
		_, names, _ := strings.Cut(strings.Join(warnings, "\n"), "; review ")
		return names
	}
	for _, tc := range []struct {
		name string
		set  map[string]string
		want string
	}{
		// 128 + 400 + 8*1024 MB.
		{"autovacuum_work_mem", map[string]string{"autovacuum_work_mem": "1048576", "autovacuum_max_workers": "8"},
			"autovacuum_max_workers and autovacuum_work_mem (8192 MB)"},
		{"maintenance_work_mem", map[string]string{"maintenance_work_mem": "2097152", "autovacuum_max_workers": "4"},
			"autovacuum_max_workers and maintenance_work_mem (8192 MB)"},
		{"work_mem", map[string]string{"work_mem": "102400"},
			"max_connections and work_mem (10000 MB)"},
		// No single term covers the excess: 4096 + 3200 + 3072 MB.
		{"several", map[string]string{"shared_buffers": "524288", "work_mem": "32768", "autovacuum_work_mem": "1048576"},
			"shared_buffers (4096 MB), max_connections and work_mem (3200 MB), " +
				"autovacuum_max_workers and autovacuum_work_mem (3072 MB)"},
		// 128 + 6000 + 192 MB: a small term that alone covers the excess counts.
		{"small but enough", map[string]string{"work_mem": "61440"},
			"max_connections and work_mem (6000 MB), autovacuum_max_workers and maintenance_work_mem (192 MB)"},
	} {
		if got := review(tc.set); got != tc.want {
			t.Errorf("%s: review %q, want %q", tc.name, got, tc.want)
		}
	}
}

// With autovacuum_work_mem set, maintenance_work_mem is not in the budget, so
// work_mem being over it alone does not drop the increase.
func TestMemoryBudgetKeepsMaintenanceWorkMem(t *testing.T) {
	c := testContext(t)
	c.Current["autovacuum_work_mem"] = Setting{Value: "65536", Unit: "kB"}
	c.Current["work_mem"] = Setting{Value: "102400", Unit: "kB"} // 100*100 MB
	out, _ := guardMemory([]recommend.Recommendation{rec("maintenance_work_mem", "64", "512", "MB")}, c)
	if len(out) != 1 || out[0].Recommended != "512" || len(out[0].Notes) != 0 {
		t.Fatalf("out = %+v", out)
	}
}

// Autovacuum workers use autovacuum_work_mem instead of maintenance_work_mem
// when it is set.
func TestMemoryBudgetAutovacuumWorkMem(t *testing.T) {
	withAutovacuumMem := func(kB string) Context {
		c := testContext(t)
		c.Current["autovacuum_work_mem"] = Setting{Value: kB, Unit: "kB"}
		return c
	}
	workMem := func() []recommend.Recommendation {
		return []recommend.Recommendation{rec("work_mem", "4096", "65536", "kB")}
	}
	// 8 GB * 0.75 = 6144 MB. With 1 GB per autovacuum worker:
	// (6144 - 128 - 3*1024) MB / 100 = 30146 kB.
	out, _ := guardMemory(workMem(), withAutovacuumMem("1048576"))
	if len(out) != 1 || out[0].Recommended != "30146" {
		t.Errorf("set: out = %+v", out)
	}
	// -1 means maintenance_work_mem: (6144 - 128 - 3*64) MB / 100 = 59637 kB.
	out, _ = guardMemory(workMem(), withAutovacuumMem("-1"))
	if len(out) != 1 || out[0].Recommended != "59637" {
		t.Errorf("unset: out = %+v", out)
	}
	// maintenance_work_mem then no longer adds up once per worker.
	c := withAutovacuumMem("65536")
	out, warnings := guardMemory([]recommend.Recommendation{rec("maintenance_work_mem", "64", "2047", "MB")}, c)
	if len(out) != 1 || out[0].Recommended != "2047" || len(warnings) != 0 {
		t.Errorf("maintenance_work_mem: out = %+v, warnings = %v", out, warnings)
	}
	// More workers cost autovacuum_work_mem each.
	out, _ = guardMemory([]recommend.Recommendation{rec("autovacuum_max_workers", "3", "10", "")}, withAutovacuumMem("1048576"))
	if len(out) != 1 || out[0].Recommended != "5" {
		t.Errorf("workers: out = %+v", out)
	}
}
