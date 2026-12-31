// SPDX-License-Identifier: FSL-1.1-ALv2

package cli

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/tupora/tp-tuner/internal/change"
	"github.com/tupora/tp-tuner/internal/config"
	"github.com/tupora/tp-tuner/internal/engine"
	"github.com/tupora/tp-tuner/internal/engine/fake"
	"github.com/tupora/tp-tuner/internal/recommend"
)

// useChanges is useFake with a server that has an identity, a target with a
// user and a password, and an unused changes directory.
func useChanges(t *testing.T) (*fake.Adapter, string) {
	t.Helper()
	a := fake.New()
	a.Info.Server = engine.Identity{ID: "7300", Endpoint: "db:5432", Role: engine.RolePrimary, Instance: "a"}
	useFake(t, a)
	err := config.Save(os.Getenv(config.EnvPath), &config.Config{Targets: map[string]config.Target{
		"prod": {Engine: "postgres", Host: "db.example.com", User: "tuneradmin", PasswordEnv: "TEST_APPLY_PASSWORD"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("TEST_APPLY_PASSWORD", "hunter2-test-only")
	dir := filepath.Join(t.TempDir(), "changes")
	t.Setenv(change.EnvDir, dir)
	return a, dir
}

func apply(t *testing.T, extra ...string) (string, error) {
	t.Helper()
	return run(t, slices.Concat([]string{"apply", "prod"}, hostArgs, extra)...)
}

func files(t *testing.T, dir, pattern string) []string {
	t.Helper()
	found, err := filepath.Glob(filepath.Join(dir, pattern))
	if err != nil {
		t.Fatal(err)
	}
	return found
}

func changeID(t *testing.T, dir string) string {
	t.Helper()
	found := files(t, dir, "*.json")
	if len(found) != 1 {
		t.Fatalf("records = %q", found)
	}
	return strings.TrimSuffix(filepath.Base(found[0]), ".json")
}

func contains(t *testing.T, out string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(out, w) {
			t.Errorf("output lacks %q:\n%s", w, out)
		}
	}
}

func noSecrets(t *testing.T, text ...string) {
	t.Helper()
	for _, s := range text {
		for _, secret := range []string{"hunter2", "tuneradmin"} {
			if strings.Contains(s, secret) {
				t.Errorf("%q appears in:\n%s", secret, s)
			}
		}
	}
}

func TestDiffGolden(t *testing.T) {
	useFake(t, fake.New())
	out, err := run(t, append([]string{"diff", "prod"}, hostArgs...)...)
	if err != nil {
		t.Fatal(err)
	}
	const golden = "testdata/diff.golden"
	if *update {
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
	if _, err := run(t, "diff", "prod", "--format", "json"); err == nil {
		t.Error("diff takes --format")
	}
}

func TestApplyDryRunChangesNothing(t *testing.T) {
	a, dir := useChanges(t)
	out, err := apply(t)
	if err != nil {
		t.Fatal(err)
	}
	contains(t, out, "nothing is changed and no file is written",
		`ALTER SYSTEM SET "work_mem" TO '8192';  -- was 4096 (unit kB)`, "SELECT pg_reload_conf()",
		"shared_buffers = '256MB'", "RESTART", "WAL on disk may grow", "Run again with --yes")
	noSecrets(t, out)
	if len(a.Calls) != 0 {
		t.Errorf("calls = %q", a.Calls)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the dry run made %s: %v", dir, err)
	}

	// What would stop --yes is said, and still nothing is done.
	a.PreflightErr = errors.New("unloaded edits")
	out, err = apply(t)
	if err != nil {
		t.Fatal(err)
	}
	contains(t, out, "would change nothing: unloaded edits")
	offersNothing(t, out)

	// So is a value that moved, and a state that cannot be read.
	a.PreflightErr = nil
	before := a.Config.Settings["work_mem"]
	a.StateErr = map[string]error{"work_mem": errors.New("denied")}
	if out, err = apply(t); err != nil {
		t.Fatal(err)
	}
	contains(t, out, "would change nothing: denied", "Refused:")
	offersNothing(t, out)
	a.StateErr = nil
	// The value moves between the analysis and the check.
	a.OnPreflight = func() {
		s := before
		s.Value = "5000"
		a.Config.Settings["work_mem"] = s
	}
	if out, err = apply(t); err != nil {
		t.Fatal(err)
	}
	contains(t, out, "would change nothing: settings changed while they were analyzed")
	offersNothing(t, out)
}

// offersNothing checks that a dry run which --yes would not carry out promises
// no change and no fragment.
func offersNothing(t *testing.T, out string) {
	t.Helper()
	for _, not := range []string{"Would apply now", "Would write", "Run again with --yes", "Nothing to apply"} {
		if strings.Contains(out, not) {
			t.Errorf("offers %q:\n%s", not, out)
		}
	}
}

func TestApplyWithoutASnapshotStoreMakesNone(t *testing.T) {
	useChanges(t)
	data := t.TempDir()
	t.Setenv("XDG_DATA_HOME", data)
	_, err := apply(t, "--source", "snapshots")
	if err == nil || !strings.Contains(err.Error(), "no snapshot store") {
		t.Errorf("err = %v", err)
	}
	if left := files(t, data, "*"); len(left) != 0 {
		t.Errorf("files = %q", left)
	}
}

func TestApplyAndRollbackCommands(t *testing.T) {
	a, dir := useChanges(t)
	out, err := apply(t, "--yes")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	id := changeID(t, dir)
	record := filepath.Join(dir, id+".json")
	fragment := filepath.Join(dir, id+".postgresql.conf")
	contains(t, out, "Change "+id, "work_mem: 4096 -> 8192 (unit kB)", "Rollback file: "+record,
		"needs a restart: "+fragment, "Roll back with: tp-tuner rollback "+id, "WAL on disk may grow")
	saved, err := os.ReadFile(record)
	if err != nil {
		t.Fatal(err)
	}
	noSecrets(t, out, string(saved))
	if a.Config.Settings["work_mem"].Value != "8192" || a.Config.Settings["shared_buffers"].Value != "16384" {
		t.Errorf("settings = %v", a.Config.Settings)
	}

	a.Calls = nil
	// Another server behind the same target name.
	a.Info.Server.ID = "9999"
	out, err = run(t, "rollback", id)
	if err == nil || !strings.Contains(err.Error(), "not the server") || len(a.Calls) != 0 {
		t.Fatalf("%v, calls %q", err, a.Calls)
	}
	noSecrets(t, out, err.Error())
	a.Info.Server.ID = "7300"
	a.Info.ManagedService = "Amazon RDS"
	if _, err = run(t, "rollback", id); err == nil || !strings.Contains(err.Error(), "managed") || len(a.Calls) != 0 {
		t.Fatalf("%v, calls %q", err, a.Calls)
	}
	a.Info.ManagedService = ""

	// An edit that was never loaded refuses the rollback before any change.
	a.RestoreRefusal = errors.New("unloaded edits")
	out, err = run(t, "rollback", id)
	if err == nil || !strings.Contains(err.Error(), "nothing was changed on the server: unloaded edits") ||
		len(a.Calls) != 0 {
		t.Fatalf("%v, calls %q\n%s", err, a.Calls, out)
	}
	a.RestoreRefusal = nil

	// A restart since is only a warning, as is what the engine warns about.
	a.Info.Server.Instance = "b"
	a.RestoreWarning = "auto.conf changed"
	out, err = run(t, "rollback", id)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	contains(t, out, "started again", "Warning: auto.conf changed", "Restored and verified:", "work_mem")
	if a.Config.Settings["work_mem"].Value != "4096" || len(a.Persisted) != 0 {
		t.Errorf("settings = %v, persisted %v", a.Config.Settings["work_mem"], a.Persisted)
	}

	// The record stays open then, and a rerun works; on the server process of
	// the change it is closed.
	contains(t, out, "stays open")
	out, err = run(t, "rollback", id)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	contains(t, out, "Already as before:", "stays open")
	a.Info.Server.Instance = "a"
	if out, err = run(t, "rollback", id); err != nil || strings.Contains(out, "stays open") {
		t.Fatalf("%v\n%s", err, out)
	}

	// Again, without even connecting.
	a.Err = errors.New("must not connect")
	out, err = run(t, "rollback", id)
	if err != nil {
		t.Fatal(err)
	}
	contains(t, out, "nothing to roll back")
}

func TestApplyFailureCommand(t *testing.T) {
	a, dir := useChanges(t)
	a.SetErr = map[string]error{"work_mem": errors.New("boom")}
	out, err := apply(t, "--yes")
	if err == nil {
		t.Fatal(out)
	}
	id := changeID(t, dir)
	contains(t, err.Error(), "failed: work_mem", "tp-tuner rollback "+id)
	noSecrets(t, out, err.Error())
	if strings.Contains(out, "Applied and verified") {
		t.Errorf("a failed apply reads as done:\n%s", out)
	}
}

func TestApplyManaged(t *testing.T) {
	a, dir := useChanges(t)
	a.Info.ManagedService = "Amazon RDS"
	if _, err := apply(t, "--yes"); err == nil || !strings.Contains(err.Error(), "managed service") {
		t.Errorf("err = %v", err)
	}
	out, err := apply(t)
	if err != nil {
		t.Fatal(err)
	}
	contains(t, out, "would fail: managed service")
	offersNothing(t, out)
	if len(a.Calls) != 0 || len(files(t, dir, "*")) != 0 {
		t.Errorf("calls %q, files %q", a.Calls, files(t, dir, "*"))
	}
}

func TestRollbackWaitsForTheLock(t *testing.T) {
	a, dir := useChanges(t)
	if out, err := apply(t, "--yes"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	id := changeID(t, dir)
	unlock, err := change.Lock(dir, id)
	if err != nil {
		t.Fatal(err)
	}
	a.Calls = nil
	if _, err := run(t, "rollback", id); err == nil || !strings.Contains(err.Error(), "in use") || len(a.Calls) != 0 {
		t.Errorf("%v, calls %q", err, a.Calls)
	}
	unlock()
	if out, err := run(t, "rollback", id); err != nil {
		t.Errorf("%v\n%s", err, out)
	}
}

// A lock file that cannot be opened at all does not stand in the way back. A
// link into a directory that is not there stands for it, for root too.
func TestRollbackWithoutALockFile(t *testing.T) {
	a, dir := useChanges(t)
	if out, err := apply(t, "--yes"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	id := changeID(t, dir)
	lock := filepath.Join(dir, id+".lock")
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "no-such", "lock"), lock); err != nil {
		t.Skip(err)
	}
	out, err := run(t, "rollback", id)
	if err != nil || liveValue(a, "work_mem") != "4096" {
		t.Fatalf("%v\n%s", err, out)
	}
	contains(t, out, "Rolling back without the lock", "Restored and verified")
}

func TestRollbackBadID(t *testing.T) {
	useChanges(t)
	for _, id := range []string{"../../etc/passwd", "x"} {
		if _, err := run(t, "rollback", id); err == nil || !strings.Contains(err.Error(), "not a change ID") {
			t.Errorf("%s: %v", id, err)
		}
	}
}

func TestHowIsAdviceForRedo(t *testing.T) {
	got := change.How(recommend.Recommendation{Knob: "innodb_redo_log_capacity"})
	if got != "advice only" {
		t.Errorf("How = %q", got)
	}
}
