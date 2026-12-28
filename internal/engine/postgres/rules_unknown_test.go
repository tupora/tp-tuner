// SPDX-License-Identifier: FSL-1.1-ALv2

package postgres

import (
	"maps"
	"testing"

	"github.com/tupora/tp-tuner/internal/rules"
)

func drop(in *rules.Input, name string) {
	in.Snapshot.Metrics = maps.Clone(in.Snapshot.Metrics)
	delete(in.Snapshot.Metrics, name)
}

// An unknown counter is not a zero: it gives no ratio, no size and no evidence.
func TestRulesUnknownCounter(t *testing.T) {
	for _, name := range []string{"pg_stat_database.blks_hit", "pg_stat_database.blks_read"} {
		in := fixture(t)
		drop(&in, name)
		rec := run(t, in)["shared_buffers"]
		if len(rec.Evidence) != 1 || rec.Confidence != "low" {
			t.Errorf("without %s: %+v", name, rec)
		}
	}

	in := fixture(t)
	drop(&in, "pg_stat_database.temp_bytes")
	if rec, ok := run(t, in)["work_mem"]; ok {
		t.Errorf("without temp_bytes: %+v", rec)
	}

	in = fixture(t)
	drop(&in, "pg_stat_database.tup_deleted")
	rec := run(t, in)["autovacuum_vacuum_scale_factor"]
	if len(rec.Evidence) != 1 || rec.Evidence[0].Metric != "pg_stat_database.tup_updated" {
		t.Errorf("without tup_deleted: %+v", rec)
	}
}
