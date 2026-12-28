// SPDX-License-Identifier: FSL-1.1-ALv2

package report

import (
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/tupora/tp-tuner/internal/recommend"
)

var mdEscaper = strings.NewReplacer(`\`, `\\`, "|", `\|`, "<", "&lt;", ">", "&gt;", "`", "\\`", "[", `\[`, "@", "&#64;")

func md(s string) string { return mdEscaper.Replace(clean(s)) }

func renderMarkdown(w io.Writer, r recommend.Report) error {
	out := &errWriter{w: w}
	fmt.Fprintf(out, "# tp-tuner report: %s\n\n- Engine: %s %s\n- Generated: %s\n",
		md(r.Target), md(r.Engine), md(r.Version), r.GeneratedAt.UTC().Format(time.RFC3339))
	if len(r.Warnings) > 0 {
		fmt.Fprint(out, "\n## Warnings\n\n")
		for _, warning := range r.Warnings {
			fmt.Fprintf(out, "- %s\n", md(warning))
		}
	}
	if len(r.Recommendations) == 0 {
		fmt.Fprint(out, "\nNo recommendations.\n")
		return out.err
	}

	fmt.Fprint(out, "\n## Recommendations\n\n")
	fmt.Fprintln(out, "| Knob | Current | Recommended | Unit | Confidence | Risk | Restart | Apply |")
	fmt.Fprintln(out, "|---|---|---|---|---|---|---|---|")
	for _, rec := range r.Recommendations {
		fmt.Fprintf(out, "| %s | %s | %s | %s | %s | %s | %s | %s |\n",
			md(rec.Knob), md(rec.Current), md(rec.Recommended), md(rec.Unit),
			rec.Confidence, rec.Risk, yesNo(rec.RequiresRestart), rec.ApplyMethod)
	}
	for _, rec := range r.Recommendations {
		fmt.Fprintf(out, "\n### %s\n\n%s\n\n", md(rec.Knob), md(rec.Reason))
		for _, e := range rec.Evidence {
			fmt.Fprintf(out, "- Evidence: %s = %s (%s)\n", md(e.Metric), md(e.Value), md(e.Window))
		}
		for _, note := range rec.Notes {
			fmt.Fprintf(out, "- Note: %s\n", md(note))
		}
	}
	return out.err
}
