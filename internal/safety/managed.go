// SPDX-License-Identifier: FSL-1.1-ALv2

package safety

import (
	"fmt"

	"github.com/tupora/tp-tuner/internal/recommend"
)

// guardManaged turns every recommendation into advice on managed services.
func guardManaged(recs []recommend.Recommendation, c Context) ([]recommend.Recommendation, []string) {
	if c.ManagedService == "" {
		return recs, nil
	}
	for i := range recs {
		recs[i].ApplyMethod = recommend.ApplyAdviceOnly
	}
	return recs, []string{fmt.Sprintf(
		"managed service detected (%s): recommendations are advice only; change them through the provider", c.ManagedService)}
}
