// SPDX-License-Identifier: FSL-1.1-ALv2

package mysql

import (
	"math"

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

// roundUp10 rounds up to a multiple of ten.
func roundUp10(v float64) float64 { return math.Ceil(v/10) * 10 }

// maxConnections raises the limit when it is nearly reached and lowers a large
// limit that is barely used.
func maxConnections(in rules.Input) []recommend.Recommendation {
	current, ok := setting(in, "max_connections")
	used, okUsed := metric(in, "status.Max_used_connections")
	if !ok || !okUsed {
		return nil
	}
	refused, _ := metric(in, "status.Connection_errors_max_connections")
	p := proposal{
		knob: "max_connections", current: current,
		evidence: counters(in, "status.Max_used_connections", "status.Connection_errors_max_connections"),
	}
	switch {
	case refused > 0 || used >= 0.85*current:
		p.want = max(roundUp10(used*1.25), roundUp10(current*1.25))
		p.reason = "the connection limit is nearly reached"
		p.confidence = recommend.ConfidenceMedium
		if refused > 0 {
			p.reason = "connections have been refused because max_connections was reached"
			p.confidence = recommend.ConfidenceHigh
		}
		p.notes = []string{"a connection pooler can serve more clients without more server connections"}
	case current > 500 && used*4 < current:
		p.want = max(151, roundUp10(used*2))
		p.reason = "far fewer connections are used than allowed, and each one may need its own buffers"
		p.confidence = recommend.ConfidenceLow
	default:
		return nil
	}
	return build(in, p)
}

// threadCacheSize grows when many connections need a new thread.
func threadCacheSize(in rules.Input) []recommend.Recommendation {
	current, ok := setting(in, "thread_cache_size")
	limit, okLimit := setting(in, "max_connections")
	created, _ := metric(in, "status.Threads_created")
	connections, _ := metric(in, "status.Connections")
	used, okUsed := metric(in, "status.Max_used_connections")
	if !ok || !okLimit || !okUsed || connections < 100 || created/connections <= 0.1 || created <= used {
		return nil
	}
	want := min(max(2*current, used), limit)
	if want <= current {
		return nil
	}
	confidence := recommend.ConfidenceMedium
	if created/connections > 0.5 {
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
	overflows, _ := metric(in, "status.Table_open_cache_overflows")
	misses, _ := metric(in, "status.Table_open_cache_misses")
	hits, _ := metric(in, "status.Table_open_cache_hits")
	open, _ := metric(in, "status.Open_tables")
	if !ok || overflows <= 0 || open < 0.9*current || misses <= 0.01*(hits+misses) {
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
	if misses > 0.1*(hits+misses) {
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

// tmpTables grows the in-memory temporary table limit, which is the smaller of
// tmp_table_size and max_heap_table_size, when tables spill to disk.
func tmpTables(in rules.Input) []recommend.Recommendation {
	tmp, okTmp := settingIn(in, "tmp_table_size", "MB")
	heap, okHeap := settingIn(in, "max_heap_table_size", "MB")
	disk, _ := metric(in, "status.Created_tmp_disk_tables")
	total, _ := metric(in, "status.Created_tmp_tables")
	if !okTmp || !okHeap || total < 100 || disk/total <= 0.1 {
		return nil
	}
	effective := min(tmp, heap)
	ceiling := 256.0
	if ram := float64(in.HostInfo.RAMBytes) / mib; ram > 0 {
		ceiling = min(1024, math.Floor(ram/64))
	}
	want := max(min(2*effective, ceiling), effective)

	confidence := recommend.ConfidenceMedium
	switch {
	case total < 1000:
		confidence = recommend.ConfidenceLow
	case disk/total > 0.25:
		confidence = recommend.ConfidenceHigh
	}
	evidence := counters(in, "status.Created_tmp_disk_tables", "status.Created_tmp_tables",
		"statement_digests.sum_created_tmp_disk_tables")

	var out []recommend.Recommendation
	for _, knob := range []struct {
		name    string
		current float64
	}{{"tmp_table_size", tmp}, {"max_heap_table_size", heap}} {
		if knob.current >= want {
			continue
		}
		out = append(out, build(in, proposal{
			knob: knob.name, current: knob.current, want: want,
			reason:     "temporary tables are being written to disk",
			confidence: confidence,
			evidence:   evidence,
			notes:      []string{"with the TempTable engine, temptable_max_ram also bounds in-memory temporary tables"},
		})...)
	}
	return out
}
