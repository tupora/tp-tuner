// SPDX-License-Identifier: FSL-1.1-ALv2

//go:build integration

package integration

import (
	"bytes"
	"context"
	"crypto/rand"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/tupora/tp-tuner/internal/cli"
	"github.com/tupora/tp-tuner/internal/config"
	"github.com/tupora/tp-tuner/internal/history"
	"github.com/tupora/tp-tuner/internal/recommend"
	"github.com/tupora/tp-tuner/internal/store"
)

const tempFiles = "pg_stat_database.temp_files"

// TestSnapshotsPostgres17 collects snapshots while a second workload runs and
// checks that the recommendations rest on what happened in between.
func TestSnapshotsPostgres17(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	password := rand.Text()
	container, err := postgres.Run(ctx, "postgres:17",
		postgres.WithDatabase("app"),
		postgres.WithUsername("tuner"),
		postgres.WithPassword(password),
		testcontainers.WithCmdArgs("-c", "shared_preload_libraries=pg_stat_statements"),
		postgres.BasicWaitStrategies(),
	)
	testcontainers.CleanupContainer(t, container)
	if err != nil {
		t.Fatal(err)
	}
	dsn, err := container.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	server := workload(ctx, t, dsn)

	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.yaml")
	err = config.Save(configPath, &config.Config{Targets: map[string]config.Target{"it": {
		Engine: "postgres", Host: server.Host, Port: int(server.Port),
		User: "tuner", Database: "app", SSLMode: "disable", PasswordEnv: passwordEnv,
	}}})
	if err != nil {
		t.Fatal(err)
	}
	storePath := filepath.Join(dir, "snapshots.db")
	t.Setenv(config.EnvPath, configPath)
	t.Setenv(store.EnvPath, storePath)
	t.Setenv(passwordEnv, password)

	collectWhile(ctx, t, storePath, func() { spill(ctx, t, server) })

	host := []string{"--ram", "8GB", "--cpus", "4", "--storage", "ssd", "--format", "json"}
	out, err := runCLI(ctx, slices.Concat([]string{"recommend", "it", "--source", "snapshots", "--window", "1h"}, host))
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	fromSnapshots := decodeReport(t, out)
	out, err = runCLI(ctx, slices.Concat([]string{"recommend", "it"}, host))
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	live := decodeReport(t, out)
	t.Logf("snapshots: %d recommendations, warnings %v", len(fromSnapshots.Recommendations), fromSnapshots.Warnings)

	warnings := strings.Join(fromSnapshots.Warnings, "\n")
	if !strings.Contains(warnings, "under 24h") {
		t.Errorf("warnings miss the under-24h notice: %v", fromSnapshots.Warnings)
	}
	for _, r := range fromSnapshots.Recommendations {
		if r.Confidence != recommend.ConfidenceLow {
			t.Errorf("%s: confidence %s", r.Knob, r.Confidence)
		}
		for _, e := range r.Evidence {
			if (strings.HasPrefix(e.Metric, "pg_stat_") || e.Metric == "cache_hit_ratio") &&
				!strings.HasPrefix(e.Window, "delta over ") {
				t.Errorf("%s: %s has window %q", r.Knob, e.Metric, e.Window)
			}
		}
	}
	delta, total := evidence(t, fromSnapshots, tempFiles), evidence(t, live, tempFiles)
	t.Logf("%s: %v from snapshots, %v cumulative", tempFiles, delta, total)
	if delta <= 0 || delta >= total {
		t.Errorf("%s: delta %v, cumulative %v: want 0 < delta < cumulative", tempFiles, delta, total)
	}
}

func runCLI(ctx context.Context, args []string) (string, error) {
	var out bytes.Buffer
	cmd := cli.NewRootCmd()
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs(args)
	err := cmd.ExecuteContext(ctx)
	return out.String(), err
}

// collectWhile runs "collect", calls during once a first snapshot exists, and
// stops collecting when the stored deltas show temporary files. PostgreSQL
// flushes statistics with a delay, so that can take a few snapshots.
func collectWhile(ctx context.Context, t *testing.T, storePath string, during func()) {
	t.Helper()
	collectCtx, stop := context.WithCancel(ctx)
	defer stop()
	var out string
	result := make(chan error, 1)
	go func() {
		var err error
		out, err = runCLI(collectCtx, []string{"collect", "it", "--interval", "1s", "--duration", "5m"})
		result <- err
	}()

	s, err := store.Open(storePath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	waitFor := func(what string, done func(history.Series) bool) {
		t.Helper()
		deadline := time.After(time.Minute)
		for {
			series, err := s.Source("it").Series(ctx, time.Time{}, time.Time{})
			if err != nil {
				t.Fatal(err)
			}
			if done(series) {
				return
			}
			select {
			case err := <-result:
				t.Fatalf("collect ended early: %v: %s", err, out)
			case <-deadline:
				t.Fatalf("timed out waiting for %s", what)
			case <-time.After(200 * time.Millisecond):
			}
		}
	}

	waitFor("a first snapshot", func(s history.Series) bool { return len(s.Samples) > 0 })
	during()
	waitFor("a temporary file delta", func(s history.Series) bool {
		a, err := history.Analyze(s)
		return err == nil && a.Totals[tempFiles] > 0
	})

	stop()
	if err := <-result; err != nil {
		t.Fatalf("collect: %v: %s", err, out)
	}
	list, err := s.List(ctx, "it", time.Time{}, time.Time{})
	if err != nil || len(list) < 2 {
		t.Fatalf("stored %d snapshots, %v: %s", len(list), err, out)
	}
	t.Logf("collect: %s", out)
}

// spill runs a second sort that spills to disk, and some writes. Closing the
// session flushes its statistics.
func spill(ctx context.Context, t *testing.T, cfg *pgx.ConnConfig) {
	t.Helper()
	conn, err := pgx.ConnectConfig(ctx, cfg.Copy())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(ctx) }()
	for _, sql := range []string{
		`UPDATE items SET body = reverse(body) WHERE id % 5 = 0`,
		`SET work_mem = '64kB'`,
		`SELECT count(*) FROM (SELECT body FROM items ORDER BY body) s`,
	} {
		if _, err := conn.Exec(ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
}

// evidence returns the value a report gives for a metric.
func evidence(t *testing.T, report recommend.Report, metric string) float64 {
	t.Helper()
	for _, r := range report.Recommendations {
		for _, e := range r.Evidence {
			if e.Metric != metric {
				continue
			}
			v, err := strconv.ParseFloat(e.Value, 64)
			if err != nil {
				t.Fatalf("%s: %v", metric, err)
			}
			return v
		}
	}
	t.Fatalf("no evidence for %s in %+v", metric, report.Recommendations)
	return 0
}
