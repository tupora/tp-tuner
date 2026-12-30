// SPDX-License-Identifier: FSL-1.1-ALv2

package prometheus

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tupora/tp-tuner/internal/config"
	"github.com/tupora/tp-tuner/internal/engine"
	"github.com/tupora/tp-tuner/internal/history"
	"github.com/tupora/tp-tuner/internal/knobs"
	"github.com/tupora/tp-tuner/internal/recommend"
	"github.com/tupora/tp-tuner/internal/rules"
)

var (
	wrapped   = regexp.MustCompile(`^(?:sum|max) without \(\) \((.*)\)$`)
	startExpr = regexp.MustCompile(`^timestamp\((\w+)\{[^}]*\}\) - clamp_min\(`)
	ageExpr   = regexp.MustCompile(`^(\w+)\{[^}]*\} \+ \(time\(\) - timestamp\(`)
	totalExpr = regexp.MustCompile(`^\((\w+)\{state="data",.* < 9007199254740992$`)
	labelExpr = regexp.MustCompile(`^(\w+)\{\w+="(\w+)",[^}]*\}$`)
	plainExpr = regexp.MustCompile(`^(\w+)\{[^}]*\}$`)
)

// exporter answers range queries for the expressions of the MySQL mapping. Its
// data is keyed by exporter metric name, with "{value}" for the label a query
// narrows it by, and has one value per grid point.
type exporter struct {
	data map[string][]float64
	// lag is how old the scrape behind each grid point is, in seconds.
	lag []float64
	// second names a key that a second server has too.
	second string

	mu      sync.Mutex
	queries []string
}

func (e *exporter) eval(expr string, i int, at float64) (value float64, key string, ok bool) {
	lag := 0.0
	if i < len(e.lag) {
		lag = e.lag[i]
	}
	get := func(key string) (float64, bool) {
		values := e.data[key]
		// NaN is a grid point without a value.
		if i >= len(values) || math.IsNaN(values[i]) {
			return 0, false
		}
		return values[i], true
	}
	if m := startExpr.FindStringSubmatch(expr); m != nil {
		v, ok := get(m[1])
		return at - lag - max(v, 1), m[1], ok
	}
	if m := ageExpr.FindStringSubmatch(expr); m != nil {
		v, ok := get(m[1])
		return v + lag, m[1], ok
	}
	if m := totalExpr.FindStringSubmatch(expr); m != nil {
		sum, key := 0.0, m[1]+"{data}"
		for _, state := range []string{"data", "free", "misc"} {
			v, ok := get(m[1] + "{" + state + "}")
			if !ok {
				return 0, key, false
			}
			sum += v
		}
		return sum, key, sum < 1<<53
	}
	if m := labelExpr.FindStringSubmatch(expr); m != nil {
		key = m[1] + "{" + m[2] + "}"
		v, ok := get(key)
		return v, key, ok
	}
	if m := plainExpr.FindStringSubmatch(expr); m != nil {
		v, ok := get(m[1])
		return v, m[1], ok
	}
	return 0, "", false
}

func (e *exporter) serve(t *testing.T) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query().Get("query")
		e.mu.Lock()
		e.queries = append(e.queries, query)
		e.mu.Unlock()
		m := wrapped.FindStringSubmatch(query)
		if m == nil {
			http.Error(w, "unexpected query", http.StatusBadRequest)
			return
		}
		start, _ := strconv.ParseFloat(r.URL.Query().Get("start"), 64)
		end, _ := strconv.ParseFloat(r.URL.Query().Get("end"), 64)
		step, _ := strconv.ParseFloat(r.URL.Query().Get("step"), 64)
		var pairs [][2]any
		var key string
		for i := 0; start+float64(i)*step <= end; i++ {
			at := start + float64(i)*step
			v, k, ok := e.eval(m[1], i, at)
			key = k
			if ok {
				pairs = append(pairs, [2]any{at, strconv.FormatFloat(v, 'f', -1, 64)})
			}
		}
		result := []any{}
		if len(pairs) > 0 {
			result = append(result, map[string]any{"metric": map[string]string{"instance": "db1"}, "values": pairs})
			if key == e.second {
				result = append(result, map[string]any{"metric": map[string]string{"instance": "db2"}, "values": pairs})
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "success", "data": map[string]any{"resultType": "matrix", "result": result},
		})
	}))
	t.Cleanup(server.Close)
	return server.URL
}

// ramp is n values from first in steps of by.
func ramp(n int, first, by float64) []float64 {
	out := make([]float64, n)
	for i := range out {
		out[i] = first + float64(i)*by
	}
	return out
}

const freePages, dataPages, miscPages = "mysql_global_status_buffer_pool_pages{free}",
	"mysql_global_status_buffer_pool_pages{data}", "mysql_global_status_buffer_pool_pages{misc}"

// mysqlRequired has the series a MySQL history cannot do without, for n grid
// points a minute apart.
func mysqlRequired(n int) map[string][]float64 {
	return map[string][]float64{
		"mysql_global_status_innodb_buffer_pool_read_requests": ramp(n, 1000, 100),
		"mysql_global_status_innodb_buffer_pool_reads":         ramp(n, 10, 1),
		"mysql_global_status_connections":                      ramp(n, 100, 60),
		"mysql_global_status_uptime":                           ramp(n, 1000, 60),
	}
}

func mysqlSource(t *testing.T, cfg config.Prometheus) *Source {
	t.Helper()
	s, err := NewSource(cfg, "mysql")
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestMySQLSeries(t *testing.T) {
	data := mysqlRequired(4)
	data[dataPages] = []float64{100, 200, 300, 400}
	data[freePages] = []float64{900, 800, 700, 600}
	data[miscPages] = []float64{24, 24, 24, 24}
	data["mysql_global_status_connection_errors_total{max_connections}"] = []float64{0, 0, 2, 2}
	s := mysqlSource(t, config.Prometheus{URL: (&exporter{data: data}).serve(t)})
	a := analyze(t, s)
	for name, want := range map[string]float64{
		"status.Connections":                       180,
		"status.Connection_errors_max_connections": 2,
		"status.Innodb_buffer_pool_pages_free":     600,
		"status.Innodb_buffer_pool_pages_total":    1024,
	} {
		if got := a.Totals[name]; got != want {
			t.Errorf("%s = %v, want %v", name, got, want)
		}
	}
	if a.Uptime != 1180*time.Second || a.Restarts != 0 {
		t.Errorf("uptime = %v, restarts = %d", a.Uptime, a.Restarts)
	}
}

// With a state missing, or an underflowed misc count, there is no total rather
// than a wrong one.
func TestMySQLPageTotalIsWholeOrAbsent(t *testing.T) {
	for name, misc := range map[string][]float64{"missing": nil, "underflowed": ramp(4, math.MaxUint64, 0)} {
		t.Run(name, func(t *testing.T) {
			data := mysqlRequired(4)
			data[dataPages], data[freePages] = ramp(4, 100, 0), ramp(4, 900, 0)
			if misc != nil {
				data[miscPages] = misc
			}
			a := analyze(t, mysqlSource(t, config.Prometheus{URL: (&exporter{data: data}).serve(t)}))
			if total, ok := a.Totals["status.Innodb_buffer_pool_pages_total"]; ok {
				t.Errorf("total = %v", total)
			}
		})
	}
}

// Every counter is higher after the restart, so only the start time can tell.
func TestMySQLRestartWithHigherCounters(t *testing.T) {
	data := mysqlRequired(4)
	data["mysql_global_status_connections"] = []float64{100, 160, 5000, 5060}
	data["mysql_global_status_innodb_buffer_pool_read_requests"] = []float64{100, 160, 9000, 9060}
	data["mysql_global_status_innodb_buffer_pool_reads"] = []float64{1, 2, 90, 91}
	data["mysql_global_status_uptime"] = []float64{1000, 1060, 30, 90}
	a := analyze(t, mysqlSource(t, config.Prometheus{URL: (&exporter{data: data}).serve(t)}))
	if a.Restarts != 1 || a.Resets != 0 || a.Totals["status.Connections"] != 120 || a.Covered != 2*time.Minute {
		t.Errorf("analysis = %+v", a)
	}
}

// The uptime is in whole seconds and the age of the scrape varies; neither
// moves the start time past what history tolerates.
func TestMySQLNoRestartFromScrapeLag(t *testing.T) {
	data := mysqlRequired(4)
	lag := []float64{0.5, 29, 2, 14}
	uptime := []float64{1000, 1032, 1118, 1167}
	data["mysql_global_status_uptime"] = uptime
	// No FLUSH STATUS: its age is the uptime.
	data["mysql_global_status_uptime_since_flush_status"] = uptime
	a := analyze(t, mysqlSource(t, config.Prometheus{URL: (&exporter{data: data, lag: lag}).serve(t)}))
	if a.Restarts != 0 || a.Covered != 3*time.Minute {
		t.Errorf("analysis = %+v", a)
	}
	age := time.Duration(a.Totals["status.Uptime_since_flush_status"] * float64(time.Second))
	if (age - a.Uptime).Abs() > time.Millisecond {
		t.Errorf("flush age %v, uptime %v: the scrape lag must not pass for a flush", age, a.Uptime)
	}
}

func TestMySQLMissingRequired(t *testing.T) {
	for series, metric := range map[string]string{
		"mysql_global_status_innodb_buffer_pool_read_requests": "status.Innodb_buffer_pool_read_requests",
		"mysql_global_status_innodb_buffer_pool_reads":         "status.Innodb_buffer_pool_reads",
		"mysql_global_status_connections":                      "status.Connections",
		"mysql_global_status_uptime":                           "server.start_time",
	} {
		t.Run(metric, func(t *testing.T) {
			data := mysqlRequired(4)
			delete(data, series)
			s := mysqlSource(t, config.Prometheus{URL: (&exporter{data: data}).serve(t), Selector: `job="my"`})
			_, err := s.Series(context.Background(), from, to)
			if err == nil {
				t.Fatal("want an error")
			}
			for _, want := range []string{"required metric " + metric, "(exporter metric " + series + ")", `{job="my"}`} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("err = %v, want %q", err, want)
				}
			}
		})
	}
}

func TestMySQLSeveralServers(t *testing.T) {
	for key, series := range map[string]string{
		"mysql_global_status_connections": "mysql_global_status_connections",
		"mysql_global_status_uptime":      "mysql_global_status_uptime",
		dataPages:                         "mysql_global_status_buffer_pool_pages",
	} {
		t.Run(series, func(t *testing.T) {
			data := mysqlRequired(4)
			data[dataPages], data[freePages], data[miscPages] = ramp(4, 1, 0), ramp(4, 1, 0), ramp(4, 0, 0)
			s := mysqlSource(t, config.Prometheus{URL: (&exporter{data: data, second: key}).serve(t)})
			_, err := s.Series(context.Background(), from, to)
			want := "matches 2 series of " + series + ", which differ in instance (db1, db2)"
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("err = %v, want %q", err, want)
			}
		})
	}
}

func TestMySQLQueries(t *testing.T) {
	for selector, want := range map[string][]string{
		"": {
			`max without () (timestamp(mysql_global_status_uptime{}) - clamp_min(mysql_global_status_uptime{}, 1))`,
			`max without () (mysql_global_status_uptime_since_flush_status{} + ` +
				`(time() - timestamp(mysql_global_status_uptime_since_flush_status{})))`,
			`sum without () (mysql_global_status_connection_errors_total{error="max_connections",})`,
			`max without () (mysql_global_status_buffer_pool_pages{state="free",})`,
			`max without () ((mysql_global_status_buffer_pool_pages{state="data",} + ignoring(state) ` +
				`mysql_global_status_buffer_pool_pages{state="free",} + ignoring(state) ` +
				`mysql_global_status_buffer_pool_pages{state="misc",}) < 9007199254740992)`,
			`sum without () (mysql_global_status_connections{})`,
			`max without () (mysql_global_variables_server_id{})`,
		},
		`instance="db1"`: {
			`max without () (timestamp(mysql_global_status_uptime{instance="db1"}) - ` +
				`clamp_min(mysql_global_status_uptime{instance="db1"}, 1))`,
			`max without () (mysql_global_status_uptime_since_flush_status{instance="db1"} + ` +
				`(time() - timestamp(mysql_global_status_uptime_since_flush_status{instance="db1"})))`,
			`sum without () (mysql_global_status_connection_errors_total{error="max_connections",instance="db1"})`,
			`max without () (mysql_global_status_buffer_pool_pages{state="free",instance="db1"})`,
			`max without () ((mysql_global_status_buffer_pool_pages{state="data",instance="db1"} + ignoring(state) ` +
				`mysql_global_status_buffer_pool_pages{state="free",instance="db1"} + ignoring(state) ` +
				`mysql_global_status_buffer_pool_pages{state="misc",instance="db1"}) < 9007199254740992)`,
			`sum without () (mysql_global_status_connections{instance="db1"})`,
			`max without () (mysql_global_variables_server_id{instance="db1"})`,
		},
	} {
		e := &exporter{data: mysqlRequired(4)}
		analyze(t, mysqlSource(t, config.Prometheus{URL: e.serve(t), Selector: selector}))
		for _, query := range want {
			if !slices.Contains(e.queries, query) {
				t.Errorf("selector %q: no query %s in\n%s", selector, query, strings.Join(e.queries, "\n"))
			}
		}
	}
}

func TestMySQLMissingOptionalNamesWhatToSwitchOn(t *testing.T) {
	s := mysqlSource(t, config.Prometheus{URL: (&exporter{data: mysqlRequired(4)}).serve(t)})
	analyze(t, s)
	w := s.Warnings()
	if len(w) != 1 {
		t.Fatalf("warnings = %q", w)
	}
	for _, want := range []string{
		"optional metrics: status.Connection_errors_max_connections, ",
		"--collect.info_schema.innodb_metrics and innodb_monitor_enable",
		"--collect.perf_schema.eventsstatementssum",
	} {
		if strings.Count(w[0], want) != 1 {
			t.Errorf("warning %q does not say %q once", w[0], want)
		}
	}
}

func TestPostgresStartTimeWarningUnchanged(t *testing.T) {
	s := newSource(t, config.Prometheus{URL: fakeServer(t, required(), nil).URL})
	analyze(t, s)
	const want = "no Prometheus series for pg_postmaster_start_time_seconds, so server restarts cannot be " +
		"detected (postgres_exporter needs --collector.postmaster)"
	if !slices.Contains(s.Warnings(), want) {
		t.Errorf("warnings = %q", s.Warnings())
	}
}

const serverID = "mysql_global_variables_server_id"

// gone marks a grid point without a value.
var gone = math.NaN()

// failover is the data of a server that another one replaced, which started 3
// seconds later and has every counter higher.
func failover() map[string][]float64 {
	data := mysqlRequired(4)
	data["mysql_global_status_connections"] = []float64{100, 160, 5000, 5060}
	data["mysql_global_status_innodb_buffer_pool_read_requests"] = []float64{100, 160, 9000, 9060}
	data["mysql_global_status_innodb_buffer_pool_reads"] = []float64{1, 2, 90, 91}
	data["mysql_global_status_uptime"] = []float64{1000, 1060, 1117, 1177}
	return data
}

func TestMySQLServerIDChangeDropsTheInterval(t *testing.T) {
	data := failover()
	data[serverID] = []float64{1, 1, 2, 2}
	a := analyze(t, mysqlSource(t, config.Prometheus{URL: (&exporter{data: data}).serve(t)}))
	if a.Restarts != 1 || a.Resets != 0 || a.Totals["status.Connections"] != 120 || a.Covered != 2*time.Minute {
		t.Errorf("analysis = %+v", a)
	}
	if want := from.Add(2 * time.Minute); !a.Handover.Equal(want) {
		t.Errorf("handover = %v, want %v", a.Handover, want)
	}
	if _, ok := a.Totals["server.id"]; ok {
		t.Error("the server ID is among the metrics")
	}
}

// Without the series, the history is read as before.
func TestMySQLWithoutServerID(t *testing.T) {
	s := mysqlSource(t, config.Prometheus{URL: (&exporter{data: failover()}).serve(t)})
	a := analyze(t, s)
	if a.Restarts != 0 || a.Totals["status.Connections"] != 4960 || !a.Handover.IsZero() {
		t.Errorf("analysis = %+v", a)
	}
	if w := s.Warnings(); len(w) != 1 || strings.Contains(w[0], "server") {
		t.Errorf("warnings = %q", w)
	}
}

func TestMySQLServerIDGaps(t *testing.T) {
	for name, c := range map[string]struct {
		ids      []float64
		dropped  int
		handover int // grid point, or 0 for none
	}{
		"between two servers":        {[]float64{1, 1, gone, 2, 2, 2}, 2, 3},
		"two between two servers":    {[]float64{1, 1, gone, gone, 2, 2}, 3, 4},
		"within one server":          {[]float64{1, 1, gone, gone, 1, 1}, 0, 0},
		"at the edges of the window": {[]float64{gone, gone, 2, 2, gone, gone}, 0, 0},
	} {
		t.Run(name, func(t *testing.T) {
			data := mysqlRequired(6)
			data[serverID] = c.ids
			s := mysqlSource(t, config.Prometheus{URL: (&exporter{data: data}).serve(t)})
			series, err := s.Series(context.Background(), from, from.Add(5*time.Minute))
			if err != nil {
				t.Fatal(err)
			}
			a, err := history.Analyze(series)
			if err != nil {
				t.Fatal(err)
			}
			if a.Restarts != c.dropped || a.Totals["status.Connections"] != float64(60*(5-c.dropped)) {
				t.Errorf("restarts = %d, connections = %v", a.Restarts, a.Totals["status.Connections"])
			}
			var want time.Time
			if c.handover > 0 {
				want = from.Add(time.Duration(c.handover) * time.Minute)
			}
			if !a.Handover.Equal(want) {
				t.Errorf("handover = %v, want %v", a.Handover, want)
			}
		})
	}
}

// After a change of server ID the rules judge the peak of connections by the
// time since, and so a setting that the new server has at another value. One at
// the same value was in effect all along.
func TestMySQLRulesAfterAServerIDChange(t *testing.T) {
	const points = 27
	start, end := from, from.Add((points-1)*time.Hour)
	before, after := ramp(points-2, 1, 0), ramp(2, 2, 0)
	same := ramp(points, 16<<20, 0)
	raised := slices.Concat(ramp(points-2, 8<<20, 0), ramp(2, 16<<20, 0))
	for name, c := range map[string]struct {
		ids, tmpTableSize []float64
		lowered, held     bool
	}{
		"one server":                 {ramp(points, 1, 0), same, true, false},
		"another with the setting":   {slices.Concat(before, after), same, false, false},
		"another with another value": {slices.Concat(before, after), raised, false, true},
	} {
		t.Run(name, func(t *testing.T) {
			data := mysqlRequired(points)
			data["mysql_global_status_uptime"] = ramp(points, 100*3600, 3600)
			data["mysql_global_status_max_used_connections"] = ramp(points, 40, 0)
			data["mysql_global_status_connection_errors_total{max_connections}"] = ramp(points, 0, 0)
			data["mysql_global_status_created_tmp_tables"] = ramp(points, 0, 1000)
			data["mysql_global_status_created_tmp_disk_tables"] = ramp(points, 0, 150)
			data["mysql_global_variables_tmp_table_size"] = c.tmpTableSize
			data[serverID] = c.ids
			s := mysqlSource(t, config.Prometheus{URL: (&exporter{data: data}).serve(t), Step: time.Hour})
			series, err := s.Series(context.Background(), start, end)
			if err != nil {
				t.Fatal(err)
			}
			a, err := history.Analyze(series)
			if err != nil {
				t.Fatal(err)
			}
			snap := a.View()
			lowered := len(maxConnectionsAdvice(t, snap)) > 0
			warnings := rules.Warnings("mysql", rules.Input{Version: "8.4.3", Snapshot: snap,
				Config: engine.Config{Settings: map[string]engine.Setting{
					"tmp_table_size": {Value: "16777216", Unit: "B"}}}})
			held := slices.ContainsFunc(warnings, func(w string) bool {
				return strings.HasPrefix(w, "tmp_table_size: in effect since around ")
			})
			if lowered != c.lowered || held != c.held {
				t.Errorf("max_connections lowered = %v, tmp_table_size held back = %v, warnings %q",
					lowered, held, warnings)
			}
		})
	}
}

func TestPostgresHasNoServerIDQuery(t *testing.T) {
	if _, ok := (postgresMapping{}).ServerID(); ok {
		t.Error("postgres has a server ID query")
	}
	var queries []string
	server := fakeServer(t, required(), func(r *http.Request) {
		queries = append(queries, r.URL.Query().Get("query"))
	})
	analyze(t, newSource(t, config.Prometheus{URL: server.URL}))
	if last := queries[len(queries)-1]; !strings.Contains(last, "pg_postmaster_start_time_seconds") {
		t.Errorf("a query follows the start time: %s", last)
	}
}

// The reduction of max_connections rests on knowing that no connection was
// refused and how high the peak was.
func TestMySQLLoweringMaxConnections(t *testing.T) {
	const points = 27
	start, end := from, from.Add((points-1)*time.Hour)
	const refusedKey = "mysql_global_status_connection_errors_total{max_connections}"
	low := ramp(points, 40, 0)
	oldPeak := slices.Concat(ramp(3, 900, 0), ramp(points-3, 40, 0))
	for name, c := range map[string]struct {
		refused, used []float64
		lowered       bool
	}{
		"refused unknown": {nil, low, false},
		"refused":         {ramp(points, 0, 1), low, false},
		"old high peak":   {ramp(points, 0, 0), oldPeak, false},
		"never refused":   {ramp(points, 0, 0), low, true},
	} {
		t.Run(name, func(t *testing.T) {
			data := mysqlRequired(points)
			data["mysql_global_status_uptime"] = ramp(points, 100*3600, 3600)
			data["mysql_global_status_max_used_connections"] = c.used
			if c.refused != nil {
				data[refusedKey] = c.refused
			}
			s := mysqlSource(t, config.Prometheus{URL: (&exporter{data: data}).serve(t), Step: time.Hour})
			series, err := s.Series(context.Background(), start, end)
			if err != nil {
				t.Fatal(err)
			}
			a, err := history.Analyze(series)
			if err != nil {
				t.Fatal(err)
			}
			got := maxConnectionsAdvice(t, a.View())
			want := map[bool][]string{true: {"151"}}[c.lowered]
			if !slices.Equal(got, want) {
				t.Errorf("max_connections advice = %v, want %v", got, want)
			}
		})
	}
}

// maxConnectionsAdvice runs the MySQL rules on a server that allows 1000
// connections.
func maxConnectionsAdvice(t *testing.T, snap engine.Snapshot) []string {
	t.Helper()
	catalog, err := knobs.Load("mysql")
	if err != nil {
		t.Fatal(err)
	}
	recs := rules.Run("mysql", rules.Input{
		Version: "8.4.3", Snapshot: snap, Catalog: catalog,
		Config: engine.Config{Settings: map[string]engine.Setting{"max_connections": {Value: "1000"}}},
	})
	recs = slices.DeleteFunc(recs, func(r recommend.Recommendation) bool { return r.Knob != "max_connections" })
	var out []string
	for _, r := range recs {
		out = append(out, r.Recommended)
	}
	return out
}
