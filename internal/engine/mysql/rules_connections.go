// SPDX-License-Identifier: FSL-1.1-ALv2

package mysql

import (
	"math"
	"strings"
	"time"

	"github.com/tupora/tp-tuner/internal/engine"
	"github.com/tupora/tp-tuner/internal/recommend"
	"github.com/tupora/tp-tuner/internal/rules"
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

// roundUp10 rounds up to a multiple of ten.
func roundUp10(v float64) float64 { return math.Ceil(v/10) * 10 }

// maxConnections raises the limit when the peak use nearly reaches it and
// lowers a large limit that is barely used. Refused connections alone do not
// raise it: the counter never goes down, so every run would raise again.
func maxConnections(in rules.Input) []recommend.Recommendation {
	current, ok := setting(in, "max_connections")
	used, okUsed := metric(in, "status.Max_used_connections")
	if !ok || !okUsed {
		return nil
	}
	refused, _ := metric(in, "status.Connection_errors_max_connections")
	// The peak starts again at FLUSH STATUS.
	window := in.Snapshot.Uptime
	if w := in.Snapshot.Windows[flushSource]; w > 0 && w < window {
		window = w
	}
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
	case current > 500 && used*4 < current && window >= minLoweringWindow:
		p.want = max(151, roundUp10(used*2))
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
// measured ratio. Both conditions assume events arrive at a steady rate: if
// traffic fell sharply after the change, the current value can still be judged
// on too few events.
func (r ratio) since(f float64) (bounded float64, held bool) {
	bounded = (r.d - (1 - f)) / f
	return bounded, bounded > r.t && (f >= 1 || f*r.events >= minEvents)
}

// shareSince is the share of the time since server start for which the values
// of the named settings have all been in effect.
func shareSince(s engine.Snapshot, names ...string) float64 {
	f := 1.0
	for _, name := range names {
		if age, ok := s.Metrics[changedMetric+name]; ok && s.Uptime > 0 {
			f = min(f, max(age, 1)/s.Uptime.Seconds())
		}
	}
	return f
}

// threadRatio is the share of connections that needed a new thread. ok reports
// that the measured values alone call for a larger cache.
func threadRatio(m map[string]float64) (r ratio, ok bool) {
	created := m["status.Threads_created"]
	connections := m["status.Connections"]
	used, okUsed := m["status.Max_used_connections"]
	if !okUsed || connections < minEvents || created <= used {
		return r, false
	}
	r = ratio{d: created / connections, events: connections, t: 0.1}
	return r, r.d > r.t
}

// tableRatio is the share of table cache lookups that missed. ok reports that
// the measured values alone call for a cache larger than current.
func tableRatio(m map[string]float64, current float64) (r ratio, ok bool) {
	misses := m["status.Table_open_cache_misses"]
	lookups := misses + m["status.Table_open_cache_hits"]
	if m["status.Table_open_cache_overflows"] <= 0 || m["status.Open_tables"] < 0.9*current || lookups <= 0 {
		return r, false
	}
	r = ratio{d: misses / lookups, events: lookups, t: 0.01}
	return r, r.d > r.t
}

// tmpRatio is the share of temporary tables written to disk. ok reports that
// the measured values alone call for a larger limit.
func tmpRatio(m map[string]float64) (r ratio, ok bool) {
	total := m["status.Created_tmp_tables"]
	if total < minEvents {
		return r, false
	}
	r = ratio{d: m["status.Created_tmp_disk_tables"] / total, events: total, t: 0.1}
	return r, r.d > r.t
}

// threadCacheSize grows when many connections need a new thread.
func threadCacheSize(in rules.Input) []recommend.Recommendation {
	current, ok := setting(in, "thread_cache_size")
	limit, okLimit := setting(in, "max_connections")
	used, _ := metric(in, "status.Max_used_connections")
	r, triggered := threadRatio(in.Snapshot.Metrics)
	if !ok || !okLimit || !triggered {
		return nil
	}
	bounded, held := r.since(shareSince(in.Snapshot, "thread_cache_size"))
	if !held {
		return nil
	}
	want := min(max(2*current, used), limit)
	if want <= current {
		return nil
	}
	confidence := recommend.ConfidenceMedium
	if bounded > 0.5 {
		confidence = recommend.ConfidenceHigh
	}
	return build(in, proposal{
		knob: "thread_cache_size", current: current, want: want,
		reason:     "many connections have to create a new thread",
		confidence: confidence,
		evidence:   counters(in, "status.Threads_created", "status.Connections", "status.Max_used_connections"),
	})
}

// tableOpenCache grows when the cache is full and tables are being reopened.
func tableOpenCache(in rules.Input) []recommend.Recommendation {
	current, ok := setting(in, "table_open_cache")
	r, triggered := tableRatio(in.Snapshot.Metrics, current)
	if !ok || !triggered {
		return nil
	}
	bounded, held := r.since(shareSince(in.Snapshot, "table_open_cache"))
	if !held {
		return nil
	}
	want := 2 * current
	var notes []string
	// Each open table may need two file descriptors.
	files, okFiles := setting(in, "open_files_limit")
	connections, okConn := setting(in, "max_connections")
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
	memoryEngine := strings.EqualFold(in.Config.Settings["internal_tmp_mem_storage_engine"].Value, "MEMORY")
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
	names := []string{"tmp_table_size"}
	if memoryEngine {
		names = append(names, "max_heap_table_size")
	}
	bounded, held := r.since(shareSince(in.Snapshot, names...))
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
	case r.events < 1000:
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
