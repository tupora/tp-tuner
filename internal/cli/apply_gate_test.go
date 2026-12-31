// SPDX-License-Identifier: FSL-1.1-ALv2

package cli

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tupora/tp-tuner/internal/change"
	"github.com/tupora/tp-tuner/internal/config"
	"github.com/tupora/tp-tuner/internal/engine"
	"github.com/tupora/tp-tuner/internal/engine/fake"
	"github.com/tupora/tp-tuner/internal/history"
	"github.com/tupora/tp-tuner/internal/store"
)

func before(t *testing.T, out, first, then string) {
	t.Helper()
	i, j := strings.Index(out, first), strings.Index(out, then)
	if i < 0 || j < 0 || i > j {
		t.Errorf("%q does not come before %q:\n%s", first, then, out)
	}
}

func liveValue(a *fake.Adapter, knob string) string { return a.Config.Settings[knob].Value }

func saveTarget(t *testing.T, target config.Target) {
	t.Helper()
	err := config.Save(os.Getenv(config.EnvPath), &config.Config{Targets: map[string]config.Target{"prod": target}})
	if err != nil {
		t.Fatal(err)
	}
}

func TestApplyNeedsStatedHostFacts(t *testing.T) {
	a, _ := useChanges(t)
	saveTarget(t, config.Target{Engine: "postgres", Host: "127.0.0.1"})
	out, err := run(t, "apply", "prod", "--storage", "ssd")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	contains(t, out, "pass --ram", "pass --cpus")
	if strings.Contains(out, `SET "work_mem"`) || strings.Contains(out, "shared_buffers = ") {
		t.Errorf("offers a memory increase:\n%s", out)
	}

	out, err = run(t, "apply", "prod", "--storage", "ssd", "--yes")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if liveValue(a, "work_mem") != "4096" || liveValue(a, "maintenance_work_mem") != "65536" ||
		liveValue(a, "max_parallel_workers") != "8" || liveValue(a, "random_page_cost") != "2" {
		t.Errorf("calls = %q\n%s", a.Calls, out)
	}
	// Every warning is said before the first change, and so is the way back.
	before(t, out, "Warnings:", "Applied and verified")
	before(t, out, "WAL on disk may grow", "Applied and verified")
	before(t, out, "Server role: primary", "Applied and verified")
	before(t, out, "Roll back with:", "Applied and verified")

	// recommend keeps what it detects.
	out, err = run(t, "recommend", "prod", "--storage", "ssd")
	if err != nil || strings.Contains(out, "only this machine") || !strings.Contains(out, "work_mem") {
		t.Errorf("recommend: %v\n%s", err, out)
	}
}

func TestApplyOnAReplica(t *testing.T) {
	for _, role := range []string{engine.RoleReplica, "unknown"} {
		a, dir := useChanges(t)
		a.Info.Server.Role = role
		out, err := apply(t)
		if err != nil {
			t.Fatal(err)
		}
		contains(t, out, "Server role: "+role, "would change nothing", "--allow-replica")
		offersNothing(t, out)
		if _, err = apply(t, "--yes"); err == nil || !strings.Contains(err.Error(), "--allow-replica") {
			t.Errorf("%s: %v", role, err)
		}
		if len(a.Calls) != 0 || len(files(t, dir, "*")) != 0 {
			t.Errorf("%s: calls %q", role, a.Calls)
		}
		out, err = apply(t, "--allow-replica")
		if err != nil {
			t.Fatal(err)
		}
		contains(t, out, "tp-tuner apply prod --yes", "--allow-replica")
		if out, err = apply(t, "--yes", "--allow-replica"); err != nil || liveValue(a, "work_mem") != "8192" {
			t.Errorf("%s allowed: %v\n%s", role, err, out)
		}
		contains(t, out, "Server role: "+role)
	}
}

func TestDetailsAndStandbyOrder(t *testing.T) {
	a, _ := useChanges(t)
	for _, args := range [][]string{{"apply", "prod"}, {"diff", "prod"}} {
		out, err := run(t, slices.Concat(args, hostArgs)...)
		if err != nil {
			t.Fatal(err)
		}
		contains(t, out, "work_mem: confidence medium, risk caution",
			"queries spill sorts or hashes to temporary files", "note: capped to 2x per run")
		if strings.Contains(out, "standby") {
			t.Errorf("standby warning without such a setting:\n%s", out)
		}
	}
	// max_connections is one a standby must not hold lower.
	a.Config.Settings["max_worker_processes"] = engine.Setting{Value: "2", Context: "postmaster"}
	for _, args := range [][]string{{"apply", "prod"}, {"diff", "prod"}} {
		out, err := run(t, slices.Concat(args, hostArgs)...)
		if err != nil {
			t.Fatal(err)
		}
		// The warning itself, as the fragment of a dry run has the order too.
		contains(t, out, "standby(s); for max_worker_processes, raise on every standby first, then the primary")
	}
}

func TestRepeatedApplyRaisesOnce(t *testing.T) {
	a, _ := useChanges(t)
	for range 3 {
		if out, err := apply(t, "--yes"); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
	}
	if liveValue(a, "work_mem") != "8192" || liveValue(a, "max_wal_size") != "2048" {
		t.Errorf("work_mem %s, max_wal_size %s", liveValue(a, "work_mem"), liveValue(a, "max_wal_size"))
	}
	out, err := apply(t)
	if err != nil {
		t.Fatal(err)
	}
	contains(t, out, "collect snapshots after the change")

	// Counters that began after the change allow the next raise.
	for knob := range a.Persisted {
		a.StoredAges[knob] = 100 * time.Hour
	}
	if out, err = apply(t, "--yes"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if liveValue(a, "work_mem") != "16384" || liveValue(a, "max_wal_size") != "4096" {
		t.Errorf("work_mem %s, max_wal_size %s\n%s", liveValue(a, "work_mem"), liveValue(a, "max_wal_size"), out)
	}
}

func TestApplyLowConfidence(t *testing.T) {
	a, dir := useChanges(t)
	a.Snapshot.Uptime, a.Info.Uptime = time.Hour, time.Hour
	dry, err := apply(t)
	if err != nil {
		t.Fatal(err)
	}
	contains(t, dry, "work_mem: low confidence; pass --allow-low-confidence", "Nothing to apply: every")
	offersNothing(t, strings.ReplaceAll(dry, "Nothing to apply", ""))
	out, err := apply(t, "--yes")
	if err != nil {
		t.Fatal(err)
	}
	contains(t, out, "work_mem: low confidence; pass --allow-low-confidence", "Nothing to apply: every")
	if len(a.Calls) != 0 || len(files(t, dir, "*")) != 0 {
		t.Errorf("calls %q, files %q", a.Calls, files(t, dir, "*"))
	}

	// With the flag, the dry run shows what --yes does and repeats the flag.
	dry, err = apply(t, "--allow-low-confidence")
	if err != nil {
		t.Fatal(err)
	}
	contains(t, dry, "Run again with --yes to apply:", "tp-tuner apply prod --yes", "--allow-low-confidence",
		"--ram 8GB", `SET "work_mem" TO '8192'`)
	if out, err = apply(t, "--yes", "--allow-low-confidence"); err != nil || liveValue(a, "work_mem") != "8192" {
		t.Errorf("%v\n%s", err, out)
	}
	for _, call := range a.Calls {
		knob := strings.Fields(call)[1]
		if !strings.Contains(dry, `"`+knob+`"`) {
			t.Errorf("the dry run did not offer %s:\n%s", knob, dry)
		}
	}
	if n := strings.Count(dry, "ALTER SYSTEM SET"); n != len(a.Calls) {
		t.Errorf("the dry run offered %d, --yes did %q", n, a.Calls)
	}
}

func TestQuoted(t *testing.T) {
	for in, want := range map[string]string{
		"8GB": "8GB", `instance="db:1"`: `'instance="db:1"'`, "it's": `'it'\''s'`, "": "''",
	} {
		if got := quoted(in); got != want {
			t.Errorf("quoted(%q) = %s, want %s", in, got, want)
		}
	}
}

// snapshots stores count samples of a server over span, the newest taken now.
func snapshots(t *testing.T, server engine.Identity, span time.Duration, count int) {
	t.Helper()
	t.Setenv(store.EnvPath, filepath.Join(t.TempDir(), "snapshots.db"))
	s, err := store.Open(os.Getenv(store.EnvPath))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	for i := range count {
		share := float64(i) / float64(count-1)
		metrics := map[string]float64{}
		for name, delta := range fake.New().Snapshot.Metrics {
			metrics[name] = 7*delta + share*delta
		}
		elapsed := time.Duration(share * float64(span))
		snap := engine.Snapshot{Metrics: metrics, Server: server, CollectedAt: now().Add(elapsed - span),
			Uptime: 100*time.Hour + elapsed}
		if err := s.Save(context.Background(), "prod", "postgres", snap, engine.MetricKinds("postgres")); err != nil {
			t.Fatal(err)
		}
	}
}

func TestStaleSnapshotsAreNotApplied(t *testing.T) {
	a, _ := useChanges(t)
	snapshots(t, a.Info.Server, 48*time.Hour, 49) // hourly, the newest one now
	taken := now()
	for after, stale := range map[time.Duration]bool{90 * time.Minute: false, 3 * time.Hour: true} {
		now = func() time.Time { return taken.Add(after) }
		out, err := apply(t, "--source", "snapshots")
		if err != nil {
			t.Fatal(err)
		}
		contains(t, out, "Newest sample: "+after.String()+" old (apply takes up to 2h0m0s)")
		if got := strings.Contains(out, "would change nothing: the newest sample"); got != stale {
			t.Errorf("after %s: %v\n%s", after, got, out)
		}
		if !stale {
			continue
		}
		if _, err := apply(t, "--source", "snapshots", "--yes"); err == nil || len(a.Calls) != 0 ||
			!strings.Contains(err.Error(), "the newest sample is 3h0m0s old") {
			t.Errorf("%v, calls %q", err, a.Calls)
		}
	}
	// Sparse sampling never stretches the limit past a day.
	now = func() time.Time { return taken }
	snapshots(t, a.Info.Server, 80*time.Hour, 5)
	now = func() time.Time { return taken.Add(25 * time.Hour) }
	out, err := apply(t, "--source", "snapshots")
	if err != nil {
		t.Fatal(err)
	}
	contains(t, out, "apply takes up to 24h0m0s", "would change nothing: the newest sample")
}

// exporter is a Prometheus with MySQL series. ids are the server_id of equal
// parts of the range, one after the other; zero means the exporter gives none
// there. lag is how old its newest sample is.
func exporter(t *testing.T, ids []int, lag time.Duration) string {
	t.Helper()
	// Each series by a part of its query: where it starts and how it grows.
	series := map[string][2]float64{
		"mysql_global_status_innodb_buffer_pool_read_requests": {0, 9000},
		"mysql_global_status_innodb_buffer_pool_reads":         {0, 10},
		"mysql_global_status_connections":                      {0, 100},
		"mysql_global_status_connection_errors_total":          {0, 5},
		"mysql_global_status_max_used_connections":             {100, 0},
		"clamp_min(mysql_global_status_uptime":                 {1_000_000, 0},
	}
	if slices.ContainsFunc(ids, func(id int) bool { return id != 0 }) {
		series["mysql_global_variables_server_id"] = [2]float64{}
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		start, _ := strconv.ParseFloat(q.Get("start"), 64)
		end, _ := strconv.ParseFloat(q.Get("end"), 64)
		step, _ := strconv.ParseFloat(q.Get("step"), 64)
		result := []any{}
		for part, s := range series {
			query := q.Get("query")
			named := strings.Contains(query, part+"{") || strings.Contains(query, part+"}") ||
				(strings.HasPrefix(part, "clamp_min") && strings.Contains(query, part))
			if !named {
				continue
			}
			var values [][2]any
			for at, i := start, 0; at <= end-lag.Seconds(); at, i = at+step, i+1 {
				v := s[0] + s[1]*float64(i)
				if part == "mysql_global_variables_server_id" {
					if v = float64(ids[min(int((at-start)/(end-start)*float64(len(ids))), len(ids)-1)]); v == 0 {
						continue
					}
				}
				values = append(values, [2]any{at, strconv.FormatFloat(v, 'f', -1, 64)})
			}
			result = append(result, map[string]any{"metric": map[string]string{}, "values": values})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "success", "data": map[string]any{"resultType": "matrix", "result": result},
		})
	}))
	t.Cleanup(server.Close)
	return server.URL
}

const selector = `instance="db:9104"`

// mysqlExported is a MySQL server with server_id 7 whose history is read from
// an exporter.
func mysqlExported(t *testing.T, lag time.Duration, ids ...int) (*fake.Adapter, string) {
	t.Helper()
	a, dir := useChanges(t)
	saveTarget(t, config.Target{Engine: "mysql", Host: "db.example.com",
		Prometheus: &config.Prometheus{URL: exporter(t, ids, lag), Selector: selector}})
	a.Info.Version = "8.4.3"
	a.Config.Settings = map[string]engine.Setting{}
	for name, value := range map[string]string{
		"server_id": "7", "max_connections": "100", "innodb_buffer_pool_size": "134217728",
		"sort_buffer_size": "262144", "join_buffer_size": "262144", "read_buffer_size": "131072",
		"read_rnd_buffer_size": "262144", "thread_stack": "1048576", "tmp_table_size": "16777216",
		"max_heap_table_size": "16777216", "binlog_cache_size": "32768",
	} {
		a.Config.Settings[name] = engine.Setting{Value: value}
	}
	return a, dir
}

func mysqlApply(t *testing.T, extra ...string) (string, error) {
	t.Helper()
	return apply(t, slices.Concat([]string{"--source", "prometheus", "--window", "48h"}, extra)...)
}

func TestApplyPrometheusNeedsTheSelector(t *testing.T) {
	a, _ := mysqlExported(t, 0, 7)
	out, err := mysqlApply(t)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	contains(t, out, "Prometheus selector: "+selector, "--confirm-selector '"+selector+"'", "would change nothing")
	for _, extra := range [][]string{nil, {"--confirm-selector", `instance="other"`}} {
		if _, err := mysqlApply(t, append(extra, "--yes")...); err == nil ||
			!strings.Contains(err.Error(), "--confirm-selector") || len(a.Calls) != 0 {
			t.Errorf("%q: %v, calls %q", extra, err, a.Calls)
		}
	}
	if _, err := apply(t, "--confirm-selector", selector, "--yes"); err == nil ||
		!strings.Contains(err.Error(), "applies to --source prometheus only") {
		t.Errorf("without prometheus: %v", err)
	}

	// Old samples are refused however the selector is confirmed.
	a, _ = mysqlExported(t, 3*time.Hour, 7)
	if _, err := mysqlApply(t, "--confirm-selector", selector, "--yes"); err == nil ||
		!strings.Contains(err.Error(), "the newest sample is") || len(a.Calls) != 0 {
		t.Errorf("stale: %v, calls %q", err, a.Calls)
	}
}

func TestApplyPrometheusServerID(t *testing.T) {
	a, dir := mysqlExported(t, 0, 8)
	_, err := mysqlApply(t, "--confirm-selector", selector, "--yes")
	if err == nil || !strings.Contains(err.Error(), "include server_id 8") || len(a.Calls) != 0 ||
		len(files(t, dir, "*")) != 0 {
		t.Errorf("another server: %v, calls %q", err, a.Calls)
	}

	a, _ = mysqlExported(t, 0, 7)
	out, err := mysqlApply(t, "--confirm-selector", selector, "--yes")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	contains(t, out, "has the connected server's server_id, 7")
	if len(a.Calls) == 0 || strings.Contains(out, "could not be verified") {
		t.Errorf("calls %q\n%s", a.Calls, out)
	}

	a, _ = mysqlExported(t, 0, 0)
	if _, err := mysqlApply(t, "--yes"); err == nil || len(a.Calls) != 0 {
		t.Errorf("unconfirmed: %v", err)
	}
	for _, extra := range [][]string{nil, {"--yes"}} {
		out, err = mysqlApply(t, append(extra, "--confirm-selector", selector)...)
		if err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		contains(t, out, "could not be verified")
	}
	if len(a.Calls) == 0 {
		t.Errorf("nothing applied:\n%s", out)
	}
}

// Every sample counts, not the newest alone: the counters of another server
// would drive the advice.
func TestApplyPrometheusMixedServerIDs(t *testing.T) {
	firstOnly := make([]int, 500) // the sample before the window, or its first
	for i := range firstOnly {
		firstOnly[i] = 7
	}
	firstOnly[0] = 8
	for name, ids := range map[string][]int{
		"8 then 7": {8, 7}, "7 then 8 then 7": {7, 8, 7}, "first": firstOnly, "a gap between": {8, 0, 7},
	} {
		a, dir := mysqlExported(t, 0, ids...)
		_, err := mysqlApply(t, "--confirm-selector", selector, "--yes")
		if err == nil || !strings.Contains(err.Error(), "include server_id 8,") || len(a.Calls) != 0 ||
			len(files(t, dir, "*")) != 0 {
			t.Errorf("%s: %v, calls %q", name, err, a.Calls)
			continue
		}
		if strings.Contains(err.Error(), "unknown at") {
			t.Errorf("%s: %v", name, err)
		}
		_, window, found := strings.Cut(err.Error(), "such as --window ")
		if name == "first" || !found {
			if name != "first" {
				t.Errorf("%s: no window suggested: %v", name, err)
			}
			continue
		}
		window, _, _ = strings.Cut(window, "\n")
		// The exporter lays the same ids over any range, so only the form of the
		// suggestion can be checked here.
		if d, err := time.ParseDuration(window); err != nil || d <= 0 || d >= 48*time.Hour/time.Duration(len(ids)) {
			t.Errorf("%s: window %q: %v", name, window, err)
		}
	}

}

// Once a sample names the server, one that names none cannot be told from
// another server's, whatever is confirmed.
func TestApplyPrometheusPartlyUnnamed(t *testing.T) {
	start := make([]int, 500) // the sample before the window, or its first
	for i := range start {
		start[i] = 7
	}
	start[0] = 0
	for name, c := range map[string]struct {
		ids    []int
		window bool // one can be suggested
	}{
		"none, then 7":    {[]int{0, 0, 7}, true},
		"7, none, 7":      {[]int{7, 0, 7}, true},
		"the lead-in":     {start, true},
		"only at the end": {[]int{7, 7, 0}, false},
	} {
		a, dir := mysqlExported(t, 0, c.ids...)
		dry, err := mysqlApply(t, "--confirm-selector", selector)
		if err != nil {
			t.Fatalf("%s: %v\n%s", name, err, dry)
		}
		contains(t, dry, "would change nothing", "samples behind the selector name no server_id")
		_, err = mysqlApply(t, "--confirm-selector", selector, "--yes")
		if err == nil || len(a.Calls) != 0 || len(files(t, dir, "*")) != 0 {
			t.Errorf("%s: %v, calls %q", name, err, a.Calls)
			continue
		}
		_, window, found := strings.Cut(err.Error(), "such as --window ")
		if found != c.window || (!c.window && !strings.Contains(err.Error(), "wait for more samples")) {
			t.Errorf("%s: %v", name, err)
		}
		if !found {
			continue
		}
		window, _, _ = strings.Cut(window, "\n")
		if d, err := time.ParseDuration(window); err != nil || d <= 0 || d >= 48*time.Hour {
			t.Errorf("%s: window %q: %v", name, window, err)
		}
	}
}

// Only a server that names itself in its samples is held to every sample doing
// so, and another name is the reason given first.
func TestPartlyUnnamedIsMySQLOnly(t *testing.T) {
	sample := func(id string) history.Sample {
		return history.Sample{At: now().Add(-time.Hour), Server: engine.Identity{ID: id}}
	}
	gate := func(engineName string, used ...history.Sample) error {
		an := &analysis{history: &historyInput{used: used}}
		an.snapshot.CollectedAt = now()
		an.conf.Settings = map[string]engine.Setting{serverIDSetting: {Value: "7"}}
		confirmed := selector
		_, err := historyGate(an, config.Target{Engine: engineName,
			Prometheus: &config.Prometheus{Selector: selector}}, recommendOptions{source: sourcePrometheus}, &confirmed)
		return err
	}
	if err := gate("postgres", sample("7"), sample("")); err != nil {
		t.Errorf("postgres: %v", err)
	}
	if err := gate("mysql", sample("7"), sample("")); err == nil ||
		!strings.Contains(err.Error(), "1 of 2 samples behind the selector name no server_id") {
		t.Errorf("mysql: %v", err)
	}
	if err := gate("mysql", sample("7"), sample(""), sample("8")); err == nil ||
		!strings.Contains(err.Error(), "include server_id 8,") || strings.Contains(err.Error(), "name no server_id") {
		t.Errorf("another server: %v", err)
	}
}

// fixedSource is a history with a sample before the range.
type fixedSource history.Series

func (f fixedSource) Series(context.Context, time.Time, time.Time) (history.Series, error) {
	return history.Series(f), nil
}

// The sample before the range that the analysis uses is one of those checked.
func TestReadKeepsTheLeadIn(t *testing.T) {
	at := func(ago time.Duration, id string) history.Sample {
		return history.Sample{At: now().Add(-ago), Server: engine.Identity{ID: id}}
	}
	h := &historyInput{window: time.Hour, source: fixedSource{
		Before:  []history.Sample{at(65*time.Minute, "8")},
		Samples: []history.Sample{at(55*time.Minute, "7"), at(45*time.Minute, "7"), at(35*time.Minute, "7")},
	}}
	// Without counters the analysis has nothing to show, which is beside the point.
	_, _ = h.read(context.Background(), engine.Identity{}, nil)
	if _, err := checkServerID(h.used, "7", time.Minute, true); err == nil || !strings.Contains(err.Error(), "server_id 8") {
		t.Errorf("%v, used %+v", err, h.used)
	}
}

// The suggested window starts two sampling intervals after the switch.
func TestAfterSwitch(t *testing.T) {
	rest := []history.Sample{{At: now().Add(-3 * time.Hour)}, {At: now().Add(-2 * time.Hour),
		Server: engine.Identity{ID: "7"}}}
	got := afterSwitch(rest, "7", 5*time.Minute)
	if !strings.HasSuffix(got, "--window 1h49m") && !strings.HasSuffix(got, "--window 1h50m") {
		t.Errorf("suggestion %q", got)
	}
	for _, rest := range [][]history.Sample{nil, rest[:1]} {
		if got := afterSwitch(rest, "7", time.Minute); !strings.HasPrefix(got, "wait for more samples") {
			t.Errorf("none yet: %q", got)
		}
	}
}

// Database counters are summed, so one new or reset database must not make
// them look younger than the raise when the others are older, or of unknown age.
func TestRepeatRaiseGoesByTheOldestDatabase(t *testing.T) {
	for oldest, raised := range map[time.Duration]bool{50 * time.Hour: true, 200 * time.Hour: false, 0: false} {
		a, _ := useChanges(t)
		if out, err := apply(t, "--yes"); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		for knob := range a.Persisted {
			a.StoredAges[knob] = 100 * time.Hour
		}
		a.Snapshot.Windows = map[string]time.Duration{"pg_stat_database": 30 * time.Hour}
		a.Snapshot.OldestWindows = map[string]time.Duration{"pg_stat_database": oldest}
		out, err := apply(t, "--yes")
		if err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		if got := liveValue(a, "work_mem") == "16384"; got != raised {
			t.Errorf("oldest %s: raised %v\n%s", oldest, got, out)
		}
	}
}

// A value set with SET GLOBAL has a time too, and is not raised twice either.
func TestRuntimeValueIsNotRaisedOnTheSameCounters(t *testing.T) {
	for age, raised := range map[time.Duration]bool{time.Hour: false, 100 * time.Hour: true, 0: false} {
		a, _ := mysqlExported(t, 0, 7)
		a.Changed = map[string]time.Duration{"max_connections": age}
		out, err := mysqlApply(t, "--confirm-selector", selector, "--yes")
		if err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		if got := liveValue(a, "max_connections") != "100"; got != raised {
			t.Errorf("set %s ago: raised %v\n%s", age, got, out)
		}
	}
}

// Under --yes the advice and what is skipped come before the first change, and
// once.
func TestYesSaysEverythingBeforeTheFirstChange(t *testing.T) {
	a, _ := useChanges(t)
	a.Problems = map[string]string{"random_page_cost": "set for a role"}
	a.Reloaded = map[string]time.Duration{"work_mem": time.Minute}
	out, err := apply(t, "--yes")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	begins := strings.Index(out, " begins. Roll back with")
	for _, want := range []string{
		"work_mem: confidence medium, risk caution", "queries spill sorts or hashes to temporary files",
		"note: capped to 2x per run", "random_page_cost: set for a role", "comes from a configuration file",
	} {
		if at := strings.Index(out, want); at < 0 || at > begins {
			t.Errorf("%q is not before the first change:\n%s", want, out)
		}
	}
	if strings.Count(out, "Refused:") != 1 || strings.Count(out, "Details:") != 1 {
		t.Errorf("printed twice:\n%s", out)
	}
}

// The dry run warns of the same.
func TestDryRunWarnsOfAReload(t *testing.T) {
	a, _ := useChanges(t)
	a.Reloaded = map[string]time.Duration{"work_mem": time.Minute}
	out, err := apply(t)
	if err != nil {
		t.Fatal(err)
	}
	contains(t, out, "work_mem: its value comes from a configuration file")
}

// A pool that ends short is reported with the size it has.
func TestAppliedShowsTheSizeReached(t *testing.T) {
	var b strings.Builder
	step := change.Step{Knob: "innodb_buffer_pool_size", From: "1024", To: "2048", Reached: "2040", Unit: "B"}
	printResult(&lines{w: &b}, change.Result{ID: "x", Applied: []change.Step{step}}, true, true)
	contains(t, b.String(), "innodb_buffer_pool_size: 1024 -> 2040 (unit B), requested 2048, within 0.5%")
}

// The counting of stored samples begins with the first one.
func TestApplyPrometheusOnTheSameCounters(t *testing.T) {
	for age, raised := range map[time.Duration]bool{time.Hour: false, 100 * time.Hour: true} {
		a, _ := mysqlExported(t, 0, 7)
		a.Persisted = map[string]string{"max_connections": "100"}
		a.StoredAges = map[string]time.Duration{"max_connections": age}
		out, err := mysqlApply(t, "--confirm-selector", selector, "--yes")
		if err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		if got := liveValue(a, "max_connections") != "100"; got != raised {
			t.Errorf("stored %s ago: raised %v\n%s", age, got, out)
		}
		if !raised {
			contains(t, out, "max_connections: ", "collect snapshots after the change")
		}
	}
}
