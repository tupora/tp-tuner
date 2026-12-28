// SPDX-License-Identifier: FSL-1.1-ALv2

package mysql

import (
	"strings"
	"testing"
)

// The rule must not turn a reduction that an unknown number of instances
// limits into one below half of RAM.
func TestBufferPoolRuleDoesNotOverCutOnUnknown(t *testing.T) {
	for _, grown := range []int64{1792, 1920} {
		s := poolServer{old: true, cpus: 8, toolCPUs: 8, cfgInstances: 1}.start(512 * testMiB)
		s.size = s.online(grown * testMiB)
		recs, warnings := poolAdvice(fixture(t), s, 2048, true)
		if len(recs) != 0 || !strings.Contains(strings.Join(warnings, "\n"),
			"check innodb_buffer_pool_instances in my.cnf") {
			t.Errorf("%d MB: %+v %q", grown, recs, warnings)
		}
	}
}

// A pool far too small whose largest kept size is within 10% of the current one
// is still told of it.
func TestBufferPoolSmallStepTowardsTarget(t *testing.T) {
	// 20 CPUs: 5 instances from 1 GB, so a restart keeps multiples of 640 MB.
	s := poolServer{cpus: 20, toolCPUs: 20}.start(128 * testMiB)
	s.size = s.online(2432 * testMiB)
	recs, warnings := poolAdvice(fixture(t), s, 4900, true)
	if len(recs) != 1 || recs[0].Recommended != "2560" {
		t.Errorf("%+v %q", recs, warnings)
	}
}
