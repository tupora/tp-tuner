// SPDX-License-Identifier: FSL-1.1-ALv2

package report

import (
	"bytes"
	"errors"
	"flag"
	"os"
	"testing"
	"time"

	"github.com/tupora/tp-tuner/internal/recommend"
)

var update = flag.Bool("update", false, "rewrite golden files")

func sample() recommend.Report {
	return recommend.Report{
		Target: "prod", Engine: "postgres", Version: "16.4",
		GeneratedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		Warnings:    []string{"uptime is under 24h"},
		Recommendations: []recommend.Recommendation{
			{
				Knob: "shared_buffers", Current: "128", Recommended: "256", Unit: "MB",
				Reason:     "cache hit ratio is low",
				Evidence:   []recommend.Evidence{{Metric: "cache_hit_ratio", Value: "0.9", Window: "72h0m0s"}},
				Confidence: recommend.ConfidenceHigh, Risk: recommend.RiskCaution,
				RequiresRestart: true, ApplyMethod: recommend.ApplyAlterSystem,
				Notes: []string{"capped at 2x"},
			},
			{
				Knob: "random_page_cost", Current: "4", Recommended: "2",
				Reason:     "ssd | storage",
				Evidence:   []recommend.Evidence{{Metric: "host.storage", Value: "ssd", Window: "static"}},
				Confidence: recommend.ConfidenceMedium, Risk: recommend.RiskSafe,
				ApplyMethod: recommend.ApplyAdviceOnly,
			},
		},
	}
}

func TestGolden(t *testing.T) {
	for _, format := range Formats {
		t.Run(format, func(t *testing.T) {
			var buf bytes.Buffer
			if err := Render(&buf, format, sample()); err != nil {
				t.Fatal(err)
			}
			golden := "testdata/report." + format + ".golden"
			if *update {
				if err := os.MkdirAll("testdata", 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(golden, buf.Bytes(), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			want, err := os.ReadFile(golden)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(buf.Bytes(), want) {
				t.Fatalf("differs from %s (run with -update):\n%s", golden, buf.String())
			}
		})
	}
}

type failWriter struct{}

func (failWriter) Write([]byte) (int, error) { return 0, errors.New("disk full") }

func TestRenderErrors(t *testing.T) {
	if err := Render(&bytes.Buffer{}, "xml", sample()); err == nil {
		t.Error("want error for unknown format")
	}
	for _, format := range Formats {
		if err := Render(failWriter{}, format, sample()); err == nil {
			t.Errorf("%s: write error was lost", format)
		}
	}
}

func TestEmptyReportJSONHasList(t *testing.T) {
	var buf bytes.Buffer
	if err := Render(&buf, FormatJSON, recommend.Report{}); err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(buf.Bytes(), []byte(`"recommendations": []`)) {
		t.Fatalf("got %s", buf.String())
	}
}
