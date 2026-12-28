// SPDX-License-Identifier: FSL-1.1-ALv2

package report

import (
	"io"
	"text/tabwriter"
	"time"

	"github.com/tupora/tp-tuner/internal/recommend"
)

func renderTable(w io.Writer, r recommend.Report) error {
	out := &errWriter{w: w}
	out.printf("Target: %s (%s %s)\nGenerated: %s\n",
		clean(r.Target), clean(r.Engine), clean(r.Version), r.GeneratedAt.UTC().Format(time.RFC3339))
	if len(r.Warnings) > 0 {
		out.printf("\nWarnings:\n")
		for _, warning := range r.Warnings {
			out.printf("  - %s\n", clean(warning))
		}
	}
	if len(r.Recommendations) == 0 {
		out.printf("\nNo recommendations.\n")
		return out.err
	}

	out.printf("\n")
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	rows := &errWriter{w: tw}
	rows.printf("KNOB\tCURRENT\tRECOMMENDED\tUNIT\tCONFIDENCE\tRISK\tRESTART\tAPPLY\n")
	for _, rec := range r.Recommendations {
		unit := rec.Unit
		if unit == "" {
			unit = "-"
		}
		rows.printf("%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			clean(rec.Knob), clean(rec.Current), clean(rec.Recommended), clean(unit),
			rec.Confidence, rec.Risk, yesNo(rec.RequiresRestart), rec.ApplyMethod)
	}
	if err := tw.Flush(); err != nil {
		return err
	}

	out.printf("\nDetails:\n")
	for _, rec := range r.Recommendations {
		out.printf("%s: %s\n", clean(rec.Knob), clean(rec.Reason))
		for _, e := range rec.Evidence {
			out.printf("  evidence: %s = %s (%s)\n", clean(e.Metric), clean(e.Value), clean(e.Window))
		}
		for _, note := range rec.Notes {
			out.printf("  note: %s\n", clean(note))
		}
	}
	return out.err
}
