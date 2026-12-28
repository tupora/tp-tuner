// SPDX-License-Identifier: FSL-1.1-ALv2

package postgres

import (
	"cmp"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/tupora/tp-tuner/internal/knobs"
	"github.com/tupora/tp-tuner/internal/recommend"
	"github.com/tupora/tp-tuner/internal/rules"
)

const mib = 1 << 20

type rule struct {
	id   string
	eval func(rules.Input) []recommend.Recommendation
}

func (r rule) ID() string     { return r.id }
func (r rule) Engine() string { return Name }

func (r rule) Applies(version string) bool { return knobs.Major(version) >= minMajor }

func (r rule) Evaluate(in rules.Input) []recommend.Recommendation { return r.eval(in) }

func register(group []rule) {
	for _, r := range group {
		rules.Register(r)
	}
}

// proposal is what a rule wants for one knob, in the catalog's unit.
type proposal struct {
	knob       string
	current    float64
	want       float64
	reason     string
	confidence recommend.Confidence
	evidence   []recommend.Evidence
	notes      []string
}

// build turns a proposal into a recommendation using the catalog. It returns
// nothing when the knob is unknown, the value would not change, or the catalog
// bounds would move it the other way from what the rule wanted. The bounds
// limit how far a change goes, but never take it past the rule's own target.
func build(in rules.Input, p proposal) []recommend.Recommendation {
	k, ok := in.Catalog.Get(p.knob, in.Version)
	if !ok {
		return nil
	}
	want := k.Clamp(p.want)
	// The current value can be out of bounds too: a decrease from above the
	// maximum must stop at the target, not go on down to the maximum.
	if cmp.Compare(want, p.want) == cmp.Compare(p.want, p.current) {
		want = p.want
	}
	if want == p.current || cmp.Compare(want, p.current) != cmp.Compare(p.want, p.current) {
		return nil
	}
	restart := k.Reload == knobs.ReloadRestart
	if ctx := in.Config.Settings[p.knob].Context; ctx != "" {
		restart = ctx == "postmaster"
	}
	return []recommend.Recommendation{{
		Knob:            p.knob,
		Current:         recommend.FormatNumber(p.current),
		Recommended:     recommend.FormatNumber(want),
		Unit:            k.Unit,
		Reason:          p.reason,
		Evidence:        p.evidence,
		Confidence:      p.confidence,
		Risk:            k.Risk,
		RequiresRestart: restart,
		ApplyMethod:     k.ApplyMethod,
		Notes:           p.notes,
	}}
}

// setting reads a numeric setting in the server's unit.
func setting(in rules.Input, name string) (float64, bool) {
	s, ok := in.Config.Settings[name]
	if !ok {
		return 0, false
	}
	v, err := strconv.ParseFloat(s.Value, 64)
	return v, err == nil
}

// settingIn reads a memory setting converted to unit, for example "MB".
func settingIn(in rules.Input, name, unit string) (float64, bool) {
	v, ok := setting(in, name)
	from, okFrom := recommend.UnitBytes(in.Config.Settings[name].Unit)
	to, okTo := recommend.UnitBytes(unit)
	if !ok || !okFrom || !okTo {
		return 0, false
	}
	return v * float64(from) / float64(to), true
}

func metric(in rules.Input, name string) (float64, bool) {
	v, ok := in.Snapshot.Metrics[name]
	return v, ok
}

// differs reports whether want is more than 10% away from current.
func differs(current, want float64) bool {
	return math.Abs(want-current) > 0.1*math.Abs(current)
}

// statsWindow describes the period the cumulative counters of source cover.
func statsWindow(in rules.Input, source string) string {
	if age, ok := in.Snapshot.Windows[source]; ok {
		// Statistics survive a clean restart, so server start says nothing.
		if age <= 0 {
			return "since an unknown start"
		}
		return "since statistics reset " + age.Round(time.Second).String() + " ago"
	}
	if w := in.Snapshot.Window; w > 0 && w < in.Snapshot.Uptime {
		return "since statistics reset " + w.Round(time.Second).String() + " ago"
	}
	if in.Snapshot.Uptime <= 0 {
		return "since statistics reset"
	}
	return "since server start " + in.Snapshot.Uptime.Round(time.Second).String() + " ago"
}

// counter is evidence from the metric "<view>.<column>".
func counter(in rules.Input, name string, value float64) recommend.Evidence {
	source, _, _ := strings.Cut(name, ".")
	return counterFrom(in, source, name, value)
}

func counterFrom(in rules.Input, source, name string, value float64) recommend.Evidence {
	return recommend.Evidence{Metric: name, Value: recommend.FormatNumber(value), Window: statsWindow(in, source), Source: source}
}

func hostFact(name, value string) recommend.Evidence {
	return recommend.Evidence{Metric: name, Value: value, Window: "current"}
}

func ramFact(in rules.Input) recommend.Evidence {
	return hostFact("host.ram_mb", strconv.FormatInt(in.HostInfo.RAMBytes/mib, 10))
}

func cpuFact(in rules.Input) recommend.Evidence {
	return hostFact("host.cpus", strconv.Itoa(in.HostInfo.CPUs))
}

// profile resolves "auto" from the number of rows read per transaction.
func profile(in rules.Input) string {
	if in.Profile != "" && in.Profile != rules.ProfileAuto {
		return in.Profile
	}
	perTx, ok := rowsPerTransaction(in)
	switch {
	case !ok:
		return rules.ProfileMixed
	case perTx > 10_000:
		return rules.ProfileOLAP
	case perTx < 1_000:
		return rules.ProfileOLTP
	}
	return rules.ProfileMixed
}

func rowsPerTransaction(in rules.Input) (float64, bool) {
	commits, _ := metric(in, "pg_stat_database.xact_commit")
	returned, ok := metric(in, "pg_stat_database.tup_returned")
	if !ok || commits <= 0 {
		return 0, false
	}
	return returned / commits, true
}

// profileEvidence is the counter evidence behind an "auto" profile. It is empty
// when the profile was given or no counters decided it.
func profileEvidence(in rules.Input) []recommend.Evidence {
	perTx, ok := rowsPerTransaction(in)
	if !ok || (in.Profile != "" && in.Profile != rules.ProfileAuto) {
		return nil
	}
	return []recommend.Evidence{
		counterFrom(in, "pg_stat_database", "rows_returned_per_transaction", math.Round(perTx)),
	}
}
