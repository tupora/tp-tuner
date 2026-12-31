// SPDX-License-Identifier: FSL-1.1-ALv2

package mysql

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tupora/tp-tuner/internal/engine"
	"github.com/tupora/tp-tuner/internal/rules"
)

// readUptime records that the running server had been up that long when it was
// read, after the last sample.
func readUptime(in *rules.Input, after, uptime time.Duration) {
	set(in, liveUptime, strconv.FormatFloat(uptime.Seconds(), 'f', -1, 64))
	s := in.Config.Settings[liveUptime]
	s.Context = in.Snapshot.CollectedAt.Add(after).Format(time.RFC3339Nano)
	in.Config.Settings[liveUptime] = s
}

// A report from a history gives the age of the peak as of now, unless the
// server has restarted since the last sample.
func TestPeakAgeOfAReportFromHistory(t *testing.T) {
	const restarted = "the server restarted after the last sample, so the figures are from before it"
	// The fixture's server had been up 72 hours at the last sample.
	const up = 72 * time.Hour
	at := " the last sample at " + fixture(t).Snapshot.CollectedAt.UTC().Format("2006-01-02 15:04 MST")
	for name, c := range map[string]struct {
		live          bool
		flushed       float64 // seconds before the last sample, zero for never
		after, uptime time.Duration
		sampleUp      time.Duration // uptime at the last sample, if not the fixture's
		want          string
		warns         bool
	}{
		"history": {after: 20 * time.Second, uptime: up + 20*time.Second,
			want: "since server start 72h0m20s ago, as of" + at},
		"history, within the tolerance": {after: time.Minute, uptime: up + 56*time.Second,
			want: "since server start 72h0m56s ago, as of" + at},
		"history, restarted": {after: time.Hour, uptime: time.Second,
			want: "since an earlier server start, 72h0m0s before" + at, warns: true},
		"history, flushed": {flushed: 3600, after: 20 * time.Second, uptime: up + 20*time.Second,
			want: "since statistics reset 1h0m20s ago, as of" + at},
		"history, flushed and restarted": {flushed: 3600, after: time.Hour, uptime: time.Minute,
			want: "since statistics reset 1h0m0s before" + at, warns: true},
		"live":          {live: true, after: time.Hour, uptime: time.Second, want: "since server start 72h0m0s ago"},
		"live, flushed": {live: true, flushed: 3600, uptime: up, want: "since statistics reset 1h0m0s ago"},
		// The samples and the live read may be dated by different clocks.
		"history, clocks 10s apart": {after: 20 * time.Second, uptime: up + 10*time.Second,
			want: "since server start 72h0m10s ago, as of" + at},
		"history, over a minute apart": {after: 20 * time.Second, uptime: up - 41*time.Second,
			want: "since an earlier server start, 72h0m0s before" + at, warns: true},
		"history, restarted right after the start": {sampleUp: 10 * time.Second, after: 4 * time.Second,
			uptime: 4 * time.Second, want: "since an earlier server start, 10s before" + at, warns: true},
	} {
		in := historyInput(t, 2*time.Hour)
		if c.live {
			in = fixture(t)
		}
		if c.sampleUp > 0 {
			in.Snapshot.Uptime = c.sampleUp
		}
		if c.flushed > 0 {
			setMetrics(&in, map[string]float64{"status.Uptime_since_flush_status": c.flushed})
		}
		readUptime(&in, c.after, c.uptime)
		got := evidenceOf(run(t, in)["max_connections"])["status.Max_used_connections"].Window
		if got != c.want {
			t.Errorf("%s: window %q, want %q", name, got, c.want)
		}
		if warned := strings.Contains(strings.Join(rules.Warnings(Name, in), "\n"), restarted); warned != c.warns {
			t.Errorf("%s: warned %v", name, warned)
		}
	}
}

// The uptime is read with the settings, whether or not their ages can be.
func TestCurrentConfigReadsTheUptime(t *testing.T) {
	for name, err := range map[string]error{"ages readable": nil, "ages unreadable": errors.New("denied")} {
		q := server("8.4.3")
		if err != nil {
			q.errs[variableAgesSQL] = err
		}
		a := adapter(q)
		a.now = func() time.Time { return serverNow }
		c, err := a.CurrentConfig(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		want := engine.Setting{Value: "259200", Unit: "s", Context: serverNow.Format(time.RFC3339Nano)}
		if got := c.Settings[liveUptime]; got != want {
			t.Errorf("%s: %+v, want %+v", name, got, want)
		}
	}
}
