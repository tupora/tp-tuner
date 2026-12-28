// SPDX-License-Identifier: FSL-1.1-ALv2

package report

import (
	"fmt"
	"io"
	"text/tabwriter"
	"time"

	"github.com/tupora/tp-tuner/internal/recommend"
)

func renderTable(w io.Writer, r recommend.Report) error {
	out := &errWriter{w: w}
	fmt.Fprintf(out, "Target: %s (%s %s)\nGenerated: %s\n",
		clean(r.Target), clean(r.Engine), clean(r.Version), r.GeneratedAt.UTC().Format(time.RFC3339))
	if len(r.Warnings) > 0 {
		fmt.Fprint(out, "\nWarnings:\n")
		for _, warning := range r.Warnings {
			fmt.Fprintf(out, "  - %s\n", clean(warning))
		}
	}
	if len(r.Recommendations) == 0 {
		fmt.Fprint(out, "\nNo recommendations.\n")
		return out.err
	}

	fmt.Fprintln(out)
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "KNOB\tCURRENT\tRECOMMENDED\tUNIT\tCONFIDENCE\tRISK\tRESTART\tAPPLY")
	for _, rec := range r.Recommendations {
		unit := rec.Unit
		if unit == "" {
			unit = "-"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			clean(rec.Knob), clean(rec.Current), clean(rec.Recommended), clean(unit),
			rec.Confidence, rec.Risk, yesNo(rec.RequiresRestart), rec.ApplyMethod)
	}
	if err := tw.Flush(); err != nil {
		return err
	}

	fmt.Fprint(out, "\nDetails:\n")
	for _, rec := range r.Recommendations {
		fmt.Fprintf(out, "%s: %s\n", clean(rec.Knob), clean(rec.Reason))
		for _, e := range rec.Evidence {
			fmt.Fprintf(out, "  evidence: %s = %s (%s)\n", clean(e.Metric), clean(e.Value), clean(e.Window))
		}
		for _, note := range rec.Notes {
			fmt.Fprintf(out, "  note: %s\n", clean(note))
		}
	}
	return out.err
}
