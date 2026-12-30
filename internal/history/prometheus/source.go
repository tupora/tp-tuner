// SPDX-License-Identifier: FSL-1.1-ALv2

package prometheus

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tupora/tp-tuner/internal/config"
	"github.com/tupora/tp-tuner/internal/engine"
	"github.com/tupora/tp-tuner/internal/history"
)

const (
	minStep   = time.Minute
	maxPoints = 500 // per series, unless a step is configured
)

// Source reads the history of one server from Prometheus.
type Source struct {
	client   *Client
	mapping  Mapping
	selector string
	step     time.Duration // zero picks one from the window
	warnings []string
}

var _ history.Source = (*Source)(nil)

// NewSource returns the history source of a server of the named engine.
func NewSource(cfg config.Prometheus, engineName string) (*Source, error) {
	mapping, err := For(engineName)
	if err != nil {
		return nil, err
	}
	client, err := NewClient(cfg)
	if err != nil {
		return nil, err
	}
	return &Source{client: client, mapping: mapping, selector: cfg.Selector, step: cfg.Step}, nil
}

// Warnings describes what the last call to Series could not read.
func (s *Source) Warnings() []string { return s.warnings }

// Series runs every query of the mapping over the same grid of timestamps.
func (s *Source) Series(ctx context.Context, from, to time.Time) (history.Series, error) {
	s.warnings = nil
	step := s.step
	if step == 0 {
		// Whole seconds, rounded up.
		step = max(minStep, (to.Sub(from)/maxPoints + time.Second - 1).Truncate(time.Second))
	}
	// The grid ends at most a step before to and starts at or before from, so
	// that it spans no less than the window.
	end := to.Truncate(step)
	start := end.Add(-to.Sub(from)).Truncate(step)

	out := history.Series{Kinds: map[string]engine.MetricKind{}}
	samples := map[int64]history.Sample{}
	var missing, hints []string
	for _, q := range s.mapping.Queries() {
		points, err := s.query(ctx, q, start, end, step)
		if err != nil {
			return history.Series{}, err
		}
		if len(points) == 0 {
			if q.Required {
				return history.Series{}, s.missingRequired(q, from, to)
			}
			missing = append(missing, q.Metric)
			if q.Hint != "" && !slices.Contains(hints, q.Hint) {
				hints = append(hints, q.Hint)
			}
			continue
		}
		out.Kinds[q.Metric] = q.Kind
		for _, p := range points {
			key := p.At.UnixMilli()
			sample, ok := samples[key]
			if !ok {
				sample = history.Sample{At: p.At, Metrics: map[string]float64{}}
				samples[key] = sample
			}
			sample.Metrics[q.Metric] = p.Value
		}
	}
	if len(missing) > 0 {
		w := "no Prometheus series for optional metrics: " + strings.Join(missing, ", ")
		if len(hints) > 0 {
			w += " (" + strings.Join(hints, "; ") + ")"
		}
		s.warnings = append(s.warnings, w)
	}

	uptime := s.mapping.Uptime()
	started, err := s.query(ctx, uptime, start, end, step)
	if err != nil {
		return history.Series{}, err
	}
	if len(started) == 0 {
		if uptime.Required {
			return history.Series{}, s.missingRequired(uptime, from, to)
		}
		w := fmt.Sprintf("no Prometheus series for %s, so server restarts cannot be detected",
			strings.Join(uptime.Series, " or "))
		if uptime.Hint != "" {
			w += " (" + uptime.Hint + ")"
		}
		s.warnings = append(s.warnings, w)
	}
	for _, p := range started {
		if sample, ok := samples[p.At.UnixMilli()]; ok {
			since := time.Duration((float64(p.At.UnixMilli())/1000 - p.Value) * float64(time.Second))
			sample.Uptime = max(since, 0)
			samples[p.At.UnixMilli()] = sample
		}
	}

	if q, ok := s.mapping.ServerID(); ok {
		ids, err := s.query(ctx, q, start, end, step)
		if err != nil {
			return history.Series{}, err
		}
		for _, p := range ids {
			if sample, ok := samples[p.At.UnixMilli()]; ok {
				sample.Server.ID = strconv.FormatFloat(p.Value, 'f', -1, 64)
				samples[p.At.UnixMilli()] = sample
			}
		}
	}

	for _, key := range slices.Sorted(maps.Keys(samples)) {
		out.Samples = append(out.Samples, samples[key])
	}
	separate(out.Samples)
	return out, nil
}

// separate gives each sample without a server ID that lies between two
// different ones an ID of its own. History compares neighbours only, so it would
// otherwise keep the change. Which interval holds it is unknown: all are dropped.
func separate(samples []history.Sample) {
	last := -1 // the newest sample with an ID of the server
	for i, sample := range samples {
		if sample.Server.ID == "" {
			continue
		}
		if last >= 0 && samples[last].Server.ID != sample.Server.ID {
			for j := last + 1; j < i; j++ {
				samples[j].Server.ID = "unknown at " + samples[j].At.Format(time.RFC3339Nano)
			}
		}
		last = i
	}
}

// missingRequired is the error for a metric the history cannot do without.
func (s *Source) missingRequired(q Query, from, to time.Time) error {
	return fmt.Errorf("no Prometheus series for required metric %s (exporter metric %s) "+
		"with selector {%s} between %s and %s: check the selector and window",
		q.Metric, strings.Join(q.Series, " or "), s.selector,
		from.UTC().Format(time.RFC3339), to.UTC().Format(time.RFC3339))
}

// query returns the points of the first exporter metric that has data.
func (s *Source) query(ctx context.Context, q Query, start, end time.Time, step time.Duration) ([]Point, error) {
	for _, name := range q.Series {
		inner := name + "{" + s.selector + "}"
		if q.Expr != nil {
			inner = q.Expr(name, s.selector)
		}
		// Only the labels the mapping names are aggregated away. Series that
		// differ in any other, such as job or instance, stay apart and reveal a
		// selector that matches several servers, whose values must not be added
		// up.
		expr := fmt.Sprintf("%s without (%s) (%s)", q.Aggregate, strings.Join(q.Drop, ", "), inner)
		series, err := s.client.QueryRange(ctx, expr, start, end, step)
		if err != nil {
			return nil, fmt.Errorf("query %s: %w", name, err)
		}
		if len(series) > 1 {
			return nil, s.client.scrub(fmt.Errorf("selector {%s} matches %d series of %s, which differ in %s: "+
				"narrow it to one server", s.selector, len(series), name, differing(series)))
		}
		if len(series) == 1 {
			return series[0].Points, nil
		}
	}
	return nil, nil
}

// maxValues is how many values of a label an error lists.
const maxValues = 5

// differing names the labels whose values are not the same in every series,
// with those values.
func differing(series []Series) string {
	names := map[string]bool{}
	for _, one := range series {
		for name := range one.Labels {
			names[name] = true
		}
	}
	var out []string
	for _, name := range slices.Sorted(maps.Keys(names)) {
		seen := map[string]bool{}
		for _, one := range series {
			seen[cmp.Or(one.Labels[name], "(none)")] = true
		}
		if len(seen) < 2 {
			continue
		}
		values := slices.Sorted(maps.Keys(seen))
		if n := len(values); n > maxValues {
			values = append(values[:maxValues], fmt.Sprintf("and %d more", n-maxValues))
		}
		out = append(out, fmt.Sprintf("%s (%s)", name, strings.Join(values, ", ")))
	}
	return strings.Join(out, ", ")
}
