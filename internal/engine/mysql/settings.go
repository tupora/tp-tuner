// SPDX-License-Identifier: FSL-1.1-ALv2

package mysql

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/tupora/tp-tuner/internal/engine"
	"github.com/tupora/tp-tuner/internal/safety"
)

const (
	variablesSQL = `SHOW GLOBAL VARIABLES`

	poolSourcesSQL = `SELECT VARIABLE_NAME AS name, VARIABLE_SOURCE AS source FROM performance_schema.variables_info
WHERE VARIABLE_NAME IN ('innodb_buffer_pool_chunk_size', 'innodb_buffer_pool_instances', 'innodb_buffer_pool_size',
  'innodb_read_io_threads', 'innodb_parallel_read_threads')`

	// poolPersistedSQL reads what the next start will use. No grant is needed.
	poolPersistedSQL = `SELECT VARIABLE_NAME AS name, VARIABLE_VALUE AS value FROM performance_schema.persisted_variables
WHERE VARIABLE_NAME IN ('innodb_buffer_pool_chunk_size', 'innodb_buffer_pool_instances', 'innodb_buffer_pool_size')`

	redoCapacitySQL = `SHOW GLOBAL STATUS LIKE 'Innodb_redo_log_capacity_resized'`

	// variableAgesSQL reads how long ago the settings whose rules rest on
	// ratios were set. A NULL age is a value loaded at startup.
	variableAgesSQL = `SELECT VARIABLE_NAME AS name, UNIX_TIMESTAMP(NOW()) - UNIX_TIMESTAMP(SET_TIME) AS age
FROM performance_schema.variables_info
WHERE (SET_TIME IS NOT NULL OR VARIABLE_SOURCE <> 'COMPILED')
  AND VARIABLE_NAME IN ('max_heap_table_size', 'table_open_cache', 'thread_cache_size', 'tmp_table_size')`

	// persistedSQL names the temporary table limits kept by SET PERSIST.
	persistedSQL = `SELECT VARIABLE_NAME AS name FROM performance_schema.persisted_variables
WHERE VARIABLE_NAME IN ('max_heap_table_size', 'tmp_table_size')`

	// agesUnreadable holds why changeTimes could not read the settings' ages.
	agesUnreadable = "variables_info.unreadable"

	// persistedUnreadable holds why changeTimes could not read persistedSQL.
	persistedUnreadable = "persisted_variables.unreadable"

	// changedAtSuffix marks the settings changeTimes adds.
	changedAtSuffix = ".changed_at"

	// tmpLimitDefault is what tmp_table_size and max_heap_table_size start as.
	tmpLimitDefault = "16777216"
)

// byteVariables are reported in bytes. MySQL does not say so itself.
var byteVariables = []string{
	"binlog_cache_size",
	"innodb_buffer_pool_chunk_size",
	"innodb_buffer_pool_size",
	"innodb_log_buffer_size",
	"innodb_log_file_size",
	"innodb_redo_log_capacity",
	"join_buffer_size",
	"key_buffer_size",
	"max_heap_table_size",
	"read_buffer_size",
	"read_rnd_buffer_size",
	"sort_buffer_size",
	"temptable_max_ram",
	"thread_stack",
	"tmp_table_size",
}

// variables reads the global variables by name.
func (a *Adapter) variables(ctx context.Context) (map[string]string, error) {
	rows, err := a.q.Query(ctx, variablesSQL)
	if err != nil {
		return nil, fmt.Errorf("read global variables: %w", err)
	}
	out := make(map[string]string, len(rows))
	for _, r := range rows {
		out[text(r["Variable_name"])] = text(r["Value"])
	}
	return out, nil
}

// CurrentConfig reads the global variables. It also reads what describes the
// configuration as it is now and must not come from an old sample: the redo log
// capacity in use, and when the settings judged by ratios were set.
func (a *Adapter) CurrentConfig(ctx context.Context) (engine.Config, error) {
	if _, err := a.version(ctx); err != nil {
		return engine.Config{}, err
	}
	vars, err := a.variables(ctx)
	if err != nil {
		return engine.Config{}, err
	}
	c := engine.Config{Settings: make(map[string]engine.Setting, len(vars))}
	for name, value := range vars {
		s := engine.Setting{Value: value}
		if slices.Contains(byteVariables, name) {
			s.Unit = "B"
		}
		c.Settings[name] = s
	}
	// The buffer pool sizing words its advice for a managed service.
	if service := detectManaged(vars, a.host); service != "" {
		c.Settings[safety.MySQLManagedService] = engine.Setting{Value: service}
	}
	// Without the sources or the persisted values, the buffer pool sizing gives
	// no size and says so.
	if rows, err := a.q.Query(ctx, poolSourcesSQL); err == nil {
		for _, r := range rows {
			if source := text(r["source"]); source != "" {
				c.Settings[text(r["name"])+".source"] = engine.Setting{Value: source}
			}
		}
	}
	if rows, err := a.q.Query(ctx, poolPersistedSQL); err == nil {
		c.Settings[safety.MySQLPersistedRead] = engine.Setting{Value: "yes"}
		for _, r := range rows {
			if value := text(r["value"]); value != "" {
				c.Settings[text(r["name"])+safety.MySQLPersisted] = engine.Setting{Value: value}
			}
		}
	}
	// No row before 8.0.30. Falling back to the variable on an error could
	// shrink a log sized with the older settings, so fail instead.
	rows, err := a.q.Query(ctx, redoCapacitySQL)
	if err != nil {
		return engine.Config{}, fmt.Errorf("read the redo log capacity: %w", err)
	}
	for _, r := range rows {
		c.Settings["status.Innodb_redo_log_capacity_resized"] = engine.Setting{Value: text(r["Value"]), Unit: "B"}
	}
	a.changeTimes(ctx, vars, c)
	return c, nil
}

// changeTimes records when the settings judged by ratios were set, as
// "<name>.changed_at" on this machine's clock, the one samples are dated by.
// The server computes the age, so its own clock and time zone do not matter;
// Context keeps that age for messages. A value from an option file has no time
// of its own: it has been in effect since the server started, which a history
// may reach back beyond. When the ages cannot be read, that is recorded
// instead, unless Inspect has already named the grant; so is a failure to read
// which limits were persisted.
func (a *Adapter) changeTimes(ctx context.Context, vars map[string]string, c engine.Config) {
	rows, err := a.q.Query(ctx, variableAgesSQL)
	if err != nil {
		if !accessDenied(err) || !a.named([]string{grantPerfSchema}) {
			c.Settings[agesUnreadable] = engine.Setting{Value: firstLine(err)}
		}
		return
	}
	// SET PERSIST, which is how our advice is applied, adds a row here and SET
	// SESSION never does. If the table cannot be read, any default may be one
	// that was just applied, and holding back beats raising twice.
	persisted := map[string]bool{}
	kept, keptErr := a.q.Query(ctx, persistedSQL)
	for _, r := range kept {
		persisted[text(r["name"])] = true
	}
	if keptErr != nil && (!accessDenied(keptErr) || !a.named([]string{grantPerfSchema})) {
		c.Settings[persistedUnreadable] = engine.Setting{Value: firstLine(keptErr)}
	}
	var uptime float64
	if row, err := a.one(ctx, uptimeSQL); err == nil {
		uptime, _ = number(row["Value"])
	}
	now := a.now().UTC()
	for _, r := range rows {
		name := text(r["name"])
		n, ok := number(r["age"])
		if !ok {
			// SET_TIME is NULL.
			n, ok = uptime, uptime > 0
		}
		if !ok {
			continue
		}
		// SET SESSION moves SET_TIME too, and any application may run it. A
		// global value still at its default, and never persisted, was not
		// changed by it.
		if (name == "tmp_table_size" || name == "max_heap_table_size") && vars[name] == tmpLimitDefault &&
			keptErr == nil && !persisted[name] {
			continue
		}
		age := seconds(n)
		c.Settings[name+changedAtSuffix] = engine.Setting{
			Value: now.Add(-age).Format(time.RFC3339Nano), Context: age.Round(time.Second).String(),
		}
	}
}
