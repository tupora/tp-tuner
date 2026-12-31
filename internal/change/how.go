// SPDX-License-Identifier: FSL-1.1-ALv2

package change

import "github.com/tupora/tp-tuner/internal/recommend"

// How says in a few words how a recommendation can be put into effect.
func How(r recommend.Recommendation) string {
	switch {
	case r.ApplyMethod == recommend.ApplyAdviceOnly || r.Knob == redoCapacity:
		return "advice only"
	case r.RequiresRestart:
		return "needs a restart"
	}
	return "now"
}
