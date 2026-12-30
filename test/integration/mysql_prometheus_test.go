// SPDX-License-Identifier: FSL-1.1-ALv2

//go:build integration

package integration

import (
	"context"
	"crypto/rand"
	"database/sql"
	"math"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/tupora/tp-tuner/internal/config"
	"github.com/tupora/tp-tuner/internal/history/prometheus"
	"github.com/tupora/tp-tuner/internal/recommend"
)

const (
	mysqldExporterImage = "prom/mysqld-exporter:v0.21.0"
	prometheusImage     = "prom/prometheus:v3.17.0"
	// Longer than the 5s by which two start times may differ, so that a start
	// time that moved with the age of the scrape would show as restarts.
	scrapeInterval = 7 * time.Second
)

var oneRestart = regexp.MustCompile(`skipped 1 of \d+ intervals: 1 with a server restart, 0 with a statistics reset`)

// A MySQL history read from mysqld_exporter through Prometheus.
func TestMySQLPrometheus(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()

	nw := newNetwork(ctx, t)
	// Both log metrics in one option: of a repeated one only the last counts.
	server := startMySQLWith(ctx, t, "mysql:8.4", onNetwork(nw, "mysql"), testcontainers.WithCmdArgs(
		"--innodb-monitor-enable=log_lsn_checkpoint_age,log_max_modified_age_async"))
	conn := server.root(ctx, t)
	exporterPassword := rand.Text()
	// The least privileges the README asks for.
	execAll(ctx, t, conn,
		`CREATE USER 'exporter'@'%' IDENTIFIED BY '`+exporterPassword+`'`,
		`GRANT PROCESS, REPLICATION CLIENT ON *.* TO 'exporter'@'%'`,
		`GRANT SELECT ON performance_schema.events_statements_summary_by_digest TO 'exporter'@'%'`)
	spillTable(ctx, t, conn)

	startContainer(ctx, t, mysqldExporterImage,
		onNetwork(nw, "exporter"),
		testcontainers.WithEnv(map[string]string{"MYSQLD_EXPORTER_PASSWORD": exporterPassword}),
		testcontainers.WithCmdArgs("--mysqld.address=mysql:3306", "--mysqld.username=exporter",
			"--collect.info_schema.innodb_metrics", "--collect.perf_schema.eventsstatementssum"),
		testcontainers.WithExposedPorts("9104/tcp"),
		testcontainers.WithWaitStrategy(wait.ForHTTP("/metrics").WithPort("9104/tcp")))
	scrape := "global:\n  scrape_interval: " + scrapeInterval.String() + "\n  scrape_timeout: 5s\n" +
		"scrape_configs:\n  - job_name: mysql\n    static_configs:\n      - targets: ['exporter:9104']\n"
	prom := startContainer(ctx, t, prometheusImage,
		onNetwork(nw, "prometheus"),
		testcontainers.WithFiles(testcontainers.ContainerFile{
			Reader: strings.NewReader(scrape), ContainerFilePath: "/etc/prometheus/prometheus.yml", FileMode: 0o644,
		}),
		testcontainers.WithExposedPorts("9090/tcp"),
		testcontainers.WithWaitStrategy(wait.ForHTTP("/-/ready").WithPort("9090/tcp")))
	url, err := prom.PortEndpoint(ctx, "9090/tcp", "http")
	if err != nil {
		t.Fatal(err)
	}
	history := config.Prometheus{URL: url, Selector: `job="mysql"`, Step: time.Second}

	recommendNow := func() recommend.Report {
		t.Helper()
		// Docker maps another port after a restart.
		target := server.loopbackTarget(ctx, t)
		target.Prometheus = &history
		out, err := runOn(ctx, t, target, server.password, "recommend", "it", "--source", "prometheus",
			"--window", "10m", "--ram", "8GB", "--cpus", "4", "--storage", "ssd", "--format", "json")
		if err != nil {
			t.Fatalf("recommend: %v\n%s", err, out)
		}
		report := decodeReport(t, out)
		t.Logf("warnings: %q", report.Warnings)
		return report
	}
	client, err := prometheus.NewClient(history)
	if err != nil {
		t.Fatal(err)
	}
	// scraped waits until the newest value Prometheus has for expr passes.
	scraped := func(expr string, done func(float64) bool) {
		t.Helper()
		var last []prometheus.Series
		for deadline := time.Now().Add(time.Minute); ; time.Sleep(500 * time.Millisecond) {
			now := time.Now()
			last, err = client.QueryRange(ctx, expr, now, now, time.Second)
			if err == nil && len(last) == 1 && done(last[0].Points[0].Value) {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s = %v, %v", expr, last, err)
			}
		}
	}
	// scrapedSince waits for a scrape made after this call.
	scrapedSince := func(conn *sql.Conn) {
		t.Helper()
		uptime := statusValue(ctx, t, conn, "Uptime")
		scraped(`mysql_global_status_uptime{job="mysql"}`, func(v float64) bool { return v > uptime })
	}

	const spilled = "Created_tmp_disk_tables"
	scrapedSince(conn)
	before := statusValue(ctx, t, conn, spilled)
	mysqlSpill(ctx, t, conn)
	after := statusValue(ctx, t, conn, spilled)
	scraped(`mysql_global_status_created_tmp_disk_tables{job="mysql"}`, func(v float64) bool { return v >= after })
	// Several scrape intervals, over which the start time must hold.
	time.Sleep(3 * scrapeInterval)

	report := recommendNow()
	if warned(report, "no Prometheus series") {
		t.Errorf("a mapped name is missing from the exporter's output: %q", report.Warnings)
	}
	if warned(report, "server restart") || warned(report, "skipped ") || warned(report, "unknown kind") {
		t.Errorf("warnings before any restart = %q", report.Warnings)
	}
	r, ok := find(report, "tmp_table_size")
	if !ok {
		t.Fatalf("no tmp_table_size recommendation: %+v", report.Recommendations)
	}
	for _, e := range r.Evidence {
		if e.Metric == "status."+spilled && !strings.HasPrefix(e.Window, "delta over ") {
			t.Errorf("evidence window = %q", e.Window)
		}
	}
	delta := evidence(t, report, "status."+spilled)
	t.Logf("%s: %v from Prometheus, %v to %v on the server", spilled, delta, before, after)
	// Scrapes make temporary tables too, but none on disk.
	if delta != after-before {
		t.Errorf("delta = %v, want %v", delta, after-before)
	}

	source, err := prometheus.NewSource(history, "mysql")
	if err != nil {
		t.Fatal(err)
	}
	series, err := source.Series(ctx, time.Now().Add(-10*time.Minute), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	last := series.Samples[len(series.Samples)-1]
	if got, want := last.Metrics["status.Innodb_buffer_pool_pages_total"],
		statusValue(ctx, t, conn, "Innodb_buffer_pool_pages_total"); got != want {
		t.Errorf("pages total = %v, want %v", got, want)
	}
	// Proves the name of the server_id series.
	serverID := queryString(ctx, t, conn, `SELECT @@server_id`)
	for _, sample := range series.Samples {
		if sample.Server.ID != serverID {
			t.Errorf("at %v the server ID is %q, want %q", sample.At, sample.Server.ID, serverID)
			break
		}
	}
	var first, latest time.Time
	for _, sample := range series.Samples {
		if sample.Uptime <= 0 {
			continue
		}
		start := sample.At.Add(-sample.Uptime)
		if first.IsZero() || start.Before(first) {
			first = start
		}
		if start.After(latest) {
			latest = start
		}
		age, ok := sample.Metrics["status.Uptime_since_flush_status"]
		if ok && math.Abs(age-sample.Uptime.Seconds()) > 0.01 {
			t.Errorf("at %v the flush age is %v and the uptime %v without a flush", sample.At, age, sample.Uptime)
			break
		}
	}
	t.Logf("start times of %d samples are within %v", len(series.Samples), latest.Sub(first))
	// Whole seconds of uptime.
	if spread := latest.Sub(first); first.IsZero() || spread > 2*time.Second {
		t.Errorf("the start time moved by %v", spread)
	}

	conn = restart(ctx, t, server)
	// Until the new process is scraped, the newest sample is the old one's.
	scraped(`resets(mysql_global_status_uptime{job="mysql"}[5m])`, func(v float64) bool { return v > 0 })
	// Whether or not a counter is lower by now, only the start time has to tell.
	// A second scrape gives an interval after the restart.
	scrapedSince(conn)
	if report := recommendNow(); !oneRestart.MatchString(strings.Join(report.Warnings, "\n")) {
		t.Errorf("warnings after the restart = %q", report.Warnings)
	}

	// Long enough for the age to start again to show.
	waitUptimeAtLeast(ctx, t, conn, 30)
	execAll(ctx, t, conn, `FLUSH STATUS`)
	flushed := statusValue(ctx, t, conn, "Uptime")
	scraped(`mysql_global_status_uptime{job="mysql"} - mysql_global_status_uptime_since_flush_status{job="mysql"}`,
		func(v float64) bool { return v > 15 })
	scraped(`mysql_global_status_uptime{job="mysql"}`, func(v float64) bool { return v > flushed+scrapeInterval.Seconds() })
	if report := recommendNow(); !oneRestart.MatchString(strings.Join(report.Warnings, "\n")) {
		t.Errorf("warnings after FLUSH STATUS = %q", report.Warnings)
	}
}

func startContainer(ctx context.Context, t *testing.T, image string,
	opts ...testcontainers.ContainerCustomizer) *testcontainers.DockerContainer {
	t.Helper()
	container, err := testcontainers.Run(ctx, image, opts...)
	testcontainers.CleanupContainer(t, container)
	if err != nil {
		t.Fatal(err)
	}
	return container
}

// statusValue reads a numeric SHOW GLOBAL STATUS value.
func statusValue(ctx context.Context, t *testing.T, conn *sql.Conn, name string) float64 {
	t.Helper()
	var got, value string
	if err := conn.QueryRowContext(ctx, `SHOW GLOBAL STATUS LIKE '`+name+`'`).Scan(&got, &value); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	v, err := strconv.ParseFloat(value, 64)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return v
}
