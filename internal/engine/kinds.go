// SPDX-License-Identifier: FSL-1.1-ALv2

package engine

import (
	"maps"
	"time"
)

// MetricKind says how the values of a metric behave over time.
type MetricKind string

// Metric kinds. A counter only grows until the server restarts or its
// statistics are reset; a gauge is meaningful on its own.
const (
	MetricCounter MetricKind = "counter"
	MetricGauge   MetricKind = "gauge"
)

var metricKinds = map[string]map[string]MetricKind{}

// RegisterMetricKinds declares the kind of the metrics an engine's adapter
// emits. It panics when an engine is registered twice.
func RegisterMetricKinds(engineName string, kinds map[string]MetricKind) {
	mu.Lock()
	defer mu.Unlock()
	if _, ok := metricKinds[engineName]; ok {
		panic("metric kinds registered twice: " + engineName)
	}
	metricKinds[engineName] = maps.Clone(kinds)
}

// MetricKinds returns the declared metric kinds of an engine, keyed by metric
// name. It is nil for an unknown engine.
func MetricKinds(engineName string) map[string]MetricKind {
	mu.RLock()
	defer mu.RUnlock()
	return maps.Clone(metricKinds[engineName])
}

// WindowLabel describes the period the cumulative counters in Metrics cover.
func (s Snapshot) WindowLabel() string {
	if s.Covered > 0 {
		return "delta over " + s.Covered.Round(time.Second).String()
	}
	if w := s.Window; w > 0 && w < s.Uptime {
		return "since statistics reset " + w.Round(time.Second).String() + " ago"
	}
	if s.Uptime <= 0 {
		return "since statistics reset"
	}
	return "since server start " + s.Uptime.Round(time.Second).String() + " ago"
}

// SinceStartLabel describes the period of a value that has been accumulating
// since server start and is read as it stands, so never as a delta.
func (s Snapshot) SinceStartLabel() string {
	s.Covered, s.Window = 0, 0
	return s.WindowLabel()
}

// CounterSpan is the length of the period the cumulative counters in Metrics
// cover.
func (s Snapshot) CounterSpan() time.Duration {
	if s.Covered > 0 {
		return s.Covered
	}
	if w := s.Window; w > 0 && w < s.Uptime {
		return w
	}
	return s.Uptime
}

// changeSlack is how long after the start of the counters' period a change
// still counts as made before it: servers report times in whole seconds.
const changeSlack = 5 * time.Second

// ShareSince is the share of the counters' period that came after t. Time that
// is missing from the period without the snapshot saying where is assumed to
// have been lost after t, which can only make the share smaller.
func (s Snapshot) ShareSince(t time.Time) float64 {
	span := s.CounterSpan()
	if span <= 0 {
		return 1
	}
	from := s.From
	if from.IsZero() {
		from = s.CollectedAt.Add(-span)
	}
	before := t.Sub(from)
	switch {
	case before <= changeSlack:
		return 1
	case !t.Before(s.CollectedAt):
		return 0
	}
	if len(s.Kept) > 0 {
		before = 0
		for _, k := range s.Kept {
			if t.Before(k.To) {
				k.To = t
			}
			before += max(0, k.To.Sub(k.From))
		}
	}
	return max(0, float64(span-before)/float64(span))
}

// ShareAround is the share of the counters' period taken by the one interval
// between samples that t falls in. It is zero when there is none, or when its
// counters are not used.
func (s Snapshot) ShareAround(t time.Time) float64 {
	for _, k := range s.Kept {
		if t.After(k.From) && !t.After(k.To) && s.Covered > 0 {
			return min(1, float64(k.To.Sub(k.From))/float64(s.Covered))
		}
	}
	return 0
}
