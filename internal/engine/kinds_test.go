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

func TestSinceStartLabel(t *testing.T) {
	s := Snapshot{Covered: time.Hour, Window: time.Hour, Uptime: 2 * time.Hour}
	if got := s.SinceStartLabel(); got != "since server start 2h0m0s ago" {
		t.Errorf("SinceStartLabel = %q", got)
	}
}

func TestCounterSpan(t *testing.T) {
	for want, s := range map[time.Duration]Snapshot{
		time.Hour:     {Covered: time.Hour, Window: time.Hour, Uptime: 10 * time.Hour},
		2 * time.Hour: {Window: 2 * time.Hour, Uptime: 10 * time.Hour},
		3 * time.Hour: {Window: 5 * time.Hour, Uptime: 3 * time.Hour},
		4 * time.Hour: {Uptime: 4 * time.Hour},
	} {
		if got := s.CounterSpan(); got != want {
			t.Errorf("CounterSpan(%+v) = %v, want %v", s, got, want)
		}
	}
}

func TestShareSince(t *testing.T) {
	end := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	live := Snapshot{CollectedAt: end, Uptime: 10 * time.Hour}
	// Two hours of data with holes, spread over five.
	history := Snapshot{CollectedAt: end, From: end.Add(-5 * time.Hour), Covered: 2 * time.Hour, Uptime: 100 * time.Hour}
	for name, c := range map[string]struct {
		s    Snapshot
		at   time.Time
		want float64
	}{
		"before the period":   {live, end.Add(-11 * time.Hour), 1},
		"within the slack":    {live, end.Add(-10*time.Hour + changeSlack), 1},
		"halfway":             {live, end.Add(-5 * time.Hour), 0.5},
		"just now":            {live, end, 0},
		"after the last":      {live, end.Add(time.Second), 0},
		"no period":           {Snapshot{CollectedAt: end}, end, 1},
		"history, before":     {history, end.Add(-6 * time.Hour), 1},
		"history, holes":      {history, end.Add(-4 * time.Hour), 0.5},
		"history, late":       {history, end.Add(-time.Hour), 0},
		"history, after last": {history, end.Add(time.Minute), 0},
	} {
		if got := c.s.ShareSince(c.at); got != c.want {
			t.Errorf("%s: ShareSince = %v, want %v", name, got, c.want)
		}
	}
	// 0.1s is not rounded up to a second.
	if got := live.ShareSince(end.Add(-100 * time.Millisecond)); got <= 0 || got > 0.2/36000 {
		t.Errorf("0.1s ago: ShareSince = %v", got)
	}
}

func TestShareAround(t *testing.T) {
	at := func(h int) time.Time { return time.Date(2026, 1, 1, h, 0, 0, 0, time.UTC) }
	s := Snapshot{Covered: 4 * time.Hour, Kept: []Span{{at(0), at(1)}, {at(2), at(5)}}}
	for hour, want := range map[int]float64{0: 0, 1: 0.25, 2: 0, 3: 0.75, 5: 0.75, 6: 0} {
		if got := s.ShareAround(at(hour)); got != want {
			t.Errorf("hour %d: %v, want %v", hour, got, want)
		}
	}
	s.Covered = 0
	if got := s.ShareAround(at(3)); got != 0 {
		t.Errorf("live: %v", got)
	}
}

// The snapshot says where its holes are, so only what was seen before t counts
// against the share.
func TestShareSinceWithKnownHoles(t *testing.T) {
	at := func(h int) time.Time { return time.Date(2026, 1, 1, h, 0, 0, 0, time.UTC) }
	s := Snapshot{From: at(0), CollectedAt: at(20), Covered: 10 * time.Hour,
		Kept: []Span{{at(0), at(2)}, {at(12), at(20)}}}
	for hour, want := range map[int]float64{0: 1, 1: 0.9, 2: 0.8, 7: 0.8, 12: 0.8, 16: 0.4, 20: 0} {
		if got := s.ShareSince(at(hour)); got != want {
			t.Errorf("hour %d: %v, want %v", hour, got, want)
		}
	}
	// Less counted than the intervals span: the rest is taken off the end.
	s.Covered = 8 * time.Hour
	if got := s.ShareSince(at(16)); got != 0.25 {
		t.Errorf("partly covered: %v", got)
	}
}
