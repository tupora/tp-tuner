// SPDX-License-Identifier: FSL-1.1-ALv2

package mysql

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tupora/tp-tuner/internal/engine"
	"github.com/tupora/tp-tuner/internal/recommend"
	"github.com/tupora/tp-tuner/internal/rules"
	"github.com/tupora/tp-tuner/internal/safety"
)

// historyInput is the fixture as a history reports it: the counters are deltas
// over covered, the last sample was just taken and there are no Windows.
func historyInput(t *testing.T, covered time.Duration) rules.Input {
	t.Helper()
	in := fixture(t)
	in.Snapshot.Covered, in.Snapshot.Window = covered, covered
	in.Snapshot.From = in.Snapshot.CollectedAt.Add(-covered)
	return in
}

func evidenceOf(rec recommend.Recommendation) map[string]recommend.Evidence {
	out := map[string]recommend.Evidence{}
	for _, e := range rec.Evidence {
		out[e.Metric] = e
	}
	return out
}

func TestRedoLogDividesByTheCountersSpan(t *testing.T) {
	const knob = "innodb_redo_log_capacity"
	// 1 GiB written in the hour the history covers, on a server up for 72.
	in := historyInput(t, time.Hour)
	setMetrics(&in, map[string]float64{"status.Innodb_os_log_written": 1 << 30})
	if got := run(t, in)[knob]; got.Recommended != "1024" {
		t.Errorf("history: %+v", got)
	}
	// Under a minute covered says nothing, however long the server has run.
	in = historyInput(t, 59*time.Second)
	if got, ok := run(t, in)[knob]; ok {
		t.Errorf("59s: %+v", got)
	}
}

func TestEvidenceWindows(t *testing.T) {
	in := historyInput(t, 2*time.Hour)
	setMetrics(&in, map[string]float64{
		"statement_digests.sum_created_tmp_disk_tables": 7,
		"status.Uptime_since_flush_status":              259200,
	})
	windows := func(in rules.Input) map[string]string {
		out := map[string]string{}
		for _, r := range rules.Run(Name, in) {
			for _, e := range r.Evidence {
				out[e.Metric] = e.Window
			}
		}
		return out
	}
	want := map[string]string{
		"status.Threads_created":                        "delta over 2h0m0s",
		"status.Open_tables":                            "current",
		"status.Innodb_buffer_pool_pages_free":          "current",
		"statement_digests.sum_created_tmp_disk_tables": "current",
		"status.Max_used_connections":                   "since server start 72h0m0s ago",
	}
	got := windows(in)
	for name, window := range want {
		if got[name] != window {
			t.Errorf("%s has window %q, want %q", name, got[name], window)
		}
	}
	setMetrics(&in, map[string]float64{"status.Uptime_since_flush_status": 3600})
	if got := windows(in)["status.Max_used_connections"]; got != "since statistics reset 1h0m0s ago" {
		t.Errorf("flushed peak has window %q", got)
	}
}

// guarded runs the rules and the window guard as recommend does for a history.
func guarded(t *testing.T, in rules.Input) (map[string]recommend.Recommendation, string) {
	t.Helper()
	recs, warnings := safety.Apply(rules.Run(Name, in), safety.Context{
		Catalog: in.Catalog, Version: in.Version, Host: in.HostInfo,
		Uptime: max(in.Snapshot.Uptime, safety.MinWindow), Window: in.Snapshot.Covered,
		SourceWindows: rules.SourceWindows(Name, in),
	})
	out := map[string]recommend.Recommendation{}
	for _, r := range recs {
		out[r.Knob] = r
	}
	return out, strings.Join(warnings, "\n")
}

// A history has no Windows, so the peak's age must come from its metrics.
func TestPeakAgeInHistory(t *testing.T) {
	const knob = "max_connections"
	const warning = "observation window of Max_used_connections is 1h0m0s"
	young := map[string]func(*rules.Input){
		"flushed": metrics(map[string]float64{"status.Uptime_since_flush_status": 3600}),
		// The history reaches back beyond the restart.
		"restarted": func(in *rules.Input) { in.Snapshot.Uptime = time.Hour },
	}
	for name, edit := range young {
		in := historyInput(t, 48*time.Hour)
		edit(&in)
		recs, warnings := guarded(t, in)
		if recs[knob].Confidence != recommend.ConfidenceLow || !strings.Contains(warnings, warning) {
			t.Errorf("%s: %+v, warnings %q", name, recs[knob], warnings)
		}
		// A young peak does not show that a large limit is barely used.
		set(&in, knob, "1000")
		setMetrics(&in, map[string]float64{"status.Max_used_connections": 100})
		if got, ok := run(t, in)[knob]; ok {
			t.Errorf("%s: lowered: %+v", name, got)
		}
	}
	recs, warnings := guarded(t, historyInput(t, 48*time.Hour))
	if recs[knob].Confidence != recommend.ConfidenceMedium || strings.Contains(warnings, "Max_used_connections") {
		t.Errorf("old peak: %+v, warnings %q", recs[knob], warnings)
	}
}

// A counter a history left out is unknown, not zero.
func TestMissingCounterIsUnknown(t *testing.T) {
	for knob, names := range map[string][]string{
		"thread_cache_size": {"status.Threads_created", "status.Connections", "status.Max_used_connections"},
		"table_open_cache": {"status.Table_open_cache_misses", "status.Table_open_cache_hits",
			"status.Table_open_cache_overflows", "status.Open_tables"},
		"tmp_table_size":           {"status.Created_tmp_disk_tables", "status.Created_tmp_tables"},
		"innodb_redo_log_capacity": {"status.Innodb_os_log_written"},
		"max_connections":          {"status.Max_used_connections"},
	} {
		for _, name := range names {
			in := fixture(t)
			// Without the hits, every lookup would look like a miss.
			setMetrics(&in, map[string]float64{"status.Table_open_cache_misses": 9000,
				"status.Threads_created": 9000, "status.Created_tmp_disk_tables": 1500})
			if _, ok := run(t, in)[knob]; !ok {
				t.Fatalf("%s: no recommendation to begin with", knob)
			}
			delete(in.Snapshot.Metrics, name)
			if got, ok := run(t, in)[knob]; ok {
				t.Errorf("%s without %s: %+v", knob, name, got)
			}
		}
	}
}

func TestOpenFilesWarning(t *testing.T) {
	for files, warns := range map[string]bool{"961": true, "5000": false} {
		for name, in := range map[string]rules.Input{"live": fixture(t), "history": historyInput(t, time.Hour)} {
			set(&in, "open_files_limit", files)
			setMetrics(&in, map[string]float64{"status.Max_used_connections": 150})
			got := strings.Join(rules.Warnings(Name, in), "\n")
			if strings.Contains(got, "max_connections: no raise, open_files_limit") != warns {
				t.Errorf("%s, open_files_limit %s: warnings = %q", name, files, got)
			}
		}
	}
}

var serverNow = time.Date(2026, 1, 4, 0, 0, 0, 0, time.UTC)

// report reads a server as recommend does and returns the data the rules get.
func report(t *testing.T, edit func(*canned)) rules.Input {
	t.Helper()
	q := server("8.4.3")
	// Later rows win: a global value that is not the default.
	q.results[variablesSQL] = append(q.results[variablesSQL], variable("tmp_table_size", "33554432"))
	// Half of the temporary tables since server start went to disk.
	q.results[statusSQL] = append(q.results[statusSQL],
		variable("Created_tmp_tables", "1000"), variable("Created_tmp_disk_tables", "500"))
	edit(q)
	a := adapter(q)
	a.now = func() time.Time { return serverNow }
	conf, err := a.CurrentConfig(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	snap, err := a.Collect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	// A stored sample must not carry warnings about settings as they were.
	if len(snap.Warnings) != 0 {
		t.Errorf("Collect warnings = %q", snap.Warnings)
	}
	return rules.Input{Version: "8.4.3", Snapshot: snap, Config: conf}
}

func aged(age any) func(*canned) {
	return func(q *canned) { q.results[variableAgesSQL] = rows{{"name": "tmp_table_size", "age": age}} }
}

func TestHeldBackWarnings(t *testing.T) {
	warnings := func(edit func(*canned)) string {
		return strings.Join(rules.Warnings(Name, report(t, edit)), "\n")
	}
	got := warnings(aged(int64(7200)))
	if !strings.Contains(got, "tmp_table_size: set (GLOBAL or SESSION) 2h0m0s ago, after the statistics began") {
		t.Errorf("warnings = %q", got)
	}
	// Long enough ago for the ratio to stand on its own.
	if got := warnings(aged(int64(200000))); got != "" {
		t.Errorf("old change: warnings = %q", got)
	}
	// The measured ratio calls for nothing, so there is nothing to hold back.
	healthy := func(q *canned) {
		aged(int64(1))(q)
		q.results[statusSQL] = append(q.results[statusSQL], variable("Created_tmp_disk_tables", "50"))
	}
	if got := warnings(healthy); got != "" {
		t.Errorf("healthy ratio: warnings = %q", got)
	}
	// Everything spilled, but an immediate second run has seen nothing yet.
	allBad := func(q *canned) {
		aged(int64(1))(q)
		q.results[statusSQL] = append(q.results[statusSQL], variable("Created_tmp_disk_tables", "1000"))
	}
	if got := warnings(allBad); !strings.Contains(got, "tmp_table_size: set (GLOBAL or SESSION) 1s ago") {
		t.Errorf("all bad: warnings = %q", got)
	}
	caches := func(q *canned) {
		q.results[variableAgesSQL] = rows{{"name": "thread_cache_size", "age": int64(60)},
			{"name": "table_open_cache", "age": int64(60)}}
		q.results[variablesSQL] = append(q.results[variablesSQL], variable("table_open_cache", "100"))
		for name, v := range map[string]string{"Connections": "1000", "Threads_created": "900",
			"Max_used_connections": "10", "Table_open_cache_overflows": "5", "Table_open_cache_misses": "500",
			"Table_open_cache_hits": "500", "Open_tables": "100"} {
			q.results[statusSQL] = append(q.results[statusSQL], variable(name, v))
		}
	}
	got = warnings(caches)
	for _, want := range []string{"thread_cache_size: set 1m0s ago", "table_open_cache: set 1m0s ago"} {
		if !strings.Contains(got, want) {
			t.Errorf("warnings = %q, want %q", got, want)
		}
	}
	// Loaded at startup, from mysqld-auto.cnf (set before the server started)
	// or from an option file (no time of its own).
	for _, age := range []any{int64(259300), int64(259199), nil} {
		if got := warnings(aged(age)); got != "" {
			t.Errorf("age %v: warnings = %q", age, got)
		}
	}
	if got := warnings(func(q *canned) { q.errs[variableAgesSQL] = errors.New("denied") }); got != "" {
		t.Errorf("unreadable: warnings = %q", got)
	}
}

func TestCurrentConfigChangeTimes(t *testing.T) {
	const tmp = "tmp_table_size" + changedAtSuffix
	for name, c := range map[string]struct {
		age     any
		want    time.Time
		context string
	}{
		"set":         {"90.500000", serverNow.Add(-90500 * time.Millisecond), "1m31s"},
		"option file": {nil, serverNow.Add(-72 * time.Hour), "72h0m0s"},
	} {
		got := report(t, aged(c.age)).Config.Settings[tmp]
		want := engine.Setting{Value: c.want.Format(time.RFC3339Nano), Context: c.context}
		if got != want {
			t.Errorf("%s: %+v, want %+v", name, got, want)
		}
	}
	unreadable := report(t, func(q *canned) { q.errs[variableAgesSQL] = errors.New("denied") })
	if got, ok := unreadable.Config.Settings[tmp]; ok {
		t.Errorf("unreadable: %+v", got)
	}
}

// SET SESSION from any connection moves SET_TIME, which must not silence the
// rule while the global value is still the default.
func TestSessionSetIsNotAChange(t *testing.T) {
	in := report(t, func(q *canned) {
		aged(int64(1))(q)
		q.results[variablesSQL] = append(q.results[variablesSQL], variable("tmp_table_size", "16777216"))
	})
	if _, ok := in.Config.Settings["tmp_table_size"+changedAtSuffix]; ok {
		t.Error("marked as changed")
	}
	if got := rules.Warnings(Name, in); len(got) != 0 {
		t.Errorf("warnings = %q", got)
	}
}

// The same change is old news to one view and too new for another.
func TestChangeIsJudgedByTheViewReported(t *testing.T) {
	const knob = "tmp_table_size"
	// Set an hour before the fixture's last sample.
	for name, c := range map[string]struct {
		covered, sinceLast time.Duration
		recommended        bool
	}{
		"all before the last hour": {48 * time.Hour, 0, false},
		"all since the change":     {30 * time.Minute, 0, true},
		"set after the last one":   {30 * time.Minute, 2 * time.Hour, false},
	} {
		in := historyInput(t, c.covered)
		in.Snapshot.CollectedAt = in.Snapshot.CollectedAt.Add(-c.sinceLast)
		in.Snapshot.From = in.Snapshot.CollectedAt.Add(-c.covered)
		changedAt := fixture(t).Snapshot.CollectedAt.Add(-time.Hour)
		setChanged(&in, knob, in.Snapshot.CollectedAt.Sub(changedAt))
		_, ok := run(t, in)[knob]
		warned := strings.Contains(strings.Join(rules.Warnings(Name, in), "\n"), "tmp_table_size: set")
		if ok != c.recommended || warned == c.recommended {
			t.Errorf("%s: recommended %v, warned %v", name, ok, warned)
		}
	}
}

func TestRedoCapacityIsReadLive(t *testing.T) {
	const name = "status.Innodb_redo_log_capacity_resized"
	q := server("8.4.3")
	q.results[redoCapacitySQL] = rows{variable("Innodb_redo_log_capacity_resized", "8589934592")}
	c, err := adapter(q).CurrentConfig(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if want := (engine.Setting{Value: "8589934592", Unit: "B"}); c.Settings[name] != want {
		t.Fatalf("%s = %+v", name, c.Settings[name])
	}
	// The log was enlarged after the last sample of a history.
	in := historyInput(t, time.Hour)
	setMetrics(&in, map[string]float64{"status.Innodb_os_log_written": 1 << 30, name: 100 * mib})
	set(&in, name, "8589934592")
	if got, ok := run(t, in)["innodb_redo_log_capacity"]; ok {
		t.Errorf("raised from an old sample: %+v", got)
	}
	in.Config.Settings[name] = engine.Setting{Value: "536870912"}
	got := run(t, in)["innodb_redo_log_capacity"]
	if e := evidenceOf(got)[name]; got.Current != "512" || e.Window != "current" {
		t.Errorf("%+v", got)
	}
	// Without it a log sized the older way could be shrunk.
	q.errs[redoCapacitySQL] = errors.New("boom")
	if _, err := adapter(q).CurrentConfig(context.Background()); err == nil ||
		!slices.Contains(strings.Split(err.Error(), ": "), "boom") {
		t.Errorf("err = %v", err)
	}
}

// The text for an unknown role must not speak of a group outside one.
func TestInspectUnknownRoleText(t *testing.T) {
	denied := errors.New("command denied")
	for group, want := range map[string]bool{"": false, "g": true} {
		q := server("8.4.3")
		q.results[variablesSQL] = append(q.results[variablesSQL], variable("group_replication_group_name", group))
		for _, query := range []string{replicationSQL, replicaStatusSQL, memberRoleSQL, digestsProbeSQL} {
			q.errs[query] = denied
		}
		res, err := adapter(q).Inspect(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		var all []string
		for _, p := range res.MissingPrivileges {
			all = append(all, p.Detail)
		}
		text := strings.Join(all, "\n")
		if strings.Contains(text, "group") != want || !strings.Contains(text, "whether the server is a replica") ||
			res.Topology.Role != roleUnknown {
			t.Errorf("group %q: role %s, details %q", group, res.Topology.Role, text)
		}
	}
}
