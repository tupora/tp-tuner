// SPDX-License-Identifier: FSL-1.1-ALv2

package mysql

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"

	"github.com/tupora/tp-tuner/internal/change"
	"github.com/tupora/tp-tuner/internal/engine"
)

func fast(t *testing.T) {
	t.Helper()
	d, r, p := applyDeadline, resizeDeadline, pollInterval
	applyDeadline, resizeDeadline, pollInterval = 50*time.Millisecond, 50*time.Millisecond, time.Millisecond
	t.Cleanup(func() { applyDeadline, resizeDeadline, pollInterval = d, r, p })
}

// variables is a stand-in for the global and persisted variables of a server.
type variables struct {
	global, persisted map[string]string
	resize            []string // resize statuses, the last one stays
	fail              map[string]error
	stuck             bool // SET changes nothing that is running
	ran               []string
	grants            string // what SHOW GRANTS returns
	age               any    // seconds since the variable was set, nil when never
	source            string // of the value, as variables_info names it
	uptime            string // of the server, in seconds
	short             int    // what SET leaves the running value below the one asked for
	stopAt            string // the size a resize of the pool fails at
	onStatus          func(status string)
	pool              *poolModel // nil for a pool that holds what the variable reads
	onHeld            func()     // runs after the size held was read
	onSet             func()     // runs after a SET of the pool
}

// poolModel keeps apart what a server does with the buffer pool: the size it
// takes for its own, what the pool holds, and what the variable reads, which
// stays in variables.global. See innodb_buffer_pool_size_validate() and
// buf_pool_resize().
type poolModel struct {
	requested, held  int64
	chunk, instances int64   // 128M and one when zero
	lost             int64   // pages each chunk is short of
	fail             []int64 // what the next resizes that grow stop at, 0 for none
	sizes            int     // SETs seen
	refuse           int64   // a size the server refuses to resize to
	short            bool    // the variable reads the pages held, rounded up
}

const poolPage = 16 << 10

func (v *variables) poolRow() map[string]any {
	p := v.pool
	if p == nil {
		p = &poolModel{}
		p.held, _ = strconv.ParseInt(v.global[bufferPool], 10, 64)
	}
	chunk, instances := cmp.Or(p.chunk, 128<<20), cmp.Or(p.instances, 1)
	chunks := (p.held + chunk - 1) / chunk
	return map[string]any{
		"pages": p.held/poolPage - p.lost*chunks, "page": int64(poolPage),
		"chunk": chunk, "instances": instances, "large_page": int64(0),
	}
}

// resizePool is what a SET of the pool does. A size the server already takes
// for its own is written to the variable, and nothing else happens.
func (v *variables) resizePool(value string) {
	p := v.pool
	n, _ := strconv.ParseInt(value, 10, 64)
	step := cmp.Or(p.chunk, 128<<20) * cmp.Or(p.instances, 1)
	align := func(size int64) int64 { return (size + step - 1) / step * step }
	n = align(n)
	if n == p.refuse {
		v.resize = []string{poolSizeRefused}
		return
	}
	v.global[bufferPool] = strconv.FormatInt(n, 10)
	p.sizes++
	if n == p.requested {
		v.resize = []string{fmt.Sprintf("Size did not change (old size = new size = %d. Nothing to do.", n)}
		return
	}
	p.requested = n
	stop := int64(0)
	if n > p.held && len(p.fail) > 0 {
		stop, p.fail = p.fail[0], p.fail[1:]
	}
	if stop == 0 {
		p.held = n
		if p.short {
			chunk := cmp.Or(p.chunk, 128<<20)
			v.global[bufferPool] = strconv.FormatInt(align(n-p.lost*(n/chunk)*poolPage), 10)
		}
		v.resize = []string{fmt.Sprintf("Completed resizing buffer pool at 261231 11:00:%02d.", p.sizes)}
		return
	}
	p.held = stop
	v.global[bufferPool] = strconv.FormatInt(align(stop), 10)
	v.resize = []string{fmt.Sprintf("%s261231 11:00:%02d.", poolResizeFailed, p.sizes)}
}

var setRE = regexp.MustCompile("^SET (PERSIST|GLOBAL) `([a-z_]+)` = ([0-9]+)$")

func (v *variables) Query(_ context.Context, q string, args ...any) ([]map[string]any, error) {
	if err := v.fail[q]; err != nil {
		return nil, err
	}
	switch {
	case strings.HasPrefix(q, "SHOW GLOBAL VARIABLES WHERE"):
		name := strings.Split(q, "'")[1]
		if value, ok := v.global[name]; ok {
			return rows{variable(name, value)}, nil
		}
		return rows{}, nil
	case q == persistedValueSQL:
		if value, ok := v.persisted[args[0].(string)]; ok {
			return rows{{"value": value}}, nil
		}
		return rows{}, nil
	case q == storedAgeSQL:
		return rows{{"source": v.source, "age": v.age}}, nil
	case q == uptimeSQL:
		return rows{variable("Uptime", v.uptime)}, nil
	case q == persistedReadSQL:
		return rows{}, nil
	case q == poolHeldSQL:
		row := v.poolRow()
		if v.onHeld != nil {
			v.onHeld()
		}
		return rows{row}, nil
	case q == grantsSQL:
		return rows{{"Grants for t@%": v.grants}}, nil
	case q == poolResizeStateSQL:
		status := ""
		if len(v.resize) > 0 {
			status = v.resize[0]
			if len(v.resize) > 1 {
				v.resize = v.resize[1:]
			}
		}
		if v.onStatus != nil {
			v.onStatus(status)
		}
		return rows{variable("Innodb_buffer_pool_resize_status", status)}, nil
	}
	v.ran = append(v.ran, q)
	if m := setRE.FindStringSubmatch(q); m != nil {
		if m[1] == "PERSIST" {
			v.persisted[m[2]] = m[3]
		}
		if m[2] == bufferPool && v.pool != nil {
			v.resizePool(m[3])
			if v.onSet != nil {
				v.onSet()
			}
			return nil, nil
		}
		if !v.stuck {
			n, _ := strconv.Atoi(m[3])
			v.global[m[2]] = strconv.Itoa(n - v.short)
		}
		if m[2] == bufferPool && v.stopAt != "" {
			v.global[m[2]] = v.stopAt
			v.resize = []string{poolResizeFailed + "261231 11:00:00."}
		}
		return nil, nil
	}
	if name, ok := strings.CutPrefix(q, "RESET PERSIST IF EXISTS `"); ok {
		delete(v.persisted, strings.TrimSuffix(name, "`"))
		return nil, nil
	}
	return nil, fmt.Errorf("unexpected query: %s", q)
}

func vars() *variables {
	return &variables{
		global: map[string]string{
			"thread_cache_size": "9", "innodb_io_capacity": "200", "innodb_io_capacity_max": "2000",
			"innodb_buffer_pool_size": "134217728", "persisted_globals_load": "ON", "large_pages": "OFF",
		},
		persisted: map[string]string{},
		uptime:    "259200",
		fail:      map[string]error{},
	}
}

func TestStateAndProblems(t *testing.T) {
	ctx := context.Background()
	v := vars()
	a := adapter(v)
	s, err := a.State(ctx, "thread_cache_size")
	if err != nil || s.Live != "9" || s.Persisted != nil || s.Problem != "" {
		t.Fatalf("State = %+v, %v", s, err)
	}
	v.persisted["thread_cache_size"] = "20"
	if s, _ = a.State(ctx, "thread_cache_size"); !strings.Contains(s.Problem, "differs") {
		t.Errorf("Problem = %q", s.Problem)
	}
	v.persisted["thread_cache_size"] = "9"
	if s, _ = a.State(ctx, "thread_cache_size"); s.Problem != "" || *s.Persisted != "9" {
		t.Errorf("State = %+v", s)
	}
	v.persisted["thread_cache_size"] = "1; DROP"
	if s, _ = a.State(ctx, "thread_cache_size"); s.Problem == "" {
		t.Error("a persisted value that could not be restored is no problem")
	}
	v.global["thread_cache_size"], v.persisted = "ON", map[string]string{}
	if s, _ = a.State(ctx, "thread_cache_size"); s.Problem == "" {
		t.Error("a running value that could not be restored is no problem")
	}
	v.resize = []string{"Resizing also other hash tables."}
	if s, _ = a.State(ctx, bufferPool); !strings.Contains(s.Problem, "resize is in progress") {
		t.Errorf("Problem = %q", s.Problem)
	}
	// Removing a persisted buffer pool entry takes a second privilege.
	v.resize = nil
	for grants, ok := range map[string]bool{
		"GRANT SYSTEM_VARIABLES_ADMIN ON *.* TO `t`@`%`":                                    false,
		"GRANT PERSIST_RO_VARIABLES_ADMIN_X ON *.* TO `t`@`%`":                              false,
		"GRANT PERSIST_RO_VARIABLES_ADMIN,SYSTEM_VARIABLES_ADMIN ON *.* TO `t`@`%`":         true,
		"GRANT AUDIT_ADMIN,PERSIST_RO_VARIABLES_ADMIN ON *.* TO `t`@`%` WITH GRANT OPTION":  true,
		"GRANT AUDIT_ADMIN, PERSIST_RO_VARIABLES_ADMIN, XA_RECOVER_ADMIN ON *.* TO `t`@`%`": true,
		"GRANT PERSIST_RO_VARIABLES_ADMIN ON `app`.* TO `t`@`%`":                            false,
	} {
		v.grants = grants
		s, err := a.State(ctx, bufferPool)
		if err != nil || (s.Problem == "") != ok {
			t.Errorf("%s: State = %+v, %v", grants, s, err)
		}
	}
	// With an entry to go back to, nothing has to be removed.
	v.grants, v.persisted[bufferPool] = "", v.global[bufferPool]
	if s, _ = a.State(ctx, bufferPool); s.Problem != "" {
		t.Errorf("Problem = %q", s.Problem)
	}
	if _, err := a.State(ctx, "x`; DROP"); err == nil {
		t.Error("a bad name was read")
	}
	if _, err := a.State(ctx, "no_such"); err == nil {
		t.Error("an unknown variable was read")
	}
}

func TestSetAndRestore(t *testing.T) {
	fast(t)
	ctx := context.Background()
	v := vars()
	a := adapter(v)
	before, err := a.State(ctx, "thread_cache_size")
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Set(ctx, "thread_cache_size", "20"); err != nil {
		t.Fatal(err)
	}
	if err := a.Restore(ctx, "thread_cache_size", before); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"SET PERSIST `thread_cache_size` = 20",
		"SET GLOBAL `thread_cache_size` = 9",
		"RESET PERSIST IF EXISTS `thread_cache_size`",
	}
	if !slices.Equal(v.ran, want) || len(v.persisted) != 0 || v.global["thread_cache_size"] != "9" {
		t.Errorf("ran %q, persisted %v", v.ran, v.persisted)
	}

	v.ran = nil
	old := "9"
	if err := a.Restore(ctx, "thread_cache_size", engine.SettingState{Live: "9", Persisted: &old}); err != nil {
		t.Fatal(err)
	}
	if want := []string{"SET PERSIST `thread_cache_size` = 9"}; !slices.Equal(v.ran, want) {
		t.Errorf("ran %q", v.ran)
	}

	v.ran = nil
	for _, value := range []string{"-1", "1 ", "ON", "1; DROP TABLE t", ""} {
		if err := a.Set(ctx, "thread_cache_size", value); err == nil {
			t.Errorf("Set took %q", value)
		}
	}
	if len(v.ran) != 0 {
		t.Errorf("ran %q", v.ran)
	}

	v.stuck = true
	if err := a.Set(ctx, "thread_cache_size", "30"); err == nil || !strings.Contains(err.Error(), "instead of 30") {
		t.Errorf("a value that did not take effect: %v", err)
	}
}

func TestIOPairGuard(t *testing.T) {
	fast(t)
	ctx := context.Background()
	v := vars()
	a := adapter(v)
	if err := a.Set(ctx, ioCapacityKey, "4000"); err == nil || !strings.Contains(err.Error(), "would cap it") {
		t.Errorf("capacity above the max: %v", err)
	}
	if err := a.Set(ctx, ioMaxKey, "100"); err == nil || !strings.Contains(err.Error(), "would change it") {
		t.Errorf("max below the capacity: %v", err)
	}
	if err := a.Restore(ctx, ioMaxKey, engine.SettingState{Live: "100"}); err == nil {
		t.Error("restore lowered the max below the capacity")
	}
	if len(v.ran) != 0 {
		t.Fatalf("ran %q", v.ran)
	}
	if err := a.Set(ctx, ioMaxKey, "4000"); err != nil {
		t.Fatal(err)
	}
	if err := a.Set(ctx, ioCapacityKey, "4000"); err != nil {
		t.Fatal(err)
	}
}

// Only the conflict of the two I/O capacity settings is marked as one.
func TestRestoreThatWouldChangeAnotherSetting(t *testing.T) {
	fast(t)
	ctx := context.Background()
	v := vars()
	a := adapter(v)
	var coupled engine.CoupledError
	v.global["innodb_io_capacity"] = "3000"
	err := a.Restore(ctx, "innodb_io_capacity_max", engine.SettingState{Live: "2000"})
	if !errors.As(err, &coupled) || len(v.ran) != 0 {
		t.Errorf("below the capacity: %v, ran %q", err, v.ran)
	}
	v.global["innodb_io_capacity"] = "200"
	err = a.Restore(ctx, "innodb_io_capacity", engine.SettingState{Live: "3000"})
	if !errors.As(err, &coupled) || len(v.ran) != 0 {
		t.Errorf("above the maximum: %v, ran %q", err, v.ran)
	}
	v.global["innodb_io_capacity"] = "unknown"
	err = a.Restore(ctx, "innodb_io_capacity_max", engine.SettingState{Live: "2000"})
	if err == nil || errors.As(err, &coupled) {
		t.Errorf("a value that cannot be compared: %v", err)
	}
}

func TestBufferPoolWaitsForTheResize(t *testing.T) {
	fast(t)
	ctx := context.Background()
	v := vars()
	// Before the SET, and before the resize has started.
	v.resize = []string{"", "", "Resizing buffer pool from 134217728 to 268435456.", "Completed resizing buffer pool at x."}
	a := adapter(v)
	if err := a.Set(ctx, bufferPool, "268435456"); err != nil {
		t.Fatal(err)
	}
	if len(v.resize) != 1 {
		t.Errorf("returned before the resize was done: %q left", v.resize)
	}
	v.resize = []string{"Resizing buffer pool from a to b."}
	if err := a.Set(ctx, bufferPool, "134217728"); err == nil || !strings.Contains(err.Error(), "did not finish") {
		t.Errorf("an unfinished resize: %v", err)
	}
}

// The text is that of buf_pool_resize() in storage/innobase/buf/buf0buf.cc of
// MySQL 8.0 and 8.4; the time is as ut_sprintf_timestamp writes it. The server
// then reports the size it reached, not the one asked for.
func TestFailedResize(t *testing.T) {
	fast(t)
	resizeDeadline = time.Hour
	ctx := context.Background()
	const (
		old    = "Resizing buffer pool failed, finished resizing at 261230 09:00:00."
		failed = "Resizing buffer pool failed, finished resizing at 261231 10:00:00."
		// What the SET that goes before one after a failure ends with.
		unchanged = "Size did not change (old size = new size = 134217728. Nothing to do."
	)
	server := func(statuses ...string) (*variables, *Adapter) {
		v := vars()
		v.stuck, v.resize = true, statuses
		return v, adapter(v)
	}
	for name, statuses := range map[string][]string{
		"first failure":   {"", failed},
		"after another":   {old, old, old, unchanged, unchanged, unchanged, unchanged, failed},
		"seen running":    {failed, failed, failed, unchanged, unchanged, unchanged, unchanged, "Resizing hash tables.", failed},
		"after a success": {"Completed resizing buffer pool at 261230 09:00:00.", failed},
	} {
		_, a := server(statuses...)
		bounded, cancel := context.WithTimeout(ctx, 5*time.Second)
		err := a.Set(bounded, bufferPool, "268435456")
		if err == nil || !strings.Contains(err.Error(), "could not resize") || bounded.Err() != nil {
			t.Errorf("%s: Set = %v", name, err)
		}
		cancel()
	}

	// It is over: the pool is not busy, and can be set back.
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	v, a := server(failed)
	s, err := a.State(ctx, bufferPool)
	if err != nil || s.Busy != "" || s.Problem != "" && strings.Contains(s.Problem, "in progress") {
		t.Errorf("state = %+v, %v", s, err)
	}
	// An old failure does not fail a later change that the pool shows.
	v.stuck = false
	if err := a.Set(ctx, bufferPool, "268435456"); err != nil {
		t.Errorf("Set after an old failure: %v", err)
	}
	// Nor one that needs no resize.
	if err := a.Restore(ctx, bufferPool, engine.SettingState{Live: "268435456"}); err != nil {
		t.Errorf("Restore after an old failure: %v", err)
	}
}

// A pool lowered from 4 GiB to 2 GiB whose rollback ends part way, after each
// of its steps, is restored by running the rollback again.
func TestRestoreOfThePoolRunAgain(t *testing.T) {
	fast(t)
	ctx := context.Background()
	const gib2, gib3, gib4 = "2147483648", "3221225472", "4294967296"
	const id = "20260102T150405Z-0a1b2c3d4e5f"
	set := "SET GLOBAL `innodb_buffer_pool_size` = " + gib4
	reset := "RESET PERSIST IF EXISTS `innodb_buffer_pool_size`"
	for name, tt := range map[string]struct {
		persisted    bool // before the change
		fail, stopAt string
	}{
		"persisted before, the resize fails":             {persisted: true, stopAt: gib3},
		"SET GLOBAL fails":                               {fail: set},
		"RESET PERSIST fails":                            {fail: reset},
		"the resize fails":                               {stopAt: gib3},
		"nothing persisted, RESET after a failed resize": {fail: reset, stopAt: gib3},
	} {
		v := vars()
		v.global[bufferPool], v.persisted[bufferPool] = gib2, gib2
		previous := "null"
		if tt.persisted {
			previous = `"` + gib4 + `"`
		}
		dir := filepath.Join(t.TempDir(), "changes")
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		record := `{"format":1,"id":"` + id + `","target":"prod","engine":"mysql","server_version":"8.4.3",` +
			`"created":"2026-01-02T15:04:05Z","server":{"id":"1","endpoint":"h:1","role":"primary","instance":""},` +
			`"changes":[{"knob":"` + bufferPool + `","previous_live":"` + gib4 + `","previous_persisted":` +
			previous + `,"new":"` + gib2 + `","status":"applied"}]}`
		if err := os.WriteFile(filepath.Join(dir, id+".json"), []byte(record), 0o600); err != nil {
			t.Fatal(err)
		}
		rollback := func() error {
			r, err := change.Load(dir, id)
			if err != nil {
				t.Fatal(err)
			}
			_, err = change.Rollback(ctx, adapter(v), r, dir)
			return err
		}
		v.fail[tt.fail], v.stopAt = errors.New("lost"), tt.stopAt
		if tt.fail == "" {
			delete(v.fail, tt.fail)
		}
		if err := rollback(); err == nil {
			t.Errorf("%s: the first run did not fail", name)
		}
		clear(v.fail)
		v.stopAt, v.resize = "", nil
		err := rollback()
		kept, persisted := v.persisted[bufferPool]
		if err != nil || v.global[bufferPool] != gib4 || persisted != tt.persisted || persisted && kept != gib4 {
			t.Errorf("%s: %v, live %s, persisted %v", name, err, v.global[bufferPool], v.persisted)
		}
	}
}

// The text is that of innodb_buffer_pool_size_update() in
// storage/innobase/handler/ha_innodb.cc of MySQL 8.0 and 8.4. It is the same
// every time, so it may be what the status said before the SET.
func TestRefusedPoolSize(t *testing.T) {
	fast(t)
	grace := resizeGrace
	t.Cleanup(func() { resizeGrace = grace })
	resizeDeadline, resizeGrace = time.Hour, 20*time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	const refused = "Failed to validate requested buffer pool size."
	for name, statuses := range map[string][]string{
		"new":      {"", refused},
		"repeated": {refused},
	} {
		v := vars()
		v.stuck, v.resize = true, statuses
		bounded, stop := context.WithTimeout(ctx, 5*time.Second)
		err := adapter(v).Set(bounded, bufferPool, "268435456")
		if err == nil || !strings.Contains(err.Error(), "could not resize") || bounded.Err() != nil {
			t.Errorf("%s: Set = %v", name, err)
		}
		stop()
	}

	v := vars()
	v.resize = []string{refused}
	if s, err := adapter(v).State(ctx, bufferPool); err != nil || s.Busy != "" {
		t.Errorf("state = %+v, %v", s, err)
	}

	// The old words, then a resize that shows late and works: the running
	// value follows only when it has.
	resizeGrace = 5 * time.Second
	for name, statuses := range map[string][]string{
		"seen running": {refused, refused, refused, refused, refused, refused, refused,
			"Resizing hash tables.", "Completed resizing buffer pool at x."},
		"never seen at it": {refused, refused, refused, refused, refused, refused, refused,
			"Completed resizing buffer pool at x."},
	} {
		v := vars()
		v.stuck, v.resize = true, statuses
		v.onStatus = func(status string) {
			if strings.HasPrefix(status, "Completed") {
				v.global[bufferPool] = "268435456"
			}
		}
		if err := adapter(v).Set(ctx, bufferPool, "268435456"); err != nil {
			t.Errorf("%s: Set = %v", name, err)
		}
	}
}

func TestPreflight(t *testing.T) {
	ctx := context.Background()
	v := vars()
	if err := adapter(v).Preflight(ctx); err != nil {
		t.Fatal(err)
	}
	v.fail[persistedReadSQL] = errors.New("denied")
	if err := adapter(v).Preflight(ctx); err == nil || !strings.Contains(err.Error(), "cannot be read") {
		t.Errorf("Preflight = %v", err)
	}
	v.global["persisted_globals_load"] = "OFF"
	if err := adapter(v).Preflight(ctx); err == nil || !strings.Contains(err.Error(), "persisted_globals_load") {
		t.Errorf("Preflight = %v", err)
	}
}

const (
	pool2G = "2147483648"
	pool3G = "3221225472"
	pool4G = "4294967296"
	gib    = 1 << 30
)

func setPool(scope, value string) string {
	return "SET " + scope + " `" + bufferPool + "` = " + value
}

// pooled is a server whose pool is modelled: it takes requested for its own
// size, holds held, and its variable reads shown.
func pooled(shown string, requested, held int64) *variables {
	v := vars()
	v.global[bufferPool] = shown
	v.pool = &poolModel{requested: requested, held: held, lost: 1}
	return v
}

// rollbackOfPool is a rollback of a change that lowered the pool from 4 GiB to
// 2 GiB, with nothing persisted before.
func rollbackOfPool(t *testing.T, v *variables) func() (change.Restored, error) {
	t.Helper()
	const id = "20260102T150405Z-0a1b2c3d4e5f"
	dir := filepath.Join(t.TempDir(), "changes")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	record := `{"format":1,"id":"` + id + `","target":"prod","engine":"mysql","server_version":"8.4.3",` +
		`"created":"2026-01-02T15:04:05Z","server":{"id":"1","endpoint":"h:1","role":"primary","instance":""},` +
		`"changes":[{"knob":"` + bufferPool + `","previous_live":"` + pool4G + `","previous_persisted":null,` +
		`"new":"` + pool2G + `","status":"applied"}]}`
	if err := os.WriteFile(filepath.Join(dir, id+".json"), []byte(record), 0o600); err != nil {
		t.Fatal(err)
	}
	return func() (change.Restored, error) {
		r, err := change.Load(dir, id)
		if err != nil {
			t.Fatal(err)
		}
		return change.Rollback(context.Background(), adapter(v), r, dir)
	}
}

// restoredPool fails the test unless the run restored a pool that holds 4 GiB.
func restoredPool(t *testing.T, v *variables, res change.Restored, err error) {
	t.Helper()
	_, persisted := v.persisted[bufferPool]
	if err != nil || len(res.Restored) != 1 || v.pool.held != 4*gib || v.global[bufferPool] != pool4G || persisted {
		t.Errorf("Rollback = %+v, %v; held %d, variable %s, persisted %v", res, err, v.pool.held,
			v.global[bufferPool], v.persisted)
	}
}

// A resize that stops at 3 GiB leaves the server taking 4 GiB for its own, so
// that setting 4 GiB again writes the variable and nothing else.
func TestPoolRestoreRunAgainReallyResizes(t *testing.T) {
	fast(t)
	v := pooled(pool2G, 2*gib, 2*gib)
	v.persisted[bufferPool] = pool2G
	v.pool.fail = []int64{3 * gib, 3 * gib}
	rollback := rollbackOfPool(t, v)
	for _, run := range []string{"first", "second"} {
		v.ran = nil
		res, err := rollback()
		if err == nil || !strings.Contains(err.Error(), "could not resize") || len(res.Restored) != 0 {
			t.Fatalf("%s run: %+v, %v", run, res, err)
		}
		if v.pool.held != 3*gib || v.global[bufferPool] != pool3G {
			t.Fatalf("%s run: held %d, variable %s", run, v.pool.held, v.global[bufferPool])
		}
	}
	if want := []string{setPool("GLOBAL", pool3G), setPool("GLOBAL", pool4G),
		"RESET PERSIST IF EXISTS `" + bufferPool + "`"}; !slices.Equal(v.ran, want) {
		t.Errorf("the second run ran %q", v.ran)
	}
	res, err := rollback()
	restoredPool(t, v, res, err)
}

func TestPoolRestoreEndedAfterTellingTheSizeHeld(t *testing.T) {
	fast(t)
	v := pooled(pool2G, 2*gib, 2*gib)
	v.persisted[bufferPool] = pool2G
	v.pool.fail = []int64{3 * gib}
	rollback := rollbackOfPool(t, v)
	if _, err := rollback(); err == nil {
		t.Fatal("the first run did not fail")
	}
	v.fail[setPool("GLOBAL", pool4G)] = errors.New("lost")
	if _, err := rollback(); err == nil || v.pool.requested != 3*gib || v.pool.held != 3*gib {
		t.Fatalf("second run: %v, requested %d, held %d", err, v.pool.requested, v.pool.held)
	}
	clear(v.fail)
	res, err := rollback()
	restoredPool(t, v, res, err)
}

// Someone else set 4 GiB twice after a resize to it had stopped at 3 GiB.
func TestPoolVariableThePoolDoesNotHold(t *testing.T) {
	fast(t)
	ctx := context.Background()
	phantom := func() *variables {
		v := pooled(pool4G, 4*gib, 3*gib)
		v.persisted[bufferPool] = pool2G
		v.resize = []string{"Size did not change (old size = new size = " + pool4G + ". Nothing to do."}
		return v
	}

	v := phantom()
	delete(v.persisted, bufferPool)
	v.grants = "GRANT PERSIST_RO_VARIABLES_ADMIN ON *.* TO `t`@`%`"
	s, err := adapter(v).State(ctx, bufferPool)
	if err != nil || !strings.Contains(s.Unheld, "holds 3220832256") || s.Problem != s.Unheld {
		t.Errorf("State = %+v, %v", s, err)
	}

	// The variable reads the earlier value, which the pool does not have.
	v = phantom()
	res, err := rollbackOfPool(t, v)()
	restoredPool(t, v, res, err)

	v = phantom()
	if err := adapter(v).Set(ctx, bufferPool, pool4G); err != nil || v.pool.held != 4*gib {
		t.Errorf("Set = %v, held %d", err, v.pool.held)
	}
}

// A rollback that stopped at 3 GiB has removed the persisted entry, so that the
// server reads as before the change once someone sets 4 GiB again.
func TestPoolRestoreNotTakenForDone(t *testing.T) {
	fast(t)
	v := pooled(pool2G, 2*gib, 2*gib)
	v.persisted[bufferPool] = pool2G
	v.pool.fail = []int64{3 * gib}
	rollback := rollbackOfPool(t, v)
	if _, err := rollback(); err == nil {
		t.Fatal("the first run did not fail")
	}
	v.resizePool(pool4G)
	res, err := rollback()
	restoredPool(t, v, res, err)
}

// The resize writes the variable and then the status, between two reads.
func TestPoolFailureNamesTheSizeReadAfterIt(t *testing.T) {
	fast(t)
	v := vars()
	v.global[bufferPool] = pool2G
	v.stuck, v.resize = true, []string{"", poolResizeFailed + "261231 11:00:00."}
	a := adapter(v)
	v.onStatus = func(status string) {
		if resizeFailed(status) {
			v.global[bufferPool] = pool3G
		}
	}
	err := a.Set(context.Background(), bufferPool, pool4G)
	if err == nil || !strings.Contains(err.Error(), `it reports "`+pool3G+`" instead of `+pool4G) {
		t.Errorf("Set = %v", err)
	}
}

// What someone else does to the pool between the two reads that go before the
// SET of the size held.
var meanwhile = map[string]func(*variables){
	"a resize started": func(v *variables) { v.resize = []string{"Resizing also other hash tables."} },
	"a resize finished": func(v *variables) {
		v.resizePool("3758096384")
	},
	"only the variable changed":  func(v *variables) { v.global[bufferPool] = "3758096384" },
	"only the size held changed": func(v *variables) { v.pool.held = 7 << 29 },
}

// atRead runs do after the size held has been read that many times from now.
func atRead(v *variables, n int, do func(*variables)) {
	v.onHeld = func() {
		if n--; n == 0 {
			do(v)
		}
	}
}

// ended lets the resize that someone else started finish, at 3.5 GiB.
func ended(v *variables) {
	if len(v.resize) > 0 && strings.HasPrefix(v.resize[0], "Resizing also") {
		v.pool.requested = 0
		v.resizePool("3758096384")
	}
}

func TestPoolChangedBeforeTheSizeHeldIsSet(t *testing.T) {
	fast(t)
	ctx := context.Background()
	for name, do := range meanwhile {
		v := pooled(pool4G, 4*gib, 3*gib)
		a := adapter(v)
		atRead(v, 1, do)
		if err := a.Set(ctx, bufferPool, pool4G); err == nil || !strings.Contains(err.Error(), "changed meanwhile") ||
			len(v.ran) != 0 {
			t.Errorf("%s: Set = %v, ran %q", name, err, v.ran)
		}
		ended(v)
		if err := a.Set(ctx, bufferPool, pool4G); err != nil || v.pool.held != 4*gib {
			t.Errorf("%s: Set again = %v, held %d", name, err, v.pool.held)
		}

		v = pooled(pool2G, 2*gib, 2*gib)
		v.persisted[bufferPool] = pool2G
		v.pool.fail = []int64{3 * gib}
		rollback := rollbackOfPool(t, v)
		if _, err := rollback(); err == nil {
			t.Fatalf("%s: the first run did not fail", name)
		}
		v.ran = nil
		// State reads the size once, then Restore.
		atRead(v, 2, do)
		if _, err := rollback(); err == nil || !strings.Contains(err.Error(), "changed meanwhile") || len(v.ran) != 0 {
			t.Errorf("%s: Rollback = %v, ran %q", name, err, v.ran)
		}
		ended(v)
		res, err := rollback()
		restoredPool(t, v, res, err)
	}
}

// A pool that holds more than whole chunks has no size to set that is as large.
func TestPoolSizeBelowWhatIsHeldIsNotSet(t *testing.T) {
	fast(t)
	v := pooled("536870912", 512<<20, 2*128<<20-3*poolPage)
	v.pool.lost = 0
	err := adapter(v).Set(context.Background(), bufferPool, "536870912")
	if err == nil || !strings.Contains(err.Error(), "nothing was set, as 134217728 bytes") || len(v.ran) != 0 {
		t.Errorf("Set = %v, ran %q", err, v.ran)
	}
}

func TestPoolShrinkThatDidNotHappen(t *testing.T) {
	fast(t)
	v := pooled(pool2G, 2*gib, 3*gib)
	if err := adapter(v).Set(context.Background(), bufferPool, pool2G); err != nil || v.pool.held != 2*gib {
		t.Errorf("Set = %v, held %d", err, v.pool.held)
	}
	if want := []string{setPool("GLOBAL", pool3G), setPool("PERSIST", pool2G)}; !slices.Equal(v.ran, want) {
		t.Errorf("ran %q", v.ran)
	}
}

// A healthy pool is a little short of the variable, and is told nothing before
// its SET.
func TestPoolHealthy(t *testing.T) {
	fast(t)
	ctx := context.Background()
	for name, chunk := range map[string]int64{"1M chunks": 1 << 20, "128M chunks": 128 << 20} {
		v := pooled("134217728", 128<<20, 128<<20)
		v.pool.chunk = chunk
		a := adapter(v)
		if err := a.Set(ctx, bufferPool, "268435456"); err != nil {
			t.Errorf("%s: Set = %v", name, err)
		}
		if err := a.Restore(ctx, bufferPool, engine.SettingState{Live: "134217728"}); err != nil {
			t.Errorf("%s: Restore = %v", name, err)
		}
		want := []string{setPool("PERSIST", "268435456"), setPool("GLOBAL", "134217728"),
			"RESET PERSIST IF EXISTS `" + bufferPool + "`"}
		if !slices.Equal(v.ran, want) {
			t.Errorf("%s: ran %q", name, v.ran)
		}
		if s, err := a.State(ctx, bufferPool); err != nil || s.Unheld != "" {
			t.Errorf("%s: State = %+v, %v", name, s, err)
		}
	}
}

// The pages and sizes are those measured on MySQL 8.0.46 and 8.4.13.
func TestPoolSizeMatches(t *testing.T) {
	for name, tt := range map[string]struct {
		pages, chunk, largePage, size int64
		want                          bool
	}{
		"1M chunks, healthy":            {pages: 8161, chunk: 1 << 20, size: 128 << 20, want: true},
		"1M chunks, healthy at 256M":    {pages: 16320, chunk: 1 << 20, size: 256 << 20, want: true},
		"32M chunks, healthy":           {pages: 8190, chunk: 32 << 20, size: 128 << 20, want: true},
		"the failed resize as it reads": {pages: 14216, chunk: 1 << 20, size: 233832448, want: true},
		"and the same size set again":   {pages: 14216, chunk: 1 << 20, size: 512 << 20},
		"one 32M chunk missing":         {pages: 6144, chunk: 32 << 20, size: 128 << 20},
		"more held than asked":          {pages: 16384, chunk: 32 << 20, size: 128 << 20},
		"rounded up to large pages":     {pages: 8300, chunk: 128 << 20, largePage: 2 << 20, size: 128 << 20, want: true},
		"the same without large pages":  {pages: 8300, chunk: 128 << 20, size: 128 << 20},
	} {
		p := poolSize{held: tt.pages * poolPage, page: poolPage, chunk: tt.chunk, instances: 1, largePage: tt.largePage}
		if got := p.matches(tt.size); got != tt.want {
			t.Errorf("%s: matches = %v", name, got)
		}
	}
}

// Without PROCESS nothing tells what the pool holds, so nothing is a success.
func TestPoolSizeUnreadable(t *testing.T) {
	fast(t)
	ctx := context.Background()
	v := pooled(pool4G, 4*gib, 4*gib)
	v.persisted[bufferPool] = pool4G
	v.fail[poolHeldSQL] = &mysqldriver.MySQLError{Number: 1227, Message: "Access denied"}
	a := adapter(v)
	s, err := a.State(ctx, bufferPool)
	if err != nil || !strings.Contains(s.Problem, "PROCESS") || s.Problem != s.Unheld {
		t.Errorf("State = %+v, %v", s, err)
	}
	if err := a.Set(ctx, bufferPool, pool4G); err == nil || !strings.Contains(err.Error(), "cannot be read") {
		t.Errorf("Set = %v", err)
	}
	// The variable reads the earlier value, and that is not enough: the
	// restore is sent, and ends with an error until the size can be read.
	delete(v.persisted, bufferPool)
	rollback := rollbackOfPool(t, v)
	v.ran = nil
	res, err := rollback()
	if err == nil || len(res.Already)+len(res.Restored) != 0 || !slices.Contains(v.ran, setPool("GLOBAL", pool4G)) {
		t.Errorf("Rollback = %+v, %v, ran %q", res, err, v.ran)
	}
	clear(v.fail)
	if res, err = rollback(); err != nil || len(res.Already) != 1 {
		t.Errorf("Rollback once readable = %+v, %v", res, err)
	}
}

// With several instances the size held can round up to the size asked for, and
// then no size that shrinks nothing differs from it.
func TestPoolShortByLessThanAStep(t *testing.T) {
	fast(t)
	const eight = "8589934592"
	v := pooled(eight, 8*gib, 8*gib-4*128<<20)
	v.pool.instances = 8
	err := adapter(v).Set(context.Background(), bufferPool, eight)
	var final engine.NoRerunError
	if !errors.As(err, &final) || !strings.Contains(err.Error(), "the pool holds 8052080640 bytes, not "+eight) ||
		!strings.Contains(err.Error(), "use SET GLOBAL, not SET PERSIST, to set "+bufferPool+" to a size other than "+eight) ||
		!strings.Contains(err.Error(), "run the rollback again afterwards") {
		t.Errorf("Set = %v", err)
	}
	if want := []string{setPool("PERSIST", eight)}; !slices.Equal(v.ran, want) {
		t.Errorf("ran %q", v.ran)
	}
}

// A pool that reads a step more than it was set to is not for apply to change.
// A rollback goes on as before.
func TestPoolRefusedWithLargePages(t *testing.T) {
	fast(t)
	for name, tt := range map[string]struct {
		set  func(*variables)
		want string
	}{
		"on":      {func(v *variables) { v.global[largePagesKey] = "ON" }, "large_pages is ON"},
		"missing": {func(v *variables) { delete(v.global, largePagesKey) }, "large pages cannot be read"},
	} {
		v := pooled(pool2G, 2*gib, 2*gib)
		v.persisted[bufferPool] = pool2G
		tt.set(v)
		s, err := adapter(v).State(context.Background(), bufferPool)
		if err != nil || !strings.Contains(s.Problem, tt.want) || len(v.ran) != 0 {
			t.Errorf("%s: State = %+v, %v, ran %q", name, s, err, v.ran)
		}
		res, err := rollbackOfPool(t, v)()
		restoredPool(t, v, res, err)
	}
}

// What someone else does once the SET of the size held has settled, and before
// the target is set.
var afterwards = map[string]struct {
	do func(*variables)
	// theirs is the persisted value they leave, if any.
	theirs string
}{
	"set persist": {func(v *variables) {
		v.persisted[bufferPool] = "3758096384"
		v.resizePool("3758096384")
	}, "3758096384"},
	"set persist_only":  {func(v *variables) { v.persisted[bufferPool] = "3758096384" }, "3758096384"},
	"set global":        {func(v *variables) { v.resizePool("3758096384") }, ""},
	"a resize started":  {func(v *variables) { v.resize = []string{"Resizing also other hash tables."} }, ""},
	"size held changed": {func(v *variables) { v.pool.held = 7 << 29 }, ""},
}

// afterSettled runs do after the next SET of the pool, once the two status
// reads that find it settled are over.
func afterSettled(v *variables, do func(*variables)) {
	v.onSet = func() {
		v.onSet = nil
		reads := 0
		v.onStatus = func(string) {
			if reads++; reads == 2 {
				v.onStatus = nil
				do(v)
			}
		}
	}
}

func TestPoolChangedAfterTheSizeHeldIsSet(t *testing.T) {
	fast(t)
	ctx := context.Background()
	for name, tt := range afterwards {
		v := pooled(pool4G, 4*gib, 3*gib)
		afterSettled(v, tt.do)
		err := adapter(v).Set(ctx, bufferPool, pool4G)
		if err == nil || !strings.Contains(err.Error(), "changed meanwhile, so nothing more was set") ||
			!slices.Equal(v.ran, []string{setPool("GLOBAL", pool3G)}) || v.persisted[bufferPool] != tt.theirs {
			t.Errorf("%s: Set = %v, ran %q, persisted %v", name, err, v.ran, v.persisted)
		}

		v = pooled(pool2G, 2*gib, 2*gib)
		v.persisted[bufferPool] = pool2G
		v.pool.fail = []int64{3 * gib}
		rollback := rollbackOfPool(t, v)
		if _, err := rollback(); err == nil {
			t.Fatalf("%s: the first run did not fail", name)
		}
		v.ran = nil
		afterSettled(v, tt.do)
		_, err = rollback()
		if err == nil || !strings.Contains(err.Error(), "changed meanwhile, so nothing more was set") ||
			!slices.Equal(v.ran, []string{setPool("GLOBAL", pool3G)}) || v.persisted[bufferPool] != tt.theirs {
			t.Errorf("%s: Rollback = %v, ran %q, persisted %v", name, err, v.ran, v.persisted)
		}

		// A persisted value of theirs is left alone and reported. Without one,
		// the restore is still the unfinished one.
		ended(v)
		v.ran = nil
		res, err := rollback()
		if tt.theirs == "" {
			restoredPool(t, v, res, err)
		} else if len(res.LeftAlone) != 1 || err == nil || !strings.Contains(err.Error(), "someone else changed them") ||
			len(v.ran) != 0 || v.persisted[bufferPool] != tt.theirs {
			t.Errorf("%s: Rollback again = %+v, %v, ran %q", name, res, err, v.ran)
		}
	}
}

// The size held is rounded up to a step of all instances, so that the SET of it
// grows the pool, and that can fail. Neither stops the SET of the target.
func TestPoolSizeHeldThatRoundsUp(t *testing.T) {
	fast(t)
	for name, fail := range map[string][]int64{"it grows": nil, "it fails": {11 << 28}} {
		v := pooled(pool4G, 4*gib, 5<<29)
		v.pool.instances, v.pool.fail = 8, fail
		err := adapter(v).Set(context.Background(), bufferPool, pool4G)
		if want := []string{setPool("GLOBAL", pool3G), setPool("PERSIST", pool4G)}; err != nil ||
			v.pool.held != 4*gib || !slices.Equal(v.ran, want) {
			t.Errorf("%s: Set = %v, held %d, ran %q", name, err, v.pool.held, v.ran)
		}
	}
}

// A SET PERSIST_ONLY before the SET of the size held changes nothing else.
func TestPoolPersistedBeforeTheSizeHeldIsSet(t *testing.T) {
	fast(t)
	v := pooled(pool4G, 4*gib, 3*gib)
	atRead(v, 1, func(v *variables) { v.persisted[bufferPool] = "3758096384" })
	err := adapter(v).Set(context.Background(), bufferPool, pool4G)
	if err == nil || !strings.Contains(err.Error(), "changed meanwhile, so nothing was set") || len(v.ran) != 0 {
		t.Errorf("Set = %v, ran %q", err, v.ran)
	}
}

// What a rollback that could not save its marker tells to do: set the earlier
// size by hand, which a pool left short only shows, and run it again.
func TestPoolRestoreAfterTheEarlierSizeSetByHand(t *testing.T) {
	fast(t)
	v := pooled(pool4G, 4*gib, 3*gib)
	v.resize = []string{"Size did not change (old size = new size = " + pool4G + ". Nothing to do."}
	res, err := rollbackOfPool(t, v)()
	restoredPool(t, v, res, err)
}

// With 2048 chunks of 32M the page each one loses adds up to a chunk, so that
// the variable ends a step short after the SET of the size held.
func TestPoolEndsShortByAStep(t *testing.T) {
	fast(t)
	ctx := context.Background()
	const (
		chunk = 32 << 20
		held  = "68719476736" // 64 GiB
		asked = "85899345920" // 80 GiB
	)
	short := func() *variables {
		v := pooled(asked, 80*gib, 64*gib)
		v.pool.chunk, v.pool.short = chunk, true
		v.global[poolChunkKey] = strconv.Itoa(chunk)
		return v
	}
	v := short()
	err := adapter(v).Set(ctx, bufferPool, asked)
	if want := []string{setPool("GLOBAL", held), setPool("PERSIST", asked)}; err != nil ||
		!slices.Equal(v.ran, want) {
		t.Errorf("Set = %v, ran %q", err, v.ran)
	}

	step := func(n int64) string { return strconv.FormatInt(64*gib+n*chunk, 10) }
	for name, do := range map[string]func(*variables){
		"larger":                 func(v *variables) { v.global[bufferPool] = step(1) },
		"further below":          func(v *variables) { v.global[bufferPool] = step(-2) },
		"not by a whole step":    func(v *variables) { v.global[bufferPool] = strconv.FormatInt(64*gib-chunk/2, 10) },
		"a chunk less held":      func(v *variables) { v.pool.held, v.global[bufferPool] = 64*gib-chunk, step(-1) },
		"persisted meanwhile":    func(v *variables) { v.persisted[bufferPool] = asked },
		"what was held is shown": func(v *variables) { v.global[bufferPool] = asked },
		// The same values, but not the resize that this SET ended with.
		"resized since": func(v *variables) { v.resize = []string{"Completed resizing buffer pool at 261231 11:00:59."} },
	} {
		v := short()
		afterSettled(v, do)
		err := adapter(v).Set(ctx, bufferPool, asked)
		if err == nil || !strings.Contains(err.Error(), "changed meanwhile, so nothing more was set") ||
			!slices.Equal(v.ran, []string{setPool("GLOBAL", held)}) {
			t.Errorf("%s: Set = %v, ran %q", name, err, v.ran)
		}
	}
}

// Someone else's resize to one step lower that starts between the reads of the
// check after the SET of the size held shows all that an own one would, except
// in the status read last.
func TestPoolResizedDuringTheCheckOfTheSizeHeld(t *testing.T) {
	fast(t)
	const (
		chunk = 32 << 20
		held  = "68719476736" // 64 GiB
		asked = "85899345920" // 80 GiB
	)
	for name, status := range map[string]string{
		"ended":   "Completed resizing buffer pool at 261231 11:00:59.",
		"running": "Resizing also other hash tables.",
	} {
		v := pooled(asked, 80*gib, 64*gib)
		v.pool.chunk, v.pool.short = chunk, true
		v.global[poolChunkKey] = strconv.Itoa(chunk)
		v.onSet = func() {
			v.onSet = nil
			reads := 0
			v.onStatus = func(string) {
				// Two reads find it settled, and the third begins the check.
				if reads++; reads == 3 {
					v.onStatus = nil
					v.resize = []string{status}
					v.global[bufferPool] = strconv.FormatInt(64*gib-chunk, 10)
				}
			}
		}
		err := adapter(v).Set(context.Background(), bufferPool, asked)
		if err == nil || !strings.Contains(err.Error(), "changed meanwhile, so nothing more was set") ||
			!slices.Equal(v.ran, []string{setPool("GLOBAL", held)}) {
			t.Errorf("%s: Set = %v, ran %q", name, err, v.ran)
		}
	}
}

// The size held rounds up past the target, so that nothing is set first, and
// the server takes the target for its own once it has been set.
func TestPoolPastTheTargetIsStuck(t *testing.T) {
	fast(t)
	const target = "3758096384" // 3.5 GiB, no multiple of the 1 GiB step
	v := pooled(pool3G, 3*gib, 3*gib)
	v.pool.instances, v.pool.fail = 8, []int64{13 << 28}
	err := adapter(v).Set(context.Background(), bufferPool, target)
	var final engine.NoRerunError
	if !errors.As(err, &final) || !strings.Contains(err.Error(), "setting "+target+" again would not resize it") ||
		!slices.Equal(v.ran, []string{setPool("PERSIST", target)}) {
		t.Errorf("Set = %v, ran %q", err, v.ran)
	}
}

// A server that refuses the size set first leaves the variable as it was. The
// run goes on to the target once and ends.
func TestPoolSizeHeldRefused(t *testing.T) {
	fast(t)
	v := pooled(pool4G, 4*gib, 3*gib)
	v.pool.refuse = 3 * gib
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := adapter(v).Set(ctx, bufferPool, pool4G)
	want := []string{setPool("GLOBAL", pool3G), setPool("PERSIST", pool4G)}
	if err == nil || !strings.Contains(err.Error(), "but the pool holds") || ctx.Err() != nil ||
		!slices.Equal(v.ran, want) {
		t.Errorf("Set = %v, ran %q", err, v.ran)
	}
}
