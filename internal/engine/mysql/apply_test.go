// SPDX-License-Identifier: FSL-1.1-ALv2

package mysql

import (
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
			"innodb_buffer_pool_size": "134217728", "persisted_globals_load": "ON",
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
	)
	server := func(statuses ...string) (*variables, *Adapter) {
		v := vars()
		v.stuck, v.resize = true, statuses
		return v, adapter(v)
	}
	for name, statuses := range map[string][]string{
		"first failure":   {"", failed},
		"after another":   {old, old, failed},
		"seen running":    {failed, "Resizing hash tables.", failed},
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
		"seen running":     {refused, refused, refused, "Resizing hash tables.", "Completed resizing buffer pool at x."},
		"never seen at it": {refused, refused, refused, "Completed resizing buffer pool at x."},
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
