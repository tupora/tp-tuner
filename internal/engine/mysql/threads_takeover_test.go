// SPDX-License-Identifier: FSL-1.1-ALv2

package mysql

import (
	"testing"
	"time"

	"github.com/tupora/tp-tuner/internal/engine"
)

// A takeover narrows the time the peak is judged by, but flushes nothing: the
// threads that filled the server still count from its start.
func TestThreadCacheAfterATakeover(t *testing.T) {
	// Each history covers more than the uptime, as the server restarted in it,
	// and the takeover came shortly after that restart.
	churn := []threadSample{{0, 100000, 2, 31, 2}, {600, 100600, 602, 1231, 42},
		{660, 10, 2, 31, 2}, {70000, 69350, 202, 431, 42}}
	filling := []threadSample{{0, 100000, 2, 31, 2}, {600, 100600, 3, 32, 3},
		{660, 10, 2, 31, 2}, {70000, 69350, 202, 231, 202}}
	failback := func(s *engine.Snapshot) { s.PrimarySince = s.CollectedAt.Add(-69000 * time.Second) }
	handover := func(s *engine.Snapshot) { s.Handover = s.CollectedAt.Add(-69000 * time.Second) }
	for name, c := range map[string]struct {
		samples []threadSample
		edit    func(*engine.Snapshot)
		want    string
	}{
		"failback":                {churn, failback, "22"},
		"handover":                {churn, handover, "22"},
		"filling after failback":  {filling, failback, ""},
		"flushed since the start": {churn, func(s *engine.Snapshot) { s.Metrics["status.Uptime_since_flush_status"] = 5 }, ""},
	} {
		in := threadHistory(t, "11", 202, c.samples...)
		// More than the 800 threads that were created.
		set(&in, "max_connections", "1000")
		c.edit(&in.Snapshot)
		if got := run(t, in)["thread_cache_size"]; got.Recommended != c.want {
			t.Errorf("%s: %+v", name, got)
		}
	}
}
