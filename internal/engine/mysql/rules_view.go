// SPDX-License-Identifier: FSL-1.1-ALv2

package mysql

import (
	"fmt"
	"math"
	"time"

	"github.com/tupora/tp-tuner/internal/recommend"
	"github.com/tupora/tp-tuner/internal/rules"
	"github.com/tupora/tp-tuner/internal/safety"
)

func init() { rules.Register(view{}) }

// view speaks for the data as a whole. It recommends nothing; its warnings
// and source windows are worked out from whatever is being reported, so they
// are never those of a stored sample.
type view struct{}

func (view) ID() string                                      { return "mysql.view" }
func (view) Engine() string                                  { return Name }
func (view) Applies(version string) bool                     { return rule{}.Applies(version) }
func (view) Evaluate(rules.Input) []recommend.Recommendation { return nil }

// SourceWindows gives the age of the values FLUSH STATUS resets, so that the
// guardrails judge them by it. It is given without a flush too: a server
// restarted an hour ago, or a primary for an hour, has a young peak beside days
// of history.
func (view) SourceWindows(in rules.Input) map[string]time.Duration {
	return map[string]time.Duration{flushSource: peakWindow(in.Snapshot)}
}

// Warnings reports the advice that was held back and has no recommendation to
// carry a note.
func (view) Warnings(in rules.Input) []string {
	var out []string
	if s, ok := in.Config.Settings[safety.MySQLPoolUnverified]; ok {
		out = append(out, s.Value)
	}
	if shown, held, size, ok := heldPool(in); ok {
		out = append(out, poolDiffers(shown, held, size))
	}
	if s, ok := in.Config.Settings[safety.MySQLAgesUnreadable]; ok {
		out = append(out, "could not read when settings were changed: "+s.Value+
			"; a value set recently is judged like an old one, so a raise may be repeated")
	}
	if s, ok := in.Config.Settings[persistedUnreadable]; ok {
		out = append(out, "could not read which settings were persisted or set globally: "+s.Value+
			"; a temporary table limit at its default counts as changed even after only a SET SESSION")
	}
	if restartedSince(in) {
		out = append(out, "the server restarted after the last sample, so the figures are from before it")
	}
	if w := openFilesWarning(in); w != "" {
		out = append(out, w)
	}
	return append(out, heldBack(in)...)
}

// heldPool gives what the variable reads and what the pool holds, when
// CurrentConfig found them to differ.
func heldPool(in rules.Input) (shown string, held, size int64, ok bool) {
	s, ok := in.Config.Settings[safety.MySQLPoolShown]
	if !ok {
		return "", 0, 0, false
	}
	bytes, _ := setting(in, safety.MySQLPoolHeld)
	used, _ := setting(in, "innodb_buffer_pool_size")
	return s.Value, int64(bytes), int64(used), true
}

// openFilesWarning reports a nearly reached connection limit that cannot be
// raised.
func openFilesWarning(in rules.Input) string {
	limit, okLimit := setting(in, "max_connections")
	files, okFiles := setting(in, "open_files_limit")
	used, okUsed := metric(in, "status.Max_used_connections")
	if !okLimit || !okFiles || !okUsed || files <= 0 || used < nearlyFull*limit || limit < files-openFilesReserve {
		return ""
	}
	return fmt.Sprintf("max_connections: no raise, open_files_limit %.0f allows at most %.0f connections; "+
		"raise open_files_limit first", files, math.Max(files-openFilesReserve, 0))
}

// heldBack reports the values the measured ratios speak against but that were
// set too recently to be judged.
func heldBack(in rules.Input) []string {
	var out []string
	warn := func(name, note string, r ratio, triggered bool, names ...string) {
		f := shareSince(in, names...)
		if _, held := r.since(f); !triggered || f >= 1 || held {
			return
		}
		out = append(out, fmt.Sprintf("%s: %s, after the statistics began, so the current "+
			"value is not judged yet", name, since(in, name, note)))
	}
	memoryEngine := usesMemoryEngine(in)
	if memoryEngine || parseVersion(in.Version).atLeast(8, 0, 28) {
		limits := tmpLimits(memoryEngine)
		// The temporary table limit set last is the one to name.
		var latest string
		var last time.Time
		for _, name := range limits {
			if t, ok := inEffectSince(in, name); ok && (latest == "" || t.After(last)) {
				latest, last = name, t
			}
		}
		r, ok := tmpRatio(in.Snapshot.Metrics)
		// The server records GLOBAL and SESSION changes alike.
		warn(latest, " (GLOBAL or SESSION)", r, ok && latest != "", limits...)
	}
	r, ok := threadRatio(in)
	warn("thread_cache_size", "", r, ok, "thread_cache_size")
	if size, known := setting(in, "table_open_cache"); known {
		r, ok = tableRatio(in.Snapshot.Metrics, size)
		warn("table_open_cache", "", r, ok, "table_open_cache")
	}
	return out
}

// since words when the setting took its current value. The server's own time
// comes with an age and is that of a SET, or of the server start; one taken from
// the samples is given as a time.
func since(in rules.Input, name, note string) string {
	t, _ := inEffectSince(in, name)
	if own, ok := changedAt(in, name); !ok || !own.Equal(t) {
		return "in effect since around " + t.UTC().Format("2006-01-02 15:04 MST")
	}
	age := in.Config.Settings[name+changedAtSuffix].Context + " ago"
	if _, loaded := in.Config.Settings[name+loadedSuffix]; loaded {
		return "in effect since the server start " + age
	}
	return "set" + note + " " + age
}
