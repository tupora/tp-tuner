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

// ErrNeedTwoSamples is returned when there are too few samples for a delta.
var ErrNeedTwoSamples = errors.New("at least two samples are needed")

// Sample is the metrics of one server at one point in time.
type Sample struct {
	At      time.Time
	Uptime  time.Duration // zero means unknown
	Metrics map[string]float64
	Server  engine.Identity // zero when the source cannot tell
}

// FilterServer keeps the samples of the connected server. It also says why the
// others were left out, and how many of them there are.
func FilterServer(s Series, connected engine.Identity) (kept Series, excluded int, reasons []string) {
	kept = Series{Kinds: s.Kinds}
	seen := map[string]bool{}
	for _, sample := range s.Samples {
		if why := sample.Server.Mismatch(connected); why != "" {
			excluded++
			seen[why] = true
			continue
		}
		kept.Samples = append(kept.Samples, sample)
	}
	return kept, excluded, slices.Sorted(maps.Keys(seen))
}

// Series is a set of samples of one server.
type Series struct {
	Kinds   map[string]engine.MetricKind
	Samples []Sample // ascending by At
}

// Source reads the samples of one server between two points in time.
type Source interface {
	Series(ctx context.Context, from, to time.Time) (Series, error)
}

// Interval is the change between two consecutive samples. Delta and Rate are
// empty when the interval was dropped because of a restart or a reset.
type Interval struct {
	From, To time.Time
	Delta    map[string]float64
	Rate     map[string]float64 // per second
	Restart  bool
	Reset    bool
	Gap      bool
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
	Gaps     int
	Warnings []string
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
		Totals: map[string]float64{}, Rates: map[string]float64{},
	}

	undeclared := map[string]bool{}
	for _, sample := range s.Samples {
		for name, value := range sample.Metrics {
			switch s.Kinds[name] {
			case engine.MetricGauge:
				a.Totals[name] = value
			case engine.MetricCounter:
			default:
				undeclared[name] = true
			}
		}
	}

	median := medianInterval(s.Samples)
	seconds := map[string]float64{}
	for i := 1; i < n; i++ {
		prev, cur := s.Samples[i-1], s.Samples[i]
		length := cur.At.Sub(prev.At)
		iv := Interval{From: prev.At, To: cur.At, Gap: length > gapFactor*median}
		if iv.Gap {
			a.Gaps++
		}
		iv.Restart = restarted(prev, cur)
		iv.Reset = !iv.Restart && wentDown(s.Kinds, prev, cur)

		// An interval with a restart or a reset is dropped entirely.
		// PostgreSQL keeps cumulative statistics across a clean restart while
		// other engines zero them, and collectors sum over databases, so
		// neither cur nor cur-prev is trustworthy. Dropping is the only choice
		// that can never produce a negative or inflated rate.
		switch {
		case iv.Restart:
			a.Restarts++
		case iv.Reset:
			a.Resets++
		default:
			a.Covered += length
			iv.Delta, iv.Rate = map[string]float64{}, map[string]float64{}
			for name, value := range cur.Metrics {
				before, ok := prev.Metrics[name]
				if !ok || s.Kinds[name] != engine.MetricCounter || length <= 0 {
					continue
				}
				iv.Delta[name] = value - before
				iv.Rate[name] = (value - before) / length.Seconds()
				a.Totals[name] += value - before
				seconds[name] += length.Seconds()
			}
		}
		a.Intervals = append(a.Intervals, iv)
	}
	for name, covered := range seconds {
		a.Rates[name] = a.Totals[name] / covered
	}

	if skipped := a.Restarts + a.Resets; skipped > 0 {
		a.Warnings = append(a.Warnings, fmt.Sprintf(
			"skipped %d of %d intervals: %d with a server restart, %d with a statistics reset",
			skipped, n-1, a.Restarts, a.Resets))
	}
	if a.Gaps > 0 {
		a.Warnings = append(a.Warnings, fmt.Sprintf(
			"%d interval(s) are gaps longer than %d times the usual sampling interval", a.Gaps, gapFactor))
	}
	if n := len(undeclared); n > 0 {
		names := slices.Sorted(maps.Keys(undeclared))
		if n > maxNamed {
			names = append(names[:maxNamed], fmt.Sprintf("and %d more", n-maxNamed))
		}
		a.Warnings = append(a.Warnings, fmt.Sprintf("ignored %d metric(s) of unknown kind: %s",
			n, strings.Join(names, ", ")))
	}
	return a, nil
}

// View returns the analysis as a snapshot the rules can read.
func (a Analysis) View() engine.Snapshot {
	return engine.Snapshot{
		Metrics:     maps.Clone(a.Totals),
		Warnings:    slices.Clone(a.Warnings),
		CollectedAt: a.End,
		Uptime:      a.Uptime,
		Window:      a.Covered,
		Covered:     a.Covered,
	}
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

// restarted reports whether the two samples saw different server processes.
// Without both instances it compares the server start times they imply.
func restarted(prev, cur Sample) bool {
	if prev.Server.Instance != "" && cur.Server.Instance != "" {
		return prev.Server.Instance != cur.Server.Instance
	}
	if prev.Uptime <= 0 || cur.Uptime <= 0 {
		return false
	}
	moved := cur.At.Add(-cur.Uptime).Sub(prev.At.Add(-prev.Uptime))
	return moved.Abs() > restartTolerance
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
