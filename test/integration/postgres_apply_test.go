// SPDX-License-Identifier: FSL-1.1-ALv2

//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/tupora/tp-tuner/internal/change"
	"github.com/tupora/tp-tuner/internal/config"
	"github.com/tupora/tp-tuner/internal/engine"
	"github.com/tupora/tp-tuner/internal/recommend"
)

var postgresKnobs = []string{
	"shared_buffers", "effective_cache_size", "work_mem", "maintenance_work_mem", "max_connections", "max_wal_size",
	"checkpoint_completion_target", "random_page_cost", "effective_io_concurrency", "autovacuum_max_workers",
	"autovacuum_vacuum_scale_factor", "autovacuum_analyze_scale_factor", "autovacuum_vacuum_cost_limit",
	"max_worker_processes", "max_parallel_workers", "max_parallel_workers_per_gather",
	"max_parallel_maintenance_workers", "fsync", "synchronous_commit", "full_page_writes",
}

// pgAdmin is an independent superuser session, one per query so that it
// outlives restarts.
type pgAdmin struct {
	ctx    context.Context
	config *pgx.ConnConfig
}

func (p pgAdmin) connect(t *testing.T) *pgx.Conn {
	t.Helper()
	deadline := time.Now().Add(time.Minute)
	for {
		conn, err := pgx.ConnectConfig(p.ctx, p.config.Copy())
		if err == nil {
			return conn
		}
		if time.Now().After(deadline) {
			t.Fatal(err)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

func (p pgAdmin) exec(t *testing.T, queries ...string) {
	t.Helper()
	conn := p.connect(t)
	defer func() { _ = conn.Close(p.ctx) }()
	for _, q := range queries {
		if _, err := conn.Exec(p.ctx, q); err != nil {
			t.Fatalf("%s: %v", strings.SplitN(q, "PASSWORD", 2)[0], err)
		}
	}
}

func (p pgAdmin) text(t *testing.T, query string, args ...any) string {
	t.Helper()
	conn := p.connect(t)
	defer func() { _ = conn.Close(p.ctx) }()
	var v *string
	if err := conn.QueryRow(p.ctx, query, args...).Scan(&v); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	if v == nil {
		return ""
	}
	return *v
}

func (p pgAdmin) value(t *testing.T, knob string) string {
	t.Helper()
	return p.text(t, `SELECT setting FROM pg_settings WHERE name = $1`, knob)
}

// stored is the entries of postgresql.auto.conf, in name order.
func (p pgAdmin) stored(t *testing.T) string {
	t.Helper()
	return p.text(t, `SELECT string_agg(line, '; ' ORDER BY line)
		FROM regexp_split_to_table(pg_read_file('postgresql.auto.conf'), E'\n') AS line
		WHERE line <> '' AND line NOT LIKE '#%'`)
}

// state is every catalog setting and every stored one.
func (p pgAdmin) state(t *testing.T) string {
	t.Helper()
	return p.text(t, `SELECT string_agg(name || '=' || setting, ' ' ORDER BY name)
		FROM pg_settings WHERE name = ANY($1)`, postgresKnobs) + " stored: " + p.stored(t)
}

func TestApplyPostgres(t *testing.T) {
	for _, image := range []string{"postgres:13", "postgres:15", "postgres:17", "postgres:18"} {
		t.Run(image, func(t *testing.T) { testApplyPostgres(t, image) })
	}
}

// testRollbackUnloaded checks what rollback does while configuration files are
// newer than the last reload. original is the state before any apply.
func testRollbackUnloaded(t *testing.T, ctx context.Context, container *postgres.PostgresContainer,
	admin pgAdmin, tp *applier, original string,
) {
	// The last edit counts as unloaded until a reload in a later second.
	admin.exec(t, `SELECT pg_sleep(1.5)`, `SELECT pg_reload_conf()`)
	time.Sleep(time.Second)
	record, _ := tp.yes(t)
	applied := admin.state(t)
	time.Sleep(2 * time.Second)
	code, _, err := container.Exec(ctx, []string{"sh", "-c", `echo "log_temp_files = 4321" >> "$PGDATA/postgresql.conf"`})
	if err != nil || code != 0 {
		t.Fatal(code, err)
	}
	out, err := tp.run(t, "rollback", record.ID)
	if err == nil || !strings.Contains(err.Error(), "nothing was changed on the server") ||
		!strings.Contains(err.Error(), "postgresql.conf") || !strings.Contains(err.Error(), "pg_reload_conf()") {
		t.Errorf("rollback with an unloaded edit: %v\n%s", err, out)
	}
	same(t, "after the refused rollback", admin.state(t), applied)
	same(t, "edit after the refused rollback", admin.value(t, "log_temp_files"), "-1")
	admin.exec(t, `SELECT pg_sleep(1.5)`, `SELECT pg_reload_conf()`)
	time.Sleep(time.Second)
	tp.rollback(t, record.ID)
	same(t, "rollback after the reload", admin.state(t), original)
	same(t, "edit after the reload", admin.value(t, "log_temp_files"), "4321")

	// An apply whose reload failed: ALTER SYSTEM done, the running value old
	// and the change still marked as started.
	var half change.Entry
	for _, c := range record.Changes {
		if c.PreviousPersisted == nil {
			half = c
		}
	}
	if half.Knob == "" {
		t.Fatalf("no change without an earlier entry: %+v", record.Changes)
	}
	half.Status = change.StatusStarted
	record.Changes = []change.Entry{half}
	data, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tp.dir, record.ID+".json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	// Another's entry, written with a unit and already loaded, is no reason to
	// refuse.
	admin.exec(t, `ALTER SYSTEM SET temp_buffers = '64MB'`, `SELECT pg_sleep(1.5)`, `SELECT pg_reload_conf()`)
	time.Sleep(2 * time.Second)
	expected := admin.state(t)
	admin.exec(t, `ALTER SYSTEM SET `+half.Knob+` = '`+half.New+`'`)
	same(t, "running value before the reload", admin.value(t, half.Knob), half.PreviousLive)
	tp.rollback(t, record.ID)
	same(t, "after the rollback of a failed reload", admin.state(t), expected)

	testRollbackForeignWaiting(t, admin, tp, original)
}

// testRollbackForeignWaiting checks that a rollback does not load the changes
// others left waiting in postgresql.auto.conf. temp_buffers = '64MB' is loaded.
func testRollbackForeignWaiting(t *testing.T, admin pgAdmin, tp *applier, original string) {
	time.Sleep(2 * time.Second)
	record, _ := tp.yes(t)
	time.Sleep(2 * time.Second)
	secret := testPassword()
	admin.exec(t,
		`ALTER SYSTEM SET log_min_duration_statement = '7s'`,
		`ALTER SYSTEM SET primary_conninfo = 'host=elsewhere password=`+secret+`'`,
		`ALTER SYSTEM RESET temp_buffers`)
	stored := admin.stored(t)
	unchanged := func(when string) {
		for _, c := range record.Changes {
			same(t, c.Knob+" "+when, admin.value(t, c.Knob), c.New)
		}
		same(t, "log_min_duration_statement "+when, admin.value(t, "log_min_duration_statement"), "1234")
		same(t, "temp_buffers "+when, admin.value(t, "temp_buffers"), "8192")
		same(t, "stored "+when, admin.stored(t), stored)
	}

	out, err := tp.run(t, "rollback", record.ID)
	if err == nil || !strings.Contains(err.Error(), "nothing was changed on the server") {
		t.Fatalf("rollback with waiting changes of others: %v\n%s", err, out)
	}
	for _, name := range []string{"log_min_duration_statement", "primary_conninfo", "temp_buffers"} {
		if !strings.Contains(err.Error(), name) {
			t.Errorf("%s is not named: %v", name, err)
		}
	}
	if strings.Contains(out+err.Error(), secret) || strings.Contains(out+err.Error(), "elsewhere") {
		t.Error("the refusal holds a stored value")
	}
	unchanged("after the refused rollback")

	admin.exec(t, `SELECT pg_sleep(1.5)`, `SELECT pg_reload_conf()`)
	time.Sleep(time.Second)
	tp.rollback(t, record.ID)
	same(t, "the waiting change after the rollback", admin.value(t, "log_min_duration_statement"), "7000")
	for _, name := range []string{"log_min_duration_statement = '7s'", "primary_conninfo"} {
		if !strings.Contains(admin.stored(t), name) {
			t.Errorf("the entry %s did not survive", name)
		}
	}

	admin.exec(t, `ALTER SYSTEM RESET log_min_duration_statement`, `ALTER SYSTEM RESET primary_conninfo`,
		`SELECT pg_sleep(1.5)`, `SELECT pg_reload_conf()`)
	time.Sleep(time.Second)
	same(t, "after the rollback beside others' changes", admin.state(t), original)
}

func testApplyPostgres(t *testing.T, image string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	major, err := strconv.Atoi(strings.TrimPrefix(image, "postgres:"))
	if err != nil {
		t.Fatal(err)
	}

	rootPassword, password, halfPassword := testPassword(), testPassword(), testPassword()
	container, err := postgres.Run(ctx, image, postgres.WithDatabase("app"), postgres.WithUsername("admin"),
		postgres.WithPassword(rootPassword), postgres.BasicWaitStrategies())
	testcontainers.CleanupContainer(t, container)
	if err != nil {
		t.Fatal(err)
	}
	// The mapped port changes at a restart, which the relay hides.
	mapped := func() *pgx.ConnConfig {
		dsn, err := container.ConnectionString(ctx, "sslmode=disable")
		if err != nil {
			t.Fatal(err)
		}
		cfg, err := pgx.ParseConfig(dsn)
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	first := mapped()
	port, local := newRelay(t, int(first.Port))
	cfg := first.Copy()
	cfg.Host, cfg.Port, cfg.Fallbacks = "127.0.0.1", uint16(local), nil
	admin := pgAdmin{ctx, cfg}
	restartServer := func() {
		if err := container.Stop(ctx, nil); err != nil {
			t.Fatal(err)
		}
		if err := container.Start(ctx); err != nil {
			t.Fatal(err)
		}
		port.to.Store(int64(mapped().Port))
		admin.exec(t, `SELECT 1`)
	}

	admin.exec(t,
		`CREATE ROLE half LOGIN PASSWORD '`+halfPassword+`'`,
		`GRANT pg_monitor TO half`,
		`CREATE ROLE tuner LOGIN PASSWORD '`+password+`'`,
		`GRANT pg_monitor TO tuner`)
	role := "tuner"
	if major >= 15 {
		// The documented least privileges, and nothing more.
		admin.exec(t,
			`GRANT ALTER SYSTEM ON PARAMETER `+strings.Join(postgresKnobs, ", ")+` TO tuner`,
			`GRANT EXECUTE ON FUNCTION pg_reload_conf() TO tuner`,
			`GRANT SELECT ON pg_file_settings TO tuner`,
			`GRANT EXECUTE ON FUNCTION pg_show_all_file_settings() TO tuner`,
			`GRANT EXECUTE ON FUNCTION pg_stat_file(text, boolean) TO tuner`)
	} else {
		// Before 15 ALTER SYSTEM takes a superuser.
		admin.exec(t, `ALTER ROLE tuner SUPERUSER`)
	}
	target := config.Target{
		Engine: "postgres", Host: "127.0.0.1", Port: local, User: role, Database: "app",
		SSLMode: "disable", PasswordEnv: passwordEnv,
	}
	tp := newApplier(ctx, t, target, password)
	propose(t, func(c engine.Config) []recommend.Recommendation {
		return []recommend.Recommendation{
			proposal("synchronous_commit", c.Settings["synchronous_commit"].Value, "off", ""),
		}
	})

	// A stored entry from before, equal to the default.
	// File times are compared by the second, so the reload comes a second later.
	admin.exec(t, `ALTER SYSTEM SET random_page_cost = '4'`, `SELECT pg_sleep(1.5)`, `SELECT pg_reload_conf()`)
	time.Sleep(2 * time.Second)
	before := admin.state(t)
	loaded := admin.text(t, `SELECT pg_conf_load_time()::text`)

	tp.skipsLowConfidence(t)
	same(t, "after apply without --allow-low-confidence", admin.state(t), before)

	out := tp.dryRun(t, "--allow-durability-tradeoffs")
	same(t, "after the dry run", admin.state(t), before)
	same(t, "load time after the dry run", admin.text(t, `SELECT pg_conf_load_time()::text`), loaded)
	if !strings.Contains(out, `ALTER SYSTEM SET "random_page_cost" TO '2'`) || strings.Contains(out, "change nothing") {
		t.Errorf("dry run:\n%s", out)
	}

	// Without the flag the durability knob stays.
	record, out := tp.yes(t)
	if !strings.Contains(out, "trades durability") {
		t.Errorf("durability knob not reported:\n%s", out)
	}
	same(t, "durability knob without the flag", admin.value(t, "synchronous_commit"), "on")
	for _, c := range record.Changes {
		same(t, c.Knob+" applied", admin.value(t, c.Knob), c.New)
		if !strings.Contains(admin.stored(t), c.Knob+" = '"+c.New+"'") {
			t.Errorf("%s is not stored: %s", c.Knob, admin.stored(t))
		}
		switch p := c.PreviousPersisted; {
		case c.Knob == "random_page_cost" && (p == nil || *p != "4"):
			t.Errorf("previous entry of %s = %v", c.Knob, p)
		case c.Knob != "random_page_cost" && p != nil:
			t.Errorf("%s had no entry: %q", c.Knob, *p)
		}
	}
	entry(t, record, "random_page_cost")
	tp.rollback(t, record.ID)
	// Only the earlier entry remains, and every value is the original one.
	same(t, "after rollback", admin.state(t), before)

	// The change survives a restart, and so does the rollback.
	record, _ = tp.yes(t, "--allow-durability-tradeoffs")
	same(t, "durability knob", admin.value(t, "synchronous_commit"), "off")
	restartServer()
	for _, c := range record.Changes {
		same(t, c.Knob+" after a restart", admin.value(t, c.Knob), c.New)
	}
	// The server process is another one, so the record stays open, and a
	// second run finds everything as before.
	for run := range 2 {
		out, err := tp.run(t, "rollback", record.ID)
		if err != nil || !strings.Contains(out, "stays open") {
			t.Fatalf("rollback %d after a restart: %v\n%s", run, err, out)
		}
		same(t, "after rollback", admin.state(t), before)
	}
	left, err := change.Load(tp.dir, record.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range left.Changes {
		if c.Status != change.StatusApplied {
			t.Errorf("%s is %s after a rollback on a restarted server", c.Knob, c.Status)
		}
	}
	restartServer()
	same(t, "after rollback and a restart", admin.state(t), before)

	// An edit that was never loaded would be activated by the reload.
	time.Sleep(2 * time.Second)
	code, _, err := container.Exec(ctx, []string{"sh", "-c", `echo "log_min_duration_statement = 1234" >> "$PGDATA/postgresql.conf"`})
	if err != nil || code != 0 {
		t.Fatal(code, err)
	}
	files := tp.files(t)
	out, err = tp.apply(t, "--yes")
	if err == nil || !strings.Contains(err.Error(), "changed or missing since the last reload") ||
		!strings.Contains(err.Error(), "postgresql.conf") {
		t.Errorf("apply with an unloaded edit: %v\n%s", err, out)
	}
	if out = tp.dryRun(t); !strings.Contains(out, "change nothing") {
		t.Errorf("dry run with an unloaded edit:\n%s", out)
	}
	same(t, "after the refused apply", admin.state(t), before)
	same(t, "unloaded edit", admin.value(t, "log_min_duration_statement"), "-1")
	same(t, "files", tp.files(t), files)
	admin.exec(t, `SELECT pg_reload_conf()`)

	testRollbackUnloaded(t, ctx, container, admin, tp, before)

	// A role without the grants is told what it lacks.
	tp.target.User, tp.password = "half", halfPassword
	want := "pg_reload_conf"
	if major < 15 {
		want = "only a superuser"
	}
	out, err = tp.apply(t, "--yes")
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("apply without the grants: %v\n%s", err, out)
	}
	same(t, "after the refused apply", admin.state(t), before)
	if r, err := change.Load(tp.dir, record.ID); err != nil || r.Engine != "postgres" {
		t.Errorf("record: %v, %v", r, err)
	}

	// A server without a postgresql.auto.conf has no unloaded edit in it.
	tp.target.User, tp.password = role, password
	admin.exec(t, `ALTER SYSTEM RESET ALL`, `SELECT pg_sleep(1.5)`, `SELECT pg_reload_conf()`)
	code, _, err = container.Exec(ctx, []string{"sh", "-c", `rm "$PGDATA/postgresql.auto.conf"`})
	if err != nil || code != 0 {
		t.Fatal(code, err)
	}
	if out = tp.dryRun(t); !strings.Contains(out, "Would apply now") {
		t.Errorf("dry run without postgresql.auto.conf:\n%s", out)
	}
}
