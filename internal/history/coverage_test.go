// SPDX-License-Identifier: FSL-1.1-ALv2

package history

import (
	"fmt"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/tupora/tp-tuner/internal/engine"
)

// seen returns a series of one sample a minute for 100 minutes in which each
// counter is present for only its first given number of intervals.
func seen(intervals map[string]int) Series {
	s := Series{Kinds: map[string]engine.MetricKind{"g": engine.MetricGauge}}
	for name := range intervals {
		s.Kinds[name] = engine.MetricCounter
	}
	for m := range 101 {
		metrics := map[string]float64{"g": 1}
		for name, n := range intervals {
			if m <= n {
				metrics[name] = float64(m)
			}
		}
		s.Samples = append(s.Samples, at(m, 0, metrics))
	}
	return s
}

func TestViewCoverage(t *testing.T) {
	a, err := Analyze(seen(map[string]int{"full": 100, "most": 90, "less": 89, "none": 0}))
	if err != nil {
		t.Fatal(err)
	}
	if a.Coverage["full"] != 100*time.Minute || a.Coverage["most"] != 90*time.Minute || a.Covered != 100*time.Minute {
		t.Errorf("coverage = %v, covered %v", a.Coverage, a.Covered)
	}
	v := a.View()
	if !maps.Equal(v.Metrics, map[string]float64{"full": 100, "most": 90, "g": 1}) {
		t.Errorf("metrics = %v", v.Metrics)
	}
	// The view claims no more than its least covered counter.
	if v.Covered != 90*time.Minute || v.Window != 90*time.Minute || v.Sampling != time.Minute {
		t.Errorf("covered %v, window %v, sampling %v", v.Covered, v.Window, v.Sampling)
	}
	want := "left out 2 counter(s) seen for less than 90% of the 1h40m0s that the best covered one spans: " +
		"less (1h29m0s), none (0s)"
	if len(v.Warnings) != 1 || v.Warnings[0] != want {
		t.Errorf("warnings = %q", v.Warnings)
	}
}

func TestViewWithoutCounters(t *testing.T) {
	a, err := Analyze(seen(nil))
	if err != nil {
		t.Fatal(err)
	}
	if v := a.View(); v.Covered != 100*time.Minute || len(v.Warnings) != 0 {
		t.Errorf("view = %+v", v)
	}
}

func TestPartialWarningIsCapped(t *testing.T) {
	intervals := map[string]int{"full": 100}
	for i := range 20 {
		intervals[fmt.Sprintf("c%02d", i)] = 1
	}
	a, err := Analyze(seen(intervals))
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Join(a.Warnings, "\n")
	if !strings.Contains(got, "left out 20 counter(s)") || !strings.HasSuffix(got, "c04 (1m0s), and 15 more") {
		t.Errorf("warnings = %q", a.Warnings)
	}
}

func TestLeadIn(t *testing.T) {
	minute := func(m int) time.Time { return t0.Add(time.Duration(m) * time.Minute) }
	window := []Sample{at(10, 0, c(1)), at(11, 0, c(2)), at(12, 0, c(3))}
	before := []Sample{at(7, 0, c(0)), at(9, 0, c(0))}
	for name, tc := range map[string]struct {
		samples []Sample
		from    time.Time
		first   time.Time
		count   int
	}{
		"one interval before":   {window, minute(10), minute(9), 4},
		"further than that":     {window, minute(10).Add(time.Second), minute(10), 3},
		"no usual interval yet": {window[:1], minute(10), minute(10), 1},
	} {
		s := Series{Samples: tc.samples, Before: before}.LeadIn(tc.from)
		if len(s.Samples) != tc.count || !s.Samples[0].At.Equal(tc.first) || s.Before != nil {
			t.Errorf("%s: %+v", name, s)
		}
	}
}

func TestFilterServerBefore(t *testing.T) {
	connected := engine.Identity{Endpoint: "db:5432"}
	mine, other := at(0, 0, c(1)), at(1, 0, c(1))
	mine.Server, other.Server = connected, engine.Identity{Endpoint: "copy:5432"}
	kept, excluded, _ := FilterServer(Series{Before: []Sample{mine, other}}, connected, nil)
	if len(kept.Before) != 1 || !kept.Before[0].At.Equal(t0) || excluded != 0 {
		t.Errorf("before = %+v, excluded %d", kept.Before, excluded)
	}
}
