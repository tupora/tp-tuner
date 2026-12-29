// SPDX-License-Identifier: FSL-1.1-ALv2

//go:build integration

package integration

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"net"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/mysql"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/tupora/tp-tuner/internal/config"
	"github.com/tupora/tp-tuner/internal/engine"
	"github.com/tupora/tp-tuner/internal/recommend"
	"github.com/tupora/tp-tuner/internal/store"
)

var mysqlImages = []string{"mysql:8.0", "mysql:8.4"}

func TestMySQL(t *testing.T) {
	for _, image := range mysqlImages {
		t.Run(image, func(t *testing.T) { testMySQLRecommend(t, image) })
	}
}

func testMySQLRecommend(t *testing.T, image string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	// A small buffer pool, so that the workload fills it.
	server := startMySQL(ctx, t, image, "--innodb-buffer-pool-size=32M")
	password, unprivileged, sysOnly := rand.Text(), rand.Text(), rand.Text()
	mysqlWorkload(ctx, t, server, []string{
		// The least privileges the package documentation asks for.
		`CREATE USER 'tuner'@'%' IDENTIFIED BY '` + password + `'`,
		`GRANT PROCESS, REPLICATION CLIENT ON *.* TO 'tuner'@'%'`,
		`GRANT SELECT ON performance_schema.* TO 'tuner'@'%'`,
		`GRANT SELECT ON sys.* TO 'tuner'@'%'`,
		`CREATE USER 'nobody'@'%' IDENTIFIED BY '` + unprivileged + `'`,
		`CREATE USER 'sysonly'@'%' IDENTIFIED BY '` + sysOnly + `'`,
		`GRANT SELECT ON sys.* TO 'sysonly'@'%'`,
	})

	// A refused SET GLOBAL changes nothing, so it must not hold advice back.
	refused(ctx, t, server, "nobody", unprivileged, `SET GLOBAL tmp_table_size = 16777216`)

	target := server.loopbackTarget(ctx, t)
	target.User, target.SSLMode = "tuner", "disable"
	out, err := runRecommend(ctx, t, target, password)
	if err != nil {
		t.Fatal(err)
	}
	report := decodeReport(t, out)
	t.Logf("%s: %d recommendations, warnings %v", report.Version, len(report.Recommendations), report.Warnings)
	for _, r := range report.Recommendations {
		t.Logf("recommendation: %s %s -> %s %s (%s)", r.Knob, r.Current, r.Recommended, r.Unit, r.ApplyMethod)
	}

	if want := strings.TrimPrefix(image, "mysql:") + "."; !strings.HasPrefix(report.Version, want) {
		t.Errorf("reported version %q, want %s*", report.Version, want)
	}
	for _, w := range report.Warnings {
		for _, unwanted := range []string{"work_mem", "missing ", "could not read", "memory budget not checked"} {
			if strings.Contains(w, unwanted) {
				t.Errorf("unexpected warning: %s", w)
			}
		}
	}

	t.Run("missing privileges are named", func(t *testing.T) {
		target.User = "nobody"
		out, err := runRecommend(ctx, t, target, unprivileged)
		if err != nil {
			t.Fatal(err)
		}
		warnings := strings.Join(decodeReport(t, out).Warnings, "\n")
		t.Logf("warnings:\n%s", warnings)
		for _, want := range []string{
			"missing PROCESS:", "missing REPLICATION CLIENT:",
			"missing SELECT on performance_schema:", "missing SELECT on sys:",
		} {
			if !strings.Contains(warnings, want) {
				t.Errorf("warnings lack %q", want)
			}
			if n := strings.Count(warnings, want); n > 1 {
				t.Errorf("%q appears %d times", want, n)
			}
		}
		// Each source a missing grant covers is named there and nowhere else.
		if strings.Contains(warnings, "could not read") {
			t.Error("a denied source is reported a second time")
		}
	})

	t.Run("the sys grant is not asked for twice", func(t *testing.T) {
		target.User = "sysonly"
		out, err := runRecommend(ctx, t, target, sysOnly)
		if err != nil {
			t.Fatal(err)
		}
		warnings := strings.Join(decodeReport(t, out).Warnings, "\n")
		t.Logf("warnings:\n%s", warnings)
		if strings.Contains(warnings, "missing SELECT on sys:") || strings.Contains(warnings, "could not read") ||
			!strings.Contains(warnings, "missing SELECT on performance_schema:") {
			t.Error("unexpected warnings for a user with SELECT on sys")
		}
	})

	// At least one recommendation must rest on what the server measured, not
	// only on the host flags.
	if !hasServerEvidence(t, report) {
		t.Fatalf("no recommendation with server statistic evidence: %s", out)
	}
	// Only the global value counts: a SET SESSION leaves it at the default.
	if _, ok := find(report, "tmp_table_size"); !ok {
		t.Errorf("no tmp_table_size recommendation: %s", out)
	}

	t.Run("from snapshots", func(t *testing.T) {
		target.User = "tuner"
		testMySQLSnapshots(ctx, t, server, target, password)
	})

	// SET GLOBAL to the default leaves the server's records of the value as a
	// SET SESSION does, but for the digest of the statement.
	t.Run("a default set globally is not raised again", func(t *testing.T) {
		execAll(ctx, t, server.root(ctx, t),
			`SET GLOBAL tmp_table_size = 8388608`, `SET GLOBAL tmp_table_size = 16777216`)
		target.User = "tuner"
		assertHeldBack(ctx, t, target, password)
		// The last of several equal statements counts, not the first.
		time.Sleep(6 * time.Second)
		execAll(ctx, t, server.root(ctx, t), `SET GLOBAL tmp_table_size = 16777216`)
		if report := assertHeldBack(ctx, t, target, password); warned(report, "SESSION) 6s ago") ||
			warned(report, "SESSION) 7s ago") {
			t.Error("dated by the first statement")
		}
	})

	// SET PERSIST back to the default, as applying a raise from 8 MB would, is
	// a change, so it is not raised again at once.
	t.Run("a persisted default is not raised again", func(t *testing.T) {
		// Without the digests, only the persisted settings can tell.
		execAll(ctx, t, server.root(ctx, t), `SET PERSIST tmp_table_size = 16777216`,
			`TRUNCATE TABLE performance_schema.events_statements_summary_by_digest`)
		target.User = "tuner"
		assertHeldBack(ctx, t, target, password)
	})
}

// assertHeldBack checks that a live read does not raise tmp_table_size and says
// that it was just set.
func assertHeldBack(ctx context.Context, t *testing.T, target config.Target, password string) recommend.Report {
	t.Helper()
	out, err := runRecommend(ctx, t, target, password)
	if err != nil {
		t.Fatal(err)
	}
	report := decodeReport(t, out)
	t.Logf("warnings: %q", report.Warnings)
	if r, ok := find(report, "tmp_table_size"); ok {
		t.Errorf("raised again: %+v", r)
	}
	if !warned(report, "tmp_table_size: set ") || warned(report, "could not read") {
		t.Errorf("warnings = %q", report.Warnings)
	}
	return report
}

// refused runs a statement that the server must turn down for lack of a
// privilege.
func refused(ctx context.Context, t *testing.T, server mysqlServer, user, password, statement string) {
	t.Helper()
	target := server.loopbackTarget(ctx, t)
	cfg := mysqldriver.NewConfig()
	cfg.User, cfg.Passwd, cfg.TLSConfig = user, password, "preferred"
	cfg.Net, cfg.Addr = "tcp", net.JoinHostPort(target.Host, strconv.Itoa(target.Port))
	connector, err := mysqldriver.NewConnector(cfg)
	if err != nil {
		t.Fatal(err)
	}
	db := sql.OpenDB(connector)
	defer func() { _ = db.Close() }()
	var denied *mysqldriver.MySQLError
	if _, err := db.ExecContext(ctx, statement); !errors.As(err, &denied) || denied.Number != 1227 {
		t.Fatalf("%s: %v, want it refused", statement, err)
	}
}

// testMySQLSnapshots collects before and after a second workload and checks
// that the recommendations rest on what happened in between.
func testMySQLSnapshots(ctx context.Context, t *testing.T, server mysqlServer, target config.Target, password string) {
	dir := t.TempDir()
	configPath, storePath := filepath.Join(dir, "config.yaml"), filepath.Join(dir, "snapshots.db")
	if err := config.Save(configPath, &config.Config{Targets: map[string]config.Target{"it": target}}); err != nil {
		t.Fatal(err)
	}
	t.Setenv(config.EnvPath, configPath)
	t.Setenv(store.EnvPath, storePath)
	t.Setenv(passwordEnv, password)
	run := func(args ...string) string {
		t.Helper()
		out, err := runCLI(ctx, args)
		if err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		return out
	}
	// Each run takes a snapshot at its start and at its end.
	collect := []string{"collect", "it", "--interval", "1s", "--duration", "1s"}
	run(collect...)
	mysqlSpill(ctx, t, server.root(ctx, t))
	run(collect...)

	report := decodeReport(t, run("recommend", "it", "--source", "snapshots",
		"--ram", "8GB", "--cpus", "4", "--storage", "ssd", "--format", "json"))
	t.Logf("warnings: %q", report.Warnings)
	// "skipped" is how an interval taken for a restart is reported.
	if warned(report, "skipped ") || warned(report, "unknown kind") {
		t.Errorf("warnings = %q", report.Warnings)
	}
	kinds := engine.MetricKinds("mysql")
	for _, r := range report.Recommendations {
		for _, e := range r.Evidence {
			if kinds[e.Metric] == engine.MetricCounter && !strings.HasPrefix(e.Window, "delta over ") {
				t.Errorf("%s: %s has window %q", r.Knob, e.Metric, e.Window)
			}
		}
	}

	out, err := runRecommend(ctx, t, target, password)
	if err != nil {
		t.Fatal(err)
	}
	const spilled = "status.Created_tmp_disk_tables"
	delta, total := evidence(t, report, spilled), evidence(t, decodeReport(t, out), spilled)
	t.Logf("%s: %v from snapshots, %v since server start", spilled, delta, total)
	if delta <= 0 || delta >= total {
		t.Errorf("%s: delta %v, live %v: want 0 < delta < live", spilled, delta, total)
	}

	s, err := store.Open(storePath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	series, err := s.Source("it").Series(ctx, time.Time{}, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if len(series.Samples) < 4 {
		t.Fatalf("%d snapshots, want at least 4", len(series.Samples))
	}
	for _, sample := range series.Samples {
		if sample.Server.ID == "" {
			t.Errorf("snapshot of %s has no server ID", sample.At)
		}
	}
}

// hasServerEvidence reports whether a recommendation cites a server statistic,
// and logs the first one.
func hasServerEvidence(t *testing.T, report recommend.Report) bool {
	t.Helper()
	prefixes := []string{
		"status.", "innodb_metrics.", "statement_digests.", "waits.", "sys.",
		"buffer_pool_hit_ratio", "redo_bytes_per_hour",
	}
	for _, r := range report.Recommendations {
		for _, e := range r.Evidence {
			for _, prefix := range prefixes {
				if strings.HasPrefix(e.Metric, prefix) {
					t.Logf("server statistic evidence: %s %s = %s (%s)", r.Knob, e.Metric, e.Value, e.Window)
					return true
				}
			}
		}
	}
	return false
}

type mysqlServer struct {
	container *mysql.MySQLContainer
	password  string // of root
}

// startMySQL starts a server with the given mysqld options.
func startMySQL(ctx context.Context, t *testing.T, image string, args ...string) mysqlServer {
	t.Helper()
	return startMySQLWith(ctx, t, image, testcontainers.WithCmdArgs(args...))
}

// startMySQLWith starts a server with more control over its container.
func startMySQLWith(ctx context.Context, t *testing.T, image string, opts ...testcontainers.ContainerCustomizer) mysqlServer {
	t.Helper()
	password := rand.Text()
	container, err := mysql.Run(ctx, image, append([]testcontainers.ContainerCustomizer{
		mysql.WithDatabase("app"),
		mysql.WithUsername("root"),
		mysql.WithPassword(password),
		// Initialising a new data directory can take more than the default minute.
		testcontainers.WithWaitStrategyAndDeadline(3*time.Minute,
			wait.ForLog("port: 3306  MySQL Community Server").WithStartupTimeout(3*time.Minute)),
	}, opts...)...)
	testcontainers.CleanupContainer(t, container)
	if err != nil {
		t.Fatal(err)
	}
	return mysqlServer{container: container, password: password}
}

// loopbackTarget reaches the server on the mapped port of this machine. It
// sets no sslmode and the user root.
func (s mysqlServer) loopbackTarget(ctx context.Context, t *testing.T) config.Target {
	t.Helper()
	dsn, err := s.container.ConnectionString(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := mysqldriver.ParseDSN(dsn)
	if err != nil {
		t.Fatal(err)
	}
	_, port, err := net.SplitHostPort(cfg.Addr)
	if err != nil {
		t.Fatal(err)
	}
	n, err := strconv.Atoi(port)
	if err != nil {
		t.Fatal(err)
	}
	return config.Target{Engine: "mysql", Host: "127.0.0.1", Port: n, User: "root", PasswordEnv: passwordEnv}
}

// connect opens a root session on the mapped port. tlsConfig is the driver's
// TLS setting.
func (s mysqlServer) connect(ctx context.Context, t *testing.T, tlsConfig string) (*sql.DB, *sql.Conn, error) {
	t.Helper()
	target := s.loopbackTarget(ctx, t)
	cfg := mysqldriver.NewConfig()
	cfg.User, cfg.Passwd, cfg.DBName = "root", s.password, "app"
	cfg.Net, cfg.Addr = "tcp", net.JoinHostPort(target.Host, strconv.Itoa(target.Port))
	cfg.TLSConfig = tlsConfig
	connector, err := mysqldriver.NewConnector(cfg)
	if err != nil {
		t.Fatal(err)
	}
	db := sql.OpenDB(connector)
	conn, err := db.Conn(ctx)
	if err != nil {
		_ = db.Close()
		return nil, nil, err
	}
	return db, conn, nil
}

// mysqlWorkload runs setup, then creates some reads, writes and temporary
// tables that spill to disk.
func mysqlWorkload(ctx context.Context, t *testing.T, server mysqlServer, setup []string) {
	t.Helper()
	db, conn, err := server.connect(ctx, t, "false")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = conn.Close()
		_ = db.Close()
	}()

	exec := func(query string) {
		if _, err := conn.ExecContext(ctx, query); err != nil {
			t.Fatalf("%s: %v", strings.SplitN(query, " IDENTIFIED ", 2)[0], err)
		}
	}
	for _, query := range setup {
		exec(query)
	}
	exec(`CREATE TABLE items (id INT AUTO_INCREMENT PRIMARY KEY, grp INT NOT NULL, body VARCHAR(255) NOT NULL)`)
	exec(`INSERT INTO items (grp, body) VALUES (1, REPEAT(MD5(RAND()), 6))`)
	// Doubling 18 times gives 262144 rows, more than the buffer pool holds.
	for range 18 {
		exec(`INSERT INTO items (grp, body) SELECT FLOOR(RAND() * 1000), REPEAT(MD5(RAND()), 6) FROM items`)
	}
	exec(`UPDATE items SET body = REVERSE(body) WHERE id % 2 = 0`)
	exec(`DELETE FROM items WHERE id % 10 = 0`)
	// A value set while starting up is not told apart from the start. The SET
	// SESSION below must count as a later change, which the temporary table
	// rule has to see past.
	waitUptimeAtLeast(ctx, t, conn, 15)
	mysqlSpill(ctx, t, conn)
}

// mysqlSpill makes conn's session write temporary tables to disk. It needs
// the items table.
func mysqlSpill(ctx context.Context, t *testing.T, conn *sql.Conn) {
	t.Helper()
	// The MEMORY engine spills at exactly the size limit, unlike TempTable.
	execAll(ctx, t, conn,
		`SET SESSION internal_tmp_mem_storage_engine = MEMORY`,
		`SET SESSION tmp_table_size = 1024`,
		`SET SESSION max_heap_table_size = 16384`)
	for range 120 {
		execAll(ctx, t, conn,
			`SELECT grp, body, COUNT(*) FROM app.items WHERE id < 3000 GROUP BY grp, body ORDER BY COUNT(*), body`)
	}
	// Prove that the queries did spill.
	var name string
	var spilled int
	if err := conn.QueryRowContext(ctx, `SHOW SESSION STATUS LIKE 'Created_tmp_disk_tables'`).Scan(&name, &spilled); err != nil {
		t.Fatal(err)
	}
	t.Logf("workload: %s = %d", name, spilled)
	if spilled == 0 {
		t.Fatal("the workload did not spill a temporary table to disk")
	}
}
