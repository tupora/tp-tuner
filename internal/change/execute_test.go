// SPDX-License-Identifier: FSL-1.1-ALv2

package change

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tupora/tp-tuner/internal/engine"
	"github.com/tupora/tp-tuner/internal/engine/fake"
)

var server = engine.Identity{ID: "7300", Endpoint: "db:5432", Role: engine.RolePrimary, Instance: "a"}

// request applies three settings, in the order random_page_cost (a decrease),
// max_wal_size, work_mem.
func request(t *testing.T, a *fake.Adapter) Request {
	t.Helper()
	conf, err := a.CurrentConfig(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return Request{
		Adapter: a, Target: "prod", Engine: "postgres", Version: "16.4", Server: server,
		Dir: filepath.Join(t.TempDir(), "changes"), Now: time.Date(2026, 1, 2, 15, 4, 5, 0, time.UTC),
		Input: input(t, "postgres", "16.4", conf.Settings, rec("work_mem", "4096", "8192", "kB"),
			rec("max_wal_size", "1024", "2048", "MB"), rec("random_page_cost", "4", "2", "")),
	}
}

func values(a *fake.Adapter) string {
	var out []string
	for _, name := range []string{"random_page_cost", "max_wal_size", "work_mem"} {
		out = append(out, a.Config.Settings[name].Value)
	}
	return strings.Join(out, " ")
}

func statuses(t *testing.T, dir, id string) string {
	t.Helper()
	r, err := Load(dir, id)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, c := range r.Changes {
		out = append(out, string(c.Status))
	}
	return strings.Join(out, " ")
}

func TestApplyAndRollback(t *testing.T) {
	ctx := context.Background()
	a := fake.New()
	a.Persisted = map[string]string{"work_mem": "4096"}
	req := request(t, a)
	// The record is on disk before the first change, and each change is marked
	// before it is made.
	var seen []string
	a.OnSet = func(_ context.Context, name, _ string) {
		entries, err := filepath.Glob(filepath.Join(req.Dir, "*.json"))
		if err != nil || len(entries) != 1 {
			t.Fatalf("records before setting %s: %v, %v", name, entries, err)
		}
		seen = append(seen, statuses(t, req.Dir, strings.TrimSuffix(filepath.Base(entries[0]), ".json")))
	}
	res, err := Apply(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"started planned planned", "applied started planned", "applied applied started"}
	if !slices.Equal(seen, want) {
		t.Errorf("record at each change = %q", seen)
	}
	if values(a) != "2 2048 8192" || len(res.Applied) != 3 || statuses(t, req.Dir, res.ID) != "applied applied applied" {
		t.Fatalf("values %s, %+v", values(a), res)
	}
	for path, mode := range map[string]os.FileMode{req.Dir: 0o700, res.Record: 0o600} {
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != mode {
			t.Errorf("%s: %v, %v", path, info.Mode(), err)
		}
	}
	if left, _ := filepath.Glob(filepath.Join(req.Dir, "*")); len(left) != 2 { // the record and its lock
		t.Errorf("files = %q", left)
	}

	record, err := Load(req.Dir, res.ID)
	if err != nil {
		t.Fatal(err)
	}
	a.Calls = nil
	restored, err := Rollback(ctx, a, record, req.Dir)
	if err != nil {
		t.Fatal(err)
	}
	if values(a) != "4 1024 4096" || len(a.Persisted) != 1 || a.Persisted["work_mem"] != "4096" {
		t.Errorf("values %s, persisted %v", values(a), a.Persisted)
	}
	wantCalls := []string{"restore work_mem 4096", "restore max_wal_size 1024", "restore random_page_cost 4"}
	if !slices.Equal(a.Calls, wantCalls) || len(restored.Restored) != 3 {
		t.Errorf("calls %q, %+v", a.Calls, restored)
	}
	// Running it again changes nothing.
	a.Calls = nil
	if record, err = Load(req.Dir, res.ID); err != nil {
		t.Fatal(err)
	}
	if again, err := Rollback(ctx, a, record, req.Dir); err != nil || len(a.Calls) != 0 || len(again.Restored) != 0 {
		t.Errorf("second rollback: %+v, %v, %q", again, err, a.Calls)
	}
}

func TestApplyStopsAtTheFirstFailure(t *testing.T) {
	ctx := context.Background()
	a := fake.New()
	a.SetErr = map[string]error{"max_wal_size": errors.New("boom")}
	req := request(t, a)
	res, err := Apply(ctx, req)
	if err == nil {
		t.Fatal("no error")
	}
	for _, want := range []string{
		"max_wal_size: boom",
		"changed and verified: random_page_cost (4 -> 2)\n",
		`failed: max_wal_size, state now: running "1024", persisted nothing`,
		"not attempted: work_mem (4096 -> 8192)\n",
		"roll back with: tp-tuner rollback " + res.ID,
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error lacks %q:\n%v", want, err)
		}
	}
	if values(a) != "2 1024 4096" || statuses(t, req.Dir, res.ID) != "applied started planned" {
		t.Errorf("values %s, %s", values(a), statuses(t, req.Dir, res.ID))
	}
	record, err := Load(req.Dir, res.ID)
	if err != nil {
		t.Fatal(err)
	}
	a.SetErr = nil
	if _, err := Rollback(ctx, a, record, req.Dir); err != nil || values(a) != "4 1024 4096" || len(a.Persisted) != 0 {
		t.Errorf("rollback: %v, values %s, persisted %v", err, values(a), a.Persisted)
	}
}

func TestApplyChangesNothing(t *testing.T) {
	ctx := context.Background()
	for name, c := range map[string]struct {
		arrange func(a *fake.Adapter, r *Request)
		want    string
	}{
		"live drift": {func(a *fake.Adapter, _ *Request) {
			s := a.Config.Settings["work_mem"]
			s.Value = "5000"
			a.Config.Settings["work_mem"] = s
		}, "changed while they were analyzed"},
		"preflight":  {func(a *fake.Adapter, _ *Request) { a.PreflightErr = errors.New("unloaded edits") }, "unloaded edits"},
		"identifier": {func(_ *fake.Adapter, r *Request) { r.Server.ID = "" }, "identifier"},
		"state": {func(a *fake.Adapter, _ *Request) {
			a.StateErr = map[string]error{"work_mem": errors.New("denied")}
		}, "denied"},
		"unwritable": {func(_ *fake.Adapter, r *Request) {
			parent := t.TempDir()
			if err := os.Chmod(parent, 0o500); err != nil {
				t.Fatal(err)
			}
			r.Dir = filepath.Join(parent, "changes")
		}, "rollback file cannot be written"},
		"writable by others": {func(_ *fake.Adapter, r *Request) {
			r.Dir = t.TempDir()
			if err := os.Chmod(r.Dir, 0o777); err != nil {
				t.Fatal(err)
			}
		}, "writable by others"},
		"managed": {func(_ *fake.Adapter, r *Request) { r.Input.Guard.ManagedService = "RDS" }, "managed service"},
	} {
		a := fake.New()
		req := request(t, a)
		c.arrange(a, &req)
		_, err := Apply(ctx, req)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
		if len(a.Calls) != 0 {
			t.Errorf("%s: calls %q", name, a.Calls)
		}
		if files, _ := filepath.Glob(filepath.Join(req.Dir, "*")); len(files) != 0 {
			t.Errorf("%s: files %q", name, files)
		}
	}
}

func TestProblemRefusesTheSetting(t *testing.T) {
	a := fake.New()
	a.Problems = map[string]string{"max_wal_size": "set on the command line"}
	res, err := Apply(context.Background(), request(t, a))
	if err != nil || values(a) != "2 1024 8192" || refusal(res.Plan, "max_wal_size") != "set on the command line" {
		t.Errorf("%v, values %s, %+v", err, values(a), res.Plan)
	}
}

func TestStaticOnlyWritesJustTheFragment(t *testing.T) {
	a := fake.New()
	req := request(t, a)
	req.Input.Recs = req.Input.Recs[:0]
	req.Input.Recs = append(req.Input.Recs, restartRec("shared_buffers", "128", "256", "MB"))
	a.PreflightErr = errors.New("not asked")
	res, err := Apply(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	files, _ := filepath.Glob(filepath.Join(req.Dir, "*"))
	if len(files) != 1 || res.Record != "" || res.Fragment != files[0] ||
		filepath.Base(files[0]) != res.ID+".postgresql.conf" {
		t.Errorf("files %q, %+v", files, res)
	}
	info, err := os.Stat(res.Fragment)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("fragment mode: %v", err)
	}
}

func TestSettingChangedBetweenStepsStops(t *testing.T) {
	a := fake.New()
	a.OnSet = func(_ context.Context, name, _ string) {
		if name == "random_page_cost" {
			s := a.Config.Settings["max_wal_size"]
			s.Value = "4096"
			a.Config.Settings["max_wal_size"] = s
		}
	}
	_, err := Apply(context.Background(), request(t, a))
	if err == nil || !strings.Contains(err.Error(), "changed by someone else") ||
		!strings.Contains(err.Error(), "not attempted: max_wal_size") || len(a.Calls) != 1 {
		t.Errorf("err = %v, calls %q", err, a.Calls)
	}
}

func TestInterrupt(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	a := fake.New()
	a.OnSet = func(change context.Context, _, _ string) {
		cancel()
		if change.Err() != nil {
			t.Error("the change that had begun was cancelled")
		}
	}
	req := request(t, a)
	res, err := Apply(ctx, req)
	if err == nil || !strings.Contains(err.Error(), "interrupted") || len(a.Calls) != 1 {
		t.Fatalf("err = %v, calls %q", err, a.Calls)
	}
	if got := statuses(t, req.Dir, res.ID); got != "applied planned planned" {
		t.Errorf("statuses = %s", got)
	}
}

func TestRollbackLeavesOthersChangesAlone(t *testing.T) {
	ctx := context.Background()
	a := fake.New()
	req := request(t, a)
	res, err := Apply(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	s := a.Config.Settings["max_wal_size"]
	s.Value = "4096"
	a.Config.Settings["max_wal_size"] = s
	record, err := Load(req.Dir, res.ID)
	if err != nil {
		t.Fatal(err)
	}
	restored, err := Rollback(ctx, a, record, req.Dir)
	if err == nil || !strings.Contains(err.Error(), "max_wal_size") || len(restored.LeftAlone) != 1 {
		t.Errorf("%+v, %v", restored, err)
	}
	if values(a) != "4 4096 4096" || statuses(t, req.Dir, res.ID) != "restored applied restored" {
		t.Errorf("values %s, %s", values(a), statuses(t, req.Dir, res.ID))
	}
}

func TestRollbackFailureCanBeRunAgain(t *testing.T) {
	ctx := context.Background()
	a := fake.New()
	req := request(t, a)
	res, err := Apply(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	a.RestoreErr = map[string]error{"max_wal_size": errors.New("boom")}
	record, err := Load(req.Dir, res.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Rollback(ctx, a, record, req.Dir); err == nil || !strings.Contains(err.Error(), "max_wal_size") {
		t.Fatalf("err = %v", err)
	}
	if values(a) != "2 2048 4096" || statuses(t, req.Dir, res.ID) != "applied applied restored" {
		t.Errorf("values %s, %s", values(a), statuses(t, req.Dir, res.ID))
	}
	a.RestoreErr = nil
	if record, err = Load(req.Dir, res.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := Rollback(ctx, a, record, req.Dir); err != nil || values(a) != "4 1024 4096" {
		t.Errorf("%v, values %s", err, values(a))
	}
}

func TestRollbackRefusedByTheServer(t *testing.T) {
	ctx := context.Background()
	a := fake.New()
	req := request(t, a)
	res, err := Apply(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	load := func() *Record {
		record, err := Load(req.Dir, res.ID)
		if err != nil {
			t.Fatal(err)
		}
		return record
	}
	a.Calls = nil
	a.RestoreRefusal = errors.New("unloaded edits")
	_, err = Rollback(ctx, a, load(), req.Dir)
	if err == nil || !strings.Contains(err.Error(), "nothing was changed on the server: unloaded edits") {
		t.Errorf("err = %v", err)
	}
	if len(a.Calls) != 0 || statuses(t, req.Dir, res.ID) != "applied applied applied" {
		t.Errorf("calls %q, %s", a.Calls, statuses(t, req.Dir, res.ID))
	}
	a.RestoreRefusal, a.RestoreWarning = nil, "also loads others"
	restored, err := Rollback(ctx, a, load(), req.Dir)
	if err != nil || values(a) != "4 1024 4096" || !slices.Equal(restored.Warnings, []string{"also loads others"}) {
		t.Errorf("%+v, %v, values %s", restored, err, values(a))
	}

	// With nothing left to restore on the server, it is not asked.
	record := load()
	for i := range record.Changes {
		record.Changes[i].Status = StatusApplied
	}
	a.Calls = nil
	a.RestoreRefusal = errors.New("unloaded edits")
	restored, err = Rollback(ctx, a, record, req.Dir)
	if err != nil || len(restored.Already) != 3 || len(a.Calls) != 0 || len(restored.Warnings) != 0 {
		t.Errorf("%+v, %v, calls %q", restored, err, a.Calls)
	}
}

func TestRollbackSaysWhatIsItsOwn(t *testing.T) {
	a := fake.New()
	req := request(t, a)
	res, err := Apply(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	record, err := Load(req.Dir, res.ID)
	if err != nil {
		t.Fatal(err)
	}
	before := "1024"
	record.Changes[0].Status = StatusPlanned
	record.Changes[1].Status, record.Changes[1].PreviousPersisted = StatusRestored, &before
	record.Changes[2].Status = StatusStarted
	a.RestoreRefusal = errors.New("enough")
	if _, err := Rollback(context.Background(), a, record, req.Dir); err == nil {
		t.Fatal("not refused")
	}
	got := map[string]string{}
	for knob, states := range a.RestoreOwned {
		for _, s := range states {
			if s == nil {
				got[knob] += "none "
			} else {
				got[knob] += *s + " "
			}
		}
	}
	want := map[string]string{"max_wal_size": "2048 1024 ", "work_mem": "8192 none "}
	if !maps.Equal(got, want) {
		t.Errorf("own = %v, want %v", got, want)
	}
}

// A crash between a change and the record of it leaves "started" on disk,
// which a rollback must still undo.
func TestRollbackAfterACrash(t *testing.T) {
	ctx := context.Background()
	for _, previous := range []map[string]string{{}, {"work_mem": "4096"}} {
		a := fake.New()
		a.Persisted = maps.Clone(previous)
		req := request(t, a)
		// The record as it is on disk while the last setting is being set.
		var path string
		var onDisk []byte
		a.OnSet = func(_ context.Context, name, _ string) {
			if name != "work_mem" {
				return
			}
			found, err := filepath.Glob(filepath.Join(req.Dir, "*.json"))
			if err != nil || len(found) != 1 {
				t.Fatal(found, err)
			}
			path = found[0]
			if onDisk, err = os.ReadFile(path); err != nil {
				t.Fatal(err)
			}
		}
		res, err := Apply(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, onDisk, 0o600); err != nil {
			t.Fatal(err)
		}
		if got := statuses(t, req.Dir, res.ID); got != "applied applied started" || a.Persisted["work_mem"] != "8192" {
			t.Fatalf("set up: %s, persisted %v", got, a.Persisted)
		}
		record, err := Load(req.Dir, res.ID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := Rollback(ctx, a, record, req.Dir); err != nil {
			t.Fatal(err)
		}
		if values(a) != "4 1024 4096" || !maps.Equal(a.Persisted, previous) {
			t.Errorf("previous %v: values %s, persisted %v", previous, values(a), a.Persisted)
		}
	}
}

// A crash within a restore leaves the running value restored and the persisted
// one not; another run finishes it.
func TestRollbackFinishesAHalfRestore(t *testing.T) {
	ctx := context.Background()
	for _, status := range []Status{StatusStarted, StatusApplied} {
		a := fake.New()
		req := request(t, a)
		res, err := Apply(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		record, err := Load(req.Dir, res.ID)
		if err != nil {
			t.Fatal(err)
		}
		last := len(record.Changes) - 1
		record.Changes[last].Status = status
		s := a.Config.Settings["work_mem"]
		s.Value = "4096"
		a.Config.Settings["work_mem"] = s
		if _, err := Rollback(ctx, a, record, req.Dir); err != nil {
			t.Fatal(err)
		}
		if _, ok := a.Persisted["work_mem"]; ok || values(a) != "4 1024 4096" {
			t.Errorf("%s: values %s, persisted %v", status, values(a), a.Persisted)
		}
	}
}

func TestSameServer(t *testing.T) {
	other := func(change func(*engine.Identity)) engine.Identity {
		i := server
		change(&i)
		return i
	}
	for _, c := range []struct {
		engine    string
		connected engine.Identity
		same      bool
	}{
		{"postgres", server, true},
		{"postgres", other(func(i *engine.Identity) { i.Instance = "b" }), true},
		{"postgres", other(func(i *engine.Identity) { i.ID = "1" }), false},
		{"postgres", other(func(i *engine.Identity) { i.Role = engine.RoleReplica }), false},
		{"mysql", other(func(i *engine.Identity) { i.Role = engine.RoleReplica }), true},
		{"mysql", other(func(i *engine.Identity) { i.ID = "1" }), false},
		{"mysql", other(func(i *engine.Identity) { i.Endpoint, i.Instance = "other:3306", "" }), false},
	} {
		why := SameServer(&Record{Engine: c.engine, Server: Server(server)}, c.connected)
		if (why == "") != c.same {
			t.Errorf("%s %+v: %q", c.engine, c.connected, why)
		}
	}
}

// A standby that was promoted is still the server the change was made on, as
// long as it is the same process.
func TestSameServerAfterPromotion(t *testing.T) {
	standby := server
	standby.Role = engine.RoleReplica
	r := &Record{Engine: "postgres", Server: Server(standby)}
	if why := SameServer(r, server); why != "" {
		t.Errorf("promoted: %q", why)
	}
	other := server
	other.Instance = "another"
	if why := SameServer(r, other); why == "" {
		t.Error("another process of another role was taken for the same server")
	}
	other = server
	other.ID = "1"
	if why := SameServer(r, other); why == "" {
		t.Error("another system was taken for the same server")
	}
}

func TestLoadRejects(t *testing.T) {
	dir := t.TempDir()
	for _, id := range []string{
		"", "../../etc/passwd", "20260102T150405Z-0a1b2c3d4e5f/../x", "20260102T150405Z-0A1B2C3D4E5F",
		"20260102T150405Z-0a1b2c3d4e5f\n",
	} {
		if _, err := Load(dir, id); err == nil || !strings.Contains(err.Error(), "not a change ID") {
			t.Errorf("%q: %v", id, err)
		}
	}
	if _, err := Load(dir, exampleID); err == nil || !strings.Contains(err.Error(), "no change") {
		t.Errorf("missing file: %v", err)
	}
	id, err := NewID(time.Now())
	if err != nil || CheckID(id) != nil {
		t.Errorf("NewID = %q, %v", id, err)
	}

	valid := `{"format":1,"id":"` + exampleID + `","target":"prod","engine":"postgres","server_version":"16.4",` +
		`"created":"2026-01-02T15:04:05Z","server":{"id":"1","endpoint":"h:1","role":"primary","instance":""},` +
		`"changes":[{"knob":"work_mem","previous_live":"4096","previous_persisted":null,"new":"8192","status":"applied"}]}`
	write := func(content string) {
		if err := os.WriteFile(filepath.Join(dir, exampleID+".json"), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(valid)
	if _, err := Load(dir, exampleID); err != nil {
		t.Fatal(err)
	}
	for _, c := range [][2]string{
		{`"format":1`, `"format":2`},
		{`"id":"` + exampleID, `"id":"20260102T150405Z-000000000000`},
		{`"postgres"`, `"sqlite"`},
		{`"work_mem"`, `"work_mem; DROP TABLE t"`},
		{`"work_mem"`, `"shared_preload_libraries"`},
		{`"4096"`, `"1'; DROP TABLE t; --"`},
		{`"8192"`, `"'"`},
		{`null`, `"a\\b"`},
		{`"applied"`, `"done"`},
		{`"id":"1"`, `"id":""`},
		{`"target":"prod"`, `"target":"prod","password":"x"`},
		{`"status":"applied"}`, `"status":"applied"},{"knob":"work_mem","previous_live":"1","new":"2","status":"applied"}`},
		{`{"format"`, `garbage{"format"`},
	} {
		write(strings.Replace(valid, c[0], c[1], 1))
		if _, err := Load(dir, exampleID); err == nil {
			t.Errorf("loaded with %s", c[1])
		}
	}
}

func TestDefaultDir(t *testing.T) {
	t.Setenv(EnvDir, "/x/changes")
	if got, err := DefaultDir(); err != nil || got != "/x/changes" {
		t.Errorf("%s, %v", got, err)
	}
	t.Setenv(EnvDir, "")
	t.Setenv("XDG_DATA_HOME", "/data")
	if got, err := DefaultDir(); err != nil || got != "/data/tp-tuner/changes" {
		t.Errorf("%s, %v", got, err)
	}
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("HOME", "/home/u")
	if got, err := DefaultDir(); err != nil || got != "/home/u/.local/share/tp-tuner/changes" {
		t.Errorf("%s, %v", got, err)
	}
}
