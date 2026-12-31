// SPDX-License-Identifier: FSL-1.1-ALv2

package change

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"math/big"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/tupora/tp-tuner/internal/engine"
)

// changeTimeout bounds one change once it has begun. It is long enough for a
// buffer pool resize.
const changeTimeout = 15 * time.Minute

// Checked is a plan together with what the server says about it.
type Checked struct {
	Plan   Plan
	States map[string]engine.SettingState // of each setting to apply
	// Warnings are to be weighed before anything is changed.
	Warnings []string
}

// Check makes a plan and reads the state of every setting to be applied,
// leaving out those the server says cannot be changed. With strict unset, a
// state that cannot be read refuses the setting; otherwise it is an error. It
// changes nothing.
func Check(ctx context.Context, c engine.Changer, in Input, strict bool) (Checked, error) {
	excluded := maps.Clone(in.Excluded)
	if excluded == nil {
		excluded = map[string]string{}
	}
	states, unread := map[string]engine.SettingState{}, map[string]bool{}
	// What is skipped for low confidence is checked too, so that a reason its
	// flag does not lift is known.
	allowLow := in.AllowLowConfidence
	in.AllowLowConfidence = true
	for {
		in.Excluded = excluded
		p := MakePlan(in)
		again := false
		for i, s := range slices.Concat(p.Apply, p.Static) {
			state, read := states[s.Knob]
			if !read {
				var err error
				state, err = c.State(ctx, s.Knob)
				switch {
				case err != nil && strict:
					return Checked{}, err
				case err != nil:
					state = engine.SettingState{Problem: "its state could not be read: " + err.Error()}
					unread[s.Knob] = true
				}
				states[s.Knob] = state
			}
			// What stops a change now does not stop a fragment.
			why := ""
			if i < len(p.Apply) {
				why = state.Problem
			}
			// Planned again without it, as the others were judged with it.
			if why = cmp.Or(why, staleEvidence(in, s, state, unread[s.Knob])); why != "" {
				excluded[s.Knob] = why
				again = true
			}
		}
		if again {
			continue
		}
		if in.AllowLowConfidence == allowLow {
			out := Checked{Plan: p, States: states}
			for _, s := range slices.Concat(p.Apply, p.Static) {
				if w := reloadWarning(in, s, states[s.Knob]); w != "" {
					out.Warnings = append(out.Warnings, w)
				}
			}
			return out, nil
		}
		in.AllowLowConfidence = allowLow
	}
}

// Drift reports the settings whose running value is no longer the one the
// advice was based on.
func (c Checked) Drift() error {
	var drifted []string
	for _, s := range c.Plan.Apply {
		if live := c.States[s.Knob].Live; !engine.SameValue(live, s.From) {
			drifted = append(drifted, fmt.Sprintf("%s is %q, the advice was based on %q", s.Knob, live, s.From))
		}
	}
	if len(drifted) > 0 {
		return fmt.Errorf("settings changed while they were analyzed, so nothing was changed: %s; run again",
			strings.Join(drifted, "; "))
	}
	return nil
}

// Request is an apply.
type Request struct {
	Adapter engine.Adapter // the connection the analysis used
	Input   Input
	Target  string
	Engine  string
	Version string
	Server  engine.Identity
	Dir     string // of the rollback files and fragments
	Now     time.Time
	// AllowReplica lets a server that is not the primary be changed.
	AllowReplica bool
	// Begin is called once the files are written, before the first change.
	Begin func(Result)
}

// allowRole refuses a server that is a replica, or may be one.
func (r Request) allowRole() error {
	if r.AllowReplica || r.Server.Role == engine.RolePrimary {
		return nil
	}
	return NotPrimary(r.Server.Role)
}

// NotPrimary is why a server of this role is not changed.
func NotPrimary(role string) error {
	return fmt.Errorf("the server's role is %q, not primary; pass --allow-replica to change it anyway",
		cmp.Or(role, "unknown"))
}

// Result says what an apply did.
type Result struct {
	ID       string // empty when there was nothing to do
	Plan     Plan
	Applied  []Step   // verified on the server
	Record   string   // path of the rollback file, empty when nothing is applied
	Fragment string   // path of the fragment, empty when there is none
	Warnings []string // of the server, see Checked
}

// Apply carries out the plan. It writes the rollback file before the first
// change, changes one setting at a time, verifies each, and stops at the first
// failure without undoing the earlier ones. A cancelled context stops it
// before the next change; a change already begun is finished and recorded.
func Apply(ctx context.Context, r Request) (Result, error) {
	a := r.Adapter
	res := Result{Plan: MakePlan(r.Input)}
	if res.Plan.Managed != "" {
		return res, fmt.Errorf("managed service detected (%s): tp-tuner does not change its settings; "+
			"nothing was changed and no file was written", res.Plan.Managed)
	}
	if err := r.allowRole(); err != nil {
		return res, fmt.Errorf("nothing was changed: %w", err)
	}
	if len(res.Plan.Apply) > 0 {
		if err := a.Preflight(ctx); err != nil {
			return res, fmt.Errorf("nothing was changed: %w", err)
		}
		if r.Server.ID == "" {
			return res, errors.New("nothing was changed: the server gives no identifier, so a later rollback " +
				"could not confirm that it is connected to the same server")
		}
	}
	var checked Checked
	// A fragment raises settings too, so it is checked against the server, and
	// what is skipped is too, so that its reason is the one a dry run gives.
	if len(r.Input.Recs) > 0 {
		var err error
		if checked, err = Check(ctx, a, r.Input, true); err != nil {
			return res, fmt.Errorf("nothing was changed: %w", err)
		}
		res.Plan = checked.Plan
		res.Warnings = checked.Warnings
		if err := checked.Drift(); err != nil {
			return res, err
		}
	}
	if len(res.Plan.Apply)+len(res.Plan.Static) == 0 {
		return res, nil
	}

	id, err := NewID(r.Now)
	if err != nil {
		return res, fmt.Errorf("nothing was changed: %w", err)
	}
	res.ID = id
	record := &Record{
		Format: recordFormat, ID: id, Target: r.Target, Engine: r.Engine, ServerVersion: r.Version,
		Created: r.Now.UTC(), Server: Server(r.Server),
	}
	for _, s := range res.Plan.Apply {
		state := checked.States[s.Knob]
		record.Changes = append(record.Changes, Entry{
			Knob: s.Knob, PreviousLive: state.Live, PreviousPersisted: state.Persisted,
			New: s.To, Status: StatusPlanned,
		})
	}
	if len(record.Changes) > 0 {
		// Held from before the file exists, so that no rollback gets in between.
		if err := ensureDir(r.Dir); err != nil {
			return res, fmt.Errorf("nothing was changed: the rollback file cannot be written: %w", err)
		}
		unlock, err := Lock(r.Dir, id)
		if err != nil {
			return res, fmt.Errorf("nothing was changed: %w", err)
		}
		defer unlock()
		if res.Record, err = record.create(r.Dir); err != nil {
			return res, fmt.Errorf("nothing was changed: the rollback file cannot be written: %w", err)
		}
	}
	if len(res.Plan.Static) > 0 {
		text := Fragment(r.Engine, id, res.Plan.Static)
		if res.Fragment, err = createFile(r.Dir, FragmentName(r.Engine, id), []byte(text)); err != nil {
			return res, fmt.Errorf("nothing was changed: the config fragment cannot be written: %w", err)
		}
	}
	if r.Begin != nil {
		r.Begin(res)
	}

	for i, s := range res.Plan.Apply {
		if err := ctx.Err(); err != nil {
			return res, stopped(res, i, fmt.Errorf("interrupted before %s", s.Knob), "")
		}
		now, reached, err := applyOne(ctx, a, record, i, r.Dir)
		if err != nil {
			return res, stopped(res, i, fmt.Errorf("%s: %w", s.Knob, err), now)
		}
		s.Reached = reached
		res.Applied = append(res.Applied, s)
	}
	return res, nil
}

// applyOne changes the setting of record.Changes[i] and verifies it. On
// failure it also says what the server holds now, if the setting was touched,
// and on success the running value when that ended short of the new one.
func applyOne(ctx context.Context, a engine.Adapter, record *Record, i int, dir string) (now, reached string, err error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), changeTimeout)
	defer cancel()
	c := &record.Changes[i]
	// Before each change: the server may have been edited since the last.
	if err := a.Preflight(ctx); err != nil {
		return "", "", fmt.Errorf("not changed: %w", err)
	}
	before, err := a.State(ctx, c.Knob)
	if err != nil {
		return "", "", fmt.Errorf("not changed: %w", err)
	}
	if !engine.SameValue(before.Live, c.PreviousLive) || !samePersisted(before.Persisted, c.PreviousPersisted) {
		return "", "", fmt.Errorf("not changed: it was changed by someone else, now %s", describe(before))
	}
	if before.Problem != "" {
		return "", "", fmt.Errorf("not changed: %s", before.Problem)
	}
	c.Status = StatusStarted
	if err := record.save(dir); err != nil {
		c.Status = StatusPlanned
		return "", "", fmt.Errorf("not changed: the rollback file cannot be updated: %w", err)
	}

	setErr := a.Set(ctx, c.Knob, c.New)
	after, stateErr := a.State(ctx, c.Knob)
	if stateErr != nil {
		return "unknown: " + stateErr.Error(), "", errors.Join(setErr,
			fmt.Errorf("the change could not be verified: %w", stateErr))
	}
	if setErr == nil && (!after.Is(c.New) || after.Persisted == nil ||
		!engine.SameValue(*after.Persisted, c.New)) {
		setErr = fmt.Errorf("the server does not report %s after the change", c.New)
	}
	if setErr != nil {
		return describe(after), "", setErr
	}
	c.Status = StatusApplied
	if err := record.save(dir); err != nil {
		return describe(after), "", fmt.Errorf("changed and verified, but the rollback file cannot be updated "+
			"(rollback still covers it): %w", err)
	}
	if !engine.SameValue(after.Live, c.New) {
		return "", after.Live, nil
	}
	return "", "", nil
}

// stopped explains an apply that ended at step i.
func stopped(res Result, i int, cause error, now string) error {
	var b strings.Builder
	fmt.Fprintf(&b, "apply stopped: %v\n", cause)
	names := func(steps []Step) string {
		if len(steps) == 0 {
			return "none"
		}
		out := make([]string, len(steps))
		for i, s := range steps {
			out[i] = fmt.Sprintf("%s (%s -> %s%s)", s.Knob, s.From, s.Now(), s.Shortfall())
		}
		return strings.Join(out, ", ")
	}
	fmt.Fprintf(&b, "changed and verified: %s\n", names(res.Applied))
	rest := res.Plan.Apply[i:]
	if now != "" {
		fmt.Fprintf(&b, "failed: %s, state now: %s\n", rest[0].Knob, now)
		rest = rest[1:]
	}
	fmt.Fprintf(&b, "not attempted: %s\n", names(rest))
	if res.Fragment != "" {
		fmt.Fprintf(&b, "config fragment: %s\n", res.Fragment)
	}
	fmt.Fprintf(&b, "rollback file: %s\nroll back with: tp-tuner rollback %s", res.Record, res.ID)
	return errors.New(b.String())
}

func describe(s engine.SettingState) string {
	persisted := "nothing"
	if s.Persisted != nil {
		persisted = fmt.Sprintf("%q", *s.Persisted)
	}
	if s.Unheld != "" {
		persisted += "; " + s.Unheld
	}
	return fmt.Sprintf("running %q, persisted %s", s.Live, persisted)
}

func samePersisted(a, b *string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return engine.SameValue(*a, *b)
}

// SameServer says why the connected server is not the one of the record; empty
// when it is. A MySQL server_uuid belongs to one server, so a role changed by
// a failover does not matter. PostgreSQL replicas share the system identifier,
// so there the role must match, except for a standby that was promoted without
// a restart: the same server process is the same server.
func SameServer(r *Record, connected engine.Identity) string {
	recorded := engine.Identity(r.Server)
	promoted := recorded.Role == engine.RoleReplica && connected.Role == engine.RolePrimary &&
		recorded.Instance != "" && recorded.Instance == connected.Instance
	if r.Engine == "mysql" || promoted {
		connected.Role = recorded.Role
	}
	return recorded.Mismatch(connected)
}

// Restored says what a rollback did.
type Restored struct {
	Restored []string // brought back now
	Already  []string // found as they were
	// LeftAlone names settings changed by someone else since, with their state.
	LeftAlone []string
	// Conflicting names settings whose earlier value would now change another
	// one, which someone else set since, with the reason.
	Conflicting []string
	// Warnings are what a restore does besides bringing settings back.
	Warnings []string
	// unsaved are the restores the rollback file could not be told of.
	unsaved []error
}

// unsafeRestore is a reason of the server not to restore anything now.
type unsafeRestore struct{ error }

// Rollback brings back the settings of a record, newest first, on a server
// that SameServer accepted. A setting that holds neither the value applied nor
// the earlier one is left alone. It stops before a restore the server's
// RestorePreflight refuses, and at the first failure; the rollback file then
// allows another run. A file that cannot be updated does not stop it.
func Rollback(ctx context.Context, a engine.Adapter, r *Record, dir string) (Restored, error) {
	var res Restored
	dir = filepath.Clean(dir)
	stopped := restoreAll(ctx, a, r, dir, &res)
	errs := []error{stopped}
	if len(res.LeftAlone) > 0 {
		errs = append(errs, fmt.Errorf("not rolled back, because someone else changed them since: %s",
			strings.Join(res.LeftAlone, "; ")))
	}
	if len(res.Conflicting) > 0 {
		errs = append(errs, fmt.Errorf("left alone, because another setting has been changed since: %s",
			strings.Join(res.Conflicting, "; ")))
	}
	if len(res.unsaved) > 0 {
		errs = append(errs, fmt.Errorf("the rollback file could not be updated: %w",
			errors.Join(res.unsaved...)))
	}
	return res, errors.Join(errs...)
}

func restoreAll(ctx context.Context, a engine.Adapter, r *Record, dir string, res *Restored) error {
	for i := len(r.Changes) - 1; i >= 0; i-- {
		c := &r.Changes[i]
		if c.Status != StatusStarted && c.Status != StatusApplied {
			continue
		}
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("rollback interrupted before %s; run it again", c.Knob)
		}
		err := rollbackOne(ctx, a, r, c, dir, res)
		var refused unsafeRestore
		var final engine.NoRerunError
		switch {
		case errors.As(err, &refused):
			done := "nothing was changed on the server"
			if len(res.Restored) > 0 {
				done = "nothing more was changed after restoring " + strings.Join(res.Restored, ", ")
			}
			return fmt.Errorf("rollback refused at %s, %s: %w; then run the rollback again", c.Knob, done, err)
		case errors.As(err, &final):
			return fmt.Errorf("rollback stopped at %s: %w", c.Knob, err)
		case err != nil:
			return fmt.Errorf("rollback stopped at %s: %w; run it again when the cause is fixed", c.Knob, err)
		}
	}
	return nil
}

// between reports whether the number v is a, b, or lies between them.
func between(v, a, b string) bool {
	x, okX := new(big.Int).SetString(v, 10)
	y, okY := new(big.Int).SetString(a, 10)
	z, okZ := new(big.Int).SetString(b, 10)
	return okX && okY && okZ && (x.Cmp(y) >= 0 && x.Cmp(z) <= 0 || x.Cmp(z) >= 0 && x.Cmp(y) <= 0)
}

// owned is what of the server's persisted settings a change may have written.
// A planned setting was never touched.
func owned(r *Record) engine.Owned {
	own := engine.Owned{}
	for _, c := range r.Changes {
		if c.Status != StatusPlanned {
			own[c.Knob] = []*string{&c.New, c.PreviousPersisted}
		}
	}
	return own
}

func rollbackOne(ctx context.Context, a engine.Adapter, r *Record, c *Entry, dir string, res *Restored) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), changeTimeout)
	defer cancel()
	state, err := a.State(ctx, c.Knob)
	if err != nil {
		return err
	}
	// A resize under way will change what is running.
	if state.Busy != "" {
		return fmt.Errorf("%s; run the rollback again once it has finished", state.Busy)
	}
	original := func(s engine.SettingState) bool {
		return s.Unheld == "" && s.Is(c.PreviousLive) && samePersisted(s.Persisted, c.PreviousPersisted)
	}
	done := func(list *[]string) {
		*list = append(*list, c.Knob)
		if r.KeepOpen {
			return
		}
		c.Status = StatusRestored
		if err := r.save(dir); err != nil {
			res.unsaved = append(res.unsaved, fmt.Errorf("%s: %w", c.Knob, err))
		}
	}
	if original(state) {
		done(&res.Already)
		return nil
	}
	liveKnown := state.Is(c.New) || state.Is(c.PreviousLive)
	persistedKnown := samePersisted(state.Persisted, c.PreviousPersisted) || samePersisted(state.Persisted, &c.New)
	// A buffer pool resize can stop anywhere on its way, or not start, while
	// the value it was asked for stays persisted, and so can the resize of a
	// restore that has put the earlier persisted value back. A size outside
	// that way was set by someone else.
	ours := c.Knob == bufferPool && between(state.Live, c.PreviousLive, c.New) &&
		(samePersisted(state.Persisted, &c.New) ||
			c.RestoreBegun && samePersisted(state.Persisted, c.PreviousPersisted))
	if !ours && (!liveKnown || !persistedKnown) {
		res.LeftAlone = append(res.LeftAlone, fmt.Sprintf("%s (%s; applied %q)", c.Knob, describe(state), c.New))
		return nil
	}
	// Asked only when something is about to be restored, and before each, as
	// the server may have been edited meanwhile.
	warning, err := a.RestorePreflight(ctx, owned(r))
	if err != nil {
		return unsafeRestore{err}
	}
	if warning != "" && !slices.Contains(res.Warnings, warning) {
		res.Warnings = append(res.Warnings, warning)
	}
	// Saved before the server is touched, so that a run that ends part way can
	// be repeated. A file that cannot be written does not stop the restore.
	begun := c.RestoreBegun
	mark := func(on bool) {
		if c.Knob != bufferPool || c.RestoreBegun == on {
			return
		}
		c.RestoreBegun = on
		if err := r.save(dir); err != nil {
			if on {
				err = fmt.Errorf("%w; if this restore ends part way, a rerun may not recognise the pool: then run "+
					"SET GLOBAL %s = %s by hand; MySQL may then only show that size, so run the rollback again, "+
					"which finishes the restore", err, c.Knob, c.PreviousLive)
			}
			res.unsaved = append(res.unsaved, fmt.Errorf("%s: %w", c.Knob, err))
		}
	}
	mark(true)
	err = a.Restore(ctx, c.Knob, engine.SettingState{Live: c.PreviousLive, Persisted: c.PreviousPersisted})
	after, stateErr := a.State(ctx, c.Knob)
	var coupled engine.CoupledError
	switch {
	case errors.As(err, &coupled):
		// Nothing was changed; the other settings can still be restored.
		mark(begun)
		res.Conflicting = append(res.Conflicting, fmt.Sprintf("%s (%s)", c.Knob, coupled.Reason))
		return nil
	case stateErr != nil:
		return errors.Join(err, fmt.Errorf("the state afterwards is unknown: %w", stateErr))
	case err != nil:
		return fmt.Errorf("%w (state now: %s)", err, describe(after))
	case !original(after):
		return fmt.Errorf("the server does not report the earlier state after restoring it: %s", describe(after))
	}
	done(&res.Restored)
	return nil
}
