// SPDX-License-Identifier: FSL-1.1-ALv2

package change

import (
	"flag"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tupora/tp-tuner/internal/engine"
	"github.com/tupora/tp-tuner/internal/hostinfo"
	"github.com/tupora/tp-tuner/internal/knobs"
	"github.com/tupora/tp-tuner/internal/recommend"
	"github.com/tupora/tp-tuner/internal/safety"
)

var update = flag.Bool("update", false, "rewrite golden files")

func input(t *testing.T, engineName, version string, settings map[string]engine.Setting,
	recs ...recommend.Recommendation) Input {
	t.Helper()
	catalog, err := knobs.Load(engineName)
	if err != nil {
		t.Fatal(err)
	}
	return Input{Recs: recs, Settings: settings, Guard: safety.Context{
		Catalog: catalog, Version: version, Host: hostinfo.Info{RAMBytes: 8 << 30}, Uptime: 72 * time.Hour,
	}}
}

// rec recommends a change of an online knob.
func rec(knob, current, recommended, unit string) recommend.Recommendation {
	return recommend.Recommendation{
		Knob: knob, Current: current, Recommended: recommended, Unit: unit,
		ApplyMethod: recommend.ApplyAlterSystem,
	}
}

func restartRec(knob, current, recommended, unit string) recommend.Recommendation {
	r := rec(knob, current, recommended, unit)
	r.RequiresRestart = true
	return r
}

func setting(value, unit string) engine.Setting { return engine.Setting{Value: value, Unit: unit} }

func steps(list []Step) []string {
	var out []string
	for _, s := range list {
		out = append(out, s.Knob+" "+s.From+">"+s.To)
	}
	return out
}

func refusal(p Plan, knob string) string {
	for _, r := range p.Refused {
		if r.Knob == knob {
			return r.Reason
		}
	}
	return ""
}

var mysqlSettings = map[string]engine.Setting{
	"innodb_redo_log_capacity":       setting("104857600", "B"),
	"innodb_log_file_size":           setting("50331648", "B"),
	"innodb_io_capacity":             setting("200", ""),
	"innodb_io_capacity_max":         setting("2000", ""),
	"thread_cache_size":              setting("9", ""),
	"innodb_flush_log_at_trx_commit": setting("1", ""),
}

func TestRedoLogCapacityIsAlwaysRefused(t *testing.T) {
	for _, restart := range []bool{false, true} {
		r := rec("innodb_redo_log_capacity", "100", "200", "MB")
		r.RequiresRestart = restart
		in := input(t, "mysql", "8.4.3", mysqlSettings, r)
		in.Guard.AllowDurability = true
		p := MakePlan(in)
		if len(p.Apply)+len(p.Static) != 0 {
			t.Errorf("plan = %+v", p)
		}
		reason := refusal(p, "innodb_redo_log_capacity")
		for _, want := range []string{"disk space", "crashed MySQL 8.0 and 8.4", "by hand"} {
			if !strings.Contains(reason, want) {
				t.Errorf("reason lacks %q: %s", want, reason)
			}
		}
		if How(r) != "advice only" {
			t.Errorf("How = %s", How(r))
		}
	}
}

func TestRefusals(t *testing.T) {
	durability := rec("innodb_flush_log_at_trx_commit", "1", "2", "")
	advice := rec("thread_cache_size", "9", "18", "")
	advice.ApplyMethod = recommend.ApplyAdviceOnly
	for name, c := range map[string]struct {
		rec  recommend.Recommendation
		want string
	}{
		"durability": {durability, "--allow-durability-tradeoffs"},
		"advice":     {advice, "advice only"},
		"catalog":    {rec("no_such_knob", "1", "2", ""), "catalog"},
		"unreported": {rec("table_open_cache", "1", "2", ""), "did not report"},
		"units":      {rec("thread_cache_size", "9", "18", "MB"), "unit"},
		"same":       {rec("thread_cache_size", "9", "9", ""), "no change"},
		"value":      {rec("thread_cache_size", "9", "18; DROP TABLE t", ""), "not allowed"},
	} {
		p := MakePlan(input(t, "mysql", "8.4.3", mysqlSettings, c.rec))
		if len(p.Apply)+len(p.Static) != 0 || !strings.Contains(refusal(p, c.rec.Knob), c.want) {
			t.Errorf("%s: %+v, want %q", name, p, c.want)
		}
	}

	in := input(t, "mysql", "8.4.3", mysqlSettings, durability)
	in.Guard.AllowDurability = true
	if p := MakePlan(in); !slices.Equal(steps(p.Apply), []string{"innodb_flush_log_at_trx_commit 1>2"}) {
		t.Errorf("allowed durability knob: %+v", p)
	}

	in = input(t, "mysql", "8.4.3", mysqlSettings, rec("thread_cache_size", "9", "18", ""),
		rec("thread_cache_size", "9", "12", ""))
	if p := MakePlan(in); len(p.Apply) != 0 || len(p.Refused) != 2 {
		t.Errorf("duplicate: %+v", p)
	}

	in = input(t, "mysql", "8.4.3", mysqlSettings, rec("thread_cache_size", "9", "18", ""),
		restartRec("innodb_log_file_size", "48", "96", "MB"))
	in.Guard.ManagedService = "Amazon RDS"
	p := MakePlan(in)
	if len(p.Apply)+len(p.Static) != 0 || len(p.Refused) != 2 || !strings.Contains(p.Refused[0].Reason, "Amazon RDS") {
		t.Errorf("managed: %+v", p)
	}
}

func TestUnknownRAMRefusesMemoryIncreases(t *testing.T) {
	settings := map[string]engine.Setting{
		"work_mem": setting("4096", "kB"), "maintenance_work_mem": setting("65536", "kB"),
		"random_page_cost": setting("4", ""),
	}
	in := input(t, "postgres", "16.4", settings, rec("work_mem", "4096", "8192", "kB"),
		rec("maintenance_work_mem", "64", "32", "MB"), rec("random_page_cost", "4", "2", ""))
	in.Guard.Host = hostinfo.Info{}
	p := MakePlan(in)
	want := []string{"maintenance_work_mem 65536>32768", "random_page_cost 4>2"}
	if !slices.Equal(steps(p.Apply), want) || !strings.Contains(refusal(p, "work_mem"), "RAM is unknown") {
		t.Errorf("plan = %+v", p)
	}
}

func TestConversionToServerUnits(t *testing.T) {
	for _, c := range []struct {
		current, unit, recommended, recUnit string
		want                                string // empty when refused
	}{
		{"16384", "8kB", "256", "MB", "32768"},
		{"4096", "kB", "8192", "kB", "8192"},
		{"104857600", "B", "200", "MB", "209715200"},
		{"1", "MB", "3500", "kB", "3"},   // an increase rounds down
		{"5", "MB", "3500", "kB", "4"},   // a decrease rounds up
		{"1", "MB", "1500", "kB", ""},    // rounding leaves no change
		{"4", "", "1.1", "", "1.1"},      // no unit, no rounding
		{"1", "GB", "1024", "MB", ""},    // the same value
		{"1", "8kB", "1", "parsecs", ""}, // unknown unit
	} {
		s, err := convert(rec("k", c.current, c.recommended, c.recUnit),
			map[string]engine.Setting{"k": setting(c.current, c.unit)})
		if (c.want == "") != (err != nil) || (err == nil && s.To != c.want) {
			t.Errorf("%+v: %+v, %v", c, s, err)
		}
	}
}

func TestServerBounds(t *testing.T) {
	settings := map[string]engine.Setting{"effective_io_concurrency": {Value: "1", Max: "1", Min: "0"}}
	p := MakePlan(input(t, "postgres", "16.4", settings, rec("effective_io_concurrency", "1", "2", "")))
	if len(p.Apply) != 0 || !strings.Contains(refusal(p, "effective_io_concurrency"), "maximum") {
		t.Errorf("plan = %+v", p)
	}
}

func TestOrder(t *testing.T) {
	settings := map[string]engine.Setting{
		"innodb_io_capacity": setting("200", ""), "innodb_io_capacity_max": setting("2000", ""),
		"thread_cache_size": setting("9", ""), "table_open_cache": setting("4000", ""),
	}
	raise := input(t, "mysql", "8.4.3", settings,
		rec("thread_cache_size", "9", "18", ""), rec("innodb_io_capacity", "200", "400", ""),
		rec("innodb_io_capacity_max", "2000", "4000", ""), rec("table_open_cache", "4000", "2000", ""))
	want := []string{
		"table_open_cache 4000>2000", "innodb_io_capacity_max 2000>4000", "innodb_io_capacity 200>400",
		"thread_cache_size 9>18",
	}
	for range 3 {
		if p := MakePlan(raise); !slices.Equal(steps(p.Apply), want) {
			t.Fatalf("steps = %q", steps(p.Apply))
		}
	}
	lower := input(t, "mysql", "8.4.3", settings,
		rec("innodb_io_capacity_max", "2000", "1000", ""), rec("innodb_io_capacity", "200", "100", ""))
	if p := MakePlan(lower); !slices.Equal(steps(p.Apply),
		[]string{"innodb_io_capacity 200>100", "innodb_io_capacity_max 2000>1000"}) {
		t.Errorf("lowering: %q", steps(p.Apply))
	}
}

// The values stay within the 2x cap of the guardrails.
func TestIOCapacityPair(t *testing.T) {
	settings := map[string]engine.Setting{
		"innodb_io_capacity": setting("1500", ""), "innodb_io_capacity_max": setting("2000", ""),
	}
	p := MakePlan(input(t, "mysql", "8.4.3", settings, rec("innodb_io_capacity", "1500", "3000", "")))
	if len(p.Apply) != 0 || !strings.Contains(refusal(p, "innodb_io_capacity"), "innodb_io_capacity_max") {
		t.Errorf("capacity above the max: %+v", p)
	}
	in := input(t, "mysql", "8.4.3", settings, rec("innodb_io_capacity", "1500", "3000", ""),
		rec("innodb_io_capacity_max", "2000", "4000", ""))
	if p := MakePlan(in); len(p.Apply) != 2 {
		t.Errorf("both raised: %+v", p)
	}
	// The maximum cannot be changed, so the capacity must not be either.
	in.Excluded = map[string]string{"innodb_io_capacity_max": "pending"}
	if p := MakePlan(in); len(p.Apply) != 0 || len(p.Refused) != 2 {
		t.Errorf("max excluded: %+v", p)
	}
	p = MakePlan(input(t, "mysql", "8.4.3", settings, rec("innodb_io_capacity_max", "2000", "1200", "")))
	if len(p.Apply) != 0 || len(p.Refused) != 1 {
		t.Errorf("max below the capacity: %+v", p)
	}
}

// The guardrails budgeted a decrease that has not happened when the rest is
// applied.
func TestMemoryBudgetOfWhatIsAppliedNow(t *testing.T) {
	settings := map[string]engine.Setting{
		"shared_buffers": setting("65536", "8kB"), "max_connections": setting("100", ""),
		"work_mem": setting("2048", "kB"), "maintenance_work_mem": setting("16384", "kB"),
		"autovacuum_max_workers": setting("3", ""),
	}
	work := rec("work_mem", "2048", "4096", "kB")
	in := input(t, "postgres", "16.4", settings, restartRec("shared_buffers", "512", "256", "MB"), work)
	in.Guard.Host.RAMBytes = 1 << 30
	p := MakePlan(in)
	if len(p.Apply) != 1 || p.Apply[0].To == "4096" || !p.Apply[0].Increase {
		t.Fatalf("work_mem was not reduced: %+v", p)
	}
	// With 512 MB of shared_buffers, 100 connections and 48 MB for
	// autovacuum, the 768 MB budget leaves 2129 kB.
	if p.Apply[0].To != "2129" {
		t.Errorf("work_mem = %s", p.Apply[0].To)
	}
	if !slices.Equal(steps(p.Static), []string{"shared_buffers 65536>32768"}) {
		t.Errorf("static = %q", steps(p.Static))
	}

	// Without room at all, the increase is dropped with a reason.
	settings["work_mem"] = setting("2150", "kB")
	work.Current = "2150"
	in = input(t, "postgres", "16.4", settings, restartRec("shared_buffers", "512", "256", "MB"), work)
	in.Guard.Host.RAMBytes = 1 << 30
	if p := MakePlan(in); len(p.Apply) != 0 || !strings.Contains(refusal(p, "work_mem"), "RAM") {
		t.Errorf("plan = %+v", p)
	}

	// An unknown current value leaves the budget unchecked.
	delete(settings, "max_connections")
	in = input(t, "postgres", "16.4", settings, work)
	if p := MakePlan(in); len(p.Apply) != 0 || !strings.Contains(refusal(p, "work_mem"), "not checked") {
		t.Errorf("plan = %+v", p)
	}
}

// A decrease the server would not take frees no memory for an increase.
func TestRefusedDecreaseMakesNoRoom(t *testing.T) {
	settings := map[string]engine.Setting{
		"shared_buffers": setting("65536", "8kB"), "max_connections": setting("100", ""),
		"work_mem": setting("2048", "kB"), "autovacuum_max_workers": setting("3", ""),
		"maintenance_work_mem": {Value: "16384", Unit: "kB", Min: "12000"},
	}
	in := input(t, "postgres", "16.4", settings, rec("maintenance_work_mem", "16", "8", "MB"),
		rec("work_mem", "2048", "4096", "kB"))
	in.Guard.Host.RAMBytes = 1 << 30
	p := MakePlan(in)
	// With the 48 MB of autovacuum kept, the budget leaves 2129 kB.
	if !slices.Equal(steps(p.Apply), []string{"work_mem 2048>2129"}) {
		t.Errorf("apply = %q", steps(p.Apply))
	}
	if !strings.Contains(refusal(p, "maintenance_work_mem"), "minimum") {
		t.Errorf("refused = %+v", p.Refused)
	}
}

func golden(t *testing.T, name, got string) {
	t.Helper()
	path := filepath.Join("testdata", name)
	if *update {
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Errorf("differs from %s (run with -update):\n%s", path, got)
	}
}

const exampleID = "20260102T150405Z-0a1b2c3d4e5f"

func TestFragments(t *testing.T) {
	golden(t, "fragment.my.cnf.golden", Fragment("mysql", exampleID, []Step{
		{Knob: "innodb_doublewrite", From: "ON", To: "OFF"},
		{Knob: "innodb_log_file_size", From: "50331648", To: "100663296", Unit: "B"},
	}))
	golden(t, "fragment.postgresql.conf.golden", Fragment("postgres", exampleID, []Step{
		{Knob: "max_connections", From: "100", To: "200"},
		{Knob: "shared_buffers", From: "16384", To: "32768", Unit: "8kB"},
		{Knob: "wal_buffers", From: "1", To: "3", Unit: "kB"},
	}))
}

func TestFragmentTakesNoInjectedLines(t *testing.T) {
	out := Fragment("postgres", exampleID, []Step{
		{Knob: "shared_buffers", From: "1\nfsync = off", To: "2", Unit: "8kB"},
		{Knob: "work_mem", From: "1", To: "2'\nfsync = 'off", Unit: "kB"},
		{Knob: "x = 1\nfsync", From: "1", To: "2"},
	})
	if strings.Contains(out, "fsync") || !strings.Contains(out, "previous value: unknown") {
		t.Errorf("fragment:\n%s", out)
	}
}
