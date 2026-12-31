// SPDX-License-Identifier: FSL-1.1-ALv2

package mysql

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tupora/tp-tuner/internal/engine"
)

const (
	// The name is checked before it is put in; SHOW takes no parameters.
	liveSQLFormat = `SHOW GLOBAL VARIABLES WHERE Variable_name = '%s'`
	// No grant is needed, and it is filled with performance_schema OFF too.
	persistedValueSQL  = `SELECT VARIABLE_VALUE AS value FROM performance_schema.persisted_variables WHERE VARIABLE_NAME = ?`
	persistedReadSQL   = `SELECT VARIABLE_NAME AS name FROM performance_schema.persisted_variables LIMIT 1`
	persistedLoadSQL   = `SHOW GLOBAL VARIABLES WHERE Variable_name = 'persisted_globals_load'`
	poolResizeStateSQL = `SHOW GLOBAL STATUS LIKE 'Innodb_buffer_pool_resize_status'`
	grantsSQL          = `SHOW GRANTS`
	// Computed by the server, free of its time zone.
	storedAgeSQL = `SELECT VARIABLE_SOURCE AS source, UNIX_TIMESTAMP(NOW(6)) - UNIX_TIMESTAMP(SET_TIME) AS age
FROM performance_schema.variables_info WHERE VARIABLE_NAME = ?`

	// startupSlack allows for the time a start takes and for Uptime counting
	// whole seconds, when a time is compared with that of the start.
	startupSlack = time.Minute

	poolResetPrivilege = "PERSIST_RO_VARIABLES_ADMIN"

	// The final status of a resize that failed, from buf_pool_resize() in
	// storage/innobase/buf/buf0buf.cc of MySQL 8.0 and 8.4.
	poolResizeFailed = "Resizing buffer pool failed, finished resizing at "
	// The status of a size the server did not accept, which leaves the pool as
	// it was, from innodb_buffer_pool_size_update() in
	// storage/innobase/handler/ha_innodb.cc of MySQL 8.0 and 8.4. The SET
	// itself succeeds, and the text is the same every time.
	poolSizeRefused = "Failed to validate requested buffer pool size."
	bufferPool      = "innodb_buffer_pool_size"
	poolChunkKey    = "innodb_buffer_pool_chunk_size"
	ioCapacityKey   = "innodb_io_capacity"
	ioMaxKey        = "innodb_io_capacity_max"
)

// How long a change may take to show. Replaced in tests.
var (
	applyDeadline = 10 * time.Second
	// A buffer pool is resized in the background.
	resizeDeadline = 10 * time.Minute
	// The server replaces the status within the SET that starts a resize, so a
	// failure that is still the one read before it, with the size not reached
	// and no resize seen, is its answer to this SET in the same words. The
	// grace allows for a resize that shows late all the same.
	resizeGrace  = 30 * time.Second
	pollInterval = 500 * time.Millisecond
)

// Preflight refuses a server on which a persisted value would not survive a
// restart, or on which the persisted values cannot be read.
func (a *Adapter) Preflight(ctx context.Context) error {
	rows, err := a.q.Query(ctx, persistedLoadSQL)
	if err != nil {
		return fmt.Errorf("read persisted_globals_load: %w", err)
	}
	if len(rows) != 1 || !strings.EqualFold(text(rows[0]["Value"]), "ON") {
		return errors.New("persisted_globals_load is not ON: the server would not load a value stored by " +
			"SET PERSIST at its next start")
	}
	if _, err := a.q.Query(ctx, persistedReadSQL); err != nil {
		return fmt.Errorf("performance_schema.persisted_variables cannot be read, so earlier values "+
			"could not be restored: %w", err)
	}
	return nil
}

// RestorePreflight only warns: a restore sets one variable and activates
// nothing else, so no reason of Preflight makes undoing a change unsafe.
func (a *Adapter) RestorePreflight(ctx context.Context, _ engine.Owned) (string, error) {
	if err := a.Preflight(ctx); err != nil {
		return err.Error(), nil
	}
	return "", nil
}

func (a *Adapter) live(ctx context.Context, name string) (string, error) {
	if err := engine.CheckName(name); err != nil {
		return "", err
	}
	rows, err := a.q.Query(ctx, fmt.Sprintf(liveSQLFormat, name))
	if err != nil {
		return "", fmt.Errorf("read %s: %w", name, err)
	}
	if len(rows) != 1 {
		return "", fmt.Errorf("read %s: the server has no such variable", name)
	}
	return text(rows[0]["Value"]), nil
}

// State reads the global and the persisted value of a variable.
func (a *Adapter) State(ctx context.Context, name string) (engine.SettingState, error) {
	var s engine.SettingState
	live, err := a.live(ctx, name)
	if err != nil {
		return s, err
	}
	s.Live = live
	rows, err := a.q.Query(ctx, persistedValueSQL, name)
	if err != nil {
		return s, fmt.Errorf("read the persisted value of %s: %w", name, err)
	}
	if len(rows) > 0 {
		v := text(rows[0]["value"])
		s.Persisted = &v
		_, s.StoredAge, _, s.SinceStart = a.lastSet(ctx, name, true)
	} else if changed, age, fileAge, _ := a.lastSet(ctx, name, false); changed {
		s.Changed, s.StoredAge = true, age
	} else {
		s.ReloadedAge = fileAge
	}
	if name == bufferPool {
		s.Chunk = a.poolChunk(ctx)
		done, status, err := a.resizeDone(ctx)
		if err != nil {
			return s, err
		}
		if !done {
			s.Busy = fmt.Sprintf("a buffer pool resize is in progress (%q)", status)
		}
	}
	switch {
	case engine.CheckValue(Name, s.Live) != nil:
		s.Problem = fmt.Sprintf("the running value %q is not a number, so it could not be restored", s.Live)
	case s.Persisted != nil && engine.CheckValue(Name, *s.Persisted) != nil:
		s.Problem = fmt.Sprintf("the persisted value %q is not a number, so it could not be restored", *s.Persisted)
	case s.Persisted != nil && !s.Is(*s.Persisted):
		s.Problem = fmt.Sprintf("the persisted value %s differs from the running value %s (a change is pending "+
			"or was overridden), and both could not be restored", *s.Persisted, s.Live)
	case name == bufferPool:
		if s.Problem, err = a.poolProblem(ctx, s.Persisted != nil); err != nil {
			return s, err
		}
	}
	return s, nil
}

// lastSet says whether a variable may have been set since the server started,
// by SET PERSIST, SET GLOBAL or, which may move the time too, SET SESSION, and
// how long ago; zero is unknown. When the server does not say, it may have
// been. SET_TIME of a value that nobody set is NULL or the time of the start.
// fileAge is set for a value of an option file or the command line, which an
// edit and a restart may have raised: counting that began longer ago than that
// spans the start. atStart says that the value has been in place since the
// start: age is that of SET_TIME all the same.
func (a *Adapter) lastSet(ctx context.Context, name string, persisted bool) (
	changed bool, age, fileAge time.Duration, atStart bool,
) {
	rows, err := a.q.Query(ctx, storedAgeSQL, name)
	if err != nil || len(rows) != 1 {
		return true, 0, 0, false
	}
	source := text(rows[0]["source"])
	seconds, timed := number(rows[0]["age"])
	if rows[0]["age"] != nil && (!timed || seconds < 0) {
		return true, 0, 0, false
	}
	if timed {
		age = max(time.Duration(seconds*float64(time.Second)), time.Nanosecond)
	}
	if source == "DYNAMIC" {
		return true, age, 0, false
	}
	uptime := a.uptime(ctx)
	switch {
	case uptime <= 0:
		// What is persisted still has its own time.
		if !persisted {
			age = 0
		}
		return true, age, 0, false
	case timed && age < uptime-startupSlack:
		return true, age, 0, false
	}
	if source != "COMPILED" && source != "PERSISTED" {
		fileAge = uptime + startupSlack
	}
	return false, age, fileAge, timed
}

// uptime is how long the server has been running, zero when unknown.
func (a *Adapter) uptime(ctx context.Context) time.Duration {
	row, err := a.one(ctx, uptimeSQL)
	if err != nil {
		return 0
	}
	seconds, ok := number(row["Value"])
	if !ok {
		return 0
	}
	// Zero is the first second.
	return time.Duration(max(seconds, 1) * float64(time.Second))
}

// poolChunk is the step the buffer pool is sized in, zero when unknown.
func (a *Adapter) poolChunk(ctx context.Context) int64 {
	v, err := a.live(ctx, poolChunkKey)
	if err != nil {
		return 0
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return 0
	}
	return n
}

// poolProblem says why the buffer pool cannot safely be changed right now.
func (a *Adapter) poolProblem(ctx context.Context, persisted bool) (string, error) {
	done, status, err := a.resizeDone(ctx)
	if err != nil {
		return "", err
	}
	if !done {
		return fmt.Sprintf("a buffer pool resize is in progress (%q)", status), nil
	}
	// Removing a persisted entry of this variable takes a privilege that
	// setting it does not, so without it the change could not be rolled back.
	if !persisted {
		ok, err := a.granted(ctx, poolResetPrivilege)
		if err != nil {
			return "", err
		}
		if !ok {
			return "it has no persisted entry, and removing the one apply would add takes " +
				poolResetPrivilege + ", which this user lacks, so it could not be rolled back", nil
		}
	}
	return "", nil
}

// granted reports whether the user, with its active roles, holds a global
// dynamic privilege.
func (a *Adapter) granted(ctx context.Context, privilege string) (bool, error) {
	rows, err := a.q.Query(ctx, grantsSQL)
	if err != nil {
		return false, fmt.Errorf("read the grants: %w", err)
	}
	for _, row := range rows {
		for _, v := range row {
			privileges, on, found := strings.Cut(text(v), " ON ")
			if !found || !strings.HasPrefix(on, "*.* ") {
				continue
			}
			// The list may be written "A,B" or "A, B".
			listed := strings.Split(strings.TrimPrefix(privileges, "GRANT "), ",")
			if slices.ContainsFunc(listed, func(p string) bool { return strings.TrimSpace(p) == privilege }) {
				return true, nil
			}
		}
	}
	return false, nil
}

// SetStatement is the statement Set runs.
func (a *Adapter) SetStatement(name, value string) (string, error) {
	return statement("PERSIST", name, value)
}

// statement builds "SET <scope> `name` = value". Values are unsigned integers,
// which is all the knobs tp-tuner changes online take.
func statement(scope, name, value string) (string, error) {
	if err := errors.Join(engine.CheckName(name), engine.CheckValue(Name, value)); err != nil {
		return "", err
	}
	return "SET " + scope + " `" + name + "` = " + value, nil
}

func (a *Adapter) set(ctx context.Context, scope, name, value string) error {
	q, err := statement(scope, name, value)
	if err != nil {
		return err
	}
	if _, err := a.q.Query(ctx, q); err != nil {
		return fmt.Errorf("%s: %w", q, err)
	}
	return nil
}

// checkIOPair refuses a value that would make the server change the other one
// of innodb_io_capacity and innodb_io_capacity_max without saying so.
func (a *Adapter) checkIOPair(ctx context.Context, name, value string) error {
	other, above := "", false
	switch name {
	case ioCapacityKey:
		other = ioMaxKey
	case ioMaxKey:
		other, above = ioCapacityKey, true
	default:
		return nil
	}
	live, err := a.live(ctx, other)
	if err != nil {
		return err
	}
	v, okV := number(value)
	o, okO := number(live)
	switch {
	case !okV || !okO:
		return fmt.Errorf("cannot compare %s %q with %s %q", name, value, other, live)
	case above && v < o:
		return engine.CoupledError{Reason: fmt.Sprintf("%s %s is below %s %s: the server would change it too",
			name, value, other, live)}
	case !above && v > o:
		return engine.CoupledError{Reason: fmt.Sprintf("%s %s is above %s %s: the server would cap it",
			name, value, other, live)}
	}
	return nil
}

// Set runs SET PERSIST and waits for the value to be in effect.
func (a *Adapter) Set(ctx context.Context, name, value string) error {
	if err := a.checkIOPair(ctx, name, value); err != nil {
		return err
	}
	before, err := a.statusBefore(ctx, name)
	if err != nil {
		return err
	}
	if err := a.set(ctx, "PERSIST", name, value); err != nil {
		return err
	}
	return a.await(ctx, name, value, before)
}

// Restore brings back the earlier global value. A variable that was not
// persisted is set for the running server only, and its persisted entry is
// removed.
func (a *Adapter) Restore(ctx context.Context, name string, to engine.SettingState) error {
	if err := a.checkIOPair(ctx, name, to.Live); err != nil {
		return err
	}
	before, err := a.statusBefore(ctx, name)
	if err != nil {
		return err
	}
	if to.Persisted != nil {
		if err := a.set(ctx, "PERSIST", name, *to.Persisted); err != nil {
			return err
		}
		// A pool the server left short is not set again while it is resizing.
		var chunk int64
		if name == bufferPool {
			chunk = a.poolChunk(ctx)
		}
		if !engine.Reached(to.Live, *to.Persisted, chunk) {
			if err := a.set(ctx, "GLOBAL", name, to.Live); err != nil {
				return err
			}
		}
		return a.await(ctx, name, to.Live, before)
	}
	if err := a.set(ctx, "GLOBAL", name, to.Live); err != nil {
		return err
	}
	q := "RESET PERSIST IF EXISTS `" + name + "`"
	if _, err := a.q.Query(ctx, q); err != nil {
		return fmt.Errorf("%s: %w", q, err)
	}
	return a.await(ctx, name, to.Live, before)
}

// resizeDone reports whether no buffer pool resize is running.
func (a *Adapter) resizeDone(ctx context.Context) (bool, string, error) {
	rows, err := a.q.Query(ctx, poolResizeStateSQL)
	if err != nil {
		return false, "", fmt.Errorf("read the buffer pool resize status: %w", err)
	}
	status := ""
	if len(rows) > 0 {
		status = text(rows[0]["Value"])
	}
	done := status == "" || strings.HasPrefix(status, "Completed") ||
		strings.HasPrefix(status, "Size did not change") || resizeFailed(status)
	return done, status, nil
}

// resizeFailed reports whether status is the final one of a resize that did
// not happen, or not in full.
func resizeFailed(status string) bool {
	return strings.HasPrefix(status, poolResizeFailed) || status == poolSizeRefused
}

// statusBefore is the resize status before a SET, to tell an old failure from
// one of that SET. It is empty for other variables.
func (a *Adapter) statusBefore(ctx context.Context, name string) (string, error) {
	if name != bufferPool {
		return "", nil
	}
	_, status, err := a.resizeDone(ctx)
	return status, err
}

// await polls until the variable has the value. The buffer pool shows its new
// size before it has it, so there the resize must have finished too, on two
// reads in a row as it starts in the background. A failed resize ends the wait
// at once. The status before the SET tells it from an earlier failure, which
// stays until the next resize starts. One with the same words is given
// resizeGrace.
func (a *Adapter) await(ctx context.Context, name, value, before string) error {
	limit := applyDeadline
	if name == bufferPool {
		limit = resizeDeadline
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	finished, resized := 0, false
	began := time.Now()
	var chunk int64
	if name == bufferPool {
		chunk = a.poolChunk(ctx)
	}
	for {
		live, err := a.live(ctx, name)
		if err != nil {
			return err
		}
		// The server may leave the pool a few chunks short.
		ok, running, status := engine.Reached(live, value, chunk), false, ""
		if name == bufferPool {
			var done bool
			if done, status, err = a.resizeDone(ctx); err != nil {
				return err
			}
			running, resized = !done, resized || !done
			// A failure in the words of before may yet be replaced.
			late := !engine.Reached(live, value, chunk) && time.Since(began) >= resizeGrace
			if resizeFailed(status) && (resized || status != before || late) {
				return fmt.Errorf("%s: the server could not resize the buffer pool (%q); it reports %q instead of %s",
					name, status, live, value)
			}
			if ok && done {
				finished++
				ok = finished >= 2
			} else {
				ok, finished = false, 0
			}
		}
		if ok {
			return nil
		}
		select {
		case <-ctx.Done():
			if running {
				return fmt.Errorf("%s: the resize did not finish within %s (%q)", name, limit, status)
			}
			return fmt.Errorf("%s: the server reports %q instead of %s after %s", name, live, value, limit)
		case <-time.After(pollInterval):
		}
	}
}
