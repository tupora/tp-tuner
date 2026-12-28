// SPDX-License-Identifier: FSL-1.1-ALv2

package safety

import (
	"fmt"

	"github.com/tupora/tp-tuner/internal/recommend"
)

// guardDurability drops changes to durability knobs unless they were allowed.
func guardDurability(recs []recommend.Recommendation, c Context) ([]recommend.Recommendation, []string) {
	if c.AllowDurability {
		return recs, nil
	}
	var warnings []string
	kept := recs[:0]
	for _, r := range recs {
		if k, ok := c.Catalog.Get(r.Knob, c.Version); ok && k.Durability {
			warnings = append(warnings, fmt.Sprintf(
				"%s: recommendation withheld because it trades durability; pass --allow-durability-tradeoffs to see it", r.Knob))
			continue
		}
		kept = append(kept, r)
	}
	return kept, warnings
}
