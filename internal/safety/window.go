// SPDX-License-Identifier: FSL-1.1-ALv2

package safety

import (
	"fmt"
	"slices"
	"time"

	"github.com/tupora/tp-tuner/internal/recommend"
)

// MinWindow is the shortest observation period that supports more than low
// confidence.
const MinWindow = 24 * time.Hour

// guardWindow lowers confidence when the statistics are young. An unknown
// uptime counts as young. When the server is old enough, each recommendation
// is still judged by the counter sources it rests on: a young source lowers it
// to low, and a source with an unknown start caps it at medium.
func guardWindow(recs []recommend.Recommendation, c Context) ([]recommend.Recommendation, []string) {
	observed := c.Uptime
	if c.Window > 0 && c.Window < observed {
		observed = c.Window
	}
	if observed >= MinWindow {
		return guardSourceWindows(recs, c)
	}
	for i := range recs {
		recs[i].Confidence = recommend.ConfidenceLow
	}
	age := "unknown"
	if observed > 0 {
		age = observed.Round(time.Second).String()
	}
	return recs, []string{fmt.Sprintf("observation window is %s, under 24h: confidence lowered to low", age)}
}

func guardSourceWindows(recs []recommend.Recommendation, c Context) ([]recommend.Recommendation, []string) {
	var warnings []string
	for i := range recs {
		for _, e := range recs[i].Evidence {
			age, ok := c.SourceWindows[e.Source]
			if !ok || age >= MinWindow {
				continue
			}
			var w string
			if age <= 0 {
				// A cap, so it never raises what another source lowered.
				if recs[i].Confidence == recommend.ConfidenceHigh {
					recs[i].Confidence = recommend.ConfidenceMedium
				}
				w = fmt.Sprintf("start of %s statistics is unknown: confidence capped at medium", e.Source)
			} else {
				recs[i].Confidence = recommend.ConfidenceLow
				w = fmt.Sprintf("observation window of %s is %s, under 24h: confidence lowered to low", e.Source, age.Round(time.Second))
			}
			if !slices.Contains(warnings, w) {
				warnings = append(warnings, w)
			}
		}
	}
	return recs, warnings
}
