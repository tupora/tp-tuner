// SPDX-License-Identifier: FSL-1.1-ALv2

package mysql

import (
	"math"
	"strconv"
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
// nothing when the knob is unknown, the value would not change, or the
// catalog's bounds would turn an increase into a decrease or the reverse.
func build(in rules.Input, p proposal) []recommend.Recommendation {
	k, ok := in.Catalog.Get(p.knob, in.Version)
	if !ok {
		return nil
	}
	want := k.Clamp(p.want)
	if want == p.current || (want > p.current) != (p.want > p.current) {
		return nil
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
		RequiresRestart: k.Reload == knobs.ReloadRestart,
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

// flushed are the status variables the rules read that FLUSH STATUS resets.
// The other counters keep counting from server start, as seen on 8.0 and 8.4.
var flushed = map[string]bool{"status.Max_used_connections": true}

// flushSource keys the age of the counters that FLUSH STATUS resets, in the
// snapshot's Windows and in their evidence.
const flushSource = "Max_used_connections"

// statsWindow describes the period the named counter covers.
func statsWindow(in rules.Input, name string) string {
	if w := in.Snapshot.Windows[flushSource]; flushed[name] && w > 0 && w < in.Snapshot.Uptime {
		return "since statistics reset " + w.Round(time.Second).String() + " ago"
	}
	if in.Snapshot.Uptime <= 0 {
		return "since statistics reset"
	}
	return "since server start " + in.Snapshot.Uptime.Round(time.Second).String() + " ago"
}

func counter(in rules.Input, name string, value float64) recommend.Evidence {
	e := recommend.Evidence{Metric: name, Value: recommend.FormatNumber(value), Window: statsWindow(in, name)}
	if flushed[name] {
		e.Source = flushSource
	}
	return e
}

// counters returns evidence for each of the named metrics that was read.
func counters(in rules.Input, names ...string) []recommend.Evidence {
	var out []recommend.Evidence
	for _, name := range names {
		if v, ok := metric(in, name); ok {
			out = append(out, counter(in, name, v))
		}
	}
	return out
}

func hostFact(name, value string) recommend.Evidence {
	return recommend.Evidence{Metric: name, Value: value, Window: "current"}
}

func ramFact(in rules.Input) recommend.Evidence {
	return hostFact("host.ram_mb", strconv.FormatInt(in.HostInfo.RAMBytes/mib, 10))
}
