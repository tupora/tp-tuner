// SPDX-License-Identifier: FSL-1.1-ALv2

package prometheus

import (
	"context"
	"maps"
	"testing"
	"time"

	"github.com/tupora/tp-tuner/internal/config"
	"github.com/tupora/tp-tuner/internal/engine"
	"github.com/tupora/tp-tuner/internal/history"
	"github.com/tupora/tp-tuner/internal/knobs"
	"github.com/tupora/tp-tuner/internal/rules"
)

// Connections that are held open cost a thread each, which no cache avoids.
// Without the series of them a report reads as one from snapshots that predate
// the gauge, with all its other advice.
func TestMySQLHeldConnections(t *testing.T) {
	const points = 27
	start, end := from, from.Add((points-1)*time.Hour)
	catalog, err := knobs.Load("mysql")
	if err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		connected []float64
		want      map[string]string
	}{
		"held":      {ramp(points, 0, 20), map[string]string{"max_connections": "980"}},
		"churn":     {ramp(points, 480, 0), map[string]string{"max_connections": "980", "thread_cache_size": "18"}},
		"no series": {nil, map[string]string{"max_connections": "980", "thread_cache_size": "18"}},
	} {
		data := mysqlRequired(points)
		data["mysql_global_status_uptime"] = ramp(points, 100*3600, 3600)
		data["mysql_global_status_threads_created"] = ramp(points, 0, 20)
		data["mysql_global_status_max_used_connections"] = ramp(points, 490, 0)
		data["mysql_global_status_connection_errors_total{max_connections}"] = ramp(points, 0, 0)
		data["mysql_global_variables_thread_cache_size"] = ramp(points, 9, 0)
		if c.connected != nil {
			data["mysql_global_status_threads_connected"] = c.connected
		}
		s := mysqlSource(t, config.Prometheus{URL: (&exporter{data: data}).serve(t), Step: time.Hour})
		series, err := s.Series(context.Background(), start, end)
		if err != nil {
			t.Fatal(name, err)
		}
		a, err := history.Analyze(series)
		if err != nil {
			t.Fatal(name, err)
		}
		got := map[string]string{}
		for _, r := range rules.Run("mysql", rules.Input{
			Version: "8.4.3", Snapshot: a.View(), Catalog: catalog,
			Config: engine.Config{Settings: map[string]engine.Setting{
				"max_connections": {Value: "5000"}, "thread_cache_size": {Value: "9"}}},
		}) {
			got[r.Knob] = r.Recommended
		}
		if !maps.Equal(got, c.want) {
			t.Errorf("%s: advice %v, want %v", name, got, c.want)
		}
	}
}
