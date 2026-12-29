// SPDX-License-Identifier: FSL-1.1-ALv2

package postgres

import (
	"maps"
	"testing"
	"time"

	"github.com/tupora/tp-tuner/internal/engine"
	"github.com/tupora/tp-tuner/internal/engine/fake"
	"github.com/tupora/tp-tuner/internal/hostinfo"
	"github.com/tupora/tp-tuner/internal/knobs"
	"github.com/tupora/tp-tuner/internal/recommend"
	"github.com/tupora/tp-tuner/internal/rules"
)

// fixture is the fake server on an 8 GB, 4 CPU SSD host.
func fixture(t *testing.T) rules.Input {
	t.Helper()
	catalog, err := knobs.Load(Name)
	if err != nil {
		t.Fatal(err)
	}
	a := fake.New()
	return rules.Input{
		Version:  "16.4",
		Snapshot: a.Snapshot,
		Config:   a.Config,
		HostInfo: hostinfo.Info{RAMBytes: 8 << 30, CPUs: 4, Storage: hostinfo.StorageSSD},
		Catalog:  catalog,
		Profile:  rules.ProfileAuto,
	}
}

func set(in *rules.Input, name, value string) {
	in.Config = engine.Config{Settings: maps.Clone(in.Config.Settings)}
	s := in.Config.Settings[name]
	s.Value = value
	in.Config.Settings[name] = s
}

func setMetrics(in *rules.Input, metrics map[string]float64) {
	m := maps.Clone(in.Snapshot.Metrics)
	maps.Copy(m, metrics)
	in.Snapshot.Metrics = m
}

// run evaluates the registered rules, checks every record is complete and
// returns them by knob.
func run(t *testing.T, in rules.Input) map[string]recommend.Recommendation {
	t.Helper()
	out := map[string]recommend.Recommendation{}
	for _, r := range rules.Run(Name, in) {
		if len(r.Evidence) == 0 || r.Confidence == "" || r.Risk == "" || r.ApplyMethod == "" || r.Reason == "" {
			t.Errorf("incomplete record: %+v", r)
		}
		for _, e := range r.Evidence {
			if e.Metric == "" || e.Value == "" || e.Window == "" {
				t.Errorf("%s: incomplete evidence %+v", r.Knob, e)
			}
		}
		if _, dup := out[r.Knob]; dup {
			t.Errorf("two recommendations for %s", r.Knob)
		}
		out[r.Knob] = r
	}
	return out
}

type ruleCase struct {
	name string
	edit func(*rules.Input)
	knob string
	want string // empty means no recommendation
	conf recommend.Confidence
}

func checkRules(t *testing.T, cases []ruleCase) {
	t.Helper()
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			in := fixture(t)
			if c.edit != nil {
				c.edit(&in)
			}
			got, ok := run(t, in)[c.knob]
			if got.Recommended != c.want || ok != (c.want != "") {
				t.Fatalf("%s = %q (present %v), want %q", c.knob, got.Recommended, ok, c.want)
			}
			if c.conf != "" && got.Confidence != c.conf {
				t.Errorf("confidence = %s, want %s", got.Confidence, c.conf)
			}
		})
	}
}

func TestMemoryRules(t *testing.T) {
	checkRules(t, []ruleCase{
		{name: "shared_buffers with misses", knob: "shared_buffers", want: "2048", conf: recommend.ConfidenceHigh},
		{name: "shared_buffers without stats", knob: "shared_buffers", want: "2048", conf: recommend.ConfidenceLow,
			edit: func(in *rules.Input) { in.Snapshot.Metrics = nil }},
		{name: "shared_buffers in range", knob: "shared_buffers",
			edit: func(in *rules.Input) { set(in, "shared_buffers", "393216") }}, // 3 GB
		{name: "shared_buffers too large", knob: "shared_buffers", want: "2048",
			edit: func(in *rules.Input) { set(in, "shared_buffers", "786432") }}, // 6 GB
		{name: "shared_buffers without RAM", knob: "shared_buffers",
			edit: func(in *rules.Input) { in.HostInfo.RAMBytes = 0 }},
		{name: "effective_cache_size", knob: "effective_cache_size", want: "6144"},
		{name: "effective_cache_size set", knob: "effective_cache_size",
			edit: func(in *rules.Input) { set(in, "effective_cache_size", "786432") }},
		// 8 GB * 25% / 100 connections = 20971 kB.
		{name: "work_mem", knob: "work_mem", want: "20971", conf: recommend.ConfidenceMedium},
		{name: "work_mem olap", knob: "work_mem", want: "20972",
			edit: func(in *rules.Input) {
				in.Profile = rules.ProfileOLAP
				set(in, "max_connections", "50")
				setMetrics(in, map[string]float64{"pg_stat_database.temp_files": 1, "pg_stat_database.temp_bytes": 20972 * 1024})
			}},
		{name: "work_mem without spills", knob: "work_mem",
			edit: func(in *rules.Input) { setMetrics(in, map[string]float64{"pg_stat_database.temp_files": 0}) }},
		{name: "maintenance_work_mem", knob: "maintenance_work_mem", want: "512"},
		{name: "maintenance_work_mem large", knob: "maintenance_work_mem",
			edit: func(in *rules.Input) { set(in, "maintenance_work_mem", "1048576") }},
	})
}

func TestRecordDetails(t *testing.T) {
	recs := run(t, fixture(t))
	sb := recs["shared_buffers"]
	if sb.Current != "128" || sb.Unit != "MB" || !sb.RequiresRestart || sb.Risk != recommend.RiskCaution {
		t.Errorf("shared_buffers = %+v", sb)
	}
	if sb.Evidence[1].Metric != "cache_hit_ratio" || sb.Evidence[1].Value != "0.9" ||
		sb.Evidence[1].Window != "since server start "+(72*time.Hour).String()+" ago" {
		t.Errorf("evidence = %+v", sb.Evidence)
	}
	if recs["work_mem"].RequiresRestart {
		t.Error("work_mem does not need a restart")
	}
	// A resolved sentinel is reported as its effective value, so that the
	// safety cap can work with it.
	if got := recs["autovacuum_vacuum_cost_limit"].Current; got != "200" {
		t.Errorf("autovacuum_vacuum_cost_limit current = %q, want the value of vacuum_cost_limit", got)
	}
}

func TestRulesSkipUnsupportedVersions(t *testing.T) {
	if got := rules.For(Name, "12.1"); len(got) != 0 {
		t.Fatalf("rules for 12 = %d", len(got))
	}
}

// The catalog bounds must never turn a rule's increase into a decrease, or the
// reverse.
func TestClampNeverReversesTheChange(t *testing.T) {
	tib := func(in *rules.Input) { in.HostInfo.RAMBytes = 1 << 40 }
	checkRules(t, []ruleCase{
		{name: "shared_buffers above the bound", knob: "shared_buffers",
			edit: func(in *rules.Input) { tib(in); set(in, "shared_buffers", "16777216") }}, // 128 GB
		{name: "shared_buffers at the bound", knob: "shared_buffers",
			edit: func(in *rules.Input) { tib(in); set(in, "shared_buffers", "8388608") }}, // 64 GB
		{name: "shared_buffers below the bound", knob: "shared_buffers", want: "65536",
			edit: tib},
		{name: "max_wal_size above the bound", knob: "max_wal_size",
			edit: func(in *rules.Input) { set(in, "max_wal_size", "524288") }}, // 512 GB
	})

	in := fixture(t)
	for _, c := range []struct {
		name          string
		current, want float64
		recommended   string
	}{
		{name: "decrease clamped into an increase", current: 8, want: 4},
		{name: "no change wanted, current out of bounds", current: 8, want: 8},
		{name: "decrease clamped but still a decrease", current: 100, want: 4, recommended: "16"},
		{name: "decrease to a target above the maximum", current: 512_000, want: 262_144, recommended: "262144"},
		{name: "increase to a target below the minimum", current: 4, want: 8, recommended: "8"},
	} {
		var got string
		for _, r := range build(in, proposal{knob: "shared_buffers", current: c.current, want: c.want}) {
			got = r.Recommended
		}
		if got != c.recommended {
			t.Errorf("%s: recommended %q, want %q", c.name, got, c.recommended)
		}
	}
}
