// SPDX-License-Identifier: FSL-1.1-ALv2

package change

import (
	"fmt"
	"time"

	"github.com/tupora/tp-tuner/internal/engine"
	"github.com/tupora/tp-tuner/internal/recommend"
)

// currentWindow marks evidence that is a present value, not a counter.
const currentWindow = "current"

// judgedByRules are the settings whose rules already judge the time since the
// setting was changed.
var judgedByRules = map[string]bool{
	"table_open_cache": true, "thread_cache_size": true, "tmp_table_size": true, "max_heap_table_size": true,
}

// History says where evidence from stored samples begins.
type History struct {
	Age time.Duration // of the first sample behind it; zero is unknown
}

// staleEvidence says why a stored setting must not be raised again: the
// counters behind the advice may have begun before it was last raised. It is
// empty when the step may go on.
func staleEvidence(in Input, s Step, state engine.SettingState, unread bool) string {
	if !s.Increase || judgedByRules[s.Knob] || (state.Persisted == nil && !unread) {
		return ""
	}
	var why string
	for _, r := range in.Recs {
		if r.Knob != s.Knob {
			continue
		}
		for _, e := range r.Evidence {
			if e.Window == currentWindow {
				continue
			}
			age := evidenceAge(in, e)
			switch {
			case unread:
				why = "the server's stored value could not be read"
			case age <= 0:
				why = fmt.Sprintf("when the counting of %s began is unknown", e.Metric)
			case state.StoredAge <= 0:
				why = "when the server's stored value was set is unknown"
			case age > state.StoredAge:
				why = fmt.Sprintf("%s has been counted for longer than the stored value may have been in place", e.Metric)
			default:
				continue
			}
			return why + ", so this may raise it twice for the same activity; collect snapshots after the change, " +
				"then use --source snapshots with a window that starts after it"
		}
	}
	return why
}

// evidenceAge is how long ago the counting behind a piece of evidence began,
// as the guardrails work it out; zero is unknown.
func evidenceAge(in Input, e recommend.Evidence) time.Duration {
	var elapsed time.Duration
	if !in.Analyzed.IsZero() {
		elapsed = time.Since(in.Analyzed)
	}
	var age time.Duration
	switch source, ok := in.Guard.SourceWindows[e.Source]; {
	case in.History != nil:
		age = in.History.Age
	case ok:
		age = source
	default:
		age = in.Guard.Uptime
		if w := in.Guard.Window; w > 0 && w < age {
			age = w
		}
	}
	if age <= 0 {
		return 0
	}
	return age + elapsed
}
