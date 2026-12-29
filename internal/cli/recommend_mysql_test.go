// SPDX-License-Identifier: FSL-1.1-ALv2

package cli

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tupora/tp-tuner/internal/config"
	"github.com/tupora/tp-tuner/internal/engine"
	"github.com/tupora/tp-tuner/internal/engine/fake"
	"github.com/tupora/tp-tuner/internal/store"
)

// What the rules say about the data as a whole, and the age of the peak they
// work out, must reach a report from history, whose snapshot has neither.
func TestRecommendMySQLHistoryWarnings(t *testing.T) {
	a := fake.New()
	useFake(t, a)
	path := filepath.Join(t.TempDir(), "config.yaml")
	err := config.Save(path, &config.Config{Targets: map[string]config.Target{
		"prod": {Engine: "mysql", Host: "db.example.com"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(config.EnvPath, path)
	a.Info.Version = "8.4.3"
	a.Config = engine.Config{Settings: map[string]engine.Setting{
		"max_connections":  {Value: "151"},
		"open_files_limit": {Value: "961"},
	}}

	db := filepath.Join(t.TempDir(), "snapshots.db")
	t.Setenv(store.EnvPath, db)
	s, err := store.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	// Restarted an hour before the last of two days of samples.
	for i, uptime := range []time.Duration{100 * time.Hour, 125 * time.Hour, 30 * time.Minute, time.Hour} {
		at := []time.Duration{-60 * time.Hour, -35 * time.Hour, -30 * time.Minute, 0}[i]
		snap := engine.Snapshot{CollectedAt: now().Add(at), Uptime: uptime, Metrics: map[string]float64{
			"status.Max_used_connections": 150,
			"status.Connections":          float64(1000 + i),
		}}
		if err := s.Save(context.Background(), "prod", "mysql", snap, engine.MetricKinds("mysql")); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	// Room for a raise, so that there is a recommendation to judge.
	a.Config.Settings["open_files_limit"] = engine.Setting{Value: "100000"}
	got := recommendJSON(t, "--source", "snapshots", "--window", "3d")
	if w := strings.Join(got.Warnings, "\n"); !strings.Contains(w, "window of Max_used_connections is 1h0m0s") {
		t.Errorf("warnings = %q", w)
	}
	a.Config.Settings["open_files_limit"] = engine.Setting{Value: "961"}
	got = recommendJSON(t, "--source", "snapshots", "--window", "3d")
	if w := strings.Join(got.Warnings, "\n"); !strings.Contains(w, "max_connections: no raise, open_files_limit 961") {
		t.Errorf("warnings = %q", w)
	}
}
