// SPDX-License-Identifier: FSL-1.1-ALv2

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tupora/tp-tuner/internal/config"
	"github.com/tupora/tp-tuner/internal/engine"
	"github.com/tupora/tp-tuner/internal/engine/fake"
	"github.com/tupora/tp-tuner/internal/store"
)

// ticking is a fake adapter that stamps each snapshot with the current time
// and fails the collections numbered in fail.
type ticking struct {
	*fake.Adapter
	fail  map[int64]bool
	calls *atomic.Int64
}

func (a ticking) Collect(ctx context.Context) (engine.Snapshot, error) {
	if a.fail[a.calls.Add(1)] {
		return engine.Snapshot{}, errors.New("connection lost")
	}
	snap, err := a.Adapter.Collect(ctx)
	snap.CollectedAt = time.Now()
	return snap, err
}

// useCollector points the CLI at a ticking adapter and a temporary store, and
// returns the store path and the number of connections opened.
func useCollector(t *testing.T, fail ...int64) (string, *atomic.Int64) {
	t.Helper()
	useFake(t, fake.New())
	now = time.Now
	a := ticking{Adapter: fake.New(), fail: map[int64]bool{}, calls: &atomic.Int64{}}
	for _, n := range fail {
		a.fail[n] = true
	}
	opened := &atomic.Int64{}
	openAdapter = func(context.Context, string, engine.Params) (engine.Adapter, error) {
		opened.Add(1)
		return a, nil
	}
	path := filepath.Join(t.TempDir(), "snapshots.db")
	t.Setenv(store.EnvPath, path)
	return path, opened
}

func listStored(t *testing.T, path string) []store.Info {
	t.Helper()
	s, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	list, err := s.List(context.Background(), "prod", time.Time{}, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	return list
}

func TestCollectAndListSnapshots(t *testing.T) {
	path, _ := useCollector(t)
	out, err := run(t, "collect", "prod", "--interval", "5ms", "--duration", "60ms")
	if err != nil {
		t.Fatal(err)
	}
	stored := listStored(t, path)
	if len(stored) < 3 {
		t.Fatalf("stored %d snapshots: %s", len(stored), out)
	}
	if stored[0].Metrics != len(fake.New().Snapshot.Metrics) || stored[0].Uptime != 72*time.Hour {
		t.Errorf("snapshot = %+v", stored[0])
	}
	if !strings.Contains(out, "stored ") || !strings.Contains(out, path) {
		t.Errorf("output = %q", out)
	}

	out, err = run(t, "snapshots", "prod", "--format", "json")
	if err != nil {
		t.Fatal(err)
	}
	var list snapshotList
	if err := json.Unmarshal([]byte(out), &list); err != nil {
		t.Fatal(err)
	}
	if list.Count != len(stored) || len(list.Snapshots) != len(stored) || list.CoveredSeconds <= 0 {
		t.Errorf("list = %+v", list)
	}
	out, err = run(t, "snapshots", "prod", "--window", "1d")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"COLLECTED AT", "72h0m0s", "snapshot(s) of prod covering"} {
		if !strings.Contains(out, want) {
			t.Errorf("output misses %q:\n%s", want, out)
		}
	}
}

func TestCollectStoreHoldsNoPassword(t *testing.T) {
	path, _ := useCollector(t)
	const secret = "s3cret-hunter2-value"
	t.Setenv("TP_TUNER_TEST_PASSWORD", secret)
	err := config.Save(os.Getenv(config.EnvPath), &config.Config{Targets: map[string]config.Target{
		"prod": {Engine: "postgres", Host: "db.example.com", PasswordEnv: "TP_TUNER_TEST_PASSWORD"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	var got string
	open := openAdapter
	openAdapter = func(ctx context.Context, name string, p engine.Params) (engine.Adapter, error) {
		got = p.Password
		return open(ctx, name, p)
	}
	if _, err := run(t, "collect", "prod", "--interval", "5ms", "--duration", "20ms"); err != nil {
		t.Fatal(err)
	}
	if got != secret {
		t.Fatal("the password did not reach the adapter")
	}
	files, err := filepath.Glob(path + "*")
	if err != nil || len(files) == 0 {
		t.Fatalf("files = %v, %v", files, err)
	}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(b, []byte(secret)) {
			t.Errorf("%s contains the password", f)
		}
	}
}

func TestCollectStopsWhenCanceled(t *testing.T) {
	path, _ := useCollector(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var out bytes.Buffer
	cmd := NewRootCmd()
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"collect", "prod", "--interval", "5ms"})
	result := make(chan error, 1)
	go func() { result <- cmd.ExecuteContext(ctx) }()

	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(path); err == nil && len(listStored(t, path)) > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("nothing was stored")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	select {
	case err := <-result:
		if err != nil {
			t.Fatalf("err = %v: %s", err, out.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("collect did not stop")
	}
	if len(listStored(t, path)) == 0 || !strings.Contains(out.String(), "stored ") {
		t.Errorf("output = %q", out.String())
	}
}

func TestCollectFailures(t *testing.T) {
	path, _ := useCollector(t, 1)
	_, err := run(t, "collect", "prod", "--interval", "5ms", "--duration", "20ms")
	if err == nil || !strings.Contains(err.Error(), "connection lost") {
		t.Fatalf("err = %v", err)
	}
	if n := len(listStored(t, path)); n != 0 {
		t.Errorf("stored %d", n)
	}

	path, opened := useCollector(t, 2)
	out, err := run(t, "collect", "prod", "--interval", "5ms", "--duration", "60ms")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "warning: collection failed: connection lost") {
		t.Errorf("output = %q", out)
	}
	if opened.Load() != 2 || len(listStored(t, path)) < 2 {
		t.Errorf("opened %d, stored %d", opened.Load(), len(listStored(t, path)))
	}
}

func TestCollectRetention(t *testing.T) {
	for retention, want := range map[string]bool{"30d": false, "0": true} {
		t.Run(retention, func(t *testing.T) {
			path, _ := useCollector(t)
			s, err := store.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			old := engine.Snapshot{CollectedAt: time.Now().Add(-40 * 24 * time.Hour)}
			if err := s.Save(context.Background(), "prod", "postgres", old, nil); err != nil {
				t.Fatal(err)
			}
			_ = s.Close()
			_, err = run(t, "collect", "prod", "--interval", "5ms", "--duration", "10ms", "--retention", retention)
			if err != nil {
				t.Fatal(err)
			}
			list := listStored(t, path)
			if kept := list[0].CollectedAt.Before(time.Now().Add(-30 * 24 * time.Hour)); kept != want {
				t.Errorf("old snapshot kept = %v, want %v", kept, want)
			}
		})
	}
}

func TestCollectAndSnapshotsFlagErrors(t *testing.T) {
	useCollector(t)
	for want, args := range map[string][]string{
		"--interval must be greater than 0": {"collect", "prod", "--interval", "0"},
		"--interval: invalid duration":      {"collect", "prod", "--interval", "-1s"},
		"--duration: invalid duration":      {"collect", "prod", "--duration", "soon"},
		"--retention: invalid duration":     {"collect", "prod", "--retention", "d"},
		"--window: invalid duration":        {"snapshots", "prod", "--window", "1y"},
		"unknown format":                    {"snapshots", "prod", "--format", "md"},
		"not defined":                       {"snapshots", "staging"},
	} {
		if _, err := run(t, args...); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%v: err = %v, want %q", args, err, want)
		}
	}
}

func TestParseDuration(t *testing.T) {
	for in, want := range map[string]time.Duration{
		"90s": 90 * time.Second, "1h30m": 90 * time.Minute, "7d": 168 * time.Hour,
		"2w": 336 * time.Hour, "1.5d": 36 * time.Hour, "0": 0,
	} {
		if got, err := parseDuration(in); err != nil || got != want {
			t.Errorf("parseDuration(%q) = %v, %v, want %v", in, got, err, want)
		}
	}
	for _, in := range []string{"", "d", "-1d", "-5s", "7days", "1e30w", "NaNd"} {
		if got, err := parseDuration(in); err == nil {
			t.Errorf("parseDuration(%q) = %v, want an error", in, got)
		}
	}
}
