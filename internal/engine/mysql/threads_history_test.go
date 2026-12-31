// SPDX-License-Identifier: FSL-1.1-ALv2

package mysql

import (
	"strings"
	"testing"
	"time"

	"github.com/tupora/tp-tuner/internal/history"
	"github.com/tupora/tp-tuner/internal/rules"
)

// threadSample is one snapshot taken up to the given second of server uptime.
type threadSample struct {
	at, uptime                      int // seconds
	created, connections, connected float64
}

// threadHistory is the fixture as a history of these samples reports it. A
// negative connected is a snapshot from before the gauge was collected.
func threadHistory(t *testing.T, cache string, peak float64, samples ...threadSample) rules.Input {
	t.Helper()
	in := fixture(t)
	start := in.Snapshot.CollectedAt.Add(-time.Hour)
	s := history.Series{Kinds: metricKinds}
	for _, x := range samples {
		m := map[string]float64{"status.Threads_created": x.created, "status.Connections": x.connections,
			"status.Max_used_connections": peak}
		if x.connected >= 0 {
			m["status.Threads_connected"] = x.connected
		}
		s.Samples = append(s.Samples, history.Sample{At: start.Add(time.Duration(x.at) * time.Second),
			Uptime: time.Duration(x.uptime) * time.Second, Metrics: m})
	}
	a, err := history.Analyze(s)
	if err != nil {
		t.Fatal(err)
	}
	in.Snapshot = a.View()
	set(&in, "max_connections", "300")
	set(&in, "thread_cache_size", cache)
	return in
}

// Connections opened once and held each need a thread that no cache avoids.
func TestThreadCacheFromHistoryWithHeldConnections(t *testing.T) {
	const knob = "thread_cache_size"
	for name, c := range map[string]struct {
		cache   string
		peak    float64
		samples []threadSample
		want    string // empty when nothing is recommended
	}{
		// The numbers of a real run, before and after applying 18.
		"held": {"11", 201, []threadSample{{0, 16, 2, 31, 2}, {14, 30, 202, 231, 202}}, ""},
		"held, applied": {"18", 202,
			[]threadSample{{0, 16, 2, 31, 2}, {54, 70, 203, 335, 202}}, ""},
		"real churn": {"11", 202,
			[]threadSample{{0, 16, 2, 31, 2}, {54, 70, 1002, 1231, 42}}, "22"},
		"snapshots without the gauge": {"11", 201,
			[]threadSample{{0, 16, 2, 31, -1}, {14, 30, 202, 231, -1}}, "22"},
		// The pool fills the server again after the restart.
		"restarted in between": {"11", 202, []threadSample{{0, 16, 2, 31, 2}, {60, 76, 202, 231, 202},
			{120, 10, 2, 31, 2}, {180, 70, 202, 231, 202}}, ""},
		// The numbers of a real run: the 600 held before the restart say
		// nothing about the 600 short ones after it.
		"churn after a held phase": {"2", 20, []threadSample{{0, 16, 2, 31, 2}, {60, 76, 602, 631, 602},
			{120, 10, 6, 7, 6}, {180, 70, 557, 607, 6}}, "4"},
		// Open since before the data, so not among the threads it counts.
		"pool open all along": {"9", 520,
			[]threadSample{{0, 100000, 500, 500, 500}, {600, 100600, 1100, 1500, 505}}, "18"},
		"sampled after the filling, churn": {"11", 202,
			[]threadSample{{0, 100000, 202, 231, 200}, {600, 100600, 352, 1231, 200}}, "22"},
		"sampled after the filling, no churn": {"11", 202,
			[]threadSample{{0, 100000, 202, 231, 200}, {600, 100600, 205, 1231, 200}}, ""},
	} {
		in := threadHistory(t, c.cache, c.peak, c.samples...)
		got := run(t, in)[knob]
		if got.Recommended != c.want {
			t.Errorf("%s: %+v", name, got)
		}
		// The held-back warning reads the ratio the same way.
		setChanged(&in, knob, time.Second)
		warned := strings.Contains(strings.Join(rules.Warnings(Name, in), "\n"), knob+": set")
		if warned != (c.want != "") {
			t.Errorf("%s: warned %v", name, warned)
		}
	}
}

func TestThreadCacheShowsThePeakItSubtracted(t *testing.T) {
	in := threadHistory(t, "11", 202, threadSample{0, 16, 2, 31, 2}, threadSample{54, 70, 1002, 1231, 42})
	e := evidenceOf(run(t, in)["thread_cache_size"])["status.Threads_connected"]
	want := "highest of the samples since " + in.Snapshot.From.UTC().Format("2006-01-02 15:04 MST")
	if e.Value != "42" || e.Window != want {
		t.Errorf("evidence = %+v, want 42 %q", e, want)
	}
}

// Snapshots from before the gauge was collected say nothing about its peak.
func TestThreadCacheDatesThePeakByItsFirstSample(t *testing.T) {
	in := threadHistory(t, "11", 202, threadSample{0, 16, 2, 31, -1},
		threadSample{600, 616, 4, 33, 2}, threadSample{1200, 1216, 1002, 1231, 42})
	e := evidenceOf(run(t, in)["thread_cache_size"])["status.Threads_connected"]
	first := in.Snapshot.From.Add(600 * time.Second)
	want := "highest of the samples since " + first.UTC().Format("2006-01-02 15:04 MST")
	if e.Value != "42" || e.Window != want {
		t.Errorf("evidence = %+v, want 42 %q", e, want)
	}
}

// A live read judges the counters as they stand.
func TestThreadCacheLiveIgnoresThreadsConnected(t *testing.T) {
	in := fixture(t)
	setMetrics(&in, map[string]float64{"status.Threads_created": 1000, "status.Connections": 1200,
		"status.Max_used_connections": 100, "status.Threads_connected": 2000})
	got := run(t, in)["thread_cache_size"]
	if _, shown := evidenceOf(got)["status.Threads_connected"]; got.Recommended != "18" || shown {
		t.Errorf("%+v", got)
	}
}
