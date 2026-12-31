// SPDX-License-Identifier: FSL-1.1-ALv2

package change

import (
	"fmt"
	"time"

	"github.com/tupora/tp-tuner/internal/engine"
	"github.com/tupora/tp-tuner/internal/recommend"
	"github.com/tupora/tp-tuner/internal/safety"
)

// currentWindow marks evidence that is a present value, not a counter.
const currentWindow = "current"

// judgedByRules are the settings whose rules already judge the time since the
// setting was changed, when they can read it.
var judgedByRules = map[string]bool{
	"table_open_cache": true, "thread_cache_size": true, "tmp_table_size": true, "max_heap_table_size": true,
}

// History says where evidence from stored samples begins.
type History struct {
	Age time.Duration // of the first sample behind it; zero is unknown
}

// staleEvidence says why a setting that was set before must not be raised: the
// counters behind the advice may have begun before it was last raised. It is
// empty when the step may go on.
func staleEvidence(in Input, s Step, state engine.SettingState, unread bool) string {
	if !s.Increase || (state.Persisted == nil && !state.Changed && !unread) {
		return ""
	}
	if judgedByRules[s.Knob] {
		// Without the time of the change the rules judge a value set just now
		// like an old one.
		_, unreadable := in.Settings[safety.MySQLAgesUnreadable]
		if !unread && !unreadable && state.StoredAge > 0 {
			return ""
		}
		return "when the server's value was set cannot be read, so this may raise it twice for the same " +
			"activity; give the user SELECT on performance_schema.variables_info, or fix what it reports, " +
			"and run again"
	}
	var why string
	for _, e := range countersBehind(in, s.Knob) {
		// Counters of a live read cannot predate the start.
		if !unread && state.SinceStart && in.History == nil {
			continue
		}
		age := evidenceAge(in, e)
		switch {
		case unread:
			why = "what was set on the server could not be read"
		case age <= 0:
			why = fmt.Sprintf("when the counting of %s began is unknown", e.Metric)
		case state.StoredAge <= 0:
			why = "when the server's value was set is unknown"
		case age > state.StoredAge:
			why = fmt.Sprintf("%s has been counted for longer than the server's value may have been in place", e.Metric)
		default:
			continue
		}
		return why + ", so this may raise it twice for the same activity; collect snapshots after the change, " +
			"then use --source snapshots with a window that starts after it"
	}
	return why
}

// countersBehind is the evidence of the advice on knob that was counted over
// time, and is not a present value.
func countersBehind(in Input, knob string) []recommend.Evidence {
	var out []recommend.Evidence
	for _, r := range in.Recs {
		if r.Knob != knob {
			continue
		}
		for _, e := range r.Evidence {
			if e.Window != currentWindow {
				out = append(out, e)
			}
		}
	}
	return out
}

// reloadWarning warns of a raise that a configuration file or the command line
// may hold already.
// The file gives no time per entry, and the time the server loaded it moves at
// every reload, tp-tuner's own included, so it is no ground to refuse.
func reloadWarning(in Input, s Step, state engine.SettingState) string {
	if !s.Increase || state.ReloadedAge <= 0 {
		return ""
	}
	for _, e := range countersBehind(in, s.Knob) {
		if age := evidenceAge(in, e); age <= 0 || age > state.ReloadedAge {
			return fmt.Sprintf("%s: its value comes from a configuration file or the command line, and the counting "+
				"of %s began before the server last loaded it; if the value was raised there in between, this "+
				"raises it again for the same activity. apply does not refuse the raise: check it yourself",
				s.Knob, e.Metric)
		}
	}
	return ""
}

// evidenceAge is how long ago the counting behind a piece of evidence began,
// as the guardrails work it out; zero is unknown.
func evidenceAge(in Input, e recommend.Evidence) time.Duration {
	var elapsed time.Duration
	if !in.Analyzed.IsZero() {
		elapsed = time.Since(in.Analyzed)
	}
	var age time.Duration
	// Counters summed over parts began with the earliest of them.
	oldest, summed := in.Guard.OldestWindows[e.Source]
	switch source, ok := in.Guard.SourceWindows[e.Source]; {
	case in.History != nil:
		age = in.History.Age
	case summed:
		age = oldest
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
