// SPDX-License-Identifier: FSL-1.1-ALv2

// Package history turns a series of metric samples into the deltas the tuning
// rules read. Every history source produces a Series and Analyze does the rest.
package history

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/tupora/tp-tuner/internal/engine"
)

// restartTolerance is how far the server start time computed from two samples
// may differ without counting as a restart.
const restartTolerance = 5 * time.Second

// gapFactor is how many median intervals make an interval a gap.
const gapFactor = 3

// maxNamed is how many metric names a warning lists.
const maxNamed = 5

// minShare is the share of the best covered counter's time that another counter
// must be seen for to stay in the view.
const minShare = 0.9

// ErrNeedTwoSamples is returned when there are too few samples for a delta.
var ErrNeedTwoSamples = errors.New("at least two samples are needed")

// Sample is the metrics of one server at one point in time.
type Sample struct {
	At      time.Time
	Uptime  time.Duration // zero means unknown
	Metrics map[string]float64
	Server  engine.Identity // zero when the source cannot tell
	// AfterRoleChange is set by FilterServer: the server had another role at
	// some time since the sample before this one.
	AfterRoleChange bool
}

// FilterServer keeps the samples of the connected server, and those its
// predecessors took as the primary at the same address: a failover then keeps
// the history of both sides. It also says why the others were left out, and how
// many of them there are in the requested range.
//
// A predecessor is only a server whose data the connected one holds, which a
// copy of a running server does too. So its samples must look like a handover:
// one unbroken run, and only then the first samples of the connected server.
//
// The samples left out still tell since when the connected server has been the
// primary, which is kept as PrimarySince.
func FilterServer(s Series, connected engine.Identity, predecessors []string) (kept Series, excluded int, reasons []string) {
	kept = Series{Kinds: s.Kinds, PrimarySince: primarySince(s, connected)}
	seen := map[string]bool{}
	handedOver := handovers(s.Samples, connected, predecessors)
	mismatch := func(server engine.Identity) string {
		if handedOver[server] {
			return ""
		}
		return server.Mismatch(connected)
	}
	// What is before the range and what is in it are one sequence, so that a
	// change of role between the two counts as well.
	var roles roleMarker
	for _, sample := range s.Before {
		if mismatch(sample.Server) != "" {
			roles.drop(sample)
			continue
		}
		kept.Before = append(kept.Before, roles.keep(sample))
	}
	for _, sample := range s.Samples {
		if why := mismatch(sample.Server); why != "" {
			excluded++
			seen[why] = true
			roles.drop(sample)
			continue
		}
		kept.Samples = append(kept.Samples, roles.keep(sample))
	}
	return kept, excluded, slices.Sorted(maps.Keys(seen))
}

// roleMarker marks the samples that a change of role separates from the one
// kept before.
type roleMarker struct {
	last    Sample // the last one kept
	changed bool
}

func (m *roleMarker) drop(s Sample) {
	m.changed = m.changed || otherRole(m.last, s)
}

func (m *roleMarker) keep(s Sample) Sample {
	s.AfterRoleChange = m.changed
	m.last, m.changed = s, false
	return s
}

// otherRole reports whether dropped shows the server of kept in another role,
// without a restart in between. Another server behind the same address has
// another ID or, as a PostgreSQL replica that shares it, another process.
func otherRole(kept, dropped Sample) bool {
	a, b := kept.Server, dropped.Server
	same := a.ID == b.ID && (a.ID != "" || a.Endpoint == b.Endpoint)
	return same && a.Role != b.Role && !restarted(kept, dropped)
}

// handovers returns the predecessors that handed the address over to the
// connected server, as far as the samples show.
func handovers(samples []Sample, connected engine.Identity, predecessors []string) map[engine.Identity]bool {
	out := map[engine.Identity]bool{}
	// Replicas behind one address have predecessors too, but there the samples
	// would be of whichever server answered.
	if connected.Role != engine.RolePrimary {
		return out
	}
	runs := map[engine.Identity]int{}
	var last engine.Identity
	for _, sample := range samples {
		server := sample.Server
		own := server.Mismatch(connected) == ""
		// Any other primary at the address breaks a run, predecessor or not.
		if !own && (server.Role != connected.Role || server.Endpoint != connected.Endpoint) {
			continue
		}
		if server != last {
			runs[server]++
			last = server
		}
		// Only what came before the first of its own samples was handed over. A
		// server that was there earlier has a history of its own to go on with.
		if own && len(out) == 0 {
			for earlier := range runs {
				out[earlier] = true
			}
		}
	}
	maps.DeleteFunc(out, func(server engine.Identity, _ bool) bool {
		return runs[server] > 1 ||
			!slices.ContainsFunc(predecessors, func(id string) bool { return strings.EqualFold(id, server.ID) })
	})
	return out
}

// primarySince returns the first sample of the last unbroken run of the
// connected server as the primary at its address, or zero when no other primary
// was seen there before that run, or the run began before the requested range.
func primarySince(s Series, connected engine.Identity) time.Time {
	var since time.Time
	if connected.Role != engine.RolePrimary {
		return since
	}
	other := false // whether the last primary seen was another server
	see := func(sample Sample, inRange bool) {
		server := sample.Server
		if server.Role != connected.Role || server.Endpoint != connected.Endpoint {
			return
		}
		own := server.Mismatch(connected) == ""
		if own && other && inRange {
			since = sample.At
		}
		// A sample without an ID may be of either server.
		other = !own && (other || server.ID != "" && connected.ID != "")
	}
	// Before has only the newest sample of each server, so it tells which one
	// was the last but not since when.
	for _, sample := range s.Before {
		see(sample, false)
	}
	for _, sample := range s.Samples {
		see(sample, true)
	}
	return since
}

// Series is a set of samples of one server.
type Series struct {
	Kinds   map[string]engine.MetricKind
	Samples []Sample // ascending by At
	// Before holds samples taken before the requested range, ascending by At.
	// LeadIn may use the newest one.
	Before []Sample
	// PrimarySince is set by FilterServer: the first sample since the connected
	// server last took the address over from another primary, whether or not
	// that one's samples were kept. Zero when none was seen.
	PrimarySince time.Time
}

// LeadIn adds the newest sample taken before from when it is no further from
// it than one usual sampling interval. A range would otherwise lose up to an
// interval of continuous data at its start.
func (s Series) LeadIn(from time.Time) Series {
	if n := len(s.Before); n > 0 && len(s.Samples) > 1 && from.Sub(s.Before[n-1].At) <= medianInterval(s.Samples) {
		s.Samples = append([]Sample{s.Before[n-1]}, s.Samples...)
	}
	s.Before = nil
	return s
}

// Source reads the samples of one server between two points in time.
type Source interface {
	Series(ctx context.Context, from, to time.Time) (Series, error)
}

// Interval is the change between two consecutive samples. Delta and Rate are
// empty when the interval was dropped because of a restart, a change of role or
// a reset.
type Interval struct {
	From, To   time.Time
	Delta      map[string]float64
	Rate       map[string]float64 // per second
	Restart    bool
	RoleChange bool
	Reset      bool
	Gap        bool
}

// Analysis is the result of Analyze.
type Analysis struct {
	Start, End time.Time
	Covered    time.Duration // total length of the intervals that were kept
	Uptime     time.Duration // of the last sample
	Intervals  []Interval
	// Totals holds the sum of the kept deltas of each counter and the last
	// value of each gauge.
	Totals   map[string]float64
	Rates    map[string]float64 // per second, counters only
	Restarts int
	Resets   int
	// RoleChanges counts the intervals dropped for a change of role.
	RoleChanges int
	Gaps        int
	Warnings    []string
	// Coverage is the total length of the kept intervals each counter has a
	// delta in.
	Coverage map[string]time.Duration
	// Partial names the counters View leaves out.
	Partial []string
	Levels  map[string]engine.Level // of each gauge
	// Handover is the first of the unbroken run of the last server's samples,
	// zero when all of them are of one server.
	Handover     time.Time
	PrimarySince time.Time // as in Series
	// MinCovered is the shortest coverage among the other counters, or Covered
	// when there is no counter.
	MinCovered time.Duration
	Sampling   time.Duration // the usual (median) interval, zero with only one
}

// Analyze computes the deltas of a series.
func Analyze(s Series) (Analysis, error) {
	n := len(s.Samples)
	if n < 2 {
		return Analysis{}, fmt.Errorf("no delta is possible from %d sample(s): %w", n, ErrNeedTwoSamples)
	}
	first, last := s.Samples[0], s.Samples[n-1]
	a := Analysis{
		Start: first.At, End: last.At, Uptime: last.Uptime,
		Totals: map[string]float64{}, Rates: map[string]float64{}, Coverage: map[string]time.Duration{},
		Levels: map[string]engine.Level{}, PrimarySince: s.PrimarySince,
	}

	undeclared, counters := map[string]bool{}, map[string]bool{}
	var other time.Time // the last sample of another server than this one
	for i, sample := range s.Samples {
		if i > 0 && anotherServer(s.Samples[i-1], sample) {
			other, a.Handover = s.Samples[i-1].At, sample.At
		}
		for name, value := range sample.Metrics {
			switch s.Kinds[name] {
			case engine.MetricGauge:
				level, ok := a.Levels[name]
				highest := value
				if ok {
					highest = max(level.Max, value)
				}
				switch {
				case !ok:
					// Another server's value is unknown, which is not the same.
					level = engine.Level{Since: sample.At, Other: other}
				case a.Totals[name] != value:
					level = engine.Level{Since: sample.At, Other: level.Last}
				}
				level.Last, level.Max = sample.At, highest
				a.Totals[name], a.Levels[name] = value, level
			case engine.MetricCounter:
				counters[name] = true
			default:
				undeclared[name] = true
			}
		}
	}

	median := medianInterval(s.Samples)
	// A single interval does not say what the usual one is.
	if n > 2 {
		a.Sampling = median
	}
	spans := map[string]time.Duration{} // what each counter's rate divides by
	skewed := 0
	for i := 1; i < n; i++ {
		prev, cur := s.Samples[i-1], s.Samples[i]
		length := cur.At.Sub(prev.At)
		iv := Interval{From: prev.At, To: cur.At, Gap: length > gapFactor*median}
		if iv.Gap {
			a.Gaps++
		}
		iv.Restart = restarted(prev, cur)
		iv.RoleChange = !iv.Restart && cur.AfterRoleChange
		iv.Reset = !iv.Restart && !iv.RoleChange && wentDown(s.Kinds, prev, cur)

		// An interval with a restart or a reset is dropped entirely.
		// PostgreSQL keeps cumulative statistics across a clean restart while
		// other engines zero them, and collectors sum over databases, so
		// neither cur nor cur-prev is trustworthy. Dropping is the only choice
		// that can never produce a negative or inflated rate. One across a
		// change of role holds the work done in the other role.
		switch {
		case iv.Restart:
			a.Restarts++
		case iv.RoleChange:
			a.RoleChanges++
		case iv.Reset:
			a.Resets++
		default:
			short, long := measure(prev, cur)
			if long-short > restartTolerance+long/1000 {
				skewed++
			}
			short = max(short, 0)
			a.Covered += short
			iv.Delta, iv.Rate = map[string]float64{}, map[string]float64{}
			for name, value := range cur.Metrics {
				before, ok := prev.Metrics[name]
				if !ok || s.Kinds[name] != engine.MetricCounter || long <= 0 {
					continue
				}
				iv.Delta[name] = value - before
				iv.Rate[name] = (value - before) / long.Seconds()
				a.Totals[name] += value - before
				a.Coverage[name] += short
				spans[name] += long
			}
		}
		a.Intervals = append(a.Intervals, iv)
	}
	for name, span := range spans {
		a.Rates[name] = a.Totals[name] / span.Seconds()
	}
	a.rises(s.Samples)

	if skipped := a.Restarts + a.Resets + a.RoleChanges; skipped > 0 {
		warning := fmt.Sprintf(
			"skipped %d of %d intervals: %d with a server restart, %d with a statistics reset",
			skipped, n-1, a.Restarts, a.Resets)
		if a.RoleChanges > 0 {
			warning += fmt.Sprintf(", %d with a role change", a.RoleChanges)
		}
		a.Warnings = append(a.Warnings, warning)
	}
	if a.Gaps > 0 {
		a.Warnings = append(a.Warnings, fmt.Sprintf(
			"%d interval(s) are gaps longer than %d times the usual sampling interval", a.Gaps, gapFactor))
	}
	if skewed > 0 {
		a.Warnings = append(a.Warnings, fmt.Sprintf(
			"the clock and the server uptime disagree in %d interval(s): the shorter length was used", skewed))
	}
	a.partial(slices.Sorted(maps.Keys(counters)))
	if n := len(undeclared); n > 0 {
		a.Warnings = append(a.Warnings, fmt.Sprintf("ignored %d metric(s) of unknown kind: %s",
			n, capped(slices.Sorted(maps.Keys(undeclared)))))
	}
	return a, nil
}

// rises sets First and Rise of each gauge's level. A dropped interval ends a
// run: what a gauge rose by across it is not in the counters.
func (a *Analysis) rises(samples []Sample) {
	high := map[string]float64{} // of each gauge in the current run
	for i, sample := range samples {
		if i > 0 && a.Intervals[i-1].dropped() {
			clear(high)
		}
		for name, value := range sample.Metrics {
			level, ok := a.Levels[name]
			if !ok {
				continue
			}
			if level.First.IsZero() {
				level.First = sample.At
			}
			if before, ok := high[name]; ok {
				level.Rise += max(0, value-before)
				high[name] = max(before, value)
			} else {
				high[name] = value
			}
			a.Levels[name] = level
		}
	}
}

// dropped reports whether the interval is left out of the sums.
func (iv Interval) dropped() bool { return iv.Restart || iv.Reset || iv.RoleChange }

// View returns the analysis as a snapshot the rules can read. It leaves out
// the partial counters and claims no more than every other one covers.
func (a Analysis) View() engine.Snapshot {
	var kept []engine.Span
	for _, iv := range a.Intervals {
		if !iv.dropped() {
			kept = append(kept, engine.Span{From: iv.From, To: iv.To})
		}
	}
	metrics := maps.Clone(a.Totals)
	for _, name := range a.Partial {
		delete(metrics, name)
	}
	return engine.Snapshot{
		Metrics:      metrics,
		Warnings:     slices.Clone(a.Warnings),
		CollectedAt:  a.End,
		From:         a.Start,
		Uptime:       a.Uptime,
		Window:       a.MinCovered,
		Covered:      a.MinCovered,
		Sampling:     a.Sampling,
		Levels:       maps.Clone(a.Levels),
		Kept:         kept,
		Handover:     a.Handover,
		PrimarySince: a.PrimarySince,
	}
}

// partial finds the counters seen for too little of the time the best covered
// one was, and the span that all the others cover at least. It warns about the
// former: their deltas would pass for what happened in the whole span.
func (a *Analysis) partial(counters []string) {
	var best time.Duration
	for _, name := range counters {
		best = max(best, a.Coverage[name])
	}
	a.MinCovered = a.Covered
	if len(counters) > 0 {
		a.MinCovered = best
	}
	var named []string
	for _, name := range counters {
		covered := a.Coverage[name]
		if float64(covered) >= minShare*float64(best) {
			a.MinCovered = min(a.MinCovered, covered)
			continue
		}
		a.Partial = append(a.Partial, name)
		named = append(named, fmt.Sprintf("%s (%s)", name, covered.Round(time.Second)))
	}
	if n := len(a.Partial); n > 0 {
		a.Warnings = append(a.Warnings, fmt.Sprintf("left out %d counter(s) seen for less than %.0f%% of the %s "+
			"that the best covered one spans: %s", n, minShare*100, best.Round(time.Second), capped(named)))
	}
}

// capped joins the names, listing no more than maxNamed of them.
func capped(names []string) string {
	if n := len(names); n > maxNamed {
		names = append(names[:maxNamed:maxNamed], fmt.Sprintf("and %d more", n-maxNamed))
	}
	return strings.Join(names, ", ")
}

func medianInterval(samples []Sample) time.Duration {
	lengths := make([]time.Duration, 0, len(samples)-1)
	for i := 1; i < len(samples); i++ {
		lengths = append(lengths, samples[i].At.Sub(samples[i-1].At))
	}
	slices.Sort(lengths)
	mid := len(lengths) / 2
	if len(lengths)%2 == 1 {
		return lengths[mid]
	}
	return (lengths[mid-1] + lengths[mid]) / 2
}

// measure returns the shorter and the longer length of the interval between two
// samples. The clock of the collecting machine can be stepped and the uptime of
// one server process cannot, so where both tell the length, coverage takes the
// shorter and rates the longer: neither is then inflated.
func measure(prev, cur Sample) (short, long time.Duration) {
	length := cur.At.Sub(prev.At)
	if prev.Server.Instance == "" || prev.Server.Instance != cur.Server.Instance || prev.Uptime <= 0 || cur.Uptime <= 0 {
		return length, length
	}
	up := cur.Uptime - prev.Uptime
	return min(length, up), max(length, up)
}

// restarted reports whether the two samples saw different server processes.
// Without both instances it compares the server IDs, and then the server start
// times they imply: two servers may have been started together.
func restarted(prev, cur Sample) bool {
	if prev.Server.Instance != "" && cur.Server.Instance != "" {
		return prev.Server.Instance != cur.Server.Instance
	}
	if anotherServer(prev, cur) {
		return true
	}
	if prev.Uptime <= 0 || cur.Uptime <= 0 {
		return false
	}
	moved := cur.At.Add(-cur.Uptime).Sub(prev.At.Add(-prev.Uptime))
	return moved.Abs() > restartTolerance
}

// anotherServer reports whether the two samples are of servers with different
// IDs.
func anotherServer(prev, cur Sample) bool {
	return prev.Server.ID != "" && cur.Server.ID != "" && prev.Server.ID != cur.Server.ID
}

// wentDown reports whether any counter is lower than in the previous sample.
func wentDown(kinds map[string]engine.MetricKind, prev, cur Sample) bool {
	for name, value := range cur.Metrics {
		if before, ok := prev.Metrics[name]; ok && kinds[name] == engine.MetricCounter && value < before {
			return true
		}
	}
	return false
}
