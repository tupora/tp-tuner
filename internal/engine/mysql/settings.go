// SPDX-License-Identifier: FSL-1.1-ALv2

package mysql

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tupora/tp-tuner/internal/engine"
	"github.com/tupora/tp-tuner/internal/safety"
)

const (
	variablesSQL = `SHOW GLOBAL VARIABLES`

	poolSourcesSQL = `SELECT VARIABLE_NAME AS name, VARIABLE_SOURCE AS source FROM performance_schema.variables_info
WHERE VARIABLE_NAME IN ('innodb_buffer_pool_chunk_size', 'innodb_buffer_pool_instances', 'innodb_buffer_pool_size')`

	// poolPersistedSQL reads what the next start uses for the two settings that
	// cannot change on a running server.
	poolPersistedSQL = `SELECT VARIABLE_NAME AS name, VARIABLE_VALUE AS value FROM performance_schema.persisted_variables
WHERE VARIABLE_NAME IN ('innodb_buffer_pool_chunk_size', 'innodb_buffer_pool_instances')`

	redoCapacitySQL = `SHOW GLOBAL STATUS LIKE 'Innodb_redo_log_capacity_resized'`

	// variableAgesSQL reads how long ago the settings whose rules rest on
	// ratios were set. A NULL age is a value in effect since the start.
	variableAgesSQL = `SELECT VARIABLE_NAME AS name, UNIX_TIMESTAMP(NOW()) - UNIX_TIMESTAMP(SET_TIME) AS age
FROM performance_schema.variables_info
WHERE VARIABLE_NAME IN ('max_heap_table_size', 'table_open_cache', 'thread_cache_size', 'tmp_table_size')`

	// persistedSQL names the temporary table limits kept by SET PERSIST.
	persistedSQL = `SELECT VARIABLE_NAME AS name FROM performance_schema.persisted_variables
WHERE VARIABLE_NAME IN ('max_heap_table_size', 'tmp_table_size')`

	// setStatementsSQL reads the SET statements that name a temporary table
	// limit and succeeded at least once, with how long ago each last ran.
	setStatementsSQL = `SELECT DIGEST_TEXT AS text, UNIX_TIMESTAMP(NOW()) - UNIX_TIMESTAMP(LAST_SEEN) AS age
FROM performance_schema.events_statements_summary_by_digest
WHERE DIGEST_TEXT LIKE 'SET %' AND COUNT_STAR > SUM_ERRORS
  AND (DIGEST_TEXT LIKE '%tmp_table_size%' OR DIGEST_TEXT LIKE '%max_heap_table_size%')`

	// agesUnreadable holds why changeTimes could not read the settings' ages.
	agesUnreadable = "variables_info.unreadable"

	// persistedUnreadable holds why changeTimes could not read persistedSQL or
	// setStatementsSQL.
	persistedUnreadable = "persisted_variables.unreadable"

	// changedAtSuffix marks the settings changeTimes adds.
	changedAtSuffix = ".changed_at"

	// loadedSuffix marks those among them that took effect at the server start.
	loadedSuffix = ".loaded_at_start"

	// tmpLimitDefault is what tmp_table_size and max_heap_table_size start as.
	tmpLimitDefault = "16777216"
)

// judgedByRatios are the settings whose rules rest on ratios, which say nothing
// about a value set after the counters began.
var judgedByRatios = []string{"max_heap_table_size", "table_open_cache", "thread_cache_size", "tmp_table_size"}

// variablePrefix keys the settings that Collect records as metrics.
const variablePrefix = "variables."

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
	a.poolSources(ctx, vars, c)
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

// poolSources records where the settings that decide which buffer pool sizes the
// server keeps got their values, and which of them the next start changes.
// Without either, the buffer pool sizing assumes the defaults and says so.
func (a *Adapter) poolSources(ctx context.Context, vars map[string]string, c engine.Config) {
	sources, err := a.q.Query(ctx, poolSourcesSQL)
	if err != nil {
		return
	}
	rows, err := a.q.Query(ctx, poolPersistedSQL)
	if err != nil {
		return
	}
	persisted := map[string]string{}
	for _, r := range rows {
		persisted[text(r["name"])] = text(r["value"])
	}
	for _, r := range sources {
		name, source := text(r["name"]), text(r["source"])
		if source == "" {
			continue
		}
		c.Settings[name+".source"] = engine.Setting{Value: source}
		if name == "innodb_buffer_pool_size" {
			continue // changes at once
		}
		value, found := persisted[name]
		switch {
		case found && name == "innodb_buffer_pool_instances" && value == "0":
			c.Settings[name+safety.MySQLPending] = engine.Setting{Value: safety.MySQLAuto}
		case found != (source == "PERSISTED"):
			// RESET PERSIST leaves the source of the running value as it is.
			c.Settings[name+safety.MySQLPending] = engine.Setting{Value: "ON"}
		case found && startValue(name, value) != vars[name]:
			c.Settings[name+safety.MySQLPending] = engine.Setting{Value: safety.MySQLDiffers}
		}
	}
}

// startValue is what the server makes of a persisted value at its start: at most
// 64 instances, and a chunk size of whole megabytes.
func startValue(name, persisted string) string {
	v, err := strconv.ParseInt(persisted, 10, 64)
	if err != nil {
		return persisted
	}
	if name == "innodb_buffer_pool_instances" {
		return strconv.FormatInt(min(v, 64), 10)
	}
	return strconv.FormatInt(max(v>>20, 1)<<20, 10)
}

// assignment matches one assignment to a system variable in the text of a SET
// digest, with its scope as a keyword or as an @@ prefix.
var assignment = regexp.MustCompile("(?i)(?:^SET|,)\\s+(?:(GLOBAL|PERSIST|PERSIST_ONLY|SESSION|LOCAL)\\s+|" +
	"@@(?:(GLOBAL|PERSIST|PERSIST_ONLY|SESSION|LOCAL)\\s*\\.\\s*)?)?`([^`]+)`\\s*:?=")

// setsGlobally lists the variables whose running global value the SET digest
// changes, in lower case. A keyword also covers the assignments after it that
// name no scope; an @@ prefix covers only its own. PERSIST_ONLY leaves the
// running value alone.
func setsGlobally(digest string) []string {
	var out []string
	keyword := ""
	for _, m := range assignment.FindAllStringSubmatch(digest, -1) {
		scope := m[2]
		switch {
		case m[1] != "":
			keyword = m[1]
			scope = keyword
		case scope == "" && !strings.Contains(m[0], "@@"):
			scope = keyword
		}
		if s := strings.ToUpper(scope); s == "GLOBAL" || s == "PERSIST" {
			out = append(out, strings.ToLower(m[3]))
		}
	}
	return out
}

// globalSets returns how many seconds ago each temporary table limit was last
// set by a SET GLOBAL or SET PERSIST statement the server still has on record.
func (a *Adapter) globalSets(ctx context.Context) (map[string]float64, error) {
	rows, err := a.q.Query(ctx, setStatementsSQL)
	if err != nil {
		return nil, err
	}
	out := map[string]float64{}
	for _, r := range rows {
		age, ok := number(r["age"])
		if !ok {
			continue
		}
		for _, name := range setsGlobally(text(r["text"])) {
			if known, found := out[name]; !found || age < known {
				out[name] = age
			}
		}
	}
	return out, nil
}

// changeTimes records when the settings judged by ratios were set, as
// "<name>.changed_at" on this machine's clock, the one samples are dated by.
// The server computes the age, so its own clock and time zone do not matter;
// Context keeps that age for messages. A default or a value from an option file
// has no time of its own: it has been in effect since the server started, which
// a history may reach back beyond. The same goes for a persisted value set before the
// start: SET PERSIST_ONLY only takes effect there, and the server does not say
// which of the two it was. A history that saw the value earlier knows better.
// When the ages cannot be read, that is recorded instead, unless Inspect has
// already named the grant; so is a failure to read how the limits were set.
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
	// that was just applied, and holding back beats raising twice. SET GLOBAL
	// leaves a digest, unless the digests are off, full or were truncated. That
	// alone does not hold advice back: it can last, and then SET SESSION in any
	// application would silence the rule for good.
	persisted := map[string]bool{}
	kept, keptErr := a.q.Query(ctx, persistedSQL)
	for _, r := range kept {
		persisted[text(r["name"])] = true
	}
	global, globalErr := a.globalSets(ctx)
	if keptErr == nil {
		keptErr = globalErr
	}
	if keptErr != nil && (!accessDenied(keptErr) || !a.named([]string{grantPerfSchema})) {
		c.Settings[persistedUnreadable] = engine.Setting{Value: firstLine(keptErr)}
	}
	var uptime float64
	if row, err := a.one(ctx, uptimeSQL); err == nil {
		if n, ok := number(row["Value"]); ok {
			uptime = max(n, 1) // zero is the first second, not unknown
		}
	}
	now := a.now().UTC()
	for _, r := range rows {
		name := text(r["name"])
		n, ok := number(r["age"])
		loaded := false
		if uptime > 0 && (!ok || n > uptime) {
			// SET_TIME is NULL, or from before the start.
			n, ok, loaded = uptime, true, true
		}
		if !ok {
			continue
		}
		// SET SESSION moves SET_TIME too, and any application may run it. A
		// global value at its default that was not persisted was changed since
		// the start only if a statement says so, and then at the time of that
		// statement.
		if (name == "tmp_table_size" || name == "max_heap_table_size") && vars[name] == tmpLimitDefault &&
			keptErr == nil && !persisted[name] {
			if g, found := global[name]; found {
				// A refused statement counts in the digest too. It does not
				// move SET_TIME, and every one that worked does.
				n = max(n, g)
			} else if uptime > 0 {
				n, loaded = uptime, true
			} else {
				continue
			}
		}
		age := seconds(n)
		c.Settings[name+changedAtSuffix] = engine.Setting{
			Value: now.Add(-age).Format(time.RFC3339Nano), Context: age.Round(time.Second).String(),
		}
		if loaded {
			c.Settings[name+loadedSuffix] = engine.Setting{Value: "ON"}
		}
	}
}
