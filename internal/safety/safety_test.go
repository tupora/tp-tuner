// SPDX-License-Identifier: FSL-1.1-ALv2

package safety

import (
	"strings"
	"testing"
	"time"

	"github.com/tupora/tp-tuner/internal/hostinfo"
	"github.com/tupora/tp-tuner/internal/knobs"
	"github.com/tupora/tp-tuner/internal/recommend"
)

func testContext(t *testing.T) Context {
	t.Helper()
	catalog, err := knobs.Load("postgres")
	if err != nil {
		t.Fatal(err)
	}
	return Context{
		Catalog: catalog, Version: "16.4", Uptime: 72 * time.Hour,
		Host: hostinfo.Info{RAMBytes: 8 << 30},
		Current: map[string]Setting{
			"shared_buffers":         {Value: "16384", Unit: "8kB"},
			"max_connections":        {Value: "100"},
			"work_mem":               {Value: "4096", Unit: "kB"},
			"autovacuum_max_workers": {Value: "3"},
			"maintenance_work_mem":   {Value: "65536", Unit: "kB"},
		},
	}
}

func rec(knob, current, recommended, unit string) recommend.Recommendation {
	return recommend.Recommendation{
		Knob: knob, Current: current, Recommended: recommended, Unit: unit,
		Confidence: recommend.ConfidenceHigh, ApplyMethod: recommend.ApplyAlterSystem,
	}
}

func contains(warnings []string, substr string) bool {
	return strings.Contains(strings.Join(warnings, "\n"), substr)
}

func TestMemoryBudget(t *testing.T) {
	c := testContext(t)
	// 8 GB * 0.75 = 6144 MB. 2048 + 100*64 + 3*64 = 8640 MB, so work_mem
	// gives way: (6144 - 2048 - 192) MB / 100 = 39976 kB.
	in := []recommend.Recommendation{
		rec("shared_buffers", "128", "2048", "MB"),
		rec("work_mem", "4096", "65536", "kB"),
	}
	out, _ := guardMemory(append([]recommend.Recommendation(nil), in...), c)
	if len(out) != 2 || out[0].Recommended != "2048" || out[1].Recommended != "39976" {
		t.Fatalf("out = %+v", out)
	}
	if len(out[1].Notes) != 1 {
		t.Fatalf("notes = %v", out[1].Notes)
	}

	// With a small ratio the work_mem increase is dropped entirely and
	// shared_buffers is scaled back too.
	c.RAMRatio = 0.1 // 819.2 MB
	out, warnings := guardMemory(append([]recommend.Recommendation(nil), in...), c)
	if len(out) != 1 || out[0].Knob != "shared_buffers" || out[0].Recommended != "227" {
		t.Fatalf("out = %+v", out)
	}
	if !contains(warnings, "work_mem: increase dropped") {
		t.Fatalf("warnings = %v", warnings)
	}

	// A current configuration that is already over budget is reported.
	c.RAMRatio = 0.05
	_, warnings = guardMemory(nil, c)
	if !contains(warnings, "above the") {
		t.Fatalf("warnings = %v", warnings)
	}

	c.Host.RAMBytes = 0
	_, warnings = guardMemory(in, c)
	if !contains(warnings, "host RAM is unknown") {
		t.Fatalf("warnings = %v", warnings)
	}
}

func TestCap(t *testing.T) {
	out, warnings := guardCap([]recommend.Recommendation{
		rec("shared_buffers", "128", "2048", "MB"),
		rec("random_page_cost", "4", "1.1", ""),
		rec("work_mem", "4096", "6000", "kB"),
		rec("autovacuum_vacuum_cost_limit", "-1", "400", ""),
		rec("synchronous_commit", "on", "off", ""),
		rec("effective_io_concurrency", "0", "200", ""),
		rec("max_parallel_workers_per_gather", "1", "0", ""),
		rec("max_parallel_workers", "0", "0", ""),
		rec("autovacuum_work_mem", "-1", "-1", "kB"),
	}, Context{})
	want := []string{"256", "2", "6000", "off", "0", "-1"}
	if len(out) != len(want) {
		t.Fatalf("out = %+v", out)
	}
	for i, r := range out {
		if r.Recommended != want[i] {
			t.Errorf("%s = %s, want %s", r.Knob, r.Recommended, want[i])
		}
	}
	if len(out[0].Notes) != 1 || len(out[2].Notes) != 0 {
		t.Errorf("notes: %v / %v", out[0].Notes, out[2].Notes)
	}
	for _, warning := range []string{
		"autovacuum_vacuum_cost_limit: change to 400 withheld because the setting is currently -1",
		"effective_io_concurrency: change to 200 withheld because the setting is currently 0 (usually switched off on purpose)",
		"max_parallel_workers_per_gather: no change possible",
	} {
		if !contains(warnings, warning) {
			t.Errorf("warnings = %v, want %q", warnings, warning)
		}
	}
	if len(warnings) != 3 {
		t.Errorf("warnings = %v", warnings)
	}
}

func TestWindow(t *testing.T) {
	for _, c := range []Context{
		{Uptime: time.Hour},
		{},
		{Uptime: 100 * time.Hour, Window: time.Hour},
	} {
		out, warnings := guardWindow([]recommend.Recommendation{rec("work_mem", "1", "2", "kB")}, c)
		if out[0].Confidence != recommend.ConfidenceLow || !contains(warnings, "under 24h") {
			t.Errorf("%+v: %v %v", c, out[0].Confidence, warnings)
		}
	}
	out, warnings := guardWindow([]recommend.Recommendation{rec("work_mem", "1", "2", "kB")}, Context{Uptime: 24 * time.Hour})
	if out[0].Confidence != recommend.ConfidenceHigh || warnings != nil {
		t.Errorf("%v %v", out[0].Confidence, warnings)
	}
}

func TestDurability(t *testing.T) {
	c := testContext(t)
	in := func() []recommend.Recommendation {
		return []recommend.Recommendation{
			rec("fsync", "on", "off", ""), rec("synchronous_commit", "on", "off", ""),
			rec("full_page_writes", "on", "off", ""), rec("work_mem", "4096", "8192", "kB"),
		}
	}
	out, warnings := guardDurability(in(), c)
	if len(out) != 1 || out[0].Knob != "work_mem" || len(warnings) != 3 {
		t.Fatalf("out = %+v, warnings = %v", out, warnings)
	}
	c.AllowDurability = true
	if out, _ := guardDurability(in(), c); len(out) != 4 {
		t.Fatalf("out = %+v", out)
	}
}

func TestManaged(t *testing.T) {
	out, warnings := guardManaged([]recommend.Recommendation{rec("work_mem", "1", "2", "kB")}, Context{ManagedService: "Amazon RDS"})
	if out[0].ApplyMethod != recommend.ApplyAdviceOnly || !contains(warnings, "Amazon RDS") {
		t.Fatalf("out = %+v, warnings = %v", out, warnings)
	}
}

func TestApplyDoesNotModifyInput(t *testing.T) {
	c := testContext(t)
	c.Uptime = time.Hour
	in := []recommend.Recommendation{rec("fsync", "on", "off", ""), rec("shared_buffers", "128", "2048", "MB")}
	out, _ := Apply(in, c)
	if len(out) != 1 || out[0].Recommended != "256" {
		t.Fatalf("out = %+v", out)
	}
	if in[0].Knob != "fsync" || in[1].Recommended != "2048" || in[1].Confidence != recommend.ConfidenceHigh {
		t.Fatalf("input modified: %+v", in)
	}
}

// mysqlContext is an 8 GB host running MySQL with its default buffers, which
// add up to 1.875 MB per connection.
func mysqlContext(t *testing.T) Context {
	t.Helper()
	catalog, err := knobs.Load("mysql")
	if err != nil {
		t.Fatal(err)
	}
	return Context{
		Catalog: catalog, Version: "8.4.3", Uptime: 72 * time.Hour,
		Host: hostinfo.Info{RAMBytes: 8 << 30},
		Current: map[string]Setting{
			"innodb_buffer_pool_size": {Value: "134217728", Unit: "B"},
			"max_connections":         {Value: "151"},
			"sort_buffer_size":        {Value: "262144", Unit: "B"},
			"join_buffer_size":        {Value: "262144", Unit: "B"},
			"read_buffer_size":        {Value: "131072", Unit: "B"},
			"read_rnd_buffer_size":    {Value: "262144", Unit: "B"},
			"thread_stack":            {Value: "1048576", Unit: "B"},
		},
	}
}

func TestMySQLMemoryBudget(t *testing.T) {
	recs := func(pool, connections string) []recommend.Recommendation {
		out := []recommend.Recommendation{rec("innodb_buffer_pool_size", "128", pool, "MB")}
		if connections != "" {
			out = append(out, rec("max_connections", "151", connections, ""))
		}
		return out
	}

	t.Run("fits", func(t *testing.T) {
		out, warnings := guardMemory(recs("4096", "200"), mysqlContext(t))
		if len(warnings) != 0 || len(out) != 2 || out[0].Recommended != "4096" || len(out[0].Notes) != 0 {
			t.Fatalf("out = %+v, warnings = %v", out, warnings)
		}
	})

	t.Run("scaled back", func(t *testing.T) {
		// 6144 MB budget - 151 * 1.875 MB = 5860.875 MB for the buffer pool.
		out, warnings := guardMemory(recs("6144", ""), mysqlContext(t))
		if len(warnings) != 0 || len(out) != 1 || out[0].Recommended != "5860" ||
			!contains(out[0].Notes, "reduced to keep memory within 0.75 of RAM") {
			t.Fatalf("out = %+v, warnings = %v", out, warnings)
		}
	})

	t.Run("dropped", func(t *testing.T) {
		c := mysqlContext(t)
		c.RAMRatio = 0.05 // 409.6 MB, below 128 MB + 151 * 1.875 MB
		out, warnings := guardMemory(recs("2048", "1000"), c)
		if len(out) != 0 {
			t.Fatalf("out = %+v", out)
		}
		for _, want := range []string{
			"innodb_buffer_pool_size: increase dropped", "max_connections: increase dropped",
			"above the 410 MB budget", "review max_connections and innodb_buffer_pool_size",
		} {
			if !contains(warnings, want) {
				t.Errorf("warnings miss %q: %v", want, warnings)
			}
		}
	})

	t.Run("unknown current value", func(t *testing.T) {
		c := mysqlContext(t)
		delete(c.Current, "join_buffer_size")
		out, warnings := guardMemory(recs("6144", ""), c)
		if len(out) != 1 || len(warnings) != 1 ||
			warnings[0] != "memory budget not checked: current value of join_buffer_size is unknown" {
			t.Fatalf("out = %+v, warnings = %v", out, warnings)
		}
	})

	t.Run("unknown RAM", func(t *testing.T) {
		c := mysqlContext(t)
		c.Host.RAMBytes = 0
		if _, warnings := guardMemory(recs("6144", ""), c); !contains(warnings, "host RAM is unknown") {
			t.Fatalf("warnings = %v", warnings)
		}
		if _, warnings := guardMemory(nil, c); len(warnings) != 0 {
			t.Fatalf("warnings = %v", warnings)
		}
	})

	t.Run("no PostgreSQL knobs", func(t *testing.T) {
		out, warnings := Apply(recs("256", ""), mysqlContext(t))
		if len(out) != 1 || contains(warnings, "work_mem") || contains(warnings, "memory budget") {
			t.Fatalf("out = %+v, warnings = %v", out, warnings)
		}
	})
}
