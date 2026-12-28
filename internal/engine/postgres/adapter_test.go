// SPDX-License-Identifier: FSL-1.1-ALv2

package postgres

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tupora/tp-tuner/internal/engine"
)

type rows = []map[string]any

// canned answers queries by their exact SQL and records what was asked.
type canned struct {
	results map[string]rows
	errs    map[string]error
	asked   []string
}

func (c *canned) Query(_ context.Context, sql string, _ ...any) ([]map[string]any, error) {
	c.asked = append(c.asked, sql)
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
			"xact_commit": 10.0, "stats_age_seconds": 3600.0,
		}},
		statementsSchemaSQL: {{"schema": "public"}},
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

func TestApplyNotImplemented(t *testing.T) {
	err := adapter(server(16)).Apply(context.Background(), nil)
	if !errors.Is(err, engine.ErrNotImplemented) || !strings.Contains(err.Error(), "not supported") {
		t.Fatalf("Apply = %v", err)
	}
}

func TestConnStringOmitsPassword(t *testing.T) {
	got := connString(engine.Params{Host: "h", Port: 5433, User: "o'brien", Database: "d", SSLMode: "require", Password: "hunter2"})
	want := `host='h' port='5433' user='o\'brien' dbname='d' sslmode='require'`
	if got != want {
		t.Fatalf("connString = %s", got)
	}
}
