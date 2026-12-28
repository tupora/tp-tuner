// SPDX-License-Identifier: FSL-1.1-ALv2

package prometheus

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/tupora/tp-tuner/internal/config"
)

var aggregation = regexp.MustCompile(`^(?:sum|max) (by|without) \(([^)]*)\) \((pg_[a-z_]+)\{`)

// aggregatingServer holds the raw series of each exporter metric, as label
// sets, and groups them as Prometheus would. Every series grows by one a second
// and has a value at every grid point.
func aggregatingServer(t *testing.T, data map[string][]map[string]string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m := aggregation.FindStringSubmatch(r.URL.Query().Get("query"))
		if m == nil {
			http.Error(w, "unexpected query", http.StatusBadRequest)
			return
		}
		listed := strings.Split(m[2], ", ")
		groups := map[string]map[string]string{}
		sizes := map[string]float64{}
		for _, series := range data[m[3]] {
			labels := maps.Clone(series)
			maps.DeleteFunc(labels, func(name, _ string) bool {
				return slices.Contains(listed, name) == (m[1] == "without")
			})
			key, _ := json.Marshal(labels)
			groups[string(key)] = labels
			sizes[string(key)]++
		}
		start, _ := strconv.ParseFloat(r.URL.Query().Get("start"), 64)
		end, _ := strconv.ParseFloat(r.URL.Query().Get("end"), 64)
		step, _ := strconv.ParseFloat(r.URL.Query().Get("step"), 64)
		result := []any{}
		for _, key := range slices.Sorted(maps.Keys(groups)) {
			var pairs [][2]any
			for at := start; at <= end; at += step {
				pairs = append(pairs, [2]any{at, strconv.FormatFloat(sizes[key]*(at-start), 'f', -1, 64)})
			}
			result = append(result, map[string]any{"metric": groups[key], "values": pairs})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "success", "data": map[string]any{"resultType": "matrix", "result": result},
		})
	}))
	t.Cleanup(server.Close)
	return server
}

// requiredSeries gives every required metric the same series.
func requiredSeries(series ...map[string]string) map[string][]map[string]string {
	return map[string][]map[string]string{
		"pg_stat_database_blks_hit":    series,
		"pg_stat_database_blks_read":   series,
		"pg_stat_database_xact_commit": series,
	}
}

func labelSet(extra ...string) map[string]string {
	labels := map[string]string{"instance": "db1", "job": "pg", "datid": "1", "datname": "a"}
	for i := 0; i+1 < len(extra); i += 2 {
		labels[extra[i]] = extra[i+1]
	}
	return labels
}

func TestDatabasesAreAddedUp(t *testing.T) {
	server := aggregatingServer(t, requiredSeries(labelSet(), labelSet("datid", "2", "datname", "b")))
	a := analyze(t, newSource(t, config.Prometheus{URL: server.URL}))
	if got := a.Totals["pg_stat_database.blks_hit"]; got != 2*180 {
		t.Errorf("blks_hit = %v, want 360", got)
	}
}

func TestSeriesOfSeveralServersAreNotAddedUp(t *testing.T) {
	for _, label := range []string{"job", "replica", "cluster", "instance"} {
		t.Run(label, func(t *testing.T) {
			server := aggregatingServer(t, requiredSeries(labelSet(label, "x"), labelSet(label, "y")))
			_, err := newSource(t, config.Prometheus{URL: server.URL}).Series(context.Background(), from, to)
			want := "differ in " + label + " (x, y): narrow it to one server"
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("err = %v, want %q", err, want)
			}
		})
	}
}

// The error repeats label values the server sent, which must not show the
// credentials.
func TestDifferingLabelsHideCredentials(t *testing.T) {
	const token = "s3cret-bearer-value"
	t.Setenv("PROM_TOKEN", token)
	server := aggregatingServer(t, requiredSeries(labelSet("job", token), labelSet("job", "y")))
	cfg := config.Prometheus{URL: server.URL, BearerTokenEnv: "PROM_TOKEN"}
	_, err := newSource(t, cfg).Series(context.Background(), from, to)
	if err == nil || !strings.Contains(err.Error(), "differ in job (***, y)") || strings.Contains(err.Error(), token) {
		t.Errorf("err = %v", err)
	}
}

func TestDifferingLabels(t *testing.T) {
	var series []Series
	for i := range 7 {
		series = append(series, Series{Labels: map[string]string{"job": "pg", "instance": strconv.Itoa(i)}})
	}
	series[0].Labels["replica"] = "1"
	const want = "instance (0, 1, 2, 3, 4, and 2 more), replica ((none), 1)"
	if got := differing(series); got != want {
		t.Errorf("differing = %q, want %q", got, want)
	}
}
