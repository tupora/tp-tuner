// SPDX-License-Identifier: FSL-1.1-ALv2

package rules_test

import (
	"context"
	"encoding/json"
	"flag"
	"maps"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/tupora/tp-tuner/internal/engine"
	"github.com/tupora/tp-tuner/internal/engine/fake"
	"github.com/tupora/tp-tuner/internal/knobs"
	"github.com/tupora/tp-tuner/internal/recommend"
	"github.com/tupora/tp-tuner/internal/rules"
)

var update = flag.Bool("update", false, "rewrite golden files")

type fakeRule struct {
	id, knob   string
	minVersion string
}

func (r fakeRule) ID() string     { return r.id }
func (r fakeRule) Engine() string { return "fake" }
func (r fakeRule) Applies(v string) bool {
	return knobs.CompareVersion(v, r.minVersion) >= 0
}

func (r fakeRule) Evaluate(in rules.Input) []recommend.Recommendation {
	s := in.Config.Settings[r.knob]
	return []recommend.Recommendation{{
		Knob: r.knob, Current: s.Value, Recommended: "32768", Unit: s.Unit,
		Reason: "fake rule " + r.id,
		Evidence: []recommend.Evidence{{
			Metric: "pg_stat_database.blks_read",
			Value:  recommend.FormatNumber(in.Snapshot.Metrics["pg_stat_database.blks_read"]),
			Window: in.Snapshot.Uptime.String(),
		}},
		Confidence: recommend.ConfidenceMedium, Risk: recommend.RiskSafe,
		ApplyMethod: recommend.ApplyAlterSystem,
	}}
}

func TestFakeAdapterGoldenReport(t *testing.T) {
	ctx := context.Background()
	a := fake.New()
	info, err := a.Inspect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := a.Collect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	conf, err := a.CurrentConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}

	reg := &rules.Registry{}
	// Registered out of order to check that Run sorts by ID.
	reg.Register(fakeRule{id: "fake.b", knob: "work_mem", minVersion: "13"})
	reg.Register(fakeRule{id: "fake.a", knob: "shared_buffers", minVersion: "13"})
	reg.Register(fakeRule{id: "fake.future", knob: "max_wal_size", minVersion: "99"})

	report := recommend.Report{
		Target: "fake", Engine: "fake", Version: info.Version,
		GeneratedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		Recommendations: reg.Run("fake", rules.Input{
			Version: info.Version, Snapshot: snap, Config: conf, Profile: rules.ProfileAuto,
		}),
	}
	got, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, '\n')

	const golden = "testdata/fake_report.golden.json"
	if *update {
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(golden, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(want) {
		t.Fatalf("report differs from %s (run with -update):\n%s", golden, got)
	}
}

func TestDuplicateRulePanics(t *testing.T) {
	reg := &rules.Registry{}
	reg.Register(fakeRule{id: "x"})
	defer func() {
		if recover() == nil {
			t.Fatal("want panic")
		}
	}()
	reg.Register(fakeRule{id: "x"})
}

type talkingRule struct{ fakeRule }

func (talkingRule) Warnings(rules.Input) []string { return []string{"held back"} }

func (talkingRule) SourceWindows(rules.Input) map[string]time.Duration {
	return map[string]time.Duration{"b": time.Minute}
}

func TestWarningsAndSourceWindows(t *testing.T) {
	r := &rules.Registry{}
	r.Register(fakeRule{id: "quiet"})
	in := rules.Input{Version: "16", Snapshot: engine.Snapshot{Windows: map[string]time.Duration{"a": time.Hour}}}
	if w, got := r.Warnings("fake", in), r.SourceWindows("fake", in); w != nil || !maps.Equal(got, in.Snapshot.Windows) {
		t.Errorf("warnings = %v, windows = %v", w, got)
	}
	r.Register(talkingRule{fakeRule{id: "talking"}})
	want := map[string]time.Duration{"a": time.Hour, "b": time.Minute}
	if w, got := r.Warnings("fake", in), r.SourceWindows("fake", in); !slices.Equal(w, []string{"held back"}) ||
		!maps.Equal(got, want) || len(in.Snapshot.Windows) != 1 {
		t.Errorf("warnings = %v, windows = %v, snapshot %v", w, got, in.Snapshot.Windows)
	}
}
