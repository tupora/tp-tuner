// SPDX-License-Identifier: FSL-1.1-ALv2

package recommend

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"
)

func TestReportJSONRoundTrip(t *testing.T) {
	in := Report{
		Target:      "prod",
		Engine:      "postgres",
		Version:     "16.4",
		GeneratedAt: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
		Warnings:    []string{"short uptime"},
		Recommendations: []Recommendation{{
			Knob: "shared_buffers", Current: "128", Recommended: "256", Unit: "MB",
			Reason:     "low cache hit ratio",
			Evidence:   []Evidence{{Metric: "cache_hit_ratio", Value: "0.91", Window: "3d"}},
			Confidence: ConfidenceHigh, Risk: RiskCaution,
			RequiresRestart: true, ApplyMethod: ApplyAlterSystem,
			Notes: []string{"capped"},
		}},
	}
	b, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	var out Report
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(in, out) {
		t.Fatalf("round trip mismatch:\n in: %+v\nout: %+v", in, out)
	}
}

func TestApplyMethods(t *testing.T) {
	for _, want := range []ApplyMethod{ApplyAlterSystem, ApplyAdviceOnly, ApplySetPersist, ApplyMyCnf} {
		var got ApplyMethod
		if err := got.UnmarshalText([]byte(want)); err != nil || got != want {
			t.Errorf("UnmarshalText(%q) = %q, %v", want, got, err)
		}
	}
	if ApplySetPersist != "set-persist" || ApplyMyCnf != "my-cnf" {
		t.Errorf("apply methods = %q, %q", ApplySetPersist, ApplyMyCnf)
	}
}

func TestEnumRejectsUnknown(t *testing.T) {
	for _, body := range []string{`{"confidence":"sure"}`, `{"risk":"none"}`, `{"apply_method":"magic"}`} {
		var r Recommendation
		if err := json.Unmarshal([]byte(body), &r); err == nil {
			t.Errorf("%s: want error", body)
		}
	}
}

func TestUnitBytes(t *testing.T) {
	cases := map[string]int64{"B": 1, "kB": 1024, "8kB": 8192, "MB": 1 << 20, "16MB": 16 << 20, "GB": 1 << 30}
	for unit, want := range cases {
		if got, ok := UnitBytes(unit); !ok || got != want {
			t.Errorf("UnitBytes(%q) = %d, %v; want %d", unit, got, ok, want)
		}
	}
	for _, unit := range []string{"", "ms", "s", "8"} {
		if _, ok := UnitBytes(unit); ok {
			t.Errorf("UnitBytes(%q) should not be a memory unit", unit)
		}
	}
}
