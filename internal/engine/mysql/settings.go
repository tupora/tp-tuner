// SPDX-License-Identifier: FSL-1.1-ALv2

package mysql

import (
	"context"
	"fmt"
	"slices"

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

// CurrentConfig reads the global variables.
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
	return c, nil
}
