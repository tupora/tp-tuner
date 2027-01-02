// SPDX-License-Identifier: FSL-1.1-ALv2

package mysql

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"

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
		// A redo log too small for the writes, for the level read beside them.
		"status.Innodb_os_log_written":          1 << 30,
		"status.Innodb_redo_log_current_lsn":    100,
		"status.Innodb_redo_log_checkpoint_lsn": 50,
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
		"redo_checkpoint_age":                           "current",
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
	const warning = "observation window of Max_used_connections is "
	young := map[string]struct {
		edit func(*rules.Input)
		age  string
	}{
		"flushed": {metrics(map[string]float64{"status.Uptime_since_flush_status": 3600}), "1h0m0s"},
		// Within this second, which is not an unknown start.
		"flushed just now": {metrics(map[string]float64{"status.Uptime_since_flush_status": 0}), "1s"},
		// The history reaches back beyond the restart.
		"restarted": {func(in *rules.Input) { in.Snapshot.Uptime = time.Hour }, "1h0m0s"},
	}
	for name, c := range young {
		in := historyInput(t, 48*time.Hour)
		c.edit(&in)
		recs, warnings := guarded(t, in)
		if recs[knob].Confidence != recommend.ConfidenceLow || !strings.Contains(warnings, warning+c.age) {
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

// The peak is from the whole uptime, so counters over part of it may well be
// smaller and still show churn. Those since server start include the warm-up.
func TestThreadCacheAgainstAnOlderPeak(t *testing.T) {
	for name, c := range map[string]struct {
		in   rules.Input
		want string
	}{
		"history": {historyInput(t, 24*time.Hour), "18"},
		"live":    {fixture(t), ""},
	} {
		in := c.in
		in.Snapshot.Uptime = 240 * time.Hour
		set(&in, "max_connections", "1000")
		setMetrics(&in, map[string]float64{"status.Max_used_connections": 500,
			"status.Connections": 2400, "status.Threads_created": 408})
		if got := run(t, in)["thread_cache_size"]; got.Recommended != c.want {
			t.Errorf("%s: %+v", name, got)
		}
		// The held-back warning reads the ratio the same way.
		setChanged(&in, "thread_cache_size", time.Minute)
		warned := strings.Contains(strings.Join(rules.Warnings(Name, in), "\n"), "thread_cache_size: set")
		if warned != (c.want != "") {
			t.Errorf("%s: warned %v", name, warned)
		}
	}
}

// An unknown peak lowers nothing: it is not a peak of zero.
func TestMissingPeakDoesNotLower(t *testing.T) {
	in := historyInput(t, 48*time.Hour)
	set(&in, "max_connections", "1000")
	setMetrics(&in, map[string]float64{"status.Max_used_connections": 100})
	if _, ok := run(t, in)["max_connections"]; !ok {
		t.Fatal("no recommendation to begin with")
	}
	delete(in.Snapshot.Metrics, "status.Max_used_connections")
	if got, ok := run(t, in)["max_connections"]; ok {
		t.Errorf("%+v", got)
	}
}

// The warning names the temporary table limit set last.
func TestHeldBackWarningNamesTheLatestLimit(t *testing.T) {
	for latest, earlier := range map[string]string{
		"tmp_table_size":      "max_heap_table_size",
		"max_heap_table_size": "tmp_table_size",
	} {
		in := fixture(t)
		setChanged(&in, earlier, 2*time.Hour)
		setChanged(&in, latest, time.Minute)
		got := strings.Join(rules.Warnings(Name, in), "\n")
		if !strings.HasPrefix(got, latest+": set (GLOBAL or SESSION) 1m0s ago") {
			t.Errorf("latest %s: warnings = %q", latest, got)
		}
	}
}

// Under a day of the counters' period at a value is too little, however long
// the server has been up. A value set at server start is as old as the server,
// which the window guard judges.
func TestBriefIsMeasuredByTheCountersPeriod(t *testing.T) {
	const knob = "thread_cache_size"
	bad := map[string]float64{"status.Connections": 1e6, "status.Threads_created": 1e6}
	in := historyInput(t, 30*time.Hour)
	in.Snapshot.Uptime = 240 * time.Hour
	setMetrics(&in, bad)
	setChanged(&in, knob, 3*time.Hour)
	if got := run(t, in)[knob]; got.Confidence != recommend.ConfidenceLow {
		t.Errorf("30h history: %+v", got)
	}
	for name, in := range map[string]rules.Input{"live": fixture(t), "history": historyInput(t, 3*time.Hour)} {
		in.Snapshot.Uptime = 3 * time.Hour
		setMetrics(&in, bad)
		setChanged(&in, knob, 3*time.Hour)
		recs, _ := safety.Apply(rules.Run(Name, in), safety.Context{Catalog: in.Catalog, Version: in.Version,
			Host: in.HostInfo, Uptime: max(in.Snapshot.Uptime, in.Snapshot.Covered), Window: in.Snapshot.Covered})
		for _, r := range recs {
			if r.Knob == knob && r.Confidence != recommend.ConfidenceLow {
				t.Errorf("%s, restarted 3h ago: %+v", name, r)
			}
		}
		if len(recs) == 0 {
			t.Errorf("%s, restarted 3h ago: nothing recommended", name)
		}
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
}

// Without the ages a raise may repeat, so the report says so, in both views,
// unless Inspect has named the grant already.
func TestUnreadableChangeTimesWarn(t *testing.T) {
	const want = "could not read when settings were changed: "
	denied := &mysqldriver.MySQLError{Number: 1142, Message: "SELECT command denied"}
	for name, c := range map[string]struct {
		err     error
		grant   bool // Inspect could not read performance_schema either
		inspect bool
		warns   bool
	}{
		"other failure":                  {errors.New("timeout\ndetail"), false, true, true},
		"other failure, grant named":     {errors.New("timeout"), true, true, true},
		"denied, grant named":            {denied, true, true, false},
		"denied, grant not named":        {denied, false, true, true},
		"denied without Inspect running": {denied, true, false, true},
	} {
		q := server("8.4.3")
		q.errs[variableAgesSQL] = c.err
		if c.grant {
			q.errs[digestsProbeSQL] = denied
		}
		a := adapter(q)
		if c.inspect {
			if _, err := a.Inspect(context.Background()); err != nil {
				t.Fatal(err)
			}
		}
		conf, err := a.CurrentConfig(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		for view, in := range map[string]rules.Input{"live": fixture(t), "history": historyInput(t, time.Hour)} {
			in.Config = conf
			got := strings.Join(rules.Warnings(Name, in), "\n")
			if strings.Contains(got, want) != c.warns || strings.Contains(got, "detail") {
				t.Errorf("%s, %s: warnings = %q", name, view, got)
			}
		}
	}
}

// Without the list of persisted limits a default one is held back, so the
// report says the check was skipped, unless Inspect has named the grant.
func TestUnreadablePersistedVariablesWarn(t *testing.T) {
	const want = "could not read which settings were persisted or set globally: "
	denied := &mysqldriver.MySQLError{Number: 1142, Message: "SELECT command denied"}
	for name, c := range map[string]struct {
		err   error
		grant bool // Inspect could not read performance_schema either
		warns bool
	}{
		"readable":                {nil, false, false},
		"other failure":           {errors.New("timeout\ndetail"), true, true},
		"denied, grant not named": {denied, false, true},
		"denied, grant named":     {denied, true, false},
	} {
		q := server("8.4.3")
		if c.err != nil {
			q.errs[persistedSQL] = c.err
		}
		if c.grant {
			q.errs[digestsProbeSQL] = denied
		}
		a := adapter(q)
		if _, err := a.Inspect(context.Background()); err != nil {
			t.Fatal(err)
		}
		conf, err := a.CurrentConfig(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		for view, in := range map[string]rules.Input{"live": fixture(t), "history": historyInput(t, time.Hour)} {
			in.Config = conf
			got := strings.Join(rules.Warnings(Name, in), "\n")
			if strings.Contains(got, want) != c.warns || strings.Contains(got, "detail") {
				t.Errorf("%s, %s: warnings = %q", name, view, got)
			}
		}
	}
}

// A global value back at the default is a change if SET PERSIST made it, which
// is how our advice is applied: 8 MB raised to 16 MB must not be raised again.
func TestPersistedDefaultIsAChange(t *testing.T) {
	denied := &mysqldriver.MySQLError{Number: 1142, Message: "SELECT command denied"}
	for name, c := range map[string]struct {
		edit    func(*canned)
		changed bool
	}{
		"persisted":             {func(q *canned) { q.results[persistedSQL] = rows{{"name": "tmp_table_size"}} }, true},
		"unreadable":            {func(q *canned) { q.errs[persistedSQL] = denied }, true},
		"statements unreadable": {func(q *canned) { q.errs[setStatementsSQL] = denied }, true},
		"set globally": {func(q *canned) {
			q.results[setStatementsSQL] = rows{{"text": "SET GLOBAL `tmp_table_size` = ?", "age": "600.5"}}
		}, true},
		"set in the session": {func(q *canned) {
			q.results[setStatementsSQL] = rows{{"text": "SET SESSION `tmp_table_size` = ?", "age": "600.5"}}
		}, false},
		"other limit set globally": {func(q *canned) {
			q.results[setStatementsSQL] = rows{{"text": "SET GLOBAL `max_heap_table_size` = ?", "age": "600.5"}}
		}, false},
		"other limit": {func(q *canned) { q.results[persistedSQL] = rows{{"name": "max_heap_table_size"}} }, false},
	} {
		in := report(t, func(q *canned) {
			aged(int64(600))(q)
			q.results[variablesSQL] = append(q.results[variablesSQL], variable("tmp_table_size", "16777216"))
			c.edit(q)
		})
		in.Catalog, in.HostInfo = fixture(t).Catalog, fixture(t).HostInfo
		_, raised := run(t, in)["tmp_table_size"]
		warned := strings.Contains(strings.Join(rules.Warnings(Name, in), "\n"), "tmp_table_size: set")
		if raised == c.changed || warned != c.changed {
			t.Errorf("%s: raised %v, warned %v", name, raised, warned)
		}
	}
}

// A change a tenth of a second old has been seen for that long, not for a
// second, and one with nothing seen of it is held back without dividing by the
// share.
func TestChangeJustNowIsWithheld(t *testing.T) {
	for _, age := range []any{"0.100000", int64(0), "-0.600000"} {
		in := report(t, func(q *canned) {
			aged(age)(q)
			q.results[statusSQL] = append(q.results[statusSQL], variable("Created_tmp_disk_tables", "1000"))
		})
		in.Catalog, in.HostInfo = fixture(t).Catalog, fixture(t).HostInfo
		want := 0.0
		if age == "0.100000" {
			want = 0.1 / (72 * 3600)
		}
		if f := shareSince(in, "tmp_table_size"); math.Abs(f-want) > 1e-9 {
			t.Errorf("age %v: share = %v, want %v", age, f, want)
		}
		if got, ok := run(t, in)["tmp_table_size"]; ok {
			t.Errorf("age %v: %+v", age, got)
		}
		if got := rules.Warnings(Name, in); len(got) != 1 {
			t.Errorf("age %v: warnings = %q", age, got)
		}
	}
}

// The held-back warning promises no raise: at its cap a setting gets none.
func TestHeldBackWarningPromisesNothing(t *testing.T) {
	in := fixture(t)
	// 8 GB / 64 = 128 MB, the most the rule proposes.
	set(&in, "tmp_table_size", "134217728")
	set(&in, "max_heap_table_size", "134217728")
	setChanged(&in, "tmp_table_size", time.Minute)
	got := strings.Join(rules.Warnings(Name, in), "\n")
	if !strings.HasSuffix(got, "so the current value is not judged yet") || strings.Contains(got, "raise") {
		t.Errorf("warnings = %q", got)
	}
}

// Advice about a value seen for under a day is low, however many events the
// server has counted before it.
func TestConfidenceCountsWhatWasSeenOfTheValue(t *testing.T) {
	const day = 24 * time.Hour
	all := func(n float64) map[string]float64 {
		return map[string]float64{
			"status.Created_tmp_tables": n, "status.Created_tmp_disk_tables": n,
			"status.Connections": n, "status.Threads_created": n,
			"status.Table_open_cache_misses": n, "status.Table_open_cache_hits": 0,
		}
	}
	knobs := []string{"thread_cache_size", "table_open_cache", "tmp_table_size"}
	tenDays := func() map[string]rules.Input {
		live := fixture(t)
		history := historyInput(t, 10*day)
		live.Snapshot.Uptime, history.Snapshot.Uptime = 10*day, 10*day
		return map[string]rules.Input{"live": live, "history": history}
	}
	for age, want := range map[time.Duration]recommend.Confidence{
		3 * time.Hour: recommend.ConfidenceLow, 23 * time.Hour: recommend.ConfidenceLow,
		25 * time.Hour: recommend.ConfidenceHigh, 2 * day: recommend.ConfidenceHigh,
	} {
		for view, in := range tenDays() {
			setMetrics(&in, all(1e6))
			for _, knob := range knobs {
				setChanged(&in, knob, age)
			}
			got := run(t, in)
			for _, knob := range knobs {
				if got[knob].Confidence != want {
					t.Errorf("%s set %s ago, %s: confidence %q, want %q", knob, age, view, got[knob].Confidence, want)
				}
			}
		}
	}
	// Seen for five days, but 750 of the 1500 temporary tables: a small sample.
	for view, in := range tenDays() {
		setMetrics(&in, all(1500))
		setChanged(&in, "tmp_table_size", 5*day)
		if got := run(t, in)["tmp_table_size"]; got.Confidence != recommend.ConfidenceLow {
			t.Errorf("%s, few events since: %+v", view, got)
		}
	}
}

func TestCurrentConfigChangeTimes(t *testing.T) {
	const tmp = "tmp_table_size" + changedAtSuffix
	for name, c := range map[string]struct {
		age     any
		uptime  string
		want    time.Time
		context string
	}{
		"set":         {"90.500000", "259200", serverNow.Add(-90500 * time.Millisecond), "1m31s"},
		"option file": {nil, "259200", serverNow.Add(-72 * time.Hour), "72h0m0s"},
		// SET PERSIST_ONLY takes effect at the start, whenever it was run.
		"persisted before the start": {"864000.0", "259200", serverNow.Add(-72 * time.Hour), "72h0m0s"},
		// Uptime 0 is the first second, not an unknown start.
		"just started": {nil, "0", serverNow.Add(-time.Second), "1s"},
	} {
		got := report(t, func(q *canned) {
			aged(c.age)(q)
			q.results[uptimeSQL] = rows{variable("Uptime", c.uptime)}
		}).Config.Settings[tmp]
		want := engine.Setting{Value: c.want.Format(time.RFC3339Nano), Context: c.context}
		if got != want {
			t.Errorf("%s: %+v, want %+v", name, got, want)
		}
	}
	unreadable := report(t, func(q *canned) { q.errs[variableAgesSQL] = errDenied })
	if got, ok := unreadable.Config.Settings[tmp]; ok {
		t.Errorf("unreadable: %+v", got)
	}
}

// SET SESSION from any connection moves SET_TIME, which must not silence the
// rule while the global value is still the default.
func TestSessionSetIsNotAChange(t *testing.T) {
	limits := []string{"tmp_table_size", "max_heap_table_size"}
	in := report(t, func(q *canned) {
		for _, name := range limits {
			q.results[variableAgesSQL] = append(q.results[variableAgesSQL], map[string]any{"name": name, "age": int64(1)})
			q.results[variablesSQL] = append(q.results[variablesSQL], variable(name, "16777216"))
		}
	})
	for _, name := range limits {
		if got, ok := changedAt(in, name); !ok || !got.Equal(serverNow.Add(-72*time.Hour)) {
			t.Errorf("%s: changed at %v, %v, want the server start", name, got, ok)
		}
		if _, loaded := in.Config.Settings[name+loadedSuffix]; !loaded {
			t.Errorf("%s: not marked as in effect since the start", name)
		}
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
	denied := errDenied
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

// The digest texts are as MySQL 8.0 and 8.4 record them.
func TestSetsGlobally(t *testing.T) {
	const tmp, heap = "tmp_table_size", "max_heap_table_size"
	for digest, want := range map[string][]string{
		"SET GLOBAL `tmp_table_size` = ?":                                                  {tmp},
		"SET GLOBAL `TMP_TABLE_SIZE` = ?":                                                  {tmp},
		"SET @@GLOBAL . `tmp_table_size` = DEFAULT":                                        {tmp},
		"SET PERSIST `tmp_table_size` = ?":                                                 {tmp},
		"SET @@PERSIST . `tmp_table_size` = ?":                                             {tmp},
		"SET GLOBAL `tmp_table_size` = ? * ? * ?":                                          {tmp},
		"SET @? = ? , GLOBAL `tmp_table_size` := ?":                                        {tmp},
		"SET GLOBAL `tmp_table_size` = ? , `max_heap_table_size` = ?":                      {tmp, heap},
		"SET @@GLOBAL . `tmp_table_size` = ? , `max_heap_table_size` = ?":                  {tmp},
		"SET GLOBAL `tmp_table_size` = `GREATEST` (...) , `max_heap_table_size` = ?":       {tmp, heap},
		"SET GLOBAL `tmp_table_size` = ? , SESSION `max_heap_table_size` = ?":              {tmp},
		"SET GLOBAL `tmp_table_size` = ? , @@`max_heap_table_size` = ?":                    {tmp},
		"SET SESSION `sort_buffer_size` = ? , @@GLOBAL . `tmp_table_size` = ? , `x` = ?":   {tmp},
		"SET PERSIST_ONLY `tmp_table_size` = ?":                                            nil,
		"SET @@PERSIST_ONLY . `tmp_table_size` = ?":                                        nil,
		"SET SESSION `tmp_table_size` = ?":                                                 nil,
		"SET LOCAL `tmp_table_size` = ?":                                                   nil,
		"SET `tmp_table_size` = ?":                                                         nil,
		"SET @@`tmp_table_size` = ?":                                                       nil,
		"SET `tmp_table_size` = @@GLOBAL . `tmp_table_size`":                               nil,
		"SET `sort_buffer_size` = ? , `tmp_table_size` = @@GLOBAL . `max_heap_table_size`": nil,
	} {
		if got := setsGlobally(digest); !slices.Equal(got, want) {
			t.Errorf("%s: %q, want %q", digest, got, want)
		}
	}
}

// A default set globally is dated by that statement, not by the later SET
// SESSION that moved the server's own time. A refused SET GLOBAL moves the time
// of the digest and not the server's.
func TestDefaultIsDatedByTheLastGlobalSet(t *testing.T) {
	for setTime, want := range map[int64]time.Duration{5: time.Hour, 5400: 90 * time.Minute} {
		in := report(t, func(q *canned) {
			aged(setTime)(q)
			q.results[variablesSQL] = append(q.results[variablesSQL], variable("tmp_table_size", "16777216"))
			q.results[setStatementsSQL] = rows{
				{"text": "SET GLOBAL `tmp_table_size` = ?", "age": "7200"},
				{"text": "SET @@GLOBAL . `tmp_table_size` = ?", "age": "3600"},
				{"text": "SET SESSION `tmp_table_size` = ?", "age": "5"},
			}
		})
		if got, ok := changedAt(in, "tmp_table_size"); !ok || !got.Equal(serverNow.Add(-want)) {
			t.Errorf("SET_TIME %d s ago: changed at %v, %v", setTime, got, ok)
		}
	}
}

// What the samples show of a setting corrects the time the server gives.
func TestInEffectSince(t *testing.T) {
	const knob = "thread_cache_size"
	base := historyInput(t, 48*time.Hour)
	end := base.Snapshot.CollectedAt
	ago := func(d time.Duration) time.Time { return end.Add(-d) }
	const hour = time.Hour
	for name, c := range map[string]struct {
		age   time.Duration // since the server's own time, zero when it gives none
		last  float64       // in the last sample; the setting is 9
		level engine.Level
		want  time.Time // zero when there is no change to speak of
	}{
		// SET PERSIST, then a restart an hour ago, or a SET SESSION.
		"seen all along": {hour, 9, engine.Level{Since: ago(48 * hour)}, ago(48 * hour)},
		// SET PERSIST_ONLY, activated by that restart.
		"activated by a restart": {hour, 9, engine.Level{Since: ago(hour / 2), Other: ago(2 * hour)}, ago(hour)},
		"before another value":   {200 * hour, 9, engine.Level{Since: ago(hour), Other: ago(2 * hour)}, ago(hour)},
		"set before the samples": {200 * hour, 9, engine.Level{Since: ago(48 * hour)}, ago(200 * hour)},
		"only the samples tell":  {0, 9, engine.Level{Since: ago(hour), Other: ago(2 * hour)}, ago(hour)},
		"never changed":          {0, 9, engine.Level{Since: ago(48 * hour)}, time.Time{}},
		"since the last sample":  {-hour, 8, engine.Level{Since: ago(48 * hour), Last: end}, ago(-hour)},
		// Later samples are of a version that did not record the setting.
		"last recorded long ago": {20 * hour, 8, engine.Level{Since: ago(48 * hour), Last: ago(21 * hour)}, ago(20 * hour)},
		"before it was recorded": {30 * hour, 8, engine.Level{Since: ago(48 * hour), Last: ago(21 * hour)}, ago(21 * hour)},
		"since, time not given":  {0, 8, engine.Level{Since: ago(48 * hour)}, end},
	} {
		in := historyInput(t, 48*time.Hour)
		set(&in, knob, "9")
		if c.age != 0 {
			setChanged(&in, knob, c.age)
		}
		setMetrics(&in, map[string]float64{variablePrefix + knob: c.last})
		in.Snapshot.Levels = map[string]engine.Level{variablePrefix + knob: c.level}
		got, ok := inEffectSince(in, knob)
		if ok == c.want.IsZero() || !got.Equal(c.want) && ok {
			t.Errorf("%s: %v, %v, want %v", name, got, ok, c.want)
		}
	}
}

// A raise activated by a restart is not repeated on the history before it,
// while one that was in effect before the restart keeps that history.
func TestPersistedValueAcrossARestart(t *testing.T) {
	const knob, metric = "tmp_table_size", variablePrefix + "tmp_table_size"
	for name, c := range map[string]struct {
		level  engine.Level
		raised bool
	}{
		"SET PERSIST":      {engine.Level{}, true},
		"SET PERSIST_ONLY": {engine.Level{Other: time.Unix(1, 0)}, false},
	} {
		in := historyInput(t, 48*time.Hour)
		setMetrics(&in, spills(500, 1000))
		setMetrics(&in, map[string]float64{metric: 16 * mib})
		setChanged(&in, knob, time.Hour) // the restart
		c.level.Since = in.Snapshot.From
		if !c.level.Other.IsZero() {
			c.level = engine.Level{Since: in.Snapshot.CollectedAt.Add(-59 * time.Minute),
				Other: in.Snapshot.CollectedAt.Add(-61 * time.Minute)}
		}
		in.Snapshot.Levels = map[string]engine.Level{metric: c.level}
		_, raised := run(t, in)[knob]
		warned := strings.Contains(strings.Join(rules.Warnings(Name, in), "\n"), "tmp_table_size: ")
		if raised != c.raised || warned == c.raised {
			t.Errorf("%s: raised %v, warned %v", name, raised, warned)
		}
	}
}

// The value may have been another one between two samples that agree on it.
func TestSetBetweenAgreeingSamples(t *testing.T) {
	for name, c := range map[string]struct {
		knob  string
		width time.Duration // of the interval the setting was set in
		kept  bool          // whether its counters are used
		stays bool          // whether the time of that SET stands
	}{
		"in a wide interval":          {"tmp_table_size", 40 * time.Hour, true, true},
		"in a narrow one":             {"tmp_table_size", time.Hour, true, false},
		"in one with a restart":       {"tmp_table_size", 40 * time.Hour, false, false},
		"global only":                 {"table_open_cache", time.Hour, true, true},
		"global only, with a restart": {"thread_cache_size", time.Hour, false, false},
	} {
		in := historyInput(t, 48*time.Hour)
		end := in.Snapshot.CollectedAt
		set(&in, c.knob, "9")
		setChanged(&in, c.knob, 30*time.Minute)
		setMetrics(&in, map[string]float64{variablePrefix + c.knob: 9})
		in.Snapshot.Levels = map[string]engine.Level{
			variablePrefix + c.knob: {Since: in.Snapshot.From, Last: end}}
		in.Snapshot.Kept = []engine.Span{{From: in.Snapshot.From, To: end.Add(-c.width)}}
		if c.kept {
			in.Snapshot.Kept = append(in.Snapshot.Kept, engine.Span{From: end.Add(-c.width), To: end})
		}
		want := in.Snapshot.From
		if c.stays {
			want = end.Add(-30 * time.Minute)
		}
		if got, ok := inEffectSince(in, c.knob); !ok || !got.Equal(want) {
			t.Errorf("%s: %v, %v, want %v", name, got, ok, want)
		}
	}
}

// What a server that handed over was running with is known only if its samples
// say so.
func TestInEffectSinceAHandover(t *testing.T) {
	const knob, metric = "thread_cache_size", variablePrefix + "thread_cache_size"
	for name, c := range map[string]struct {
		age   time.Duration // zero when the server gives no time
		since time.Duration // the first sample of the value, zero when it was not recorded
		want  time.Duration
	}{
		"same value before":            {200 * time.Hour, 48 * time.Hour, 48 * time.Hour},
		"not recorded before":          {200 * time.Hour, 10 * time.Hour, 10 * time.Hour},
		"not recorded before, no time": {0, 10 * time.Hour, 10 * time.Hour},
		"not recorded at all":          {200 * time.Hour, 0, 10 * time.Hour},
		"not recorded at all, no time": {0, 0, 10 * time.Hour},
		"not recorded, set since":      {time.Hour, 0, time.Hour},
		// This server was restarted while the other one was still the primary.
		"same value before, set earlier": {20 * time.Hour, 48 * time.Hour, 48 * time.Hour},
		"same value before, set since":   {2 * time.Hour, 48 * time.Hour, 2 * time.Hour},
	} {
		in := historyInput(t, 48*time.Hour)
		end := in.Snapshot.CollectedAt
		in.Snapshot.Handover = end.Add(-10 * time.Hour)
		in.Snapshot.Kept = []engine.Span{{From: in.Snapshot.From, To: end.Add(-11 * time.Hour)},
			{From: in.Snapshot.Handover, To: end}}
		if c.age != 0 {
			setChanged(&in, knob, c.age)
		}
		if c.since != 0 {
			setMetrics(&in, map[string]float64{metric: 9})
			in.Snapshot.Levels = map[string]engine.Level{metric: {Since: end.Add(-c.since), Last: end}}
		}
		if got, ok := inEffectSince(in, knob); !ok || !got.Equal(end.Add(-c.want)) {
			t.Errorf("%s: %v, %v, want %v before the end", name, got, ok, c.want)
		}
	}
}

// Only the earlier primary recorded the setting, at another value.
func TestLastRecordedBeforeAHandover(t *testing.T) {
	const knob, metric = "thread_cache_size", variablePrefix + "thread_cache_size"
	in := historyInput(t, 48*time.Hour)
	end := in.Snapshot.CollectedAt
	in.Snapshot.Handover = end.Add(-10 * time.Hour)
	setChanged(&in, knob, 200*time.Hour)
	setMetrics(&in, map[string]float64{metric: 8})
	in.Snapshot.Levels = map[string]engine.Level{metric: {Since: in.Snapshot.From, Last: end.Add(-20 * time.Hour)}}
	if got, ok := inEffectSince(in, knob); !ok || !got.Equal(in.Snapshot.Handover) {
		t.Errorf("%v, %v, want the handover", got, ok)
	}
}

// The low peak of an idle replica does not lower max_connections right after it
// became the primary.
func TestPeakAfterAHandover(t *testing.T) {
	for since, lowered := range map[time.Duration]bool{5 * time.Minute: false, 25 * time.Hour: true} {
		in := historyInput(t, 100*time.Hour)
		in.Snapshot.Uptime = 720 * time.Hour
		in.Snapshot.Handover = in.Snapshot.CollectedAt.Add(-since)
		set(&in, "max_connections", "1000")
		setMetrics(&in, map[string]float64{"status.Max_used_connections": 20})
		if _, ok := run(t, in)["max_connections"]; ok != lowered {
			t.Errorf("primary for %v: lowered %v", since, ok)
		}
		if got := rules.SourceWindows(Name, in)[flushSource]; got != since {
			t.Errorf("primary for %v: window %v", since, got)
		}
	}
	in := historyInput(t, time.Hour)
	in.Snapshot.Handover = in.Snapshot.CollectedAt
	if got := rules.SourceWindows(Name, in)[flushSource]; got != time.Second {
		t.Errorf("one sample since: window %v", got)
	}
}

// A value that took effect at the start was not set then.
func TestHeldBackSinceTheStart(t *testing.T) {
	for name, age := range map[string]any{"option file": nil, "persisted before": "864000"} {
		in := report(t, aged(age))
		// A history that reaches back beyond the start.
		in.Snapshot.Covered, in.Snapshot.Uptime = 200*time.Hour, 72*time.Hour
		in.Snapshot.From = in.Snapshot.CollectedAt.Add(-200 * time.Hour)
		got := strings.Join(rules.Warnings(Name, in), "\n")
		if !strings.Contains(got, "tmp_table_size: in effect since the server start 72h0m0s ago, after") {
			t.Errorf("%s: warnings = %q", name, got)
		}
	}
}

// A time that comes from the samples is not given the age of the last SET, and
// is reported too when the server gives none.
func TestHeldBackWarningDatesByTheSamples(t *testing.T) {
	const knob, metric = "tmp_table_size", variablePrefix + "tmp_table_size"
	for _, timed := range []bool{true, false} {
		in := historyInput(t, 48*time.Hour)
		setMetrics(&in, spills(500, 1000))
		setMetrics(&in, map[string]float64{metric: 16 * mib})
		if timed {
			setChanged(&in, knob, time.Second) // a SET SESSION
		}
		end := in.Snapshot.CollectedAt
		since := end.Add(-time.Hour)
		in.Snapshot.Levels = map[string]engine.Level{metric: {Since: since, Other: since.Add(-time.Minute), Last: end}}
		if r, ok := run(t, in)[knob]; ok {
			t.Errorf("timed %v: raised %+v", timed, r)
		}
		got := strings.Join(rules.Warnings(Name, in), "\n")
		want := knob + ": in effect since around " + since.UTC().Format("2006-01-02 15:04") + " UTC, after"
		if !strings.Contains(got, want) {
			t.Errorf("timed %v: warnings = %q, want %q", timed, got, want)
		}
	}
}

func TestPredecessors(t *testing.T) {
	const self, a, b = serverUUID, "11111111-71ca-11e1-9e33-c80aa9429562", "22222222-71ca-11e1-9e33-c80aa9429562"
	for executed, want := range map[string][]string{
		"":            nil,
		self + ":1-5": nil,
		a + ":1-5:7-9,\n" + strings.ToUpper(self) + ":1-3,\n" + b + ":1": {a, b},
		// Tagged GTIDs, from 8.3.
		a + ":1-5:tag:1-3, " + a + ":other:1": {a},
	} {
		q := server("8.4.3")
		q.results[gtidSQL] = rows{{"executed": executed}}
		res, err := adapter(q).Inspect(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(res.Predecessors, want) {
			t.Errorf("%q: %q, want %q", executed, res.Predecessors, want)
		}
	}
	// It only matters to a history, so it does not fail inspect.
	q := server("8.4.3")
	q.errs[gtidSQL] = errors.New("denied")
	if res, err := adapter(q).Inspect(context.Background()); err != nil || res.Predecessors != nil {
		t.Errorf("unreadable: %q, %v", res.Predecessors, err)
	}
}

// poolServer answers for a pool that may hold something else than the variable
// reads. statuses and held are what successive reads give, the last one stays.
type resizedServer struct {
	*canned
	statuses  []string
	held      []int64 // bytes
	live      string  // the variable when read again
	largePage int64
	chunk     int64 // 128M and one instance when zero
	instances int64
	heldErr   error
	heldReads int
}

func newResizedServer(shown string, held ...int64) *resizedServer {
	q := server("8.4.3")
	for i, row := range q.results[variablesSQL] {
		if row["Variable_name"] == bufferPool {
			q.results[variablesSQL][i] = variable(bufferPool, shown)
		}
	}
	return &resizedServer{canned: q, held: held, live: shown,
		statuses: []string{"Completed resizing buffer pool at 261231 10:00:00."}}
}

func (s *resizedServer) Query(ctx context.Context, q string, args ...any) ([]map[string]any, error) {
	switch q {
	case poolResizeStateSQL:
		status := s.statuses[0]
		if len(s.statuses) > 1 {
			s.statuses = s.statuses[1:]
		}
		return rows{variable("Innodb_buffer_pool_resize_status", status)}, nil
	case poolHeldSQL:
		s.heldReads++
		if s.heldErr != nil {
			return nil, s.heldErr
		}
		held := s.held[0]
		if len(s.held) > 1 {
			s.held = s.held[1:]
		}
		return rows{{"pages": held / poolPage, "page": int64(poolPage), "chunk": cmp.Or(s.chunk, 128<<20),
			"instances": cmp.Or(s.instances, 1), "large_page": s.largePage}}, nil
	case fmt.Sprintf(liveSQLFormat, bufferPool):
		return rows{variable(bufferPool, s.live)}, nil
	}
	return s.canned.Query(ctx, q, args...)
}

const (
	shown512 = "536870912"
	heldTwo  = 2 * (128*mib - poolPage) // two chunks, a page short each
)

func TestPoolSizeHeldIsUsed(t *testing.T) {
	const running = "Resizing buffer pool from 536870912 to 1073741824 (unit=134217728)."
	for name, c := range map[string]struct {
		edit       func(*resizedServer)
		value      string // the pool size of the config
		unverified string // part of why it is not checked, empty when not said
	}{
		"holds what is shown":       {func(s *resizedServer) { s.held = []int64{512 * mib} }, shown512, ""},
		"a page per chunk short":    {func(s *resizedServer) { s.held = []int64{512*mib - 4*poolPage} }, shown512, ""},
		"no resize since the start": {func(s *resizedServer) { s.statuses = []string{""} }, shown512, ""},
		"holds less":                {func(*resizedServer) {}, "268435456", ""},
		"holds more":                {func(s *resizedServer) { s.held = []int64{1024 * mib} }, "1073741824", ""},
		"resize running":            {func(s *resizedServer) { s.statuses = []string{running} }, shown512, "in progress"},
		"a resize started between the reads": {func(s *resizedServer) {
			s.statuses = []string{s.statuses[0], running}
		}, shown512, "in progress"},
		"a resize ended between the reads": {func(s *resizedServer) { s.live = "1073741824" }, shown512, "in progress"},
		"holds it when read again":         {func(s *resizedServer) { s.held = []int64{heldTwo, 512 * mib} }, shown512, ""},
		"large pages, under a step short": {func(s *resizedServer) {
			s.largePage, s.held = 2*mib, []int64{385 * mib}
		}, shown512, ""},
		"large pages, a step and more short": {func(s *resizedServer) {
			s.largePage, s.held = 2*mib, []int64{256 * mib}
		}, "268435456", ""},
		"under a step short without them": {func(s *resizedServer) { s.held = []int64{385 * mib} }, "402653184", ""},
		"no PROCESS": {func(s *resizedServer) {
			s.heldErr = &mysqldriver.MySQLError{Number: 1227, Message: "Access denied"}
		}, shown512, "takes PROCESS"},
	} {
		s := newResizedServer(shown512, heldTwo)
		c.edit(s)
		conf, err := adapter(s).CurrentConfig(context.Background())
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		why := conf.Settings[safety.MySQLPoolUnverified].Value
		if got := conf.Settings[bufferPool].Value; got != c.value || (why != "") != (c.unverified != "") ||
			!strings.Contains(why, c.unverified) {
			t.Errorf("%s: size %s, unverified %q", name, got, why)
		}
		if differs := conf.Settings[safety.MySQLPoolShown].Value == shown512; differs != (c.value != shown512) {
			t.Errorf("%s: differs %v", name, differs)
		}
		if name == "no resize since the start" && s.heldReads != 0 {
			t.Errorf("%s: the pool was read %d times", name, s.heldReads)
		}
	}
}

// recommend reads the settings and then the statistics on one adapter, and
// collect only the statistics. Each says it once.
func TestPoolSizeSaidOnce(t *testing.T) {
	ctx := context.Background()
	denied := &mysqldriver.MySQLError{Number: 1227, Message: "Access denied"}
	for name, c := range map[string]struct {
		err   error
		want  string
		pages float64 // the page total stored, zero when it is left as it is
	}{
		"differs":    {nil, "shows 536870912 but the pool holds 268402688 bytes", heldTwo / poolPage},
		"no PROCESS": {denied, "is unverified", 32768},
	} {
		live := func() *resizedServer {
			s := newResizedServer(shown512, heldTwo)
			s.heldErr = c.err
			s.results[statusSQL] = append(s.results[statusSQL],
				variable("Innodb_buffer_pool_pages_total", "32768"))
			return s
		}
		said := func(warnings []string) int {
			return strings.Count(strings.Join(warnings, "\n"), c.want)
		}

		snap, err := adapter(live()).Collect(ctx)
		if err != nil || said(snap.Warnings) != 1 ||
			snap.Metrics["status.Innodb_buffer_pool_pages_total"] != c.pages {
			t.Errorf("%s: collect %v, %q, pages %v", name, err, snap.Warnings,
				snap.Metrics["status.Innodb_buffer_pool_pages_total"])
		}

		a := adapter(live())
		conf, err := a.CurrentConfig(ctx)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		snap, err = a.Collect(ctx)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		in := fixture(t)
		in.Config, in.Snapshot = conf, snap
		all := append(snap.Warnings, rules.Warnings(Name, in)...)
		if said(all) != 1 {
			t.Errorf("%s: recommend says %q", name, all)
		}
		// With a stored history the statistics are not read live at all.
		old := historyInput(t, 48*time.Hour)
		old.Config = conf
		if got := rules.Warnings(Name, old); said(got) != 1 {
			t.Errorf("%s: from history: %q", name, got)
		}
	}
}

// The grant Inspect has named is not named with the server's error again.
func TestPoolUnverifiedAfterTheGrantWasNamed(t *testing.T) {
	s := newResizedServer(shown512, heldTwo)
	s.heldErr = &mysqldriver.MySQLError{Number: 1227, Message: "Access denied"}
	a := adapter(s)
	a.missingGrants = map[string]bool{grantProcess: true}
	conf, err := a.CurrentConfig(context.Background())
	why := conf.Settings[safety.MySQLPoolUnverified].Value
	if err != nil || !strings.Contains(why, "unverified") || strings.Contains(why, "Access denied") {
		t.Errorf("%q, %v", why, err)
	}
}

// advised runs the rules and guardrails as recommend does, on the settings read
// from the server laid over the fixture, on a host with ramMB of memory.
func advised(t *testing.T, s *resizedServer, ramMB int64, over map[string]string) ([]recommend.Recommendation, []string) {
	t.Helper()
	conf, err := adapter(s).CurrentConfig(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	in := fixture(t)
	in.Version, in.HostInfo.RAMBytes = "8.4.3", ramMB<<20
	for name, value := range over {
		set(&in, name, value)
	}
	for key, setting := range conf.Settings {
		if strings.HasPrefix(key, bufferPool) {
			in.Config.Settings[key] = setting
		}
	}
	current := map[string]safety.Setting{}
	for name, setting := range in.Config.Settings {
		current[name] = safety.Setting{Value: setting.Value, Unit: setting.Unit}
	}
	recs, warnings := safety.Apply(rules.Run(Name, in), safety.Context{Catalog: in.Catalog, Version: in.Version,
		Host: in.HostInfo, Current: current, Uptime: in.Snapshot.Uptime})
	return recs, append(rules.Warnings(Name, in), warnings...)
}

// Rounded up to the instances, 1152M held of 8 x 128M would be given as the 2
// GiB shown, so that the warning denied itself and no raise was advised.
func TestPoolSizeHeldWithSeveralInstances(t *testing.T) {
	const held = 9 * (128*mib - poolPage)
	s := newResizedServer("2147483648", held)
	s.instances = 8
	recs, warnings := advised(t, s, 16384, map[string]string{
		"innodb_buffer_pool_chunk_size": "134217728", "innodb_buffer_pool_instances": "8",
		safety.MySQLSizeSource: "DYNAMIC", safety.MySQLInstancesSource: "COMMAND_LINE",
	})
	pool := poolRec(recs)
	if pool == nil || pool.Current != "1152" || pool.Recommended != "2048" ||
		!strings.Contains(strings.Join(pool.Notes, "\n"), "shows 2147483648 bytes but does not hold them") {
		t.Errorf("advice: %+v %q", pool, warnings)
	}
	if want := fmt.Sprintf("shows 2147483648 but the pool holds %d bytes, as after a resize that failed; "+
		"tp-tuner uses 1207959552, the size held in whole chunks", held); !strings.Contains(
		strings.Join(warnings, "\n"), want) {
		t.Errorf("warnings: %q", warnings)
	}
}

// Without large pages, a pool that holds less than is shown is always given
// less than is shown.
func TestPoolChunkedBelowShown(t *testing.T) {
	for _, chunk := range []int64{mib, 8 * mib, 128 * mib} {
		for _, chunks := range []int64{1, 9, 64, 2048} {
			shown := chunks * chunk
			p := poolSize{page: poolPage, chunk: chunk, instances: 8}
			// The most held that does not count as what is shown, and less.
			for _, short := range []int64{chunks*poolPage + poolPage, chunk, shown / 2} {
				p.held = (shown - short) / poolPage * poolPage
				if p.held <= 0 || p.matches(shown) {
					continue
				}
				if got := p.chunked(); got >= shown {
					t.Errorf("chunk %d x %d short %d: %d", chunk, chunks, short, got)
				}
			}
		}
	}
}

// recommend names no size to restart with for a pool that holds less than shown.
func TestPoolNoRestartAdviceWhenShortOfShown(t *testing.T) {
	s := newResizedServer("8589934592", 40*(128*mib-poolPage)) // 5 GiB of the 8 shown
	s.instances = 8
	recs, warnings := advised(t, s, 32768, map[string]string{
		"innodb_buffer_pool_chunk_size": "134217728", "innodb_buffer_pool_instances": "8",
		safety.MySQLSizeSource: "DYNAMIC", safety.MySQLChunkSource: "COMMAND_LINE",
	})
	all := strings.Join(warnings, "\n")
	if poolRec(recs) != nil || strings.Contains(all, "PERSIST_ONLY") ||
		!strings.Contains(all, "no size can be given yet: restart the server, or set another size with SET GLOBAL") {
		t.Errorf("%+v %q", recs, warnings)
	}
}

// The advice is for the pool that is there, live or from a history.
func TestPoolAdviceUsesTheSizeHeld(t *testing.T) {
	s := newResizedServer("5368709120", heldTwo) // shows 5 GiB of the 8
	conf, err := adapter(s).CurrentConfig(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for name, in := range map[string]rules.Input{"live": fixture(t), "history": historyInput(t, 48*time.Hour)} {
		for key, setting := range conf.Settings {
			if strings.HasPrefix(key, bufferPool) {
				setting.Unit = in.Config.Settings[key].Unit
				if key == bufferPool {
					setting.Unit = "B"
				}
				in.Config.Settings[key] = setting
			}
		}
		setMetrics(&in, map[string]float64{"status.Innodb_buffer_pool_wait_free": 3})
		got := run(t, in)[bufferPool]
		if got.Current != "256" || !strings.Contains(strings.Join(got.Notes, "\n"), "shows 5368709120 bytes") {
			t.Errorf("%s: %+v", name, got)
		}
	}
}
