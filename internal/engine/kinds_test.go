// SPDX-License-Identifier: FSL-1.1-ALv2

package engine

import (
	"testing"
	"time"
)

func TestWindowLabel(t *testing.T) {
	cases := []struct {
		s    Snapshot
		want string
	}{
		{Snapshot{Covered: 2 * time.Hour, Uptime: time.Hour, Window: time.Minute}, "delta over 2h0m0s"},
		{Snapshot{Covered: 1200 * time.Millisecond}, "delta over 1s"},
		{Snapshot{Uptime: 2 * time.Hour, Window: time.Hour}, "since statistics reset 1h0m0s ago"},
		{Snapshot{}, "since statistics reset"},
		{Snapshot{Uptime: 2 * time.Hour, Window: 3 * time.Hour}, "since server start 2h0m0s ago"},
		{Snapshot{Uptime: time.Hour + 900*time.Millisecond}, "since server start 1h0m1s ago"},
	}
	for _, c := range cases {
		if got := c.s.WindowLabel(); got != c.want {
			t.Errorf("WindowLabel(%+v) = %q, want %q", c.s, got, c.want)
		}
	}
}

func TestMetricKinds(t *testing.T) {
	in := map[string]MetricKind{"a": MetricCounter}
	RegisterMetricKinds("kinds-test", in)
	in["a"] = MetricGauge
	got := MetricKinds("kinds-test")
	got["b"] = MetricGauge
	if got := MetricKinds("kinds-test"); len(got) != 1 || got["a"] != MetricCounter {
		t.Fatalf("MetricKinds = %v", got)
	}
	if MetricKinds("unknown") != nil {
		t.Fatal("want nil for an unknown engine")
	}
	defer func() {
		if recover() == nil {
			t.Fatal("want a panic on duplicate registration")
		}
	}()
	RegisterMetricKinds("kinds-test", nil)
}
