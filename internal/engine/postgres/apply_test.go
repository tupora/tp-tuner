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
	if warning, err := adapter(q).RestorePreflight(ctx); warning != "" || err != nil {
		t.Errorf("healthy: %q, %v", warning, err)
	}
	// postgresql.auto.conf alone only warns; apply still refuses it.
	q.results[unloadedSQL] = rows{own}
	warning, err := adapter(q).RestorePreflight(ctx)
	if err != nil || !strings.Contains(warning, auto) || !strings.Contains(warning, "other ALTER SYSTEM changes") {
		t.Errorf("auto.conf: %q, %v", warning, err)
	}
	if err := adapter(q).Preflight(ctx); err == nil || !strings.Contains(err.Error(), auto) {
		t.Errorf("Preflight = %v", err)
	}
	// Any other file refuses, and only those are named.
	q.results[unloadedSQL] = rows{hba, own}
	_, err = adapter(q).RestorePreflight(ctx)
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
		if _, err := adapter(q).RestorePreflight(ctx); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("RestorePreflight = %v, want %q", err, want)
		}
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
