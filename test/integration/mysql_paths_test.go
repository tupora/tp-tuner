// SPDX-License-Identifier: FSL-1.1-ALv2

//go:build integration

package integration

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"
	"github.com/moby/moby/api/types/container"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/network"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/tupora/tp-tuner/internal/config"
	"github.com/tupora/tp-tuner/internal/recommend"
	"github.com/tupora/tp-tuner/internal/store"
)

// The tests in this file run in parallel, so they cannot use t.Setenv. They
// run after every sequential test has finished, and share this lock.
var cliEnv sync.Mutex

// runOn runs a tp-tuner command against target, named "it".
func runOn(ctx context.Context, t *testing.T, target config.Target, password string, args ...string) (string, error) {
	t.Helper()
	return runWithStore(ctx, t, target, password, filepath.Join(t.TempDir(), "snapshots.db"), args...)
}

// runWithStore is runOn with the given snapshot store.
func runWithStore(ctx context.Context, t *testing.T, target config.Target, password, storePath string, args ...string) (string, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := config.Save(path, &config.Config{Targets: map[string]config.Target{"it": target}}); err != nil {
		t.Fatal(err)
	}
	cliEnv.Lock()
	defer cliEnv.Unlock()
	for name, value := range map[string]string{config.EnvPath: path, store.EnvPath: storePath, passwordEnv: password} {
		if err := os.Setenv(name, value); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = os.Unsetenv(name) }()
	}
	return runCLI(ctx, args)
}

// recommendFor runs recommend for a host of the given size and returns the
// report.
func recommendFor(ctx context.Context, t *testing.T, target config.Target, password, ram string, cpus int) recommend.Report {
	t.Helper()
	out, err := runOn(ctx, t, target, password,
		"recommend", "it", "--ram", ram, "--cpus", strconv.Itoa(cpus), "--storage", "ssd", "--format", "json")
	if err != nil {
		t.Fatalf("recommend: %v\n%s", err, out)
	}
	report := decodeReport(t, out)
	t.Logf("%s, warnings %q", report.Version, report.Warnings)
	for _, r := range report.Recommendations {
		t.Logf("recommendation: %s %s -> %s %s (%s)", r.Knob, r.Current, r.Recommended, r.Unit, r.Confidence)
	}
	return report
}

func inspect(ctx context.Context, t *testing.T, target config.Target, password string) string {
	t.Helper()
	out, err := runOn(ctx, t, target, password, "inspect", "it")
	if err != nil {
		t.Fatalf("inspect: %v\n%s", err, out)
	}
	t.Logf("inspect:\n%s", out)
	return out
}

func find(report recommend.Report, knob string) (recommend.Recommendation, bool) {
	for _, r := range report.Recommendations {
		if r.Knob == knob {
			return r, true
		}
	}
	return recommend.Recommendation{}, false
}

func warned(report recommend.Report, text string) bool {
	return strings.Contains(strings.Join(report.Warnings, "\n"), text)
}

func hasEvidence(r recommend.Recommendation, metric string) bool {
	for _, e := range r.Evidence {
		if strings.HasPrefix(e.Metric, metric) {
			return true
		}
	}
	return false
}

// root opens a root session that lasts for the test.
func (s mysqlServer) root(ctx context.Context, t *testing.T) *sql.Conn {
	t.Helper()
	db, conn, err := s.connect(ctx, t, "preferred")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = conn.Close()
		_ = db.Close()
	})
	return conn
}

func execAll(ctx context.Context, t *testing.T, conn *sql.Conn, queries ...string) {
	t.Helper()
	for _, query := range queries {
		if _, err := conn.ExecContext(ctx, query); err != nil {
			t.Fatalf("%s: %v", strings.SplitN(query, "PASSWORD", 2)[0], err)
		}
	}
}

func queryString(ctx context.Context, t *testing.T, conn *sql.Conn, query string) string {
	t.Helper()
	var v sql.NullString
	if err := conn.QueryRowContext(ctx, query).Scan(&v); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return v.String
}

// eventually waits until query returns want.
func eventually(ctx context.Context, t *testing.T, conn *sql.Conn, query, want string) {
	t.Helper()
	deadline := time.Now().Add(time.Minute)
	for {
		var got sql.NullString
		err := conn.QueryRowContext(ctx, query).Scan(&got)
		if err == nil && got.String == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s = %q (%v), want %q", query, got.String, err, want)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// waitUptime waits until the server has run for the minute the redo log rule
// asks for.
func waitUptime(ctx context.Context, t *testing.T, conn *sql.Conn) {
	t.Helper()
	waitUptimeAtLeast(ctx, t, conn, 61)
}

func waitUptimeAtLeast(ctx context.Context, t *testing.T, conn *sql.Conn, seconds int) {
	t.Helper()
	var name string
	var uptime int
	if err := conn.QueryRowContext(ctx, `SHOW GLOBAL STATUS LIKE 'Uptime'`).Scan(&name, &uptime); err != nil {
		t.Fatal(err)
	}
	if uptime < seconds {
		time.Sleep(time.Duration(seconds-uptime) * time.Second)
	}
}

// writes fills a table with 2^doublings rows of 200 bytes.
func writes(ctx context.Context, t *testing.T, conn *sql.Conn, doublings int) {
	t.Helper()
	execAll(ctx, t, conn,
		`CREATE TABLE app.rows_written (id INT AUTO_INCREMENT PRIMARY KEY, body VARCHAR(255) NOT NULL)`,
		`INSERT INTO app.rows_written (body) VALUES (REPEAT('x', 200))`)
	for range doublings {
		execAll(ctx, t, conn, `INSERT INTO app.rows_written (body) SELECT body FROM app.rows_written`)
	}
}

// churn opens rounds of concurrent sessions and closes them, so that the
// server has to create threads again.
func churn(ctx context.Context, t *testing.T, server mysqlServer, rounds, sessions int) {
	t.Helper()
	observer := server.root(ctx, t)
	before := queryString(ctx, t, observer,
		`SELECT COUNT(*) FROM performance_schema.threads WHERE TYPE = 'FOREGROUND' AND PROCESSLIST_USER = 'root'`)
	for range rounds {
		db, first, err := server.connect(ctx, t, "preferred")
		if err != nil {
			t.Fatal(err)
		}
		// Closed sessions are not kept, so that each round connects anew.
		db.SetMaxIdleConns(0)
		conns := []*sql.Conn{first}
		for len(conns) < sessions {
			conn, err := db.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			conns = append(conns, conn)
		}
		for _, conn := range conns {
			_ = conn.Close()
		}
		_ = db.Close()
		eventually(ctx, t, observer,
			`SELECT COUNT(*) FROM performance_schema.threads WHERE TYPE = 'FOREGROUND' AND PROCESSLIST_USER = 'root'`, before)
	}
}

// Each connection and redo log rule must fire on what a real server reports.
func TestMySQLRulesFire(t *testing.T) {
	t.Parallel()
	for _, image := range mysqlImages {
		t.Run(image, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
			defer cancel()
			server := startMySQL(ctx, t, image, "--max-connections=20", "--table-open-cache=100",
				"--table-open-cache-instances=1", "--innodb-redo-log-capacity=8388608")
			conn := server.root(ctx, t)

			churn(ctx, t, server, 8, 17)
			for i := range 300 {
				execAll(ctx, t, conn, fmt.Sprintf("CREATE TABLE app.t%d (id INT PRIMARY KEY)", i))
			}
			for range 3 {
				for i := range 300 {
					execAll(ctx, t, conn, fmt.Sprintf("DO (SELECT COUNT(*) FROM app.t%d)", i))
				}
			}
			writes(ctx, t, conn, 17)
			waitUptime(ctx, t, conn)

			target := server.loopbackTarget(ctx, t)
			report := recommendFor(ctx, t, target, server.password, "8GB", 4)
			for knob, metric := range map[string]string{
				"max_connections":          "status.Max_used_connections",
				"thread_cache_size":        "status.Threads_created",
				"table_open_cache":         "status.Table_open_cache_overflows",
				"innodb_redo_log_capacity": "status.Innodb_os_log_written",
			} {
				r, ok := find(report, knob)
				if !ok || !hasEvidence(r, metric) {
					t.Errorf("%s: recommended %t with %s evidence: %+v", knob, ok, metric, r)
				}
			}
			redo, _ := find(report, "innodb_redo_log_capacity")
			if !hasEvidence(redo, "redo_checkpoint_age") {
				t.Errorf("no checkpoint age from the status variables: %+v", redo.Evidence)
			}
			if notes := strings.Join(redo.Notes, "\n"); redo.Risk != recommend.RiskCaution ||
				!strings.Contains(notes, "this step puts the redo log at 16 MB on disk, about 8 MB more than now; "+
					"tp-tuner cannot see free disk space: before applying, check that the volume holding the redo log "+
					"has clearly more than 8 MB free, because data, undo and binary logs can also grow there while "+
					"the log is resized; without that room MySQL can crash and may not start again") {
				t.Errorf("redo log disk space: risk %s, notes %q", redo.Risk, redo.Notes)
			}

			// Applied while running, the old counters must not raise them again.
			execAll(ctx, t, conn, `SET GLOBAL thread_cache_size = 16`, `SET GLOBAL table_open_cache = 200`)
			for i := range 300 {
				execAll(ctx, t, conn, fmt.Sprintf("DO (SELECT COUNT(*) FROM app.t%d)", i))
			}
			report = recommendFor(ctx, t, target, server.password, "8GB", 4)
			for _, knob := range []string{"thread_cache_size", "table_open_cache"} {
				if r, got := find(report, knob); got || !warned(report, knob+": set ") {
					t.Errorf("%s after applying: %+v, warnings %q", knob, r, report.Warnings)
				}
			}
		})
	}
}

// A server that switched a feature off keeps it off.
func TestMySQLZeroValueWithheld(t *testing.T) {
	t.Parallel()
	const knob = "thread_cache_size"
	for _, image := range mysqlImages {
		for _, zero := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/zero=%t", image, zero), func(t *testing.T) {
				t.Parallel()
				ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
				defer cancel()
				var args []string
				if zero {
					args = append(args, "--thread-cache-size=0")
				}
				server := startMySQL(ctx, t, image, args...)
				value := queryString(ctx, t, server.root(ctx, t), `SELECT @@global.thread_cache_size`)
				t.Logf("server: thread_cache_size = %s", value)
				if (value == "0") != zero {
					t.Fatalf("thread_cache_size = %s on the server", value)
				}
				churn(ctx, t, server, 6, 20)

				report := recommendFor(ctx, t, server.loopbackTarget(ctx, t), server.password, "8GB", 4)
				_, recommended := find(report, knob)
				withheld := false
				for _, w := range report.Warnings {
					if strings.HasPrefix(w, knob+": ") && strings.Contains(w, "withheld because the setting is currently 0") {
						withheld = true
					}
				}
				if recommended == zero || withheld != zero {
					t.Fatalf("recommended = %t, withheld warning = %t: %q", recommended, withheld, report.Warnings)
				}
			})
		}
	}
}

// Temporary tables spill at tmp_table_size with the TempTable engine, and at
// the smaller of two limits with the MEMORY engine. Right after the change is
// applied the counters still show the old value, so nothing more is raised.
func TestMySQLTmpTables(t *testing.T) {
	t.Parallel()
	for _, image := range mysqlImages {
		for _, c := range []struct{ engine, tmp, heap, knob, other string }{
			// Equal limits: a rule blind to the engine would raise both.
			{"TempTable", "1048576", "1048576", "tmp_table_size", "max_heap_table_size"},
			// The smaller limit governs.
			{"MEMORY", "33554432", "1048576", "max_heap_table_size", "tmp_table_size"},
		} {
			t.Run(image+"/"+c.engine, func(t *testing.T) {
				t.Parallel()
				ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
				defer cancel()
				server := startMySQL(ctx, t, image, "--internal-tmp-mem-storage-engine="+c.engine,
					"--tmp-table-size="+c.tmp, "--max-heap-table-size="+c.heap)
				conn := server.root(ctx, t)
				writes(ctx, t, conn, 14)
				spill := func() {
					for range 120 {
						execAll(ctx, t, conn,
							`DO (SELECT COUNT(*) FROM (SELECT CONCAT(id, body) b FROM app.rows_written GROUP BY b) x)`)
					}
				}
				spill()

				target := server.loopbackTarget(ctx, t)
				report := recommendFor(ctx, t, target, server.password, "8GB", 4)
				r, ok := find(report, c.knob)
				if !ok || r.Recommended != "2" || !hasEvidence(r, "status.Created_tmp_disk_tables") {
					t.Fatalf("%s: %t %+v", c.knob, ok, r)
				}
				if _, got := find(report, c.other); got {
					t.Errorf("%s recommended with %s", c.other, c.engine)
				}

				// A value set while starting up is not told apart from the start.
				waitUptimeAtLeast(ctx, t, conn, 15)
				execAll(ctx, t, conn, "SET GLOBAL "+c.knob+" = 2097152")
				report = recommendFor(ctx, t, target, server.password, "8GB", 4)
				for _, knob := range []string{"tmp_table_size", "max_heap_table_size"} {
					if r, got := find(report, knob); got {
						t.Errorf("raised again after it was applied: %+v", r)
					}
				}
				if !warned(report, c.knob+": set (GLOBAL or SESSION)") {
					t.Errorf("no warning about the change: %q", report.Warnings)
				}

				// So does the default, which only the statement's digest gives
				// away.
				execAll(ctx, t, conn, "SET GLOBAL "+c.knob+" = 16777216")
				report = recommendFor(ctx, t, target, server.password, "8GB", 4)
				if r, got := find(report, c.knob); got || !warned(report, c.knob+": set (GLOBAL or SESSION)") {
					t.Errorf("default set globally: %+v, warnings %q", r, report.Warnings)
				}
			})
		}
	}
}

// The recommended buffer pool size must be one the server keeps, both when set
// and after a restart.
func TestMySQLBufferPoolKept(t *testing.T) {
	t.Parallel()
	for _, image := range mysqlImages {
		// One server grows its pool, past what the 2x cap alone would allow 8.0
		// to keep, and one shrinks it.
		for _, c := range []struct{ start, ram string }{{"640M", "4GB"}, {"2048M", "2GB"}} {
			t.Run(image+"/from "+c.start, func(t *testing.T) {
				t.Parallel()
				ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
				defer cancel()
				server := startMySQL(ctx, t, image, "--innodb-buffer-pool-size="+c.start)
				if c.start == "640M" {
					// A pool with many free pages is not raised: put 512 MB in it.
					fill := server.root(ctx, t)
					execAll(ctx, t, fill, `CREATE TABLE app.blobs (id INT AUTO_INCREMENT PRIMARY KEY, body LONGBLOB)`,
						`INSERT INTO app.blobs (body) VALUES (REPEAT('x', 1048576))`)
					for range 9 {
						execAll(ctx, t, fill, `INSERT INTO app.blobs (body) SELECT body FROM app.blobs`)
					}
				}
				// MySQL 8.4 picks the number of instances from the host's CPUs, which
				// its settings show and nproc in the container need not. The tool is
				// given a count of its own on purpose.
				const cpus = 2

				report := recommendFor(ctx, t, server.loopbackTarget(ctx, t), server.password, c.ram, cpus)
				pool, ok := find(report, "innodb_buffer_pool_size")
				if !ok || pool.Unit != "MB" {
					t.Fatalf("no buffer pool recommendation: %+v", report)
				}
				mb, err := strconv.ParseInt(pool.Recommended, 10, 64)
				if err != nil {
					t.Fatal(err)
				}
				want := strconv.FormatInt(mb<<20, 10)

				conn := server.root(ctx, t)
				if got := setPool(ctx, t, conn, "SET GLOBAL innodb_buffer_pool_size = "+want); got != want {
					t.Errorf("set %s, the server has %s", want, got)
				}

				restarted := startMySQL(ctx, t, image, "--innodb-buffer-pool-size="+want)
				booted := restarted.root(ctx, t)
				got := queryString(ctx, t, booted, `SELECT @@global.innodb_buffer_pool_size`)
				t.Logf("%s, tool told %d CPUs: recommended %d MB, started with %s bytes, %s instances", image, cpus, mb, got,
					queryString(ctx, t, booted, `SELECT @@global.innodb_buffer_pool_instances`))
				if got != want {
					t.Errorf("started with %s, the server has %s", want, got)
				}
			})
		}
	}
}

// fillPool puts 2^doublings MB of data in the buffer pool, so that the rule
// does not take the data to fit already.
func fillPool(ctx context.Context, t *testing.T, conn *sql.Conn, doublings int) {
	t.Helper()
	execAll(ctx, t, conn, `CREATE TABLE app.blobs (id INT AUTO_INCREMENT PRIMARY KEY, body LONGBLOB)`,
		`INSERT INTO app.blobs (body) VALUES (REPEAT('x', 1048576))`)
	for range doublings {
		execAll(ctx, t, conn, `INSERT INTO app.blobs (body) SELECT body FROM app.blobs`)
	}
}

// poolAfterStart is the buffer pool size a new server really gets, in MB.
func poolAfterStart(ctx context.Context, t *testing.T, image string, mb int, args ...string) string {
	t.Helper()
	server := startMySQL(ctx, t, image, append(args, fmt.Sprintf("--innodb-buffer-pool-size=%dM", mb))...)
	got := queryString(ctx, t, server.root(ctx, t), `SELECT CAST(@@global.innodb_buffer_pool_size / 1048576 AS UNSIGNED)`)
	t.Logf("%s %v started with %d MB: %s MB", image, args, mb, got)
	return got
}

const poolSizeQuery = `SELECT CAST(@@global.innodb_buffer_pool_size / 1048576 AS UNSIGNED)`

// restart stops and starts the same server, which keeps what was persisted.
func restart(ctx context.Context, t *testing.T, server mysqlServer) *sql.Conn {
	t.Helper()
	if err := server.container.Stop(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if err := server.container.Start(ctx); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Minute)
	for {
		db, conn, err := server.connect(ctx, t, "preferred")
		if err == nil {
			t.Cleanup(func() {
				_ = conn.Close()
				_ = db.Close()
			})
			return conn
		}
		if time.Now().After(deadline) {
			t.Fatal(err)
		}
		time.Sleep(time.Second)
	}
}

// setPool runs a statement that sets the pool size and returns the size in
// bytes once the server is done. The variable shows the size asked for while
// the pool is resized, and what the pool came to only at the end.
func setPool(ctx context.Context, t *testing.T, conn *sql.Conn, statement string) string {
	t.Helper()
	const size = `SELECT @@global.innodb_buffer_pool_size`
	const status = `SELECT VARIABLE_VALUE FROM performance_schema.global_status
WHERE VARIABLE_NAME = 'Innodb_buffer_pool_resize_status'`
	// The status names the second a resize ended in.
	time.Sleep(time.Second)
	sizeBefore, statusBefore := queryString(ctx, t, conn, size), queryString(ctx, t, conn, status)
	execAll(ctx, t, conn, statement)
	// A statement that changes nothing starts no resize.
	if got := queryString(ctx, t, conn, size); got == sizeBefore {
		return got
	}
	deadline := time.Now().Add(2 * time.Minute)
	for {
		got := queryString(ctx, t, conn, status)
		if got != statusBefore && strings.HasPrefix(got, "Completed") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: resize not completed, status %q", statement, got)
		}
		time.Sleep(250 * time.Millisecond)
	}
	time.Sleep(time.Second)
	return queryString(ctx, t, conn, size)
}

// megabytes is a number of megabytes in bytes.
func megabytes(t *testing.T, mb string) string {
	t.Helper()
	n, err := strconv.ParseInt(mb, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	return strconv.FormatInt(n<<20, 10)
}

// persistPool sets the recommended size, reads it back, restarts and reads it
// again.
func persistPool(ctx context.Context, t *testing.T, server mysqlServer, mb string) {
	t.Helper()
	conn := server.root(ctx, t)
	if got := setPool(ctx, t, conn, "SET PERSIST innodb_buffer_pool_size = "+mb+" * 1048576"); got != megabytes(t, mb) {
		t.Errorf("set %s MB online, the server has %s bytes", mb, got)
	}
	booted := restart(ctx, t, server)
	if got := queryString(ctx, t, booted, poolSizeQuery); got != mb {
		t.Errorf("set %s MB, restarted with %s", mb, got)
	}
}

var printedSQL = regexp.MustCompile(`SET PERSIST_ONLY innodb_buffer_pool_size = (\d+), ` +
	`PERSIST_ONLY innodb_buffer_pool_chunk_size = (\d+), PERSIST_ONLY innodb_buffer_pool_instances = (\d+)`)

// followSQL runs the statement a warning prints, exactly as printed, and
// returns it with the size, chunk size and instances it names.
func followSQL(ctx context.Context, t *testing.T, conn *sql.Conn, report recommend.Report) (statement, named string) {
	t.Helper()
	m := printedSQL.FindStringSubmatch(strings.Join(report.Warnings, "\n"))
	if m == nil {
		t.Fatalf("no statement in %q", report.Warnings)
	}
	t.Log(m[0])
	execAll(ctx, t, conn, m[0])
	return m[0], strings.Join(m[1:], " ")
}

const poolLayoutQuery = `SELECT CONCAT_WS(' ', @@global.innodb_buffer_pool_size,
@@global.innodb_buffer_pool_chunk_size, @@global.innodb_buffer_pool_instances)`

// restartAsNamed restarts the server, which must then run what was named.
func restartAsNamed(ctx context.Context, t *testing.T, server mysqlServer, named string) {
	t.Helper()
	if got := queryString(ctx, t, restart(ctx, t, server), poolLayoutQuery); got != named {
		t.Fatalf("named %s, restarted with %s", named, got)
	}
}

// A followed warning for a reduction restarts with no more than the pool had,
// whatever size was persisted, and the next run gives a size the server keeps.
func TestMySQLBufferPoolFollowedReduction(t *testing.T) {
	t.Parallel()
	for _, image := range mysqlImages {
		for _, pending := range []string{"0", "134217728", "8589934592"} {
			t.Run(image+"/persisted "+pending, func(t *testing.T) {
				t.Parallel()
				ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
				defer cancel()
				server := startMySQL(ctx, t, image, "--innodb-buffer-pool-size=3000M",
					"--innodb-buffer-pool-chunk-size=2M", "--innodb-buffer-pool-instances=1")
				conn := server.root(ctx, t)
				execAll(ctx, t, conn, "SET PERSIST_ONLY innodb_buffer_pool_size = "+pending)
				report := recommendFor(ctx, t, server.loopbackTarget(ctx, t), server.password, "3000MB", 4)
				if r, got := find(report, "innodb_buffer_pool_size"); got {
					t.Fatalf("record = %+v", r)
				}
				_, named := followSQL(ctx, t, conn, report)
				if named != "3087007744 134217728 1" {
					t.Errorf("named %s", named)
				}
				restartAsNamed(ctx, t, server, named)
				report = recommendFor(ctx, t, server.loopbackTarget(ctx, t), server.password, "3000MB", 4)
				pool, ok := find(report, "innodb_buffer_pool_size")
				if !ok {
					t.Fatalf("no buffer pool recommendation: %+v", report)
				}
				persistPool(ctx, t, server, pool.Recommended)
			})
		}
	}
}

// With more than one instance the server refuses a size below 1 GB online, and
// SET PERSIST then stores the old size.
func TestMySQLBufferPoolNoOnlineReduction(t *testing.T) {
	t.Parallel()
	for _, image := range mysqlImages {
		t.Run(image, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
			defer cancel()
			server := startMySQL(ctx, t, image, "--innodb-buffer-pool-size=1536M", "--innodb-buffer-pool-instances=2")
			conn := server.root(ctx, t)
			online := setPool(ctx, t, conn, "SET PERSIST innodb_buffer_pool_size = 768 * 1048576")
			stored := queryString(ctx, t, conn, `SELECT VARIABLE_VALUE FROM performance_schema.persisted_variables
WHERE VARIABLE_NAME = 'innodb_buffer_pool_size'`)
			t.Logf("%s: refused 768 MB, persisted %s", image, stored)
			if stored != "1610612736" || online != "1610612736" {
				t.Errorf("persisted %s", stored)
			}
			report := recommendFor(ctx, t, server.loopbackTarget(ctx, t), server.password, "1536MB", 4)
			pool, ok := find(report, "innodb_buffer_pool_size")
			if !ok || pool.Recommended != "1024" {
				t.Fatalf("record = %+v, warnings %q", pool, report.Warnings)
			}
			persistPool(ctx, t, server, pool.Recommended)
		})
		// Nothing from 1 GB up is smaller: only a restart gets there.
		t.Run(image+"/needs a restart", func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
			defer cancel()
			server := startMySQL(ctx, t, image, "--innodb-buffer-pool-size=1G", "--innodb-buffer-pool-instances=4")
			report := recommendFor(ctx, t, server.loopbackTarget(ctx, t), server.password, "1GB", 4)
			const advice = "SET PERSIST_ONLY innodb_buffer_pool_size = 1073741824, " +
				"PERSIST_ONLY innodb_buffer_pool_chunk_size = 134217728, PERSIST_ONLY innodb_buffer_pool_instances = 1"
			if r, got := find(report, "innodb_buffer_pool_size"); got ||
				!warned(report, "refuses a size below 1 GB: "+advice+", restart, then run again") {
				t.Fatalf("record = %+v, warnings %q", r, report.Warnings)
			}
			// Exactly what the warning says, then run again.
			_, named := followSQL(ctx, t, server.root(ctx, t), report)
			restartAsNamed(ctx, t, server, named)
			report = recommendFor(ctx, t, server.loopbackTarget(ctx, t), server.password, "1GB", 4)
			pool, ok := find(report, "innodb_buffer_pool_size")
			if !ok || pool.Recommended != "640" {
				t.Fatalf("record = %+v, warnings %q", pool, report.Warnings)
			}
			persistPool(ctx, t, server, pool.Recommended)
		})
	}
}

// A configured chunk size shows the value startup cut it to, and returns when
// the pool grows.
func TestMySQLBufferPoolCutConfiguredChunk(t *testing.T) {
	t.Parallel()
	for _, image := range mysqlImages {
		t.Run(image, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
			defer cancel()
			server := startMySQL(ctx, t, image, "--innodb-buffer-pool-size=384M", "--innodb-buffer-pool-chunk-size=512M")
			conn := server.root(ctx, t)
			if chunk := queryString(ctx, t, conn, `SELECT @@global.innodb_buffer_pool_chunk_size`); chunk != "402653184" {
				t.Fatalf("chunk = %s", chunk)
			}
			fillPool(ctx, t, conn, 9)
			report := recommendFor(ctx, t, server.loopbackTarget(ctx, t), server.password, "4GB", 4)
			if r, got := find(report, "innodb_buffer_pool_size"); got || !warned(report, "next start's innodb_buffer_pool_chunk_size cannot be told") {
				t.Errorf("record = %+v, warnings %q", r, report.Warnings)
			}
			// Control: a multiple of the running chunk does not survive a restart.
			if got := setPool(ctx, t, conn, "SET PERSIST innodb_buffer_pool_size = 768 * 1048576"); got != megabytes(t, "768") {
				t.Errorf("768 MB set online gives %s bytes", got)
			}
			if got := queryString(ctx, t, restart(ctx, t, server), poolSizeQuery); got != "1024" {
				t.Errorf("768 MB restarted as %s", got)
			}
		})
	}
}

// Startup cuts the chunk size when it times the instances exceeds the pool, so
// the server keeps such sizes.
func TestMySQLBufferPoolKeptByCutChunk(t *testing.T) {
	t.Parallel()
	for _, image := range mysqlImages {
		t.Run(image, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
			defer cancel()
			server := startMySQL(ctx, t, image, "--innodb-buffer-pool-size=1G", "--innodb-buffer-pool-instances=32")
			fill := server.root(ctx, t)
			// Twice the pool: with no more rows than fit, over a fifth of the
			// pages sometimes stayed free.
			fillPool(ctx, t, fill, 11)
			// Reading the rows back is what leaves no page free.
			queryString(ctx, t, fill, `SELECT COUNT(DISTINCT MD5(body)) FROM app.blobs`)
			report := recommendFor(ctx, t, server.loopbackTarget(ctx, t), server.password, "5GB", 4)
			pool, ok := find(report, "innodb_buffer_pool_size")
			if !ok || pool.Recommended != "2048" {
				t.Fatalf("record = %+v, warnings %q", pool, report.Warnings)
			}
			persistPool(ctx, t, server, pool.Recommended)
		})
	}
}

// Below 1 GB the server runs one instance, whatever my.cnf says.
func TestMySQLBufferPoolConfiguredInstances(t *testing.T) {
	t.Parallel()
	for _, image := range mysqlImages {
		t.Run(image, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
			defer cancel()
			const instances = "--innodb-buffer-pool-instances=8"
			server := startMySQL(ctx, t, image, instances, "--innodb-buffer-pool-size=640M")
			fillPool(ctx, t, server.root(ctx, t), 9)
			report := recommendFor(ctx, t, server.loopbackTarget(ctx, t), server.password, "4GB", 4)
			pool, ok := find(report, "innodb_buffer_pool_size")
			if !ok || pool.Recommended != "896" || !strings.Contains(strings.Join(pool.Notes, " "), "innodb_buffer_pool_instances") {
				t.Fatalf("record = %+v", pool)
			}
			if got := poolAfterStart(ctx, t, image, 896, instances); got != "896" {
				t.Errorf("896 MB became %s", got)
			}
			// Control: what the 2x cap alone would have set does not survive.
			if got := poolAfterStart(ctx, t, image, 1280, instances); got != "2048" {
				t.Errorf("1280 MB became %s", got)
			}
		})
	}
}

// A pool below 128 MB cuts its chunk size down; the default returns when it
// grows.
func TestMySQLBufferPoolTruncatedChunk(t *testing.T) {
	t.Parallel()
	for _, image := range mysqlImages {
		t.Run(image, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
			defer cancel()
			server := startMySQL(ctx, t, image, "--innodb-buffer-pool-size=96M")
			conn := server.root(ctx, t)
			if chunk := queryString(ctx, t, conn, `SELECT @@global.innodb_buffer_pool_chunk_size`); chunk != "100663296" {
				t.Fatalf("chunk = %s", chunk)
			}
			fillPool(ctx, t, conn, 7)
			// Room in the memory budget, or that is the reason given.
			report := recommendFor(ctx, t, server.loopbackTarget(ctx, t), server.password, "4GB", 4)
			if r, got := find(report, "innodb_buffer_pool_size"); got || !warned(report, "innodb_buffer_pool_size: change to 192 dropped") {
				t.Errorf("record = %+v, warnings %q", r, report.Warnings)
			}
			if got := poolAfterStart(ctx, t, image, 192); got != "256" {
				t.Errorf("192 MB became %s", got)
			}
			if got := poolAfterStart(ctx, t, image, 384); got != "384" {
				t.Errorf("384 MB became %s", got)
			}
		})
	}
}

// The server counts the host's CPUs, whatever its container is limited to.
func TestMySQLBufferPoolLimitedContainer(t *testing.T) {
	t.Parallel()
	for name, limit := range map[string]func(*container.HostConfig){
		"cpuset": func(hc *container.HostConfig) { hc.CpusetCpus = "0-3" },
		"quota":  func(hc *container.HostConfig) { hc.NanoCPUs = 2e9 },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
			defer cancel()
			server := startMySQLWith(ctx, t, "mysql:8.4", testcontainers.WithHostConfigModifier(limit),
				testcontainers.WithCmdArgs("--innodb-buffer-pool-size=896M"))
			fillPool(ctx, t, server.root(ctx, t), 10)
			cpus := 4
			if name == "quota" {
				cpus = 2
			}
			report := recommendFor(ctx, t, server.loopbackTarget(ctx, t), server.password, "4GB", cpus)
			pool, ok := find(report, "innodb_buffer_pool_size")
			if !ok {
				t.Fatalf("no buffer pool recommendation: %+v", report)
			}
			persistPool(ctx, t, server, pool.Recommended)
		})
	}
}

// The next start takes a persisted value, so a pending change is sized for.
// After RESET PERSIST that value cannot be told until a restart.
func TestMySQLBufferPoolPendingChange(t *testing.T) {
	t.Parallel()
	for _, image := range mysqlImages {
		t.Run(image, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
			defer cancel()
			server := startMySQL(ctx, t, image, "--innodb-buffer-pool-size=1G", "--innodb-buffer-pool-instances=2")
			conn := server.root(ctx, t)
			fillPool(ctx, t, conn, 10)
			execAll(ctx, t, conn, "SET PERSIST_ONLY innodb_buffer_pool_instances = 4")
			report := recommendFor(ctx, t, server.loopbackTarget(ctx, t), server.password, "4GB", 4)
			pool, ok := find(report, "innodb_buffer_pool_size")
			if !ok || pool.Recommended != "1536" {
				t.Fatalf("record = %+v, warnings %q", pool, report.Warnings)
			}
			persistPool(ctx, t, server, pool.Recommended)
			execAll(ctx, t, server.root(ctx, t), "RESET PERSIST")
			// A pool too large for the host: a reduction does not depend on how full
			// the pool is, which is empty after the restart.
			report = recommendFor(ctx, t, server.loopbackTarget(ctx, t), server.password, "1536MB", 4)
			if r, got := find(report, "innodb_buffer_pool_size"); got || !warned(report, "RESET PERSIST") {
				t.Errorf("record = %+v, warnings %q", r, report.Warnings)
			}
		})
	}
}

// A SET PERSIST is lost at a restart that does not load persisted settings.
func TestMySQLBufferPoolPersistedNotLoaded(t *testing.T) {
	t.Parallel()
	for _, image := range mysqlImages {
		t.Run(image, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
			defer cancel()
			const options = "/etc/mysql/conf.d/persisted.cnf"
			server := startMySQLWith(ctx, t, image, testcontainers.WithCmdArgs("--innodb-buffer-pool-size=2G"),
				testcontainers.WithFiles(testcontainers.ContainerFile{
					Reader: strings.NewReader("[mysqld]\npersisted_globals_load=OFF\n"), ContainerFilePath: options,
					FileMode: 0o644}))
			// A size persisted earlier, which loading persisted settings would take.
			conn := server.root(ctx, t)
			execAll(ctx, t, conn, "SET PERSIST_ONLY innodb_buffer_pool_size = 134217728")
			report := recommendFor(ctx, t, server.loopbackTarget(ctx, t), server.password, "2GB", 4)
			if r, got := find(report, "innodb_buffer_pool_size"); got ||
				!warned(report, "persisted_globals_load is OFF") || !warned(report, "turn it ON in the startup options") {
				t.Fatalf("record = %+v, warnings %q", r, report.Warnings)
			}
			_, named := followSQL(ctx, t, conn, report)
			if err := server.container.CopyToContainer(ctx, []byte("[mysqld]\npersisted_globals_load=ON\n"),
				options, 0o644); err != nil {
				t.Fatal(err)
			}
			restartAsNamed(ctx, t, server, named)
			report = recommendFor(ctx, t, server.loopbackTarget(ctx, t), server.password, "2GB", 4)
			pool, ok := find(report, "innodb_buffer_pool_size")
			if !ok {
				t.Fatalf("no buffer pool recommendation: %+v", report)
			}
			persistPool(ctx, t, server, pool.Recommended)
		})
	}
}

// With more chunks than a chunk has pages the server can keep less than an
// exact size set online.
func TestMySQLBufferPoolSmallChunk(t *testing.T) {
	t.Parallel()
	const advice = "SET PERSIST_ONLY innodb_buffer_pool_size = 2147483648, " +
		"PERSIST_ONLY innodb_buffer_pool_chunk_size = 134217728, PERSIST_ONLY innodb_buffer_pool_instances = 1, restart"
	for _, image := range mysqlImages {
		t.Run(image+"/configured", func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
			defer cancel()
			server := startMySQL(ctx, t, image, "--innodb-buffer-pool-size=2G", "--innodb-buffer-pool-chunk-size=2M",
				"--innodb-buffer-pool-instances=1")
			report := recommendFor(ctx, t, server.loopbackTarget(ctx, t), server.password, "2GB", 4)
			if r, got := find(report, "innodb_buffer_pool_size"); got || !warned(report, advice) {
				t.Fatalf("record = %+v, warnings %q", r, report.Warnings)
			}
			conn := server.root(ctx, t)
			// Control: the server keeps less than an exact size set online.
			if got := setPool(ctx, t, conn, "SET GLOBAL innodb_buffer_pool_size = 1280 * 1048576"); got == megabytes(t, "1280") {
				t.Errorf("1280 MB is kept with a 2 MB chunk")
			}
			// The size set online is named, rounded down to the new chunk size, and
			// not one persisted since.
			execAll(ctx, t, conn, "SET PERSIST_ONLY innodb_buffer_pool_size = 2147483648")
			running, err := strconv.ParseInt(queryString(ctx, t, conn, `SELECT @@global.innodb_buffer_pool_size`), 10, 64)
			if err != nil {
				t.Fatal(err)
			}
			report = recommendFor(ctx, t, server.loopbackTarget(ctx, t), server.password, "1GB", 4)
			if !warned(report, "change to 640 dropped") {
				t.Fatalf("set online: warnings %q", report.Warnings)
			}
			// Exactly what the warning says, then run again.
			_, named := followSQL(ctx, t, conn, report)
			if want := fmt.Sprintf("%d 134217728 1", running>>27<<27); named != want {
				t.Errorf("named %s, want %s", named, want)
			}
			restartAsNamed(ctx, t, server, named)
			report = recommendFor(ctx, t, server.loopbackTarget(ctx, t), server.password, "1GB", 4)
			pool, ok := find(report, "innodb_buffer_pool_size")
			if !ok {
				t.Fatalf("no buffer pool recommendation: %+v", report)
			}
			persistPool(ctx, t, server, pool.Recommended)
		})
		// A pool this small has the chunk cut to its own size, and still few
		// chunks when it doubles.
		t.Run(image+"/small pool", func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
			defer cancel()
			server := startMySQL(ctx, t, image, "--innodb-buffer-pool-size=6M")
			fillPool(ctx, t, server.root(ctx, t), 4)
			queryString(ctx, t, server.root(ctx, t), `SELECT COUNT(DISTINCT MD5(body)) FROM app.blobs`)
			report := recommendFor(ctx, t, server.loopbackTarget(ctx, t), server.password, "4GB", 4)
			pool, ok := find(report, "innodb_buffer_pool_size")
			if !ok {
				t.Fatalf("no buffer pool recommendation: %+v", report)
			}
			persistPool(ctx, t, server, pool.Recommended)
		})
	}
}

// Past the pages of a chunk the server ends an online resize below the size
// asked for, which only a read after the resize shows. Not parallel: the pool
// takes most of the memory.
func TestMySQLBufferPoolOnlineLoss(t *testing.T) {
	for _, image := range mysqlImages {
		t.Run(image, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
			defer cancel()
			server := startMySQL(ctx, t, image, "--innodb-buffer-pool-size=3888M", "--innodb-buffer-pool-chunk-size=9M",
				"--innodb-buffer-pool-instances=1")
			got := setPool(ctx, t, server.root(ctx, t), "SET PERSIST innodb_buffer_pool_size = 7776 * 1048576")
			// How many chunks go depends on the memory layout.
			size, err := strconv.ParseInt(got, 10, 64)
			if err != nil {
				t.Fatal(err)
			}
			if lost := 7776<<20 - size; lost <= 0 || lost%(9<<20) != 0 {
				t.Errorf("7776 MB set online gives %d bytes, want whole 9 MB chunks less", size)
			}
			if got := queryString(ctx, t, restart(ctx, t, server), poolSizeQuery); got != "7776" {
				t.Errorf("restarted with %s MB", got)
			}
		})
	}
}

// Startup changes these persisted values, or crashes on them.
func TestMySQLBufferPoolPersistedOutOfRange(t *testing.T) {
	t.Parallel()
	for _, image := range mysqlImages {
		t.Run(image, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
			defer cancel()
			server := startMySQL(ctx, t, image, "--innodb-buffer-pool-size=2G")
			for _, c := range []struct{ name, stored, inRange string }{
				{"innodb_buffer_pool_instances", "100", "2"},
				{"innodb_buffer_pool_chunk_size", "1024", "134217728"},
			} {
				conn := server.root(ctx, t)
				execAll(ctx, t, conn, "SET PERSIST_ONLY "+c.name+" = "+c.stored)
				report := recommendFor(ctx, t, server.loopbackTarget(ctx, t), server.password, "2GB", 4)
				if r, got := find(report, "innodb_buffer_pool_size"); got ||
					!warned(report, c.name+" = "+c.stored+" is persisted") || !warned(report, "PERSIST_ONLY "+c.name+" = ") {
					t.Fatalf("record = %+v, warnings %q", r, report.Warnings)
				}
				execAll(ctx, t, conn, "SET PERSIST_ONLY "+c.name+" = "+c.inRange)
			}
			restart(ctx, t, server)
			report := recommendFor(ctx, t, server.loopbackTarget(ctx, t), server.password, "2GB", 4)
			pool, ok := find(report, "innodb_buffer_pool_size")
			if !ok {
				t.Fatalf("no buffer pool recommendation: %+v", report)
			}
			persistPool(ctx, t, server, pool.Recommended)
		})
	}
}

// The rules bound max_connections by what open_files_limit leaves.
func TestMySQLOpenFilesLimit(t *testing.T) {
	t.Parallel()
	for _, image := range mysqlImages {
		t.Run(image, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
			defer cancel()
			server := startMySQLWith(ctx, t, image, testcontainers.WithCmdArgs("--max-connections=5000"),
				testcontainers.WithHostConfigModifier(func(hc *container.HostConfig) {
					hc.Ulimits = []*container.Ulimit{{Name: "nofile", Soft: 1500, Hard: 1500}}
				}))
			conn := server.root(ctx, t)
			files := queryString(ctx, t, conn, `SELECT @@global.open_files_limit`)
			max := queryString(ctx, t, conn, `SELECT @@global.max_connections`)
			t.Logf("%s: open_files_limit %s, max_connections %s of 5000", image, files, max)
			if files != "1500" || max != "690" {
				t.Errorf("want 1500 and 1500 - 810 = 690")
			}
		})
	}
}

// onNetwork joins the container to a network under a name.
func onNetwork(nw *testcontainers.DockerNetwork, name string) testcontainers.ContainerCustomizer {
	return network.WithNetwork([]string{name}, nw)
}

func newNetwork(ctx context.Context, t *testing.T) *testcontainers.DockerNetwork {
	t.Helper()
	nw, err := network.New(ctx)
	if err != nil {
		t.Fatal(err)
	}
	testcontainers.CleanupNetwork(t, nw)
	return nw
}

func TestMySQLReplica(t *testing.T) {
	t.Parallel()
	for _, image := range mysqlImages {
		t.Run(image, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
			defer cancel()
			primary, replica := replicatedPair(ctx, t, image)
			source, target := primary.root(ctx, t), replica.root(ctx, t)
			limited := rand.Text()
			execAll(ctx, t, target,
				`CREATE USER 'limited'@'%' IDENTIFIED BY '`+limited+`'`,
				`GRANT REPLICATION CLIENT ON *.* TO 'limited'@'%'`)
			eventually(ctx, t, source, `SELECT COUNT(*) FROM performance_schema.threads
WHERE PROCESSLIST_COMMAND = 'Binlog Dump GTID'`, "1")

			out := inspect(ctx, t, primary.loopbackTarget(ctx, t), primary.password)
			for _, want := range []string{"Role:            primary", "Replicas:        1"} {
				if !strings.Contains(out, want) {
					t.Errorf("primary: inspect lacks %q", want)
				}
			}
			on := replica.loopbackTarget(ctx, t)
			if out := inspect(ctx, t, on, replica.password); !strings.Contains(out, "Role:            replica") {
				t.Error("replica: inspect does not say replica")
			}
			if report := recommendFor(ctx, t, on, replica.password, "8GB", 4); !warned(report, "target is a replica") {
				t.Error("replica: no replica warning")
			}

			t.Run("SHOW REPLICA STATUS", func(t *testing.T) {
				target := on
				target.User = "limited"
				report := recommendFor(ctx, t, target, limited, "8GB", 4)
				if !warned(report, "missing SELECT on performance_schema") || warned(report, "missing REPLICATION CLIENT") {
					t.Errorf("unexpected privileges: %q", report.Warnings)
				}
				if !warned(report, "target is a replica") {
					t.Error("no replica warning from the fallback")
				}
			})
		})
	}
}

// groupNode starts a server with group replication loaded but not running.
func groupNode(ctx context.Context, t *testing.T, image, name, id, seeds string, opts ...testcontainers.ContainerCustomizer) mysqlServer {
	t.Helper()
	return startMySQLWith(ctx, t, image, append(opts, testcontainers.WithCmdArgs(
		"--server-id="+id, "--gtid-mode=ON", "--enforce-gtid-consistency=ON", "--report-host="+name,
		"--plugin-load-add=group_replication.so",
		"--loose-group-replication-group-name=aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa",
		"--loose-group-replication-local-address="+name+":33061",
		"--loose-group-replication-group-seeds="+seeds,
		"--loose-group-replication-start-on-boot=OFF",
		"--loose-group-replication-recovery-get-public-key=ON"))...)
}

const memberState = `SELECT MEMBER_STATE FROM performance_schema.replication_group_members
WHERE MEMBER_ID = @@server_uuid`

func bootstrapGroup(ctx context.Context, t *testing.T, conn *sql.Conn) {
	t.Helper()
	execAll(ctx, t, conn, `SET GLOBAL group_replication_bootstrap_group = ON`, `START GROUP_REPLICATION`,
		`SET GLOBAL group_replication_bootstrap_group = OFF`)
	eventually(ctx, t, conn, memberState, "ONLINE")
}

func assertGroupPrimary(ctx context.Context, t *testing.T, server mysqlServer) {
	t.Helper()
	target := server.loopbackTarget(ctx, t)
	// Control: the group's channel is configured on the primary too.
	channels := queryString(ctx, t, server.root(ctx, t),
		`SELECT COUNT(*) FROM performance_schema.replication_connection_configuration`)
	t.Logf("replication channels on the group primary: %s", channels)
	if channels == "0" {
		t.Fatal("the group primary has no replication channel, so this proves nothing")
	}
	if out := inspect(ctx, t, target, server.password); !strings.Contains(out, "Role:            primary") {
		t.Error("the group primary is not reported as primary")
	}
	if report := recommendFor(ctx, t, target, server.password, "8GB", 4); warned(report, "target is a replica") {
		t.Error("the group primary has a replica warning")
	}
}

// assertNotInGroup checks that a server with group replication loaded but not
// online is not taken for a primary, and logs what its member table holds.
func assertNotInGroup(ctx context.Context, t *testing.T, server mysqlServer, when string) {
	t.Helper()
	logMembers(ctx, t, server.root(ctx, t), when)
	target := server.loopbackTarget(ctx, t)
	out := inspect(ctx, t, target, server.password)
	if !strings.Contains(out, "Role:            unknown") ||
		!strings.Contains(out, "this server is not online in its replication group") {
		t.Errorf("%s: inspect does not say the role is unknown and the server not online", when)
	}
}

// logMembers logs the rows of the group's member table.
func logMembers(ctx context.Context, t *testing.T, conn *sql.Conn, when string) {
	t.Helper()
	rows, err := conn.QueryContext(ctx,
		`SELECT MEMBER_ROLE, MEMBER_STATE, MEMBER_ID FROM performance_schema.replication_group_members`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	count := 0
	for rows.Next() {
		var role, state, id sql.NullString
		if err := rows.Scan(&role, &state, &id); err != nil {
			t.Fatal(err)
		}
		count++
		t.Logf("%s: member role %q, state %q, id %q", when, role.String, state.String, id.String)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	t.Logf("%s: %d member rows", when, count)
}

func TestMySQLGroupReplicationPrimary(t *testing.T) {
	t.Parallel()
	for _, image := range mysqlImages {
		t.Run(image, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
			defer cancel()
			server := groupNode(ctx, t, image, "127.0.0.1", "1", "127.0.0.1:33061")
			assertNotInGroup(ctx, t, server, "before the group starts")
			conn := server.root(ctx, t)
			bootstrapGroup(ctx, t, conn)
			assertGroupPrimary(ctx, t, server)
			execAll(ctx, t, conn, `STOP GROUP_REPLICATION`)
			// The server may keep a row for itself or none.
			eventually(ctx, t, conn, `SELECT COUNT(*) FROM performance_schema.replication_group_members
WHERE MEMBER_ID = @@server_uuid AND MEMBER_STATE = 'ONLINE'`, "0")
			assertNotInGroup(ctx, t, server, "after the group stopped")
		})
	}
}

func TestMySQLGroupReplicationSecondary(t *testing.T) {
	t.Parallel()
	for _, image := range mysqlImages {
		t.Run(image, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
			defer cancel()
			nw := newNetwork(ctx, t)
			const seeds = "node1:33061,node2:33061"
			first := groupNode(ctx, t, image, "node1", "1", seeds, onNetwork(nw, "node1"))
			second := groupNode(ctx, t, image, "node2", "2", seeds, onNetwork(nw, "node2"))
			one, two := first.root(ctx, t), second.root(ctx, t)

			password := rand.Text()
			recovery := `CHANGE REPLICATION SOURCE TO SOURCE_USER='repl', SOURCE_PASSWORD='` + password +
				`' FOR CHANNEL 'group_replication_recovery'`
			execAll(ctx, t, one,
				`CREATE USER 'repl'@'%' IDENTIFIED BY '`+password+`'`,
				`GRANT REPLICATION SLAVE, BACKUP_ADMIN ON *.* TO 'repl'@'%'`,
				recovery)
			executed := queryString(ctx, t, one, `SELECT @@global.gtid_executed`)
			bootstrapGroup(ctx, t, one)

			// The second node's own setup must not count as extra transactions.
			reset := `RESET MASTER`
			if strings.HasSuffix(image, ":8.4") {
				reset = `RESET BINARY LOGS AND GTIDS`
			}
			execAll(ctx, t, two, reset, `SET @@global.gtid_purged = '`+executed+`'`, recovery, `START GROUP_REPLICATION`)
			eventually(ctx, t, two, memberState, "ONLINE")

			assertGroupPrimary(ctx, t, first)
			target := second.loopbackTarget(ctx, t)
			if out := inspect(ctx, t, target, second.password); !strings.Contains(out, "Role:            replica") {
				t.Error("the group secondary is not reported as a replica")
			}
			if report := recommendFor(ctx, t, target, second.password, "8GB", 4); !warned(report, "target is a replica") {
				t.Error("the group secondary has no replica warning")
			}

			// Without SELECT on performance_schema the role cannot be read, and
			// the secondary must not pass for a primary.
			limited := rand.Text()
			execAll(ctx, t, one,
				`CREATE USER 'limited'@'%' IDENTIFIED BY '`+limited+`'`,
				`GRANT REPLICATION CLIENT ON *.* TO 'limited'@'%'`)
			eventually(ctx, t, two, `SELECT COUNT(*) FROM mysql.user WHERE User = 'limited'`, "1")
			target.User = "limited"
			out := inspect(ctx, t, target, limited)
			if !strings.Contains(out, "Role:            unknown") || !strings.Contains(out, "GRANT SELECT ON performance_schema") {
				t.Error("inspect does not say the role is unknown and which grant is needed")
			}
			report := recommendFor(ctx, t, target, limited, "8GB", 4)
			if !warned(report, "role of this group replication member") || !warned(report, "GRANT SELECT ON performance_schema") {
				t.Errorf("recommend: %q", report.Warnings)
			}
		})
	}
}

// 8.0.21 is older than SHOW REPLICA STATUS (8.0.22) and the redo log capacity
// variable (8.0.30). It is published for amd64 only.
func TestMySQLBefore8030(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	server := startMySQLWith(ctx, t, "mysql:8.0.21", testcontainers.WithImagePlatform("linux/amd64"),
		testcontainers.WithCmdArgs("--innodb-log-file-size=8388608"))
	conn := server.root(ctx, t)
	limited := rand.Text()
	execAll(ctx, t, conn,
		`CREATE USER 'limited'@'%' IDENTIFIED BY '`+limited+`'`,
		`GRANT REPLICATION CLIENT ON *.* TO 'limited'@'%'`,
		// A configured channel is enough to be a replica; it is never started.
		`CHANGE MASTER TO MASTER_HOST='source.invalid', MASTER_USER='repl'`)
	writes(ctx, t, conn, 17)
	waitUptime(ctx, t, conn)

	target := server.loopbackTarget(ctx, t)
	report := recommendFor(ctx, t, target, server.password, "8GB", 4)
	if !strings.HasPrefix(report.Version, "8.0.21") {
		t.Errorf("version = %q", report.Version)
	}
	if warned(report, "could not read") || warned(report, "redo_log_files") {
		t.Errorf("warnings = %q", report.Warnings)
	}
	if r, ok := find(report, "innodb_log_file_size"); !ok || !r.RequiresRestart {
		t.Errorf("innodb_log_file_size: %t %+v", ok, r)
	}
	if _, ok := find(report, "innodb_redo_log_capacity"); ok {
		t.Error("innodb_redo_log_capacity does not exist on 8.0.21")
	}

	target.User = "limited"
	report = recommendFor(ctx, t, target, limited, "8GB", 4)
	if !warned(report, "missing SELECT on performance_schema") || warned(report, "missing REPLICATION CLIENT") {
		t.Errorf("unexpected privileges: %q", report.Warnings)
	}
	if !warned(report, "target is a replica") {
		t.Error("no replica warning from SHOW SLAVE STATUS")
	}
}

func TestMySQLMariaDBRejected(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	password := rand.Text()
	server, err := testcontainers.Run(ctx, "mariadb:11.4",
		testcontainers.WithEnv(map[string]string{"MARIADB_ROOT_PASSWORD": password}),
		testcontainers.WithExposedPorts("3306/tcp"),
		testcontainers.WithWaitStrategyAndDeadline(3*time.Minute,
			wait.ForLog("port: 3306  mariadb.org binary distribution").WithStartupTimeout(3*time.Minute)))
	testcontainers.CleanupContainer(t, server)
	if err != nil {
		t.Fatal(err)
	}
	port, err := server.MappedPort(ctx, "3306/tcp")
	if err != nil {
		t.Fatal(err)
	}
	target := config.Target{Engine: "mysql", Host: "127.0.0.1", Port: int(port.Num()), User: "root", PasswordEnv: passwordEnv}

	out, err := runOn(ctx, t, target, password,
		"recommend", "it", "--ram", "8GB", "--cpus", "4", "--storage", "ssd", "--format", "json")
	if err == nil {
		t.Fatalf("recommend succeeded on MariaDB: %s", out)
	}
	t.Logf("error: %v", err)
	if !strings.Contains(err.Error(), "MariaDB") || !strings.Contains(err.Error(), "not supported") {
		t.Errorf("error = %v", err)
	}
	if strings.Contains(out, `"recommendations"`) {
		t.Errorf("output has recommendations: %s", out)
	}
}

// A Unix socket can only be shared with a container that runs on this kernel.
func TestMySQLUnixSocket(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("a socket in a mounted directory needs the Docker host to be the local kernel")
	}
	t.Parallel()
	for _, image := range mysqlImages {
		t.Run(image, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
			defer cancel()
			// Short, because socket paths are limited to about 100 bytes.
			dir, err := os.MkdirTemp("", "sock")
			if err != nil {
				t.Fatal(err)
			}
			// Registered first, so it runs after the server has stopped.
			t.Cleanup(func() { _ = os.RemoveAll(dir) })
			// The server runs as another user.
			if err := os.Chmod(dir, 0o777); err != nil {
				t.Fatal(err)
			}
			server := startMySQLWith(ctx, t, image, testcontainers.WithHostConfigModifier(
				func(hc *container.HostConfig) { hc.Binds = append(hc.Binds, dir+":/var/run/mysqld") }))
			target := config.Target{Engine: "mysql", Host: filepath.Join(dir, "mysqld.sock"), User: "root",
				PasswordEnv: passwordEnv}
			// Control: the driver reaches the server through the socket.
			cfg := mysqldriver.NewConfig()
			cfg.User, cfg.Passwd, cfg.Net, cfg.Addr = "root", server.password, "unix", target.Host
			connector, err := mysqldriver.NewConnector(cfg)
			if err != nil {
				t.Fatal(err)
			}
			db := sql.OpenDB(connector)
			defer func() { _ = db.Close() }()
			if err := db.PingContext(ctx); err != nil {
				t.Fatalf("socket: %v", err)
			}
			if out := inspect(ctx, t, target, server.password); !strings.Contains(out, "Connection:      ok") {
				t.Error("inspect did not connect over the socket")
			}
			recommendFor(ctx, t, target, server.password, "8GB", 4)
		})
	}
}

// A managed service that does not load persisted settings is advised all the
// same: the provider sets the size online and keeps it in its own configuration.
// The server here is taken for Amazon RDS by where its files are.
func TestMySQLBufferPoolManagedNotLoaded(t *testing.T) {
	t.Parallel()
	for _, image := range mysqlImages {
		t.Run(image, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
			defer cancel()
			const options = "/etc/mysql/conf.d/provider.cnf"
			configured := func(size string) []byte {
				return []byte("[mysqld]\npersisted_globals_load=OFF\nbasedir=/rdsdbbin/mysql/\n" +
					"innodb_buffer_pool_size=" + size + "\n")
			}
			server := startMySQLWith(ctx, t, image,
				testcontainers.WithFiles(testcontainers.ContainerFile{
					Reader: bytes.NewReader(configured("2G")), ContainerFilePath: options, FileMode: 0o644}),
				testcontainers.WithEntrypoint("sh", "-c", `mkdir -p /rdsdbbin/mysql && for d in bin sbin share lib lib64; do ln -sfn /usr/$d /rdsdbbin/mysql/$d; done && `+
					`exec docker-entrypoint.sh "$@"`, "--"),
				testcontainers.WithCmd("mysqld"))
			conn := server.root(ctx, t)
			// Nothing of these is loaded at the next start.
			execAll(ctx, t, conn, "SET PERSIST_ONLY innodb_buffer_pool_chunk_size = 268435456",
				"SET PERSIST_ONLY innodb_buffer_pool_instances = 16")
			const layout = `SELECT CONCAT_WS(' ', @@global.innodb_buffer_pool_chunk_size, @@global.innodb_buffer_pool_instances)`
			before := queryString(ctx, t, conn, layout)

			report := recommendFor(ctx, t, server.loopbackTarget(ctx, t), server.password, "2GB", 4)
			pool, ok := find(report, "innodb_buffer_pool_size")
			if !ok || !warned(report, "managed service detected (Amazon RDS)") {
				t.Fatalf("record = %+v, warnings %q", pool, report.Warnings)
			}
			for _, forbidden := range []string{"SET PERSIST", "startup options", "server's configuration"} {
				if warned(report, forbidden) {
					t.Errorf("%q in %q", forbidden, report.Warnings)
				}
			}
			want := megabytes(t, pool.Recommended)
			if got := setPool(ctx, t, conn, "SET GLOBAL innodb_buffer_pool_size = "+want); got != want {
				t.Errorf("set %s MB online, the server has %s bytes", pool.Recommended, got)
			}
			if err := server.container.CopyToContainer(ctx, configured(pool.Recommended+"M"), options, 0o644); err != nil {
				t.Fatal(err)
			}
			booted := restart(ctx, t, server)
			if got := queryString(ctx, t, booted, poolSizeQuery); got != pool.Recommended {
				t.Errorf("set %s MB, restarted with %s", pool.Recommended, got)
			}
			if got := queryString(ctx, t, booted, layout); got != before {
				t.Errorf("chunk and instances %s, restarted with %s", before, got)
			}
		})
	}
}
