// SPDX-License-Identifier: FSL-1.1-ALv2

package safety

import (
	"fmt"
	"time"

	"github.com/tupora/tp-tuner/internal/recommend"
)

// MinWindow is the shortest observation period that supports more than low
// confidence.
const MinWindow = 24 * time.Hour

// guardWindow lowers confidence when the statistics are young. An unknown
// uptime counts as young.
func guardWindow(recs []recommend.Recommendation, c Context) ([]recommend.Recommendation, []string) {
	observed := c.Uptime
	if c.Window > 0 && c.Window < observed {
		observed = c.Window
	}
	if observed >= MinWindow {
		return recs, nil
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
