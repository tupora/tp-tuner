// SPDX-License-Identifier: FSL-1.1-ALv2

package postgres

import (
	"github.com/tupora/tp-tuner/internal/recommend"
	"github.com/tupora/tp-tuner/internal/rules"
)

func init() { register(walRules) }

var walRules = []rule{
	{"postgres.wal.max_wal_size", maxWALSize},
	{"postgres.wal.checkpoint_completion_target", checkpointCompletionTarget},
}

// checkpoints returns the timed and requested checkpoint counts with their
// evidence, from pg_stat_checkpointer (17+) or pg_stat_bgwriter.
func checkpoints(in rules.Input) (timed, requested float64, evidence []recommend.Evidence, ok bool) {
	for _, names := range [][2]string{
		{"pg_stat_checkpointer.num_timed", "pg_stat_checkpointer.num_requested"},
		{"pg_stat_bgwriter.checkpoints_timed", "pg_stat_bgwriter.checkpoints_req"},
	} {
		t, okTimed := metric(in, names[0])
		r, okRequested := metric(in, names[1])
		if okTimed && okRequested {
			return t, r, []recommend.Evidence{counter(in, names[1], r), counter(in, names[0], t)}, true
		}
	}
	return 0, 0, nil, false
}

// maxWALSize doubles when more than 10% of checkpoints are forced by WAL
// volume rather than the timer.
func maxWALSize(in rules.Input) []recommend.Recommendation {
	current, ok := settingIn(in, "max_wal_size", "MB")
	timed, requested, evidence, okStats := checkpoints(in)
	total := timed + requested
	if !ok || !okStats || total < 10 || requested/total <= 0.1 {
		return nil
	}
	confidence := recommend.ConfidenceMedium
	if requested/total > 0.3 {
		confidence = recommend.ConfidenceHigh
	}
	if wal, ok := metric(in, "pg_stat_wal.wal_bytes"); ok {
		evidence = append(evidence, counter(in, "pg_stat_wal.wal_bytes", wal))
	}
	return build(in, proposal{
		knob: "max_wal_size", current: current, want: 2 * current,
		reason:     "checkpoints are requested before checkpoint_timeout, so WAL fills up too fast",
		confidence: confidence,
		evidence:   evidence,
	})
}

func checkpointCompletionTarget(in rules.Input) []recommend.Recommendation {
	current, ok := setting(in, "checkpoint_completion_target")
	timed, requested, evidence, okStats := checkpoints(in)
	if !ok || !okStats || timed+requested <= 0 || current >= 0.9 {
		return nil
	}
	return build(in, proposal{
		knob: "checkpoint_completion_target", current: current, want: 0.9,
		reason:     "spreading checkpoint writes over the interval smooths I/O",
		confidence: recommend.ConfidenceMedium,
		evidence:   evidence,
	})
}
