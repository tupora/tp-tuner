// SPDX-License-Identifier: FSL-1.1-ALv2

//go:build integration

package integration

import (
	"context"
	"crypto/rand"
	"database/sql"
	"io"
	"net"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/testcontainers/testcontainers-go"

	"github.com/tupora/tp-tuner/internal/config"
	"github.com/tupora/tp-tuner/internal/engine"
	"github.com/tupora/tp-tuner/internal/recommend"
	"github.com/tupora/tp-tuner/internal/store"
)

// frontend is one address in front of changing servers, as a virtual IP or a
// DNS name is.
type frontend struct {
	target  config.Target
	backend atomic.Value // the address new connections go to
	store   string       // the snapshots taken through it
}

func newFrontend(ctx context.Context, t *testing.T, server mysqlServer) *frontend {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	f := &frontend{target: server.loopbackTarget(ctx, t), store: filepath.Join(t.TempDir(), "snapshots.db")}
	f.target.Port = l.Addr().(*net.TCPAddr).Port
	f.point(ctx, t, server)
	go func() {
		for {
			client, err := l.Accept()
			if err != nil {
				return
			}
			go f.forward(client)
		}
	}()
	return f
}

// point sends new connections to server.
func (f *frontend) point(ctx context.Context, t *testing.T, server mysqlServer) {
	t.Helper()
	target := server.loopbackTarget(ctx, t)
	f.backend.Store(net.JoinHostPort(target.Host, strconv.Itoa(target.Port)))
}

func (f *frontend) forward(client net.Conn) {
	defer func() { _ = client.Close() }()
	server, err := net.Dial("tcp", f.backend.Load().(string))
	if err != nil {
		return
	}
	go func() {
		_, _ = io.Copy(server, client)
		_ = server.Close()
	}()
	_, _ = io.Copy(client, server)
}

func (f *frontend) run(ctx context.Context, t *testing.T, password string, args ...string) string {
	t.Helper()
	out, err := runWithStore(ctx, t, f.target, password, f.store, args...)
	if err != nil {
		t.Fatalf("%v: %v\n%s", args, err, out)
	}
	return out
}

// collect takes a snapshot at once and another a second later.
func (f *frontend) collect(ctx context.Context, t *testing.T, password string) {
	t.Helper()
	f.run(ctx, t, password, "collect", "it", "--interval", "1s", "--duration", "1s")
}

func (f *frontend) recommend(ctx context.Context, t *testing.T, password string) recommend.Report {
	t.Helper()
	report := decodeReport(t, f.run(ctx, t, password, "recommend", "it", "--source", "snapshots",
		"--ram", "8GB", "--cpus", "4", "--storage", "ssd", "--format", "json"))
	t.Logf("warnings: %q", report.Warnings)
	return report
}

// spillTable creates the few rows mysqlSpill needs.
func spillTable(ctx context.Context, t *testing.T, conn *sql.Conn) {
	t.Helper()
	execAll(ctx, t, conn,
		`CREATE TABLE app.items (id INT AUTO_INCREMENT PRIMARY KEY, grp INT NOT NULL, body VARCHAR(255) NOT NULL)`,
		`INSERT INTO app.items (grp, body) VALUES (1, REPEAT(MD5(RAND()), 6))`)
	for range 12 {
		execAll(ctx, t, conn,
			`INSERT INTO app.items (grp, body) SELECT FLOOR(RAND() * 1000), REPEAT(MD5(RAND()), 6) FROM app.items`)
	}
}

// After a restart the server dates a value kept by SET PERSIST_ONLY like one
// kept by SET PERSIST. The snapshots tell which was in effect before it.
func TestMySQLPersistedAcrossRestart(t *testing.T) {
	t.Parallel()
	for _, image := range mysqlImages {
		for statement, raised := range map[string]bool{"PERSIST": true, "PERSIST_ONLY": false} {
			t.Run(image+"/"+statement, func(t *testing.T) {
				t.Parallel()
				ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
				defer cancel()
				server := startMySQL(ctx, t, image)
				conn := server.root(ctx, t)
				spillTable(ctx, t, conn)
				execAll(ctx, t, conn, `SET `+statement+` tmp_table_size = 33554432`)

				address := newFrontend(ctx, t, server)
				address.collect(ctx, t, server.password)
				mysqlSpill(ctx, t, conn)
				// Long enough to be told apart from the restart.
				time.Sleep(10 * time.Second)
				address.collect(ctx, t, server.password)

				stop := time.Minute
				if err := server.container.Stop(ctx, &stop); err != nil {
					t.Fatal(err)
				}
				if err := server.container.Start(ctx); err != nil {
					t.Fatal(err)
				}
				// The log line that says ready is still there from the first start.
				for deadline := time.Now().Add(time.Minute); ; time.Sleep(500 * time.Millisecond) {
					db, conn, err := server.connect(ctx, t, "preferred")
					if err == nil {
						_, _ = conn.Close(), db.Close()
						break
					}
					if time.Now().After(deadline) {
						t.Fatal(err)
					}
				}
				if got := queryString(ctx, t, server.root(ctx, t), `SELECT @@global.tmp_table_size`); got != "33554432" {
					t.Fatalf("tmp_table_size = %s after the restart", got)
				}
				// Docker maps another port.
				address.point(ctx, t, server)
				address.collect(ctx, t, server.password)

				report := address.recommend(ctx, t, server.password)
				if !warned(report, "1 with a server restart") {
					t.Error("the restart was not seen")
				}
				if r, ok := find(report, "tmp_table_size"); ok != raised {
					t.Errorf("raised = %v, want %v: %+v", ok, raised, r)
				}
				if warned(report, "tmp_table_size: in effect since ") == raised || warned(report, "tmp_table_size: set") {
					t.Errorf("warnings = %q", report.Warnings)
				}
			})
		}
	}
}

// hold opens sessions that stay open until release is called or the test ends.
func hold(ctx context.Context, t *testing.T, server mysqlServer, sessions int) (release func()) {
	t.Helper()
	db, first, err := server.connect(ctx, t, "preferred")
	if err != nil {
		t.Fatal(err)
	}
	// Closed sessions are not kept, so that releasing them disconnects.
	db.SetMaxIdleConns(0)
	conns := []*sql.Conn{first}
	release = func() {
		for _, conn := range conns {
			_ = conn.Close()
		}
		_ = db.Close()
	}
	t.Cleanup(release)
	for len(conns) < sessions {
		conn, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		conns = append(conns, conn)
	}
	return release
}

// Connections that are held open need a thread each, which no cache avoids.
// Once they are gone, they must not hide the short ones that follow.
func TestMySQLThreadCacheHeldAndChurn(t *testing.T) {
	t.Parallel()
	const knob = "thread_cache_size"
	// Enough that taking off the peak once for each of the two runs would leave
	// nothing of the threads the short connections create.
	const held = 200
	for _, image := range mysqlImages {
		t.Run(image, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
			defer cancel()
			server := startMySQL(ctx, t, image, "--thread-cache-size=2", "--max-connections=300")

			address := newFrontend(ctx, t, server)
			address.collect(ctx, t, server.password)
			release := hold(ctx, t, server, held)
			address.collect(ctx, t, server.password)
			if r, ok := find(address.recommend(ctx, t, server.password), knob); ok {
				t.Errorf("raised for held connections: %+v", r)
			}

			release()
			// A restart moves the server start by at least the uptime, and
			// within 5 seconds it counts as a statistics reset.
			waitUptimeAtLeast(ctx, t, server.root(ctx, t), 15)
			restart(ctx, t, server)
			// Docker maps another port.
			address.point(ctx, t, server)
			hold(ctx, t, server, 5)
			address.collect(ctx, t, server.password)
			churn(ctx, t, server, 12, 17)
			address.collect(ctx, t, server.password)

			report := address.recommend(ctx, t, server.password)
			if !warned(report, "1 with a server restart") {
				t.Error("the restart was not seen")
			}
			r, ok := find(report, knob)
			if !ok || r.Current != "2" || r.Recommended != "4" {
				t.Fatalf("churn after the held phase: %+v", r)
			}
			created := evidence(t, report, "status.Threads_created")
			connections := evidence(t, report, "status.Connections")
			peak := evidence(t, report, "status.Threads_connected")
			t.Logf("created %v, connections %v, highest connected %v", created, connections, peak)
			// Otherwise taking off the peak of both runs would raise it too.
			if created-2*peak >= 0.05*connections {
				t.Errorf("the held phase is too small to hide the churn behind it")
			}
		})
	}
}

// A replica takes over the address of its primary. Its history goes on, without
// the jump between the counters of the two servers.
func TestMySQLFailover(t *testing.T) {
	t.Parallel()
	for _, image := range mysqlImages {
		t.Run(image, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
			defer cancel()
			first, second := replicatedPair(ctx, t, image)
			oldConn, newConn := first.root(ctx, t), second.root(ctx, t)
			spillTable(ctx, t, oldConn)

			address := newFrontend(ctx, t, first)
			address.collect(ctx, t, first.password)
			mysqlSpill(ctx, t, oldConn)
			address.collect(ctx, t, first.password)

			executed := queryString(ctx, t, oldConn, `SELECT @@global.gtid_executed`)
			if got := queryString(ctx, t, newConn, `SELECT WAIT_FOR_EXECUTED_GTID_SET('`+executed+`', 60)`); got != "0" {
				t.Fatalf("the replica did not catch up: %s", got)
			}
			// What the new primary does itself, which the old one never sees.
			execAll(ctx, t, newConn, `STOP REPLICA`, `RESET REPLICA ALL`, `CREATE TABLE app.after_failover (id INT PRIMARY KEY)`)
			address.point(ctx, t, second)

			// Without a snapshot of its own the server may be a mere copy.
			out, err := runWithStore(ctx, t, address.target, second.password, address.store, "recommend", "it",
				"--source", "snapshots", "--ram", "8GB", "--cpus", "4")
			if err == nil || !strings.Contains(err.Error(), "belong to another server") {
				t.Errorf("no snapshot of the new primary yet: %v\n%s", err, out)
			}
			address.collect(ctx, t, second.password)
			mysqlSpill(ctx, t, newConn)
			address.collect(ctx, t, second.password)
			report := address.recommend(ctx, t, second.password)
			if !warned(report, "4 of 8 snapshot(s) are of an earlier primary at this address") ||
				!warned(report, "1 with a server restart") || warned(report, "left out") {
				t.Errorf("warnings = %q", report.Warnings)
			}

			const spilled = "status.Created_tmp_disk_tables"
			s, err := store.Open(address.store)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = s.Close() }()
			series, err := s.Source("it").Series(ctx, time.Time{}, time.Time{})
			if err != nil {
				t.Fatal(err)
			}
			low, high := map[string]float64{}, map[string]float64{}
			for _, sample := range series.Samples {
				if sample.Server.Role != engine.RolePrimary {
					t.Errorf("snapshot of a %s", sample.Server.Role)
				}
				if _, ok := low[sample.Server.ID]; !ok {
					low[sample.Server.ID] = sample.Metrics[spilled]
				}
				high[sample.Server.ID] = sample.Metrics[spilled]
			}
			want := 0.0
			for id := range low {
				t.Logf("%s: %s from %v to %v", id, spilled, low[id], high[id])
				want += high[id] - low[id]
			}
			if got := evidence(t, report, spilled); len(low) != 2 || got != want {
				t.Errorf("%s = %v from %d servers, want %v", spilled, got, len(low), want)
			}

			// The old primary has none of the new one's transactions, so to it
			// those snapshots are another server's.
			address.point(ctx, t, first)
			if report := address.recommend(ctx, t, first.password); !warned(report, "left out ") ||
				!warned(report, "different server ID") || warned(report, "earlier primary") {
				t.Errorf("back on the old primary: warnings = %q", report.Warnings)
			}

			// A replica for a while and then a primary again. A source set
			// but never started is enough for the role to change.
			changed := newFrontend(ctx, t, second)
			changed.collect(ctx, t, second.password)
			execAll(ctx, t, newConn, `CHANGE REPLICATION SOURCE TO SOURCE_HOST='127.0.0.1'`)
			changed.collect(ctx, t, second.password)
			execAll(ctx, t, newConn, `RESET REPLICA ALL`)
			changed.collect(ctx, t, second.password)
			if report := changed.recommend(ctx, t, second.password); !warned(report, "1 with a role change") {
				t.Errorf("across a role change: warnings = %q", report.Warnings)
			}
		})
	}
}

// replicatedPair starts a primary and its replica, using GTIDs.
func replicatedPair(ctx context.Context, t *testing.T, image string) (primary, replica mysqlServer) {
	t.Helper()
	nw := newNetwork(ctx, t)
	node := func(name, id string) mysqlServer {
		return startMySQLWith(ctx, t, image, onNetwork(nw, name), testcontainers.WithCmdArgs(
			"--server-id="+id, "--gtid-mode=ON", "--enforce-gtid-consistency=ON"))
	}
	primary, replica = node("primary", "1"), node("replica", "2")
	source, target := primary.root(ctx, t), replica.root(ctx, t)
	password := rand.Text()
	execAll(ctx, t, source,
		`CREATE USER 'repl'@'%' IDENTIFIED BY '`+password+`'`,
		`GRANT REPLICATION SLAVE ON *.* TO 'repl'@'%'`)
	// What the primary did so far, the replica's own setup did too.
	executed := queryString(ctx, t, source, `SELECT @@global.gtid_executed`)
	execAll(ctx, t, target,
		`SET @@global.gtid_purged = '+`+executed+`'`,
		`CHANGE REPLICATION SOURCE TO SOURCE_HOST='primary', SOURCE_USER='repl', SOURCE_PASSWORD='`+
			password+`', SOURCE_AUTO_POSITION=1, GET_SOURCE_PUBLIC_KEY=1`,
		`START REPLICA`)
	eventually(ctx, t, target, `SELECT SERVICE_STATE FROM performance_schema.replication_connection_status`, "ON")
	return primary, replica
}
