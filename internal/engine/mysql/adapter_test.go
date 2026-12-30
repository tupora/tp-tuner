// SPDX-License-Identifier: FSL-1.1-ALv2

package mysql

import (
	"context"
	"errors"
	"fmt"
	mysqldriver "github.com/go-sql-driver/mysql"
	"github.com/tupora/tp-tuner/internal/hostinfo"
	"github.com/tupora/tp-tuner/internal/knobs"
	"github.com/tupora/tp-tuner/internal/rules"
	"maps"
	"net"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tupora/tp-tuner/internal/engine"
	"github.com/tupora/tp-tuner/internal/safety"
)

type rows = []map[string]any

// errDenied is how the server refuses a query for lack of a privilege.
var errDenied error = &mysqldriver.MySQLError{Number: 1142, Message: "command denied"}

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

const serverUUID = "3e11fa47-71ca-11e1-9e33-c80aa9429562"

func variable(name, value string) map[string]any {
	return map[string]any{"Variable_name": name, "Value": value}
}

// server returns canned rows for a MySQL server of the given version. Sources
// that do not exist in that version have no rows, so querying them fails.
func server(version string) *canned {
	one := rows{{"ok": int64(1)}}
	r := map[string]rows{
		versionSQL: {{"version": version, "version_comment": "MySQL Community Server - GPL"}},
		variablesSQL: {
			variable("innodb_buffer_pool_size", "134217728"),
			variable("max_connections", "151"),
			variable("performance_schema", "ON"),
			variable("server_uuid", serverUUID),
			variable("temptable_max_ram", "1073741824"),
			variable("tmp_table_size", "16777216"),
			variable("max_heap_table_size", "16777216"),
			variable("table_open_cache", "4000"),
			variable("thread_cache_size", "9"),
		},
		statusSQL: {
			variable("Uptime", "259200"),
			variable("Threads_created", "12"),
			variable("Innodb_buffer_pool_load_status", "completed"),
		},
		uptimeSQL:            {variable("Uptime", "259200")},
		gtidSQL:              {{"executed": ""}},
		performanceSchemaSQL: {variable("performance_schema", "ON")},
		innodbMetricsSQL:     {{"name": "log_lsn_checkpoint_age", "count": int64(42)}},
		digestsSQL:           {{"digests": int64(3), "count_star": "50", "sum_created_tmp_disk_tables": "7"}},
		waitsSQL:             {{"redo_log_io_count": "9"}},
		sysSQL:               {{"memory_total_allocated": "1048576"}},
		replicationSQL:       {},
		memberRoleSQL:        {},
		replicasSQL:          {{"replicas": int64(2)}},
		poolSourcesSQL: {
			{"name": "innodb_buffer_pool_chunk_size", "source": "COMPILED"},
			{"name": "innodb_buffer_pool_instances", "source": "COMPILED"},
			{"name": "innodb_buffer_pool_size", "source": "COMPILED"},
			{"name": "innodb_read_io_threads", "source": "COMPILED"},
			{"name": "innodb_parallel_read_threads", "source": "COMPILED"},
		},
		poolPersistedSQL: {},
		variableAgesSQL:  {},
		persistedSQL:     {},
		setStatementsSQL: {},
		redoCapacitySQL:  {},
		sysGrantProbeSQL: one,
		processProbeSQL:  one,
		digestsProbeSQL:  one,
		waitsProbeSQL:    one,
		sysProbeSQL:      one,
	}
	if parseVersion(version).atLeast(8, 0, 30) {
		r[redoLogFilesSQL] = rows{{"files": int64(32), "bytes": "104857600"}}
	}
	return &canned{results: r, errs: map[string]error{}}
}

func adapter(q querier) *Adapter {
	return &Adapter{q: q, host: "db.internal", now: func() time.Time { return time.Unix(0, 0) }}
}

func TestCollectByVersion(t *testing.T) {
	before := []string{"status", "innodb_metrics", "statement_digests", "waits", "sys"}
	after := append(slices.Clone(before), "redo_log_files")
	for version, collectors := range map[string][]string{"8.0.28": before, "8.0.36": after, "8.4.3": after} {
		t.Run(version, func(t *testing.T) {
			snap, err := adapter(server(version)).Collect(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(snap.Collectors, collectors) {
				t.Errorf("collectors = %v, want %v", snap.Collectors, collectors)
			}
			if len(snap.Warnings) != 0 {
				t.Errorf("warnings = %v", snap.Warnings)
			}
			for name, want := range map[string]float64{
				"status.Threads_created":                        12,
				"innodb_metrics.log_lsn_checkpoint_age":         42,
				"statement_digests.count_star":                  50,
				"waits.redo_log_io_count":                       9,
				"sys.memory_total_allocated":                    1 << 20,
				"statement_digests.sum_created_tmp_disk_tables": 7,
			} {
				if got := snap.Metrics[name]; got != want {
					t.Errorf("%s = %v, want %v", name, got, want)
				}
			}
			if _, ok := snap.Metrics["status.Innodb_buffer_pool_load_status"]; ok {
				t.Error("a text status became a metric")
			}
			if snap.Uptime != 72*time.Hour || snap.Window != 0 {
				t.Errorf("uptime = %v, window = %v", snap.Uptime, snap.Window)
			}
		})
	}
}

func TestCollectWithoutPerformanceSchema(t *testing.T) {
	q := server("8.4.3")
	q.results[performanceSchemaSQL] = rows{variable("performance_schema", "OFF")}
	snap, err := adapter(q).Collect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"status", "innodb_metrics"}; !slices.Equal(snap.Collectors, want) {
		t.Errorf("collectors = %v, want %v", snap.Collectors, want)
	}
	if len(snap.Warnings) != 1 || snap.Warnings[0] != performanceSchemaOff {
		t.Errorf("warnings = %v", snap.Warnings)
	}
}

func TestPerformanceSchemaOffIsReportedOnce(t *testing.T) {
	off := func() *Adapter {
		q := server("8.4.3")
		q.results[performanceSchemaSQL] = rows{variable("performance_schema", "OFF")}
		q.results[variablesSQL] = rows{variable("performance_schema", "OFF")}
		return adapter(q)
	}
	ctx := context.Background()

	// Collect alone warns, and Inspect after it still names what is missing.
	a := off()
	snap, err := a.Collect(ctx)
	if err != nil || !slices.Equal(snap.Warnings, []string{performanceSchemaOff}) {
		t.Fatalf("Collect = %v, %v", snap.Warnings, err)
	}
	res, err := a.Inspect(ctx)
	if err != nil || !slices.Equal(privilegeNames(res), []string{"performance_schema"}) {
		t.Fatalf("Inspect = %+v, %v", res, err)
	}

	// Inspect then Collect, as recommend does, says it once.
	a = off()
	res, err = a.Inspect(ctx)
	if err != nil || !slices.Equal(privilegeNames(res), []string{"performance_schema"}) {
		t.Fatalf("Inspect = %+v, %v", res, err)
	}
	snap, err = a.Collect(ctx)
	if err != nil || len(snap.Warnings) != 0 {
		t.Fatalf("Collect = %v, %v", snap.Warnings, err)
	}
	if want := []string{"status", "innodb_metrics"}; !slices.Equal(snap.Collectors, want) {
		t.Errorf("collectors = %v, want %v", snap.Collectors, want)
	}
}

func TestCollectFailures(t *testing.T) {
	q := server("8.4.3")
	q.errs[digestsSQL] = errors.New("permission denied\ndetail")
	snap, err := adapter(q).Collect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Warnings) != 1 || snap.Warnings[0] != "could not read statement_digests: permission denied" {
		t.Fatalf("warnings = %v", snap.Warnings)
	}
	q.errs[statusSQL] = errors.New("boom")
	if _, err := adapter(q).Collect(context.Background()); err == nil {
		t.Fatal("want error when SHOW GLOBAL STATUS fails")
	}
}

func TestCurrentConfig(t *testing.T) {
	c, err := adapter(server("8.0.36")).CurrentConfig(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]engine.Setting{
		"innodb_buffer_pool_size":   {Value: "134217728", Unit: "B"},
		"max_connections":           {Value: "151"},
		"temptable_max_ram":         {Value: "1073741824", Unit: "B"},
		"tmp_table_size":            {Value: "16777216", Unit: "B"},
		"max_heap_table_size":       {Value: "16777216", Unit: "B"},
		safety.MySQLInstancesSource: {Value: "COMPILED"},
		safety.MySQLChunkSource:     {Value: "COMPILED"},
		safety.MySQLSizeSource:      {Value: "COMPILED"},
		safety.MySQLReadIOSource:    {Value: "COMPILED"},
		safety.MySQLParallelSource:  {Value: "COMPILED"},
	} {
		if c.Settings[name] != want {
			t.Errorf("%s = %+v, want %+v", name, c.Settings[name], want)
		}
	}
}

func TestCurrentConfigWithoutInstancesSource(t *testing.T) {
	q := server("8.0.36")
	q.errs[poolSourcesSQL] = errDenied
	c, err := adapter(q).CurrentConfig(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := c.Settings[safety.MySQLInstancesSource]; ok {
		t.Errorf("source = %+v", got)
	}
}

func TestCollectFlushStatusWindow(t *testing.T) {
	for since, want := range map[string]time.Duration{"60": time.Minute, "259200": 0, "259199": 0, "0": time.Second} {
		q := server("8.4.3")
		q.results[statusSQL] = append(q.results[statusSQL], variable("Uptime_since_flush_status", since))
		snap, err := adapter(q).Collect(context.Background())
		// Only the flushed counters are younger, never the whole snapshot.
		if got := snap.Windows[flushSource]; err != nil || got != want || snap.Window != 0 {
			t.Errorf("since %s: windows = %v, window = %v, %v, want %v", since, snap.Windows, snap.Window, err, want)
		}
	}
}

func TestInspectReplicaCountUnknown(t *testing.T) {
	detail := func(edit func(*canned)) (string, []string) {
		q := server("8.4.3")
		edit(q)
		res, err := adapter(q).Inspect(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		var all []string
		for _, p := range res.MissingPrivileges {
			all = append(all, p.Detail)
		}
		return strings.Join(all, "\n"), privilegeNames(res)
	}
	for name, edit := range map[string]func(*canned){
		"performance_schema off": func(q *canned) { q.results[variablesSQL] = rows{variable("performance_schema", "OFF")} },
		"query fails":            func(q *canned) { q.errs[replicasSQL] = errDenied },
	} {
		if got, _ := detail(edit); !strings.Contains(got, "replica count") || !strings.Contains(got, "unknown") {
			t.Errorf("%s: details = %q", name, got)
		}
	}
	_, names := detail(func(q *canned) {
		q.errs[replicasSQL] = errDenied
		q.errs[digestsProbeSQL] = errDenied
	})
	if !slices.Equal(names, []string{"SELECT on performance_schema"}) {
		t.Errorf("one line expected, got %v", names)
	}
}

func TestParseVersion(t *testing.T) {
	cases := map[string]serverVersion{
		"8.0.40":                  {major: 8, patch: 40, text: "8.0.40"},
		"8.4.3":                   {major: 8, minor: 4, patch: 3, text: "8.4.3"},
		"8.0.36-0ubuntu0.22.04.1": {major: 8, patch: 36, text: "8.0.36"},
		"8.0.31-google":           {major: 8, patch: 31, text: "8.0.31"},
		"8.0.mysql_aurora.3.05.2": {major: 8, text: "8.0.mysql_aurora.3.05.2"},
	}
	for in, want := range cases {
		if got := parseVersion(in); got != want {
			t.Errorf("parseVersion(%q) = %+v, want %+v", in, got, want)
		}
	}
	v := parseVersion("8.0.30")
	if !v.atLeast(8, 0, 30) || v.atLeast(8, 0, 31) || v.atLeast(8, 4, 0) || !v.atLeast(5, 7, 99) {
		t.Errorf("atLeast is wrong for %+v", v)
	}
}

func TestUnsupportedServers(t *testing.T) {
	cases := map[string]struct{ version, comment string }{
		"old":                {"5.7.44", "MySQL Community Server"},
		"MariaDB version":    {"10.11.6-MariaDB", "Debian"},
		"MariaDB comment":    {"11.4.2", "mariadb.org binary distribution"},
		"unreadable version": {"", ""},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			q := server("8.0.36")
			q.results[versionSQL] = rows{{"version": c.version, "version_comment": c.comment}}
			a := adapter(q)
			ctx := context.Background()
			_, inspectErr := a.Inspect(ctx)
			_, collectErr := a.Collect(ctx)
			_, configErr := a.CurrentConfig(ctx)
			for _, err := range []error{inspectErr, collectErr, configErr} {
				if err == nil || !strings.Contains(err.Error(), "version 8.0 or later is required") {
					t.Errorf("err = %v", err)
				}
			}
		})
	}
}

func TestInspect(t *testing.T) {
	got, err := adapter(server("8.4.3")).Inspect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got.Version != "8.4.3" || got.Topology != (engine.Topology{Role: "primary", Replicas: 2}) ||
		got.ManagedService != "" || len(got.MissingPrivileges) != 0 || got.Uptime != 72*time.Hour {
		t.Fatalf("Inspect = %+v", got)
	}
}

func TestInspectRole(t *testing.T) {
	denied := errDenied
	cases := []struct {
		name    string
		version string
		edit    func(*canned)
		want    string
		missing bool
	}{
		{name: "replica", version: "8.4.3", want: "replica",
			edit: func(q *canned) { q.results[replicationSQL] = rows{{"ok": int64(1)}} }},
		{name: "SHOW REPLICA STATUS", version: "8.0.22", want: "replica",
			edit: func(q *canned) {
				q.errs[replicationSQL] = denied
				q.results[replicaStatusSQL] = rows{{"Replica_IO_State": ""}}
			}},
		{name: "SHOW SLAVE STATUS", version: "8.0.21", want: "replica",
			edit: func(q *canned) {
				q.errs[replicationSQL] = denied
				q.results[slaveStatusSQL] = rows{{"Slave_IO_State": ""}}
			}},
		{name: "primary by status", version: "8.4.3", want: "primary",
			edit: func(q *canned) {
				q.errs[replicationSQL] = denied
				q.results[replicaStatusSQL] = rows{}
			}},
		{name: "unreadable", version: "8.4.3", want: "unknown", missing: true,
			edit: func(q *canned) {
				q.errs[replicationSQL] = denied
				q.errs[replicaStatusSQL] = denied
			}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			q := server(c.version)
			c.edit(q)
			got, err := adapter(q).Inspect(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if got.Topology.Role != c.want || got.Server.Role != c.want || (len(got.MissingPrivileges) == 1) != c.missing {
				t.Fatalf("Inspect = %+v", got)
			}
			if c.missing && got.MissingPrivileges[0].Name != "REPLICATION CLIENT" {
				t.Errorf("missing = %+v", got.MissingPrivileges)
			}
		})
	}
}

func TestInspectGroupReplication(t *testing.T) {
	denied := errDenied
	member := func(role string) func(*canned) {
		return func(q *canned) { q.results[memberRoleSQL] = rows{{"role": role}} }
	}
	// replicationSQL leaves out the group's own channels, so a member with no
	// other channel gets no rows from it.
	cases := []struct {
		name    string
		edit    func(*canned)
		want    string
		missing []string
	}{
		{name: "group primary", edit: member("PRIMARY"), want: "primary"},
		{name: "group secondary", edit: member("SECONDARY"), want: "replica"},
		{name: "group primary that also replicates", want: "replica",
			edit: func(q *canned) {
				member("PRIMARY")(q)
				q.results[replicationSQL] = rows{{"ok": int64(1)}}
			}},
		{name: "not a member", edit: func(*canned) {}, want: "primary"},
		{name: "members unreadable outside a group", want: "primary",
			edit: func(q *canned) { q.errs[memberRoleSQL] = denied }},
		// A secondary would look the same, so no role is claimed.
		{name: "members unreadable in a group", want: "unknown", missing: []string{"replication details"},
			edit: func(q *canned) {
				q.results[variablesSQL] = append(q.results[variablesSQL],
					variable("group_replication_group_name", "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"))
				q.errs[memberRoleSQL] = denied
			}},
		{name: "status with group channels only", want: "unknown", missing: []string{"replication details"},
			edit: func(q *canned) {
				q.errs[replicationSQL] = denied
				q.errs[memberRoleSQL] = denied
				q.results[replicaStatusSQL] = rows{
					{"Channel_Name": "group_replication_applier"},
					{"Channel_Name": "group_replication_recovery"},
				}
			}},
		{name: "status with another channel", want: "replica",
			edit: func(q *canned) {
				q.errs[replicationSQL] = denied
				q.results[replicaStatusSQL] = rows{{"Channel_Name": "group_replication_recovery"}, {"Channel_Name": ""}}
			}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			q := server("8.4.3")
			c.edit(q)
			got, err := adapter(q).Inspect(context.Background())
			if err != nil || got.Topology.Role != c.want || !slices.Equal(privilegeNames(got), c.missing) {
				t.Fatalf("Inspect = %+v, %v", got, err)
			}
		})
	}
}

func privilegeNames(res engine.InspectResult) []string {
	var names []string
	for _, p := range res.MissingPrivileges {
		names = append(names, p.Name)
	}
	return names
}

func TestInspectMissingPrivileges(t *testing.T) {
	denied := errDenied
	q := server("8.4.3")
	q.errs[processProbeSQL] = denied
	q.errs[waitsProbeSQL] = denied
	q.errs[sysGrantProbeSQL] = denied
	q.errs[sysProbeSQL] = denied
	q.errs[replicasSQL] = denied
	got, err := adapter(q).Inspect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"PROCESS", "SELECT on performance_schema", "SELECT on sys"}
	if !slices.Equal(privilegeNames(got), want) || got.Topology.Replicas != 0 {
		t.Fatalf("Inspect = %+v", got)
	}
	for _, p := range got.MissingPrivileges {
		if !strings.Contains(p.Detail, "GRANT ") {
			t.Errorf("%s: detail does not say what to grant: %s", p.Name, p.Detail)
		}
	}

	// variables_info and persisted_variables need no grant, so the times
	// settings were changed are still read. Only the statement digests, which
	// tell a SET GLOBAL to the default from a SET SESSION, need it.
	const unread = "statement digests, wait summaries, redo log files and sys views are not read without it, " +
		"so a temporary table limit at its default counts as changed even after only a SET SESSION, "
	if detail := got.MissingPrivileges[1].Detail; !strings.HasPrefix(detail, unread) {
		t.Errorf("performance_schema detail = %q, want the prefix %q", detail, unread)
	}
	// With performance_schema off, its grants are not reported too.
	q.results[variablesSQL] = rows{variable("performance_schema", "OFF")}
	got, err = adapter(q).Inspect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"PROCESS", "performance_schema"}; !slices.Equal(privilegeNames(got), want) {
		t.Fatalf("missing = %v, want %v", privilegeNames(got), want)
	}
}

func TestInspectRequiredReads(t *testing.T) {
	for _, sql := range []string{versionSQL, variablesSQL, uptimeSQL} {
		q := server("8.4.3")
		q.errs[sql] = errors.New("boom")
		if _, err := adapter(q).Inspect(context.Background()); err == nil {
			t.Errorf("%s: want error", sql)
		}
	}
}

func TestDetectManaged(t *testing.T) {
	cases := []struct {
		vars map[string]string
		host string
		want string
	}{
		{vars: map[string]string{"aurora_version": "3.05.2", "basedir": "/rdsdbbin/mysql/"},
			host: "x.cluster-abc.us-east-1.rds.amazonaws.com", want: "Amazon Aurora"},
		{vars: map[string]string{"basedir": "/rdsdbbin/mysql-8.0.36.R1/"}, host: "10.0.0.1", want: "Amazon RDS"},
		{vars: map[string]string{"rds_version": "1"}, want: "Amazon RDS"},
		{host: "x.abc.us-east-1.rds.amazonaws.com", want: "Amazon RDS"},
		{host: "x.abc.cn-north-1.rds.amazonaws.com.cn", want: "Amazon RDS"},
		{vars: map[string]string{"cloudsql_iam_authentication": "OFF"}, want: "Google Cloud SQL"},
		{vars: map[string]string{"version": "8.0.31-google"}, want: "Google Cloud SQL"},
		{host: "X.mysql.database.azure.com.", want: "Azure Database for MySQL"},
		{vars: map[string]string{"basedir": "/usr/"}, host: "rds.amazonaws.com.example.org"},
	}
	for _, c := range cases {
		if got := detectManaged(c.vars, c.host); got != c.want {
			t.Errorf("detectManaged(%v, %q) = %q, want %q", c.vars, c.host, got, c.want)
		}
	}
}

func TestApplyNotImplemented(t *testing.T) {
	err := adapter(server("8.4.3")).Apply(context.Background(), nil)
	if !errors.Is(err, engine.ErrNotImplemented) || !strings.Contains(err.Error(), "not supported") {
		t.Fatalf("Apply = %v", err)
	}
}

func TestTLSMode(t *testing.T) {
	cases := []struct {
		host, sslmode, want string
	}{
		{host: "db.example.com", want: "skip-verify"},
		{host: "10.0.0.5", want: "skip-verify"},
		{host: "", want: "preferred"},
		{host: "localhost", want: "preferred"},
		{host: "127.0.0.1", want: "preferred"},
		{host: "::1", want: "preferred"},
		{host: "/var/run/mysqld/mysqld.sock", want: "preferred"},
		{host: "db.example.com", sslmode: "disable", want: "false"},
		{host: "db.example.com", sslmode: "prefer", want: "preferred"},
		{host: "localhost", sslmode: "require", want: "skip-verify"},
		{host: "db.example.com", sslmode: "verify-full", want: "true"},
	}
	for _, c := range cases {
		got, err := tlsMode(engine.Params{Host: c.host, SSLMode: c.sslmode})
		if err != nil || got != c.want {
			t.Errorf("tlsMode(%q, %q) = %q, %v; want %q", c.host, c.sslmode, got, err, c.want)
		}
	}
	_, err := tlsMode(engine.Params{SSLMode: "verify-ca"})
	if err == nil || !strings.Contains(err.Error(), "disable, prefer, require or verify-full") {
		t.Errorf("err = %v", err)
	}
}

func TestConnConfig(t *testing.T) {
	cases := []struct {
		host      string
		port      int
		net, addr string
	}{
		{net: "tcp", addr: "127.0.0.1:3306"},
		{host: "db.example.com", port: 3307, net: "tcp", addr: "db.example.com:3307"},
		{host: "[::1]", net: "tcp", addr: "[::1]:3306"},
		{host: "/tmp/mysql.sock", net: "unix", addr: "/tmp/mysql.sock"},
	}
	for _, c := range cases {
		cfg, err := connConfig(engine.Params{Host: c.host, Port: c.port, User: "u", Password: "hunter2"})
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Net != c.net || cfg.Addr != c.addr || cfg.Passwd != "hunter2" || cfg.ConnectionAttributes != "program_name:tp-tuner" {
			t.Errorf("%q: net %q, addr %q", c.host, cfg.Net, cfg.Addr)
		}
	}
}

// listen accepts one connection and hands it to serve.
func listen(t *testing.T, serve func(net.Conn)) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		serve(conn)
	}()
	return listener.Addr().(*net.TCPAddr).Port
}

// greetWithoutTLS sends the handshake of a server that does not offer TLS.
func greetWithoutTLS(conn net.Conn) {
	body := []byte{10}                     // protocol version
	body = append(body, "8.4.0\x00"...)    // server version
	body = append(body, 1, 0, 0, 0)        // connection id
	body = append(body, "abcdefgh\x00"...) // scramble, part 1
	body = append(body, 0x00, 0x82)        // CLIENT_PROTOCOL_41, CLIENT_SECURE_CONNECTION, no CLIENT_SSL
	body = append(body, 255, 2, 0)         // character set, status
	body = append(body, 0x08, 0x00, 21)    // CLIENT_PLUGIN_AUTH, scramble length
	body = append(body, make([]byte, 10)...)
	body = append(body, "ijklmnopqrst\x00"...) // scramble, part 2
	body = append(body, "caching_sha2_password\x00"...)
	_, _ = conn.Write(append([]byte{byte(len(body)), 0, 0, 0}, body...))
}

func TestOpenServerWithoutTLS(t *testing.T) {
	port := listen(t, greetWithoutTLS)
	_, err := Open(context.Background(), engine.Params{
		Host: "127.0.0.1", Port: port, User: "u", SSLMode: "require", Password: "hunter2",
	})
	if err == nil {
		t.Fatal("want error")
	}
	for _, want := range []string{"connect to mysql: the server does not offer TLS", "sslmode: disable"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("err = %v, want %q", err, want)
		}
	}
	if strings.Contains(err.Error(), "hunter2") {
		t.Errorf("error contains the password: %v", err)
	}
}

func TestOpenErrorsOmitPassword(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedPort := listener.Addr().(*net.TCPAddr).Port
	_ = listener.Close()

	for name, p := range map[string]engine.Params{
		"closed port": {Port: closedPort},
		"not MySQL": {Port: listen(t, func(c net.Conn) {
			_, _ = c.Write([]byte("HTTP/1.1 400 Bad Request\r\n\r\n"))
		})},
		"bad sslmode": {SSLMode: "sometimes"},
	} {
		p.Host, p.User, p.Password = "127.0.0.1", "u", "hunter2"
		_, err := Open(context.Background(), p)
		if err == nil {
			t.Errorf("%s: want error", name)
			continue
		}
		if strings.Contains(err.Error(), "hunter2") {
			t.Errorf("%s: error contains the password: %v", name, err)
		}
	}
}

func TestNumber(t *testing.T) {
	for _, v := range []any{12.0, float32(12), int64(12), uint64(12), int32(12), 12, "12"} {
		if got, ok := number(v); !ok || got != 12 {
			t.Errorf("number(%T) = %v, %v", v, got, ok)
		}
	}
	for _, v := range []any{"ON", "", "NaN", "Inf", nil, true} {
		if got, ok := number(v); ok {
			t.Errorf("number(%v) = %v, want none", v, got)
		}
	}
}

// S3: a ratio since server start does not fall when the change is applied, so
// applying and running again must not raise the value again.
func TestRecommendApplyStops(t *testing.T) {
	catalog, err := knobs.Load(Name)
	if err != nil {
		t.Fatal(err)
	}
	for knob, engineName := range map[string]string{
		"tmp_table_size": "TempTable", "max_heap_table_size": "MEMORY", "thread_cache_size": "TempTable",
		"table_open_cache": "TempTable",
	} {
		t.Run(knob, func(t *testing.T) {
			// Also with every event so far a bad one, where the ratio bound holds
			// at once and only the number of events since the change does not.
			for _, allBad := range []bool{false, true} {
				values := map[string]string{
					"internal_tmp_mem_storage_engine": engineName, "performance_schema": "ON",
					"max_connections": "151", "tmp_table_size": "16777216", "max_heap_table_size": "16777216",
					"thread_cache_size": "8", "table_open_cache": "100",
				}
				// Make the heap limit the one that governs the MEMORY engine.
				if knob == "max_heap_table_size" {
					values["tmp_table_size"] = "1073741824"
				}
				q := server("8.4.3")
				for name, v := range map[string]string{
					"Created_tmp_tables": "1000", "Created_tmp_disk_tables": "900", "Connections": "10000",
					"Threads_created": "9000", "Max_used_connections": "100", "Table_open_cache_overflows": "50",
					"Table_open_cache_misses": "5000", "Table_open_cache_hits": "5000", "Open_tables": "100000",
				} {
					q.results[statusSQL] = append(q.results[statusSQL], variable(name, v))
				}
				if allBad {
					// Later rows win.
					for name, v := range map[string]string{"Created_tmp_disk_tables": "1000", "Threads_created": "10000",
						"Table_open_cache_misses": "10000", "Table_open_cache_hits": "0"} {
						q.results[statusSQL] = append(q.results[statusSQL], variable(name, v))
					}
				}
				applied := 0
				for range 5 {
					q.results[variablesSQL] = nil
					for name, v := range values {
						q.results[variablesSQL] = append(q.results[variablesSQL], variable(name, v))
					}
					a := adapter(q)
					conf, err := a.CurrentConfig(context.Background())
					if err != nil {
						t.Fatal(err)
					}
					snap, err := a.Collect(context.Background())
					if err != nil {
						t.Fatal(err)
					}
					found := false
					for _, r := range rules.Run(Name, rules.Input{Version: "8.4.3", Snapshot: snap, Config: conf,
						HostInfo: hostinfo.Info{RAMBytes: 64 << 30}, Catalog: catalog}) {
						if r.Knob != knob {
							continue
						}
						found = true
						value, err := strconv.ParseInt(r.Recommended, 10, 64)
						if err != nil {
							t.Fatal(err)
						}
						if r.Unit == "MB" {
							value <<= 20
						}
						values[knob] = strconv.FormatInt(value, 10)
					}
					if !found {
						break
					}
					applied++
					// SET GLOBAL ten minutes ago, on a server up for three days.
					q.results[variableAgesSQL] = rows{{"name": knob, "age": int64(600)}}
				}
				if applied != 1 {
					t.Fatalf("all bad %t: applied %d times, value %s", allBad, applied, values[knob])
				}
			}
		})
	}
}

// S8: after Inspect has named a grant, Collect does not report each source it
// covers.
func TestMissingGrantsReportedOnce(t *testing.T) {
	denied := func(number uint16) error { return &mysqldriver.MySQLError{Number: number, Message: "denied"} }
	failing := func(err map[string]error) *Adapter {
		q := server("8.4.3")
		for query, e := range err {
			q.errs[query] = e
		}
		return adapter(q)
	}
	none := map[string]error{
		processProbeSQL: denied(1227), innodbMetricsSQL: denied(1227),
		digestsProbeSQL: denied(1142), digestsSQL: denied(1142), waitsSQL: denied(1142),
		redoLogFilesSQL: denied(1142), sysSQL: denied(1356),
		sysProbeSQL: denied(1356), sysGrantProbeSQL: denied(1142),
	}
	ctx := context.Background()
	a := failing(none)
	if _, err := a.Inspect(ctx); err != nil {
		t.Fatal(err)
	}
	if snap, err := a.Collect(ctx); err != nil || len(snap.Warnings) != 0 {
		t.Errorf("after Inspect: %v, %v", snap.Warnings, err)
	}
	// Collect alone still warns about each source.
	if snap, err := failing(none).Collect(ctx); err != nil || len(snap.Warnings) != 5 {
		t.Errorf("alone: %v, %v", snap.Warnings, err)
	}
	// One missing grant does not silence a source it does not cover.
	a = failing(map[string]error{
		processProbeSQL: denied(1227), innodbMetricsSQL: denied(1227), redoLogFilesSQL: denied(1142),
	})
	if _, err := a.Inspect(ctx); err != nil {
		t.Fatal(err)
	}
	if snap, err := a.Collect(ctx); err != nil || len(snap.Warnings) != 1 ||
		!strings.HasPrefix(snap.Warnings[0], "could not read redo_log_files:") {
		t.Errorf("only PROCESS missing: %v, %v", snap.Warnings, err)
	}
	// Any other failure still warns.
	other := maps.Clone(none)
	other[waitsSQL] = errors.New("timeout")
	a = failing(other)
	if _, err := a.Inspect(ctx); err != nil {
		t.Fatal(err)
	}
	if snap, err := a.Collect(ctx); err != nil || len(snap.Warnings) != 1 {
		t.Errorf("other failure: %v, %v", snap.Warnings, err)
	}
}

// S9: the sys view also needs performance_schema, which is not the sys grant.
func TestInspectSysGrant(t *testing.T) {
	denied := errDenied
	q := server("8.4.3")
	for _, query := range []string{digestsProbeSQL, sysProbeSQL} {
		q.errs[query] = denied
	}
	res, err := adapter(q).Inspect(context.Background())
	if err != nil || !slices.Equal(privilegeNames(res), []string{"SELECT on performance_schema"}) {
		t.Fatalf("Inspect = %v, %v", privilegeNames(res), err)
	}
}

func TestConnectErrorHintsOnlyForTLSRefusal(t *testing.T) {
	for _, cause := range []error{
		context.DeadlineExceeded,
		&net.OpError{Op: "dial", Err: errors.New("connection refused")},
		&mysqldriver.MySQLError{Number: 1045, Message: "Access denied"},
		mysqldriver.ErrInvalidConn,
	} {
		if err := connectError(cause); strings.Contains(err.Error(), "TLS") || !errors.Is(err, cause) {
			t.Errorf("%v: %v", cause, err)
		}
	}
	if err := connectError(mysqldriver.ErrNoTLS); !strings.Contains(err.Error(), "does not offer TLS") {
		t.Errorf("no TLS: %v", err)
	}
}

func TestEndpoint(t *testing.T) {
	for _, c := range []struct {
		host string
		port int
		want string
	}{
		{want: "127.0.0.1:3306"},
		{host: "DB.Example.com.", port: 3307, want: "db.example.com:3307"},
		{host: "[FE80::1]", want: "[fe80::1]:3306"},
		{host: "/tmp/MySQL.sock", want: "/tmp/MySQL.sock"},
	} {
		cfg, err := connConfig(engine.Params{Host: c.host, Port: c.port, User: "u", Password: "hunter2"})
		if err != nil {
			t.Fatal(err)
		}
		if got := endpoint(cfg.Net, cfg.Addr); got != c.want {
			t.Errorf("endpoint of %q = %q, want %q", c.host, got, c.want)
		}
	}
}

// Inspect and Collect must name the server alike, or every snapshot would be
// left out as another server's.
func TestIdentity(t *testing.T) {
	denied := errDenied
	for name, c := range map[string]struct {
		edit func(*canned)
		role string
	}{
		"primary": {func(*canned) {}, engine.RolePrimary},
		"replica": {func(q *canned) { q.results[replicationSQL] = rows{{"ok": int64(1)}} }, engine.RoleReplica},
		"unreadable replication": {func(q *canned) {
			q.errs[replicationSQL] = denied
			q.errs[replicaStatusSQL] = denied
		}, roleUnknown},
		"group member with an unreadable role": {func(q *canned) {
			q.results[variablesSQL] = append(q.results[variablesSQL], variable("group_replication_group_name", "g"))
			q.errs[memberRoleSQL] = denied
		}, roleUnknown},
	} {
		q := server("8.4.3")
		c.edit(q)
		a := adapter(q)
		a.endpoint = "db.internal:3306"
		want := engine.Identity{ID: serverUUID, Endpoint: "db.internal:3306", Role: c.role}
		res, err := a.Inspect(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		snap, err := a.Collect(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if res.Server != want || snap.Server != want || res.Topology.Role != c.role {
			t.Errorf("%s: Inspect = %+v, Collect = %+v, want %+v", name, res.Server, snap.Server, want)
		}
	}
}

// Without the variables a snapshot could not say which server it is from.
func TestCollectRequiresVariables(t *testing.T) {
	q := server("8.4.3")
	q.errs[variablesSQL] = errors.New("boom")
	if _, err := adapter(q).Collect(context.Background()); err == nil {
		t.Fatal("want error")
	}
}

// A server that stopped reading must not keep Close, and so collect, waiting.
func TestCloseIsBounded(t *testing.T) {
	defer func(d time.Duration) { closeTimeout = d }(closeTimeout)
	closeTimeout = 50 * time.Millisecond
	// Nothing reads the other end, so the write blocks.
	conn, peer := net.Pipe()
	defer func() { _ = peer.Close() }()
	a := &Adapter{
		close: func() error {
			_, err := conn.Write([]byte("quit"))
			return err
		},
		abort: conn.Close,
	}
	done := make(chan struct{})
	go func() {
		_ = a.Close()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Close still blocks")
	}
}

// acceptSession speaks enough of the protocol for Open to succeed.
func acceptSession(conn net.Conn) {
	greetWithoutTLS(conn)
	buf := make([]byte, 4096)
	// The login, the ping and the read-only statement.
	for _, seq := range []byte{2, 1, 1} {
		if _, err := conn.Read(buf); err != nil {
			return
		}
		_, _ = conn.Write([]byte{7, 0, 0, seq, 0, 0, 0, 2, 0, 0, 0})
	}
	_, _ = conn.Read(buf)
}

func TestOpenKeepsTheAddressAndTheConnection(t *testing.T) {
	port := listen(t, acceptSession)
	opened, err := Open(context.Background(), engine.Params{
		Host: "127.0.0.1", Port: port, User: "u", SSLMode: "disable", Password: "hunter2",
	})
	if err != nil {
		t.Fatal(err)
	}
	a := opened.(*Adapter)
	if want := net.JoinHostPort("127.0.0.1", strconv.Itoa(port)); a.endpoint != want {
		t.Errorf("endpoint = %q, want %q", a.endpoint, want)
	}
	// abort must be the connection the driver uses.
	if a.abort == nil {
		t.Fatal("no abort")
	}
	if err := a.abort(); err != nil {
		t.Errorf("abort: %v", err)
	}
	if _, err := a.q.Query(context.Background(), versionSQL); err == nil {
		t.Error("the connection still works after abort")
	}
	_ = a.Close()
}

// A probe can fail for another reason than a privilege, such as a timeout: that
// calls for no grant.
func TestInspectFailedProbes(t *testing.T) {
	timeout := errors.New("timeout\ndetail")
	const role = "the role of this group replication member, which may be a secondary"
	for _, c := range []struct {
		name     string
		failing  []string // with a timeout
		denied   []string // for lack of a privilege
		grouped  bool
		warnings []string
	}{
		{name: "PROCESS", failing: []string{processProbeSQL}, warnings: []string{"InnoDB metrics"}},
		{name: "digests", failing: []string{digestsProbeSQL}, warnings: []string{"statement digests and wait summaries"}},
		{name: "waits", failing: []string{waitsProbeSQL}, warnings: []string{"statement digests and wait summaries"}},
		{name: "sys", failing: []string{sysProbeSQL, sysGrantProbeSQL}, warnings: []string{"memory usage"}},
		{name: "sys view alone", failing: []string{sysProbeSQL}, warnings: []string{"memory usage"}},
		// The refused view alone calls for no grant: the check of the grant says.
		{name: "sys view refused, grant unchecked", denied: []string{sysProbeSQL}, failing: []string{sysGrantProbeSQL},
			warnings: []string{"memory usage"}},
		{name: "replica count", failing: []string{replicasSQL}, warnings: []string{"the replica count (not zero)"}},
		{name: "replication", failing: []string{replicationSQL, replicaStatusSQL},
			warnings: []string{"the replication status"}},
		{name: "replication in a group", failing: []string{replicationSQL, replicaStatusSQL}, grouped: true,
			warnings: []string{"the replication status", role}},
		{name: "members", failing: []string{memberRoleSQL}, grouped: true, warnings: []string{role}},
	} {
		q := server("8.4.3")
		if c.grouped {
			q.results[variablesSQL] = append(q.results[variablesSQL], variable("group_replication_group_name", "g"))
		}
		for _, query := range c.failing {
			q.errs[query] = timeout
		}
		for _, query := range c.denied {
			q.errs[query] = errDenied
		}
		var want []string
		for _, source := range c.warnings {
			want = append(want, "could not read "+source+": timeout")
		}
		res, err := adapter(q).Inspect(context.Background())
		if err != nil || len(res.MissingPrivileges) != 0 || !slices.Equal(res.Warnings, want) {
			t.Errorf("%s: %+v, %q, %v, want %q", c.name, res.MissingPrivileges, res.Warnings, err, want)
		}
	}
}

// The canned server answers a query whatever it asks for, so the names the
// queries ask for are checked here.
func TestQueriesNameTheirSettings(t *testing.T) {
	limits := []string{"max_heap_table_size", "tmp_table_size"}
	for _, c := range []struct {
		query, format string
		names         []string
	}{
		{poolSourcesSQL, "'%s'", []string{"innodb_buffer_pool_chunk_size", "innodb_buffer_pool_instances",
			"innodb_buffer_pool_size", "innodb_read_io_threads", "innodb_parallel_read_threads"}},
		{variableAgesSQL, "'%s'", judgedByRatios},
		{persistedSQL, "'%s'", limits},
		{setStatementsSQL, "'%%%s%%'", limits},
		{memberRoleSQL, "%s AS state", []string{"MEMBER_STATE"}},
	} {
		for _, name := range c.names {
			if !strings.Contains(c.query, fmt.Sprintf(c.format, name)) {
				t.Errorf("%s is not asked for by %s", name, c.query)
			}
		}
	}
}

// A member in state ERROR or OFFLINE has no role, and must not pass for the
// primary. Before group replication starts, the server is not even listed.
func TestInspectGroupMemberNotOnline(t *testing.T) {
	const offline = "this server is not online in its replication group"
	grouped := variable("group_replication_group_name", "g")
	for name, c := range map[string]struct {
		grouped bool
		members rows
		channel bool // a replication channel of its own
		role    string
		warning string
	}{
		"error": {true, rows{{"role": "", "state": "ERROR"}}, false, roleUnknown,
			offline + " (MEMBER_STATE ERROR), so its role is unknown"},
		"offline": {true, rows{{"role": "", "state": "OFFLINE"}}, false, roleUnknown,
			offline + " (MEMBER_STATE OFFLINE), so its role is unknown"},
		"not listed":                   {true, rows{}, false, roleUnknown, offline + ", so its role is unknown"},
		"not listed, outside a group":  {false, rows{}, false, engine.RolePrimary, ""},
		"offline with its own channel": {true, rows{{"role": "", "state": "OFFLINE"}}, true, engine.RoleReplica, ""},
		"online primary":               {true, rows{{"role": "PRIMARY", "state": "ONLINE"}}, false, engine.RolePrimary, ""},
		"recovering secondary":         {true, rows{{"role": "SECONDARY", "state": "RECOVERING"}}, false, engine.RoleReplica, ""},
	} {
		q := server("8.4.3")
		if c.grouped {
			q.results[variablesSQL] = append(q.results[variablesSQL], grouped)
		}
		q.results[memberRoleSQL] = c.members
		if c.channel {
			q.results[replicationSQL] = rows{{"ok": int64(1)}}
		}
		var want []string
		if c.warning != "" {
			want = []string{c.warning}
		}
		a := adapter(q)
		res, err := a.Inspect(context.Background())
		if err != nil || res.Server.Role != c.role || res.Topology.Role != c.role ||
			len(res.MissingPrivileges) != 0 || !slices.Equal(res.Warnings, want) {
			t.Errorf("%s: %+v, %q, %v", name, res, res.Warnings, err)
		}
		snap, err := a.Collect(context.Background())
		if err != nil || snap.Server.Role != c.role {
			t.Errorf("%s: Collect = %+v, %v", name, snap.Server, err)
		}
	}
}
