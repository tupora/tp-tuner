// SPDX-License-Identifier: FSL-1.1-ALv2

package history

import (
	"slices"
	"testing"
	"time"

	"github.com/tupora/tp-tuner/internal/engine"
)

// taken is one sample of a server in a role, at the given minute.
type taken struct {
	minute   int
	id, role string
	instance string
	start    int // minute the server process started
	count    float64
}

func (x taken) sample() Sample {
	s := at(x.minute, time.Duration(x.minute-x.start)*time.Minute, c(x.count))
	s.Server = engine.Identity{ID: x.id, Endpoint: "db:3306", Role: x.role, Instance: x.instance}
	return s
}

// What a server did in another role is left out, and so is the interval that
// joins the samples on either side of it.
func TestRoleChangeAndBack(t *testing.T) {
	const p, r = engine.RolePrimary, engine.RoleReplica
	// m is a sample of the connected server, which has been up for an hour.
	m := func(minute int, role string, count float64) taken {
		return taken{minute: minute, id: "7", role: role, start: -60, count: count}
	}
	const changed = "skipped 1 of 3 intervals: 0 with a server restart, 0 with a statistics reset, " +
		"1 with a role change"
	for name, tc := range map[string]struct {
		before, samples []taken
		from            int // minute the range starts
		total           float64
		covered         time.Duration // in minutes
		warning         string
	}{
		"there and back": {
			samples: []taken{m(0, p, 0), m(1, p, 60), m(2, r, 5000), m(3, r, 9000), m(4, p, 9060), m(5, p, 9120)},
			total:   120, covered: 2, warning: changed,
		},
		"a restart as well": {
			samples: []taken{m(0, p, 0), m(1, p, 60), m(2, r, 5000),
				{minute: 4, id: "7", role: p, start: 3, count: 10},
				{minute: 5, id: "7", role: p, start: 3, count: 70}},
			total: 120, covered: 2,
			warning: "skipped 1 of 3 intervals: 1 with a server restart, 0 with a statistics reset",
		},
		// The sample before the range must not be led in across the change.
		"changed between the lead-in and the range": {
			before:  []taken{m(-2, p, 0)},
			samples: []taken{m(-1, r, 5000), m(0, p, 9000), m(1, p, 9060), m(2, p, 9120)},
			from:    -1, total: 120, covered: 2, warning: changed,
		},
		"changed before the range": {
			before:  []taken{m(-3, p, 0), m(-2, r, 5000)},
			samples: []taken{m(0, p, 9000), m(10, p, 9060), m(20, p, 9120)},
			from:    -1, total: 120, covered: 20, warning: changed,
		},
		// A PostgreSQL replica shares the identifier, but is another process.
		"a replica behind the same address": {
			samples: []taken{
				{minute: 0, id: "7", role: p, instance: "a", start: -60, count: 0},
				{minute: 1, id: "7", role: r, instance: "b", start: -30, count: 5000},
				{minute: 2, id: "7", role: p, instance: "a", start: -60, count: 60},
				{minute: 3, id: "7", role: r, instance: "b", start: -30, count: 9000},
				{minute: 4, id: "7", role: p, instance: "a", start: -60, count: 120},
			},
			total: 120, covered: 4,
		},
		"another server behind the same address": {
			samples: []taken{m(0, p, 0), {minute: 1, id: "8", role: r, start: -60, count: 5000}, m(2, p, 60),
				{minute: 3, id: "8", role: r, start: -60, count: 9000}, m(4, p, 120)},
			total: 120, covered: 4,
		},
		// A PostgreSQL standby is promoted in the process it already runs in.
		"a promoted standby": {
			samples: []taken{
				{minute: 0, id: "7", role: r, instance: "a", start: -60, count: 5000},
				{minute: 1, id: "7", role: r, instance: "a", start: -60, count: 9000},
				{minute: 2, id: "7", role: p, instance: "a", start: -60, count: 9000},
				{minute: 3, id: "7", role: p, instance: "a", start: -60, count: 9060},
				{minute: 4, id: "7", role: p, instance: "a", start: -60, count: 9120},
			},
			total: 120, covered: 2,
		},
	} {
		s := Series{Kinds: kinds}
		for _, x := range tc.before {
			s.Before = append(s.Before, x.sample())
		}
		for _, x := range tc.samples {
			s.Samples = append(s.Samples, x.sample())
		}
		kept, _, _ := FilterServer(s, engine.Identity{ID: "7", Endpoint: "db:3306", Role: p}, nil)
		a, err := Analyze(kept.LeadIn(at(tc.from, 0, nil).At))
		if err != nil {
			t.Fatal(name, err)
		}
		var want []string
		if tc.warning != "" {
			want = []string{tc.warning}
		}
		var warnings []string
		for _, w := range a.Warnings {
			if w[:len("skipped")] == "skipped" {
				warnings = append(warnings, w)
			}
		}
		var spanned time.Duration
		for _, k := range a.View().Kept {
			spanned += k.To.Sub(k.From)
		}
		if a.Totals["c"] != tc.total || a.Covered != tc.covered*time.Minute || spanned != a.Covered ||
			!slices.Equal(warnings, want) {
			t.Errorf("%s: total %v, covered %v, kept %v, warnings %q", name, a.Totals["c"], a.Covered, spanned, a.Warnings)
		}
	}
}
