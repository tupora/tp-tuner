// SPDX-License-Identifier: FSL-1.1-ALv2

package postgres

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/big"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"

	"github.com/tupora/tp-tuner/internal/engine"
)

type rows = []map[string]any

// canned answers queries by their exact SQL.
type canned struct {
	results map[string]rows
	errs    map[string]error
}

func (c *canned) Query(_ context.Context, sql string, _ ...any) ([]map[string]any, error) {
	if err := c.errs[sql]; err != nil {
		return nil, err
	}
	r, ok := c.results[sql]
	if !ok {
		return nil, fmt.Errorf("unexpected query: %s", sql)
	}
	return r, nil
}

const statementsView = `"public"."pg_stat_statements"`

// server returns canned rows for a PostgreSQL server of the given major
// version. Views that do not exist in that version have no rows, so querying
// them fails.
func server(major int) *canned {
	r := map[string]rows{
		versionSQL: {{"version_num": fmt.Sprint(major*10000 + 2), "version": fmt.Sprintf("%d.2 (Debian %d.2-1)", major, major)}},
		uptimeSQL:  {{"uptime_seconds": float64(3 * 24 * 3600)}},
		databaseSQL: {{
			"blks_hit": 900.0, "blks_read": 100.0, "temp_files": 2.0, "temp_bytes": 2048.0,
			"xact_commit": 10.0, "stats_age_seconds": 3600.0, "current_age_seconds": 3600.0,
			"oldest_age_seconds": 3600.0,
		}},
		statementsSchemaSQL: {{"schema": "public"}},
		processSQL:          {{"in_recovery": false, "started": "2026-01-01T00:00:00.000001Z"}},
		systemSQL:           {{"system_identifier": "7300000000000000001"}},
		fmt.Sprintf(statementsSQLFormat, statementsView):   {{"statements": 5.0, "calls": 50.0}},
		fmt.Sprintf(statementsProbeFormat, statementsView): {{"ok": int32(1)}},
		topologySQL: {{"in_recovery": false, "replicas": 2.0}},
		rolesSQL:    {{"pg_read_all_stats": true, "pg_read_all_settings": true}},
		managedSQL:  {},
		settingsSQL: {{"name": "shared_buffers", "setting": "16384", "unit": "8kB", "context": "postmaster", "min_val": "16", "max_val": "1073741823"}},
	}
	if major < 17 {
		r[bgwriterSQL] = rows{{"checkpoints_timed": 10.0, "checkpoints_req": 5.0}}
	} else {
		r[checkpointerSQL] = rows{{"num_timed": 10.0, "num_requested": 5.0}}
	}
	if major >= 14 {
		r[walSQL] = rows{{"wal_bytes": 1024.0}}
	}
	if major >= 16 {
		r[ioSQL] = rows{{"reads": 7.0}}
	}
	return &canned{results: r, errs: map[string]error{}}
}

func adapter(q querier) *Adapter {
	return &Adapter{q: q, host: "db.internal", now: func() time.Time { return time.Unix(0, 0) }}
}

func TestCollectByVersion(t *testing.T) {
	want := map[int][]string{
		13: {"pg_stat_database", "pg_stat_statements", "pg_stat_bgwriter"},
		14: {"pg_stat_database", "pg_stat_statements", "pg_stat_bgwriter", "pg_stat_wal"},
		15: {"pg_stat_database", "pg_stat_statements", "pg_stat_bgwriter", "pg_stat_wal"},
		16: {"pg_stat_database", "pg_stat_statements", "pg_stat_bgwriter", "pg_stat_wal", "pg_stat_io"},
		17: {"pg_stat_database", "pg_stat_statements", "pg_stat_checkpointer", "pg_stat_wal", "pg_stat_io"},
		18: {"pg_stat_database", "pg_stat_statements", "pg_stat_checkpointer", "pg_stat_wal", "pg_stat_io"},
	}
	for major, collectors := range want {
		t.Run(fmt.Sprintf("pg%d", major), func(t *testing.T) {
			snap, err := adapter(server(major)).Collect(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(snap.Collectors, collectors) {
				t.Errorf("collectors = %v, want %v", snap.Collectors, collectors)
			}
			if len(snap.Warnings) != 0 {
				t.Errorf("warnings = %v", snap.Warnings)
			}
			if snap.Metrics["pg_stat_database.blks_hit"] != 900 || snap.Uptime != 72*time.Hour || snap.Window != time.Hour {
				t.Errorf("snapshot = %+v", snap)
			}
		})
	}
}

func TestCollectWithoutStatementsExtension(t *testing.T) {
	q := server(16)
	q.results[statementsSchemaSQL] = rows{}
	snap, err := adapter(q).Collect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(snap.Collectors, "pg_stat_statements") || len(snap.Warnings) != 0 {
		t.Fatalf("collectors = %v, warnings = %v", snap.Collectors, snap.Warnings)
	}
}

func TestCollectFailures(t *testing.T) {
	q := server(16)
	q.errs[ioSQL] = errors.New("permission denied\ndetail")
	snap, err := adapter(q).Collect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Warnings) != 1 || snap.Warnings[0] != "could not read pg_stat_io: permission denied" {
		t.Fatalf("warnings = %v", snap.Warnings)
	}
	q.errs[databaseSQL] = errors.New("boom")
	if _, err := adapter(q).Collect(context.Background()); err == nil {
		t.Fatal("want error when pg_stat_database fails")
	}
}

func TestServerIdentity(t *testing.T) {
	ctx := context.Background()
	identify := func(q *canned) (engine.Identity, engine.Identity) {
		t.Helper()
		a := adapter(q)
		a.endpoint = "db.internal:5432"
		snap, err := a.Collect(ctx)
		if err != nil {
			t.Fatal(err)
		}
		info, err := a.Inspect(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return snap.Server, info.Server
	}
	want := engine.Identity{
		ID: "7300000000000000001", Endpoint: "db.internal:5432",
		Role: engine.RolePrimary, Instance: "2026-01-01T00:00:00.000001Z",
	}
	if collected, inspected := identify(server(16)); collected != want || inspected != want {
		t.Errorf("identity = %+v and %+v", collected, inspected)
	}

	q := server(16)
	q.results[processSQL] = rows{{"in_recovery": true, "started": want.Instance}}
	q.errs[systemSQL] = &pgconn.PgError{Code: "42501", Message: "permission denied for function pg_control_system"}
	want.ID, want.Role = "", engine.RoleReplica
	if collected, inspected := identify(q); collected != want || inspected != want {
		t.Errorf("identity without an ID = %+v and %+v", collected, inspected)
	}

	// Anything but a refusal by the server is a failure.
	q.errs[systemSQL] = errors.New("connection lost")
	if _, err := adapter(q).Collect(ctx); err == nil {
		t.Error("want an error")
	}
}

// A connection whose server stopped reading must not keep Close waiting.
func TestCloseIsBounded(t *testing.T) {
	old := closeTimeout
	closeTimeout = 10 * time.Millisecond
	t.Cleanup(func() { closeTimeout = old })
	a := &Adapter{close: func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	}}
	result := make(chan error, 1)
	go func() { result <- a.Close() }()
	select {
	case err := <-result:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Close = %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Close did not return")
	}
}

func TestEndpoint(t *testing.T) {
	for want, got := range map[string]string{
		"db.example.com:5432":      endpoint("DB.Example.com.", 5432),
		"[::1]:5433":               endpoint("::1", 5433),
		"/var/run/PostgreSQL:5432": endpoint("/var/run/PostgreSQL", 5432),
	} {
		if got != want {
			t.Errorf("endpoint = %s, want %s", got, want)
		}
	}
}

// fakeServer accepts connections that need no password and returns its port.
func fakeServer(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = conn.Close() }()
				backend := pgproto3.NewBackend(conn, conn)
				if _, err := backend.ReceiveStartupMessage(); err != nil {
					return
				}
				backend.Send(&pgproto3.AuthenticationOk{})
				backend.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
				if err := backend.Flush(); err == nil {
					_, _ = backend.Receive() // wait for the goodbye
				}
			}()
		}
	}()
	return listener.Addr().(*net.TCPAddr).Port
}

// The endpoint names the host that answered, not the list the target names.
func TestOpenRecordsTheConnectedEndpoint(t *testing.T) {
	isolatePGEnv(t)
	port := fakeServer(t)
	a, err := Open(context.Background(), engine.Params{
		// Nothing listens on the first host, a socket directory.
		Host: t.TempDir() + ",127.0.0.1", Port: port, User: "u", SSLMode: "disable",
	})
	if err != nil {
		t.Fatal(err)
	}
	opened := a.(*Adapter)
	defer func() { _ = opened.Close() }()
	if want := fmt.Sprintf("127.0.0.1:%d", port); opened.endpoint != want {
		t.Errorf("endpoint = %q, want %q", opened.endpoint, want)
	}
}

func TestOldVersionRejected(t *testing.T) {
	a := adapter(server(12))
	ctx := context.Background()
	_, inspectErr := a.Inspect(ctx)
	_, collectErr := a.Collect(ctx)
	_, configErr := a.CurrentConfig(ctx)
	for _, err := range []error{inspectErr, collectErr, configErr} {
		if err == nil || !strings.Contains(err.Error(), "13 or later") {
			t.Errorf("err = %v", err)
		}
	}
}

func TestCurrentConfig(t *testing.T) {
	c, err := adapter(server(15)).CurrentConfig(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := engine.Setting{Value: "16384", Unit: "8kB", Context: "postmaster", Min: "16", Max: "1073741823"}
	if c.Settings["shared_buffers"] != want {
		t.Fatalf("setting = %+v", c.Settings["shared_buffers"])
	}
}

func TestInspect(t *testing.T) {
	got, err := adapter(server(16)).Inspect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got.Version != "16.2" || got.Topology != (engine.Topology{Role: "primary", Replicas: 2}) ||
		got.ManagedService != "" || len(got.MissingPrivileges) != 0 || got.Uptime != 72*time.Hour {
		t.Fatalf("Inspect = %+v", got)
	}
}

func TestInspectMissingPrivilegesAndManaged(t *testing.T) {
	q := server(16)
	q.results[rolesSQL] = rows{{"pg_read_all_stats": false, "pg_read_all_settings": false}}
	q.results[statementsSchemaSQL] = rows{}
	q.results[topologySQL] = rows{{"in_recovery": true, "replicas": 0.0}}
	q.results[managedSQL] = rows{{"name": "rds.extensions"}}
	got, err := adapter(q).Inspect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, p := range got.MissingPrivileges {
		names = append(names, p.Name)
	}
	if !slices.Equal(names, []string{"pg_read_all_stats", "pg_read_all_settings", "pg_stat_statements"}) {
		t.Errorf("missing = %v", names)
	}
	if got.Topology.Role != "replica" || got.ManagedService != "Amazon RDS/Aurora" {
		t.Errorf("Inspect = %+v", got)
	}

	q = server(16)
	q.errs[fmt.Sprintf(statementsProbeFormat, statementsView)] = errors.New("must be loaded via shared_preload_libraries")
	got, err = adapter(q).Inspect(context.Background())
	if err != nil || len(got.MissingPrivileges) != 1 || got.MissingPrivileges[0].Name != "pg_stat_statements" {
		t.Fatalf("Inspect = %+v, %v", got, err)
	}
}

func TestDetectManaged(t *testing.T) {
	cases := []struct {
		settings []string
		host     string
		want     string
	}{
		{host: "x.abc.us-east-1.rds.amazonaws.com", want: "Amazon RDS/Aurora"},
		{host: "x.postgres.database.azure.com.", want: "Azure Database for PostgreSQL"},
		{settings: []string{"cloudsql.iam_authentication"}, host: "10.0.0.1", want: "Google Cloud SQL"},
		{settings: []string{"azure.extensions"}, want: "Azure Database for PostgreSQL"},
		{host: "rds.amazonaws.com.example.org"},
	}
	for _, c := range cases {
		if got := detectManaged(c.settings, c.host); got != c.want {
			t.Errorf("detectManaged(%v, %q) = %q, want %q", c.settings, c.host, got, c.want)
		}
	}
}

func TestConnStringOmitsPassword(t *testing.T) {
	got := connString(engine.Params{Host: "h", Port: 5433, User: "o'brien", Database: "d", SSLMode: "require", Password: "hunter2"})
	want := `host='h' port='5433' user='o\'brien' dbname='d' sslmode='require'`
	if got != want {
		t.Fatalf("connString = %s", got)
	}
}

// isolatePGEnv keeps the developer's libpq environment and files out of a test.
func isolatePGEnv(t *testing.T) {
	t.Helper()
	// pgx ignores empty environment settings.
	for _, name := range []string{"PGHOST", "PGPORT", "PGSSLMODE", "PGSSLROOTCERT", "PGSERVICE", "PGPASSWORD"} {
		t.Setenv(name, "")
	}
	t.Setenv("HOME", t.TempDir())
}

// tlsModes describes each connection attempt of cfg as "tls" or "plain".
func tlsModes(cfg *pgx.ConnConfig) []string {
	mode := func(c *tls.Config) string {
		if c == nil {
			return "plain"
		}
		return "tls"
	}
	modes := []string{mode(cfg.TLSConfig)}
	for _, f := range cfg.Fallbacks {
		modes = append(modes, mode(f.TLSConfig))
	}
	return modes
}

func TestConnConfigTLS(t *testing.T) {
	prefer := []string{"tls", "plain"}
	require := []string{"tls"}
	disable := []string{"plain"}
	cases := []struct {
		name      string
		host      string
		sslmode   string
		pgHost    string
		pgSSLMode string
		want      []string
	}{
		{name: "remote name", host: "db.example.com", want: require},
		{name: "remote address", host: "10.0.0.5", want: require},
		{name: "remote from PGHOST", pgHost: "db.example.com", want: require},
		{name: "remote in a host list", host: "localhost,db.example.com", want: []string{"tls", "tls"}},
		{name: "localhost", host: "localhost", want: prefer},
		{name: "loopback", host: "127.0.0.1", want: prefer},
		{name: "unix socket", host: "/var/run/postgresql", want: disable},
		{name: "local from PGHOST", pgHost: "127.0.0.1", want: prefer},
		{name: "explicit disable", host: "db.example.com", sslmode: "disable", want: disable},
		{name: "explicit prefer", host: "db.example.com", sslmode: "prefer", want: prefer},
		{name: "PGSSLMODE disable", host: "db.example.com", pgSSLMode: "disable", want: require},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			isolatePGEnv(t)
			t.Setenv("PGHOST", c.pgHost)
			t.Setenv("PGSSLMODE", c.pgSSLMode)
			cfg, err := connConfig(engine.Params{Host: c.host, User: "u", SSLMode: c.sslmode})
			if err != nil {
				t.Fatal(err)
			}
			if got := tlsModes(cfg); !slices.Equal(got, c.want) {
				t.Errorf("attempts = %v, want %v", got, c.want)
			}
		})
	}
}

func TestConnConfigKeepsStricterEnvironmentMode(t *testing.T) {
	isolatePGEnv(t)
	t.Setenv("PGSSLMODE", "verify-full")
	cfg, err := connConfig(engine.Params{Host: "db.example.com", User: "u"})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.TLSConfig == nil || cfg.TLSConfig.InsecureSkipVerify || cfg.TLSConfig.ServerName != "db.example.com" {
		t.Fatalf("TLS config = %+v, want full verification", cfg.TLSConfig)
	}
}

func TestOpenServerWithoutTLS(t *testing.T) {
	isolatePGEnv(t)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	// Answer the TLS request with "N", as a server without TLS does.
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		if _, err := io.ReadFull(conn, make([]byte, 8)); err == nil {
			_, _ = conn.Write([]byte("N"))
		}
	}()

	port := listener.Addr().(*net.TCPAddr).Port
	_, err = Open(context.Background(), engine.Params{
		Host: "127.0.0.1", Port: port, User: "u", SSLMode: "require", Password: "hunter2",
	})
	if err == nil {
		t.Fatal("want error")
	}
	for _, want := range []string{"does not offer TLS", "sslmode: disable"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("err = %v, want %q", err, want)
		}
	}
	if strings.Contains(err.Error(), "hunter2") {
		t.Errorf("error contains the password: %v", err)
	}
}

// Each statistics view is reset on its own, so each reports its own window.
func TestCollectSourceWindows(t *testing.T) {
	for major, views := range map[int]map[string]string{
		14: {"pg_stat_bgwriter": bgwriterSQL, "pg_stat_wal": walSQL},
		17: {"pg_stat_checkpointer": checkpointerSQL, "pg_stat_wal": walSQL, "pg_stat_io": ioSQL},
	} {
		q := server(major)
		want := map[string]time.Duration{"pg_stat_database": time.Hour}
		age := 2 * time.Hour
		for view, sql := range views {
			if !strings.Contains(sql, "stats_reset") {
				t.Errorf("%s: query does not read stats_reset", view)
			}
			q.results[sql][0]["stats_age_seconds"] = age.Seconds()
			want[view] = age
			age += time.Hour
		}
		snap, err := adapter(q).Collect(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if !maps.Equal(snap.Windows, want) {
			t.Errorf("pg%d: windows = %v, want %v", major, snap.Windows, want)
		}
		for view := range views {
			if _, ok := snap.Metrics[view+".stats_age_seconds"]; ok {
				t.Errorf("pg%d: %s window is reported as a metric", major, view)
			}
		}
	}
}

// The database counters are summed over all databases, so their window is not
// the current database's. Only the latter covers the whole snapshot.
func TestCollectDatabaseWindows(t *testing.T) {
	q := server(17)
	q.results[databaseSQL][0]["stats_age_seconds"] = 0.0
	q.results[databaseSQL][0]["current_age_seconds"] = (90 * time.Hour).Seconds()
	q.results[databaseSQL][0]["oldest_age_seconds"] = (100 * time.Hour).Seconds()
	snap, err := adapter(q).Collect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if age, ok := snap.Windows["pg_stat_database"]; !ok || age != 0 || snap.Window != 90*time.Hour {
		t.Errorf("window = %v, database window = %v (%v)", snap.Window, age, ok)
	}
	if age := snap.OldestWindows["pg_stat_database"]; age != 100*time.Hour {
		t.Errorf("oldest database window = %v", age)
	}
	if _, ok := snap.Metrics["pg_stat_database.oldest_age_seconds"]; ok {
		t.Error("the oldest database window is reported as a metric")
	}
	if _, ok := snap.Metrics["pg_stat_database.current_age_seconds"]; ok {
		t.Error("the current database window is reported as a metric")
	}
}

// rejectingServer listens without TLS and fails every startup with the given
// SQLSTATE, as a local server does for a wrong password or database.
func rejectingServer(t *testing.T, code, message string) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	serve := func(conn net.Conn) {
		defer func() { _ = conn.Close() }()
		head := make([]byte, 8)
		if _, err := io.ReadFull(conn, head); err != nil {
			return
		}
		if binary.BigEndian.Uint32(head[4:]) == 80877103 { // SSLRequest
			_, _ = conn.Write([]byte("N"))
			return
		}
		rest := int64(binary.BigEndian.Uint32(head)) - int64(len(head))
		if _, err := io.CopyN(io.Discard, conn, rest); err != nil {
			return
		}
		body := "SFATAL\x00C" + code + "\x00M" + message + "\x00\x00"
		reply := binary.BigEndian.AppendUint32([]byte("E"), uint32(len(body)+4))
		_, _ = conn.Write(append(reply, body...))
	}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go serve(conn)
		}
	}()
	return listener.Addr().(*net.TCPAddr).Port
}

// The TLS attempt of sslmode=prefer also fails on such a server, but it is not
// why the connection failed.
func TestOpenLeadsWithTheRealCause(t *testing.T) {
	for code, message := range map[string]string{
		"28P01": `password authentication failed for user "u"`,
		"3D000": `database "nope" does not exist`,
	} {
		isolatePGEnv(t)
		_, err := Open(context.Background(), engine.Params{
			Host: "127.0.0.1", Port: rejectingServer(t, code, message), User: "u",
		})
		if err == nil {
			t.Fatal("want error")
		}
		headline, _, _ := strings.Cut(err.Error(), "\n")
		if !strings.Contains(headline, message) || strings.Contains(headline, "TLS") {
			t.Errorf("headline = %q, want %q", headline, message)
		}
		if strings.Contains(err.Error(), "does not offer TLS") {
			t.Errorf("err = %v, want no TLS hint", err)
		}
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != code {
			t.Errorf("PgError = %v", pgErr)
		}
	}
}

// Crash recovery stamps every cluster-wide view at one moment and leaves the
// databases without stats_reset.
func TestCollectAfterCrashRecovery(t *testing.T) {
	const moment = 1.7e9
	young, old := time.Minute, 48*time.Hour
	for _, tc := range []struct {
		name             string
		age              time.Duration
		walMoment        float64
		database         time.Duration
		wantDB, wantThis time.Duration
	}{
		{name: "one young moment", age: young, walMoment: moment, wantDB: young, wantThis: young},
		{name: "one view reset by hand", age: young, walMoment: moment + 0.000002},
		{name: "one old moment", age: old, walMoment: moment},
		{name: "database starts known", age: young, walMoment: moment, database: time.Second,
			wantDB: time.Second, wantThis: time.Second},
	} {
		q := server(17)
		q.results[databaseSQL][0]["stats_age_seconds"] = tc.database.Seconds()
		q.results[databaseSQL][0]["current_age_seconds"] = tc.database.Seconds()
		for sql, at := range map[string]float64{checkpointerSQL: moment, walSQL: tc.walMoment, ioSQL: moment} {
			q.results[sql][0]["stats_age_seconds"] = tc.age.Seconds()
			q.results[sql][0]["reset_at"] = at
		}
		snap, err := adapter(q).Collect(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if got := snap.Windows["pg_stat_database"]; got != tc.wantDB || snap.Window != tc.wantThis {
			t.Errorf("%s: database window = %v and %v, want %v and %v", tc.name, got, snap.Window, tc.wantDB, tc.wantThis)
		}
		if _, ok := snap.Metrics["pg_stat_wal.reset_at"]; ok {
			t.Errorf("%s: the reset moment is reported as a metric", tc.name)
		}
	}
	for _, sql := range []string{bgwriterSQL, checkpointerSQL, walSQL, ioSQL} {
		if !strings.Contains(sql, "AS reset_at") {
			t.Errorf("query does not read the reset moment: %s", sql)
		}
	}

	// One view says nothing about what the others share.
	q := server(15)
	q.results[bgwriterSQL][0]["stats_age_seconds"] = young.Seconds()
	q.results[bgwriterSQL][0]["reset_at"] = moment
	q.results[databaseSQL][0]["stats_age_seconds"] = 0.0
	snap, err := adapter(q).Collect(context.Background())
	if err != nil || snap.Windows["pg_stat_database"] != 0 {
		t.Errorf("single view: database window = %v, %v", snap.Windows["pg_stat_database"], err)
	}
}

// On 15 a role that has INHERIT is blocked by the group it is a member
// through, so changing its attribute would do nothing.
func TestInspectRoleNotInheritedThroughGroup(t *testing.T) {
	q := server(15)
	q.results[rolesSQL] = rows{{
		"pg_read_all_stats": false, "pg_read_all_stats_member": true,
		"pg_read_all_settings": true, "pg_read_all_settings_member": true,
		"inherits": true,
	}}
	got, err := adapter(q).Inspect(context.Background())
	if err != nil || len(got.MissingPrivileges) != 1 {
		t.Fatalf("Inspect = %+v, %v", got, err)
	}
	if d := got.MissingPrivileges[0].Detail; !strings.HasSuffix(d, "run GRANT pg_monitor TO <tuning role>") {
		t.Errorf("detail = %q", d)
	}
}

func TestInspectRoleNotInherited(t *testing.T) {
	for major, fix := range map[int]string{
		15: "ALTER ROLE <tuning role> INHERIT",
		16: "GRANT pg_monitor TO <tuning role> WITH INHERIT TRUE",
		18: "GRANT pg_monitor TO <tuning role> WITH INHERIT TRUE",
	} {
		q := server(major)
		q.results[rolesSQL] = rows{{
			"pg_read_all_stats": false, "pg_read_all_stats_member": true,
			"pg_read_all_settings": false, "pg_read_all_settings_member": false,
		}}
		got, err := adapter(q).Inspect(context.Background())
		if err != nil || len(got.MissingPrivileges) != 2 {
			t.Fatalf("Inspect = %+v, %v", got, err)
		}
		if d := got.MissingPrivileges[0].Detail; !strings.Contains(d, "does not inherit") || !strings.Contains(d, fix) {
			t.Errorf("pg%d: member detail = %q, want %q", major, d, fix)
		}
		if d := got.MissingPrivileges[1].Detail; !strings.Contains(d, "GRANT pg_monitor to the tuning role") || strings.Contains(d, "inherit") {
			t.Errorf("pg%d: plain role detail = %q", major, d)
		}
	}
}

type rejection struct{ code, message string }

// splitServer offers TLS and rejects the startup of TLS and plaintext
// connections differently, as a server does with hostssl and hostnossl rules.
func splitServer(t *testing.T, overTLS, plain rejection) int {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	config := &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	// startup reads one startup packet and returns its protocol code.
	startup := func(r io.Reader) (uint32, bool) {
		head := make([]byte, 8)
		if _, err := io.ReadFull(r, head); err != nil {
			return 0, false
		}
		rest := int64(binary.BigEndian.Uint32(head)) - int64(len(head))
		_, err := io.CopyN(io.Discard, r, rest)
		return binary.BigEndian.Uint32(head[4:]), err == nil
	}
	serve := func(conn net.Conn) {
		defer func() { _ = conn.Close() }()
		code, ok := startup(conn)
		reply := plain
		if ok && code == 80877103 { // SSLRequest
			_, _ = conn.Write([]byte("S"))
			conn, reply = tls.Server(conn, config), overTLS
			_, ok = startup(conn)
		}
		if !ok {
			return
		}
		body := "SFATAL\x00C" + reply.code + "\x00M" + reply.message + "\x00\x00"
		_, _ = conn.Write(append(binary.BigEndian.AppendUint32([]byte("E"), uint32(len(body)+4)), body...))
	}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go serve(conn)
		}
	}()
	return listener.Addr().(*net.TCPAddr).Port
}

// A missing pg_hba.conf entry for one kind of connection is not why the other
// kind failed.
func TestOpenLeadsWithTheMoreSpecificServerError(t *testing.T) {
	noEntry := rejection{"28000", `no pg_hba.conf entry for host "127.0.0.1", user "u"`}
	rejected := rejection{"28000", `pg_hba.conf rejects connection for host "127.0.0.1"`}
	noRole := rejection{"28000", `role "u" does not exist`}
	busy := rejection{"53300", "sorry, too many clients already"}
	for _, tc := range []struct {
		name           string
		overTLS, plain rejection
		want           rejection
	}{
		{"hostssl only", busy, noEntry, busy},
		{"hostssl only, same code", noRole, noEntry, noRole},
		{"hostssl with a reject line", busy, rejected, busy},
		{"hostnossl only", noEntry, busy, busy},
		{"hostnossl only, same code", noEntry, noRole, noRole},
		{"no entry for either", noEntry, noEntry, noEntry},
	} {
		isolatePGEnv(t)
		_, err := Open(context.Background(), engine.Params{
			Host: "127.0.0.1", Port: splitServer(t, tc.overTLS, tc.plain), User: "u",
		})
		if err == nil {
			t.Fatal("want error")
		}
		headline, _, _ := strings.Cut(err.Error(), "\n")
		if !strings.Contains(headline, tc.want.message) {
			t.Errorf("%s: headline = %q, want %q", tc.name, headline, tc.want.message)
		}
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Message != tc.want.message {
			t.Errorf("%s: PgError = %v", tc.name, pgErr)
		}
	}
}

// A server that answered outranks one that refused TLS or could not be
// dialled, wherever it is in the host list.
func TestOpenLeadsWithAServerErrorOverOtherHosts(t *testing.T) {
	busy := rejection{"53300", "sorry, too many clients already"}
	for name, hosts := range map[string]func(plainOnly, answering int) (string, []int){
		"refused TLS first": func(p, a int) (string, []int) { return "127.0.0.1,127.0.0.1", []int{p, a} },
		"refused TLS last":  func(p, a int) (string, []int) { return "127.0.0.1,127.0.0.1", []int{a, p} },
		"dead address last": func(_, a int) (string, []int) { return "127.0.0.1,/nonexistent", []int{a, a} },
	} {
		isolatePGEnv(t)
		host, ports := hosts(rejectingServer(t, "28P01", "unused"), splitServer(t, busy, busy))
		t.Setenv("PGPORT", fmt.Sprintf("%d,%d", ports[0], ports[1]))
		_, err := Open(context.Background(), engine.Params{Host: host, User: "u", SSLMode: "require"})
		if err == nil {
			t.Fatal("want error")
		}
		headline, _, _ := strings.Cut(err.Error(), "\n")
		if !strings.Contains(headline, busy.message) || strings.Contains(err.Error(), "does not offer TLS") {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

// A later address that cannot be reached says nothing about the server that
// refused TLS.
func TestOpenKeepsTLSHintWhenALaterHostIsUnreachable(t *testing.T) {
	isolatePGEnv(t)
	_, err := Open(context.Background(), engine.Params{
		Host: "127.0.0.1,/nonexistent", Port: rejectingServer(t, "28P01", "unused"), User: "u", SSLMode: "require",
	})
	if err == nil {
		t.Fatal("want error")
	}
	headline, _, _ := strings.Cut(err.Error(), "\n")
	if !strings.Contains(headline, "does not offer TLS") {
		t.Errorf("headline = %q, want the TLS hint", headline)
	}
}
