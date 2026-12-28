// SPDX-License-Identifier: FSL-1.1-ALv2

package postgres

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tupora/tp-tuner/internal/engine/fake"
	"github.com/tupora/tp-tuner/internal/recommend"
	"github.com/tupora/tp-tuner/internal/rules"
)

// bgwriter replaces the checkpointer counters with the pre-17 view.
func bgwriter(timed, requested float64) func(*rules.Input) {
	return func(in *rules.Input) {
		in.Version = "15.6"
		in.Snapshot.Metrics = map[string]float64{
			"pg_stat_bgwriter.checkpoints_timed": timed,
			"pg_stat_bgwriter.checkpoints_req":   requested,
		}
	}
}

func checkpointer(timed, requested float64) func(*rules.Input) {
	return func(in *rules.Input) {
		in.Version = "17.2"
		setMetrics(in, map[string]float64{
			"pg_stat_checkpointer.num_timed":     timed,
			"pg_stat_checkpointer.num_requested": requested,
		})
	}
}

func TestWALRules(t *testing.T) {
	checkRules(t, []ruleCase{
		{name: "pg17 checkpointer", edit: checkpointer(60, 40), knob: "max_wal_size", want: "2048", conf: "high"},
		{name: "pg17 few requested", edit: checkpointer(95, 5), knob: "max_wal_size"},
		{name: "pg17 too few checkpoints", edit: checkpointer(1, 3), knob: "max_wal_size"},
		{name: "pg15 bgwriter", edit: bgwriter(80, 20), knob: "max_wal_size", want: "2048", conf: "medium"},
		{name: "pg15 few requested", edit: bgwriter(100, 0), knob: "max_wal_size"},
		{name: "completion target", edit: checkpointer(60, 0), knob: "checkpoint_completion_target", want: "0.9"},
		{name: "completion target set", knob: "checkpoint_completion_target",
			edit: func(in *rules.Input) { set(in, "checkpoint_completion_target", "0.9") }},
	})

	in := fixture(t)
	checkpointer(60, 40)(&in)
	evidence := run(t, in)["max_wal_size"].Evidence
	if evidence[0].Metric != "pg_stat_checkpointer.num_requested" || evidence[0].Value != "40" {
		t.Errorf("evidence = %+v", evidence)
	}
}

func storage(kind string) func(*rules.Input) {
	return func(in *rules.Input) { in.HostInfo.Storage = kind }
}

func TestPlannerRules(t *testing.T) {
	checkRules(t, []ruleCase{
		{name: "ssd page cost", edit: storage("ssd"), knob: "random_page_cost", want: "1.1"},
		{name: "hdd page cost", edit: storage("hdd"), knob: "random_page_cost"},
		{name: "hdd low page cost", knob: "random_page_cost", want: "4",
			edit: func(in *rules.Input) { storage("hdd")(in); set(in, "random_page_cost", "1.1") }},
		{name: "unknown storage", edit: storage(""), knob: "random_page_cost"},
		{name: "ssd io", edit: storage("ssd"), knob: "effective_io_concurrency", want: "200"},
		{name: "nvme io", edit: storage("nvme"), knob: "effective_io_concurrency", want: "256"},
		{name: "hdd io", edit: storage("hdd"), knob: "effective_io_concurrency", want: "2"},
		{name: "no prefetch support", knob: "effective_io_concurrency",
			edit: func(in *rules.Input) {
				set(in, "effective_io_concurrency", "0")
				s := in.Config.Settings["effective_io_concurrency"]
				s.Max = "0"
				in.Config.Settings["effective_io_concurrency"] = s
			}},
	})
}

func TestAutovacuumRules(t *testing.T) {
	quiet := func(in *rules.Input) {
		setMetrics(in, map[string]float64{"pg_stat_database.tup_updated": 10, "pg_stat_database.tup_deleted": 0})
	}
	cpus := func(in *rules.Input) { in.HostInfo.CPUs = 32 }
	checkRules(t, []ruleCase{
		{name: "vacuum scale", knob: "autovacuum_vacuum_scale_factor", want: "0.05"},
		{name: "analyze scale", knob: "autovacuum_analyze_scale_factor", want: "0.05"},
		{name: "quiet server", edit: quiet, knob: "autovacuum_vacuum_scale_factor"},
		{name: "cost limit from vacuum_cost_limit", knob: "autovacuum_vacuum_cost_limit", want: "1000"},
		{name: "cost limit on hdd", edit: storage("hdd"), knob: "autovacuum_vacuum_cost_limit"},
		{name: "cost limit already high", knob: "autovacuum_vacuum_cost_limit",
			edit: func(in *rules.Input) { set(in, "autovacuum_vacuum_cost_limit", "2000") }},
		{name: "workers on large host", edit: cpus, knob: "autovacuum_max_workers", want: "5"},
		{name: "workers on small host", knob: "autovacuum_max_workers"},
	})
}

func TestParallelRules(t *testing.T) {
	cpus := func(n int, profile string) func(*rules.Input) {
		return func(in *rules.Input) { in.HostInfo.CPUs, in.Profile = n, profile }
	}
	checkRules(t, []ruleCase{
		{name: "worker processes grow", edit: cpus(32, "auto"), knob: "max_worker_processes", want: "32"},
		{name: "worker processes never shrink", knob: "max_worker_processes"},
		{name: "parallel workers", knob: "max_parallel_workers", want: "4"},
		{name: "per gather oltp", edit: cpus(32, "oltp"), knob: "max_parallel_workers_per_gather"},
		{name: "per gather mixed", edit: cpus(32, "mixed"), knob: "max_parallel_workers_per_gather", want: "4"},
		{name: "per gather olap", edit: cpus(32, "olap"), knob: "max_parallel_workers_per_gather", want: "16"},
		{name: "maintenance", edit: cpus(16, "auto"), knob: "max_parallel_maintenance_workers", want: "4"},
		{name: "unknown cpus", edit: cpus(0, "auto"), knob: "max_parallel_workers"},
	})
}

func TestAutoProfile(t *testing.T) {
	for want, returned := range map[string]float64{"oltp": 10, "mixed": 5_000, "olap": 100_000} {
		in := rules.Input{Snapshot: fake.New().Snapshot}
		setMetrics(&in, map[string]float64{"pg_stat_database.xact_commit": 1, "pg_stat_database.tup_returned": returned})
		if got := profile(in); got != want {
			t.Errorf("profile(%v rows per transaction) = %s, want %s", returned, got, want)
		}
	}
	if got := profile(rules.Input{Profile: "olap"}); !strings.EqualFold(got, "olap") {
		t.Errorf("explicit profile = %s", got)
	}
}

func TestEvidenceWindowPerSource(t *testing.T) {
	in := fixture(t)
	in.Snapshot.Windows = map[string]time.Duration{
		"pg_stat_database":     48 * time.Hour,
		"pg_stat_checkpointer": time.Hour,
		"pg_stat_wal":          100 * time.Hour,
	}
	recs := run(t, in)
	for knob, metrics := range map[string][]string{
		"max_wal_size":   {"pg_stat_checkpointer.num_requested", "pg_stat_checkpointer.num_timed", "pg_stat_wal.wal_bytes"},
		"shared_buffers": {"cache_hit_ratio"},
	} {
		for _, metric := range metrics {
			source, _, ok := strings.Cut(metric, ".")
			if !ok {
				source = "pg_stat_database"
			}
			i := slices.IndexFunc(recs[knob].Evidence, func(e recommend.Evidence) bool { return e.Metric == metric })
			if i < 0 {
				t.Fatalf("%s: no evidence %s", knob, metric)
			}
			want := "since statistics reset " + in.Snapshot.Windows[source].String() + " ago"
			if e := recs[knob].Evidence[i]; e.Source != source || e.Window != want {
				t.Errorf("%s: evidence = %+v, want source %s, window %q", knob, e, source, want)
			}
		}
	}
}

// Statistics survive a clean restart, so a view without stats_reset has no
// known start.
func TestEvidenceWindowUnknownStart(t *testing.T) {
	in := fixture(t)
	in.Snapshot.Windows = map[string]time.Duration{"pg_stat_database": 0}
	i := 0
	for _, e := range run(t, in)["work_mem"].Evidence {
		i++
		if e.Window != "since an unknown start" {
			t.Errorf("evidence = %+v", e)
		}
	}
	if i == 0 {
		t.Fatal("no work_mem evidence")
	}
}

// The auto profile is derived from database counters, so a recommendation that
// depends on it cites them.
func TestParallelEvidenceNamesProfileCounters(t *testing.T) {
	for profile, cited := range map[string]bool{rules.ProfileAuto: true, rules.ProfileOLAP: false} {
		in := fixture(t)
		in.HostInfo.CPUs, in.Profile = 32, profile
		setMetrics(&in, map[string]float64{"pg_stat_database.xact_commit": 1, "pg_stat_database.tup_returned": 100_000})
		in.Snapshot.Windows = map[string]time.Duration{"pg_stat_database": 0}
		evidence := run(t, in)["max_parallel_workers_per_gather"].Evidence
		got := slices.ContainsFunc(evidence, func(e recommend.Evidence) bool {
			return e.Source == "pg_stat_database" && e.Window == "since an unknown start"
		})
		if len(evidence) == 0 || got != cited {
			t.Errorf("profile %s: evidence = %+v, want counters cited = %v", profile, evidence, cited)
		}
	}
}
