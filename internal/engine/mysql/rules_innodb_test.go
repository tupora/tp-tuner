// SPDX-License-Identifier: FSL-1.1-ALv2

package mysql

import (
	"errors"
	"maps"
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

// S1: 65% of 1536 MB is below 1 GB, which a running server with 8 instances
// refuses, but the pool is larger than RAM. The note says how to go on.
func TestBufferPoolLargerThanRAM(t *testing.T) {
	in := fixture(t)
	in.HostInfo.RAMBytes = 1536 << 20
	set(&in, "innodb_buffer_pool_size", "2147483648")
	set(&in, "innodb_buffer_pool_instances", "8")
	got := run(t, in)["innodb_buffer_pool_size"]
	if got.Recommended != "1024" || len(got.Notes) != 1 || !strings.Contains(got.Notes[0], "SET PERSIST_ONLY") {
		t.Fatalf("record = %+v", got)
	}

	// Started with 96 MB: multiples of 96 MB now, and of 128 MB later.
	in = fixture(t)
	in.HostInfo.RAMBytes = 512 << 20
	set(&in, "innodb_buffer_pool_size", "503316480")
	set(&in, "innodb_buffer_pool_chunk_size", "100663296")
	set(&in, safety.MySQLChunkSource, "COMPILED")
	got = run(t, in)["innodb_buffer_pool_size"]
	if got.Recommended != "384" || len(got.Notes) != 1 || !strings.Contains(got.Notes[0], "smallest") {
		t.Fatalf("record = %+v", got)
	}
}

// The rule passes its target on when the server keeps no such size, so that the
// guardrails can say why.
func TestBufferPoolHeldBack(t *testing.T) {
	const knob = "innodb_buffer_pool_size"
	pending := settings("innodb_buffer_pool_chunk_size"+safety.MySQLPending, "ON")
	small := func(edit ...func(*rules.Input)) func(*rules.Input) {
		return func(in *rules.Input) {
			in.HostInfo.RAMBytes = 1 << 30
			for _, e := range edit {
				e(in)
			}
		}
	}
	checkRules(t, []ruleCase{
		{name: "too small", knob: knob, want: "5248", edit: pending},
		{name: "too large", knob: knob, want: "5248", edit: func(in *rules.Input) {
			set(in, knob, "7516192768")
			pending(in)
		}},
		{name: "in range", knob: knob, edit: func(in *rules.Input) {
			set(in, knob, "4294967296")
			pending(in)
		}},
		// It fits below 1 GB, which only the guardrails can explain.
		{name: "too large for other CPUs", knob: knob, want: "1280", edit: func(in *rules.Input) {
			in.Version, in.HostInfo.CPUs, in.HostInfo.RAMBytes = "8.4.13", 16, 2<<30
			set(in, knob, "1879048192")
			set(in, safety.MySQLInstancesSource, "COMPILED")
			set(in, safety.MySQLChunkSource, "COMPILED")
		}},
		// 1 GB with 8 instances on a 1 GB host cannot shrink while running.
		{name: "refused", knob: knob, want: "640",
			edit: small(settings(knob, "1073741824"), settings("innodb_buffer_pool_instances", "8"))},
	})
}

func TestPoolSources(t *testing.T) {
	const chunk, instances = "innodb_buffer_pool_chunk_size", "innodb_buffer_pool_instances"
	row := func(name, column, value string) map[string]any { return map[string]any{"name": name, column: value} }
	for name, c := range map[string]struct {
		source    string // of the instances
		persisted rows
		want      string // the mark on the instances, which run as 4
	}{
		"default":                {"COMPILED", nil, ""},
		"option file":            {"COMMAND_LINE", nil, ""},
		"persisted and in use":   {"PERSISTED", rows{row(instances, "value", "4")}, ""},
		"persisted for later":    {"COMPILED", rows{row(instances, "value", "4")}, "ON"},
		"persisted over a file":  {"COMMAND_LINE", rows{row(instances, "value", "2")}, "ON"},
		"persisted another":      {"PERSISTED", rows{row(instances, "value", "2")}, safety.MySQLDiffers},
		"reset":                  {"PERSISTED", nil, "ON"},
		"0":                      {"PERSISTED", rows{row(instances, "value", "0")}, safety.MySQLAuto},
		"the other one is later": {"COMPILED", rows{row(chunk, "value", "268435456")}, ""},
	} {
		in := report(t, func(q *canned) {
			q.results[variablesSQL] = append(q.results[variablesSQL], variable(instances, "4"), variable(chunk, "134217728"))
			q.results[poolSourcesSQL] = rows{row(chunk, "source", "COMPILED"), row(instances, "source", c.source),
				row("innodb_buffer_pool_size", "source", "PERSISTED")}
			q.results[poolPersistedSQL] = c.persisted
		})
		got := in.Config.Settings
		if got[instances+safety.MySQLPending].Value != c.want || got[safety.MySQLInstancesSource].Value != c.source ||
			got[safety.MySQLPoolSizeSource].Value != "PERSISTED" {
			t.Errorf("%s: pending %q, source %q", name, got[instances+safety.MySQLPending].Value, got[safety.MySQLInstancesSource].Value)
		}
		if _, ok := got["innodb_buffer_pool_size"+safety.MySQLPending]; ok {
			t.Errorf("%s: the size itself is marked", name)
		}
		if later := got[chunk+safety.MySQLPending].Value; (later != "") != (name == "the other one is later") {
			t.Errorf("%s: chunk size pending %q", name, later)
		}
	}
	for _, name := range []string{"innodb_buffer_pool_size", chunk, instances} {
		if !strings.Contains(poolSourcesSQL, "'"+name+"'") {
			t.Errorf("the source of %s is not read", name)
		}
	}
	// Half of the answer would pass for all of it.
	for _, query := range []string{poolSourcesSQL, poolPersistedSQL} {
		in := report(t, func(q *canned) { q.errs[query] = errors.New("denied") })
		if got, ok := in.Config.Settings[safety.MySQLInstancesSource]; ok {
			t.Errorf("unreadable: %+v", got)
		}
	}
}

// The server adjusts some values at its start, which is no change to come.
func TestStartValue(t *testing.T) {
	const chunk, instances = "innodb_buffer_pool_chunk_size", "innodb_buffer_pool_instances"
	for _, c := range [][3]string{
		{instances, "100", "64"}, {instances, "8", "8"},
		{chunk, "100000000", "99614720"}, {chunk, "1500000", "1048576"}, {chunk, "134217728", "134217728"},
		{chunk, "odd", "odd"},
	} {
		if got := startValue(c[0], c[1]); got != c[2] {
			t.Errorf("%s = %s starts as %s, want %s", c[0], c[1], got, c[2])
		}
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

func TestRulesApplyFrom80(t *testing.T) {
	in := fixture(t)
	in.Version = "5.7.44"
	if got := run(t, in); len(got) != 0 {
		t.Fatalf("recommendations for 5.7: %+v", got)
	}
}
