// SPDX-License-Identifier: FSL-1.1-ALv2

//go:build integration

package integration

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/testcontainers/testcontainers-go"
	tcexec "github.com/testcontainers/testcontainers-go/exec"

	"github.com/tupora/tp-tuner/internal/change"
	"github.com/tupora/tp-tuner/internal/engine"
	"github.com/tupora/tp-tuner/internal/recommend"
	"github.com/tupora/tp-tuner/internal/store"
)

var mysqlKnobs = []string{
	"innodb_buffer_pool_size", "innodb_redo_log_capacity", "innodb_log_file_size", "innodb_io_capacity",
	"innodb_io_capacity_max", "max_connections", "thread_cache_size", "table_open_cache", "tmp_table_size",
	"max_heap_table_size", "innodb_flush_log_at_trx_commit", "sync_binlog", "innodb_doublewrite",
}

func mysqlValue(ctx context.Context, t *testing.T, conn *sql.Conn, knob string) string {
	t.Helper()
	return queryString(ctx, t, conn, `SELECT @@global.`+knob)
}

func mysqlPersisted(ctx context.Context, t *testing.T, conn *sql.Conn) string {
	t.Helper()
	return queryString(ctx, t, conn, `SELECT COALESCE(GROUP_CONCAT(VARIABLE_NAME, '=', VARIABLE_VALUE
		ORDER BY VARIABLE_NAME), '') FROM performance_schema.persisted_variables`)
}

// mysqlState is every catalog setting and every persisted one.
func mysqlState(ctx context.Context, t *testing.T, conn *sql.Conn) string {
	t.Helper()
	var out []string
	for _, knob := range mysqlKnobs {
		out = append(out, knob+"="+mysqlValue(ctx, t, conn, knob))
	}
	return strings.Join(out, " ") + " persisted: " + mysqlPersisted(ctx, t, conn)
}

// mysqlApplier starts a server with a user that has the documented least
// privileges.
func mysqlApplier(ctx context.Context, t *testing.T, image string, args ...string) (mysqlServer, *sql.Conn, *applier) {
	t.Helper()
	return mysqlApplierOn(ctx, t, startMySQL(ctx, t, image, args...))
}

// mysqlApplierOn is mysqlApplier for a server already started.
func mysqlApplierOn(ctx context.Context, t *testing.T, server mysqlServer) (mysqlServer, *sql.Conn, *applier) {
	t.Helper()
	root := server.root(ctx, t)
	password := testPassword()
	execAll(ctx, t, root,
		`CREATE USER 'tuner'@'%' IDENTIFIED BY '`+password+`'`,
		`GRANT PROCESS, REPLICATION CLIENT, SYSTEM_VARIABLES_ADMIN ON *.* TO 'tuner'@'%'`,
		`GRANT SELECT ON performance_schema.* TO 'tuner'@'%'`,
		`GRANT SELECT ON sys.* TO 'tuner'@'%'`,
	)
	target := server.loopbackTarget(ctx, t)
	target.User, target.SSLMode = "tuner", "disable"
	return server, root, newApplier(ctx, t, target, password)
}

func TestMySQLApply(t *testing.T) {
	for _, image := range mysqlImages {
		t.Run(image, func(t *testing.T) { testMySQLApply(t, image) })
	}
}

func testMySQLApply(t *testing.T, image string) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	server, root, tp := mysqlApplier(ctx, t, image)
	port, local := newRelay(t, tp.target.Port)
	tp.target.Port = local
	propose(t, func(c engine.Config) []recommend.Recommendation {
		return []recommend.Recommendation{
			doubled(c, "thread_cache_size"),
			proposal("innodb_flush_log_at_trx_commit", c.Settings["innodb_flush_log_at_trx_commit"].Value, "2", ""),
			proposal("innodb_redo_log_capacity", "100", "200", "MB"),
		}
	})

	before := mysqlState(ctx, t, root)
	tp.skipsLowConfidence(t)
	same(t, "after apply without --allow-low-confidence", mysqlState(ctx, t, root), before)
	out := tp.dryRun(t, "--allow-durability-tradeoffs")
	same(t, "after the dry run", mysqlState(ctx, t, root), before)
	for _, want := range []string{"SET PERSIST `thread_cache_size`", "innodb_redo_log_capacity: ", "disk space"} {
		if !strings.Contains(out, want) {
			t.Errorf("dry run lacks %q", want)
		}
	}

	// Without the flag the durability knob stays.
	threads, flush := mysqlValue(ctx, t, root, "thread_cache_size"), mysqlValue(ctx, t, root, "innodb_flush_log_at_trx_commit")
	redo := mysqlValue(ctx, t, root, "innodb_redo_log_capacity")
	record, out := tp.yes(t)
	if !strings.Contains(out, "trades durability") {
		t.Errorf("durability knob not reported:\n%s", out)
	}
	same(t, "durability knob without the flag", mysqlValue(ctx, t, root, "innodb_flush_log_at_trx_commit"), flush)
	same(t, "redo capacity", mysqlValue(ctx, t, root, "innodb_redo_log_capacity"), redo)
	if !strings.Contains(out, "innodb_redo_log_capacity: ") || strings.Contains(mysqlPersisted(ctx, t, root), "redo") {
		t.Errorf("redo capacity was not refused:\n%s", out)
	}
	// Every recorded change is in effect and persisted.
	for _, c := range record.Changes {
		same(t, c.Knob+" applied", mysqlValue(ctx, t, root, c.Knob), c.New)
		if !strings.Contains(mysqlPersisted(ctx, t, root), c.Knob+"="+c.New) {
			t.Errorf("%s is not persisted: %s", c.Knob, mysqlPersisted(ctx, t, root))
		}
	}
	if entry(t, record, "thread_cache_size").PreviousPersisted != nil {
		t.Error("thread_cache_size had no persisted entry")
	}
	tp.rollback(t, record.ID)
	// Nothing persisted remains, and every value is the original one.
	same(t, "after rollback", mysqlState(ctx, t, root), before)
	same(t, "thread_cache_size", mysqlValue(ctx, t, root, "thread_cache_size"), threads)

	// With an entry persisted before, and the durability knob allowed.
	execAll(ctx, t, root, `SET PERSIST thread_cache_size = 11`)
	before = mysqlState(ctx, t, root)
	record, _ = tp.yes(t, "--allow-durability-tradeoffs")
	same(t, "thread_cache_size", mysqlValue(ctx, t, root, "thread_cache_size"), "22")
	same(t, "durability knob", mysqlValue(ctx, t, root, "innodb_flush_log_at_trx_commit"), "2")
	if p := entry(t, record, "thread_cache_size").PreviousPersisted; p == nil || *p != "11" {
		t.Errorf("previous persisted = %v", p)
	}

	// The change survives a restart, and so does the rollback.
	root = restart(ctx, t, server)
	port.to.Store(int64(server.loopbackTarget(ctx, t).Port))
	for _, c := range record.Changes {
		same(t, c.Knob+" after a restart", mysqlValue(ctx, t, root, c.Knob), c.New)
	}
	tp.rollback(t, record.ID)
	same(t, "after rollback", mysqlState(ctx, t, root), before)
	root = restart(ctx, t, server)
	same(t, "after rollback and a restart", mysqlState(ctx, t, root), before)
	port.to.Store(int64(server.loopbackTarget(ctx, t).Port))

	testMySQLThirdParty(ctx, t, root, tp)
}

// testMySQLThirdParty leaves alone a setting changed since the apply, and
// refuses one whose persisted value is not the running one.
func testMySQLThirdParty(ctx context.Context, t *testing.T, root *sql.Conn, tp *applier) {
	t.Helper()
	record, _ := tp.yes(t)
	execAll(ctx, t, root, `SET GLOBAL thread_cache_size = 33`)
	out, err := tp.run(t, "rollback", record.ID)
	if err == nil || !strings.Contains(err.Error(), "thread_cache_size") {
		t.Errorf("rollback: %v\n%s", err, out)
	}
	same(t, "a value set by someone else", mysqlValue(ctx, t, root, "thread_cache_size"), "33")

	// Persisted 22 by the apply, running 33.
	out, err = tp.apply(t, "--yes")
	if err != nil {
		t.Fatalf("apply: %v\n%s", err, out)
	}
	if !strings.Contains(out, "thread_cache_size: ") || mysqlValue(ctx, t, root, "thread_cache_size") != "33" {
		t.Errorf("a pending setting was not refused:\n%s", out)
	}
	execAll(ctx, t, root, `RESET PERSIST`)
}

// The server caps a capacity above the maximum, so apply raises the maximum
// first. The server is one of its own, started with the low values: a value set
// at runtime is not raised on counters that began earlier, and the built-in
// rules rest the two capacities on counters since the start.
func TestMySQLApplyIOCapacity(t *testing.T) {
	for _, image := range mysqlImages {
		t.Run(image, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
			defer cancel()
			_, root, tp := mysqlApplier(ctx, t, image, "--innodb-io-capacity=200", "--innodb-io-capacity-max=200")

			// The built-in rules propose both on SSD storage, on counters since the
			// start. Nobody touched either, so both raises must be applied, whatever
			// SET_TIME says of the start: entry below fails for one that was refused.
			proposals.Store(nil)
			before := mysqlState(ctx, t, root)
			record, _ := tp.yes(t)
			capacity, maximum := entry(t, record, "innodb_io_capacity"), entry(t, record, "innodb_io_capacity_max")
			if record.Changes[0].Knob != "innodb_io_capacity_max" {
				t.Errorf("the maximum was not raised first: %+v", record.Changes)
			}
			same(t, "raised capacity", mysqlValue(ctx, t, root, "innodb_io_capacity"), capacity.New)
			same(t, "raised maximum", mysqlValue(ctx, t, root, "innodb_io_capacity_max"), maximum.New)
			if c, err := strconv.Atoi(capacity.New); err != nil || c <= 200 {
				t.Errorf("capacity was not raised: %s", capacity.New)
			}
			tp.rollback(t, record.ID)
			same(t, "after rollback", mysqlState(ctx, t, root), before)

			// Why the order matters.
			execAll(ctx, t, root, `SET GLOBAL innodb_io_capacity = 3000`)
			same(t, "capacity above the maximum", mysqlValue(ctx, t, root, "innodb_io_capacity"), "200")
			same(t, "maximum", mysqlValue(ctx, t, root, "innodb_io_capacity_max"), "200")
		})
	}
}

// With the performance schema off, tp-tuner must still see what is persisted.
func TestMySQLApplyWithoutPerformanceSchema(t *testing.T) {
	for _, image := range mysqlImages {
		t.Run(image, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
			defer cancel()
			_, root, tp := mysqlApplier(ctx, t, image, "--performance-schema=OFF")
			propose(t, func(c engine.Config) []recommend.Recommendation {
				return []recommend.Recommendation{doubled(c, "thread_cache_size")}
			})
			execAll(ctx, t, root, `SET PERSIST thread_cache_size = 11`)
			same(t, "persisted_variables", mysqlPersisted(ctx, t, root), "thread_cache_size=11")
			before := mysqlState(ctx, t, root)
			record, _ := tp.yes(t)
			if p := entry(t, record, "thread_cache_size").PreviousPersisted; p == nil || *p != "11" {
				t.Errorf("previous persisted = %v", p)
			}
			same(t, "thread_cache_size", mysqlValue(ctx, t, root, "thread_cache_size"), "22")
			tp.rollback(t, record.ID)
			same(t, "after rollback", mysqlState(ctx, t, root), before)
		})
	}
}

// A server that does not load persisted settings would lose them at a restart.
func TestMySQLApplyPersistedNotLoaded(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	_, root, tp := mysqlApplier(ctx, t, "mysql:8.4", "--persisted-globals-load=OFF")
	propose(t, func(c engine.Config) []recommend.Recommendation {
		return []recommend.Recommendation{doubled(c, "thread_cache_size")}
	})
	before := mysqlState(ctx, t, root)
	out, err := tp.apply(t, "--yes")
	if err == nil || !strings.Contains(err.Error(), "persisted_globals_load") {
		t.Errorf("apply: %v\n%s", err, out)
	}
	same(t, "after the refused apply", mysqlState(ctx, t, root), before)
	same(t, "files", tp.files(t), "")
}

// The online resize of the buffer pool is asynchronous, so it is waited for.
func TestMySQLApplyBufferPool(t *testing.T) {
	for _, image := range mysqlImages {
		t.Run(image, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
			defer cancel()
			_, root, tp := mysqlApplier(ctx, t, image,
				"--innodb-buffer-pool-size=256M", "--innodb-buffer-pool-chunk-size=64M", "--innodb-buffer-pool-instances=1")
			propose(t, func(engine.Config) []recommend.Recommendation {
				return []recommend.Recommendation{proposal("innodb_buffer_pool_size", "256", "512", "MB")}
			})
			before := mysqlState(ctx, t, root)
			// Without the privilege to remove the persisted entry again, the pool
			// is not changed at all.
			out, err := tp.apply(t, "--yes")
			if err != nil || !strings.Contains(out, "PERSIST_RO_VARIABLES_ADMIN") {
				t.Errorf("apply: %v\n%s", err, out)
			}
			same(t, "pool without the privilege", mysqlValue(ctx, t, root, "innodb_buffer_pool_size"), "268435456")
			if strings.Contains(mysqlPersisted(ctx, t, root), "innodb_buffer_pool_size") {
				t.Error("the pool was persisted")
			}
			execAll(ctx, t, root, `RESET PERSIST`, `SET GLOBAL innodb_io_capacity_max = 2000`,
				`SET GLOBAL innodb_io_capacity = 200`, `GRANT PERSIST_RO_VARIABLES_ADMIN ON *.* TO 'tuner'@'%'`)
			before = mysqlState(ctx, t, root)
			record, _ := tp.yes(t)
			pool := entry(t, record, "innodb_buffer_pool_size")
			same(t, "pool", mysqlValue(ctx, t, root, "innodb_buffer_pool_size"), pool.New)
			status := queryString(ctx, t, root, `SELECT VARIABLE_VALUE FROM performance_schema.global_status
				WHERE VARIABLE_NAME = 'Innodb_buffer_pool_resize_status'`)
			t.Logf("resize status: %q", status)
			if n, err := strconv.Atoi(pool.New); err != nil || n <= 256<<20 {
				t.Errorf("pool was not raised: %s", pool.New)
			}
			tp.rollback(t, record.ID)
			same(t, "after rollback", mysqlState(ctx, t, root), before)
			var left []change.Entry
			r, err := change.Load(tp.dir, record.ID)
			if err != nil {
				t.Fatal(err)
			}
			for _, c := range r.Changes {
				if c.Status != change.StatusRestored {
					left = append(left, c)
				}
			}
			if len(left) != 0 {
				t.Errorf("not restored: %+v", left)
			}
		})
	}
}

// A buffer pool resize that runs out of memory part way leaves the server
// taking the size asked for as its own, while the variable reads the size
// reached: setting that size again then changes the variable and nothing else.
func TestMySQLPoolResizeShortOfMemory(t *testing.T) {
	for _, image := range mysqlImages {
		t.Run(image, func(t *testing.T) { testMySQLPoolShortOfMemory(t, image) })
	}
}

// mysqlHeld is what the pool really holds. The variable, and
// Innodb_buffer_pool_pages_total with it, can read more.
func mysqlHeld(ctx context.Context, t *testing.T, conn *sql.Conn) int64 {
	t.Helper()
	n, err := strconv.ParseInt(queryString(ctx, t, conn,
		`SELECT SUM(POOL_SIZE) * @@innodb_page_size FROM information_schema.INNODB_BUFFER_POOL_STATS`), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// inContainer runs a command in the container of the server, as the user that
// mysqld runs as, and returns what it printed.
func inContainer(ctx context.Context, t *testing.T, server mysqlServer, command ...string) string {
	t.Helper()
	code, reader, err := server.container.Exec(ctx, command, tcexec.Multiplexed(), tcexec.WithUser("mysql"),
		tcexec.WithEnv([]string{"HOME=/tmp"}))
	if err != nil {
		t.Fatalf("%q: %v", command, err)
	}
	out, err := io.ReadAll(reader)
	if err != nil || code != 0 {
		t.Fatalf("%q: exit %d, %v\n%s", command, code, err, out)
	}
	return string(out)
}

// limitMemory sets the soft limit of the address space of mysqld, which is
// process 1, and checks that it holds; -1 lifts it. The images have no prlimit,
// but the Python of mysqlsh can set it, and needs no capability to do that for
// a process of its own user.
func limitMemory(ctx context.Context, t *testing.T, server mysqlServer, limit int64) {
	t.Helper()
	inContainer(ctx, t, server, "mysqlsh", "--no-defaults", "--py", "-e", fmt.Sprintf(
		"import resource; resource.prlimit(1, resource.RLIMIT_AS, (%d, resource.RLIM_INFINITY))", limit))
	want := "unlimited"
	if limit >= 0 {
		want = strconv.FormatInt(limit, 10)
	}
	limits := inContainer(ctx, t, server, "grep", "Max address space", "/proc/1/limits")
	if fields := strings.Fields(limits); len(fields) < 4 || fields[3] != want {
		t.Fatalf("the address space limit is not %s: %s", want, limits)
	}
}

// readOnly runs a command of the built-in rules, without what a test proposes,
// on a host where 512 MiB is half of the RAM.
func readOnly(ctx context.Context, t *testing.T, tp *applier, storePath, command string, extra ...string) string {
	t.Helper()
	proposed := proposals.Swap(nil)
	defer proposals.Store(proposed)
	args := append([]string{command, "it", "--ram", "1GB", "--cpus", "4", "--storage", "ssd"}, extra...)
	out, err := runWithStore(ctx, t, tp.target, tp.password, storePath, args...)
	if err != nil {
		t.Fatalf("%s: %v\n%s", command, err, out)
	}
	return out
}

// poolWarnings is what recommend says of the size the pool holds.
func poolWarnings(ctx context.Context, t *testing.T, tp *applier) string {
	t.Helper()
	storePath := filepath.Join(t.TempDir(), "snapshots.db")
	var out []string
	for _, w := range decodeReport(t, readOnly(ctx, t, tp, storePath, "recommend", "--format", "json")).Warnings {
		if strings.Contains(w, "the pool holds") || strings.Contains(w, "unverified") ||
			strings.Contains(w, "not verified") {
			out = append(out, w)
		}
	}
	return strings.Join(out, "\n")
}

// heldWarned checks that recommend, diff and collect succeed, warn of the size
// held, and that collect stores the pages held.
func heldWarned(ctx context.Context, t *testing.T, tp *applier, held int64) {
	t.Helper()
	want := "but the pool holds " + strconv.FormatInt(held, 10) + " bytes"
	if got := poolWarnings(ctx, t, tp); !strings.Contains(got, want) {
		t.Errorf("recommend warns %q, want %q", got, want)
	}
	path := filepath.Join(t.TempDir(), "snapshots.db")
	if out := readOnly(ctx, t, tp, path, "diff"); !strings.Contains(out, want) {
		t.Errorf("diff: %s", out)
	}
	out, err := runWithStore(ctx, t, tp.target, tp.password, path, "collect", "it",
		"--interval", "1s", "--duration", "1s")
	if err != nil || !strings.Contains(out, want) {
		t.Errorf("collect: %v\n%s", err, out)
	}
	s, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	series, err := s.Source("it").Series(ctx, time.Time{}, time.Time{})
	if err != nil || len(series.Samples) == 0 {
		t.Fatalf("no snapshot: %v", err)
	}
	for _, sample := range series.Samples {
		const pages = "status.Innodb_buffer_pool_pages_total"
		if got := sample.Metrics[pages]; got != float64(held/(16<<10)) {
			t.Errorf("%s = %v, want %d", pages, got, held/(16<<10))
		}
	}
}

// shortOfMemory leaves mysqld room for about 100 MiB more than it uses now.
func shortOfMemory(ctx context.Context, t *testing.T, server mysqlServer) {
	t.Helper()
	// "VmSize:  2345678 kB"
	fields := strings.Fields(inContainer(ctx, t, server, "grep", "VmSize", "/proc/1/status"))
	if len(fields) < 2 {
		t.Fatalf("no VmSize: %q", fields)
	}
	kib, err := strconv.ParseInt(fields[1], 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	limitMemory(ctx, t, server, kib<<10+100<<20)
}

func testMySQLPoolShortOfMemory(t *testing.T, image string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	const (
		knob  = "innodb_buffer_pool_size"
		mib   = 1 << 20
		chunk = 32 * mib
		// Each chunk may be a page short.
		slack = 16 << 10
	)
	// Chunks small enough that some are added before the memory runs out, and
	// large enough that a change of the pool is advised.
	server, root, tp := mysqlApplierOn(ctx, t, startMySQLWith(ctx, t, image,
		testcontainers.WithName("m7-pool-"+strings.ToLower(testPassword()[:8])),
		testcontainers.WithCmdArgs("--innodb-buffer-pool-size=512M", "--innodb-buffer-pool-chunk-size=32M",
			"--innodb-buffer-pool-instances=1")))
	execAll(ctx, t, root, `GRANT PERSIST_RO_VARIABLES_ADMIN ON *.* TO 'tuner'@'%'`)
	// Persisted too, or no size is certain to be kept after a restart.
	execAll(ctx, t, root, `SET PERSIST_ONLY innodb_buffer_pool_chunk_size = 33554432`,
		`SET PERSIST_ONLY innodb_buffer_pool_instances = 1`)
	others := mysqlPersisted(ctx, t, root)
	current, proposed := "512", "256"
	propose(t, func(engine.Config) []recommend.Recommendation {
		return []recommend.Recommendation{proposal(knob, current, proposed, "MB")}
	})
	holds := func(what string, size int64) {
		t.Helper()
		held := mysqlHeld(ctx, t, root)
		if v := mysqlValue(ctx, t, root, knob); v != strconv.FormatInt(size, 10) || held > size ||
			held < size-size/chunk*slack {
			t.Errorf("%s: the variable reads %s and the pool holds %d, want %d", what, v, held, size)
		}
	}
	// short checks that a command failed, saying what the pool holds, and that
	// the change is still to be rolled back.
	short := func(what, id, out string, err error) {
		t.Helper()
		held := mysqlHeld(ctx, t, root)
		t.Logf("%s: held %d, variable %s\n%s%v", what, held, mysqlValue(ctx, t, root, knob), out, err)
		if err == nil || !strings.Contains(out+err.Error(), "the pool holds "+strconv.FormatInt(held, 10)+" bytes") {
			t.Errorf("%s did not fail naming the %d bytes held: %v", what, held, err)
		}
		record, loadErr := change.Load(tp.dir, id)
		if loadErr != nil {
			t.Fatal(loadErr)
		}
		if status := entry(t, record, knob).Status; status == change.StatusRestored {
			t.Errorf("%s: the change is recorded as restored", what)
		}
	}
	rolledBack := func(what, id string) {
		t.Helper()
		out, err := tp.run(t, "rollback", id)
		t.Logf("%s:\n%s", what, out)
		if err != nil {
			t.Fatalf("%s: %v\n%s", what, err, out)
		}
		holds(what, 512*mib)
		if persisted := mysqlPersisted(ctx, t, root); persisted != others {
			t.Errorf("%s: persisted %s", what, persisted)
		}
	}

	record, _ := tp.yes(t)
	holds("after apply", 256*mib)
	if warnings := poolWarnings(ctx, t, tp); warnings != "" {
		t.Errorf("a healthy pool: %s", warnings)
	}
	// Taken after the shrink, which need not give address space back at once.
	shortOfMemory(ctx, t, server)
	out, err := tp.run(t, "rollback", record.ID)
	short("rollback short of memory", record.ID, out, err)
	if held := mysqlHeld(ctx, t, root); held >= 500*mib {
		t.Fatalf("the memory limit did not stop the resize: the pool holds %d", held)
	}
	// The size asked for is still the server's own, so setting it only shows it.
	execAll(ctx, t, root, `SET GLOBAL innodb_buffer_pool_size = 536870912`)
	held := mysqlHeld(ctx, t, root)
	if v := mysqlValue(ctx, t, root, knob); v != "536870912" || held >= 500*mib {
		t.Fatalf("the variable reads %s and the pool holds %d", v, held)
	}
	heldWarned(ctx, t, tp, held)
	out, err = tp.run(t, "rollback", record.ID)
	short("rollback again, still short of memory", record.ID, out, err)
	limitMemory(ctx, t, server, -1)
	rolledBack("rollback with memory", record.ID)

	current, proposed = "512", "1024"
	shortOfMemory(ctx, t, server)
	out, err = tp.apply(t, "--yes")
	_, id, found := strings.Cut(fmt.Sprint(out, err), "roll back with: tp-tuner rollback ")
	if !found {
		t.Fatalf("apply short of memory did not stop: %v\n%s", err, out)
	}
	id, _, _ = strings.Cut(id, "\n")
	short("apply short of memory", id, out, err)
	rolledBack("rollback of the apply that failed", id)
}
