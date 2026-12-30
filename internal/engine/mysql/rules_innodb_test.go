// SPDX-License-Identifier: FSL-1.1-ALv2

package mysql

import (
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tupora/tp-tuner/internal/engine"
	"github.com/tupora/tp-tuner/internal/hostinfo"
	"github.com/tupora/tp-tuner/internal/knobs"
	"github.com/tupora/tp-tuner/internal/recommend"
	"github.com/tupora/tp-tuner/internal/rules"
	"github.com/tupora/tp-tuner/internal/safety"
)

// fixture is a busy server with default settings on an 8 GB, 4 CPU SSD host.
// Every rule has something to say about it.
func fixture(t *testing.T) rules.Input {
	t.Helper()
	catalog, err := knobs.Load(Name)
	if err != nil {
		t.Fatal(err)
	}
	settings := map[string]engine.Setting{}
	for name, value := range map[string]string{
		"innodb_buffer_pool_size":         "134217728",
		"innodb_page_size":                "16384",
		"innodb_redo_log_capacity":        "104857600",
		"innodb_log_file_size":            "50331648",
		"innodb_log_files_in_group":       "2",
		"innodb_io_capacity":              "200",
		"innodb_io_capacity_max":          "2000",
		"max_connections":                 "151",
		"thread_cache_size":               "9",
		"table_open_cache":                "4000",
		"open_files_limit":                "1048576",
		"temptable_max_ram":               "1073741824",
		"tmp_table_size":                  "16777216",
		"internal_tmp_mem_storage_engine": "MEMORY",
		"max_heap_table_size":             "16777216",
	} {
		settings[name] = engine.Setting{Value: value}
	}
	for _, source := range []string{safety.MySQLSizeSource, safety.MySQLChunkSource, safety.MySQLInstancesSource} {
		settings[source] = engine.Setting{Value: "COMPILED"}
	}
	// The thread counts of a server with up to 9 CPUs.
	for name, source := range map[string]string{
		"innodb_read_io_threads":       safety.MySQLReadIOSource,
		"innodb_parallel_read_threads": safety.MySQLParallelSource,
	} {
		settings[name], settings[source] = engine.Setting{Value: "4"}, engine.Setting{Value: "COMPILED"}
	}
	settings[safety.MySQLPersistedRead] = engine.Setting{Value: "yes"}
	for _, name := range byteVariables {
		if s, ok := settings[name]; ok {
			s.Unit = "B"
			settings[name] = s
		}
	}
	return rules.Input{
		Version: "8.0.36",
		Snapshot: engine.Snapshot{
			CollectedAt: time.Date(2026, 1, 4, 0, 0, 0, 0, time.UTC),
			Uptime:      72 * time.Hour,
			Metrics: map[string]float64{
				"status.Innodb_buffer_pool_read_requests":  1_000_000,
				"status.Innodb_buffer_pool_reads":          50_000,
				"status.Innodb_buffer_pool_pages_free":     10,
				"status.Innodb_buffer_pool_pages_total":    8192,
				"status.Innodb_buffer_pool_pages_dirty":    100,
				"status.Innodb_buffer_pool_wait_free":      0,
				"status.Innodb_os_log_written":             72 << 30, // 1 GiB an hour
				"status.Max_used_connections":              140,
				"status.Connection_errors_max_connections": 0,
				"status.Connections":                       10_000,
				"status.Threads_created":                   2000,
				"status.Table_open_cache_overflows":        10,
				"status.Table_open_cache_misses":           500,
				"status.Table_open_cache_hits":             9500,
				"status.Open_tables":                       3900,
				"status.Created_tmp_tables":                2000,
				"status.Created_tmp_disk_tables":           600,
			},
		},
		Config:   engine.Config{Settings: settings},
		HostInfo: hostinfo.Info{RAMBytes: 8 << 30, CPUs: 4, Storage: hostinfo.StorageSSD},
		Catalog:  catalog,
		Profile:  rules.ProfileAuto,
	}
}

// set changes a setting, keeping its unit.
func set(in *rules.Input, name, value string) {
	in.Config = engine.Config{Settings: maps.Clone(in.Config.Settings)}
	s := in.Config.Settings[name]
	s.Value = value
	in.Config.Settings[name] = s
}

func setMetrics(in *rules.Input, metrics map[string]float64) {
	m := maps.Clone(in.Snapshot.Metrics)
	if m == nil {
		m = map[string]float64{}
	}
	maps.Copy(m, metrics)
	in.Snapshot.Metrics = m
}

// run evaluates the registered rules, checks every record is complete and
// returns them by knob.
func run(t *testing.T, in rules.Input) map[string]recommend.Recommendation {
	t.Helper()
	out := map[string]recommend.Recommendation{}
	for _, r := range rules.Run(Name, in) {
		if len(r.Evidence) == 0 || r.Confidence == "" || r.Risk == "" || r.ApplyMethod == "" || r.Reason == "" {
			t.Errorf("incomplete record: %+v", r)
		}
		for _, e := range r.Evidence {
			if e.Metric == "" || e.Value == "" || e.Window == "" {
				t.Errorf("%s: incomplete evidence %+v", r.Knob, e)
			}
		}
		if _, dup := out[r.Knob]; dup {
			t.Errorf("two recommendations for %s", r.Knob)
		}
		out[r.Knob] = r
	}
	return out
}

type ruleCase struct {
	name string
	edit func(*rules.Input)
	knob string
	want string // empty means no recommendation
	conf recommend.Confidence
}

func checkRules(t *testing.T, cases []ruleCase) {
	t.Helper()
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			in := fixture(t)
			if c.edit != nil {
				c.edit(&in)
			}
			got, ok := run(t, in)[c.knob]
			if got.Recommended != c.want || ok != (c.want != "") {
				t.Fatalf("%s = %q (present %v), want %q", c.knob, got.Recommended, ok, c.want)
			}
			if c.conf != "" && got.Confidence != c.conf {
				t.Errorf("confidence = %s, want %s", got.Confidence, c.conf)
			}
		})
	}
}

func metrics(m map[string]float64) func(*rules.Input) {
	return func(in *rules.Input) { setMetrics(in, m) }
}

func settings(name, value string) func(*rules.Input) {
	return func(in *rules.Input) { set(in, name, value) }
}

func version(v string) func(*rules.Input) {
	return func(in *rules.Input) { in.Version = v }
}

func storage(s string) func(*rules.Input) {
	return func(in *rules.Input) { in.HostInfo.Storage = s }
}

func TestBufferPoolRule(t *testing.T) {
	const knob = "innodb_buffer_pool_size"
	checkRules(t, []ruleCase{
		// 65% of 8 GB is 5248 MB, and 8.0 keeps multiples of 1 GB (8 chunks of 128 MB).
		{name: "too small with misses", knob: knob, want: "5120", conf: recommend.ConfidenceHigh},
		{name: "without stats", knob: knob, want: "5120", conf: recommend.ConfidenceLow,
			edit: func(in *rules.Input) { in.Snapshot.Metrics = nil }},
		{name: "good hit ratio", knob: knob, want: "5120", conf: recommend.ConfidenceMedium,
			edit: metrics(map[string]float64{"status.Innodb_buffer_pool_reads": 1})},
		{name: "waits for free pages", knob: knob, want: "5120", conf: recommend.ConfidenceHigh,
			edit: metrics(map[string]float64{"status.Innodb_buffer_pool_reads": 1, "status.Innodb_buffer_pool_wait_free": 3})},
		{name: "data already fits", knob: knob,
			edit: metrics(map[string]float64{"status.Innodb_buffer_pool_pages_free": 4000})},
		{name: "free pages but waits", knob: knob, want: "5120",
			edit: metrics(map[string]float64{"status.Innodb_buffer_pool_pages_free": 4000, "status.Innodb_buffer_pool_wait_free": 1})},
		{name: "in range", knob: knob, edit: settings(knob, "4294967296")},     // 4 GB
		{name: "above target", knob: knob, edit: settings(knob, "6442450944")}, // 6 GB, 75%
		{name: "too large", knob: knob, want: "5120", conf: recommend.ConfidenceMedium,
			edit: settings(knob, "7516192768")}, // 7 GB
		// Free pages spare a raise only: the memory is still needed elsewhere.
		{name: "too large with free pages", knob: knob, want: "5120", conf: recommend.ConfidenceMedium,
			edit: func(in *rules.Input) {
				settings(knob, "7516192768")(in)
				metrics(map[string]float64{"status.Innodb_buffer_pool_pages_free": 4096,
					"status.Innodb_buffer_pool_pages_total": 8192})(in)
			}},
		{name: "without RAM", knob: knob, edit: func(in *rules.Input) { in.HostInfo.RAMBytes = 0 }},
	})

	got := run(t, fixture(t))[knob]
	if got.Current != "128" || got.Unit != "MB" || got.RequiresRestart || got.ApplyMethod != recommend.ApplySetPersist {
		t.Errorf("record = %+v", got)
	}
	want := []string{"host.ram_mb", "buffer_pool_hit_ratio",
		"status.Innodb_buffer_pool_pages_free", "status.Innodb_buffer_pool_pages_total"}
	for i, e := range got.Evidence {
		if i >= len(want) || e.Metric != want[i] {
			t.Fatalf("evidence = %+v, want %v", got.Evidence, want)
		}
	}
	if len(got.Evidence) != len(want) || got.Evidence[1].Value != "0.95" {
		t.Fatalf("evidence = %+v", got.Evidence)
	}
}

// A history drops the page total when the server's misc count underflowed. The
// free pages may then be most of the pool.
func TestBufferPoolWithoutPageTotal(t *testing.T) {
	const knob = "innodb_buffer_pool_size"
	free := func(waits float64, total bool) func(*rules.Input) {
		return func(in *rules.Input) {
			setMetrics(in, map[string]float64{"status.Innodb_buffer_pool_pages_free": 4000,
				"status.Innodb_buffer_pool_wait_free": waits})
			if !total {
				delete(in.Snapshot.Metrics, "status.Innodb_buffer_pool_pages_total")
			}
		}
	}
	checkRules(t, []ruleCase{
		{name: "free pages of a known total", knob: knob, edit: free(0, true)},
		{name: "free pages without a total", knob: knob, edit: free(0, false)},
		{name: "waits without a total", knob: knob, want: "5120", edit: free(1, false)},
	})
}

func TestBufferPoolKeepsServerMultiple(t *testing.T) {
	const knob = "innodb_buffer_pool_size"
	small := func(edit ...func(*rules.Input)) func(*rules.Input) {
		return func(in *rules.Input) {
			in.HostInfo.RAMBytes = 2 << 30
			for _, e := range edit {
				e(in)
			}
		}
	}
	checkRules(t, []ruleCase{
		// 65% of 2 GB is 1280 MB, which 8.0 would turn into 2048 MB.
		{name: "8.0 increase", knob: knob, want: "1024", edit: small()},
		{name: "8.0 reduction", knob: knob, want: "1024",
			edit: small(settings(knob, "2147483648"), settings("innodb_buffer_pool_instances", "8"))},
		{name: "8.4 with 4 CPUs", knob: knob, want: "1280", edit: small(version("8.4.3"))},
		{name: "8.4 with 8 CPUs", knob: knob, want: "1280",
			edit: small(version("8.4.3"), func(in *rules.Input) { in.HostInfo.CPUs = 8 })},
		{name: "nothing valid above current", knob: knob,
			edit: small(settings(knob, "1073741824"), settings("innodb_buffer_pool_instances", "8"))},
	})
	in := fixture(t)
	small()(&in)
	if got := run(t, in)[knob]; len(got.Notes) != 1 || !strings.Contains(got.Notes[0], "rounded down from 1280 MB") {
		t.Errorf("notes = %v", got.Notes)
	}
}

// The catalog maximum must not turn a mild reduction into a drastic one.
func TestBufferPoolOnHugeHost(t *testing.T) {
	in := fixture(t)
	in.HostInfo.RAMBytes = 2 << 40
	set(&in, "innodb_buffer_pool_size", "1869169767219") // 85%
	// 65% of 2 TB, in multiples of 1 GB.
	if got := run(t, in)["innodb_buffer_pool_size"]; got.Recommended != "1362944" {
		t.Fatalf("record = %+v", got)
	}
}

// S1: 65% of 1536 MB has no size 8.0 keeps with 8 instances, but the pool is
// larger than RAM.
func TestBufferPoolLargerThanRAM(t *testing.T) {
	in := fixture(t)
	in.HostInfo.RAMBytes = 1536 << 20
	set(&in, "innodb_buffer_pool_size", "2147483648")
	set(&in, "innodb_buffer_pool_instances", "8")
	got := run(t, in)["innodb_buffer_pool_size"]
	if got.Recommended != "1024" || len(got.Notes) != 1 || !strings.Contains(got.Notes[0], "smallest") {
		t.Fatalf("record = %+v", got)
	}
}

func TestRedoLogRule(t *testing.T) {
	const capacity, fileSize = "innodb_redo_log_capacity", "innodb_log_file_size"
	near := metrics(map[string]float64{
		"innodb_metrics.log_lsn_checkpoint_age":     80,
		"innodb_metrics.log_max_modified_age_async": 100,
	})
	checkRules(t, []ruleCase{
		{name: "8.0.36", knob: capacity, want: "1024", conf: recommend.ConfidenceMedium},
		{name: "8.0.30", knob: capacity, want: "1024", edit: version("8.0.30")},
		{name: "8.4", knob: capacity, want: "1024", edit: version("8.4.3")},
		{name: "8.4 has no log file size", knob: fileSize, edit: version("8.4.3")},
		{name: "8.0.36 has no log file size", knob: fileSize},
		{name: "8.0.28 has no capacity", knob: capacity, edit: version("8.0.28")},
		// 1024 MB over 2 files.
		{name: "8.0.28 file size", knob: fileSize, want: "512", edit: version("8.0.28")},
		{name: "8.0.29 large enough", knob: fileSize,
			edit: func(in *rules.Input) { in.Version = "8.0.29"; set(in, fileSize, "536870912") }},
		{name: "checkpoint age high", knob: capacity, want: "1024", conf: recommend.ConfidenceHigh, edit: near},
		{name: "never shrinks", knob: capacity, edit: settings(capacity, "8589934592")},
		// The variable keeps its default when the legacy settings size the log.
		{name: "never shrinks the capacity in use", knob: capacity,
			edit: settings("status.Innodb_redo_log_capacity_resized", "8589934592")},
		{name: "close enough", knob: capacity, edit: settings(capacity, "1006632960")}, // 960 MB
		{name: "young server", knob: capacity,
			edit: func(in *rules.Input) { in.Snapshot.Uptime = 30 * time.Second }},
		{name: "no writes", knob: capacity, edit: metrics(map[string]float64{"status.Innodb_os_log_written": 0})},
		{name: "Aurora", knob: capacity, edit: settings("aurora_version", "3.05.2")},
		{name: "beyond the catalog maximum", knob: capacity, // never turns into a decrease
			edit: func(in *rules.Input) {
				set(in, capacity, "206158430208") // 192 GB
				setMetrics(in, map[string]float64{"status.Innodb_os_log_written": 300 * 72 << 30})
			}},
	})

	in := fixture(t)
	near(&in)
	got := run(t, in)[capacity]
	evidence := map[string]string{}
	for _, e := range got.Evidence {
		evidence[e.Metric] = e.Value
	}
	if got.Current != "100" || got.Unit != "MB" || got.RequiresRestart ||
		evidence["redo_bytes_per_hour"] != "1073741824" || evidence["status.Innodb_os_log_written"] == "" ||
		evidence["innodb_metrics.log_lsn_checkpoint_age"] != "80" {
		t.Errorf("record = %+v", got)
	}

	in = fixture(t)
	in.Version = "8.0.28"
	got = run(t, in)[fileSize]
	if got.Current != "48" || !got.RequiresRestart || got.ApplyMethod != recommend.ApplyMyCnf || len(got.Notes) != 1 {
		t.Errorf("record = %+v", got)
	}
}

// The variables are there from 8.0.30 and need no INNODB_METRICS counters.
func TestRedoLogCheckpointAge(t *testing.T) {
	const capacity, fileSize = "innodb_redo_log_capacity", "innodb_log_file_size"
	age := func(mb float64) func(*rules.Input) {
		return metrics(map[string]float64{
			"status.Innodb_redo_log_current_lsn":    1<<30 + mb*mib,
			"status.Innodb_redo_log_checkpoint_lsn": 1 << 30,
		})
	}
	checkRules(t, []ruleCase{
		// The capacity is 100 MB.
		{name: "above 60%", knob: capacity, want: "1024", conf: recommend.ConfidenceHigh, edit: age(70)},
		{name: "below 60%", knob: capacity, want: "1024", conf: recommend.ConfidenceMedium, edit: age(50)},
		{name: "against the capacity in use", knob: capacity, want: "1024", conf: recommend.ConfidenceMedium,
			edit: func(in *rules.Input) {
				age(70)(in)
				set(in, "status.Innodb_redo_log_capacity_resized", "536870912")
			}},
	})

	in := fixture(t)
	age(70)(&in)
	got := run(t, in)[capacity]
	last := got.Evidence[len(got.Evidence)-1]
	if last.Metric != "redo_checkpoint_age" || last.Value != "73400320" || !strings.Contains(got.Reason, "above 60%") {
		t.Errorf("record = %+v", got)
	}

	in.Version = "8.0.28"
	for _, e := range run(t, in)[fileSize].Evidence {
		if e.Metric == "redo_checkpoint_age" {
			t.Errorf("8.0.28 has no LSN status variables, evidence = %+v", e)
		}
	}
}

func TestIOCapacityRules(t *testing.T) {
	const io, burst = "innodb_io_capacity", "innodb_io_capacity_max"
	checkRules(t, []ruleCase{
		{name: "ssd", knob: io, want: "2000", conf: recommend.ConfidenceMedium},
		{name: "ssd max", knob: burst, want: "4000", conf: recommend.ConfidenceMedium},
		{name: "nvme", knob: io, want: "10000", edit: storage(hostinfo.StorageNVMe)},
		{name: "nvme max", knob: burst, want: "20000", edit: storage(hostinfo.StorageNVMe)},
		{name: "hdd default", knob: io, edit: storage(hostinfo.StorageHDD)},
		{name: "hdd max is not lowered", knob: burst, edit: storage(hostinfo.StorageHDD)},
		{name: "hdd too high", knob: io, want: "200",
			edit: func(in *rules.Input) { in.HostInfo.Storage = hostinfo.StorageHDD; set(in, io, "10000") }},
		{name: "already high", knob: io, edit: settings(io, "10000")},
		{name: "max already high", knob: burst, edit: settings(burst, "20000")},
		{name: "unknown storage", knob: io, edit: storage("")},
		{name: "unknown storage max", knob: burst, edit: storage("")},
		{name: "storage only", knob: io, want: "2000", conf: recommend.ConfidenceLow,
			edit: func(in *rules.Input) { in.Snapshot.Metrics = nil }},
		{name: "waits", knob: io, want: "2000", conf: recommend.ConfidenceHigh,
			edit: metrics(map[string]float64{"status.Innodb_buffer_pool_wait_free": 1})},
		{name: "dirty pages", knob: io, want: "2000", conf: recommend.ConfidenceHigh,
			edit: metrics(map[string]float64{"status.Innodb_buffer_pool_pages_dirty": 5000})},
	})

	got := run(t, fixture(t))[io]
	if got.Current != "200" || got.Unit != "" || got.Evidence[0].Metric != "host.storage" || len(got.Evidence) != 4 {
		t.Errorf("record = %+v", got)
	}
}

// A lower capacity would slow flushing that is already behind.
func TestIOCapacityNotLoweredWhileFlushingIsBehind(t *testing.T) {
	const io = "innodb_io_capacity"
	hdd := func(name string, value float64) func(*rules.Input) {
		return func(in *rules.Input) {
			in.HostInfo.Storage = hostinfo.StorageHDD
			set(in, io, "10000")
			setMetrics(in, map[string]float64{name: value})
		}
	}
	unknown := func(name string) func(*rules.Input) {
		return func(in *rules.Input) {
			hdd("status.Innodb_buffer_pool_wait_free", 0)(in)
			delete(in.Snapshot.Metrics, name)
		}
	}
	checkRules(t, []ruleCase{
		{name: "keeping up", knob: io, want: "200", edit: hdd("status.Innodb_buffer_pool_wait_free", 0)},
		{name: "waits", knob: io, edit: hdd("status.Innodb_buffer_pool_wait_free", 1)},
		{name: "dirty pages", knob: io, edit: hdd("status.Innodb_buffer_pool_pages_dirty", 5000)},
		{name: "waits unknown", knob: io, edit: unknown("status.Innodb_buffer_pool_wait_free")},
		{name: "dirty pages unknown", knob: io, edit: unknown("status.Innodb_buffer_pool_pages_dirty")},
		{name: "total pages unknown", knob: io, edit: unknown("status.Innodb_buffer_pool_pages_total")},
	})
}

// Aurora's storage is not InnoDB's, which has no flushing to pace there.
func TestIOCapacityNotOnAurora(t *testing.T) {
	aurora := settings("aurora_version", "3.05.2")
	checkRules(t, []ruleCase{
		{name: "capacity", knob: "innodb_io_capacity", edit: aurora},
		{name: "max", knob: "innodb_io_capacity_max", edit: aurora},
	})
}

func TestRulesApplyFrom80(t *testing.T) {
	in := fixture(t)
	in.Version = "5.7.44"
	if got := run(t, in); len(got) != 0 {
		t.Fatalf("recommendations for 5.7: %+v", got)
	}
}

// A size above the target is named in the note, as the guardrails may still
// change the recommended one.
func TestBufferPoolNoteNamesTheSizeAboveTarget(t *testing.T) {
	in := fixture(t)
	in.HostInfo.RAMBytes = 2560 * mib
	set(&in, "innodb_buffer_pool_size", "3221225472")
	set(&in, "innodb_buffer_pool_instances", "8")
	set(&in, safety.MySQLInstancesSource, "COMMAND_LINE")
	const want = "2048 MB is the smallest size the server keeps of at least half of RAM and 128 MB, above the 1664 MB target"
	recs := bufferPoolSize(in)
	if len(recs) != 1 || recs[0].Recommended != "2048" || !slices.Equal(recs[0].Notes, []string{want}) {
		t.Errorf("recs = %+v", recs)
	}
}
