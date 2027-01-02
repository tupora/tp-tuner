// SPDX-License-Identifier: FSL-1.1-ALv2

package mysql

import (
	"cmp"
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
	// The frames the pool holds, which takes PROCESS to read.
	poolHeldSQL = `SELECT SUM(POOL_SIZE) AS pages, @@GLOBAL.innodb_page_size AS page,
@@GLOBAL.innodb_buffer_pool_chunk_size AS chunk, @@GLOBAL.innodb_buffer_pool_instances AS instances,
IF(@@GLOBAL.large_pages, @@GLOBAL.large_page_size, 0) AS large_page
FROM information_schema.INNODB_BUFFER_POOL_STATS`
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
	largePagesKey   = "large_pages"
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
		} else {
			s.Unheld = a.unheld(ctx, s.Live)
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
	// The running value of such a pool is not one that could be restored.
	s.Problem = cmp.Or(s.Problem, s.Unheld)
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

// poolSize is what the pool really holds, and the steps it is sized in. The
// variable, and Innodb_buffer_pool_pages_total which follows it, can read a
// size the pool never reached: after a failed resize the server still has the
// size asked for as its own, so setting that again writes the variable and
// resizes nothing.
type poolSize struct {
	held, page, chunk, instances, largePage int64
}

func (a *Adapter) poolSize(ctx context.Context) (poolSize, error) {
	row, err := a.one(ctx, poolHeldSQL)
	if err != nil {
		return poolSize{}, err
	}
	var n [5]int64
	for i, column := range []string{"pages", "page", "chunk", "instances", "large_page"} {
		v, ok := number(row[column])
		if !ok {
			return poolSize{}, fmt.Errorf("the server gives no %s", column)
		}
		n[i] = int64(v)
	}
	p := poolSize{held: n[0] * n[1], page: n[1], chunk: n[2], instances: n[3], largePage: n[4]}
	if p.held <= 0 || p.page <= 0 || p.chunk <= p.page || p.instances <= 0 {
		return poolSize{}, fmt.Errorf("the server gives impossible sizes: %v", n)
	}
	return p, nil
}

// matches reports whether a pool that holds this much can have the size the
// variable reads. buf_chunk_init() in buf0buf.cc adds pages for the block
// descriptors to each chunk and takes them out again, but may lose one page to
// align the first frame, so a healthy pool is at most a page per chunk short
// (measured: 8161 of 8192 pages with 1M chunks, 8190 with 32M). With chunks as
// small as that, that allowance can also hide a resize that fell short by less
// than a page per chunk. It may hold more: an allocation is rounded up to the
// page size of the system, 64K at most, or to that of the large pages.
func (p poolSize) matches(size int64) bool {
	chunks := (size + p.chunk - 1) / p.chunk
	short := size - p.held
	return short <= chunks*p.page && -short <= chunks*max(p.largePage, 64<<10)
}

// chunked is the whole chunks held, in bytes: the size the advice is for. It is
// not rounded to the instances, which would give back up to a step that is not
// there, at times all that the variable reads. A chunk that lost no page counts
// for a little more than one, which matters when chunks have few pages: with 1M
// chunks the result is up to 1.6% too high with 16K pages and 6.7% with 64K.
func (p poolSize) chunked() int64 { return p.held / (p.chunk - p.page) * p.chunk }

// size is the value to set so that the server takes the pool for what it
// holds: the whole chunks held, rounded up as the server rounds, so that
// setting it shrinks the pool as a whole by nothing. With several instances
// that hold unequal shares, one of them can shrink while another grows.
func (p poolSize) size() int64 {
	step := p.chunk * p.instances
	return (p.chunked() + step - 1) / step * step
}

// unheld says why size, as the variable reads it, cannot be taken for what the
// pool holds; empty when it can.
func (a *Adapter) unheld(ctx context.Context, size string) string {
	n, err := strconv.ParseInt(size, 10, 64)
	if err != nil {
		return ""
	}
	p, err := a.poolSize(ctx)
	switch {
	case err != nil:
		return fmt.Sprintf("the size the pool holds cannot be read (it takes PROCESS): %v", err)
	case !p.matches(n):
		return fmt.Sprintf("the pool holds %d bytes, not %d; %s", p.held, n, byHand(n))
	}
	return ""
}

// poolCheck is what comparing the size the variable reads with what the pool
// holds came to. The zero value is agreement.
type poolCheck struct {
	// held is what the pool holds, in bytes, when that is not what is shown;
	// pages is the same in pages, and size in whole chunks.
	held, pages, size int64
	// unverified says why the size shown could not be checked.
	unverified string
}

// poolDiffers words a pool that does not hold what the variable reads.
func poolDiffers(shown string, held, size int64) string {
	return fmt.Sprintf("%s shows %s but the pool holds %d bytes, as after a resize that failed; tp-tuner uses "+
		"%d, the size held in whole chunks. Setting %s again resizes nothing: first set another size with SET "+
		"GLOBAL, or restart the server", bufferPool, shown, held, size, shown)
}

// agrees is matches, but a pool on large pages reads up to a step more than it
// was set to, so it also takes one short by less than that.
func (p poolSize) agrees(shown int64) bool {
	chunks := (shown + p.chunk - 1) / p.chunk
	short := shown - p.held
	return p.matches(shown) ||
		p.largePage > 0 && short > 0 && short < p.chunk*p.instances+chunks*p.page
}

// checkPool compares the size the variable reads with what the pool holds. Only
// a resize can make them differ, so a server that has not had one since it
// started is taken at its word: it may lay the pool out in another way. No
// failure here fails a command.
func (a *Adapter) checkPool(ctx context.Context, shown string) poolCheck {
	n, err := strconv.ParseInt(shown, 10, 64)
	if err != nil {
		return poolCheck{}
	}
	unreadable := func(err error) poolCheck {
		why := fmt.Sprintf("%s (%s) is unverified: what the pool holds cannot be read, which takes %s",
			bufferPool, shown, grantProcess)
		// Inspect has already named the grant.
		if !accessDenied(err) || !a.named([]string{grantProcess}) {
			why += ": " + firstLine(err)
		}
		return poolCheck{unverified: why}
	}
	running := poolCheck{unverified: fmt.Sprintf("a buffer pool resize is in progress, so %s (%s) is not "+
		"verified against what the pool holds", bufferPool, shown)}

	done, status, err := a.resizeDone(ctx)
	switch {
	case err != nil:
		return unreadable(err)
	case status == "":
		return poolCheck{}
	case !done:
		return running
	}
	p, err := a.poolSize(ctx)
	switch {
	case err != nil:
		return unreadable(err)
	case p.agrees(n):
		return poolCheck{}
	}
	// The variable was read before the pool, and a resize may have run since.
	before, _, errBefore := a.resizeDone(ctx)
	now, errNow := a.live(ctx, bufferPool)
	p, errPool := a.poolSize(ctx)
	after, _, errAfter := a.resizeDone(ctx)
	switch err := cmp.Or(errBefore, errNow, errPool, errAfter); {
	case err != nil:
		return unreadable(err)
	case !before || !after || now != shown:
		return running
	case p.agrees(n):
		return poolCheck{}
	}
	return poolCheck{held: p.held, pages: p.held / p.page, size: p.chunked()}
}

// byHand is what to do about a pool that reads size and holds something else.
func byHand(size int64) string {
	return fmt.Sprintf("setting %d again would not resize it; %s", size, handAdvice(size))
}

// handAdvice is how to get past a size that setting would not bring. SET
// PERSIST would make a rollback take the pool for someone else's.
func handAdvice(size int64) string {
	return fmt.Sprintf("by hand use SET GLOBAL, not SET PERSIST, to set %s to a size other than %d, or restart "+
		"the server; for a rollback take a size between the applied and the earlier one, and run the rollback "+
		"again afterwards", bufferPool, size)
}

// stuck reports whether no rerun can bring the pool to size: it does not hold
// it, and there is nothing else to set first, as what it holds rounds up to
// size, or past it while the pool is short of it.
func (a *Adapter) stuck(ctx context.Context, size string) (int64, bool) {
	n, err := strconv.ParseInt(size, 10, 64)
	if err != nil {
		return 0, false
	}
	p, err := a.poolSize(ctx)
	return n, err == nil && !p.matches(n) && (p.size() == n || p.size() > n && p.held < n)
}

// beforeResize returns the resize status before a SET of the pool to target,
// which tells an old failure from one of that SET. When the last resize failed,
// or the pool does not hold what the variable reads, the server's own size may
// be the target already, and that SET would do nothing. It is then first told
// the size held, which makes its own size differ from the target. A run that
// ends after this has changed neither the persisted value nor what is held.
func (a *Adapter) beforeResize(ctx context.Context, name, target string) (string, error) {
	if name != bufferPool {
		return "", nil
	}
	_, status, err := a.resizeDone(ctx)
	if err != nil {
		return "", err
	}
	live, err := a.live(ctx, name)
	if err != nil {
		return "", err
	}
	persisted, err := a.persisted(ctx, name)
	if err != nil {
		return "", err
	}
	now, errNow := strconv.ParseInt(live, 10, 64)
	want, errWant := strconv.ParseInt(target, 10, 64)
	p, err := a.poolSize(ctx)
	// Without the size held there is nothing to tell the server, and await
	// claims no success.
	if err != nil || errNow != nil || errWant != nil || !resizeFailed(status) && p.matches(now) {
		return status, nil
	}
	// A size past the target of a pool that is short of it would grow the pool
	// further than asked.
	size := p.size()
	if size == want || size > want && p.held < want {
		return status, nil
	}
	if size < p.held {
		return "", engine.NoRerunError{Reason: fmt.Sprintf("%s: nothing was set, as %d bytes, the size to set "+
			"first, is less than the %d the pool holds; %s", name, size, p.held, handAdvice(want))}
	}
	if err := a.unchanged(ctx, name, live, persisted, p.held); err != nil {
		return "", err
	}
	if err := a.set(ctx, "GLOBAL", name, strconv.FormatInt(size, 10)); err != nil {
		return "", err
	}
	if status, err = a.settle(ctx, name); err != nil {
		return "", err
	}
	// A size the server refused leaves the variable as it was.
	left := strconv.FormatInt(size, 10)
	if status == poolSizeRefused {
		left = live
	}
	return status, a.asLeft(ctx, name, left, status, persisted, p.held, size)
}

// poolNow is the pool as read again.
type poolNow struct {
	done            bool // no resize is running, nor was one seen during the reads
	status          string
	live, persisted string
	size            poolSize
}

func (a *Adapter) poolAgain(ctx context.Context, name string) (poolNow, error) {
	var now poolNow
	var err error
	if now.done, now.status, err = a.resizeDone(ctx); err != nil {
		return now, err
	}
	if now.live, err = a.live(ctx, name); err != nil {
		return now, err
	}
	if now.size, err = a.poolSize(ctx); err != nil {
		return now, fmt.Errorf("%s: the size the pool holds cannot be read again: %w", name, err)
	}
	if now.persisted, err = a.persisted(ctx, name); err != nil {
		return now, err
	}
	// A resize by someone else may have run between these reads.
	done, status, err := a.resizeDone(ctx)
	now.done = now.done && done && status == now.status
	return now, err
}

// unchanged reads the pool again, directly before the SET of the size held, so
// that it does not shrink a pool that someone else has resized since.
func (a *Adapter) unchanged(ctx context.Context, name, live, persisted string, held int64) error {
	now, err := a.poolAgain(ctx, name)
	if err != nil {
		return fmt.Errorf("nothing was set: %w", err)
	}
	if !now.done || now.live != live || now.persisted != persisted || now.size.held != held {
		return fmt.Errorf("%s: the pool changed meanwhile, so nothing was set; run the command again", name)
	}
	return nil
}

// asLeft reads the pool again after the SET of the size held, so that the
// statements that follow do not undo what someone else has set since. The
// server writes the variable before it reports the end of a resize. The pool
// may have grown towards size, where instances differed. live is the variable
// expected. One below it counts only while the resize status still reads as
// settled, what settle returned for this SET: another resize writes another
// text. Not told apart is one to exactly such a size that ends within the same
// second, or before settle has read the status, which then returns its text.
func (a *Adapter) asLeft(ctx context.Context, name, live, settled, persisted string, held, size int64) error {
	now, err := a.poolAgain(ctx, name)
	if err != nil {
		return fmt.Errorf("nothing more was set: %w", err)
	}
	// After a size the server refused, the variable expected is the old one.
	asSet := now.live == live ||
		live == strconv.FormatInt(size, 10) && now.status == settled && now.size.endedShort(now.live, size, held)
	if !now.done || !asSet || now.persisted != persisted ||
		!now.size.matches(min(max(now.size.held, held), size)) {
		return fmt.Errorf("%s: the pool changed meanwhile, so nothing more was set; run the command again", name)
	}
	return nil
}

// endedShort reports whether shown, below the size set by whole steps, is what
// the server writes for the pool it now holds. With very many chunks the pages
// that each one loses add up to a step, and buf_pool_resize() writes the size
// held, rounded up, to the variable. A pool that holds about a chunk less than
// before is someone else's doing.
func (p poolSize) endedShort(shown string, size, before int64) bool {
	n, err := strconv.ParseInt(shown, 10, 64)
	step := p.chunk * p.instances
	return err == nil && n < size && (size-n)%step == 0 && n == (p.held+step-1)/step*step &&
		before-p.held < p.chunk-p.page
}

// persisted is the value stored by SET PERSIST, empty when there is none.
func (a *Adapter) persisted(ctx context.Context, name string) (string, error) {
	rows, err := a.q.Query(ctx, persistedValueSQL, name)
	if err != nil {
		return "", fmt.Errorf("read the persisted value of %s: %w", name, err)
	}
	if len(rows) == 0 {
		return "", nil
	}
	return text(rows[0]["value"]), nil
}

// settle waits until no resize is running, on two reads in a row, and returns
// the status it ended with, a failure or not.
func (a *Adapter) settle(ctx context.Context, name string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, resizeDeadline)
	defer cancel()
	for finished := 0; ; {
		done, status, err := a.resizeDone(ctx)
		if err != nil {
			return "", err
		}
		if finished++; !done {
			finished = 0
		}
		if finished >= 2 {
			return status, nil
		}
		select {
		case <-ctx.Done():
			return "", fmt.Errorf("%s: the resize did not finish within %s (%q)", name, resizeDeadline, status)
		case <-time.After(pollInterval):
		}
	}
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
	// With large pages each chunk holds more than its size, so that a resized
	// pool reads a step more than it was set to.
	large, err := a.live(ctx, largePagesKey)
	if err != nil {
		return fmt.Sprintf("whether the server uses large pages cannot be read, and tp-tuner does not change "+
			"the pool of one that does: %v", err), nil
	}
	if !strings.EqualFold(large, "OFF") {
		return fmt.Sprintf("large_pages is %s, and tp-tuner does not change the pool of a server with large "+
			"pages, where it reads a step more than it was set to", large), nil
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
	before, err := a.beforeResize(ctx, name, value)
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
	first := to.Live
	if to.Persisted != nil {
		first = *to.Persisted
	}
	before, err := a.beforeResize(ctx, name, first)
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
				// The variable may have been read before the resize wrote it.
				if now, err := a.live(ctx, name); err == nil {
					live = now
				}
				reason := fmt.Sprintf("%s: the server could not resize the buffer pool (%q); it reports %q instead of %s",
					name, status, live, value)
				if p, err := a.poolSize(ctx); err != nil {
					reason += fmt.Sprintf(", and the size the pool holds cannot be read: %v", err)
				} else {
					reason += fmt.Sprintf("; the pool holds %d bytes", p.held)
				}
				if n, ok := a.stuck(ctx, value); ok {
					return engine.NoRerunError{Reason: reason + "; " + byHand(n)}
				}
				return errors.New(reason)
			}
			if ok && done {
				finished++
				ok = finished >= 2
			} else {
				ok, finished = false, 0
			}
		}
		if ok {
			// The variable is what was asked for, not what the pool holds.
			if name == bufferPool {
				if why := a.unheld(ctx, live); why != "" {
					reason := fmt.Sprintf("%s: the server reports %s, but %s", name, live, why)
					if _, ok := a.stuck(ctx, value); ok {
						return engine.NoRerunError{Reason: reason}
					}
					return errors.New(reason)
				}
			}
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
