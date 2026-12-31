// SPDX-License-Identifier: FSL-1.1-ALv2

package change

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tupora/tp-tuner/internal/engine"
	"github.com/tupora/tp-tuner/internal/engine/fake"
	"github.com/tupora/tp-tuner/internal/recommend"
	"github.com/tupora/tp-tuner/internal/safety"
)

func because(r recommend.Recommendation, metric, window string) recommend.Recommendation {
	r.Evidence = []recommend.Evidence{{Metric: metric, Value: "1", Window: window}}
	return r
}

func TestUnstatedHostFacts(t *testing.T) {
	settings := map[string]engine.Setting{
		"shared_buffers": setting("16384", "8kB"), "work_mem": setting("4096", "kB"),
		"maintenance_work_mem": setting("65536", "kB"), "max_parallel_workers": setting("8", ""),
		"random_page_cost": setting("4", ""), "max_connections": setting("100", ""),
		"autovacuum_max_workers": setting("3", ""),
	}
	in := input(t, "postgres", "16.4", settings,
		restartRec("shared_buffers", "128", "256", "MB"), // a memory increase, in the fragment
		rec("work_mem", "4096", "8192", "kB"),            // a memory increase without a fact
		because(rec("maintenance_work_mem", "64", "32", "MB"), "host.ram_mb", "current"),
		because(rec("max_parallel_workers", "8", "4", ""), "host.cpus", "current"),
		rec("random_page_cost", "4", "2", ""),
	)
	if p := MakePlan(in); len(p.Refused) != 0 {
		t.Fatalf("stated: %+v", p.Refused)
	}
	in.NoRAM, in.NoCPUs = true, true
	p := MakePlan(in)
	if !slices.Equal(steps(p.Apply), []string{"random_page_cost 4>2"}) || len(p.Static) != 0 {
		t.Errorf("plan = %+v", p)
	}
	for knob, flag := range map[string]string{
		"shared_buffers": "--ram", "work_mem": "--ram", "maintenance_work_mem": "--ram", "max_parallel_workers": "--cpus",
	} {
		if reason := refusal(p, knob); !strings.Contains(reason, flag) {
			t.Errorf("%s: %q lacks %s", knob, reason, flag)
		}
	}
}

func TestReplicaRefusesEverything(t *testing.T) {
	ctx := context.Background()
	for _, role := range []string{engine.RoleReplica, "unknown", ""} {
		for _, static := range []bool{false, true} {
			a := fake.New()
			req := request(t, a)
			req.Server.Role = role
			if static {
				req.Input.Recs = []recommend.Recommendation{restartRec("shared_buffers", "128", "256", "MB")}
			}
			_, err := Apply(ctx, req)
			if err == nil || !strings.Contains(err.Error(), "--allow-replica") || len(a.Calls) != 0 {
				t.Errorf("%q, static %v: err = %v, calls %q", role, static, err, a.Calls)
			}
			if _, err := os.Stat(req.Dir); err == nil {
				t.Errorf("%q: files were written", role)
			}
			req.AllowReplica = true
			if res, err := Apply(ctx, req); err != nil || res.ID == "" {
				t.Errorf("%q allowed: %v", role, err)
			}
		}
	}
}

func TestStoredValueIsNotRaisedOnTheSameCounters(t *testing.T) {
	counted := func() recommend.Recommendation {
		return because(rec("max_wal_size", "1024", "2048", "MB"), "checkpoints", "since statistics reset")
	}
	old := "1024"
	state := func(age time.Duration) engine.SettingState {
		return engine.SettingState{Live: "1024", Persisted: &old, StoredAge: age}
	}
	step := Step{Knob: "max_wal_size", From: "1024", To: "2048", Increase: true}
	in := Input{Recs: []recommend.Recommendation{counted()}}
	in.Guard.Uptime = 72 * time.Hour
	window := func(uptime, w time.Duration, history *History) Input {
		in := in
		in.Guard.Uptime, in.Guard.Window, in.History = uptime, w, history
		return in
	}
	for name, c := range map[string]struct {
		in      Input
		state   engine.SettingState
		refused bool
	}{
		"counted since before":     {in, state(time.Hour), true},
		"counted since after":      {in, state(100 * time.Hour), false},
		"unknown stored age":       {in, state(0), true},
		"unknown counting":         {window(0, 0, nil), state(100 * time.Hour), true},
		"window after":             {window(72*time.Hour, time.Hour, nil), state(2 * time.Hour), false},
		"nothing stored":           {in, engine.SettingState{Live: "1024"}, false},
		"history before":           {window(0, 0, &History{Age: 3 * time.Hour}), state(2 * time.Hour), true},
		"history after":            {window(0, 0, &History{Age: time.Hour}), state(2 * time.Hour), false},
		"history of unknown start": {window(72*time.Hour, 0, &History{}), state(2 * time.Hour), true},
		"set at runtime before":    {in, engine.SettingState{Live: "1024", Changed: true, StoredAge: time.Hour}, true},
		"set at runtime after":     {in, engine.SettingState{Live: "1024", Changed: true, StoredAge: 100 * time.Hour}, false},
		"set at an unknown time":   {in, engine.SettingState{Live: "1024", Changed: true}, true},
	} {
		if why := staleEvidence(c.in, step, c.state, false); (why != "") != c.refused {
			t.Errorf("%s: %q", name, why)
		}
	}

	// The source's own window is the one that counts.
	source := in
	source.Recs = []recommend.Recommendation{counted()}
	source.Recs[0].Evidence[0].Source = "checkpointer"
	source.Guard.SourceWindows = map[string]time.Duration{"checkpointer": time.Hour}
	if why := staleEvidence(source, step, state(2*time.Hour), false); why != "" {
		t.Errorf("own window: %q", why)
	}
	// A decrease, a present value and a rule that judges it itself go on.
	down := step
	down.Increase = false
	current := in
	current.Recs = []recommend.Recommendation{because(rec("max_wal_size", "1024", "2048", "MB"), "x", "current")}
	judged := Step{Knob: "thread_cache_size", Increase: true}
	cache := in
	cache.Recs = []recommend.Recommendation{because(rec("thread_cache_size", "9", "18", ""), "threads", "since x")}
	for _, why := range []string{
		staleEvidence(in, down, state(time.Hour), false),
		staleEvidence(current, step, state(time.Hour), false),
		staleEvidence(cache, judged, state(time.Hour), false),
	} {
		if why != "" {
			t.Errorf("refused: %q", why)
		}
	}
	if why := staleEvidence(in, step, engine.SettingState{}, true); why == "" {
		t.Error("an unread state went on")
	}
}

// A fragment raises a setting too.
func TestStaleEvidenceHoldsTheFragment(t *testing.T) {
	ctx := context.Background()
	a := fake.New()
	a.Persisted = map[string]string{"shared_buffers": "16384"}
	a.StoredAges = map[string]time.Duration{"shared_buffers": time.Hour}
	req := request(t, a)
	req.Input.Recs = []recommend.Recommendation{
		because(restartRec("shared_buffers", "128", "256", "MB"), "blks_read", "since statistics reset"),
	}
	res, err := Apply(ctx, req)
	if err != nil || res.Fragment != "" || !strings.Contains(refusal(res.Plan, "shared_buffers"), "collect snapshots") {
		t.Errorf("%v, %+v", err, res)
	}
}

func TestPreflightBeforeEachChange(t *testing.T) {
	a := fake.New()
	a.OnSet = func(context.Context, string, string) { a.PreflightErr = errors.New("the file was edited") }
	_, err := Apply(context.Background(), request(t, a))
	if err == nil || !strings.Contains(err.Error(), "max_wal_size: not changed: the file was edited") ||
		values(a) != "2 1024 4096" {
		t.Errorf("values %s, err = %v", values(a), err)
	}
}

func TestBeginComesBeforeTheFirstChange(t *testing.T) {
	a := fake.New()
	req := request(t, a)
	var begun []string
	req.Begin = func(res Result) {
		begun = append(begun, res.ID)
		if len(a.Calls) != 0 || statuses(t, req.Dir, res.ID) != "planned planned planned" {
			t.Errorf("calls %q", a.Calls)
		}
	}
	res, err := Apply(context.Background(), req)
	if err != nil || !slices.Equal(begun, []string{res.ID}) {
		t.Errorf("%v, begun %q", err, begun)
	}
}

func TestOneHolderPerChange(t *testing.T) {
	a := fake.New()
	req := request(t, a)
	var held error
	req.Begin = func(res Result) {
		_, held = Lock(req.Dir, res.ID)
	}
	res, err := Apply(context.Background(), req)
	if err != nil || held == nil || !strings.Contains(held.Error(), "in use") {
		t.Fatalf("%v, during the apply: %v", err, held)
	}
	unlock, err := Lock(req.Dir, res.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Lock(req.Dir, res.ID); err == nil {
		t.Error("locked twice")
	}
	unlock()
	if unlock, err = Lock(req.Dir, res.ID); err != nil {
		t.Fatal(err)
	}
	unlock()
}

// applied is a change of three settings and its record.
func applied(t *testing.T, a *fake.Adapter) (Request, *Record, Result) {
	t.Helper()
	req := request(t, a)
	res, err := Apply(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	r, err := Load(req.Dir, res.ID)
	if err != nil {
		t.Fatal(err)
	}
	return req, r, res
}

func TestLoadRefusesOthersWriting(t *testing.T) {
	req, _, res := applied(t, fake.New())
	for path, mode := range map[string]os.FileMode{req.Dir: 0o770, res.Record: 0o602} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(req.Dir, res.ID); err == nil || !strings.Contains(err.Error(), "writable by others") {
			t.Errorf("mode %04o: %v", mode, err)
		}
		if err := os.Chmod(path, info.Mode().Perm()); err != nil {
			t.Fatal(err)
		}
	}
}

// Another user's directory or file could hold what that user chose. A test
// cannot give a file away, so it runs as another user instead.
func TestRefusesAnotherUsersFiles(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file modes and owners say nothing there")
	}
	req, _, res := applied(t, fake.New())
	current := currentUser
	t.Cleanup(func() { currentUser = current })
	currentUser = func() int { return os.Geteuid() + 1 }
	if _, err := Load(req.Dir, res.ID); err == nil || !strings.Contains(err.Error(), "not owned") {
		t.Errorf("load: %v", err)
	}
	if err := ensureDir(req.Dir); err == nil || !strings.Contains(err.Error(), "not owned") {
		t.Errorf("write: %v", err)
	}
}

// Windows reports a directory anyone may write as 0777, so the check is the
// one of the system and not made on the mode anywhere else.
func TestDirectoryIsCheckedPerSystem(t *testing.T) {
	check := checkDir
	defer func() { checkDir = check }()
	checkDir = func(string) error { return nil } // as on Windows
	dir := filepath.Join(t.TempDir(), "changes")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	if _, err := createFile(dir, "file", nil); err != nil {
		t.Error(err)
	}
}

func TestRollbackGoesOnWhenTheFileCannotBeSaved(t *testing.T) {
	a := fake.New()
	req, r, _ := applied(t, a)
	if err := os.Chmod(req.Dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(req.Dir, 0o700) })
	res, err := Rollback(context.Background(), a, r, req.Dir)
	if err == nil || !strings.Contains(err.Error(), "could not be updated") {
		t.Errorf("err = %v", err)
	}
	if values(a) != "4 1024 4096" || len(res.Restored) != 3 {
		t.Errorf("values %s, restored %q", values(a), res.Restored)
	}
}

func TestKeepOpenLeavesTheRecord(t *testing.T) {
	a := fake.New()
	req, r, res := applied(t, a)
	for run := range 2 {
		r.KeepOpen = true
		got, err := Rollback(context.Background(), a, r, req.Dir)
		if err != nil || len(got.Restored)+len(got.Already) != 3 || values(a) != "4 1024 4096" {
			t.Errorf("run %d: %v, %+v", run, err, got)
		}
		if s := statuses(t, req.Dir, res.ID); s != "applied applied applied" {
			t.Errorf("run %d: %s", run, s)
		}
		if r, err = Load(req.Dir, res.ID); err != nil {
			t.Fatal(err)
		}
	}
}

func TestStoppedRollbackSaysWhatWasLeftAlone(t *testing.T) {
	a := fake.New()
	req, r, _ := applied(t, a)
	s := a.Config.Settings["work_mem"]
	s.Value = "12345"
	a.Config.Settings["work_mem"] = s
	a.RestoreErr = map[string]error{"max_wal_size": errors.New("boom")}
	_, err := Rollback(context.Background(), a, r, req.Dir)
	for _, want := range []string{"boom", "someone else changed them since: work_mem"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("err lacks %q: %v", want, err)
		}
	}
}

func TestRollbackGoesOnPastASettingThatWouldChangeAnother(t *testing.T) {
	a := fake.New()
	req, r, res := applied(t, a)
	// The middle change, so that an older one comes after it.
	a.RestoreErr = map[string]error{"max_wal_size": engine.CoupledError{Reason: "it would move the other one"}}
	got, err := Rollback(context.Background(), a, r, req.Dir)
	if err == nil || !strings.Contains(err.Error(), "max_wal_size (it would move the other one)") ||
		strings.Contains(err.Error(), "stopped") {
		t.Errorf("err = %v", err)
	}
	if len(got.Restored) != 2 || len(got.Conflicting) != 1 || values(a) != "4 2048 4096" {
		t.Errorf("values %s, %+v", values(a), got)
	}
	if s := statuses(t, req.Dir, res.ID); s != "restored applied restored" {
		t.Errorf("statuses %s", s)
	}
}

// The rules of these settings judge the time of the last change themselves, but
// only when they can read it.
func TestRuleJudgedSettingWithAnUnreadTime(t *testing.T) {
	step := Step{Knob: "thread_cache_size", Increase: true}
	persisted := "20"
	timed := engine.SettingState{Persisted: &persisted, StoredAge: time.Hour}
	for name, c := range map[string]struct {
		in      Input
		state   engine.SettingState
		refused bool
	}{
		"read":            {Input{}, timed, false},
		"never set":       {Input{}, engine.SettingState{}, false},
		"persisted":       {Input{}, engine.SettingState{Persisted: &persisted}, true},
		"set at run time": {Input{}, engine.SettingState{Changed: true}, true},
		"ages unreadable": {Input{Settings: map[string]engine.Setting{safety.MySQLAgesUnreadable: {Value: "x"}}},
			timed, true},
	} {
		if why := staleEvidence(c.in, step, c.state, false); (why != "") != c.refused {
			t.Errorf("%s: %q", name, why)
		}
	}
}

// An existing lock file that cannot be written is still locked, and one that
// cannot be opened says so.
func TestLockOfAFileThatCannotBeWritten(t *testing.T) {
	const id = "20260102T150405Z-0a1b2c3d4e5f"
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, id+".lock"), nil, 0o400); err != nil {
		t.Fatal(err)
	}
	unlock, err := Lock(dir, id)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if _, err := Lock(dir, id); err == nil || errors.Is(err, ErrLockFile) || !strings.Contains(err.Error(), "in use") {
		t.Errorf("a second lock: %v", err)
	}
	if _, err := Lock(filepath.Join(dir, "no-such"), id); !errors.Is(err, ErrLockFile) {
		t.Errorf("no file: %v", err)
	}
}

const pool = "innodb_buffer_pool_size"

// poolRecord is a pool raised from 1 GiB to 2 GiB, on a server that now holds
// live and persisted.
func poolRecord(t *testing.T, live, persisted string) (*fake.Adapter, *Record, string) {
	t.Helper()
	a := fake.New()
	a.Config.Settings[pool] = setting(live, "B")
	a.Persisted = map[string]string{pool: persisted}
	a.Chunks = map[string]int64{pool: 1 << 20}
	r := &Record{
		Format: recordFormat, ID: "20260102T150405Z-0a1b2c3d4e5f", Engine: "mysql",
		Changes: []Entry{{Knob: pool, PreviousLive: "1073741824", New: "2147483648", Status: StatusApplied}},
	}
	dir := t.TempDir() + "/changes"
	if _, err := r.create(dir); err != nil {
		t.Fatal(err)
	}
	return a, r, dir
}

func TestRollbackOfTheBufferPool(t *testing.T) {
	ctx := context.Background()
	// Its own persisted value makes it ours, whatever it runs at.
	a, r, dir := poolRecord(t, "1610612736", "2147483648")
	res, err := Rollback(ctx, a, r, dir)
	if err != nil || !slices.Equal(res.Restored, []string{pool}) {
		t.Errorf("third size: %v, %+v", err, res)
	}
	// Someone else's persisted value does not.
	a, r, dir = poolRecord(t, "1610612736", "1610612736")
	if res, err = Rollback(ctx, a, r, dir); err == nil || len(res.LeftAlone) != 1 {
		t.Errorf("someone else: %v, %+v", err, res)
	}
	a, r, dir = poolRecord(t, "1610612736", "2147483648")
	a.Busy = map[string]string{pool: "a buffer pool resize is in progress"}
	if _, err = Rollback(ctx, a, r, dir); err == nil || !strings.Contains(err.Error(), "in progress") ||
		strings.Contains(err.Error(), "someone else") || len(a.Calls) != 0 {
		t.Errorf("resizing: %v, calls %q", err, a.Calls)
	}
}

// With the applied value still persisted, a running size is ours only on the
// way between the two, whichever way the change went.
func TestRollbackOfAPoolSetToAnotherSize(t *testing.T) {
	const gib4, gib8, gib16, gib32 = "4294967296", "8589934592", "17179869184", "34359738368"
	for _, tt := range []struct {
		name, previous, applied, live string
		ours                          bool
	}{
		{"below a raise", gib8, gib16, gib4, false},
		{"above a raise", gib8, gib16, gib32, false},
		{"at the earlier end", gib8, gib16, gib8, true},
		{"slightly short of the earlier one", gib8, gib16, "8573157376", true},
		{"on the way down", gib16, gib8, "12884901888", true},
		{"below a cut", gib16, gib8, gib4, false},
		{"above a cut", gib16, gib8, gib32, false},
	} {
		a, r, dir := poolRecord(t, tt.live, tt.applied)
		r.Changes[0].PreviousLive, r.Changes[0].New = tt.previous, tt.applied
		res, err := Rollback(context.Background(), a, r, dir)
		if tt.ours && (err != nil || len(res.Restored) != 1) {
			t.Errorf("%s: %v, %+v", tt.name, err, res)
		}
		if !tt.ours && (err == nil || len(res.LeftAlone) != 1 || len(a.Calls) != 0) {
			t.Errorf("%s: %v, %+v, calls %q", tt.name, err, res, a.Calls)
		}
	}
}

// decreaseRecord is a pool lowered from 4 GiB to 2 GiB whose persisted value
// is back at previousPersisted, nil for none, while it runs at live.
func decreaseRecord(t *testing.T, live string, previousPersisted *string) (*fake.Adapter, *Record, string) {
	t.Helper()
	a, r, dir := poolRecord(t, live, "")
	r.Changes[0].PreviousLive, r.Changes[0].New = "4294967296", "2147483648"
	r.Changes[0].PreviousPersisted = previousPersisted
	a.Persisted = map[string]string{}
	if previousPersisted != nil {
		a.Persisted[pool] = *previousPersisted
	}
	r.Target, r.Server.ID = "prod", "1"
	if err := r.save(dir); err != nil {
		t.Fatal(err)
	}
	return a, r, dir
}

// Once a restore has begun, the earlier persisted value may be back while the
// pool is still on its way. Only then is a size between the two ours.
func TestRollbackOfAPoolWhoseRestoreBegan(t *testing.T) {
	const gib1, gib2, gib3, gib4, gib5 = "1073741824", "2147483648", "3221225472", "4294967296", "5368709120"
	earlier := gib4
	for name, previous := range map[string]*string{"with a persisted value": &earlier, "without one": nil} {
		for _, tt := range []struct {
			live, persisted string // persisted "" is the earlier state
			begun           bool
			want            string
		}{
			{gib3, "", true, "restored"},
			{gib2, "", true, "restored"},
			{gib4, "", true, "already"},
			{gib3, "", false, "left alone"},
			{gib1, "", true, "left alone"},
			{gib5, "", true, "left alone"},
			{gib3, gib3, true, "left alone"},
		} {
			a, r, dir := decreaseRecord(t, tt.live, previous)
			r.Changes[0].RestoreBegun = tt.begun
			if tt.persisted != "" {
				a.Persisted[pool] = tt.persisted
			}
			res, err := Rollback(context.Background(), a, r, dir)
			got := "left alone"
			switch {
			case len(res.Restored) == 1:
				got = "restored"
			case len(res.Already) == 1:
				got = "already"
			}
			if got != tt.want || (err == nil) == (tt.want == "left alone") ||
				tt.want != "restored" && len(a.Calls) != 0 {
				t.Errorf("%s, %+v: %s, %v", name, tt, got, err)
			}
		}
	}
}

// restoreSpy looks at the rollback file as the first statement is sent.
type restoreSpy struct {
	*fake.Adapter
	before func()
}

func (s restoreSpy) Restore(ctx context.Context, name string, to engine.SettingState) error {
	s.before()
	return s.Adapter.Restore(ctx, name, to)
}

func TestRestoreMarker(t *testing.T) {
	ctx := context.Background()
	const gib2 = "2147483648"
	load := func(dir, id string) Entry {
		t.Helper()
		r, err := Load(dir, id)
		if err != nil {
			t.Fatal(err)
		}
		return r.Changes[0]
	}

	// Saved before the server is touched, and kept when the restore fails.
	a, r, dir := decreaseRecord(t, gib2, nil)
	a.Persisted[pool] = gib2
	a.RestoreErr = map[string]error{pool: errors.New("boom")}
	if load(dir, r.ID).RestoreBegun {
		t.Error("a marker before the rollback")
	}
	seen := false
	spy := restoreSpy{a, func() { seen = load(dir, r.ID).RestoreBegun }}
	if _, err := Rollback(ctx, spy, r, dir); err == nil || !seen || !load(dir, r.ID).RestoreBegun {
		t.Errorf("failed restore: %v, marked %t before", err, seen)
	}

	// A refusal that changed nothing leaves none.
	a, r, dir = decreaseRecord(t, gib2, nil)
	a.Persisted[pool] = gib2
	a.RestoreErr = map[string]error{pool: engine.CoupledError{Reason: "x"}}
	if _, err := Rollback(ctx, a, r, dir); err == nil || load(dir, r.ID).RestoreBegun {
		t.Errorf("refused restore: %v, %+v", err, load(dir, r.ID))
	}

	// A record that stays open ends cleanly when it is run again.
	a, r, dir = decreaseRecord(t, gib2, nil)
	a.Persisted[pool] = gib2
	r.KeepOpen = true
	if res, err := Rollback(ctx, a, r, dir); err != nil || len(res.Restored) != 1 {
		t.Fatalf("keep open: %v, %+v", err, res)
	}
	if res, err := Rollback(ctx, a, r, dir); err != nil || len(res.Already) != 1 ||
		load(dir, r.ID).Status != StatusApplied {
		t.Errorf("keep open again: %v, %+v", err, res)
	}

	// A marker that cannot be saved does not stop the restore.
	a, r, dir = decreaseRecord(t, gib2, nil)
	a.Persisted[pool] = gib2
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	res, err := Rollback(ctx, a, r, dir)
	if len(res.Restored) != 1 || err == nil || !strings.Contains(err.Error(), "could not be updated") ||
		len(res.unsaved) != 2 {
		t.Errorf("unsaved marker: %v, %+v", err, res)
	}
	if want := "SET GLOBAL " + pool + " = " + r.Changes[0].PreviousLive; !strings.Contains(err.Error(), want) ||
		!strings.Contains(err.Error(), "run the rollback again, which finishes the restore") {
		t.Errorf("unsaved marker does not say %q: %v", want, err)
	}
}

// A raise a configuration file may hold already is warned of, not refused.
func TestReloadIsWarnedOf(t *testing.T) {
	for reloaded, warned := range map[time.Duration]bool{time.Hour: true, 100 * time.Hour: false, 0: false} {
		a := fake.New()
		a.Reloaded = map[string]time.Duration{"max_wal_size": reloaded}
		req := request(t, a)
		req.Input.Recs[1] = because(req.Input.Recs[1], "checkpoints", "since statistics reset")
		var begun []string
		req.Begin = func(res Result) { begun = res.Warnings }
		res, err := Apply(context.Background(), req)
		if err != nil || values(a) != "2 2048 8192" || (len(begun) == 1) != warned || len(begun) != len(res.Warnings) {
			t.Errorf("loaded %s ago: %v, values %s, warnings %q", reloaded, err, values(a), begun)
		}
	}
}

func TestPoolThatEndsSlightlyShort(t *testing.T) {
	ctx := context.Background()
	a := fake.New()
	a.Config.Settings[pool] = setting("1073741824", "B")
	a.Chunks = map[string]int64{pool: 1 << 20}
	a.Short = map[string]int64{pool: 2 << 20}
	req := request(t, a)
	req.Engine = "mysql"
	req.Input = input(t, "mysql", "8.4.3", map[string]engine.Setting{
		pool: setting("1073741824", "B"), "max_connections": setting("100", ""),
		"sort_buffer_size": setting("262144", "B"), "join_buffer_size": setting("262144", "B"),
		"read_buffer_size": setting("131072", "B"), "read_rnd_buffer_size": setting("262144", "B"),
		"thread_stack": setting("1048576", "B"), "tmp_table_size": setting("16777216", "B"),
		"max_heap_table_size": setting("16777216", "B"), "binlog_cache_size": setting("32768", "B"),
		"innodb_buffer_pool_chunk_size": setting("134217728", "B"), "innodb_buffer_pool_instances": setting("8", ""),
		safety.MySQLPersistedRead: setting("yes", ""), safety.MySQLSizeSource: setting("COMMAND_LINE", ""),
		safety.MySQLChunkSource: setting("COMMAND_LINE", ""), safety.MySQLInstancesSource: setting("COMMAND_LINE", ""),
		"innodb_page_size": setting("16384", "B"),
		"innodb_buffer_pool_instances" + safety.MySQLPersisted:  setting("8", ""),
		"innodb_buffer_pool_chunk_size" + safety.MySQLPersisted: setting("134217728", "B"),
	},
		rec(pool, "1024", "2048", "MB"))
	res, err := Apply(ctx, req)
	if err != nil || len(res.Applied) != 1 {
		t.Fatalf("apply: %v, %+v", err, res)
	}
	// What was reached is told, not only what was asked for.
	if s := res.Applied[0]; s.Reached != "2145386496" || s.Now() != s.Reached ||
		s.Shortfall() != ", requested "+s.To+", within 0.5%" {
		t.Errorf("applied %+v, %q", s, s.Shortfall())
	}
	r, err := Load(req.Dir, res.ID)
	if err != nil {
		t.Fatal(err)
	}
	// The way back ends short of the earlier size too.
	got, err := Rollback(ctx, a, r, req.Dir)
	if err != nil || len(got.Restored) != 1 || a.Config.Settings[pool].Value != "1071644672" {
		t.Errorf("rollback: %v, %+v, %s", err, got, a.Config.Settings[pool].Value)
	}
}

func TestStandbyWarning(t *testing.T) {
	knobs := []string{"work_mem", "max_connections"}
	got := StandbyWarning(1, knobs)
	for _, want := range []string{"max_connections", "raise on every standby first", "lower on the primary first"} {
		if !strings.Contains(got, want) {
			t.Errorf("%q lacks %q", got, want)
		}
	}
	if StandbyWarning(0, knobs) != "" || StandbyWarning(1, []string{"work_mem"}) != "" {
		t.Error("warned without need")
	}
}
