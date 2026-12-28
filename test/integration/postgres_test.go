// SPDX-License-Identifier: FSL-1.1-ALv2

//go:build integration

// Package integration runs tp-tuner against real database servers. It needs
// Docker.
package integration

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/tupora/tp-tuner/internal/cli"
	"github.com/tupora/tp-tuner/internal/config"
	"github.com/tupora/tp-tuner/internal/recommend"
)

const passwordEnv = "TP_TUNER_TEST_PASSWORD"

func TestPostgres(t *testing.T) {
	for _, image := range []string{"postgres:14", "postgres:17"} {
		t.Run(image, func(t *testing.T) { testRecommend(t, image) })
	}
}

func testRecommend(t *testing.T, image string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	password := rand.Text()
	container, err := postgres.Run(ctx, image,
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

	out, err := runRecommend(ctx, t, config.Target{
		Engine: "postgres", Host: server.Host, Port: int(server.Port),
		User: "tuner", Database: "app", SSLMode: "disable", PasswordEnv: passwordEnv,
	}, password)
	if err != nil {
		t.Fatal(err)
	}
	report := decodeReport(t, out)
	t.Logf("%s: %d recommendations, warnings %v", report.Version, len(report.Recommendations), report.Warnings)

	if major := strings.TrimPrefix(image, "postgres:"); !strings.HasPrefix(report.Version, major+".") {
		t.Errorf("reported version %q, want major %s", report.Version, major)
	}
	// At least one recommendation must rest on what the server measured, not
	// only on the host flags. cache_hit_ratio comes from pg_stat_database.
	for _, r := range report.Recommendations {
		for _, e := range r.Evidence {
			if strings.HasPrefix(e.Metric, "pg_stat_") || e.Metric == "cache_hit_ratio" {
				t.Logf("server statistic evidence: %s %s = %s (%s)", r.Knob, e.Metric, e.Value, e.Window)
				return
			}
		}
	}
	t.Fatalf("no recommendation with server statistic evidence: %s", out)
}

// runRecommend writes a config holding one target and runs
// "tp-tuner recommend" on it. It returns everything the command printed.
func runRecommend(ctx context.Context, t *testing.T, target config.Target, password string) (string, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := config.Save(path, &config.Config{Targets: map[string]config.Target{"it": target}}); err != nil {
		t.Fatal(err)
	}
	t.Setenv(config.EnvPath, path)
	t.Setenv(passwordEnv, password)

	var out bytes.Buffer
	cmd := cli.NewRootCmd()
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"recommend", "it", "--ram", "8GB", "--cpus", "4", "--storage", "ssd", "--format", "json"})
	err := cmd.ExecuteContext(ctx)
	return out.String(), err
}

func decodeReport(t *testing.T, out string) recommend.Report {
	t.Helper()
	var report recommend.Report
	if err := json.Unmarshal([]byte(out), &report); err != nil {
		t.Fatalf("decode %s: %v", out, err)
	}
	return report
}

// workload creates some reads, writes and a sort that spills to disk, and
// returns the parsed connection settings.
func workload(ctx context.Context, t *testing.T, dsn string) *pgx.ConnConfig {
	t.Helper()
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := pgx.ConnectConfig(ctx, cfg.Copy())
	if err != nil {
		t.Fatal(err)
	}
	// Closing the session flushes its statistics.
	defer func() { _ = conn.Close(ctx) }()
	for _, sql := range []string{
		`CREATE EXTENSION pg_stat_statements`,
		`CREATE TABLE items (id int PRIMARY KEY, body text)`,
		`INSERT INTO items SELECT i, repeat(md5(i::text), 4) FROM generate_series(1, 200000) i`,
		`UPDATE items SET body = reverse(body) WHERE id % 2 = 0`,
		`DELETE FROM items WHERE id % 10 = 0`,
		`SET work_mem = '64kB'`,
		`SELECT count(*) FROM (SELECT body FROM items ORDER BY body) s`,
		`CHECKPOINT`,
	} {
		if _, err := conn.Exec(ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	return cfg
}
