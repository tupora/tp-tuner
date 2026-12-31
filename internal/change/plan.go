// SPDX-License-Identifier: FSL-1.1-ALv2

// Package change turns recommendations into changes of a server: it plans
// them, writes config fragments for those that need a restart, applies the
// rest one by one, and rolls them back from a record written beforehand.
package change

import (
	"cmp"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"time"

	"github.com/tupora/tp-tuner/internal/engine"
	"github.com/tupora/tp-tuner/internal/recommend"
	"github.com/tupora/tp-tuner/internal/safety"
)

const (
	bufferPool    = "innodb_buffer_pool_size"
	redoCapacity  = "innodb_redo_log_capacity"
	ioCapacity    = "innodb_io_capacity"
	ioCapacityMax = "innodb_io_capacity_max"

	redoReason = "tp-tuner cannot verify the free disk space over SQL, and raising the redo log capacity " +
		"on a volume that is too small has crashed MySQL 8.0 and 8.4; check the free space and set it by hand"

	unknownRAM = "host RAM is unknown, so the memory budget of this increase cannot be checked"

	// LowConfidence is why advice of low confidence is skipped.
	LowConfidence = "low confidence; pass --allow-low-confidence to apply it"
)

// Step is the change of one setting, in the server's own unit.
type Step struct {
	Knob     string
	From, To string
	Unit     string // the server's unit, such as "8kB" or "B"; empty for none
	Increase bool
	// Reached is the running value of an applied step that ended short of To,
	// as a buffer pool may; empty otherwise.
	Reached string
}

// Now is the running value of an applied step.
func (s Step) Now() string { return cmp.Or(s.Reached, s.To) }

// Shortfall tells that an applied step ended short of the value asked for;
// empty when it did not.
func (s Step) Shortfall() string {
	if s.Reached == "" {
		return ""
	}
	return fmt.Sprintf(", requested %s, within 0.5%%", s.To)
}

// Refusal is a recommendation that is not carried out.
type Refusal struct {
	Knob, Reason string
}

// Plan says what to do with the recommendations.
type Plan struct {
	Apply   []Step // changed online, in this order
	Static  []Step // for a config fragment: they need a restart
	Refused []Refusal
	Managed string // the managed service, which refuses everything
}

// Input is what a plan is made from.
type Input struct {
	// Recommendations after the guardrails.
	Recs []recommend.Recommendation
	// Guard is what the guardrails judged them by.
	Guard safety.Context
	// Settings are the current values, raw, as the advice was based on them.
	Settings map[string]engine.Setting
	// Excluded says per knob why it cannot be changed right now.
	Excluded map[string]string
	// AllowLowConfidence carries out advice of low confidence too.
	AllowLowConfidence bool
	// NoRAM and NoCPUs say that the host's value was not stated, only
	// detected on the machine running tp-tuner, which may not be the server.
	NoRAM, NoCPUs bool
	// History is set when the evidence comes from stored samples, and
	// Analyzed is when the server and the samples were read.
	History  *History
	Analyzed time.Time
}

// uses reports whether the advice rests on a fact.
func uses(r recommend.Recommendation, metric string) bool {
	return slices.ContainsFunc(r.Evidence, func(e recommend.Evidence) bool { return e.Metric == metric })
}

func unstated(flag, what string) string {
	return fmt.Sprintf("it depends on the %s of the database host, and only this machine's could be detected; pass %s",
		what, flag)
}

// MakePlan decides what happens to each recommendation. It changes nothing.
func MakePlan(in Input) Plan {
	p := makePlan(in)
	if in.AllowLowConfidence {
		return p
	}
	// A reason that --allow-low-confidence does not lift is the one to show,
	// so that nobody passes the flag for nothing.
	in.AllowLowConfidence = true
	with := makePlan(in)
	for i, r := range p.Refused {
		if r.Reason != LowConfidence {
			continue
		}
		if j := slices.IndexFunc(with.Refused, func(o Refusal) bool { return o.Knob == r.Knob }); j >= 0 {
			p.Refused[i].Reason = with.Refused[j].Reason
		}
	}
	return p
}

func makePlan(in Input) Plan {
	p := Plan{Managed: in.Guard.ManagedService}
	refuse := func(knob, reason string) { p.Refused = append(p.Refused, Refusal{knob, reason}) }
	seen := map[string]int{}
	for _, r := range in.Recs {
		seen[r.Knob]++
	}

	var candidates []recommend.Recommendation
	for _, r := range in.Recs {
		k, known := in.Guard.Catalog.Get(r.Knob, in.Guard.Version)
		excluded := in.Excluded[r.Knob]
		var reason string
		switch {
		case p.Managed != "":
			reason = fmt.Sprintf("managed service (%s): change settings through the provider", p.Managed)
		case r.Knob == redoCapacity:
			reason = redoReason
		case !known:
			reason = "not in the knob catalog for this server version"
		case k.Durability && !in.Guard.AllowDurability:
			reason = "trades durability for speed; pass --allow-durability-tradeoffs to apply it"
		case r.ApplyMethod == recommend.ApplyAdviceOnly || k.ApplyMethod == recommend.ApplyAdviceOnly:
			reason = "advice only"
		case excluded != "":
			reason = excluded
		case seen[r.Knob] > 1:
			reason = "recommended more than once"
		case in.NoRAM && uses(r, "host.ram_mb"):
			reason = unstated("--ram", "RAM")
		case in.NoCPUs && uses(r, "host.cpus"):
			reason = unstated("--cpus", "CPUs")
		default:
			step, err := convert(r, in.Settings)
			switch {
			case err != nil:
				reason = err.Error()
			case k.Memory && step.Increase && in.NoRAM:
				reason = unstated("--ram", "RAM")
			case k.Memory && step.Increase && in.Guard.Host.RAMBytes <= 0:
				reason = unknownRAM
			default:
				// Before the budget: a change that will not happen must not
				// count in it.
				if err := checkStep(in, step, r.RequiresRestart); err != nil {
					reason = err.Error()
				}
			}
		}
		if reason != "" {
			refuse(r.Knob, reason)
			continue
		}
		if !in.AllowLowConfidence && r.Confidence == recommend.ConfidenceLow {
			refuse(r.Knob, LowConfidence)
			continue
		}
		candidates = append(candidates, r)
	}

	// Judged again without those the judging itself lowers to low confidence.
	var all, now map[string]recommend.Recommendation
	var allDropped, nowDropped map[string]string
	for {
		// The guardrails budgeted all recommendations together. A decrease
		// that is refused never happens, and one that needs a restart has not
		// happened when the others are applied, so judge each set again on its
		// own.
		all, allDropped = guard(in, candidates)
		var online []recommend.Recommendation
		for _, r := range candidates {
			if !r.RequiresRestart {
				online = append(online, r)
			}
		}
		now, nowDropped = guard(in, online)
		if in.AllowLowConfidence {
			break
		}
		before := len(candidates)
		candidates = slices.DeleteFunc(candidates, func(r recommend.Recommendation) bool {
			kept := now
			if r.RequiresRestart {
				kept = all
			}
			low := kept[r.Knob].Confidence == recommend.ConfidenceLow
			if low {
				refuse(r.Knob, LowConfidence)
			}
			return low
		})
		if len(candidates) == before {
			break
		}
	}

	for _, r := range candidates {
		kept, dropped := now, nowDropped
		if r.RequiresRestart {
			kept, dropped = all, allDropped
		}
		g, ok := kept[r.Knob]
		if !ok {
			refuse(r.Knob, dropped[r.Knob])
			continue
		}
		step, err := convert(g, in.Settings)
		if err == nil {
			err = checkStep(in, step, r.RequiresRestart)
		}
		switch {
		case err != nil:
			refuse(r.Knob, err.Error())
		case r.RequiresRestart:
			p.Static = append(p.Static, step)
		default:
			p.Apply = append(p.Apply, step)
		}
	}
	p.checkIOPair(in.Settings)
	p.order()
	slices.SortStableFunc(p.Static, func(a, b Step) int { return cmp.Compare(a.Knob, b.Knob) })
	return p
}

// guard runs the guardrails on recs alone and returns what they keep, and why
// they drop the rest.
func guard(in Input, recs []recommend.Recommendation) (kept map[string]recommend.Recommendation, dropped map[string]string) {
	c := in.Guard
	c.Current = make(map[string]safety.Setting, len(in.Settings))
	for name, s := range in.Settings {
		c.Current[name] = safety.Setting{Value: s.Value, Unit: s.Unit}
	}
	out, warnings := safety.Apply(recs, c)
	kept = map[string]recommend.Recommendation{}
	for _, r := range out {
		kept[r.Knob] = r
	}
	dropped = map[string]string{}
	unchecked := ""
	for _, w := range warnings {
		if strings.HasPrefix(w, "memory budget not checked") {
			unchecked = w
		}
	}
	for _, r := range recs {
		if k, _ := c.Catalog.Get(r.Knob, c.Version); unchecked != "" && k.Memory {
			if step, err := convert(r, in.Settings); err == nil && step.Increase {
				delete(kept, r.Knob)
				dropped[r.Knob] = unchecked
				continue
			}
		}
		if _, ok := kept[r.Knob]; ok {
			continue
		}
		dropped[r.Knob] = "dropped by the guardrails, which judge only the changes made together"
		for _, w := range warnings {
			if rest, ok := strings.CutPrefix(w, r.Knob+": "); ok {
				dropped[r.Knob] = rest
				break
			}
		}
	}
	return kept, dropped
}

// convert expresses a recommendation in the server's own unit. A value that is
// not a whole number of server units is rounded towards the current one.
func convert(r recommend.Recommendation, settings map[string]engine.Setting) (Step, error) {
	s, ok := settings[r.Knob]
	if !ok {
		return Step{}, fmt.Errorf("the server did not report its current value")
	}
	step := Step{Knob: r.Knob, From: s.Value, To: r.Recommended, Unit: s.Unit}
	cur, curOK := new(big.Rat).SetString(s.Value)
	want, wantOK := new(big.Rat).SetString(r.Recommended)
	switch {
	case r.Unit == "" && s.Unit == "":
	case r.Unit == "" || s.Unit == "":
		return Step{}, fmt.Errorf("cannot convert from unit %q to the server's %q", r.Unit, s.Unit)
	default:
		from, okFrom := recommend.UnitBytes(r.Unit)
		to, okTo := recommend.UnitBytes(s.Unit)
		if !okFrom || !okTo || !curOK || !wantOK || to <= 0 {
			return Step{}, fmt.Errorf("cannot convert %q %s to the server's unit %q", r.Recommended, r.Unit, s.Unit)
		}
		want.Mul(want, big.NewRat(from, to))
		// Div rounds down for a positive divisor.
		n := new(big.Int).Div(want.Num(), want.Denom())
		if !want.IsInt() && want.Cmp(cur) < 0 {
			n.Add(n, big.NewInt(1))
		}
		want.SetInt(n)
		step.To = n.String()
	}
	if curOK && wantOK {
		step.Increase = want.Cmp(cur) > 0
	}
	if engine.SameValue(step.From, step.To) {
		return Step{}, fmt.Errorf("no change: %s is not a whole step of the server's unit away from the current value",
			r.Recommended)
	}
	return step, nil
}

// checkStep rejects a step whose values may not be used, or that the server
// would not take.
func checkStep(in Input, s Step, restart bool) error {
	engineName := in.Guard.Catalog.Engine
	// Values of a fragment only need to be safe to write down.
	if restart {
		engineName = "postgres"
	}
	if err := engine.CheckName(s.Knob); err != nil {
		return err
	}
	if err := engine.CheckValue(engineName, s.To); err != nil {
		return err
	}
	if err := engine.CheckValue(engineName, s.From); err != nil {
		return fmt.Errorf("the current value could not be restored: %w", err)
	}
	setting := in.Settings[s.Knob]
	to, ok := new(big.Rat).SetString(s.To)
	if !ok {
		return nil
	}
	if low, ok := new(big.Rat).SetString(setting.Min); ok && to.Cmp(low) < 0 {
		return fmt.Errorf("%s is below the server's minimum %s", s.To, setting.Min)
	}
	if high, ok := new(big.Rat).SetString(setting.Max); ok && to.Cmp(high) > 0 {
		return fmt.Errorf("%s is above the server's maximum %s", s.To, setting.Max)
	}
	return nil
}

// checkIOPair refuses a change of innodb_io_capacity or innodb_io_capacity_max
// that would leave the first above the second: the server would then change
// the other one without saying so.
func (p *Plan) checkIOPair(settings map[string]engine.Setting) {
	effective := func(knob string) *big.Rat {
		value := settings[knob].Value
		if i := p.index(knob); i >= 0 {
			value = p.Apply[i].To
		}
		v, ok := new(big.Rat).SetString(value)
		if !ok {
			return nil
		}
		return v
	}
	for _, knob := range []string{ioCapacity, ioCapacityMax} {
		i := p.index(knob)
		if i < 0 {
			continue
		}
		low, high := effective(ioCapacity), effective(ioCapacityMax)
		if low != nil && high != nil && low.Cmp(high) <= 0 {
			continue
		}
		other := ioCapacityMax
		if knob == ioCapacityMax {
			other = ioCapacity
		}
		p.Refused = append(p.Refused, Refusal{knob, fmt.Sprintf("%s would conflict with %s as it will be in effect, "+
			"and the server would silently change one of them", p.Apply[i].To, other)})
		p.Apply = slices.Delete(p.Apply, i, i+1)
	}
}

func (p *Plan) index(knob string) int {
	return slices.IndexFunc(p.Apply, func(s Step) bool { return s.Knob == knob })
}

// order puts decreases before increases, so that memory is freed first.
func (p *Plan) order() {
	slices.SortStableFunc(p.Apply, func(a, b Step) int {
		rank := func(s Step) int {
			if s.Increase {
				return 1
			}
			return 0
		}
		return cmp.Or(cmp.Compare(rank(a), rank(b)), cmp.Compare(a.Knob, b.Knob))
	})
	// Raising the two IO capacities, the maximum has to make room first.
	capacity, maximum := p.index(ioCapacity), p.index(ioCapacityMax)
	if capacity >= 0 && maximum > capacity && p.Apply[capacity].Increase {
		m := p.Apply[maximum]
		p.Apply = slices.Insert(slices.Delete(p.Apply, maximum, maximum+1), capacity, m)
	}
}
