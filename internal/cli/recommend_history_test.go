// SPDX-License-Identifier: FSL-1.1-ALv2

package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tupora/tp-tuner/internal/config"
	"github.com/tupora/tp-tuner/internal/engine"
	"github.com/tupora/tp-tuner/internal/engine/fake"
	"github.com/tupora/tp-tuner/internal/recommend"
	"github.com/tupora/tp-tuner/internal/store"
)

// storeFixture stores snapshots of "prod" spread over span and ending now.
// Between the first and the last, the counters grow by the fake adapter's
// sample values, whatever the span.
func storeFixture(t *testing.T, span time.Duration, count int) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "snapshots.db")
	t.Setenv(store.EnvPath, path)
	s, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	for i := range count {
		share := 0.0
		if count > 1 {
			share = float64(i) / float64(count-1)
		}
		metrics := map[string]float64{}
		for name, delta := range fake.New().Snapshot.Metrics {
			metrics[name] = 7*delta + share*delta
		}
		elapsed := time.Duration(share * float64(span))
		snap := engine.Snapshot{
			Metrics:     metrics,
			CollectedAt: now().Add(elapsed - span),
			Uptime:      100*time.Hour + elapsed,
		}
		if err := s.Save(context.Background(), "prod", "postgres", snap, engine.MetricKinds("postgres")); err != nil {
			t.Fatal(err)
		}
	}
}

// recommendJSON runs "recommend prod" with host flags and returns the report.
func recommendJSON(t *testing.T, args ...string) recommend.Report {
	t.Helper()
	out, err := run(t, slices.Concat([]string{"recommend", "prod", "--format", "json"}, hostArgs, args)...)
	if err != nil {
		t.Fatal(err)
	}
	var r recommend.Report
	if err := json.Unmarshal([]byte(out), &r); err != nil {
		t.Fatalf("decode %s: %v", out, err)
	}
	return r
}

// checkDeltaEvidence requires every server statistic to be a delta.
func checkDeltaEvidence(t *testing.T, r recommend.Report) {
	t.Helper()
	statistics := 0
	for _, rec := range r.Recommendations {
		for _, e := range rec.Evidence {
			if !strings.HasPrefix(e.Metric, "pg_stat_") && e.Metric != "cache_hit_ratio" {
				continue
			}
			statistics++
			if !strings.HasPrefix(e.Window, "delta over ") {
				t.Errorf("%s: %s has window %q", rec.Knob, e.Metric, e.Window)
			}
		}
	}
	if statistics == 0 {
		t.Error("no server statistic evidence")
	}
}

func aboveLow(r recommend.Report) int {
	n := 0
	for _, rec := range r.Recommendations {
		if rec.Confidence != recommend.ConfidenceLow {
			n++
		}
	}
	return n
}

func TestRecommendSnapshotsCoveredSpanDrivesConfidence(t *testing.T) {
	// The live adapter must not be asked for metrics.
	a := fake.New()
	a.Snapshot = engine.Snapshot{Metrics: map[string]float64{"pg_stat_database.temp_files": 1e9}}
	useFake(t, a)

	storeFixture(t, 2*time.Hour, 3)
	short := recommendJSON(t, "--source", "snapshots")
	if len(short.Recommendations) == 0 || aboveLow(short) != 0 {
		t.Errorf("2h: %d recommendations, %d above low", len(short.Recommendations), aboveLow(short))
	}
	warnings := strings.Join(short.Warnings, "\n")
	for _, want := range []string{"observation window is 2h0m0s, under 24h", "requested window 7d, data covers 2h0m0s"} {
		if !strings.Contains(warnings, want) {
			t.Errorf("2h warnings miss %q: %v", want, short.Warnings)
		}
	}
	checkDeltaEvidence(t, short)

	storeFixture(t, 48*time.Hour, 3)
	long := recommendJSON(t, "--source", "snapshots", "--window", "7d")
	if aboveLow(long) == 0 {
		t.Errorf("48h: every recommendation is low: %+v", long.Recommendations)
	}
	warnings = strings.Join(long.Warnings, "\n")
	if strings.Contains(warnings, "under 24h") || !strings.Contains(warnings, "requested window 7d, data covers 48h0m0s") {
		t.Errorf("48h warnings = %v", long.Warnings)
	}
	checkDeltaEvidence(t, long)
	for _, rec := range long.Recommendations {
		for _, e := range rec.Evidence {
			if e.Metric == "pg_stat_database.temp_files" && (e.Value != "200" || e.Window != "delta over 48h0m0s") {
				t.Errorf("temp_files evidence = %+v", e)
			}
		}
	}

	// A window the data fills raises no window warning.
	full := recommendJSON(t, "--source", "snapshots", "--window", "2d")
	if w := strings.Join(full.Warnings, "\n"); strings.Contains(w, "requested window") {
		t.Errorf("warnings = %v", full.Warnings)
	}
}

func TestRecommendSnapshotsNeedsTwo(t *testing.T) {
	useFake(t, fake.New())
	for count := range 2 {
		storeFixture(t, time.Hour, count)
		_, err := run(t, append([]string{"recommend", "prod", "--source", "snapshots"}, hostArgs...)...)
		want := fmt.Sprintf("from %d sample(s)", count)
		if err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "tp-tuner collect prod") {
			t.Errorf("%d snapshots: err = %v", count, err)
		}
	}
}

func TestRecommendSnapshotsAllDropped(t *testing.T) {
	useFake(t, fake.New())
	path := filepath.Join(t.TempDir(), "snapshots.db")
	t.Setenv(store.EnvPath, path)
	s, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	for i, value := range []float64{10, 5} {
		snap := engine.Snapshot{
			Metrics:     map[string]float64{"pg_stat_database.blks_hit": value},
			CollectedAt: now().Add(time.Duration(i-2) * time.Minute),
		}
		if err := s.Save(context.Background(), "prod", "postgres", snap, engine.MetricKinds("postgres")); err != nil {
			t.Fatal(err)
		}
	}
	_ = s.Close()
	_, err = run(t, append([]string{"recommend", "prod", "--source", "snapshots"}, hostArgs...)...)
	if err == nil || !strings.Contains(err.Error(), "no usable interval") {
		t.Fatalf("err = %v", err)
	}
}

// Snapshots of another server are left out of a recommendation, and "snapshots"
// shows that a target holds them.
func TestRecommendSnapshotsOfAnotherServer(t *testing.T) {
	connected := engine.Identity{ID: "7", Endpoint: "db:5432", Role: engine.RolePrimary, Instance: "start-1"}
	clone := engine.Identity{ID: "7", Endpoint: "copy:5432", Role: engine.RolePrimary, Instance: "start-2"}
	a := fake.New()
	a.Info.Server = connected
	useFake(t, a)

	// Each server is given the snapshots taken that many hours ago.
	fill := func(hours map[engine.Identity][]int) {
		t.Helper()
		path := filepath.Join(t.TempDir(), "snapshots.db")
		t.Setenv(store.EnvPath, path)
		s, err := store.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = s.Close() }()
		for server, ages := range hours {
			for _, age := range ages {
				metrics := map[string]float64{}
				for name, delta := range fake.New().Snapshot.Metrics {
					metrics[name] = delta * float64(100-age)
				}
				snap := engine.Snapshot{
					Metrics: metrics, Server: server,
					CollectedAt: now().Add(-time.Duration(age) * time.Hour),
				}
				if err := s.Save(context.Background(), "prod", "postgres", snap, engine.MetricKinds("postgres")); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	args := slices.Concat([]string{"recommend", "prod", "--source", "snapshots"}, hostArgs)

	fill(map[engine.Identity][]int{connected: {3, 1}, clone: {30, 2}})
	r := recommendJSON(t, "--source", "snapshots")
	warnings := strings.Join(r.Warnings, "\n")
	for _, want := range []string{
		"left out 2 of 4 snapshot(s) that belong to another server than the connected one " +
			"(different endpoint and server process)",
		"data covers 2h0m0s",
	} {
		if !strings.Contains(warnings, want) {
			t.Errorf("warnings miss %q: %v", want, r.Warnings)
		}
	}

	out, err := run(t, "snapshots", "prod")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"from 2 servers or addresses", "primary copy:5432, server ID 7: 2 snapshot(s)",
		"primary db:5432, server ID 7: 2 snapshot(s)",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output misses %q:\n%s", want, out)
		}
	}

	out, err = run(t, "snapshots", "prod", "--format", "json")
	if err != nil {
		t.Fatal(err)
	}
	var list snapshotList
	if err := json.Unmarshal([]byte(out), &list); err != nil {
		t.Fatal(err)
	}
	got := map[engine.Identity]int{}
	for _, s := range list.Snapshots {
		got[engine.Identity{ID: s.ServerID, Endpoint: s.Endpoint, Role: s.Role, Instance: s.Instance}]++
	}
	if !maps.Equal(got, map[engine.Identity]int{connected: 2, clone: 2}) {
		t.Errorf("snapshot identities = %v", got)
	}

	fill(map[engine.Identity][]int{connected: {1}, clone: {30, 2}})
	_, err = run(t, args...)
	if err == nil || !strings.Contains(err.Error(), "from 1 sample(s)") ||
		!strings.Contains(err.Error(), "left out 2 of 3 snapshot(s)") {
		t.Errorf("one matching: err = %v", err)
	}

	fill(map[engine.Identity][]int{clone: {30, 2}})
	_, err = run(t, args...)
	if err == nil || !strings.Contains(err.Error(), "all 2 snapshot(s) of the last 7d belong to another server") {
		t.Errorf("none matching: err = %v", err)
	}
}

func TestSnapshotSourceNeedsMetricKinds(t *testing.T) {
	_, err := openHistory(sourceSnapshots, "prod", config.Target{Engine: "nokinds"}, "7d")
	if err == nil || !strings.Contains(err.Error(), `engine "nokinds"`) || !strings.Contains(err.Error(), "metric kinds") {
		t.Errorf("err = %v", err)
	}
}

// promServer answers every range query on a grid: the value of an exporter
// metric grows by its step size at each point.
func promServer(t *testing.T, growth map[string]float64) string {
	t.Helper()
	name := regexp.MustCompile(`\((pg_[a-z_]+)\{`)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		start, _ := strconv.ParseFloat(q.Get("start"), 64)
		end, _ := strconv.ParseFloat(q.Get("end"), 64)
		step, _ := strconv.ParseFloat(q.Get("step"), 64)
		result := []any{}
		if each, ok := growth[name.FindStringSubmatch(q.Get("query"))[1]]; ok {
			var values [][2]any
			for at, i := start, 0; at <= end; at, i = at+step, i+1 {
				values = append(values, [2]any{at, strconv.FormatFloat(each*float64(i), 'f', -1, 64)})
			}
			result = append(result, map[string]any{"metric": map[string]string{"instance": "db"}, "values": values})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "success", "data": map[string]any{"resultType": "matrix", "result": result},
		})
	}))
	t.Cleanup(server.Close)
	return server.URL
}

func TestRecommendPrometheus(t *testing.T) {
	useFake(t, fake.New())
	url := promServer(t, map[string]float64{
		"pg_stat_database_blks_hit":    900,
		"pg_stat_database_blks_read":   100,
		"pg_stat_database_xact_commit": 500,
		"pg_stat_database_temp_files":  2,
		"pg_stat_database_temp_bytes":  40 << 20,
	})
	err := config.Save(os.Getenv(config.EnvPath), &config.Config{Targets: map[string]config.Target{
		"prod": {Engine: "postgres", Host: "db.example.com", Prometheus: &config.Prometheus{URL: url}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	r := recommendJSON(t, "--source", "prometheus", "--window", "48h")
	checkDeltaEvidence(t, r)
	if aboveLow(r) == 0 {
		t.Errorf("recommendations = %+v", r.Recommendations)
	}
	warnings := strings.Join(r.Warnings, "\n")
	if !strings.Contains(warnings, "optional metrics") || strings.Contains(warnings, "under 24h") ||
		strings.Contains(warnings, "requested window") {
		t.Errorf("warnings = %v", r.Warnings)
	}
}

func TestRecommendSourceErrors(t *testing.T) {
	useFake(t, fake.New())
	t.Setenv(store.EnvPath, filepath.Join(t.TempDir(), "snapshots.db"))
	cases := map[string][]string{
		`unknown source "csv" (want live, snapshots, prometheus)`: {"--source", "csv"},
		"--window applies to history only":                        {"--window", "7d"},
		"--source live reads the counters":                        {"--source", "live", "--window", ""},
		"--window: invalid duration":                              {"--source", "snapshots", "--window", "week"},
		"--window must be greater than 0":                         {"--source", "snapshots", "--window", "0"},
		"no prometheus block":                                     {"--source", "prometheus"},
	}
	for want, args := range cases {
		_, err := run(t, slices.Concat([]string{"recommend", "prod"}, hostArgs, args)...)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%v: err = %v, want %q", args, err, want)
		}
	}
	if _, err := run(t, slices.Concat([]string{"recommend", "prod", "--source", "live"}, hostArgs)...); err != nil {
		t.Errorf("--source live: %v", err)
	}
}

// After a failover the snapshots of the earlier primary count, and the report
// says how many there are.
func TestRecommendSnapshotsOfAnEarlierPrimary(t *testing.T) {
	a := fake.New()
	a.Info.Server = engine.Identity{ID: "7", Endpoint: "db:3306", Role: engine.RolePrimary}
	a.Info.Predecessors = []string{"6"}
	useFake(t, a)
	path := filepath.Join(t.TempDir(), "snapshots.db")
	t.Setenv(store.EnvPath, path)
	s, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	for age, id := range map[int]string{5: "6", 4: "6", 3: "6", 2: "7", 1: "7"} {
		metrics := map[string]float64{}
		for name, delta := range fake.New().Snapshot.Metrics {
			metrics[name] = delta * float64(100-age)
		}
		server := a.Info.Server
		server.ID = id
		snap := engine.Snapshot{Metrics: metrics, Server: server, CollectedAt: now().Add(-time.Duration(age) * time.Hour)}
		if err := s.Save(context.Background(), "prod", "postgres", snap, engine.MetricKinds("postgres")); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	got := strings.Join(recommendJSON(t, "--source", "snapshots").Warnings, "\n")
	// Two hours of the one, one of the other, and not the hour between them.
	for _, want := range []string{"3 of 5 snapshot(s) are of an earlier primary at this address", "data covers 3h0m0s"} {
		if !strings.Contains(got, want) {
			t.Errorf("warnings miss %q: %s", want, got)
		}
	}
	if strings.Contains(got, "left out") {
		t.Errorf("warnings = %s", got)
	}
}

// TestRulesDoNotKnowTheSource keeps history handling out of the rules.
func TestRulesDoNotKnowTheSource(t *testing.T) {
	var files []string
	for _, pattern := range []string{"../engine/postgres/rules*.go", "../engine/mysql/rules*.go", "../rules/*.go"} {
		found, err := filepath.Glob(pattern)
		if err != nil || len(found) == 0 {
			t.Fatalf("%s: %v, %v", pattern, found, err)
		}
		files = append(files, found...)
	}
	source := regexp.MustCompile(`snapshots|prometheus|Covered`)
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if word := source.Find(b); word != nil {
			t.Errorf("%s mentions %q", f, word)
		}
	}
}

// The ages of the live server's statistics views say nothing about deltas.
func TestRecommendHistoryIgnoresSourceWindows(t *testing.T) {
	a := fake.New()
	useFake(t, a)
	storeFixture(t, 48*time.Hour, 3)
	want := recommendJSON(t, "--source", "snapshots", "--window", "2d")

	a.Snapshot.Windows = map[string]time.Duration{
		"pg_stat_database":     time.Hour,
		"pg_stat_checkpointer": time.Hour,
		"pg_stat_wal":          0, // unknown start
	}
	// A live read is affected, so the windows above do matter.
	if w := strings.Join(recommendJSON(t).Warnings, "\n"); !strings.Contains(w, "window of pg_stat_database") ||
		!strings.Contains(w, "start of pg_stat_wal statistics is unknown") {
		t.Fatalf("live warnings = %s", w)
	}

	got := recommendJSON(t, "--source", "snapshots", "--window", "2d")
	if !reflect.DeepEqual(got, want) {
		t.Errorf("report = %+v\nwant %+v", got, want)
	}
	if aboveLow(got) == 0 {
		t.Errorf("every recommendation is low: %+v", got.Recommendations)
	}
	checkDeltaEvidence(t, got)
	for _, rec := range got.Recommendations {
		for _, e := range rec.Evidence {
			if e.Window != "current" && e.Window != "delta over 48h0m0s" {
				t.Errorf("%s: %s has window %q", rec.Knob, e.Metric, e.Window)
			}
		}
	}
}
