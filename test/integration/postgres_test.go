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
	"io"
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
	"github.com/tupora/tp-tuner/internal/engine"
	"github.com/tupora/tp-tuner/internal/recommend"
)

const passwordEnv = "TP_TUNER_TEST_PASSWORD"

func TestPostgres(t *testing.T) {
	for _, image := range []string{"postgres:13", "postgres:14", "postgres:15", "postgres:16", "postgres:17", "postgres:18"} {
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
	checkLocalErrors(ctx, t, server, password)
	checkNoInherit(ctx, t, image, server)
	checkInheritThroughGroup(ctx, t, image, server)

	// Statistics survive a clean restart, so their age is never the uptime.
	if strings.Contains(out, "since server start") {
		t.Errorf("evidence claims server start: %s", out)
	}
	// Runs after recommend because it resets statistics.
	checkCollectors(ctx, t, image, server, password)
	checkDatabaseWindow(ctx, t, server, password)
	// Runs last because it crashes the server.
	checkCrashRecovery(ctx, t, image, container, server, password)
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

// checkCollectors runs every collector query against the server. A failing
// query is only a warning to the user, so a wrong column name is caught here.
func checkCollectors(ctx context.Context, t *testing.T, image string, server *pgx.ConnConfig, password string) {
	t.Helper()
	major, err := strconv.Atoi(strings.TrimPrefix(image, "postgres:"))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"pg_stat_database", "pg_stat_statements"}
	if major < 17 {
		want = append(want, "pg_stat_bgwriter")
	} else {
		want = append(want, "pg_stat_checkpointer")
	}
	if major >= 14 {
		want = append(want, "pg_stat_wal")
	}
	if major >= 16 {
		want = append(want, "pg_stat_io")
	}

	a, err := engine.Open(ctx, "postgres", engine.Params{
		Host: server.Host, Port: int(server.Port),
		User: "tuner", Database: "app", SSLMode: "disable", Password: password,
	})
	if err != nil {
		t.Fatal(err)
	}
	if c, ok := a.(io.Closer); ok {
		defer func() { _ = c.Close() }()
	}
	collect := func() engine.Snapshot {
		snap, err := a.Collect(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return snap
	}
	snap := collect()
	if len(snap.Warnings) != 0 || !slices.Equal(snap.Collectors, want) {
		t.Fatalf("collectors = %v, want %v, warnings %v", snap.Collectors, want, snap.Warnings)
	}
	for _, view := range want {
		if _, ok := snap.Windows[view]; !ok && view != "pg_stat_statements" {
			t.Errorf("no window for %s: %v", view, snap.Windows)
		}
	}
	// Since 15 a database that was never reset has no stats_reset. On a new
	// cluster it is as old as the views that initdb stamped together, until one
	// of them is reset by hand.
	if major >= 15 {
		if w := snap.Windows["pg_stat_database"]; w <= 0 || w > 5*time.Minute {
			t.Errorf("database window of a new cluster = %v", w)
		}
		adminExec(ctx, t, server, `SELECT pg_stat_reset_shared('wal')`)
		time.Sleep(2 * time.Second)
		snap = collect()
	}
	if known := snap.Windows["pg_stat_database"] > 0; known != (major < 15) {
		t.Errorf("database window = %v before any reset", snap.Windows["pg_stat_database"])
	}

	// The counters are summed over all databases, so a reset of another
	// database shortens their window, even while others were never reset. The
	// snapshot window follows the current database alone.
	reset := func(database string) engine.Snapshot {
		cfg := server.Copy()
		cfg.Database = database
		conn, err := pgx.ConnectConfig(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = conn.Close(ctx) }()
		if _, err := conn.Exec(ctx, `SELECT pg_stat_reset()`); err != nil {
			t.Fatal(err)
		}
		// Statistics views may be served from a cache for up to a second.
		time.Sleep(2 * time.Second)
		return collect()
	}
	young := func(w time.Duration) bool { return w > 0 && w < time.Minute }

	after := reset("postgres")
	if w := after.Windows["pg_stat_database"]; !young(w) {
		t.Errorf("database window = %v after resetting another database", w)
	}
	if major >= 15 && after.Window != 0 {
		t.Errorf("snapshot window = %v after resetting another database", after.Window)
	}
	reset("template1")
	after = reset("app")
	if w := after.Windows["pg_stat_database"]; !young(w) || !young(after.Window) {
		t.Errorf("windows = %v and %v after resetting every database", w, after.Window)
	}
}

// checkDatabaseWindow runs the pg_stat_database collector against chosen
// stats_reset values, which a real server cannot be given: a view found ahead
// of the catalog's stands in for it. It changes the search_path of "app".
func checkDatabaseWindow(ctx context.Context, t *testing.T, server *pgx.ConnConfig, password string) {
	t.Helper()
	admin, err := pgx.ConnectConfig(ctx, server.Copy())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = admin.Close(ctx) }()
	exec := func(sql string) {
		if _, err := admin.Exec(ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	exec(`CREATE SCHEMA shadow`)
	exec(`ALTER DATABASE app SET search_path = shadow, pg_catalog`)

	const day = 24 * time.Hour
	// The oldest of the databases with activity; unknown where not named here.
	oldest := map[string]time.Duration{"all old": 3 * day, "shared catalogs reset": 3 * day,
		"shared catalogs never reset": 3 * day, "idle database never reset": 3 * day}
	for _, c := range []struct {
		name, current, other string
		want                 time.Duration // zero means unknown
		// more holds further rows: datid, name, stats_reset and activity.
		more string
	}{
		{"old and never reset", "now() - interval '48 hours'", "NULL", 0, ""},
		{"never reset and old", "NULL", "now() - interval '48 hours'", 0, ""},
		{"never reset and young", "NULL", "now() - interval '1 hour'", time.Hour, ""},
		{"all old", "now() - interval '72 hours'", "now() - interval '48 hours'", 2 * day, ""},
		{"all never reset", "NULL", "NULL", 0, ""},
		{"shared catalogs reset", "now() - interval '72 hours'", "now() - interval '48 hours'", 2 * day,
			", (0, NULL, now() - interval '1 hour', 1)"},
		{"shared catalogs never reset", "now() - interval '72 hours'", "now() - interval '48 hours'", 2 * day,
			", (0, NULL, NULL, 1)"},
		{"idle database never reset", "now() - interval '72 hours'", "now() - interval '48 hours'", 2 * day,
			", (3, 'idle', NULL, 0)"},
	} {
		exec(`CREATE OR REPLACE VIEW shadow.pg_stat_database AS
SELECT datid::oid, datname::name, stats_reset::timestamptz,
       activity::bigint AS blks_hit, activity::bigint AS blks_read, 0::bigint AS temp_files,
       0::bigint AS temp_bytes, activity::bigint AS xact_commit, 0::bigint AS xact_rollback,
       0::bigint AS tup_returned, 0::bigint AS tup_fetched, 0::bigint AS tup_inserted,
       0::bigint AS tup_updated, 0::bigint AS tup_deleted, 0::bigint AS deadlocks
FROM (VALUES (1, current_database(), (` + c.current + `)::timestamptz, 1),
             (2, 'other', (` + c.other + `)::timestamptz, 1)` + c.more + `) AS v(datid, datname, stats_reset, activity)`)
		a, err := engine.Open(ctx, "postgres", engine.Params{
			Host: server.Host, Port: int(server.Port),
			User: "tuner", Database: "app", SSLMode: "disable", Password: password,
		})
		if err != nil {
			t.Fatal(err)
		}
		snap, err := a.Collect(ctx)
		if closer, ok := a.(io.Closer); ok {
			_ = closer.Close()
		}
		if err != nil {
			t.Fatal(err)
		}
		if got := snap.Windows["pg_stat_database"]; got < c.want || got > c.want+time.Minute {
			t.Errorf("%s: database window = %v, want %v", c.name, got, c.want)
		}
		if got, want := snap.OldestWindows["pg_stat_database"], oldest[c.name]; got < want || got > want+time.Minute {
			t.Errorf("%s: oldest database window = %v, want %v", c.name, got, want)
		}
	}
}

// checkLocalErrors leaves sslmode unset against this local server without TLS:
// the error must name the real cause, not TLS.
func checkLocalErrors(ctx context.Context, t *testing.T, server *pgx.ConnConfig, password string) {
	t.Helper()
	for want, p := range map[string]engine.Params{
		"password authentication failed": {Database: "app", Password: "wrong"},
		"does not exist":                 {Database: "nope", Password: password},
	} {
		p.Host, p.Port, p.User = server.Host, int(server.Port), "tuner"
		_, err := engine.Open(ctx, "postgres", p)
		if err == nil {
			t.Errorf("%s: connected", want)
			continue
		}
		headline, _, _ := strings.Cut(err.Error(), "\n")
		if !strings.Contains(headline, want) || strings.Contains(headline, "TLS") {
			t.Errorf("headline = %q, want %q", headline, want)
		}
	}
}

// checkNoInherit compares what Inspect reports for a NOINHERIT member of
// pg_monitor with what the server lets it read: PostgreSQL 15 began to require
// that a predefined role is inherited.
func checkNoInherit(ctx context.Context, t *testing.T, image string, server *pgx.ConnConfig) {
	t.Helper()
	admin, err := pgx.ConnectConfig(ctx, server.Copy())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = admin.Close(ctx) }()
	secret := rand.Text()
	for _, sql := range []string{
		"CREATE ROLE noinherit LOGIN NOINHERIT PASSWORD '" + secret + "'",
		"GRANT pg_monitor TO noinherit",
	} {
		if _, err := admin.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}

	cfg := server.Copy()
	cfg.User, cfg.Password = "noinherit", secret
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(ctx) }()
	var libraries string
	readable := conn.QueryRow(ctx, "SHOW shared_preload_libraries").Scan(&libraries) == nil
	if want := image == "postgres:13" || image == "postgres:14"; readable != want {
		t.Errorf("restricted setting readable = %v, want %v", readable, want)
	}

	a, err := engine.Open(ctx, "postgres", engine.Params{
		Host: server.Host, Port: int(server.Port),
		User: cfg.User, Database: "app", SSLMode: "disable", Password: secret,
	})
	if err != nil {
		t.Fatal(err)
	}
	if c, ok := a.(io.Closer); ok {
		defer func() { _ = c.Close() }()
	}
	info, err := a.Inspect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var missing []string
	for _, p := range info.MissingPrivileges {
		missing = append(missing, p.Name)
	}
	for _, name := range []string{"pg_read_all_stats", "pg_read_all_settings"} {
		if got := slices.Contains(missing, name); got == readable {
			t.Errorf("%s reported missing = %v, server lets the role read = %v", name, got, readable)
		}
	}
	if readable {
		return
	}

	// The advised statement must work as written. Since 16 the role attribute
	// no longer changes an existing grant.
	_, fix, found := strings.Cut(info.MissingPrivileges[0].Detail, "does not inherit this role; run ")
	if !found {
		t.Fatalf("detail = %q", info.MissingPrivileges[0].Detail)
	}
	if image != "postgres:15" {
		adminExec(ctx, t, server, "ALTER ROLE noinherit INHERIT")
		if err := conn.QueryRow(ctx, "SHOW shared_preload_libraries").Scan(&libraries); err == nil {
			t.Error("ALTER ROLE INHERIT was enough")
		}
	}
	adminExec(ctx, t, server, strings.Replace(fix, "<tuning role>", "noinherit", 1))
	if err := conn.QueryRow(ctx, "SHOW shared_preload_libraries").Scan(&libraries); err != nil {
		t.Errorf("after %q: %v", fix, err)
	}
	if info, err = a.Inspect(ctx); err != nil {
		t.Fatal(err)
	}
	for _, p := range info.MissingPrivileges {
		if strings.HasPrefix(p.Name, "pg_read_all_") {
			t.Errorf("after %q: still missing %s", fix, p.Name)
		}
	}
}

// checkInheritThroughGroup follows the advice for a role that has INHERIT and
// reaches pg_monitor through a NOINHERIT group role.
func checkInheritThroughGroup(ctx context.Context, t *testing.T, image string, server *pgx.ConnConfig) {
	t.Helper()
	if image == "postgres:13" || image == "postgres:14" {
		return // membership alone is enough there
	}
	secret := rand.Text()
	for _, sql := range []string{
		"CREATE ROLE monitorgroup NOINHERIT",
		"GRANT pg_monitor TO monitorgroup",
		"CREATE ROLE viagroup LOGIN INHERIT PASSWORD '" + secret + "'",
		"GRANT monitorgroup TO viagroup",
	} {
		adminExec(ctx, t, server, sql)
	}
	a, err := engine.Open(ctx, "postgres", engine.Params{
		Host: server.Host, Port: int(server.Port),
		User: "viagroup", Database: "app", SSLMode: "disable", Password: secret,
	})
	if err != nil {
		t.Fatal(err)
	}
	if c, ok := a.(io.Closer); ok {
		defer func() { _ = c.Close() }()
	}
	info, err := a.Inspect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var fix string
	for _, p := range info.MissingPrivileges {
		if p.Name == "pg_read_all_settings" {
			_, fix, _ = strings.Cut(p.Detail, "does not inherit this role; run ")
		}
	}
	if fix == "" {
		t.Fatalf("missing privileges = %+v", info.MissingPrivileges)
	}
	adminExec(ctx, t, server, strings.Replace(fix, "<tuning role>", "viagroup", 1))
	if info, err = a.Inspect(ctx); err != nil {
		t.Fatal(err)
	}
	for _, p := range info.MissingPrivileges {
		if strings.HasPrefix(p.Name, "pg_read_all_") {
			t.Errorf("after %q: still missing %s", fix, p.Name)
		}
	}
}

// adminExec runs one statement as the superuser.
func adminExec(ctx context.Context, t *testing.T, server *pgx.ConnConfig, sql string) {
	t.Helper()
	conn, err := pgx.ConnectConfig(ctx, server.Copy())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(ctx) }()
	if _, err := conn.Exec(ctx, sql); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

// checkCrashRecovery kills a server process. Since PostgreSQL 15 recovery
// discards the statistics without a trace in pg_stat_database or in the start
// time, so the collector must see it in the cluster-wide views.
func checkCrashRecovery(ctx context.Context, t *testing.T, image string, container *postgres.PostgresContainer, server *pgx.ConnConfig, password string) {
	t.Helper()
	if image == "postgres:13" || image == "postgres:14" {
		return
	}
	// Not "app", which has a stand-in for pg_stat_database by now.
	cfg := server.Copy()
	cfg.Database = "postgres"
	// read returns the start time, the backend of this connection and how many
	// databases have a stats_reset.
	read := func() (started time.Time, pid, stamped int, err error) {
		conn, err := pgx.ConnectConfig(ctx, cfg.Copy())
		if err != nil {
			return started, 0, 0, err
		}
		defer func() { _ = conn.Close(ctx) }()
		err = conn.QueryRow(ctx, `SELECT pg_postmaster_start_time(), pg_backend_pid(),
			(SELECT count(stats_reset) FROM pg_stat_database)`).Scan(&started, &pid, &stamped)
		return started, pid, stamped, err
	}
	before, _, _, err := read()
	if err != nil {
		t.Fatal(err)
	}

	victim, err := pgx.ConnectConfig(ctx, cfg.Copy())
	if err != nil {
		t.Fatal(err)
	}
	var pid int
	if err := victim.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&pid); err != nil {
		t.Fatal(err)
	}
	if code, _, err := container.Exec(ctx, []string{"bash", "-c", "kill -9 " + strconv.Itoa(pid)}); err != nil || code != 0 {
		t.Fatalf("kill backend: exit %d, %v", code, err)
	}
	// The postmaster then ends every other session, including this one.
	_ = victim.Close(ctx)
	time.Sleep(2 * time.Second)

	var after time.Time
	var stamped int
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(500 * time.Millisecond) {
		if after, _, stamped, err = read(); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("server did not come back: %v", err)
		}
	}
	if !after.Equal(before) || stamped != 0 {
		t.Errorf("start time %v then %v, %d databases with stats_reset", before, after, stamped)
	}

	a, err := engine.Open(ctx, "postgres", engine.Params{
		Host: server.Host, Port: int(server.Port),
		User: "tuner", Database: "postgres", SSLMode: "disable", Password: password,
	})
	if err != nil {
		t.Fatal(err)
	}
	if c, ok := a.(io.Closer); ok {
		defer func() { _ = c.Close() }()
	}
	snap, err := a.Collect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	young := func(w time.Duration) bool { return w > 0 && w < time.Minute+30*time.Second }
	if w := snap.Windows["pg_stat_database"]; !young(w) || !young(snap.Window) {
		t.Errorf("windows after crash recovery = %v and %v", w, snap.Window)
	}

	// One view reset by hand no longer shares the moment.
	adminExec(ctx, t, cfg, `SELECT pg_stat_reset_shared('wal')`)
	time.Sleep(2 * time.Second)
	if snap, err = a.Collect(ctx); err != nil {
		t.Fatal(err)
	}
	if w := snap.Windows["pg_stat_database"]; w != 0 || snap.Window != 0 {
		t.Errorf("windows after resetting one view = %v and %v", w, snap.Window)
	}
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
