// SPDX-License-Identifier: FSL-1.1-ALv2

package mysql

import (
	"testing"
	"time"
)

// The threads that filled the server up to its peak are not churn, also when a
// few were created beyond it. A server held 480 connections and twice had 30
// more for a second.
func TestThreadCacheFirstFillingIsNotChurn(t *testing.T) {
	for name, c := range map[string]struct {
		created, connections float64
		cache                string
		want                 string
	}{
		"just above the peak": {522, 550, "9", ""},
		"after applying 18":   {522, 550, "18", ""},
		"long after":          {522, 100000, "18", ""},
		"real churn":          {2000, 5000, "9", "18"},
	} {
		in := fixture(t)
		set(&in, "max_connections", "1000")
		set(&in, "thread_cache_size", c.cache)
		setMetrics(&in, map[string]float64{"status.Threads_created": c.created,
			"status.Max_used_connections": 510, "status.Connections": c.connections})
		if got := run(t, in)["thread_cache_size"].Recommended; got != c.want {
			t.Errorf("%s: recommended %q, want %q", name, got, c.want)
		}
	}
}

// After a flush the measured peak says too little to be taken off, also when
// max_connections cannot be read either.
func TestThreadRatioAfterAFlushWithoutTheLimit(t *testing.T) {
	in := fixture(t)
	delete(in.Config.Settings, "max_connections")
	in.Snapshot.Windows = map[string]time.Duration{flushSource: time.Hour}
	setMetrics(&in, map[string]float64{"status.Threads_created": 600,
		"status.Max_used_connections": 510, "status.Connections": 1000})
	if r, ok := threadRatio(in); !ok || r.d != 0.6 {
		t.Errorf("ratio = %v, %v, want 0.6", r.d, ok)
	}
}
