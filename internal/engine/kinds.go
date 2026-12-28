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
