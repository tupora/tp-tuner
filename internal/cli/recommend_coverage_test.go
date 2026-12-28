// SPDX-License-Identifier: FSL-1.1-ALv2

package cli

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tupora/tp-tuner/internal/engine"
	"github.com/tupora/tp-tuner/internal/engine/fake"
	"github.com/tupora/tp-tuner/internal/recommend"
	"github.com/tupora/tp-tuner/internal/store"
)

// storeAt stores one snapshot of "prod" for each age, oldest first, holding
// what metrics returns for it.
func storeAt(t *testing.T, ages []time.Duration, metrics func(age time.Duration) map[string]float64) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "snapshots.db")
	t.Setenv(store.EnvPath, path)
	s, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	for _, age := range ages {
		snap := engine.Snapshot{
			Metrics:     metrics(age),
			CollectedAt: now().Add(-age),
			Uptime:      1000*time.Hour - age,
		}
		if err := s.Save(context.Background(), "prod", "postgres", snap, engine.MetricKinds("postgres")); err != nil {
			t.Fatal(err)
		}
	}
}

// every returns the ages of samples one step apart, from span+lag down to lag.
func every(step, span, lag time.Duration) []time.Duration {
	var ages []time.Duration
	for age := span; age >= 0; age -= step {
		ages = append(ages, age+lag)
	}
	return ages
}

// growing returns metrics that reach the fake adapter's sample values, times
// eight, at the sample of the given age.
func growing(span time.Duration) func(time.Duration) map[string]float64 {
	return func(age time.Duration) map[string]float64 {
		share := float64(span-age) / float64(span)
		metrics := map[string]float64{}
		for name, delta := range fake.New().Snapshot.Metrics {
			metrics[name] = 7*delta + share*delta
		}
		return metrics
	}
}

// The 24 hour guardrail passes a continuous collection of exactly 24 hours,
// with an allowance of one sampling interval and no more than 15 minutes. The
// evidence always names the span the data covers.
func TestRecommendSnapshotsDayBoundary(t *testing.T) {
	useFake(t, fake.New())
	const day = 24 * time.Hour
	for name, tc := range map[string]struct {
		step, span, lag time.Duration
		label           string
		low             bool
	}{
		// "collect" with its default interval and duration.
		"a day":                      {time.Minute, day, 0, "24h0m0s", false},
		"a day, read a bit later":    {time.Minute, day, 5 * time.Second, "24h0m0s", false},
		"one interval short":         {time.Minute, day - time.Minute, 0, "23h59m0s", false},
		"two intervals short":        {time.Minute, day - 2*time.Minute, 0, "23h58m0s", true},
		"23 hours":                   {time.Minute, 23 * time.Hour, 0, "23h0m0s", true},
		"23 hours, hourly samples":   {time.Hour, 23 * time.Hour, 0, "23h0m0s", true},
		"two samples 12 hours apart": {12 * time.Hour, 12 * time.Hour, 0, "12h0m0s", true},
		// One interval does not say what the usual one is.
		"two samples 23h50m apart": {day - 10*time.Minute, day - 10*time.Minute, 0, "23h50m0s", true},
		// 60 intervals each: the allowance stops at 15 minutes.
		"15 minutes short": {1425 * time.Second, day - 15*time.Minute, 0, "23h45m0s", false},
		"16 minutes short": {1424 * time.Second, day - 16*time.Minute, 0, "23h44m0s", true},
	} {
		storeAt(t, every(tc.step, tc.span, tc.lag), growing(tc.span+tc.lag))
		for _, window := range [][]string{nil, {"--window", "24h"}} {
			r := recommendJSON(t, append([]string{"--source", "snapshots"}, window...)...)
			if got := aboveLow(r) == 0; got != tc.low {
				t.Errorf("%s %v: all low = %v, warnings %v", name, window, got, r.Warnings)
			}
			warnings := strings.Join(r.Warnings, "\n")
			if got := strings.Contains(warnings, "observation window is "+tc.label+", under 24h"); got != tc.low {
				t.Errorf("%s %v: warnings = %v", name, window, r.Warnings)
			}
			for _, rec := range r.Recommendations {
				for _, e := range rec.Evidence {
					if strings.HasPrefix(e.Metric, "pg_stat_") && e.Window != "delta over "+tc.label {
						t.Errorf("%s %v: %s has window %q", name, window, e.Metric, e.Window)
					}
				}
			}
		}
	}
}

// A step of the collecting machine's clock must not turn an hour of data into a
// day: the uptime of the same server process still says one hour.
func TestRecommendSnapshotsClockStep(t *testing.T) {
	server := engine.Identity{ID: "7", Endpoint: "db:5432", Role: engine.RolePrimary, Instance: "start-1"}
	a := fake.New()
	a.Info.Server = server
	useFake(t, a)

	path := filepath.Join(t.TempDir(), "snapshots.db")
	t.Setenv(store.EnvPath, path)
	s, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	metrics := growing(time.Hour)
	for age := time.Hour; age >= 0; age -= time.Minute {
		collected := now().Add(-age)
		if age > 30*time.Minute {
			collected = collected.Add(-23 * time.Hour)
		}
		snap := engine.Snapshot{
			Metrics: metrics(age), Server: server,
			CollectedAt: collected, Uptime: 1000*time.Hour - age,
		}
		if err := s.Save(context.Background(), "prod", "postgres", snap, engine.MetricKinds("postgres")); err != nil {
			t.Fatal(err)
		}
	}
	_ = s.Close()

	r := recommendJSON(t, "--source", "snapshots")
	if len(r.Recommendations) == 0 || aboveLow(r) != 0 {
		t.Errorf("%d recommendations, %d above low", len(r.Recommendations), aboveLow(r))
	}
	warnings := strings.Join(r.Warnings, "\n")
	for _, want := range []string{"observation window is 1h0m0s, under 24h", "disagree in 1 interval(s)"} {
		if !strings.Contains(warnings, want) {
			t.Errorf("warnings miss %q: %v", want, r.Warnings)
		}
	}
}

// A counter seen for 30 minutes inside 144 hours of samples says nothing about
// those 144 hours.
func TestRecommendCounterSeenBriefly(t *testing.T) {
	useFake(t, fake.New())
	ages := []time.Duration{}
	for h := 144; h > 0; h-- {
		ages = append(ages, time.Duration(h)*time.Hour)
	}
	ages = append(ages, 30*time.Minute, 0)
	storeAt(t, ages, func(age time.Duration) map[string]float64 {
		grown := float64(144*time.Hour-age) / float64(time.Hour)
		m := map[string]float64{
			"pg_stat_database.blks_hit":   900 * grown,
			"pg_stat_database.blks_read":  100 * grown,
			"pg_stat_database.temp_files": 2 * grown,
		}
		if age <= 30*time.Minute {
			m["pg_stat_checkpointer.num_timed"] = 100 + 12*(0.5-age.Hours())
			m["pg_stat_checkpointer.num_requested"] = 100 + 8*(0.5-age.Hours())
		}
		return m
	})

	r := recommendJSON(t, "--source", "snapshots")
	for _, rec := range r.Recommendations {
		if rec.Knob == "max_wal_size" && rec.Confidence == recommend.ConfidenceHigh {
			t.Errorf("max_wal_size from 30 minutes of data is high confidence: %+v", rec)
		}
		for _, e := range rec.Evidence {
			if strings.HasPrefix(e.Metric, "pg_stat_checkpointer.") {
				t.Errorf("%s rests on %+v", rec.Knob, e)
			}
		}
	}
	warnings := strings.Join(r.Warnings, "\n")
	for _, want := range []string{
		"left out 2 counter(s)", "pg_stat_checkpointer.num_requested (30m0s)", "pg_stat_checkpointer.num_timed (30m0s)",
	} {
		if !strings.Contains(warnings, want) {
			t.Errorf("warnings miss %q: %v", want, r.Warnings)
		}
	}
}
