// SPDX-License-Identifier: FSL-1.1-ALv2

package change

import (
	"context"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tupora/tp-tuner/internal/engine"
	"github.com/tupora/tp-tuner/internal/engine/fake"
	"github.com/tupora/tp-tuner/internal/recommend"
)

func low(r recommend.Recommendation) recommend.Recommendation {
	r.Confidence = recommend.ConfidenceLow
	return r
}

// lowered makes the recommendations of the named settings low confidence.
func lowered(req *Request, knobs ...string) {
	for i, r := range req.Input.Recs {
		if slices.Contains(knobs, r.Knob) {
			req.Input.Recs[i] = low(r)
		}
	}
}

func TestLowConfidenceIsSkippedUnlessAllowed(t *testing.T) {
	ctx := context.Background()
	for name, c := range map[string]struct {
		low    []string
		values string // after apply without the flag
	}{
		"one":   {[]string{"work_mem"}, "2 2048 4096"},
		"mixed": {[]string{"work_mem", "random_page_cost"}, "4 2048 4096"},
	} {
		a := fake.New()
		req := request(t, a)
		lowered(&req, c.low...)
		res, err := Apply(ctx, req)
		if err != nil || values(a) != c.values {
			t.Errorf("%s: %v, values %s", name, err, values(a))
		}
		for _, knob := range c.low {
			if reason := refusal(res.Plan, knob); !strings.Contains(reason, "--allow-low-confidence") {
				t.Errorf("%s: %s: %q", name, knob, reason)
			}
		}

		a = fake.New()
		req = request(t, a)
		lowered(&req, c.low...)
		req.Input.AllowLowConfidence = true
		if _, err := Apply(ctx, req); err != nil || values(a) != "2 2048 8192" {
			t.Errorf("%s, allowed: %v, values %s", name, err, values(a))
		}
	}
}

func TestEverythingLowChangesNothing(t *testing.T) {
	a := fake.New()
	req := request(t, a)
	lowered(&req, "work_mem", "max_wal_size", "random_page_cost")
	req.Input.Recs = append(req.Input.Recs, low(restartRec("shared_buffers", "128", "256", "MB")))
	res, err := Apply(context.Background(), req)
	if err != nil || res.ID != "" || res.Fragment != "" || len(a.Calls) != 0 || len(res.Plan.Refused) != 4 {
		t.Errorf("%v, %+v, calls %q", err, res, a.Calls)
	}
	if _, err := os.Stat(req.Dir); err == nil {
		t.Error("files were written")
	}
}

// Under 24 hours of data the guardrails lower everything, which the plan's own
// run of them finds even when the advice does not say so.
func TestYoungStatisticsAreSkipped(t *testing.T) {
	a := fake.New()
	req := request(t, a)
	req.Input.Guard.Uptime = time.Hour
	res, err := Apply(context.Background(), req)
	if err != nil || res.ID != "" || len(a.Calls) != 0 || len(res.Plan.Refused) != 3 {
		t.Errorf("%v, %+v, calls %q", err, res, a.Calls)
	}
	for _, r := range res.Plan.Refused {
		if r.Reason != LowConfidence {
			t.Errorf("%s: %q", r.Knob, r.Reason)
		}
	}
	req.Input.AllowLowConfidence = true
	if _, err := Apply(context.Background(), req); err != nil || values(a) != "2 2048 8192" {
		t.Errorf("allowed: %v, values %s", err, values(a))
	}
}

// A reason the flag cannot lift is the one shown, and the flag lifts no other
// gate.
func TestLowConfidenceFlagLiftsNothingElse(t *testing.T) {
	settings := map[string]engine.Setting{
		"work_mem": setting("4096", "kB"), "fsync": setting("on", ""), "max_parallel_workers": setting("8", ""),
		"max_connections": setting("100", ""), "autovacuum_max_workers": setting("3", ""),
		"random_page_cost": setting("4", ""), "shared_buffers": setting("16384", "8kB"),
	}
	recs := []recommend.Recommendation{
		low(rec("work_mem", "4096", "8192", "kB")),
		low(rec("fsync", "on", "off", "")),
		low(because(rec("max_parallel_workers", "8", "4", ""), "host.cpus", "current")),
		low(rec("random_page_cost", "4", "2", "")),
	}
	for _, allow := range []bool{false, true} {
		in := input(t, "postgres", "16.4", settings, recs...)
		in.NoRAM, in.NoCPUs, in.AllowLowConfidence = true, true, allow
		in.Excluded = map[string]string{"random_page_cost": "its state is bad"}
		p := MakePlan(in)
		if len(p.Apply)+len(p.Static) != 0 {
			t.Errorf("allow %v: %+v", allow, p)
		}
		for knob, want := range map[string]string{
			"work_mem": "--ram", "fsync": "durability", "max_parallel_workers": "--cpus",
			"random_page_cost": "its state is bad",
		} {
			if reason := refusal(p, knob); !strings.Contains(reason, want) {
				t.Errorf("allow %v: %s: %q lacks %q", allow, knob, reason, want)
			}
		}
	}

	// So is one found only after the gate: here the budget cannot be checked.
	in := input(t, "postgres", "16.4", map[string]engine.Setting{"work_mem": setting("4096", "kB")},
		low(rec("work_mem", "4096", "8192", "kB")))
	if reason := refusal(MakePlan(in), "work_mem"); !strings.Contains(reason, "memory budget not checked") {
		t.Errorf("after the gate: %q", reason)
	}

	// What only the server knows is shown too.
	a := fake.New()
	a.Problems = map[string]string{"work_mem": "set for a role"}
	req := request(t, a)
	lowered(&req, "work_mem")
	checked, err := Check(context.Background(), a, req.Input, true)
	if err != nil || refusal(checked.Plan, "work_mem") != "set for a role" {
		t.Errorf("%v, %+v", err, checked.Plan.Refused)
	}
	// Apply reads it too when every setting is skipped, as a dry run does.
	lowered(&req, "max_wal_size", "random_page_cost")
	res, err := Apply(context.Background(), req)
	if err != nil || refusal(res.Plan, "work_mem") != "set for a role" || len(a.Calls) != 0 {
		t.Errorf("all skipped: %v, %+v", err, res.Plan.Refused)
	}
	// And the role refuses before all of it.
	req.Input.AllowLowConfidence = true
	req.Server.Role = engine.RoleReplica
	if _, err := Apply(context.Background(), req); err == nil || len(a.Calls) != 0 {
		t.Errorf("replica: %v", err)
	}
}

// A reduction that is skipped frees no memory for an increase.
func TestSkippedReductionMakesNoRoom(t *testing.T) {
	settings := map[string]engine.Setting{
		"shared_buffers": setting("65536", "8kB"), "max_connections": setting("100", ""),
		"work_mem": setting("2048", "kB"), "autovacuum_max_workers": setting("3", ""),
		"maintenance_work_mem": setting("16384", "kB"),
	}
	in := input(t, "postgres", "16.4", settings, low(rec("maintenance_work_mem", "16", "8", "MB")),
		rec("work_mem", "2048", "4096", "kB"))
	in.Guard.Host.RAMBytes = 1 << 30
	if p := MakePlan(in); !slices.Equal(steps(p.Apply), []string{"work_mem 2048>2129"}) {
		t.Errorf("skipped: %q, %+v", steps(p.Apply), p.Refused)
	}
	in.AllowLowConfidence = true
	if p := MakePlan(in); len(p.Apply) != 2 || slices.Contains(steps(p.Apply), "work_mem 2048>2129") {
		t.Errorf("allowed: %q", steps(p.Apply))
	}
}
