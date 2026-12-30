// SPDX-License-Identifier: FSL-1.1-ALv2

package mysql

import "testing"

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
