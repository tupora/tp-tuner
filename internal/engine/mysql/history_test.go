// SPDX-License-Identifier: FSL-1.1-ALv2

package mysql

import (
	"context"
	"testing"
	"time"

	"github.com/tupora/tp-tuner/internal/engine"
	"github.com/tupora/tp-tuner/internal/history"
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

// A replica restarted for maintenance and then made the primary keeps the
// history of the earlier one, as long as both ran with the same value.
func TestFailoverToARestartedReplica(t *testing.T) {
	end := fixture(t).Snapshot.CollectedAt
	for name, c := range map[string]struct {
		before float64 // the value on the earlier primary; it is 4000 now
		raised bool
	}{
		"same value":    {4000, true},
		"another value": {2000, false},
	} {
		connected := engine.Identity{ID: serverUUID, Endpoint: "db:3306", Role: engine.RolePrimary}
		old := connected
		old.ID = "old"
		var s history.Series
		s.Kinds = engine.MetricKinds(Name)
		add := func(server engine.Identity, at time.Time, uptime time.Duration, cache float64) {
			n := uptime.Hours() * 1000
			s.Samples = append(s.Samples, history.Sample{At: at, Uptime: uptime, Server: server, Metrics: map[string]float64{
				"variables.table_open_cache": cache, "status.Open_tables": cache,
				"status.Table_open_cache_hits": n, "status.Table_open_cache_misses": n / 2,
				"status.Table_open_cache_overflows": n / 2,
			}})
		}
		for h := range 160 {
			add(old, end.Add(time.Duration(h-162)*time.Hour), time.Duration(1000+h)*time.Hour, c.before)
		}
		add(connected, end.Add(-time.Hour), 25*time.Hour, 4000)
		add(connected, end, 26*time.Hour, 4000)
		kept, _, _ := history.FilterServer(s, connected, []string{"old"})
		a, err := history.Analyze(kept)
		if err != nil {
			t.Fatal(err)
		}
		in := fixture(t)
		in.Snapshot = a.View()
		setChanged(&in, "table_open_cache", 26*time.Hour)
		if _, ok := run(t, in)["table_open_cache"]; ok != c.raised {
			t.Errorf("%s: raised %v, in effect for %v of the period", name, ok, shareSince(in, "table_open_cache"))
		}
	}

	// A few old samples do not outweigh days of the server's own.
	connected := engine.Identity{ID: serverUUID, Endpoint: "db:3306", Role: engine.RolePrimary}
	old := connected
	old.ID = "old"
	s := history.Series{Kinds: engine.MetricKinds(Name)}
	for h := range 3 {
		s.Samples = append(s.Samples, history.Sample{At: end.Add(time.Duration(h-168) * time.Hour), Server: old,
			Uptime: time.Duration(500+h) * time.Hour, Metrics: map[string]float64{"variables.table_open_cache": 2000}})
	}
	for h := range 97 {
		s.Samples = append(s.Samples, history.Sample{At: end.Add(time.Duration(h-96) * time.Hour), Server: connected,
			Uptime: time.Duration(500+h) * time.Hour, Metrics: map[string]float64{"variables.table_open_cache": 4000}})
	}
	kept, _, _ := history.FilterServer(s, connected, []string{"old"})
	a, err := history.Analyze(kept)
	if err != nil {
		t.Fatal(err)
	}
	in := fixture(t)
	in.Snapshot = a.View()
	if f := shareSince(in, "table_open_cache"); f < 0.97 || f >= 1 {
		t.Errorf("share = %v, want 96 of 98 hours", f)
	}
}
