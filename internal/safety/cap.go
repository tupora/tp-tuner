// SPDX-License-Identifier: FSL-1.1-ALv2

package safety

import (
	"fmt"
	"math"
	"strconv"

	"github.com/tupora/tp-tuner/internal/recommend"
)

// guardCap limits each numeric change to the range [current/2, current*2].
// A current value of zero or below has no ratio to cap, so a change to it is
// withheld: zero usually means the feature was switched off on purpose, and a
// negative value is a sentinel such as -1. A rule that knows what a sentinel
// stands for reports that effective value as current instead, and the change is
// then capped like any other.
func guardCap(recs []recommend.Recommendation, _ Context) ([]recommend.Recommendation, []string) {
	kept := recs[:0]
	var warnings []string
	for _, r := range recs {
		cur, errCur := strconv.ParseFloat(r.Current, 64)
		want, errWant := strconv.ParseFloat(r.Recommended, 64)
		if errCur != nil || errWant != nil || want == cur {
			kept = append(kept, r)
			continue
		}
		if cur <= 0 {
			why := "usually switched off on purpose"
			if cur < 0 {
				why = "a special value that cannot be capped"
			}
			warnings = append(warnings, fmt.Sprintf(
				"%s: change to %s withheld because the setting is currently %s (%s); change it by hand if you want it",
				r.Knob, r.Recommended, r.Current, why))
			continue
		}
		capped := min(max(want, cur/2), cur*2)
		if capped != want {
			if cur == math.Trunc(cur) && want == math.Trunc(want) {
				// Stay an integer without leaving the allowed range.
				if want > cur {
					capped = math.Floor(capped)
				} else {
					capped = math.Ceil(capped)
				}
			}
			if capped == cur {
				warnings = append(warnings, fmt.Sprintf("%s: no change possible within the 2x cap (target %s)", r.Knob, r.Recommended))
				continue
			}
			r.Notes = append(r.Notes, fmt.Sprintf(
				"capped to 2x per run; the target is %s, run again after applying", r.Recommended))
			r.Recommended = recommend.FormatNumber(capped)
		}
		kept = append(kept, r)
	}
	return kept, warnings
}
