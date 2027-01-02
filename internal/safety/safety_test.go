// SPDX-License-Identifier: FSL-1.1-ALv2

package safety

import (
	"cmp"
	"maps"
	"slices"
	"strconv"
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
			MySQLSizeSource:           {Value: "COMMAND_LINE"},
			MySQLChunkSource:          {Value: "COMPILED"},
			MySQLInstancesSource:      {Value: "COMPILED"},
			MySQLPersistedRead:        {Value: "yes"},
		},
	}
}

// oneInstance has one instance configured, so that the buffer pool is sized in
// multiples of the chunk.
func oneInstance(c Context) Context {
	c.Current[instancesVariable+MySQLPersisted] = Setting{Value: "1"}
	return c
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
		out, warnings := guardMemory(recs("4096", "200"), oneInstance(mysqlContext(t)))
		if len(warnings) != 0 || len(out) != 2 || out[0].Recommended != "4096" || len(out[0].Notes) != 0 {
			t.Fatalf("out = %+v, warnings = %v", out, warnings)
		}
	})

	t.Run("scaled back", func(t *testing.T) {
		// 6144 MB budget - 151 * 1.875 MB = 5860.875 MB for the buffer pool, rounded
		// down to a multiple of the 128 MB chunk.
		out, warnings := guardMemory(recs("6144", ""), oneInstance(mysqlContext(t)))
		if len(warnings) != 0 || len(out) != 1 || out[0].Recommended != "5760" ||
			!contains(out[0].Notes, "reduced to keep memory within 0.75 of RAM") {
			t.Fatalf("out = %+v, warnings = %v", out, warnings)
		}
	})

	t.Run("dropped", func(t *testing.T) {
		c := oneInstance(mysqlContext(t))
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
		c := oneInstance(mysqlContext(t))
		delete(c.Current, "join_buffer_size")
		out, warnings := guardMemory(recs("6144", ""), c)
		if len(out) != 1 || len(warnings) != 1 ||
			warnings[0] != "memory budget not checked: current value of join_buffer_size is unknown" {
			t.Fatalf("out = %+v, warnings = %v", out, warnings)
		}
	})

	t.Run("unknown RAM", func(t *testing.T) {
		c := oneInstance(mysqlContext(t))
		c.Host.RAMBytes = 0
		if _, warnings := guardMemory(recs("6144", ""), c); !contains(warnings, "host RAM is unknown") {
			t.Fatalf("warnings = %v", warnings)
		}
		if _, warnings := guardMemory(nil, c); len(warnings) != 0 {
			t.Fatalf("warnings = %v", warnings)
		}
	})

	t.Run("no PostgreSQL knobs", func(t *testing.T) {
		out, warnings := Apply(recs("256", ""), oneInstance(mysqlContext(t)))
		if len(out) != 1 || contains(warnings, "work_mem") || contains(warnings, "memory budget") {
			t.Fatalf("out = %+v, warnings = %v", out, warnings)
		}
	})
}

func TestMySQLMemoryBudgetTemporaryTables(t *testing.T) {
	contextWith := func(engine string) Context {
		c := oneInstance(mysqlContext(t))
		if engine != "" {
			c.Current["internal_tmp_mem_storage_engine"] = Setting{Value: engine}
		}
		c.Current["temptable_max_ram"] = Setting{Value: "1073741824", Unit: "B"}
		c.Current["tmp_table_size"] = Setting{Value: "16777216", Unit: "B"}
		c.Current["max_heap_table_size"] = Setting{Value: "33554432", Unit: "B"}
		return c
	}
	pool := func() []recommend.Recommendation {
		return []recommend.Recommendation{rec("innodb_buffer_pool_size", "128", "6144", "MB")}
	}
	fitted := func(t *testing.T, c Context, recs []recommend.Recommendation, want string) {
		t.Helper()
		out, warnings := guardMemory(recs, c)
		if len(warnings) != 0 || len(out) == 0 || out[0].Recommended != want {
			t.Fatalf("out = %+v, warnings = %v", out, warnings)
		}
	}

	// 6144 MB - 283.125 MB of session buffers - temptable_max_ram, once.
	for _, engine := range []string{"TempTable", ""} {
		fitted(t, contextWith(engine), pool(), "4736")
	}

	// 151 connections * 16 MB, the smaller of the two sizes.
	fitted(t, contextWith("MEMORY"), pool(), "3328")

	// Proposed sizes count, and give way before the pool does: the increase to
	// 32 MB is dropped and the pool fits as with 16 MB.
	recs := append(pool(), rec("tmp_table_size", "16", "32", "MB"))
	out, warnings := guardMemory(recs, contextWith("MEMORY"))
	if len(out) != 1 || out[0].Recommended != "3328" || !contains(warnings, "tmp_table_size: increase dropped") {
		t.Errorf("out = %+v, warnings = %v", out, warnings)
	}

	// A value that cannot be read is zero and does not stop the check.
	for engine, name := range map[string]string{"TempTable": "temptable_max_ram", "MEMORY": "tmp_table_size"} {
		c := contextWith(engine)
		delete(c.Current, name)
		fitted(t, c, pool(), "5760")
	}

	for engine, want := range map[string]string{
		"TempTable": "the temporary table memory (temptable_max_ram)",
		"MEMORY":    "the temporary table memory (tmp_table_size, max_heap_table_size)",
	} {
		c := contextWith(engine)
		c.RAMRatio = 0.05
		if _, warnings := guardMemory(nil, c); !contains(warnings, want) {
			t.Errorf("%s: warnings = %v", engine, warnings)
		}
	}
}

func TestMySQLPool(t *testing.T) {
	const mib = 1 << 20
	cases := []struct {
		name, version, instances, source string
		readers                          string  // the default thread count of the server
		want, floor, ceil                float64 // MB
	}{
		{name: "8.0 below 1 GB", version: "8.0.46", instances: "1", want: 1000, floor: 896, ceil: 1024},
		// From 1 GB, 8.0 starts with 8 instances: 1 GB multiples.
		{name: "8.0 grows past 1 GB", version: "8.0.46", instances: "1", want: 1280, floor: 1024, ceil: 2048},
		{name: "8.0 with 8 instances shrinks", version: "8.0.46", instances: "8", want: 900, floor: 0, ceil: 1024},
		{name: "8.0 configured instances", version: "8.0.46", instances: "3", source: "COMMAND_LINE", want: 1280, floor: 1152, ceil: 1536},
		// 8.4 takes a quarter of the CPUs, at most half the chunks.
		{name: "8.4 with 8 CPUs", version: "8.4.13", instances: "1", source: "COMPILED", readers: "4", want: 1152, floor: 1024, ceil: 1280},
		{name: "8.4 with 4 CPUs", version: "8.4.13", instances: "1", readers: "4", want: 1152, floor: 1024, ceil: 1280},
		// Without thread counts nothing tells the CPUs: no size from 1 GB up,
		// and two instances refuse a smaller one.
		{name: "8.4 with unknown CPUs", version: "8.4.13", instances: "2", want: 1152, floor: 0, ceil: 0},
	}
	for _, c := range cases {
		settings := map[string]string{"innodb_buffer_pool_instances": c.instances, MySQLInstancesSource: cmp.Or(c.source, "COMPILED"),
			"innodb_buffer_pool_chunk_size": "134217728",
			MySQLSizeSource:                 "COMMAND_LINE", MySQLChunkSource: "COMPILED", MySQLPersistedRead: "yes"}
		if c.readers != "" {
			maps.Copy(settings, map[string]string{
				"innodb_read_io_threads": c.readers, MySQLReadIOSource: "COMPILED",
				"innodb_parallel_read_threads": "4", MySQLParallelSource: "COMPILED",
			})
		}
		pool := MySQLPool{Version: c.version, Setting: func(n string) string { return settings[n] }}
		if floor, ceil := pool.Floor(c.want*mib)/mib, pool.Ceil(c.want*mib)/mib; floor != c.floor || ceil != c.ceil {
			t.Errorf("%s: %v MB: floor %v ceil %v, want %v and %v", c.name, c.want, floor, ceil, c.floor, c.ceil)
		}
	}
}

// The 2x cap runs after the rule and can leave a size 8.0 would round up.
func TestMySQLPoolSizeAfterCap(t *testing.T) {
	contextWith := func(instances string) Context {
		c := mysqlContext(t)
		c.Version = "8.0.46"
		c.Current["innodb_buffer_pool_instances"] = Setting{Value: instances}
		return c
	}
	run := func(instances, current, proposed string) ([]recommend.Recommendation, []string) {
		return Apply([]recommend.Recommendation{rec("innodb_buffer_pool_size", current, proposed, "MB")}, contextWith(instances))
	}
	// Capped to 1280, which would become 2048.
	if out, _ := run("1", "640", "5120"); len(out) != 1 || out[0].Recommended != "1024" ||
		!contains(out[0].Notes, "rounded to a size the server keeps") {
		t.Errorf("increase: %+v", out)
	}
	// Capped to half of 6144, which is already a multiple.
	if out, _ := run("8", "6144", "1024"); len(out) != 1 || out[0].Recommended != "3072" {
		t.Errorf("reduction: %+v", out)
	}
	// Capped to half of 5120; rounding down would pass the cap, so round up.
	if out, _ := run("8", "5120", "1024"); len(out) != 1 || out[0].Recommended != "3072" {
		t.Errorf("reduction at the cap: %+v", out)
	}
	// Capped to 1152; no multiple of 1 GB lies between 576 and it.
	if out, warnings := run("1", "576", "5120"); len(out) != 1 || out[0].Recommended != "1024" {
		t.Errorf("increase: %+v %v", out, warnings)
	}
	if out, warnings := run("8", "1024", "1536"); len(out) != 0 || !contains(warnings, persist(1024, 128, 8)) {
		t.Errorf("nothing valid: %+v %v", out, warnings)
	}
}

// S2: with the MEMORY engine the temporary table increases are cut first.
func TestMySQLMemoryBudgetScalesTemporaryTablesFirst(t *testing.T) {
	contextWith := func(ramGB int64, pool string) Context {
		c := mysqlContext(t)
		c.Host.RAMBytes = ramGB << 30
		c.Current["internal_tmp_mem_storage_engine"] = Setting{Value: "MEMORY"}
		c.Current["innodb_buffer_pool_size"] = Setting{Value: pool, Unit: "B"}
		c.Current["tmp_table_size"] = Setting{Value: "16777216", Unit: "B"}
		c.Current["max_heap_table_size"] = Setting{Value: "16777216", Unit: "B"}
		return c
	}
	both := func() []recommend.Recommendation {
		return []recommend.Recommendation{
			rec("tmp_table_size", "16", "32", "MB"), rec("max_heap_table_size", "16", "32", "MB")}
	}
	// 4096 MB pool + 151 * (1.875 + 16) MB = 6795 MB, already over 6144.
	out, warnings := guardMemory(both(), contextWith(8, "4294967296"))
	if len(out) != 0 || !contains(warnings, "tmp_table_size: increase dropped") ||
		!contains(warnings, "max_heap_table_size: increase dropped") {
		t.Fatalf("nothing left: %+v, %v", out, warnings)
	}
	// 2048 MB pool leaves 151 * 25.25 MB: both are cut to 25 MB.
	out, warnings = guardMemory(both(), contextWith(8, "2147483648"))
	if len(out) != 2 || out[0].Recommended != "25" || out[1].Recommended != "25" || len(warnings) != 0 {
		t.Fatalf("cut: %+v, %v", out, warnings)
	}
	// They give way before the buffer pool does.
	recs := append(both(), rec("innodb_buffer_pool_size", "2048", "3584", "MB"))
	out, _ = guardMemory(recs, contextWith(8, "2147483648"))
	if len(out) != 1 || out[0].Knob != "innodb_buffer_pool_size" || out[0].Recommended != "3328" {
		t.Fatalf("order: %+v", out)
	}
}

// S4: the running count of 1 is not what my.cnf configured.
func TestMySQLPoolConfiguredInstancesBelow1GB(t *testing.T) {
	contextWith := func(version, current string) Context {
		c := mysqlContext(t)
		c.Version = version
		c.Current["innodb_buffer_pool_size"] = Setting{Value: current, Unit: "B"}
		c.Current["innodb_buffer_pool_instances"] = Setting{Value: "1"}
		c.Current[MySQLInstancesSource] = Setting{Value: "COMMAND_LINE"}
		return c
	}
	for _, version := range []string{"8.0.46", "8.4.13"} {
		out, _ := Apply([]recommend.Recommendation{rec("innodb_buffer_pool_size", "640", "2560", "MB")},
			contextWith(version, "671088640"))
		if len(out) != 1 || out[0].Recommended != "896" || !contains(out[0].Notes, "innodb_buffer_pool_instances") {
			t.Errorf("%s limited: %+v", version, out)
		}
		out, warnings := Apply([]recommend.Recommendation{rec("innodb_buffer_pool_size", "896", "2560", "MB")},
			contextWith(version, "939524096"))
		if len(out) != 0 || !contains(warnings, "innodb_buffer_pool_instances") {
			t.Errorf("%s blocked: %+v %v", version, out, warnings)
		}
	}
}

// S5: a chunk cut down at startup returns to 128 MB when the pool grows.
func TestMySQLPoolTruncatedChunk(t *testing.T) {
	const mib = 1 << 20
	for _, c := range []struct {
		instances, source string
		chunk             int
		want, floor, ceil float64
	}{
		// 96 MB chunks now, 128 MB at the next start: multiples of 384.
		// 96 MB itself is kept: startup cuts the chunk to fit it again.
		{instances: "1", chunk: 96, want: 192, floor: 96, ceil: 384},
		{instances: "1", chunk: 96, want: 800, floor: 768, ceil: 3072},
		// 16 * 96 MB now and 16 * 128 MB at the next start.
		{instances: "16", source: "COMMAND_LINE", chunk: 96, want: 3072, floor: 1536, ceil: 6144},
	} {
		settings := map[string]string{"innodb_buffer_pool_instances": c.instances, MySQLInstancesSource: cmp.Or(c.source, "COMPILED"), MySQLSizeSource: "COMMAND_LINE", MySQLPersistedRead: "yes",
			"innodb_buffer_pool_chunk_size": strconv.Itoa(c.chunk * mib), MySQLChunkSource: "COMPILED"}
		pool := MySQLPool{Version: "8.0.46", Setting: func(n string) string { return settings[n] }}
		if floor, ceil := pool.Floor(c.want*mib)/mib, pool.Ceil(c.want*mib)/mib; floor != c.floor || ceil != c.ceil {
			t.Errorf("%+v: floor %v ceil %v", c, floor, ceil)
		}
	}
}

// resting returns a high confidence recommendation whose evidence comes from
// the named statistics views.
func resting(knob string, sources ...string) recommend.Recommendation {
	r := rec(knob, "1", "2", "MB")
	for _, s := range sources {
		r.Evidence = append(r.Evidence, recommend.Evidence{Metric: s + ".x", Source: s})
	}
	return r
}

func TestSourceWindow(t *testing.T) {
	c := Context{Uptime: 72 * time.Hour, SourceWindows: map[string]time.Duration{
		"pg_stat_checkpointer": time.Hour,
		"pg_stat_wal":          48 * time.Hour,
	}}
	out, warnings := guardWindow([]recommend.Recommendation{
		resting("max_wal_size", "pg_stat_wal", "pg_stat_checkpointer"),
		resting("checkpoint_completion_target", "pg_stat_checkpointer"),
		resting("work_mem", "pg_stat_wal"),
		resting("effective_cache_size"),
	}, c)
	for i, want := range []recommend.Confidence{
		recommend.ConfidenceLow, recommend.ConfidenceLow, recommend.ConfidenceHigh, recommend.ConfidenceHigh,
	} {
		if out[i].Confidence != want {
			t.Errorf("%s: confidence = %s, want %s", out[i].Knob, out[i].Confidence, want)
		}
	}
	want := []string{"observation window of pg_stat_checkpointer is 1h0m0s, under 24h: confidence lowered to low"}
	if !slices.Equal(warnings, want) {
		t.Errorf("warnings = %q, want %q", warnings, want)
	}
}

func TestSourceWindowUnknownStart(t *testing.T) {
	const (
		high   = recommend.ConfidenceHigh
		medium = recommend.ConfidenceMedium
		low    = recommend.ConfidenceLow
		capped = "start of pg_stat_database statistics is unknown: confidence capped at medium"
		young  = "observation window of pg_stat_wal is 1h0m0s, under 24h: confidence lowered to low"
	)
	c := Context{Uptime: 72 * time.Hour, SourceWindows: map[string]time.Duration{
		"pg_stat_database": 0,
		"pg_stat_wal":      time.Hour,
	}}
	for _, tc := range []struct {
		name     string
		in, want recommend.Confidence
		sources  []string
		warnings []string
	}{
		{"high is capped", high, medium, []string{"pg_stat_database"}, []string{capped}},
		{"medium stays", medium, medium, []string{"pg_stat_database"}, []string{capped}},
		{"low is not raised", low, low, []string{"pg_stat_database"}, []string{capped}},
		{"not cited", high, high, nil, nil},
		{"unknown then young", high, low, []string{"pg_stat_database", "pg_stat_wal"}, []string{capped, young}},
		{"young then unknown", high, low, []string{"pg_stat_wal", "pg_stat_database"}, []string{young, capped}},
	} {
		r := resting("work_mem", tc.sources...)
		r.Confidence = tc.in
		out, warnings := guardWindow([]recommend.Recommendation{r}, c)
		if out[0].Confidence != tc.want {
			t.Errorf("%s: confidence = %s, want %s", tc.name, out[0].Confidence, tc.want)
		}
		if !slices.Equal(warnings, tc.warnings) {
			t.Errorf("%s: warnings = %q, want %q", tc.name, warnings, tc.warnings)
		}
	}
}

// A short or unknown server observation wins over the cap for unknown starts.
func TestYoungServerWithUnknownStart(t *testing.T) {
	unknown := map[string]time.Duration{"pg_stat_database": 0}
	for _, c := range []Context{
		{SourceWindows: unknown},
		{Uptime: time.Hour, SourceWindows: unknown},
		{Uptime: 72 * time.Hour, Window: time.Hour, SourceWindows: unknown},
	} {
		out, _ := guardWindow([]recommend.Recommendation{resting("work_mem", "pg_stat_database")}, c)
		if out[0].Confidence != recommend.ConfidenceLow {
			t.Errorf("%+v: confidence = %s", c, out[0].Confidence)
		}
	}
}

// The warning names whichever of the two periods is the short one.
func TestWindowWarningNamesTheLimit(t *testing.T) {
	for _, tc := range []struct {
		c    Context
		want string
	}{
		{Context{Uptime: time.Hour}, "server uptime is 1h0m0s, under 24h: confidence lowered to low"},
		{Context{Uptime: time.Hour, Window: 2 * time.Hour}, "server uptime is 1h0m0s, under 24h: confidence lowered to low"},
		{Context{Uptime: 100 * time.Hour, Window: time.Hour}, "observation window is 1h0m0s, under 24h: confidence lowered to low"},
		{Context{}, "server uptime is unknown, treated as under 24h: confidence lowered to low"},
		{Context{Window: time.Hour}, "server uptime is unknown, treated as under 24h: confidence lowered to low"},
	} {
		_, warnings := guardWindow(nil, tc.c)
		if !slices.Equal(warnings, []string{tc.want}) {
			t.Errorf("%+v: warnings = %q, want %q", tc.c, warnings, tc.want)
		}
	}
}

// Before PostgreSQL 17 an autovacuum worker uses at most 1 GB.
func TestMemoryBudgetWorkerCap(t *testing.T) {
	// 8 GB * 0.75 = 6144 MB, work_mem asks for more than what is left.
	for _, tc := range []struct {
		version, autovacuumMem, maintenanceMem, want string
	}{
		// (6144 - 128 - 3*1024) MB / 100 = 30146 kB.
		{"16.4", "2097152", "65536", "30146"},
		{"16.4", "-1", "2097152", "30146"},
		// (6144 - 128 - 3*2048) MB is below zero: the increase is dropped.
		{"17.2", "2097152", "65536", ""},
		{"17.2", "-1", "2097152", ""},
		{"", "2097152", "65536", ""},
	} {
		c := testContext(t)
		c.Version = tc.version
		c.Current["autovacuum_work_mem"] = Setting{Value: tc.autovacuumMem, Unit: "kB"}
		c.Current["maintenance_work_mem"] = Setting{Value: tc.maintenanceMem, Unit: "kB"}
		out, _ := guardMemory([]recommend.Recommendation{rec("work_mem", "4096", "65536", "kB")}, c)
		var got string
		if len(out) == 1 {
			got = out[0].Recommended
		}
		if got != tc.want {
			t.Errorf("%+v: work_mem = %q, want %q", tc, got, tc.want)
		}
	}
}

// An increase of maintenance_work_mem counts only up to the cap: above it,
// it costs nothing more.
func TestMemoryBudgetWorkerCapWeight(t *testing.T) {
	grow := func(current, workMemKB string) (string, int) {
		c := testContext(t)
		c.Current["maintenance_work_mem"] = Setting{Value: current, Unit: "kB"}
		c.Current["work_mem"] = Setting{Value: workMemKB, Unit: "kB"}
		out, warnings := guardMemory([]recommend.Recommendation{rec("maintenance_work_mem", "64", "2047", "MB")}, c)
		if len(out) != 1 {
			return "", len(warnings)
		}
		return out[0].Recommended, len(warnings)
	}
	// 128 + 100*20 + 3*1024 = 5200 MB fits in 6144 MB.
	if got, warnings := grow("65536", "20480"); got != "2047" || warnings != 0 {
		t.Errorf("fits: %q, %d warnings", got, warnings)
	}
	// 128 + 100*40 = 4128 MB leaves 672 MB for each of the 3 workers.
	if got, _ := grow("65536", "40960"); got != "672" {
		t.Errorf("scaled below the cap: %q, want 672", got)
	}
	// Already at the cap, so more costs nothing even over budget.
	if got, _ := grow("1048576", "61440"); got != "2047" {
		t.Errorf("at the cap: %q, want 2047", got)
	}
}

func TestMemoryBudgetWarningNamesTheExcess(t *testing.T) {
	review := func(set map[string]string) string {
		c := testContext(t)
		c.Version = "17.2"
		c.Current["autovacuum_work_mem"] = Setting{Value: "-1", Unit: "kB"}
		for name, value := range set {
			c.Current[name] = Setting{Value: value, Unit: c.Current[name].Unit}
		}
		_, warnings := guardMemory(nil, c)
		_, names, _ := strings.Cut(strings.Join(warnings, "\n"), "; review ")
		return names
	}
	for _, tc := range []struct {
		name string
		set  map[string]string
		want string
	}{
		// 128 + 400 + 8*1024 MB.
		{"autovacuum_work_mem", map[string]string{"autovacuum_work_mem": "1048576", "autovacuum_max_workers": "8"},
			"autovacuum_max_workers and autovacuum_work_mem (8192 MB)"},
		{"maintenance_work_mem", map[string]string{"maintenance_work_mem": "2097152", "autovacuum_max_workers": "4"},
			"autovacuum_max_workers and maintenance_work_mem (8192 MB)"},
		{"work_mem", map[string]string{"work_mem": "102400"},
			"max_connections and work_mem (10000 MB)"},
		// No single term covers the excess: 4096 + 3200 + 3072 MB.
		{"several", map[string]string{"shared_buffers": "524288", "work_mem": "32768", "autovacuum_work_mem": "1048576"},
			"shared_buffers (4096 MB), max_connections and work_mem (3200 MB), " +
				"autovacuum_max_workers and autovacuum_work_mem (3072 MB)"},
		// 128 + 6000 + 192 MB: a small term that alone covers the excess counts.
		{"small but enough", map[string]string{"work_mem": "61440"},
			"max_connections and work_mem (6000 MB), autovacuum_max_workers and maintenance_work_mem (192 MB)"},
	} {
		if got := review(tc.set); got != tc.want {
			t.Errorf("%s: review %q, want %q", tc.name, got, tc.want)
		}
	}
}

// With autovacuum_work_mem set, maintenance_work_mem is not in the budget, so
// work_mem being over it alone does not drop the increase.
func TestMemoryBudgetKeepsMaintenanceWorkMem(t *testing.T) {
	c := testContext(t)
	c.Current["autovacuum_work_mem"] = Setting{Value: "65536", Unit: "kB"}
	c.Current["work_mem"] = Setting{Value: "102400", Unit: "kB"} // 100*100 MB
	out, _ := guardMemory([]recommend.Recommendation{rec("maintenance_work_mem", "64", "512", "MB")}, c)
	if len(out) != 1 || out[0].Recommended != "512" || len(out[0].Notes) != 0 {
		t.Fatalf("out = %+v", out)
	}
}

// Autovacuum workers use autovacuum_work_mem instead of maintenance_work_mem
// when it is set.
func TestMemoryBudgetAutovacuumWorkMem(t *testing.T) {
	withAutovacuumMem := func(kB string) Context {
		c := testContext(t)
		c.Current["autovacuum_work_mem"] = Setting{Value: kB, Unit: "kB"}
		return c
	}
	workMem := func() []recommend.Recommendation {
		return []recommend.Recommendation{rec("work_mem", "4096", "65536", "kB")}
	}
	// 8 GB * 0.75 = 6144 MB. With 1 GB per autovacuum worker:
	// (6144 - 128 - 3*1024) MB / 100 = 30146 kB.
	out, _ := guardMemory(workMem(), withAutovacuumMem("1048576"))
	if len(out) != 1 || out[0].Recommended != "30146" {
		t.Errorf("set: out = %+v", out)
	}
	// -1 means maintenance_work_mem: (6144 - 128 - 3*64) MB / 100 = 59637 kB.
	out, _ = guardMemory(workMem(), withAutovacuumMem("-1"))
	if len(out) != 1 || out[0].Recommended != "59637" {
		t.Errorf("unset: out = %+v", out)
	}
	// maintenance_work_mem then no longer adds up once per worker.
	c := withAutovacuumMem("65536")
	out, warnings := guardMemory([]recommend.Recommendation{rec("maintenance_work_mem", "64", "2047", "MB")}, c)
	if len(out) != 1 || out[0].Recommended != "2047" || len(warnings) != 0 {
		t.Errorf("maintenance_work_mem: out = %+v, warnings = %v", out, warnings)
	}
	// More workers cost autovacuum_work_mem each.
	out, _ = guardMemory([]recommend.Recommendation{rec("autovacuum_max_workers", "3", "10", "")}, withAutovacuumMem("1048576"))
	if len(out) != 1 || out[0].Recommended != "5" {
		t.Errorf("workers: out = %+v", out)
	}
}

// The server allocates key_buffer_size once, whatever the temporary table
// engine, so it takes from the room of the buffer pool.
func TestMySQLMemoryBudgetKeyBuffer(t *testing.T) {
	contextWith := func(engine, keyBuffer string) Context {
		c := oneInstance(mysqlContext(t))
		c.Current["internal_tmp_mem_storage_engine"] = Setting{Value: engine}
		c.Current["temptable_max_ram"] = Setting{Value: "1073741824", Unit: "B"}
		c.Current["tmp_table_size"] = Setting{Value: "16777216", Unit: "B"}
		c.Current["max_heap_table_size"] = Setting{Value: "16777216", Unit: "B"}
		if keyBuffer != "" {
			c.Current["key_buffer_size"] = Setting{Value: keyBuffer, Unit: "B"}
		}
		return c
	}
	pool := func() []recommend.Recommendation {
		return []recommend.Recommendation{rec("innodb_buffer_pool_size", "128", "6144", "MB")}
	}
	// 6144 MB - 283 MB of session buffers - 1024 MB or 151 * 16 MB of
	// temporary tables, then less 512 MB of key buffer.
	for engine, want := range map[string][2]string{"TempTable": {"4736", "4224"}, "MEMORY": {"3328", "2816"}} {
		for keyBuffer, size := range map[string]string{"": want[0], "unreadable": want[0], "536870912": want[1]} {
			out, warnings := guardMemory(pool(), contextWith(engine, keyBuffer))
			if len(warnings) != 0 || len(out) != 1 || out[0].Recommended != size {
				t.Errorf("%s, key buffer %q: %+v %q, want %s", engine, keyBuffer, out, warnings, size)
			}
		}
	}

	// A key buffer of 5 GB leaves the pool no raise, and both warnings name it.
	tempKnobs := map[string]string{"TempTable": "temptable_max_ram", "MEMORY": "tmp_table_size, max_heap_table_size"}
	for engine, others := range map[string]string{
		"TempTable": "; max_connections times the session buffers takes 283 MB, temptable_max_ram 1024 MB " +
			"and key_buffer_size 5120 MB",
		"MEMORY": "; max_connections times the session buffers and in-memory temporary tables takes 2699 MB " +
			"and key_buffer_size 5120 MB",
	} {
		c := contextWith(engine, "5368709120")
		c.RAMRatio = 0.6
		out, warnings := guardMemory(pool(), c)
		dropped := "innodb_buffer_pool_size: increase dropped to keep memory within 0.6 of RAM" + others
		review := "; review max_connections, innodb_buffer_pool_size, key_buffer_size (5120 MB) and " +
			"the temporary table memory (" + tempKnobs[engine] + ")"
		if len(out) != 0 || len(warnings) != 2 || warnings[0] != dropped ||
			!strings.HasSuffix(warnings[1], review) {
			t.Errorf("%s: %+v %q, want %q and a warning ending %q", engine, out, warnings, dropped, review)
		}
	}

	// A key buffer of 256 KB is counted: the pool loses a chunk where the rest
	// of the budget just fits 4736 MB. It would print as 0 MB, so it is not named.
	for keyBuffer, size := range map[string]string{"": "4736", "262144": "4608"} {
		c := contextWith("TempTable", keyBuffer)
		value := func(name string) float64 {
			v, _ := amount(c.Current[name].Value, c.Current[name].Unit)
			return v
		}
		var session float64
		for _, name := range mysqlSessionBuffers {
			session += value(name)
		}
		c.RAMRatio = 1
		c.Host.RAMBytes = int64(4736<<20 + value("max_connections")*session + value("temptable_max_ram"))
		out, warnings := guardMemory(pool(), c)
		if len(warnings) != 0 || len(out) != 1 || out[0].Recommended != size {
			t.Errorf("just fitting, key buffer %q: %+v %q, want %s", keyBuffer, out, warnings, size)
		}
	}

	// A key buffer that is off, unread or under half a MB is not named.
	for _, keyBuffer := range []string{"", "0", "262144"} {
		c := contextWith("TempTable", keyBuffer)
		c.RAMRatio = 0.05
		if _, warnings := guardMemory(pool(), c); len(warnings) != 2 || contains(warnings, "key_buffer_size") {
			t.Errorf("key buffer %q: %q", keyBuffer, warnings)
		}
	}
}

// A pool that shows more than it holds may be that large after the next start,
// so the budget counts what is shown unless the pool is being lowered.
func TestMySQLMemoryBudgetPoolShownAboveHeld(t *testing.T) {
	// 6144 MB budget; 1000 connections take 1875 MB.
	connections := func() recommend.Recommendation { return rec("max_connections", "151", "1000", "") }
	pool := func(from, to string) recommend.Recommendation {
		return rec("innodb_buffer_pool_size", from, to, "MB")
	}
	for name, c := range map[string]struct {
		held, shown string
		recs        []recommend.Recommendation
		raised      bool // max_connections keeps its raise
	}{
		"shown as held": {"134217728", "", []recommend.Recommendation{connections()}, true},
		"not changed":   {"134217728", "5767168000", []recommend.Recommendation{connections()}, false},
		"raise dropped": {"134217728", "5767168000",
			[]recommend.Recommendation{pool("128", "8192"), connections()}, false},
		"raise below what is shown": {"134217728", "5767168000",
			[]recommend.Recommendation{pool("128", "1024"), connections()}, false},
		"lowered": {"6442450944", "7516192768",
			[]recommend.Recommendation{pool("6144", "4096"), connections()}, true},
	} {
		ctx := oneInstance(mysqlContext(t))
		ctx.Current["innodb_buffer_pool_size"] = Setting{Value: c.held, Unit: "B"}
		if c.shown != "" {
			ctx.Current[MySQLPoolShown] = Setting{Value: c.shown, Unit: "B"}
		}
		out, warnings := guardMemory(c.recs, ctx)
		raised := slices.ContainsFunc(out, func(r recommend.Recommendation) bool {
			return r.Knob == "max_connections" && r.Recommended == "1000"
		})
		if raised != c.raised {
			t.Errorf("%s: %+v, %q", name, out, warnings)
		}
	}
}

// The size shown does not limit a raise: once the pool has the new size, the
// one shown is gone. Only what the other settings leave does.
func TestMySQLPoolRaiseNotCutForTheSizeShown(t *testing.T) {
	// 6144 MB budget, of which the other settings leave the pool about 4837 MB.
	for name, c := range map[string]struct {
		shownMB, proposed int
		want              string // no note about the budget unless it was cut
		cut               bool
	}{
		"fits":              {5500, 1024, "1024", false},
		"does not fit":      {5500, 5120, "4736", true},
		"nothing else said": {0, 5120, "4736", true},
	} {
		ctx := oneInstance(mysqlContext(t))
		ctx.Current["innodb_buffer_pool_size"] = Setting{Value: strconv.Itoa(512 << 20), Unit: "B"}
		ctx.Current["temptable_max_ram"] = Setting{Value: strconv.Itoa(1 << 30), Unit: "B"}
		if c.shownMB > 0 {
			ctx.Current[MySQLPoolShown] = Setting{Value: strconv.Itoa(c.shownMB << 20), Unit: "B"}
		}
		out, warnings := guardMemoryMySQL([]recommend.Recommendation{
			rec("innodb_buffer_pool_size", "512", strconv.Itoa(c.proposed), "MB")}, ctx)
		t.Logf("%s: %+v %q", name, out, warnings)
		if len(out) != 1 || out[0].Recommended != c.want ||
			contains(out[0].Notes, "reduced to keep memory") != c.cut {
			t.Errorf("%s: %+v, %q", name, out, warnings)
		}
		// What is shown still counts for the rest, and the warning says so.
		if got := contains(warnings, "counting the 5500 MB that innodb_buffer_pool_size shows"); got != (c.shownMB > 0) {
			t.Errorf("%s: %q", name, warnings)
		}
	}
}
