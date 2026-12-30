// SPDX-License-Identifier: FSL-1.1-ALv2

package mysql

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/tupora/tp-tuner/internal/safety"
)

// The rule must not turn a reduction that an unknown number of instances
// limits into one below half of RAM.
func TestBufferPoolRuleDoesNotOverCutOnUnknown(t *testing.T) {
	for _, grown := range []int64{1792, 1920} {
		s := poolServer{old: true, cpus: 8, toolCPUs: 8, cfgInstances: 1}.start(512 * testMiB)
		s.size = s.online(grown * testMiB)
		recs, warnings := poolAdvice(fixture(t), s, 2048, true)
		if poolRec(recs) != nil || !strings.Contains(strings.Join(warnings, "\n"),
			fmt.Sprintf("SET PERSIST_ONLY innodb_buffer_pool_size = %d, PERSIST_ONLY innodb_buffer_pool_chunk_size = "+
				"134217728, PERSIST_ONLY innodb_buffer_pool_instances = 1, restart, then run again", grown*testMiB)) {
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
	if r := poolRec(recs); r == nil || r.Recommended != "2560" {
		t.Errorf("%+v %q", recs, warnings)
	}
}

// A pool larger than RAM on a tiny host whose largest kept size is below
// 128 MB is still told of it.
func TestBufferPoolTinyHostIsNotSilent(t *testing.T) {
	s := poolServer{old: true, cpus: 8, toolCPUs: 8, cfgChunk: 100 * testMiB}.start(200 * testMiB)
	recs, warnings := poolAdvice(fixture(t), s, 200, false)
	if msg := checkAdvice(s, 200, recs, warnings); msg != "" {
		t.Error(msg)
	}
}

// The buffer pool sizing holds back unless it knows the persisted values were
// read.
func TestCurrentConfigPersistedPoolValues(t *testing.T) {
	const name = "innodb_buffer_pool_instances"
	q := server("8.0.36")
	q.errs[poolPersistedSQL] = errors.New("command denied")
	c, err := adapter(q).CurrentConfig(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := c.Settings[safety.MySQLPersistedRead]; ok {
		t.Errorf("unreadable, yet read = %+v", got)
	}
	delete(q.errs, poolPersistedSQL)
	q.results[poolPersistedSQL] = rows{{"name": name, "value": "4"}}
	if c, err = adapter(q).CurrentConfig(context.Background()); err != nil {
		t.Fatal(err)
	}
	if c.Settings[safety.MySQLPersistedRead].Value != "yes" || c.Settings[name+safety.MySQLPersisted].Value != "4" {
		t.Errorf("read = %+v, persisted = %+v",
			c.Settings[safety.MySQLPersistedRead], c.Settings[name+safety.MySQLPersisted])
	}
}

// A persisted size overrides what a managed service's provider sets, so it is
// read along with the other two pool settings.
func TestPoolPersistedQueryReadsAllThree(t *testing.T) {
	for _, name := range []string{"innodb_buffer_pool_size", "innodb_buffer_pool_chunk_size", "innodb_buffer_pool_instances"} {
		if !strings.Contains(poolPersistedSQL, "'"+name+"'") {
			t.Errorf("%s is not read: %s", name, poolPersistedSQL)
		}
	}
}

// A raise that ends below 128 MB is still a raise.
func TestBufferPoolKeepsSmallRaise(t *testing.T) {
	for _, old := range []bool{true, false} {
		for _, c := range []struct {
			sizeMB int64
			want   string
		}{{25, "50"}, {50, "100"}, {60, "120"}} {
			s := poolServer{old: old, cpus: 8, toolCPUs: 8}.start(c.sizeMB * testMiB)
			recs, warnings := poolAdvice(fixture(t), s, 4096, false)
			if r := poolRec(recs); r == nil || r.Recommended != c.want {
				t.Errorf("8.4=%t %d MB: %+v %q", !old, c.sizeMB, r, warnings)
			}
			if msg := checkAdvice(s, 4096, recs, warnings); msg != "" {
				t.Error(msg)
			}
		}
	}
}

// The sizing learns of a managed service from the settings.
func TestCurrentConfigManagedService(t *testing.T) {
	for basedir, want := range map[string]string{"/usr/": "", "/rdsdbbin/mysql/": "Amazon RDS"} {
		q := server("8.0.36")
		q.results[variablesSQL] = append(q.results[variablesSQL], variable("basedir", basedir))
		c, err := adapter(q).CurrentConfig(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if got := c.Settings[safety.MySQLManagedService].Value; got != want {
			t.Errorf("basedir %s: %q, want %q", basedir, got, want)
		}
	}
}
