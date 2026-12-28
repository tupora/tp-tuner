// SPDX-License-Identifier: FSL-1.1-ALv2

package report

import (
	"io"
	"strings"
	"time"

	"github.com/tupora/tp-tuner/internal/recommend"
)

var mdEscaper = strings.NewReplacer(`\`, `\\`, "|", `\|`, "<", "&lt;", ">", "&gt;", "`", "\\`", "[", `\[`, "@", "&#64;")

func md(s string) string { return mdEscaper.Replace(clean(s)) }

func renderMarkdown(w io.Writer, r recommend.Report) error {
	out := &errWriter{w: w}
	out.printf("# tp-tuner report: %s\n\n- Engine: %s %s\n- Generated: %s\n",
		md(r.Target), md(r.Engine), md(r.Version), r.GeneratedAt.UTC().Format(time.RFC3339))
	if len(r.Warnings) > 0 {
		out.printf("\n## Warnings\n\n")
		for _, warning := range r.Warnings {
			out.printf("- %s\n", md(warning))
		}
	}
	if len(r.Recommendations) == 0 {
		out.printf("\nNo recommendations.\n")
		return out.err
	}

	out.printf("\n## Recommendations\n\n")
	out.printf("| Knob | Current | Recommended | Unit | Confidence | Risk | Restart | Apply |\n")
	out.printf("|---|---|---|---|---|---|---|---|\n")
	for _, rec := range r.Recommendations {
		out.printf("| %s | %s | %s | %s | %s | %s | %s | %s |\n",
			md(rec.Knob), md(rec.Current), md(rec.Recommended), md(rec.Unit),
			rec.Confidence, rec.Risk, yesNo(rec.RequiresRestart), rec.ApplyMethod)
	}
	for _, rec := range r.Recommendations {
		out.printf("\n### %s\n\n%s\n\n", md(rec.Knob), md(rec.Reason))
		for _, e := range rec.Evidence {
			out.printf("- Evidence: %s = %s (%s)\n", md(e.Metric), md(e.Value), md(e.Window))
		}
		for _, note := range rec.Notes {
			out.printf("- Note: %s\n", md(note))
		}
	}
	return out.err
}
