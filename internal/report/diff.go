// SPDX-License-Identifier: FSL-1.1-ALv2

package report

import (
	"io"
	"text/tabwriter"
	"time"

	"github.com/tupora/tp-tuner/internal/recommend"
)

// Diff writes the current value of each recommended setting beside the
// recommended one. how says how a recommendation can be put into effect.
func Diff(w io.Writer, r recommend.Report, how func(recommend.Recommendation) string) error {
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
	rows.printf("KNOB\tCURRENT\tRECOMMENDED\tUNIT\tAPPLIES\n")
	for _, rec := range r.Recommendations {
		unit := rec.Unit
		if unit == "" {
			unit = "-"
		}
		rows.printf("%s\t%s\t%s\t%s\t%s\n",
			clean(rec.Knob), clean(rec.Current), clean(rec.Recommended), clean(unit), clean(how(rec)))
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	out.printf("\n")
	if out.err != nil {
		return out.err
	}
	return Details(w, r.Recommendations)
}

// Details writes what each recommendation rests on.
func Details(w io.Writer, recs []recommend.Recommendation) error {
	out := &errWriter{w: w}
	out.printf("Details:\n")
	for _, rec := range recs {
		out.printf("  %s: confidence %s, risk %s\n", clean(rec.Knob), clean(string(rec.Confidence)),
			clean(string(rec.Risk)))
		out.printf("    %s\n", clean(rec.Reason))
		for _, note := range rec.Notes {
			out.printf("    note: %s\n", clean(note))
		}
	}
	return out.err
}
