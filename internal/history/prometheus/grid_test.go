// SPDX-License-Identifier: FSL-1.1-ALv2

package prometheus

import (
	"context"
	"testing"
	"time"

	"github.com/tupora/tp-tuner/internal/config"
)

func TestGridSpansTheWindow(t *testing.T) {
	const window = 24 * time.Hour
	// Off the grid of every step below.
	end := from.Add(window + 37*time.Second + 500*time.Millisecond)
	server := aggregatingServer(t, requiredSeries(labelSet()))
	// Zero is the default step of this window.
	for _, step := range []time.Duration{0, time.Minute, 5 * time.Minute, 7 * time.Minute} {
		s := newSource(t, config.Prometheus{URL: server.URL, Step: step})
		series, err := s.Series(context.Background(), end.Add(-window), end)
		if err != nil {
			t.Fatal(err)
		}
		first, last := series.Samples[0].At, series.Samples[len(series.Samples)-1].At
		if first.After(end.Add(-window)) || last.After(end) || last.Sub(first) < window {
			t.Errorf("step %v: samples from %v to %v do not span %v", step, first, last, window)
		}
	}
}
