// SPDX-License-Identifier: FSL-1.1-ALv2

package mysql

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/tupora/tp-tuner/internal/engine"
	"github.com/tupora/tp-tuner/internal/history"
	"github.com/tupora/tp-tuner/internal/rules"
)

// Without an Instance the uptime tells restarts apart, and its whole seconds
// must not look like one.
func TestHistoryRestartsByUptime(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	sample := func(at, uptime time.Duration, created float64) history.Sample {
		return history.Sample{At: start.Add(at), Uptime: uptime,
			Metrics: map[string]float64{"status.Threads_created": created},
			Server:  engine.Identity{ID: serverUUID, Role: engine.RolePrimary}}
	}
	a, err := history.Analyze(history.Series{Kinds: engine.MetricKinds(Name), Samples: []history.Sample{
		sample(0, time.Hour, 10),
		sample(time.Minute+900*time.Millisecond, time.Hour+time.Minute, 20),
		sample(2*time.Minute, time.Hour+2*time.Minute+time.Second, 30),
		// Restarted 30 seconds ago, and already busier than before.
		sample(3*time.Minute, 30*time.Second, 40),
	}})
	if err != nil {
		t.Fatal(err)
	}
	if a.Restarts != 1 || a.Totals["status.Threads_created"] != 20 {
		t.Errorf("restarts = %d, totals = %v", a.Restarts, a.Totals)
	}
}

// A server in its first second reports an uptime of zero. That is not an
// unknown one, which would hide the restart.
func TestCollectInTheFirstSecond(t *testing.T) {
	q := server("8.4.3")
	q.results[statusSQL] = rows{variable("Uptime", "0")}
	snap, err := adapter(q).Collect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if snap.Uptime != time.Second {
		t.Errorf("uptime = %v", snap.Uptime)
	}
}

// table_open_cache is 4000 now. What it was on whichever server had the address,
// as the snapshots tell, decides how much of a week of history says something
// about 4000.
func TestTableOpenCacheAcrossAWeek(t *testing.T) {
	type state struct {
		old   bool    // the sample is of the earlier primary
		cache float64 // zero when it was not recorded
	}
	const never = 1000 // hours ago, before any sample
	for name, c := range map[string]struct {
		sample  func(ago int) (s state, taken bool)
		age     int // hours since the time the server gives, zero when it gives none
		loaded  bool
		started int // hours since the start of the connected server
		share   float64
	}{
		"failover, same value": {func(ago int) (state, bool) {
			return state{ago > 2, 4000}, true
		}, never, true, never, 1},
		"to a replica restarted before it took over": {func(ago int) (state, bool) {
			return state{ago > 2, 4000}, true
		}, 26, true, 26, 1},
		"to a replica set before it took over": {func(ago int) (state, bool) {
			return state{ago > 2, 4000}, true
		}, 26, false, never, 1},
		"failover, another value": {func(ago int) (state, bool) {
			return state{ago > 40, map[bool]float64{true: 2000, false: 4000}[ago > 40]}, true
		}, never, true, never, 40. / 166},
		"failover, value not recorded before": {func(ago int) (state, bool) {
			return state{ago > 40, map[bool]float64{true: 0, false: 4000}[ago > 40]}, true
		}, never, true, never, 40. / 166},
		"recorded from before the failover": {func(ago int) (state, bool) {
			return state{ago > 2, map[bool]float64{true: 0, false: 4000}[ago > 38]}, true
		}, never, true, never, 37. / 166},
		"recorded from after the failover": {func(ago int) (state, bool) {
			return state{ago > 160, map[bool]float64{true: 0, false: 4000}[ago > 5]}, true
		}, never, true, never, 160. / 166},
		"same, and the server gives no time": {func(ago int) (state, bool) {
			return state{ago > 160, map[bool]float64{true: 0, false: 4000}[ago > 5]}, true
		}, 0, false, never, 160. / 166},
		"raised in a gap before the failover": {func(ago int) (state, bool) {
			return state{ago > 2, map[bool]float64{true: 2000, false: 4000}[ago >= 110]}, ago >= 110 || ago <= 40
		}, never, true, never, 39. / 166},
		"same, to a replica restarted in the gap": {func(ago int) (state, bool) {
			return state{ago > 2, map[bool]float64{true: 2000, false: 4000}[ago >= 110]}, ago >= 110 || ago <= 40
		}, 109, true, 109, 39. / 166},
		"another primary for an hour": {func(ago int) (state, bool) {
			return state{ago == 10, map[bool]float64{true: 8000, false: 4000}[ago == 10]}, true
		}, never, true, never, 1},
		// Changed and put back on the connected server before that.
		"failback, set in a gap": {func(ago int) (state, bool) {
			return state{ago >= 45 && ago <= 49, 4000}, ago <= 49 || ago == 100
		}, 51, false, never, 0.51},
		"back at the default since a restart, not recorded": {func(ago int) (state, bool) {
			return state{false, map[bool]float64{true: 0, false: 4000}[ago > 24]}, true
		}, 57, true, 57, 57. / 166},
		"restart, same value": {func(int) (state, bool) {
			return state{false, 4000}, true
		}, 57, true, 57, 1},
	} {
		in := fixture(t)
		end := in.Snapshot.CollectedAt
		before := func(hours int) time.Time { return end.Add(-time.Duration(hours) * time.Hour) }
		connected := engine.Identity{ID: serverUUID, Endpoint: "db:3306", Role: engine.RolePrimary}
		s := history.Series{Kinds: engine.MetricKinds(Name)}
		for ago := 167; ago >= 0; ago-- {
			state, taken := c.sample(ago)
			if !taken {
				continue
			}
			sample := history.Sample{At: before(ago), Server: connected, Metrics: map[string]float64{}}
			// Seconds after a start, not on it.
			sample.Uptime = time.Duration(c.started-ago)*time.Hour + time.Minute
			if state.old || ago > c.started {
				sample.Uptime = time.Duration(2*never-ago) * time.Hour
			}
			if state.old {
				sample.Server.ID = "old"
			}
			if state.cache != 0 {
				sample.Metrics["variables.table_open_cache"] = state.cache
			}
			s.Samples = append(s.Samples, sample)
		}
		kept, _, _ := history.FilterServer(s, connected, []string{"old"})
		a, err := history.Analyze(kept)
		if err != nil {
			t.Fatal(err)
		}
		in.Snapshot = a.View()
		if c.age != 0 {
			setChanged(&in, "table_open_cache", time.Duration(c.age)*time.Hour)
		}
		if c.loaded {
			in.Config.Settings["table_open_cache"+loadedSuffix] = engine.Setting{Value: "ON"}
		}
		if got := shareSince(in, "table_open_cache"); math.Abs(got-c.share) > 0.01 {
			since, ok := inEffectSince(in, "table_open_cache")
			t.Errorf("%s: share %.3f, want %.3f (since %v, %v)", name, got, c.share, end.Sub(since), ok)
		}
	}
}

// B was the primary, then A, then B again, which was restarted before it became
// a replica. Its low peak is mostly that of the idle replica, so it lowers
// max_connections only once B has been back for long enough, and not below what
// B needed before, if the snapshots show that.
func TestPeakAfterAFailback(t *testing.T) {
	for _, c := range []struct {
		back    int // hours
		before  float64
		lowered bool
	}{
		{1, 600, false}, {24, 600, false},
		// A quiet time before says nothing against lowering.
		{1, 20, false}, {23, 20, false}, {24, 20, true},
	} {
		back := c.back
		in := fixture(t)
		end := in.Snapshot.CollectedAt
		connected := engine.Identity{ID: serverUUID, Endpoint: "db:3306", Role: engine.RolePrimary}
		s := history.Series{Kinds: engine.MetricKinds(Name)}
		for ago := 167; ago >= 0; ago-- {
			sample := history.Sample{At: end.Add(-time.Duration(ago) * time.Hour), Server: connected}
			peak := c.before
			switch {
			case ago > back && ago < 50:
				sample.Server.ID = "old"
				sample.Uptime = time.Duration(1000-ago) * time.Hour
			case ago <= back:
				sample.Uptime = time.Duration(49-ago) * time.Hour
				peak = 20
			default:
				sample.Uptime = time.Duration(1000-ago) * time.Hour
			}
			sample.Metrics = map[string]float64{"status.Max_used_connections": peak,
				"status.Connection_errors_max_connections": 0}
			s.Samples = append(s.Samples, sample)
		}
		kept, _, _ := history.FilterServer(s, connected, []string{"old"})
		a, err := history.Analyze(kept)
		if err != nil {
			t.Fatal(err)
		}
		in.Snapshot = a.View()
		set(&in, "max_connections", "1000")
		if rec, ok := run(t, in)["max_connections"]; ok != c.lowered {
			t.Errorf("back for %dh, peak %v before: lowered %v to %q", back, c.before, ok, rec.Recommended)
		}
		if got := rules.SourceWindows(Name, in)[flushSource]; got != time.Duration(back)*time.Hour {
			t.Errorf("back for %dh: window %v", back, got)
		}
		// Settings are still dated by the samples of B alone.
		if !in.Snapshot.Handover.IsZero() {
			t.Errorf("back for %dh: handover %v", back, in.Snapshot.Handover)
		}
	}
}

// A start is dated in whole seconds, so it can seem to come after a sample taken
// right behind it. The samples agree on both sides, which settles the value.
func TestStartDatedAfterTheFirstSample(t *testing.T) {
	for _, loaded := range []bool{true, false} {
		in := historyInput(t, 48*time.Hour)
		end := in.Snapshot.CollectedAt
		restart := end.Add(-time.Hour)
		set(&in, "table_open_cache", "4000")
		setChanged(&in, "table_open_cache", time.Hour-time.Second)
		setMetrics(&in, map[string]float64{"variables.table_open_cache": 4000})
		if loaded {
			in.Config.Settings["table_open_cache"+loadedSuffix] = engine.Setting{Value: "ON"}
		}
		in.Snapshot.Levels = map[string]engine.Level{
			"variables.table_open_cache": {Since: in.Snapshot.From, Last: end}}
		in.Snapshot.Kept = []engine.Span{{From: in.Snapshot.From, To: restart.Add(-time.Minute)}, {From: restart, To: end}}
		if got := shareSince(in, "table_open_cache") == 1; got != loaded {
			t.Errorf("loaded %v: in effect throughout %v", loaded, got)
		}
	}
}
