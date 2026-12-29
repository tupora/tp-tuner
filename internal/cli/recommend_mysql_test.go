// SPDX-License-Identifier: FSL-1.1-ALv2

package cli

import (
	"context"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/tupora/tp-tuner/internal/config"
	"github.com/tupora/tp-tuner/internal/engine"
	"github.com/tupora/tp-tuner/internal/engine/fake"
	"github.com/tupora/tp-tuner/internal/recommend"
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

// The buffer pool advice rests on the settings and the metrics, not on whether
// they were read live or from stored snapshots.
func TestRecommendMySQLBufferPoolLiveAndHistory(t *testing.T) {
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
	a.Config = engine.Config{Settings: map[string]engine.Setting{}}
	for name, value := range map[string]string{
		"innodb_buffer_pool_size": "134217728", "innodb_buffer_pool_chunk_size": "134217728",
		"innodb_buffer_pool_instances": "1", "innodb_page_size": "16384", "persisted_globals_load": "ON",
		"persisted_variables.read": "yes", "innodb_buffer_pool_size.source": "COMPILED",
		"innodb_buffer_pool_chunk_size.source": "COMPILED", "innodb_buffer_pool_instances.source": "COMPILED",
	} {
		a.Config.Settings[name] = engine.Setting{Value: value}
	}
	for _, name := range []string{"innodb_buffer_pool_size", "innodb_buffer_pool_chunk_size"} {
		a.Config.Settings[name] = engine.Setting{Value: a.Config.Settings[name].Value, Unit: "B"}
	}
	// metrics adds the counters n times over to the same gauges.
	metrics := func(n float64) map[string]float64 {
		return map[string]float64{
			"status.Innodb_buffer_pool_read_requests": n * 100_000,
			"status.Innodb_buffer_pool_reads":         n * 5_000,
			"status.Innodb_buffer_pool_wait_free":     n * 3,
			"status.Innodb_buffer_pool_pages_free":    10,
			"status.Innodb_buffer_pool_pages_total":   8192,
		}
	}
	a.Snapshot = engine.Snapshot{CollectedAt: now(), Uptime: 72 * time.Hour, Metrics: metrics(1)}

	db := filepath.Join(t.TempDir(), "snapshots.db")
	t.Setenv(store.EnvPath, db)
	s, err := store.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	for i, age := range []time.Duration{48 * time.Hour, 0} {
		snap := engine.Snapshot{CollectedAt: now().Add(-age), Uptime: 72*time.Hour - age, Metrics: metrics(float64(i + 1))}
		if err := s.Save(context.Background(), "prod", "mysql", snap, engine.MetricKinds("mysql")); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	advice := func(args ...string) recommend.Recommendation {
		t.Helper()
		report := recommendJSON(t, args...)
		for _, r := range report.Recommendations {
			if r.Knob == "innodb_buffer_pool_size" {
				// The evidence says which span it was seen in.
				r.Evidence = nil
				return r
			}
		}
		t.Fatalf("%q: no buffer pool advice in %+v", args, report)
		return recommend.Recommendation{}
	}
	live, stored := advice(), advice("--source", "snapshots", "--window", "3d")
	if !reflect.DeepEqual(live, stored) {
		t.Errorf("live = %+v\nfrom snapshots = %+v", live, stored)
	}
}
