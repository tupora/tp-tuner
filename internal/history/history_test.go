// SPDX-License-Identifier: FSL-1.1-ALv2

package history

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tupora/tp-tuner/internal/engine"
)

var (
	t0    = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	kinds = map[string]engine.MetricKind{
		"c": engine.MetricCounter, "d": engine.MetricCounter, "g": engine.MetricGauge,
	}
)

// at returns a sample taken m minutes after t0.
func at(m int, uptime time.Duration, metrics map[string]float64) Sample {
	return Sample{At: t0.Add(time.Duration(m) * time.Minute), Uptime: uptime, Metrics: metrics}
}

func c(v float64) map[string]float64 { return map[string]float64{"c": v} }

func TestAnalyze(t *testing.T) {
	const h = time.Hour
	cases := []struct {
		name                   string
		samples                []Sample
		totals                 map[string]float64
		rates                  map[string]float64
		covered                time.Duration
		restarts, resets, gaps int
		warnings               []string
	}{
		{
			name:    "steady counters",
			samples: []Sample{at(0, h, c(100)), at(1, h+time.Minute, c(160)), at(2, h+2*time.Minute, c(280))},
			totals:  c(180), rates: c(1.5), covered: 2 * time.Minute,
		},
		{
			name: "restart with lower uptime and counters",
			samples: []Sample{
				at(0, h, c(1000)), at(1, h+time.Minute, c(1060)),
				at(2, 10*time.Second, c(5)), at(3, 70*time.Second, c(65)),
			},
			totals: c(120), rates: c(1), covered: 2 * time.Minute, restarts: 1,
			warnings: []string{"skipped 1 of 3 intervals: 1 with a server restart"},
		},
		{
			name: "clean restart keeps counters and must not inflate",
			samples: []Sample{
				at(0, h, c(1000)), at(1, h+time.Minute, c(1060)),
				at(2, 10*time.Second, c(1000000)), at(3, 70*time.Second, c(1000060)),
			},
			totals: c(120), rates: c(1), covered: 2 * time.Minute, restarts: 1,
			warnings: []string{"server restart"},
		},
		{
			name: "reset without restart drops the interval for every counter",
			samples: []Sample{
				at(0, h, map[string]float64{"c": 100, "d": 10}),
				at(1, h+time.Minute, map[string]float64{"c": 160, "d": 20}),
				at(2, h+2*time.Minute, map[string]float64{"c": 3, "d": 30}),
				at(3, h+3*time.Minute, map[string]float64{"c": 63, "d": 40}),
			},
			totals: map[string]float64{"c": 120, "d": 20}, rates: map[string]float64{"c": 1, "d": 20.0 / 120},
			covered: 2 * time.Minute, resets: 1,
			warnings: []string{"1 with a statistics reset"},
		},
		{
			name:    "unknown uptime skips the restart check",
			samples: []Sample{at(0, 0, c(0)), at(1, h, c(60))},
			totals:  c(60), rates: c(1), covered: time.Minute,
		},
		{
			name:    "gap is kept",
			samples: []Sample{at(0, 0, c(0)), at(1, 0, c(60)), at(2, 0, c(120)), at(12, 0, c(720))},
			totals:  c(720), rates: c(1), covered: 12 * time.Minute, gaps: 1,
			warnings: []string{"1 interval(s) are gaps"},
		},
		{
			name: "gauge takes the last value",
			samples: []Sample{
				at(0, 0, map[string]float64{"g": 7}), at(1, 0, map[string]float64{"g": 3}),
			},
			totals: map[string]float64{"g": 3}, covered: time.Minute,
		},
		{
			name: "missing counter does not count its seconds",
			samples: []Sample{
				at(0, 0, map[string]float64{"c": 0, "d": 0}),
				at(1, 0, c(60)),
				at(2, 0, map[string]float64{"c": 120, "d": 500}),
				at(3, 0, map[string]float64{"c": 180, "d": 560}),
			},
			totals: map[string]float64{"c": 180, "d": 60}, rates: map[string]float64{"c": 1, "d": 1},
			covered:  3 * time.Minute,
			warnings: []string{"left out 1 counter(s)", "d (1m0s)"},
		},
		{
			name: "undeclared kind is left out",
			samples: []Sample{
				at(0, 0, map[string]float64{"c": 0, "z": 1, "a": 1}),
				at(1, 0, map[string]float64{"c": 60, "z": 0, "a": 2}),
			},
			totals: c(60), rates: c(1), covered: time.Minute,
			warnings: []string{"ignored 2 metric(s) of unknown kind: a, z"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a, err := Analyze(Series{Kinds: kinds, Samples: tc.samples})
			if err != nil {
				t.Fatal(err)
			}
			if !maps.Equal(a.Totals, tc.totals) {
				t.Errorf("totals = %v, want %v", a.Totals, tc.totals)
			}
			if !maps.Equal(a.Rates, tc.rates) {
				t.Errorf("rates = %v, want %v", a.Rates, tc.rates)
			}
			if a.Covered != tc.covered || a.Restarts != tc.restarts || a.Resets != tc.resets || a.Gaps != tc.gaps {
				t.Errorf("covered %v restarts %d resets %d gaps %d", a.Covered, a.Restarts, a.Resets, a.Gaps)
			}
			all := strings.Join(a.Warnings, "\n")
			for _, w := range tc.warnings {
				if !strings.Contains(all, w) {
					t.Errorf("warnings %v miss %q", a.Warnings, w)
				}
			}
			if len(tc.warnings) == 0 && len(a.Warnings) != 0 {
				t.Errorf("warnings = %v", a.Warnings)
			}
			for name, rate := range a.Rates {
				if rate < 0 {
					t.Errorf("rate %s = %v", name, rate)
				}
			}
			for _, iv := range a.Intervals {
				for name, rate := range iv.Rate {
					if rate < 0 {
						t.Errorf("interval rate %s = %v", name, rate)
					}
				}
			}
		})
	}
}

func TestAnalyzeTooFewSamples(t *testing.T) {
	for n, samples := range [][]Sample{nil, {at(0, 0, c(1))}} {
		_, err := Analyze(Series{Kinds: kinds, Samples: samples})
		if !errors.Is(err, ErrNeedTwoSamples) {
			t.Fatalf("%d samples: err = %v", n, err)
		}
		if want := fmt.Sprintf("from %d sample(s)", n); !strings.Contains(err.Error(), want) {
			t.Errorf("err = %v, want %q", err, want)
		}
	}
}

func TestAnalyzeInstance(t *testing.T) {
	with := func(s Sample, instance string) Sample {
		s.Server.Instance = instance
		return s
	}
	for name, tc := range map[string]struct {
		prev, cur string
		uptime    time.Duration // of the second sample; the first has one hour
		restarts  int
	}{
		"other process, same uptime":   {"a", "b", time.Hour + time.Minute, 1},
		"a microsecond apart":          {"10:00:00.000001", "10:00:00.000002", time.Hour + time.Minute, 1},
		"same process, clock stepped":  {"a", "a", time.Hour + time.Second, 0},
		"one missing, uptime moved":    {"a", "", time.Second, 1},
		"one missing, uptime in step":  {"", "b", time.Hour + time.Minute, 0},
		"both missing, uptime in step": {"", "", time.Hour + time.Minute, 0},
	} {
		a, err := Analyze(Series{Kinds: kinds, Samples: []Sample{
			with(at(0, time.Hour, c(0)), tc.prev), with(at(1, tc.uptime, c(60)), tc.cur),
		}})
		if err != nil {
			t.Fatal(err)
		}
		if a.Restarts != tc.restarts {
			t.Errorf("%s: restarts = %d, want %d", name, a.Restarts, tc.restarts)
		}
	}
}

func TestAnalyzeClockAgainstUptime(t *testing.T) {
	sample := func(at, uptime time.Duration, v float64) Sample {
		return Sample{At: t0.Add(at), Uptime: time.Hour + uptime, Metrics: c(v),
			Server: engine.Identity{Instance: "a"}}
	}
	const m, s = time.Minute, time.Second
	for name, tc := range map[string]struct {
		samples       []Sample
		covered       time.Duration
		rate          float64
		intervalRates []float64 // of the intervals that have one
		disagree      bool
	}{
		"clock stepped forward 23h": {
			[]Sample{sample(0, 0, 0), sample(30*m, 30*m, 1800), sample(24*time.Hour, 60*m, 3600)},
			time.Hour, 3600.0 / 86400, []float64{1, 1800.0 / 84600}, true,
		},
		"clock stepped back": {
			[]Sample{sample(0, 0, 0), sample(10*m, 30*m, 1800), sample(40*m, 60*m, 3600)},
			40 * m, 1, []float64{1, 1}, true,
		},
		"a few seconds apart": {
			[]Sample{sample(0, 0, 0), sample(m, 57*s, 60), sample(2*m, 121*s, 124)},
			117 * s, 1, []float64{1, 1}, false,
		},
		"same millisecond": {
			[]Sample{sample(0, 0, 0), sample(0, 0, 0), sample(m, m, 60)},
			m, 1, []float64{1}, false,
		},
		"same millisecond, uptime moved": {
			[]Sample{sample(0, 0, 0), sample(0, time.Millisecond, 1)},
			0, 1000, []float64{1000}, false,
		},
	} {
		a, err := Analyze(Series{Kinds: kinds, Samples: tc.samples})
		if err != nil {
			t.Fatal(err)
		}
		if a.Covered != tc.covered || a.Coverage["c"] != tc.covered {
			t.Errorf("%s: covered %v, coverage %v, want %v", name, a.Covered, a.Coverage, tc.covered)
		}
		if !maps.Equal(a.Rates, c(tc.rate)) {
			t.Errorf("%s: rates = %v, want %v", name, a.Rates, tc.rate)
		}
		var got []float64
		for _, iv := range a.Intervals {
			if rate, ok := iv.Rate["c"]; ok {
				got = append(got, rate)
			}
		}
		if !slices.Equal(got, tc.intervalRates) {
			t.Errorf("%s: interval rates = %v, want %v", name, got, tc.intervalRates)
		}
		warned := strings.Contains(strings.Join(a.Warnings, "\n"), "disagree in 1 interval(s)")
		if warned != tc.disagree {
			t.Errorf("%s: warnings = %v", name, a.Warnings)
		}
	}
}

func TestFilterServer(t *testing.T) {
	connected := engine.Identity{ID: "7", Endpoint: "db:5432", Role: engine.RolePrimary, Instance: "now"}
	of := func(m int, change func(*engine.Identity)) Sample {
		s := at(m, 0, c(float64(m)))
		s.Server = connected
		change(&s.Server)
		return s
	}
	kept, excluded, reasons := FilterServer(Series{Kinds: kinds, Samples: []Sample{
		of(0, func(*engine.Identity) {}),
		of(1, func(i *engine.Identity) { i.ID = "8" }),
		of(2, func(i *engine.Identity) { i.Role = engine.RoleReplica }),
		of(3, func(i *engine.Identity) { i.ID = "9" }),
		of(4, func(i *engine.Identity) { i.Instance = "before" }),
	}}, connected, nil)
	if len(kept.Samples) != 2 || kept.Samples[1].Metrics["c"] != 4 || excluded != 3 || len(kept.Kinds) != len(kinds) {
		t.Errorf("kept %+v, excluded %d", kept, excluded)
	}
	if got := strings.Join(reasons, ", "); got != "different role, different server ID" {
		t.Errorf("reasons = %s", got)
	}
}

func TestUnknownKindWarningIsCapped(t *testing.T) {
	metrics := map[string]float64{}
	for i := range 40 {
		metrics[fmt.Sprintf("m%02d", i)] = 1
	}
	a, err := Analyze(Series{Samples: []Sample{at(0, 0, metrics), at(1, 0, metrics)}})
	if err != nil {
		t.Fatal(err)
	}
	want := "ignored 40 metric(s) of unknown kind: m00, m01, m02, m03, m04, and 35 more"
	if len(a.Warnings) != 1 || a.Warnings[0] != want {
		t.Errorf("warnings = %q", a.Warnings)
	}
}

func TestView(t *testing.T) {
	a, err := Analyze(Series{Kinds: kinds, Samples: []Sample{
		at(0, time.Hour, c(0)), at(1, time.Hour+time.Minute, c(60)),
	}})
	if err != nil {
		t.Fatal(err)
	}
	v := a.View()
	if !maps.Equal(v.Metrics, c(60)) || !v.CollectedAt.Equal(t0.Add(time.Minute)) ||
		v.Uptime != time.Hour+time.Minute || v.Window != time.Minute || v.Covered != time.Minute {
		t.Fatalf("view = %+v", v)
	}
}

// ShareSince needs the start of the period, holes and all: without From it
// takes the covered time to have run without a break up to the last sample.
func TestViewSpansFromTheFirstSample(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	sample := func(at time.Duration) Sample {
		return Sample{At: start.Add(at), Uptime: time.Hour + at, Metrics: map[string]float64{"c": 1}}
	}
	a, err := Analyze(Series{Kinds: map[string]engine.MetricKind{"c": engine.MetricCounter},
		Samples: []Sample{sample(0), sample(time.Hour), sample(10 * time.Hour)}})
	if err != nil {
		t.Fatal(err)
	}
	view := a.View()
	if !view.From.Equal(start) {
		t.Errorf("From = %v, want %v", view.From, start)
	}
}

// A failover keeps the history of the earlier primary at the same address, and
// of no other server. Each letter is a sample of that server, in order; "b" is
// the connected one.
func TestFilterServerPredecessor(t *testing.T) {
	primary := engine.Identity{Endpoint: "db:3306", Role: engine.RolePrimary}
	same := func(*engine.Identity) {}
	replica := func(i *engine.Identity) { i.Role = engine.RoleReplica }
	for name, tc := range map[string]struct {
		samples      string
		other, self  func(*engine.Identity) // changes to the servers
		predecessors []string
		kept         string
	}{
		"handover":          {"aaabb", same, same, []string{"x", "a"}, "aaabb"},
		"upper case":        {"aaabb", same, same, []string{"x", "A"}, "aaabb"},
		"not a predecessor": {"aaabb", same, same, []string{"x"}, "bb"},
		"none known":        {"aaabb", same, same, nil, "bb"},
		"chain":             {"aacbb", same, same, []string{"a", "c"}, "aacbb"},
		// The connected server goes on with the history of its own.
		"failback":        {"baabb", same, same, []string{"a"}, "bbb"},
		"back and forth":  {"aabab", same, same, []string{"a"}, "bb"},
		"interlude later": {"aabcb", same, same, []string{"a", "c"}, "aabb"},
		// A copy that was never sampled: nothing shows that a handed over.
		"no samples of its own":  {"aaa", same, same, []string{"a"}, ""},
		"none after the other's": {"bbaa", same, same, []string{"a"}, "bb"},
		// Both are running, behind one address.
		"alternating":        {"ababb", same, same, []string{"a"}, "bbb"},
		"one of them steady": {"cababb", same, same, []string{"a", "c"}, "cbbb"},
		// Pointed at an unrelated server x in between, so a never handed over.
		"broken by a stranger": {"axaxabb", same, same, []string{"a"}, "bb"},
		"stranger in between":  {"aaxbb", same, same, []string{"a"}, "aabb"},
		"another address": {
			"aabb", func(i *engine.Identity) { i.Endpoint = "other:3306" }, same, []string{"a"}, "bb",
		},
		"taken as a replica":          {"aabb", replica, same, []string{"a"}, "bb"},
		"replicas behind one address": {"aabb", replica, replica, []string{"a"}, "bb"},
	} {
		connected := primary
		connected.ID = "b"
		tc.self(&connected)
		s := Series{}
		for i, id := range tc.samples {
			sample := at(i, 0, c(0))
			sample.Server = connected
			if id != 'b' {
				sample.Server = primary
				sample.Server.ID = string(id)
				tc.other(&sample.Server)
			}
			s.Samples = append(s.Samples, sample)
		}
		// The newest sample of the other server before the range goes with it.
		s.Before = s.Samples[:1]
		kept, excluded, _ := FilterServer(s, connected, tc.predecessors)
		got := ""
		for _, sample := range kept.Samples {
			got += sample.Server.ID
		}
		if got != tc.kept || excluded != len(tc.samples)-len(got) ||
			(len(kept.Before) == 1) != strings.Contains(got, tc.samples[:1]) {
			t.Errorf("%s: kept %q (before %d), excluded %d, want %q", name, got, len(kept.Before), excluded, tc.kept)
		}
	}
}

// The samples that are left out still tell since when the connected server, "b",
// has been the primary at the address. "r" is b itself as a replica, and "?" a
// primary without an ID. What comes before "|" is before the requested range.
func TestPrimarySince(t *testing.T) {
	for samples, want := range map[string]int{
		"bbb":    -1,
		"aabb":   2,
		"bbaab":  4,
		"baabab": 5,
		"bbacb":  4,
		"bbaa":   -1, // the last own sample is from before
		"babaa":  2,
		"b?b":    -1,
		"ba?b":   3,
		"arrb":   3,
		"a|bb":   1,
		"ba|ab":  3,
		"ab|bb":  -1, // back since before the range, but not since when
		"ab|bab": 4,
	} {
		connected := engine.Identity{ID: "b", Endpoint: "db:3306", Role: engine.RolePrimary}
		before, inRange, found := strings.Cut(samples, "|")
		if !found {
			before, inRange = "", samples
		}
		s := Series{Kinds: kinds}
		for i, id := range before + inRange {
			sample := at(i, 0, c(0))
			sample.Server = connected
			switch id {
			case 'b':
			case 'r':
				sample.Server.Role = engine.RoleReplica
			case '?':
				sample.Server.ID = ""
			default:
				sample.Server.ID = string(id)
			}
			if i < len(before) {
				s.Before = append(s.Before, sample)
			} else {
				s.Samples = append(s.Samples, sample)
			}
		}
		wanted := time.Time{}
		if want >= 0 {
			wanted = at(want, 0, nil).At
		}
		// Whether a's samples are kept makes no difference.
		for _, predecessors := range [][]string{nil, {"a"}} {
			kept, _, _ := FilterServer(s, connected, predecessors)
			if !kept.PrimarySince.Equal(wanted) {
				t.Errorf("%s, predecessors %q: %v, want sample %d", samples, predecessors, kept.PrimarySince, want)
			}
		}
		connected.Role = engine.RoleReplica
		if kept, _, _ := FilterServer(s, connected, nil); !kept.PrimarySince.IsZero() {
			t.Errorf("%s, connected to a replica: %v", samples, kept.PrimarySince)
		}
	}
}

// Two servers started together imply the same start time, yet their counters
// have nothing to do with each other.
func TestAnotherServerIsARestart(t *testing.T) {
	sample := func(m int, id string, value float64) Sample {
		s := at(m, time.Hour+time.Duration(m)*time.Minute, c(value))
		s.Server.ID = id
		return s
	}
	a, err := Analyze(Series{Kinds: kinds, Samples: []Sample{
		sample(0, "a", 10), sample(1, "a", 20), sample(2, "b", 5000), sample(3, "b", 5030),
	}})
	if err != nil {
		t.Fatal(err)
	}
	if a.Restarts != 1 || a.Totals["c"] != 40 {
		t.Errorf("restarts = %d, totals = %v", a.Restarts, a.Totals)
	}
	when := func(m int) time.Time { return at(m, 0, nil).At }
	view := a.View()
	if want := []engine.Span{{From: when(0), To: when(1)}, {From: when(2), To: when(3)}}; !slices.Equal(view.Kept, want) ||
		!view.Handover.Equal(when(2)) {
		t.Errorf("kept %v, handover %v", view.Kept, view.Handover)
	}
}

func TestLevels(t *testing.T) {
	g := func(m int, metrics map[string]float64) Sample { return at(m, 0, metrics) }
	when := func(m int) time.Time { return at(m, 0, nil).At }
	a, err := Analyze(Series{Kinds: map[string]engine.MetricKind{
		"steady": engine.MetricGauge, "moved": engine.MetricGauge, "back": engine.MetricGauge,
		"late": engine.MetricGauge, "gone": engine.MetricGauge, "count": engine.MetricCounter,
	}, Samples: []Sample{
		g(0, map[string]float64{"steady": 1, "moved": 1, "back": 1, "count": 1, "gone": 1}),
		g(1, map[string]float64{"steady": 1, "moved": 1, "back": 2, "count": 1, "gone": 1}),
		g(2, map[string]float64{"steady": 1, "moved": 2, "back": 1, "count": 1, "late": 1}),
		g(3, map[string]float64{"steady": 1, "moved": 2, "back": 1, "count": 1, "late": 1}),
	}})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]engine.Level{
		"steady": {Since: when(0), First: when(0), Last: when(3), Max: 1},
		"moved":  {Since: when(2), Other: when(1), First: when(0), Last: when(3), Max: 2, Rise: 1},
		"back":   {Since: when(2), Other: when(1), First: when(0), Last: when(3), Max: 2, Rise: 1},
		"late":   {Since: when(2), First: when(2), Last: when(3), Max: 1},
		"gone":   {Since: when(0), First: when(0), Last: when(1), Max: 1},
	}
	if got := a.View().Levels; !maps.Equal(got, want) {
		t.Errorf("levels = %+v, want %+v", got, want)
	}
	if view := a.View(); !view.Handover.IsZero() {
		t.Errorf("handover = %v", view.Handover)
	}
}

// A gauge that another server did not record had an unknown value there.
func TestLevelAfterAHandover(t *testing.T) {
	sample := func(m int, id string, metrics map[string]float64) Sample {
		s := at(m, 0, metrics)
		s.Server.ID = id
		return s
	}
	a, err := Analyze(Series{Kinds: map[string]engine.MetricKind{"g": engine.MetricGauge}, Samples: []Sample{
		sample(0, "a", nil), sample(1, "a", nil), sample(2, "b", nil), sample(3, "b", map[string]float64{"g": 1}),
	}})
	if err != nil {
		t.Fatal(err)
	}
	want := engine.Level{Since: at(3, 0, nil).At, Other: at(1, 0, nil).At,
		First: at(3, 0, nil).At, Last: at(3, 0, nil).At, Max: 1}
	if got := a.Levels["g"]; got != want {
		t.Errorf("level = %+v, want %+v", got, want)
	}
}

// A restart ends a run: a gauge rises within one only, above its first value.
func TestLevelRise(t *testing.T) {
	sample := func(m int, uptime time.Duration, two, high, dip float64) Sample {
		return at(m, uptime, map[string]float64{"two": two, "high": high, "dip": dip})
	}
	samples := []Sample{
		sample(0, time.Hour, 2, 500, 5),
		sample(1, time.Hour+time.Minute, 10, 500, 9),
		sample(2, time.Hour+2*time.Minute, 8, 100, 3),
		sample(3, time.Hour+3*time.Minute, 9, 450, 8),
		sample(4, 10*time.Second, 1, 90, 1), // restarted
		sample(5, 70*time.Second, 6, 80, 1),
	}
	for i, late := range map[int]float64{2: 4, 3: 7, 4: 9, 5: 12} {
		samples[i].Metrics["late"] = late
	}
	gauge := engine.MetricGauge
	a, err := Analyze(Series{Kinds: map[string]engine.MetricKind{
		"two": gauge, "high": gauge, "dip": gauge, "late": gauge,
	}, Samples: samples})
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]struct {
		rise  float64
		first int
	}{
		"two":  {8 + 5, 0},
		"high": {0, 0},
		"dip":  {4, 0}, // back to 8 after 3 is below the high of 9
		"late": {3 + 3, 2},
	} {
		if got := a.Levels[name]; got.Rise != want.rise || !got.First.Equal(samples[want.first].At) {
			t.Errorf("%s: rise %v since %v, want %v", name, got.Rise, got.First, want.rise)
		}
	}
}
