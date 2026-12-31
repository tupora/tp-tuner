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

func fast(t *testing.T) {
	t.Helper()
	d, p, s := applyDeadline, pollInterval, reloadSettle
	applyDeadline, pollInterval, reloadSettle = 50*time.Millisecond, time.Millisecond, time.Millisecond
	t.Cleanup(func() { applyDeadline, pollInterval, reloadSettle = d, p, s })
}

// recorder wraps canned rows and keeps the statements that change the server.
type recorder struct {
	*canned
	ran  []string
	live []string // successive values of the setting, the last one stays
}

func (r *recorder) Query(ctx context.Context, sql string, args ...any) ([]map[string]any, error) {
	switch {
	case strings.HasPrefix(sql, "ALTER SYSTEM"):
		r.ran = append(r.ran, sql)
		return nil, r.errs[sql]
	case sql == reloadSQL:
		r.ran = append(r.ran, sql)
		return rows{{"ok": true}}, nil
	case sql == liveSQL:
		v := r.live[0]
		if len(r.live) > 1 {
			r.live = r.live[1:]
		}
		return rows{{"setting": v}}, nil
	}
	return r.canned.Query(ctx, sql, args...)
}

func healthy(major int) *recorder {
	q := server(major)
	q.results[applyRolesSQL] = rows{{"superuser": major < 15, "may_reload": true, "allow_alter_system": "on"}}
	q.results[fileErrorsSQL] = rows{}
	q.results[unloadedSQL] = rows{}
	return &recorder{canned: q}
}

func TestPreflight(t *testing.T) {
	ctx := context.Background()
	for _, major := range []int{13, 15, 18} {
		if err := adapter(healthy(major)).Preflight(ctx); err != nil {
			t.Errorf("%d: %v", major, err)
		}
	}
	cases := map[string]struct {
		major  int
		change func(q *recorder)
	}{
		"only a superuser": {14, func(q *recorder) {
			q.results[applyRolesSQL] = rows{{"superuser": false, "may_reload": true}}
		}},
		"pg_reload_conf": {16, func(q *recorder) {
			q.results[applyRolesSQL] = rows{{"superuser": false, "may_reload": false}}
		}},
		"allow_alter_system": {17, func(q *recorder) {
			q.results[applyRolesSQL] = rows{{"may_reload": true, "allow_alter_system": "off"}}
		}},
		"have 1 error": {16, func(q *recorder) {
			q.results[fileErrorsSQL] = rows{{"file": "/d/postgresql.conf", "line": int64(3), "error": "invalid value"}}
		}},
		"since the last reload": {16, func(q *recorder) {
			q.results[unloadedSQL] = rows{{"file": "/d/pg_hba.conf"}}
		}},
		"check the configuration files for errors": {16, func(q *recorder) {
			q.errs[fileErrorsSQL] = errors.New("permission denied for view pg_file_settings")
		}},
		"unloaded edits": {16, func(q *recorder) {
			q.errs[unloadedSQL] = errors.New("permission denied for function pg_stat_file")
		}},
	}
	for want, c := range cases {
		q := healthy(c.major)
		c.change(q)
		if err := adapter(q).Preflight(ctx); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Preflight = %v, want %q", err, want)
		}
	}
}

func TestRestorePreflight(t *testing.T) {
	ctx := context.Background()
	const auto = "/d/postgresql.auto.conf"
	own := map[string]any{"file": auto, "auto": true}
	hba := map[string]any{"file": "/d/pg_hba.conf", "auto": false}

	q := healthy(16)
	// The waiting settings are not looked at while no file is newer.
	if warning, err := adapter(q).RestorePreflight(ctx, nil); warning != "" || err != nil {
		t.Errorf("healthy: %q, %v", warning, err)
	}
	// postgresql.auto.conf alone, with nothing foreign, is fine; apply still
	// refuses it.
	q.results[unloadedSQL] = rows{own}
	q.results[waitingSQL] = rows{}
	if warning, err := adapter(q).RestorePreflight(ctx, nil); warning != "" || err != nil {
		t.Errorf("auto.conf: %q, %v", warning, err)
	}
	if err := adapter(q).Preflight(ctx); err == nil || !strings.Contains(err.Error(), auto) {
		t.Errorf("Preflight = %v", err)
	}
	// Any other file refuses, and only those are named.
	q.results[unloadedSQL] = rows{hba, own}
	_, err := adapter(q).RestorePreflight(ctx, nil)
	if err == nil || !strings.Contains(err.Error(), "pg_hba.conf") || strings.Contains(err.Error(), "auto.conf") ||
		!strings.Contains(err.Error(), "pg_reload_conf()") {
		t.Errorf("other file: %v", err)
	}

	for want, change := range map[string]func(q *recorder){
		"fix them first": func(q *recorder) {
			q.results[fileErrorsSQL] = rows{{"file": "/d/postgresql.conf", "line": int64(3), "error": "syntax error"}}
		},
		"files for errors": func(q *recorder) { q.errs[fileErrorsSQL] = errors.New("permission denied") },
		"unloaded edits":   func(q *recorder) { q.errs[unloadedSQL] = errors.New("permission denied") },
		"pg_reload_conf": func(q *recorder) {
			q.results[applyRolesSQL] = rows{{"superuser": false, "may_reload": false}}
		},
	} {
		q := healthy(16)
		change(q)
		if _, err := adapter(q).RestorePreflight(ctx, nil); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("RestorePreflight = %v, want %q", err, want)
		}
	}
}

// waitingRow is one row of waitingSQL; stored nil means no entry in the file.
func waitingRow(name string, stored any, live, unit, context string, fromAuto bool) map[string]any {
	return map[string]any{
		"name": name, "stored": stored, "live": live, "unit": unit, "context": context, "from_auto": fromAuto,
	}
}

func TestRestorePreflightWaitingChanges(t *testing.T) {
	ctx := context.Background()
	applied, before := "8192", "4096"
	mine := engine.Owned{"work_mem": {&applied, nil}, "max_wal_size": {&applied, &before}}
	const secret = "host=db password=hunter2"
	for name, c := range map[string]struct {
		row     map[string]any
		foreign bool
	}{
		"loaded, same text":   {waitingRow("DateStyle", "ISO, MDY", "ISO, MDY", "", "user", true), false},
		"loaded, same number": {waitingRow("cpu_tuple_cost", "0.010", "0.01", "", "user", true), false},
		"loaded, with a unit": {waitingRow("temp_buffers", "64MB", "8192", "8kB", "user", true), false},
		"loaded, spaced unit": {waitingRow("temp_buffers", "64 MB", "8192", "8kB", "user", true), false},
		"loaded, a fraction":  {waitingRow("maintenance_work_mem", "0.5GB", "524288", "kB", "user", true), false},
		"other size":          {waitingRow("temp_buffers", "32MB", "8192", "8kB", "user", true), true},
		"other number":        {waitingRow("cpu_tuple_cost", "0.02", "0.01", "", "user", true), true},
		"a time unit":         {waitingRow("statement_timeout", "5s", "5000", "ms", "user", true), true},
		"a size for a number": {waitingRow("max_wal_senders", "1MB", "1048576", "", "sighup", true), true},
		"same, from elsewhere": {
			waitingRow("temp_buffers", "8192", "8192", "8kB", "user", false), true,
		},
		"a password":      {waitingRow("primary_conninfo", secret, "", "", "sighup", false), true},
		"a waiting reset": {waitingRow("log_temp_files", nil, "10", "kB", "superuser", true), true},
		"unknown setting": {waitingRow("ext.setting", "1", "", "", "", false), true},
		"needs a restart": {waitingRow("shared_buffers", "1GB", "16384", "8kB", "postmaster", false), false},
		"ours, applied":   {waitingRow("work_mem", "8192", "4096", "kB", "user", false), false},
		"ours, none":      {waitingRow("work_mem", nil, "8192", "kB", "user", true), false},
		"ours, previous":  {waitingRow("max_wal_size", "4096", "8192", "MB", "sighup", true), false},
		"ours, reset":     {waitingRow("max_wal_size", nil, "8192", "MB", "sighup", true), true},
		"ours, third value": {
			waitingRow("work_mem", "1234", "4096", "kB", "user", false), true,
		},
		"ours, third value loaded": {waitingRow("work_mem", "1234", "1234", "kB", "user", true), false},
	} {
		q := healthy(16)
		q.results[unloadedSQL] = rows{{"file": "/d/postgresql.auto.conf", "auto": true}}
		q.results[waitingSQL] = rows{c.row}
		warning, err := adapter(q).RestorePreflight(ctx, mine)
		if warning != "" || (err != nil) != c.foreign {
			t.Errorf("%s: %q, %v", name, warning, err)
			continue
		}
		if err == nil {
			continue
		}
		if !strings.Contains(err.Error(), c.row["name"].(string)) || !strings.Contains(err.Error(), "pg_reload_conf()") {
			t.Errorf("%s: %v", name, err)
		}
		if strings.Contains(err.Error(), "hunter2") || strings.Contains(err.Error(), "host=") {
			t.Errorf("%s: the error holds a value: %v", name, err)
		}
	}

	// All foreign names are given, and a check that fails refuses.
	q := healthy(16)
	q.results[unloadedSQL] = rows{{"file": "/d/postgresql.auto.conf", "auto": true}}
	q.results[waitingSQL] = rows{
		waitingRow("a_setting", "1", "2", "", "user", true), waitingRow("b_setting", "1", "2", "", "user", true),
	}
	if _, err := adapter(q).RestorePreflight(ctx, mine); err == nil || !strings.Contains(err.Error(), "a_setting, b_setting") {
		t.Errorf("two waiting: %v", err)
	}
	q.errs[waitingSQL] = errors.New("permission denied")
	if _, err := adapter(q).RestorePreflight(ctx, mine); err == nil || !strings.Contains(err.Error(), "permission denied") {
		t.Errorf("unreadable: %v", err)
	}
}

func TestState(t *testing.T) {
	ctx := context.Background()
	query := fmt.Sprintf(stateSQLFormat, parameterPrivilege)
	row := func(source, settingContext string, persisted any, may bool) rows {
		return rows{{"setting": "4096", "source": source, "context": settingContext, "persisted": persisted, "may_alter": may}}
	}
	for _, c := range []struct {
		rows    rows
		problem string
	}{
		{row("default", "user", nil, true), ""},
		{row("configuration file", "sighup", "4MB", true), ""},
		{row("command line", "user", nil, true), "does not override"},
		{row("environment variable", "user", nil, true), "does not override"},
		{row("database", "user", nil, true), "does not override"},
		{row("user", "user", nil, true), "does not override"},
		{row("session", "user", nil, true), "does not override"},
		{row("default", "postmaster", nil, true), "reload does not change"},
		{row("configuration file", "user", "4MB'; DROP", true), "could not be restored"},
		{row("default", "user", nil, false), "GRANT ALTER SYSTEM ON PARAMETER work_mem"},
	} {
		q := healthy(16)
		q.results[query] = c.rows
		s, err := adapter(q).State(ctx, "work_mem")
		if err != nil {
			t.Fatal(err)
		}
		if (c.problem == "") != (s.Problem == "") || !strings.Contains(s.Problem, c.problem) {
			t.Errorf("%v: problem = %q, want %q", c.rows, s.Problem, c.problem)
		}
		if p, ok := c.rows[0]["persisted"].(string); ok != (s.Persisted != nil) || (ok && *s.Persisted != p) {
			t.Errorf("persisted = %v", s.Persisted)
		}
	}
}

func TestSetAndRestore(t *testing.T) {
	fast(t)
	ctx := context.Background()
	q := healthy(16)
	q.live = []string{"4096", "8192"}
	a := adapter(q)
	if err := a.Set(ctx, "work_mem", "8192"); err != nil {
		t.Fatal(err)
	}
	q.live = []string{"4096"}
	if err := a.Restore(ctx, "work_mem", engine.SettingState{Live: "4096"}); err != nil {
		t.Fatal(err)
	}
	old := "4MB"
	if err := a.Restore(ctx, "work_mem", engine.SettingState{Live: "4096", Persisted: &old}); err != nil {
		t.Fatal(err)
	}
	want := []string{
		`ALTER SYSTEM SET "work_mem" TO '8192'`, reloadSQL,
		`ALTER SYSTEM RESET "work_mem"`, reloadSQL,
		`ALTER SYSTEM SET "work_mem" TO '4MB'`, reloadSQL,
	}
	if !slices.Equal(q.ran, want) {
		t.Errorf("ran %q", q.ran)
	}

	q.ran = nil
	for _, value := range []string{"'; DROP TABLE t; --", `a\b`, "4  MB", "", "4MB\n"} {
		if err := a.Set(ctx, "work_mem", value); err == nil {
			t.Errorf("Set took %q", value)
		}
	}
	if err := a.Set(ctx, `work_mem" TO '1'; --`, "1"); err == nil {
		t.Error("Set took a bad name")
	}
	if len(q.ran) != 0 {
		t.Errorf("ran %q", q.ran)
	}

	q.live = []string{"4096"}
	if err := a.Set(ctx, "work_mem", "8192"); err == nil || !strings.Contains(err.Error(), "instead of 8192") {
		t.Errorf("a value that did not take effect: %v", err)
	}
	q.errs[`ALTER SYSTEM SET "work_mem" TO '1'`] = errors.New("permission denied")
	q.ran = nil
	if err := a.Set(ctx, "work_mem", "1"); err == nil || slices.Contains(q.ran, reloadSQL) {
		t.Errorf("reloaded after a refused ALTER SYSTEM: %v", err)
	}
}
