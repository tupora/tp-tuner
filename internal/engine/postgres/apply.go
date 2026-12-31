// SPDX-License-Identifier: FSL-1.1-ALv2

package postgres

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/tupora/tp-tuner/internal/engine"
)

const (
	applyRolesSQL = `SELECT current_setting('is_superuser') = 'on' AS superuser,
       has_function_privilege('pg_reload_conf()', 'EXECUTE') AS may_reload,
       coalesce(current_setting('allow_alter_system', true), 'on') AS allow_alter_system`

	// A postmaster setting that "could not be applied" only awaits a restart.
	fileErrorsSQL = `SELECT coalesce(f.sourcefile, '') AS file, coalesce(f.sourceline, 0)::int8 AS line, f.error
FROM pg_file_settings f LEFT JOIN pg_settings s ON lower(s.name) = lower(f.name)
WHERE f.error IS NOT NULL
  AND NOT (f.error = 'setting could not be applied' AND s.context IS NOT DISTINCT FROM 'postmaster')`

	// pg_stat_file cuts the time to whole seconds, so a file written in the
	// second of the last reload counts as newer. A file that supplies a running
	// value and is gone counts too.
	unloadedSQL = `SELECT file, file = current_setting('data_directory') || '/postgresql.auto.conf' AS auto FROM (
  SELECT sourcefile AS file FROM pg_file_settings WHERE sourcefile IS NOT NULL
  UNION SELECT sourcefile FROM pg_settings WHERE sourcefile IS NOT NULL
  UNION SELECT current_setting('config_file')
  UNION SELECT current_setting('data_directory') || '/postgresql.auto.conf'
  UNION SELECT current_setting('hba_file')
  UNION SELECT current_setting('ident_file')) AS files
WHERE coalesce((pg_stat_file(file, true)).modification >= date_trunc('second', pg_conf_load_time()), true)
  -- No postgresql.auto.conf at all, and no value from one, is not an edit.
  AND NOT (file = current_setting('data_directory') || '/postgresql.auto.conf'
    AND (pg_stat_file(file, true)).modification IS NULL
    AND NOT EXISTS (SELECT 1 FROM pg_settings s WHERE s.sourcefile = files.file))
ORDER BY file`

	// %s is the check for the right to run ALTER SYSTEM on the setting.
	stateSQLFormat = `SELECT setting, source, context, %s AS may_alter,
       (SELECT f.setting FROM pg_file_settings f
        WHERE lower(f.name) = $1 AND f.sourcefile = current_setting('data_directory') || '/postgresql.auto.conf'
        ORDER BY f.seqno DESC LIMIT 1) AS persisted,
       CASE WHEN source = 'configuration file'
         AND sourcefile IS DISTINCT FROM current_setting('data_directory') || '/postgresql.auto.conf'
         THEN EXTRACT(EPOCH FROM clock_timestamp() - pg_conf_load_time())::float8 END AS reloaded
FROM pg_settings WHERE name = $1`

	parameterPrivilege = `current_setting('is_superuser') = 'on' OR has_parameter_privilege($1, 'ALTER SYSTEM')`

	// The time of the file is no earlier than that of any entry in it.
	storedAgeSQL = `SELECT EXTRACT(EPOCH FROM clock_timestamp() - (pg_stat_file(
       current_setting('data_directory') || '/postgresql.auto.conf', true)).modification)::float8 AS age`

	liveSQL   = `SELECT setting FROM pg_settings WHERE name = $1`
	reloadSQL = `SELECT pg_reload_conf() AS ok`
)

// How long a change may take to show. Replaced in tests.
var (
	applyDeadline = 10 * time.Second
	pollInterval  = 100 * time.Millisecond
	// reloadSettle separates a write of postgresql.auto.conf from the reload,
	// so that the next preflight sees the file as loaded.
	reloadSettle = 1100 * time.Millisecond
)

const applyGrants = "on PostgreSQL 15 and later grant the tuning role: pg_monitor; " +
	"ALTER SYSTEM ON PARAMETER for each setting; EXECUTE ON FUNCTION pg_reload_conf(), " +
	"pg_show_all_file_settings() and pg_stat_file(text, boolean); SELECT ON pg_file_settings " +
	"(and pg_read_server_files when a configuration file is outside the data directory)"

// Preflight refuses a server on which ALTER SYSTEM and a reload would not do
// only what was asked: pg_reload_conf() also activates edits that others made
// to the configuration files and never loaded.
func (a *Adapter) Preflight(ctx context.Context) error {
	if err := a.mayAlterAndReload(ctx); err != nil {
		return err
	}
	if err := a.fileErrors(ctx); err != nil {
		return err
	}
	others, own, err := a.unloaded(ctx)
	if err != nil {
		return err
	}
	if own != "" {
		others = append(others, own)
	}
	return unloadedError(others)
}

// RestorePreflight is Preflight before a restore. postgresql.auto.conf may be
// newer than the last reload, as an apply whose reload failed leaves it, when
// all that waits in it belongs to own. It never warns.
func (a *Adapter) RestorePreflight(ctx context.Context, own engine.Owned) (string, error) {
	if err := a.mayAlterAndReload(ctx); err != nil {
		return "", err
	}
	if err := a.fileErrors(ctx); err != nil {
		return "", err
	}
	others, auto, err := a.unloaded(ctx)
	if err != nil {
		return "", err
	}
	if err := unloadedError(others); err != nil {
		return "", err
	}
	if auto != "" {
		return "", a.waiting(ctx, own)
	}
	return "", nil
}

func (a *Adapter) mayAlterAndReload(ctx context.Context) error {
	v, err := a.version(ctx)
	if err != nil {
		return err
	}
	roles, err := a.one(ctx, applyRolesSQL)
	if err != nil {
		return fmt.Errorf("check the rights of the tuning role: %w", err)
	}
	superuser, _ := roles["superuser"].(bool)
	mayReload, _ := roles["may_reload"].(bool)
	switch {
	case v.major < 15 && !superuser:
		return fmt.Errorf("PostgreSQL %s lets only a superuser run ALTER SYSTEM", v.text)
	case !mayReload:
		return fmt.Errorf("the tuning role may not run pg_reload_conf(); %s", applyGrants)
	case text(roles["allow_alter_system"]) == "off":
		return errors.New("allow_alter_system is off on this server")
	}
	return nil
}

// fileErrors refuses configuration files a reload would not take.
func (a *Adapter) fileErrors(ctx context.Context) error {
	rows, err := a.q.Query(ctx, fileErrorsSQL)
	if err != nil {
		return fmt.Errorf("check the configuration files for errors: %w; %s", err, applyGrants)
	}
	if len(rows) > 0 {
		line, _ := number(rows[0]["line"])
		return fmt.Errorf("the configuration files have %d error(s), first %q line %d: %q; fix them first",
			len(rows), text(rows[0]["file"]), int(line), text(rows[0]["error"]))
	}
	return nil
}

// unloaded names the configuration files that changed or went missing since
// the last reload, postgresql.auto.conf apart from the others.
func (a *Adapter) unloaded(ctx context.Context) (others []string, own string, err error) {
	rows, err := a.q.Query(ctx, unloadedSQL)
	if err != nil {
		return nil, "", fmt.Errorf("check the configuration files for unloaded edits: %w; %s", err, applyGrants)
	}
	for _, r := range rows {
		if auto, _ := r["auto"].(bool); auto {
			own = text(r["file"])
		} else {
			others = append(others, text(r["file"]))
		}
	}
	return others, own, nil
}

func unloadedError(files []string) error {
	if len(files) == 0 {
		return nil
	}
	quoted := make([]string, len(files))
	for i, f := range files {
		quoted[i] = fmt.Sprintf("%q", f)
	}
	return fmt.Errorf("changed or missing since the last reload: %s; reloading would activate those edits "+
		"too, so check them and run SELECT pg_reload_conf() first", strings.Join(quoted, ", "))
}

// State reads pg_settings and the entry in postgresql.auto.conf.
func (a *Adapter) State(ctx context.Context, name string) (engine.SettingState, error) {
	var s engine.SettingState
	if err := engine.CheckName(name); err != nil {
		return s, err
	}
	v, err := a.version(ctx)
	if err != nil {
		return s, err
	}
	// has_parameter_privilege exists from 15; before it Preflight asks for a
	// superuser.
	may := parameterPrivilege
	if v.major < 15 {
		may = `current_setting('is_superuser') = 'on' AND $1 <> ''`
	}
	rows, err := a.q.Query(ctx, fmt.Sprintf(stateSQLFormat, may), name)
	if err != nil {
		return s, fmt.Errorf("read %s: %w; %s", name, err, applyGrants)
	}
	if len(rows) != 1 {
		return s, fmt.Errorf("read %s: the server has no such setting", name)
	}
	r := rows[0]
	s.Live = text(r["setting"])
	if p, ok := r["persisted"].(string); ok {
		s.Persisted = &p
		s.StoredAge = a.storedAge(ctx)
	}
	if age, ok := number(r["reloaded"]); ok {
		s.ReloadedAge = max(time.Duration(age*float64(time.Second)), time.Nanosecond)
	}
	source, settingContext := text(r["source"]), text(r["context"])
	mayAlter, _ := r["may_alter"].(bool)
	switch {
	case source != "default" && source != "configuration file":
		s.Problem = fmt.Sprintf("its value comes from %q, which ALTER SYSTEM does not override", source)
	case !slices.Contains([]string{"sighup", "user", "superuser"}, settingContext):
		s.Problem = fmt.Sprintf("a reload does not change a setting of context %q", settingContext)
	case engine.CheckValue(Name, s.Live) != nil:
		s.Problem = fmt.Sprintf("the running value %q could not be restored safely", s.Live)
	case s.Persisted != nil && engine.CheckValue(Name, *s.Persisted) != nil:
		s.Problem = fmt.Sprintf("the value %q in postgresql.auto.conf could not be restored safely", *s.Persisted)
	case !mayAlter:
		s.Problem = fmt.Sprintf("the tuning role may not run ALTER SYSTEM on it; GRANT ALTER SYSTEM ON PARAMETER %s "+
			"TO the tuning role", name)
	}
	return s, nil
}

// storedAge is the age of postgresql.auto.conf, zero when it cannot be read.
func (a *Adapter) storedAge(ctx context.Context) time.Duration {
	row, err := a.one(ctx, storedAgeSQL)
	if err != nil {
		return 0
	}
	age, ok := number(row["age"])
	if !ok {
		return 0
	}
	// pg_stat_file cuts the time to whole seconds, which adds up to one.
	return max(time.Duration(age*float64(time.Second))-time.Second, time.Nanosecond)
}

// SetStatement is the statement Set runs, before it reloads the configuration.
func (a *Adapter) SetStatement(name, value string) (string, error) {
	if err := errors.Join(engine.CheckName(name), engine.CheckValue(Name, value)); err != nil {
		return "", err
	}
	// The value holds no quote or backslash.
	return "ALTER SYSTEM SET " + pgx.Identifier{name}.Sanitize() + " TO '" + value + "'", nil
}

// Set runs ALTER SYSTEM, reloads and waits for the value to be in effect.
func (a *Adapter) Set(ctx context.Context, name, value string) error {
	q, err := a.SetStatement(name, value)
	if err != nil {
		return err
	}
	return a.alter(ctx, q, name, value)
}

// Restore puts the earlier entry of postgresql.auto.conf back, or removes it,
// reloads and waits for the earlier running value.
func (a *Adapter) Restore(ctx context.Context, name string, to engine.SettingState) error {
	if err := engine.CheckName(name); err != nil {
		return err
	}
	q := "ALTER SYSTEM RESET " + pgx.Identifier{name}.Sanitize()
	if to.Persisted != nil {
		var err error
		if q, err = a.SetStatement(name, *to.Persisted); err != nil {
			return err
		}
	}
	return a.alter(ctx, q, name, to.Live)
}

// alter runs an ALTER SYSTEM statement, reloads and polls until the setting
// has the value want.
func (a *Adapter) alter(ctx context.Context, statement, name, want string) error {
	if _, err := a.q.Query(ctx, statement); err != nil {
		return fmt.Errorf("%s: %w", statement, err)
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(reloadSettle):
	}
	row, err := a.one(ctx, reloadSQL)
	if err != nil {
		return fmt.Errorf("reload the configuration: %w", err)
	}
	if ok, _ := row["ok"].(bool); !ok {
		return errors.New("pg_reload_conf() reports failure")
	}
	ctx, cancel := context.WithTimeout(ctx, applyDeadline)
	defer cancel()
	for {
		rows, err := a.q.Query(ctx, liveSQL, name)
		if err != nil {
			return fmt.Errorf("read %s: %w", name, err)
		}
		if len(rows) != 1 {
			return fmt.Errorf("read %s: the server has no such setting", name)
		}
		live := text(rows[0]["setting"])
		if engine.SameValue(live, want) {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%s: the server reports %q instead of %s after %s", name, live, want, applyDeadline)
		case <-time.After(pollInterval):
		}
	}
}
