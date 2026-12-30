// SPDX-License-Identifier: FSL-1.1-ALv2

package prometheus

import (
	"fmt"

	"github.com/tupora/tp-tuner/internal/engine"
)

// Aggregations of the series an exporter metric has for one server.
const (
	Sum = "sum"
	Max = "max"
)

// Query says how to read one tp-tuner metric from an exporter.
type Query struct {
	Metric    string   // tp-tuner key, for example pg_stat_database.blks_hit
	Series    []string // exporter metric names; the first with data wins
	Aggregate string   // Sum or Max
	Kind      engine.MetricKind
	Required  bool
	// Drop names the labels that tell apart the series of one server. Only
	// these are aggregated away.
	Drop []string
	// Expr builds the expression to aggregate from the exporter metric name and
	// the user's selector. Nil means name{selector}.
	Expr func(name, selector string) string
	// Hint says what to switch on when the metric has no data.
	Hint string
}

// Mapping translates an engine's exporter metrics.
type Mapping interface {
	Engine() string
	Queries() []Query
	// Uptime reads the server start time in Unix seconds.
	Uptime() Query
	// ServerID reads a number that tells the servers behind the selector
	// apart. False when the exporter has none.
	ServerID() (Query, bool)
}

var mappings = map[string]Mapping{}

// Register adds the mapping of an engine. Call it from init. It panics on a
// duplicate engine.
func Register(m Mapping) {
	if _, ok := mappings[m.Engine()]; ok {
		panic("prometheus mapping registered twice: " + m.Engine())
	}
	mappings[m.Engine()] = m
}

// For returns the mapping of an engine.
func For(engineName string) (Mapping, error) {
	m, ok := mappings[engineName]
	if !ok {
		return nil, fmt.Errorf("no Prometheus metric mapping for engine %q", engineName)
	}
	return m, nil
}
