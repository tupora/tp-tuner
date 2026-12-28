// SPDX-License-Identifier: FSL-1.1-ALv2

package store

import (
	"context"
	"database/sql"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tupora/tp-tuner/internal/engine"
)

var (
	t0    = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	kinds = map[string]engine.MetricKind{"c": engine.MetricCounter, "g": engine.MetricGauge}
)

// newStore opens a store in a directory with a space and URI metacharacters.
func newStore(t *testing.T) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "a dir?#%", "snapshots.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s, path
}

// save stores n snapshots of a target, one minute apart from t0.
func save(t *testing.T, s *Store, target string, n int) {
	t.Helper()
	for i := range n {
		snap := engine.Snapshot{
			CollectedAt: t0.Add(time.Duration(i) * time.Minute),
			Uptime:      time.Hour + time.Duration(i)*time.Minute,
			Metrics:     map[string]float64{"c": float64(i) * 1.5, "g": 7, "x": 1},
		}
		if err := s.Save(context.Background(), target, "postgres", snap, kinds); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRoundTripRangeAndPrune(t *testing.T) {
	ctx := context.Background()
	s, _ := newStore(t)
	save(t, s, "a", 4)
	save(t, s, "b", 1)

	list, err := s.List(ctx, "a", time.Time{}, time.Time{})
	if err != nil || len(list) != 4 {
		t.Fatalf("List = %v, %v", list, err)
	}
	if list[1].CollectedAt != t0.Add(time.Minute) || list[1].Uptime != 61*time.Minute || list[1].Metrics != 3 {
		t.Errorf("info = %+v", list[1])
	}

	series, err := s.Source("a").Series(ctx, time.Time{}, time.Time{})
	if err != nil || len(series.Samples) != 4 {
		t.Fatalf("Series = %+v, %v", series, err)
	}
	got := series.Samples[3]
	if got.At != t0.Add(3*time.Minute) || got.Uptime != 63*time.Minute ||
		!maps.Equal(got.Metrics, map[string]float64{"c": 4.5, "g": 7, "x": 1}) {
		t.Errorf("sample = %+v", got)
	}
	if !maps.Equal(series.Kinds, kinds) {
		t.Errorf("kinds = %v", series.Kinds)
	}

	from, to := t0.Add(time.Minute), t0.Add(2*time.Minute)
	if list, _ = s.List(ctx, "a", from, to); len(list) != 2 {
		t.Errorf("range list = %v", list)
	}
	if series, _ = s.Source("a").Series(ctx, from, to); len(series.Samples) != 2 {
		t.Errorf("range series = %+v", series)
	}

	n, err := s.Prune(ctx, "a", t0.Add(2*time.Minute))
	if err != nil || n != 2 {
		t.Fatalf("Prune = %d, %v", n, err)
	}
	if list, _ = s.List(ctx, "a", time.Time{}, time.Time{}); len(list) != 2 {
		t.Errorf("after prune = %v", list)
	}
	if list, _ = s.List(ctx, "b", time.Time{}, time.Time{}); len(list) != 1 {
		t.Errorf("other target = %v", list)
	}
	var orphans int
	err = s.db.QueryRow(`SELECT count(*) FROM metrics WHERE snapshot_id NOT IN (SELECT id FROM snapshots)`).Scan(&orphans)
	if err != nil || orphans != 0 {
		t.Errorf("orphan metrics = %d, %v", orphans, err)
	}
}

func TestSnapshotWithoutMetrics(t *testing.T) {
	ctx := context.Background()
	s, _ := newStore(t)
	if err := s.Save(ctx, "a", "postgres", engine.Snapshot{CollectedAt: t0}, nil); err != nil {
		t.Fatal(err)
	}
	series, err := s.Source("a").Series(ctx, time.Time{}, time.Time{})
	if err != nil || len(series.Samples) != 1 || len(series.Samples[0].Metrics) != 0 {
		t.Fatalf("Series = %+v, %v", series, err)
	}
}

// Two snapshots in one millisecond are both kept, in the order they were saved.
func TestSameMillisecondAndServerIdentity(t *testing.T) {
	ctx := context.Background()
	s, _ := newStore(t)
	servers := []engine.Identity{
		{ID: "7", Endpoint: "db:5432", Role: engine.RolePrimary, Instance: "start-1"},
		{ID: "8", Endpoint: "other:5432", Role: engine.RoleReplica, Instance: "start-2"},
	}
	for i, server := range servers {
		snap := engine.Snapshot{CollectedAt: t0, Metrics: map[string]float64{"c": float64(i), "g": 7}, Server: server}
		if err := s.Save(ctx, "a", "postgres", snap, kinds); err != nil {
			t.Fatal(err)
		}
	}
	list, err := s.List(ctx, "a", time.Time{}, time.Time{})
	if err != nil || len(list) != 2 || list[0].Server != servers[0] || list[1].Server != servers[1] {
		t.Fatalf("List = %+v, %v", list, err)
	}
	series, err := s.Source("a").Series(ctx, time.Time{}, time.Time{})
	if err != nil || len(series.Samples) != 2 {
		t.Fatalf("Series = %+v, %v", series, err)
	}
	for i, sample := range series.Samples {
		if sample.Server != servers[i] || sample.Metrics["c"] != float64(i) || len(sample.Metrics) != 2 {
			t.Errorf("sample %d = %+v", i, sample)
		}
	}
}

// The newest snapshot of each server from before the range comes apart from
// those inside it.
func TestSeriesBefore(t *testing.T) {
	ctx := context.Background()
	s, _ := newStore(t)
	db := engine.Identity{Endpoint: "db:5432"}
	other := engine.Identity{Endpoint: "other:5432"}
	for m, server := range []engine.Identity{db, other, db, db} {
		snap := engine.Snapshot{
			CollectedAt: t0.Add(time.Duration(m) * time.Minute),
			Metrics:     map[string]float64{"c": float64(m)},
			Server:      server,
		}
		if err := s.Save(ctx, "a", "postgres", snap, kinds); err != nil {
			t.Fatal(err)
		}
	}
	save(t, s, "b", 3)

	series, err := s.Source("a").Series(ctx, t0.Add(3*time.Minute), time.Time{})
	if err != nil || len(series.Samples) != 1 || len(series.Before) != 2 {
		t.Fatalf("Series = %+v, %v", series, err)
	}
	if series.Before[0].Server != other || series.Before[0].Metrics["c"] != 1 ||
		series.Before[1].Server != db || series.Before[1].Metrics["c"] != 2 || series.Samples[0].Metrics["c"] != 3 {
		t.Errorf("series = %+v", series)
	}
}

func TestReadWhileOpenTwice(t *testing.T) {
	s, path := newStore(t)
	other, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = other.Close() }()
	save(t, s, "a", 2)
	list, err := other.List(context.Background(), "a", time.Time{}, time.Time{})
	if err != nil || len(list) != 2 {
		t.Fatalf("List = %v, %v", list, err)
	}
	var mode string
	if err := other.db.QueryRow(`PRAGMA journal_mode`).Scan(&mode); err != nil || mode != "wal" {
		t.Fatalf("journal_mode = %q, %v", mode, err)
	}
}

// Processes may open a new store at the same moment, for example "recommend"
// while "collect" is starting.
func TestConcurrentOpenOfNewStore(t *testing.T) {
	for range 50 {
		path := filepath.Join(t.TempDir(), "snapshots.db")
		errs := make(chan error, 4)
		for range cap(errs) {
			go func() {
				s, err := Open(path)
				if err == nil {
					err = s.Close()
				}
				errs <- err
			}()
		}
		for range cap(errs) {
			if err := <-errs; err != nil {
				t.Fatal(err)
			}
		}
	}
}

func userVersion(t *testing.T, db *sql.DB) int {
	t.Helper()
	var v int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestMigrations(t *testing.T) {
	ctx := context.Background()
	// An empty file is a database at user_version 0.
	path := filepath.Join(t.TempDir(), "snapshots.db")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if v := userVersion(t, s.db); v != 1 {
		t.Fatalf("user_version = %d", v)
	}
	save(t, s, "a", 2)
	_ = s.Close()

	two := []string{migrations[0], `ALTER TABLE snapshots ADD COLUMN note TEXT NOT NULL DEFAULT ''`}
	s, err = open(path, two)
	if err != nil {
		t.Fatal(err)
	}
	if v := userVersion(t, s.db); v != 2 {
		t.Fatalf("user_version = %d", v)
	}
	list, err := s.List(ctx, "a", time.Time{}, time.Time{})
	if err != nil || len(list) != 2 || list[0].Metrics != 3 {
		t.Fatalf("rows after upgrade = %v, %v", list, err)
	}
	_ = s.Close()

	_, err = Open(path)
	if err == nil || !strings.Contains(err.Error(), "schema version 2 is newer") {
		t.Fatalf("err = %v", err)
	}
}

func TestFailedMigrationRollsBack(t *testing.T) {
	path := filepath.Join(t.TempDir(), "snapshots.db")
	_, err := open(path, []string{migrations[0], `CREATE TABLE extra (a); NOT SQL`})
	if err == nil || !strings.Contains(err.Error(), "version 2") {
		t.Fatalf("err = %v", err)
	}
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if _, err := s.db.Exec(`SELECT * FROM extra`); err == nil {
		t.Fatal("failed step was not rolled back")
	}
}

func TestPermissions(t *testing.T) {
	s, path := newStore(t)
	save(t, s, "a", 1)
	for p, want := range map[string]os.FileMode{
		filepath.Dir(path): 0o700, path: 0o600, path + "-wal": 0o600,
	} {
		info, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != want {
			t.Errorf("%s: mode %o, want %o", p, got, want)
		}
	}
}

func TestDefaultPath(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	cases := []struct{ store, xdg, want string }{
		{"/x/y.db", "/data", "/x/y.db"},
		{"", "/data", "/data/tp-tuner/snapshots.db"},
		{"", "", filepath.Join(home, ".local", "share", "tp-tuner", "snapshots.db")},
	}
	for _, c := range cases {
		t.Setenv(EnvPath, c.store)
		t.Setenv("XDG_DATA_HOME", c.xdg)
		got, err := DefaultPath()
		if err != nil || got != c.want {
			t.Errorf("DefaultPath() = %q, %v, want %q", got, err, c.want)
		}
	}
}
