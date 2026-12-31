// SPDX-License-Identifier: FSL-1.1-ALv2

package mysql

import (
	"math"
	"strconv"
	"time"

	"github.com/tupora/tp-tuner/internal/engine"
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

// peakWindow is how long the values FLUSH STATUS resets have been accumulating
// under the present workload: peakAge, or less when the samples show that the
// server took over from another, or took back what it had handed over. What it
// saw as a replica says little about what a primary needs.
func peakWindow(s engine.Snapshot) time.Duration {
	age := peakAge(s)
	since := later(s.Handover, s.PrimarySince)
	if since.IsZero() {
		return age
	}
	// Zero would mean that the start is unknown.
	return min(age, max(s.CollectedAt.Sub(since), time.Second))
}

// flushSource keys the age of the counters that FLUSH STATUS resets, in the
// snapshot's Windows and in their evidence.
const flushSource = "Max_used_connections"

// peakAge is how long the values FLUSH STATUS resets have been accumulating:
// the server uptime, or less after a flush. A history carries no Windows, so
// the status variable tells.
func peakAge(s engine.Snapshot) time.Duration {
	if w := s.Windows[flushSource]; w > 0 && w < s.Uptime {
		return w
	}
	// Zero seconds means within this second; the age stays above zero, which
	// would mean that the start is unknown.
	if v, ok := s.Metrics["status.Uptime_since_flush_status"]; ok && seconds(v) < s.Uptime-time.Second {
		return max(seconds(v), time.Second)
	}
	return s.Uptime
}

// startTolerance and maxStartTolerance bound how far the server start computed
// from two readings of the uptime may differ without counting as a restart.
const (
	startTolerance    = 5 * time.Second
	maxStartTolerance = time.Minute
)

// liveRead is what CurrentConfig read of the uptime, for data that ends before
// it: From is set by history sources only.
func liveRead(in rules.Input) (uptime time.Duration, at time.Time, ok bool) {
	live := in.Config.Settings[liveUptime]
	n, err := strconv.ParseFloat(live.Value, 64)
	at, errAt := time.Parse(time.RFC3339Nano, live.Context)
	ok = err == nil && errAt == nil && !in.Snapshot.From.IsZero() && in.Snapshot.Uptime > 0
	return seconds(n), at, ok
}

// restartedSince reports whether the server has restarted since the last
// sample of a history. The two starts compared may be dated by different
// clocks, as with Prometheus, while a restart moves the start by at least the
// uptime at that sample. So the tolerance grows with that uptime.
func restartedSince(in rules.Input) bool {
	uptime, at, ok := liveRead(in)
	s := in.Snapshot
	tolerance := min(max(s.Uptime/2, startTolerance), maxStartTolerance)
	return ok && at.Add(-uptime).Sub(s.CollectedAt.Add(-s.Uptime)) > tolerance
}

// flushedWindow describes the period of a value that FLUSH STATUS resets. A
// history read it at its last sample, so its age there is brought up to now,
// unless the server has started again since.
func flushedWindow(in rules.Input) string {
	s := in.Snapshot
	age := peakAge(s)
	flushed := age < s.Uptime
	uptime, at, ok := liveRead(in)
	switch {
	case !ok && flushed:
		return "since statistics reset " + age.Round(time.Second).String() + " ago"
	case !ok:
		return s.SinceStartLabel()
	}
	last := "the last sample at " + s.CollectedAt.UTC().Format("2006-01-02 15:04 MST")
	start := "since server start "
	if flushed {
		start, uptime = "since statistics reset ", age+at.Sub(s.CollectedAt)
	}
	if restartedSince(in) {
		if !flushed {
			start = "since an earlier server start, "
		}
		return start + age.Round(time.Second).String() + " before " + last
	}
	return start + uptime.Round(time.Second).String() + " ago, as of " + last
}

// statsWindow describes the period the named value covers. A level, and a sum
// over a table that may have been truncated, claims none.
func statsWindow(in rules.Input, name string) string {
	switch {
	case flushed[name]:
		return flushedWindow(in)
	case metricKinds[name] == engine.MetricGauge:
		return "current"
	}
	return in.Snapshot.WindowLabel()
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

// fact is evidence about how things are now.
func fact(name, value string) recommend.Evidence {
	return recommend.Evidence{Metric: name, Value: value, Window: "current"}
}

func ramFact(in rules.Input) recommend.Evidence {
	return fact("host.ram_mb", strconv.FormatInt(in.HostInfo.RAMBytes/mib, 10))
}
