// SPDX-License-Identifier: FSL-1.1-ALv2

package mysql

import (
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tupora/tp-tuner/internal/engine"
	"github.com/tupora/tp-tuner/internal/recommend"
	"github.com/tupora/tp-tuner/internal/rules"
	"github.com/tupora/tp-tuner/internal/safety"
)

func init() { register(connectionRules) }

var connectionRules = []rule{
	{"mysql.connections.max_connections", maxConnections},
	{"mysql.connections.thread_cache_size", threadCacheSize},
	{"mysql.connections.table_open_cache", tableOpenCache},
	{"mysql.connections.tmp_tables", tmpTables},
}

const (
	// nearlyFull is the share of max_connections at which it is raised.
	nearlyFull = 0.85
	// openFilesReserve is how far below open_files_limit the effective
	// max_connections stays.
	openFilesReserve = 810
	// minLoweringWindow is the least history a reduction needs.
	minLoweringWindow = 24 * time.Hour
)

// highestSince is the window of a level that is the highest a history sampled.
// It starts at the level's first sample: earlier ones may be without the gauge.
func highestSince(level engine.Level) string {
	return "highest of the samples since " + level.First.UTC().Format("2006-01-02 15:04 MST")
}

// roundUp10 rounds up to a multiple of ten.
func roundUp10(v float64) float64 { return math.Ceil(v/10) * 10 }

// maxConnections raises the limit when the peak use nearly reaches it and
// lowers a large limit that is barely used. Refused connections alone do not
// raise it: the counter never goes down, so every run would raise again. A
// history gives the peak of its last sample: a raise goes by that one, so that
// an old peak does not raise again, and a reduction by the highest of all.
func maxConnections(in rules.Input) []recommend.Recommendation {
	current, ok := setting(in, "max_connections")
	used, okUsed := metric(in, "status.Max_used_connections")
	if !ok || !okUsed {
		return nil
	}
	refused, okRefused := metric(in, "status.Connection_errors_max_connections")
	peak := used
	sampled, ok := in.Snapshot.Levels["status.Max_used_connections"]
	if ok {
		peak = max(used, sampled.Max)
	}
	// The peak starts again at FLUSH STATUS, however long the other data covers.
	window := peakWindow(in.Snapshot)
	p := proposal{
		knob: "max_connections", current: current,
		evidence: counters(in, "status.Max_used_connections", "status.Connection_errors_max_connections"),
	}
	switch {
	case used >= nearlyFull*current:
		p.want = max(roundUp10(used*1.25), roundUp10(current*1.25))
		p.reason = "the connection limit is nearly reached"
		p.confidence = recommend.ConfidenceMedium
		if refused > 0 {
			p.reason = "connections have been refused because max_connections was reached"
			p.confidence = recommend.ConfidenceHigh
		}
		p.notes = []string{"a connection pooler can serve more clients without more server connections"}
		if files, ok := setting(in, "open_files_limit"); ok && files > 0 && p.want > files-openFilesReserve {
			p.want = files - openFilesReserve
			p.notes = append(p.notes, "limited by open_files_limit; raise it to allow more connections")
			if p.want <= current {
				return nil
			}
		}
	case current > 500 && okRefused && refused == 0 && peak*4 < current && window >= minLoweringWindow:
		p.want = max(151, roundUp10(peak*2))
		if peak > used {
			// The peak comes first in the evidence.
			p.evidence[0].Value = recommend.FormatNumber(peak)
			p.evidence[0].Window = highestSince(sampled)
		}
		p.reason = "far fewer connections are used than allowed, and each one may need its own buffers"
		p.confidence = recommend.ConfidenceLow
	default:
		return nil
	}
	return build(in, p)
}

// ratio is a share of bad events that a rule reads from counters.
type ratio struct {
	d      float64 // measured over the whole of the counters' period
	events float64 // how many events that was
	t      float64 // the share above which the rule raises the setting
}

// minEvents is the least number of events expected under the current value.
const minEvents = 100

// since judges the ratio for a value that has been in effect for the share f of
// the counters' period. Even if every event before the change had been a bad
// one, the ratio since the change is at least bounded = (d - (1 - f)) / f, so
// held means bounded > t, that is d > 1 - (1 - t) * f, with at least
// minEvents expected since the change. With f = 1 this is the rule on the
// measured ratio; with f = 0 the counters have seen nothing of the value. Both
// conditions assume events arrive at a steady rate: if traffic fell sharply
// after the change, the current value can still be judged on too few events.
func (r ratio) since(f float64) (bounded float64, held bool) {
	if f <= 0 {
		return 0, false
	}
	bounded = (r.d - (1 - f)) / f
	return bounded, bounded > r.t && (f >= 1 || f*r.events >= minEvents)
}

// changedAt is when the named setting was set, if the server told.
func changedAt(in rules.Input, name string) (time.Time, bool) {
	t, err := time.Parse(time.RFC3339Nano, in.Config.Settings[name+changedAtSuffix].Value)
	return t, err == nil
}

// maxDoubt is the share of the counters' period that an interval may take for
// the samples around it to speak for what happened within it.
const maxDoubt = 0.1

// sessionSettings are those judgedByRatios that SET SESSION can set too, which
// moves the server's time without changing the global value.
var sessionSettings = []string{"max_heap_table_size", "tmp_table_size"}

// inEffectSince is when the named setting took its current value, as far as
// the server and the samples tell. The server's own time is that of the last
// SET, which may have been a SET SESSION, or that of its start, so where the
// samples recorded the value it is held to what they show. It says nothing about
// a server that handed over to this one: unless the samples show that one at the
// same value up to the handover, the handover is the earliest.
func inEffectSince(in rules.Input, name string) (time.Time, bool) {
	t, ok := changedAt(in, name)
	handover := in.Snapshot.Handover
	level, seen := in.Snapshot.Levels[variablePrefix+name]
	last, _ := metric(in, variablePrefix+name)
	current, known := setting(in, name)
	sampled := seen && known
	switch {
	case sampled && last != current:
		// Changed after the last sample that has the value.
		if !ok {
			return in.Snapshot.CollectedAt, true
		}
		return later(t, later(level.Last, handover)), true
	case sampled && ok && t.After(later(level.Since, handover)) && setUnseen(in, name, t):
		return t, true
	case sampled && (level.Since.Before(handover) || ok && t.After(level.Since)):
		return level.Since, true
	case sampled && !level.Other.IsZero() && !level.Other.Before(handover) && (!ok || t.Before(level.Other)):
		// This server was at another value, and its own time does not say when
		// that ended.
		return level.Since, true
	case ok || !handover.IsZero():
		return later(t, handover), true
	}
	return time.Time{}, false
}

// setUnseen says whether a time between two samples that agree on the value
// stands: the value may have been another one until then. That matters when the
// interval weighs much, and is certain for a setting that SET SESSION cannot
// touch. A server start is no such change, and its interval is not counted.
func setUnseen(in rules.Input, name string, t time.Time) bool {
	if _, loaded := in.Config.Settings[name+loadedSuffix]; loaded {
		return false
	}
	around := in.Snapshot.ShareAround(t)
	return around > maxDoubt || around > 0 && !slices.Contains(sessionSettings, name)
}

func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// shareSince is the share of the counters' period for which the values of the
// named settings have all been in effect.
func shareSince(in rules.Input, names ...string) float64 {
	f := 1.0
	for _, name := range names {
		if t, ok := inEffectSince(in, name); ok {
			f = min(f, in.Snapshot.ShareSince(t))
		}
	}
	return f
}

// seenBriefly says that the current value has been in effect for under a day
// of the counters' longer period, which is too little for more than low
// confidence. A value in effect throughout is left to the window guard.
func seenBriefly(in rules.Input, f float64) bool {
	return f < 1 && f*float64(in.Snapshot.CounterSpan()) < float64(safety.MinWindow)
}

// usesMemoryEngine says whether temporary tables are MEMORY tables.
func usesMemoryEngine(in rules.Input) bool {
	return strings.EqualFold(in.Config.Settings["internal_tmp_mem_storage_engine"].Value, "MEMORY")
}

// tmpLimits are the settings that limit an in-memory temporary table.
func tmpLimits(memoryEngine bool) []string {
	if memoryEngine {
		return []string{"tmp_table_size", "max_heap_table_size"}
	}
	return []string{"tmp_table_size"}
}

// values reads the named metrics. ok reports that all of them are there: a
// counter that history left out is unknown, not zero.
func values(m map[string]float64, names ...string) (v []float64, ok bool) {
	v, ok = make([]float64, len(names)), true
	for i, name := range names {
		var found bool
		v[i], found = m[name]
		ok = ok && found
	}
	return v, ok
}

// heldConnections reports the connections a history saw open at once, at its
// highest sample, and how many threads no cache could have served: what the
// gauge rose by within each unbroken run of the data. Connections open at the
// first sample of a run are not in the counters' deltas, and those closed and
// opened again below the run's high are churn. Only a history has Levels, and
// one without the gauge has none either.
func heldConnections(s engine.Snapshot) (peak, threads float64, ok bool) {
	level, ok := s.Levels["status.Threads_connected"]
	return level.Max, level.Rise, ok
}

// threadRatio is the share of connections that needed a new thread. ok reports
// that the measured values alone call for a larger cache.
func threadRatio(in rules.Input) (r ratio, ok bool) {
	s := in.Snapshot
	v, known := values(s.Metrics, "status.Threads_created", "status.Connections", "status.Max_used_connections")
	created, connections, used := v[0], v[1], v[2]
	// Counters that reach back to server start include the threads that first
	// filled the server up to its peak, which no cache avoids, so those are
	// taken off. Counters over a shorter period do not, so the peak says nothing
	// about them. A history that sampled the connections takes off only how far
	// they rose within its data.
	// FLUSH STATUS restarts the peak but not Threads_created, so the server may
	// have filled up to max_connections before it. The measured peak may be
	// above that, as the limit can be lowered while the server runs. That is a
	// guess, too coarse to take off: within it all count as that filling, beyond
	// it all count as churn.
	// Only a flush restarts the peak. A takeover narrows the time it is judged
	// by, but the threads of the filling count from the start in any role.
	_, held, history := heldConnections(s)
	full := s.CounterSpan() >= s.Uptime
	flushed := peakAge(s) < s.Uptime
	if limit, ok := setting(in, "max_connections"); ok && flushed {
		used = max(used, limit)
	}
	if full && !flushed && !history {
		held = used
	}
	warmUp := full && created <= used
	if !known || connections < minEvents || warmUp {
		return r, false
	}
	r = ratio{d: max(0, created-held) / connections, events: connections, t: 0.1}
	return r, r.d > r.t
}

// tableRatio is the share of table cache lookups that missed. ok reports that
// the measured values alone call for a cache larger than current.
func tableRatio(m map[string]float64, current float64) (r ratio, ok bool) {
	v, known := values(m, "status.Table_open_cache_misses", "status.Table_open_cache_hits",
		"status.Table_open_cache_overflows", "status.Open_tables")
	misses, lookups, overflows, open := v[0], v[0]+v[1], v[2], v[3]
	if !known || overflows <= 0 || open < 0.9*current || lookups <= 0 {
		return r, false
	}
	r = ratio{d: misses / lookups, events: lookups, t: 0.01}
	return r, r.d > r.t
}

// tmpRatio is the share of temporary tables written to disk. ok reports that
// the measured values alone call for a larger limit.
func tmpRatio(m map[string]float64) (r ratio, ok bool) {
	v, known := values(m, "status.Created_tmp_disk_tables", "status.Created_tmp_tables")
	disk, total := v[0], v[1]
	if !known || total < minEvents {
		return r, false
	}
	r = ratio{d: disk / total, events: total, t: 0.1}
	return r, r.d > r.t
}

// threadCacheSize grows when many connections need a new thread.
func threadCacheSize(in rules.Input) []recommend.Recommendation {
	current, ok := setting(in, "thread_cache_size")
	limit, okLimit := setting(in, "max_connections")
	used, _ := metric(in, "status.Max_used_connections")
	r, triggered := threadRatio(in)
	if !ok || !okLimit || !triggered {
		return nil
	}
	f := shareSince(in, "thread_cache_size")
	bounded, held := r.since(f)
	if !held {
		return nil
	}
	// No jump to the peak: the 2x cap would cut it and ask for another run,
	// which then holds back. A change from zero is withheld by the guardrails,
	// which name the value given here.
	want := 2 * current
	if current == 0 {
		want = used
	}
	want = min(want, limit)
	if want <= current {
		return nil
	}
	confidence := recommend.ConfidenceMedium
	if bounded > 0.5 {
		confidence = recommend.ConfidenceHigh
	}
	if seenBriefly(in, f) {
		confidence = recommend.ConfidenceLow
	}
	evidence := counters(in, "status.Threads_created", "status.Connections", "status.Max_used_connections")
	if peak, _, ok := heldConnections(in.Snapshot); ok {
		evidence = append(evidence, recommend.Evidence{Metric: "status.Threads_connected",
			Value: recommend.FormatNumber(peak), Window: highestSince(in.Snapshot.Levels["status.Threads_connected"])})
	}
	return build(in, proposal{
		knob: "thread_cache_size", current: current, want: want,
		reason:     "many connections have to create a new thread",
		confidence: confidence,
		evidence:   evidence,
	})
}

// tableOpenCache grows when the cache is full and tables are being reopened.
func tableOpenCache(in rules.Input) []recommend.Recommendation {
	current, ok := setting(in, "table_open_cache")
	r, triggered := tableRatio(in.Snapshot.Metrics, current)
	if !ok || !triggered {
		return nil
	}
	f := shareSince(in, "table_open_cache")
	bounded, held := r.since(f)
	if !held {
		return nil
	}
	want := 2 * current
	var notes []string
	// Each open table may need two file descriptors.
	files, okFiles := setting(in, "open_files_limit")
	connections, okConn := setting(in, "max_connections")
	// The same run may raise max_connections.
	for _, r := range maxConnections(in) {
		if v, err := strconv.ParseFloat(r.Recommended, 64); err == nil {
			connections = max(connections, v)
		}
	}
	if okFiles && okConn && files > 0 {
		if limit := math.Floor((files - 10 - connections) / 2); want > limit {
			want = limit
			notes = []string{"limited by open_files_limit; raise it to allow a larger cache"}
		}
	}
	if want <= current {
		return nil
	}
	confidence := recommend.ConfidenceMedium
	if bounded > 0.1 {
		confidence = recommend.ConfidenceHigh
	}
	if seenBriefly(in, f) {
		confidence = recommend.ConfidenceLow
	}
	return build(in, proposal{
		knob: "table_open_cache", current: current, want: want,
		reason:     "the table cache is full and tables have to be reopened",
		confidence: confidence,
		evidence: counters(in, "status.Table_open_cache_overflows", "status.Table_open_cache_misses",
			"status.Table_open_cache_hits", "status.Open_tables"),
		notes: notes,
	})
}

// tmpTables grows the in-memory temporary table limit when tables spill to
// disk. With the MEMORY engine that limit is the smaller of tmp_table_size and
// max_heap_table_size. With the TempTable engine, the default, it is
// tmp_table_size from 8.0.28, within temptable_max_ram for all tables; before
// 8.0.28 no per-table setting applies.
func tmpTables(in rules.Input) []recommend.Recommendation {
	memoryEngine := usesMemoryEngine(in)
	if !memoryEngine && !parseVersion(in.Version).atLeast(8, 0, 28) {
		return nil
	}
	tmp, okTmp := settingIn(in, "tmp_table_size", "MB")
	heap, okHeap := settingIn(in, "max_heap_table_size", "MB")
	r, triggered := tmpRatio(in.Snapshot.Metrics)
	if !okTmp || (memoryEngine && !okHeap) || !triggered {
		return nil
	}
	effective := tmp
	f := shareSince(in, tmpLimits(memoryEngine)...)
	bounded, held := r.since(f)
	if !held {
		return nil
	}
	ceiling := 256.0
	if ram := float64(in.HostInfo.RAMBytes) / mib; ram > 0 {
		ceiling = min(1024, math.Floor(ram/64))
	}
	type limit struct {
		name    string
		current float64
	}
	limits := []limit{{"tmp_table_size", tmp}}
	note := "temptable_max_ram bounds all in-memory temporary tables of the TempTable engine together"
	if memoryEngine {
		effective = min(tmp, heap)
		limits = append(limits, limit{"max_heap_table_size", heap})
		note = "the MEMORY engine uses the smaller of these two limits; temptable_max_ram does not apply to it"
	} else if all, ok := settingIn(in, "temptable_max_ram", "MB"); ok {
		ceiling = min(ceiling, all)
	}
	want := max(min(2*effective, ceiling), effective)

	confidence := recommend.ConfidenceMedium
	switch {
	case f*r.events < 1000 || seenBriefly(in, f):
		confidence = recommend.ConfidenceLow
	case bounded > 0.25:
		confidence = recommend.ConfidenceHigh
	}
	evidence := counters(in, "status.Created_tmp_disk_tables", "status.Created_tmp_tables",
		"statement_digests.sum_created_tmp_disk_tables")

	var out []recommend.Recommendation
	for _, knob := range limits {
		if knob.current >= want {
			continue
		}
		out = append(out, build(in, proposal{
			knob: knob.name, current: knob.current, want: want,
			reason:     "temporary tables are being written to disk",
			confidence: confidence,
			evidence:   evidence,
			notes:      []string{note},
		})...)
	}
	return out
}
