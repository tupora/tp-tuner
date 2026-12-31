// SPDX-License-Identifier: FSL-1.1-ALv2

package cli

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/tupora/tp-tuner/internal/config"
	"github.com/tupora/tp-tuner/internal/engine"
	"github.com/tupora/tp-tuner/internal/history"
	"github.com/tupora/tp-tuner/internal/history/prometheus"
	"github.com/tupora/tp-tuner/internal/store"
)

// Values of recommend --source.
const (
	sourceLive       = "live"
	sourceSnapshots  = "snapshots"
	sourcePrometheus = "prometheus"
)

// minCoverage is the share of the requested window below which the report
// says how much data there was.
const minCoverage = 0.9

// historyInput is the metric history a recommendation is based on.
type historyInput struct {
	source history.Source
	window time.Duration
	text   string // the window as the user wrote it
	hint   string // what to do when there is too little data
	close  func()
	// identified says that the samples name their server, so that only those
	// of the connected one are used.
	identified bool
	// used are the samples the analysis rests on, the lead-in included.
	used []history.Sample
}

// openHistory opens the history source of a target.
func openHistory(source, name string, t config.Target, window string) (*historyInput, error) {
	d, err := durationFlag("window", window, false)
	if err != nil {
		return nil, err
	}
	h := &historyInput{window: d, text: window, close: func() {}}
	switch source {
	case sourceSnapshots:
		if len(engine.MetricKinds(t.Engine)) == 0 {
			return nil, fmt.Errorf("--source %s does not support engine %q yet: it declares no metric kinds, "+
				"so snapshots cannot be turned into deltas; use --source %s", sourceSnapshots, t.Engine, sourceLive)
		}
		h.identified = true
		path, err := store.DefaultPath()
		if err != nil {
			return nil, err
		}
		s, err := store.Open(path)
		if err != nil {
			return nil, err
		}
		h.source, h.close = s.Source(name), func() { _ = s.Close() }
		h.hint = fmt.Sprintf("run `tp-tuner collect %s` to gather snapshots", name)
	case sourcePrometheus:
		if t.Prometheus == nil {
			return nil, fmt.Errorf("target %q has no prometheus block in the config file", name)
		}
		s, err := prometheus.NewSource(*t.Prometheus, t.Engine)
		if err != nil {
			return nil, err
		}
		h.source = s
		h.hint = "check the selector of the prometheus block and the --window"
	}
	return h, nil
}

// whose says why snapshots are not those of the connected server, given the
// reasons of history.FilterServer.
func whose(reasons []string) string {
	const other = "belong to another server than the connected one"
	switch why := " (" + strings.Join(reasons, ", ") + ")"; {
	case !slices.Contains(reasons, "different role"):
		return other + why
	case len(reasons) == 1:
		return "were taken in another role than the connected server has"
	default:
		return other + " or were taken in another role" + why
	}
}

// read returns the history as the metrics view the rules use, with the
// warnings of the source and the analysis.
func (h *historyInput) read(ctx context.Context, connected engine.Identity, predecessors []string) (engine.Snapshot, error) {
	to := now()
	from := to.Add(-h.window)
	series, err := h.source.Series(ctx, from, to)
	if err != nil {
		return engine.Snapshot{}, err
	}
	var left string // why samples were left out, when any were
	var earlier int // samples of another server, which handed over to this one
	if h.identified {
		total := len(series.Samples)
		kept, excluded, reasons := history.FilterServer(series, connected, predecessors)
		if excluded > 0 {
			if excluded == total {
				return engine.Snapshot{}, fmt.Errorf("all %d snapshot(s) of the last %s %s; %s",
					total, h.text, whose(reasons), h.hint)
			}
			left = fmt.Sprintf("left out %d of %d snapshot(s) that %s", excluded, total, whose(reasons))
		}
		series = kept
		for _, sample := range series.Samples {
			if sample.Server.ID != connected.ID {
				earlier++
			}
		}
	}
	used := series.LeadIn(from)
	h.used = used.Samples
	analysis, err := history.Analyze(used)
	if errors.Is(err, history.ErrNeedTwoSamples) {
		if left != "" {
			err = fmt.Errorf("%w; %s", err, left)
		}
		return engine.Snapshot{}, fmt.Errorf("%w; %s", err, h.hint)
	}
	if err != nil {
		return engine.Snapshot{}, err
	}
	snap := analysis.View()
	// Without a covered span the view would be taken for a live read.
	if snap.Covered <= 0 {
		return engine.Snapshot{}, fmt.Errorf("no usable interval in the last %s: every one spans a server restart, "+
			"a statistics reset or a change of role, or lacks the counters; %s", h.text, h.hint)
	}
	if left != "" {
		snap.Warnings = append(snap.Warnings, left)
	}
	if earlier > 0 {
		snap.Warnings = append(snap.Warnings, fmt.Sprintf("%d of %d snapshot(s) are of an earlier primary at "+
			"this address, whose transactions the connected server holds", earlier, len(series.Samples)))
	}
	if s, ok := h.source.(interface{ Warnings() []string }); ok {
		snap.Warnings = append(snap.Warnings, s.Warnings()...)
	}
	if float64(snap.Covered) < minCoverage*float64(h.window) {
		snap.Warnings = append(snap.Warnings, fmt.Sprintf("requested window %s, data covers %s",
			h.text, snap.Covered.Round(time.Second)))
	}
	return snap, nil
}
