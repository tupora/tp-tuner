// SPDX-License-Identifier: FSL-1.1-ALv2

package prometheus

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tupora/tp-tuner/internal/config"
	"github.com/tupora/tp-tuner/internal/history"
)

var (
	from = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	to   = from.Add(3 * time.Minute)
)

var exporterName = regexp.MustCompile(`\((pg_[a-z_]+)\{`)

// fakeServer answers range queries from data: exporter metric name to one
// value per grid point, starting at from.
func fakeServer(t *testing.T, data map[string][]float64, check func(*http.Request)) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if check != nil {
			check(r)
		}
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/query_range" {
			http.NotFound(w, r)
			return
		}
		name := exporterName.FindStringSubmatch(r.URL.Query().Get("query"))[1]
		start, _ := strconv.ParseFloat(r.URL.Query().Get("start"), 64)
		step, _ := strconv.ParseFloat(r.URL.Query().Get("step"), 64)
		result := []any{}
		if values, ok := data[name]; ok {
			var pairs [][2]any
			for i, v := range values {
				pairs = append(pairs, [2]any{start + float64(i)*step, strconv.FormatFloat(v, 'f', -1, 64)})
			}
			result = append(result, map[string]any{"metric": map[string]string{"instance": "db1"}, "values": pairs})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "success", "data": map[string]any{"resultType": "matrix", "result": result},
		})
	}))
	t.Cleanup(server.Close)
	return server
}

// required holds the three metrics that must exist.
func required() map[string][]float64 {
	return map[string][]float64{
		"pg_stat_database_blks_hit":    {100, 160, 220, 280},
		"pg_stat_database_blks_read":   {10, 20, 30, 40},
		"pg_stat_database_xact_commit": {0, 1, 2, 3},
	}
}

func newSource(t *testing.T, cfg config.Prometheus) *Source {
	t.Helper()
	s, err := NewSource(cfg, "postgres")
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func analyze(t *testing.T, s *Source) history.Analysis {
	t.Helper()
	series, err := s.Series(context.Background(), from, to)
	if err != nil {
		t.Fatal(err)
	}
	a, err := history.Analyze(series)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestSeries(t *testing.T) {
	data := required()
	data["pg_stat_database_temp_files"] = []float64{5, 6, 7, 9}
	data["pg_stat_checkpointer_num_timed_total"] = []float64{1, 1, 2, 2}
	start := float64(from.Add(-time.Hour).Unix())
	data["pg_postmaster_start_time_seconds"] = []float64{start, start, start, start}
	var queries []string
	server := fakeServer(t, data, func(r *http.Request) {
		queries = append(queries, r.URL.Query().Get("query"))
		if got := r.URL.Query().Get("step"); got != "60" {
			t.Errorf("step = %s", got)
		}
	})

	s := newSource(t, config.Prometheus{URL: server.URL + "/", Selector: `instance="db1"`})
	a := analyze(t, s)
	want := map[string]float64{
		"pg_stat_database.blks_hit":      180,
		"pg_stat_database.blks_read":     30,
		"pg_stat_database.xact_commit":   3,
		"pg_stat_database.temp_files":    4,
		"pg_stat_checkpointer.num_timed": 1,
	}
	if !maps.Equal(a.Totals, want) {
		t.Errorf("totals = %v, want %v", a.Totals, want)
	}
	if a.Covered != 3*time.Minute || a.Uptime != time.Hour+3*time.Minute || a.Restarts != 0 {
		t.Errorf("analysis = %+v", a)
	}
	if first := queries[0]; first != `sum without (datid, datname) (pg_stat_database_blks_hit{instance="db1"})` {
		t.Errorf("query = %s", first)
	}
	if w := s.Warnings(); len(w) != 1 || !strings.Contains(w[0], "optional metrics: ") ||
		!strings.Contains(w[0], "pg_stat_database.temp_bytes") {
		t.Errorf("warnings = %v", w)
	}
}

func TestSeriesWithoutStartTime(t *testing.T) {
	s := newSource(t, config.Prometheus{URL: fakeServer(t, required(), nil).URL})
	a := analyze(t, s)
	if a.Uptime != 0 || !slices.ContainsFunc(s.Warnings(), func(w string) bool {
		return strings.Contains(w, "--collector.postmaster")
	}) {
		t.Errorf("uptime = %v, warnings = %v", a.Uptime, s.Warnings())
	}
}

func TestSeriesCounterReset(t *testing.T) {
	data := required()
	data["pg_stat_database_blks_hit"] = []float64{100, 160, 5, 65}
	a := analyze(t, newSource(t, config.Prometheus{URL: fakeServer(t, data, nil).URL}))
	if a.Resets != 1 || a.Totals["pg_stat_database.blks_hit"] != 120 || a.Covered != 2*time.Minute {
		t.Errorf("analysis = %+v", a)
	}
}

func TestSeriesOldBgwriterName(t *testing.T) {
	data := required()
	data["pg_stat_bgwriter_checkpoints_timed"] = []float64{0, 1, 2, 3}
	data["pg_stat_bgwriter_checkpoints_req_total"] = []float64{0, 2, 4, 6}
	// The newer name wins when both exist.
	data["pg_stat_bgwriter_checkpoints_req"] = []float64{0, 100, 200, 300}
	a := analyze(t, newSource(t, config.Prometheus{URL: fakeServer(t, data, nil).URL}))
	if a.Totals["pg_stat_bgwriter.checkpoints_timed"] != 3 || a.Totals["pg_stat_bgwriter.checkpoints_req"] != 6 {
		t.Errorf("totals = %v", a.Totals)
	}
}

func TestSeriesMissingRequired(t *testing.T) {
	data := required()
	delete(data, "pg_stat_database_blks_read")
	s := newSource(t, config.Prometheus{URL: fakeServer(t, data, nil).URL, Selector: `job="pg"`})
	_, err := s.Series(context.Background(), from, to)
	if err == nil {
		t.Fatal("want an error")
	}
	for _, want := range []string{"pg_stat_database.blks_read", "pg_stat_database_blks_read", `{job="pg"}`,
		"2026-01-01T00:00:00Z", "2026-01-01T00:03:00Z"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("err = %v, want %q", err, want)
		}
	}
}

func TestSeveralInstances(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `{"status":"success","data":{"resultType":"matrix","result":[`+
			`{"metric":{"instance":"b"},"values":[[1,"1"]]},{"metric":{"instance":"a"},"values":[[1,"1"]]}]}}`)
	}))
	t.Cleanup(server.Close)
	_, err := newSource(t, config.Prometheus{URL: server.URL}).Series(context.Background(), from, to)
	if err == nil || !strings.Contains(err.Error(), "matches 2 series of pg_stat_database_blks_hit, which differ in instance (a, b)") {
		t.Fatalf("err = %v", err)
	}
}

func TestStepFollowsWindow(t *testing.T) {
	for window, want := range map[time.Duration]string{
		time.Hour: "60", 7 * 24 * time.Hour: "1210",
	} {
		var step string
		server := fakeServer(t, required(), func(r *http.Request) { step = r.URL.Query().Get("step") })
		s := newSource(t, config.Prometheus{URL: server.URL})
		if _, err := s.Series(context.Background(), to.Add(-window), to); err != nil {
			t.Fatal(err)
		}
		if step != want {
			t.Errorf("%v: step = %s, want %s", window, step, want)
		}
	}
	var step string
	server := fakeServer(t, required(), func(r *http.Request) { step = r.URL.Query().Get("step") })
	s := newSource(t, config.Prometheus{URL: server.URL, Step: 90 * time.Second})
	if _, err := s.Series(context.Background(), from, to); err != nil || step != "90" {
		t.Errorf("configured step = %s, %v", step, err)
	}
}

func TestAuthentication(t *testing.T) {
	t.Setenv("PROM_TOKEN", "tok-secret-123")
	t.Setenv("PROM_PASSWORD", "pw-secret-456")
	cases := map[string]struct {
		cfg   config.Prometheus
		check func(*http.Request) bool
	}{
		"bearer": {
			config.Prometheus{BearerTokenEnv: "PROM_TOKEN"},
			func(r *http.Request) bool { return r.Header.Get("Authorization") == "Bearer tok-secret-123" },
		},
		"basic": {
			config.Prometheus{Username: "u", PasswordEnv: "PROM_PASSWORD"},
			func(r *http.Request) bool {
				user, password, ok := r.BasicAuth()
				return ok && user == "u" && password == "pw-secret-456"
			},
		},
		"none": {
			config.Prometheus{},
			func(r *http.Request) bool { return r.Header.Get("Authorization") == "" },
		},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			calls := 0
			server := fakeServer(t, required(), func(r *http.Request) {
				calls++
				if !c.check(r) {
					t.Error("wrong authentication")
				}
			})
			c.cfg.URL = server.URL
			analyze(t, newSource(t, c.cfg))
			if calls == 0 {
				t.Error("no request")
			}
		})
	}
}

func TestServerErrorsHoldNoCredentials(t *testing.T) {
	const token, password = "tok-secret-123", "pw-secret-456"
	t.Setenv("PROM_TOKEN", token)
	t.Setenv("PROM_PASSWORD", password)
	cases := map[string]struct {
		status int
		body   string
		want   []string
	}{
		"unauthorized": {http.StatusUnauthorized, "Unauthorized", []string{"401", "Unauthorized"}},
		"bad query": {
			http.StatusBadRequest, `{"status":"error","errorType":"bad_data","error":"parse error at char 3"}`,
			[]string{"400", "parse error at char 3"},
		},
		"error status": {
			http.StatusOK, `{"status":"error","errorType":"timeout","error":"query timed out"}`,
			[]string{"timeout", "query timed out"},
		},
		"echo":     {http.StatusForbidden, "%s", []string{"403", "***"}},
		"not json": {http.StatusOK, "<html>", []string{"decode"}},
		"vector": {
			http.StatusOK, `{"status":"success","data":{"resultType":"vector","result":[]}}`,
			[]string{"want a matrix"},
		},
	}
	auths := map[string]config.Prometheus{
		"bearer": {BearerTokenEnv: "PROM_TOKEN"},
		"basic":  {Username: "u", PasswordEnv: "PROM_PASSWORD"},
	}
	for name, c := range cases {
		for auth, cfg := range auths {
			t.Run(name+" "+auth, func(t *testing.T) {
				var header string
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					header = r.Header.Get("Authorization")
					w.WriteHeader(c.status)
					_, _ = fmt.Fprint(w, strings.Replace(c.body, "%s", "got "+header, 1))
				}))
				t.Cleanup(server.Close)
				cfg.URL = server.URL
				_, err := newSource(t, cfg).Series(context.Background(), from, to)
				if err == nil {
					t.Fatal("want an error")
				}
				for _, want := range c.want {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("err = %v, want %q", err, want)
					}
				}
				_, encoded, _ := strings.Cut(header, " ")
				for _, secret := range []string{token, password, encoded} {
					if strings.Contains(err.Error(), secret) {
						t.Errorf("error holds a credential: %v", err)
					}
				}
			})
		}
	}
}

func TestUnreachableAndMisconfigured(t *testing.T) {
	t.Setenv("PROM_TOKEN", "tok-secret-123")
	server := httptest.NewServer(http.NotFoundHandler())
	server.Close()
	_, err := newSource(t, config.Prometheus{URL: server.URL, BearerTokenEnv: "PROM_TOKEN"}).
		Series(context.Background(), from, to)
	if err == nil || strings.Contains(err.Error(), "tok-secret") || !strings.Contains(err.Error(), "prometheus request") {
		t.Errorf("err = %v", err)
	}

	_, err = NewSource(config.Prometheus{URL: "http://u:hunter2@prom"}, "postgres")
	if err == nil || strings.Contains(err.Error(), "hunter2") {
		t.Errorf("userinfo: err = %v", err)
	}
	_, err = NewSource(config.Prometheus{URL: "http://prom", BearerTokenEnv: "UNSET_PROM_TOKEN"}, "postgres")
	if err == nil || !strings.Contains(err.Error(), "UNSET_PROM_TOKEN is not set") {
		t.Errorf("unset token: err = %v", err)
	}
	_, err = NewSource(config.Prometheus{URL: "http://prom"}, "mongodb")
	if err == nil || err.Error() != `no Prometheus metric mapping for engine "mongodb"` {
		t.Errorf("unknown engine: err = %v", err)
	}
}
