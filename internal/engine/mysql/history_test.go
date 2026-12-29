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
