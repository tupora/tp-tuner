// SPDX-License-Identifier: FSL-1.1-ALv2

package cli

import (
	"context"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tupora/tp-tuner/internal/config"
	"github.com/tupora/tp-tuner/internal/engine"
	"github.com/tupora/tp-tuner/internal/engine/fake"
	"github.com/tupora/tp-tuner/internal/recommend"
)

var update = flag.Bool("update", false, "rewrite golden files")

// useFake points the CLI at a fake adapter behind a remote PostgreSQL target
// named "prod".
func useFake(t *testing.T, a *fake.Adapter) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	err := config.Save(path, &config.Config{Targets: map[string]config.Target{
		"prod": {Engine: "postgres", Host: "db.example.com"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(config.EnvPath, path)
	oldOpen, oldNow := openAdapter, now
	t.Cleanup(func() { openAdapter, now = oldOpen, oldNow })
	openAdapter = func(context.Context, string, engine.Params) (engine.Adapter, error) { return a, nil }
	now = func() time.Time { return time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC) }
}

var hostArgs = []string{"--ram", "8GB", "--cpus", "4", "--storage", "ssd"}

func TestRecommendGolden(t *testing.T) {
	useFake(t, fake.New())
	out, err := run(t, append([]string{"recommend", "prod"}, hostArgs...)...)
	if err != nil {
		t.Fatal(err)
	}
	const golden = "testdata/recommend.table.golden"
	if *update {
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(golden, []byte(out), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	if out != string(want) {
		t.Fatalf("output differs from %s (run with -update):\n%s", golden, out)
	}
}

func TestRecommendManagedAndYoungServer(t *testing.T) {
	a := fake.New()
	a.Info.ManagedService = "Amazon RDS/Aurora"
	a.Info.MissingPrivileges = []engine.Privilege{{Name: "pg_read_all_stats", Detail: "d"}}
	a.Snapshot.Uptime = time.Hour
	useFake(t, a)
	out, err := run(t, append([]string{"recommend", "prod", "--format", "json"}, hostArgs...)...)
	if err != nil {
		t.Fatal(err)
	}
	var r recommend.Report
	if err := json.Unmarshal([]byte(out), &r); err != nil {
		t.Fatal(err)
	}
	if len(r.Recommendations) == 0 {
		t.Fatal("no recommendations")
	}
	for _, rec := range r.Recommendations {
		if rec.ApplyMethod != recommend.ApplyAdviceOnly || rec.Confidence != recommend.ConfidenceLow {
			t.Errorf("%s: %s, %s", rec.Knob, rec.ApplyMethod, rec.Confidence)
		}
	}
	all := strings.Join(r.Warnings, "\n")
	for _, want := range []string{"pg_read_all_stats", "under 24h", "managed service"} {
		if !strings.Contains(all, want) {
			t.Errorf("warnings miss %q: %v", want, r.Warnings)
		}
	}
}

func TestRecommendReplicaNotice(t *testing.T) {
	const notice = "target is a replica: these recommendations apply to this server only, " +
		"statistics reflect its own read workload, and the primary needs its own run"
	for role, want := range map[string]int{engine.RoleReplica: 1, engine.RolePrimary: 0} {
		t.Run(role, func(t *testing.T) {
			a := fake.New()
			a.Info.Topology.Role = role
			useFake(t, a)
			out, err := run(t, append([]string{"recommend", "prod", "--format", "json"}, hostArgs...)...)
			if err != nil {
				t.Fatal(err)
			}
			var r recommend.Report
			if err := json.Unmarshal([]byte(out), &r); err != nil {
				t.Fatal(err)
			}
			got := 0
			for _, w := range r.Warnings {
				if w == notice {
					got++
				}
			}
			if got != want {
				t.Errorf("replica notice appears %d times, want %d: %v", got, want, r.Warnings)
			}
		})
	}
}

func TestRecommendErrors(t *testing.T) {
	useFake(t, fake.New())
	cases := map[string][]string{
		"--ram":           {"recommend", "prod", "--cpus", "4"},
		"unknown format":  {"recommend", "prod", "--format", "xml"},
		"unknown profile": {"recommend", "prod", "--profile", "batch"},
		"not defined":     {"recommend", "staging"},
	}
	for want, args := range cases {
		if _, err := run(t, args...); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%v: err = %v, want %q", args, err, want)
		}
	}
}

func TestInspectNamesMissingPrivileges(t *testing.T) {
	a := fake.New()
	a.Info.MissingPrivileges = []engine.Privilege{
		{Name: "pg_read_all_stats", Detail: "stats"},
		{Name: "pg_read_all_settings", Detail: "settings"},
		{Name: "pg_stat_statements", Detail: "extension"},
	}
	useFake(t, a)
	out, err := run(t, "inspect", "prod")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Connection:      ok", "16.4", "primary", "Replicas:        1",
		"  - pg_read_all_stats: stats", "  - pg_read_all_settings: settings", "  - pg_stat_statements: extension"} {
		if !strings.Contains(out, want) {
			t.Errorf("output misses %q:\n%s", want, out)
		}
	}

	a.Info.MissingPrivileges = nil
	if out, err = run(t, "inspect", "prod"); err != nil || !strings.Contains(out, "Missing privileges: none") {
		t.Fatalf("out = %s, err = %v", out, err)
	}
}

func TestPGHOSTFallbackIsNotTreatedAsLocal(t *testing.T) {
	useFake(t, fake.New())
	path := os.Getenv(config.EnvPath)
	err := config.Save(path, &config.Config{Targets: map[string]config.Target{"env": {Engine: "postgres"}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PGHOST", "db.example.com")
	if _, err := run(t, "recommend", "env"); err == nil || !strings.Contains(err.Error(), "--ram") {
		t.Fatalf("err = %v, want it to name --ram", err)
	}
}

// A young source lowers confidence even on an old server.
func TestRecommendYoungStatisticsSource(t *testing.T) {
	a := fake.New()
	a.Snapshot.Windows = map[string]time.Duration{"pg_stat_checkpointer": time.Hour}
	useFake(t, a)
	out, err := run(t, append([]string{"recommend", "prod", "--format", "json"}, hostArgs...)...)
	if err != nil {
		t.Fatal(err)
	}
	var r recommend.Report
	if err := json.Unmarshal([]byte(out), &r); err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(r.Recommendations, func(rec recommend.Recommendation) bool { return rec.Knob == "max_wal_size" })
	if i < 0 || r.Recommendations[i].Confidence != recommend.ConfidenceLow {
		t.Errorf("max_wal_size should have low confidence: %s", out)
	}
	if all := strings.Join(r.Warnings, "\n"); !strings.Contains(all, "window of pg_stat_checkpointer") {
		t.Errorf("warnings = %v", r.Warnings)
	}
}

// The driver also takes the host from a service file.
func TestServiceFileHostIsNotTreatedAsLocal(t *testing.T) {
	for name, host := range map[string]string{
		"remote":              "db.example.com",
		"remote in host list": "localhost,db.example.com",
	} {
		t.Run(name, func(t *testing.T) {
			useFake(t, fake.New())
			err := config.Save(os.Getenv(config.EnvPath), &config.Config{Targets: map[string]config.Target{"svc": {Engine: "postgres"}}})
			if err != nil {
				t.Fatal(err)
			}
			services := filepath.Join(t.TempDir(), "pg_service.conf")
			if err := os.WriteFile(services, []byte("[prod]\nhost="+host+"\nuser=u\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("HOME", t.TempDir())
			t.Setenv("PGHOST", "")
			t.Setenv("PGSERVICE", "prod")
			t.Setenv("PGSERVICEFILE", services)
			_, err = run(t, "recommend", "svc")
			if err == nil || !strings.Contains(err.Error(), `"db.example.com"`) || !strings.Contains(err.Error(), "--ram and --cpus") {
				t.Fatalf("err = %v, want it to name the host, --ram and --cpus", err)
			}
		})
	}
}

// What Inspect could not read for another reason than a privilege is shown by
// inspect and by recommend.
func TestInspectWarningsAreShown(t *testing.T) {
	a := fake.New()
	a.Info.Warnings = []string{"could not read memory usage: timeout"}
	useFake(t, a)
	out, err := run(t, "inspect", "prod")
	if want := "Missing privileges: none\nWarnings:\n  - could not read memory usage: timeout\n"; err != nil ||
		!strings.HasSuffix(out, want) {
		t.Errorf("inspect = %q, %v", out, err)
	}
	if got := recommendJSON(t).Warnings; !slices.Contains(got, "could not read memory usage: timeout") {
		t.Errorf("recommend warnings = %q", got)
	}
}
