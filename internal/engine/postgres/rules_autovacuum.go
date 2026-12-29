// SPDX-License-Identifier: FSL-1.1-ALv2

package postgres

import (
	"github.com/tupora/tp-tuner/internal/hostinfo"
	"github.com/tupora/tp-tuner/internal/recommend"
	"github.com/tupora/tp-tuner/internal/rules"
)

// writeHeavy is the number of updated and deleted rows from which autovacuum
// tuning is worth suggesting.
const writeHeavy = 100_000

func init() { register(autovacuumRules) }

var autovacuumRules = []rule{
	{"postgres.autovacuum.vacuum_scale_factor", scaleFactor("autovacuum_vacuum_scale_factor", "vacuumed")},
	{"postgres.autovacuum.analyze_scale_factor", scaleFactor("autovacuum_analyze_scale_factor", "analyzed")},
	{"postgres.autovacuum.vacuum_cost_limit", vacuumCostLimit},
	{"postgres.autovacuum.max_workers", autovacuumMaxWorkers},
}

// churn reports the update and delete evidence of a write-heavy server.
func churn(in rules.Input) ([]recommend.Evidence, bool) {
	// An unknown count can only lower the sum, and is not shown as a zero.
	var sum float64
	var evidence []recommend.Evidence
	for _, name := range []string{"pg_stat_database.tup_updated", "pg_stat_database.tup_deleted"} {
		if rows, ok := metric(in, name); ok {
			sum += rows
			evidence = append(evidence, counter(in, name, rows))
		}
	}
	if sum < writeHeavy {
		return nil, false
	}
	return evidence, true
}

func scaleFactor(knob, verb string) func(rules.Input) []recommend.Recommendation {
	return func(in rules.Input) []recommend.Recommendation {
		current, ok := setting(in, knob)
		evidence, busy := churn(in)
		if !ok || !busy || current <= 0.05 {
			return nil
		}
		return build(in, proposal{
			knob: knob, current: current, want: 0.05,
			reason:     "tables with many updates and deletes should be " + verb + " sooner",
			confidence: recommend.ConfidenceMedium,
			evidence:   evidence,
		})
	}
}

func vacuumCostLimit(in rules.Input) []recommend.Recommendation {
	current, ok := setting(in, "autovacuum_vacuum_cost_limit")
	evidence, busy := churn(in)
	fast := in.HostInfo.Storage == hostinfo.StorageSSD || in.HostInfo.Storage == hostinfo.StorageNVMe
	if !ok || !busy || !fast {
		return nil
	}
	var notes []string
	if current < 0 {
		// -1 means "use vacuum_cost_limit".
		if current, ok = setting(in, "vacuum_cost_limit"); !ok {
			return nil
		}
		notes = []string{"autovacuum_vacuum_cost_limit is -1; the current value shown is vacuum_cost_limit"}
	}
	if current >= 1000 {
		return nil
	}
	return build(in, proposal{
		knob: "autovacuum_vacuum_cost_limit", current: current, want: 1000,
		reason:     "fast storage lets autovacuum do more work between pauses",
		confidence: recommend.ConfidenceMedium,
		evidence:   append(evidence, storageFact(in)...),
		notes:      notes,
	})
}

func autovacuumMaxWorkers(in rules.Input) []recommend.Recommendation {
	current, ok := setting(in, "autovacuum_max_workers")
	evidence, busy := churn(in)
	if !ok || !busy || in.HostInfo.CPUs < 16 || current >= 5 {
		return nil
	}
	return build(in, proposal{
		knob: "autovacuum_max_workers", current: current, want: 5,
		reason:     "a large, write-heavy server can run more autovacuum workers",
		confidence: recommend.ConfidenceLow,
		evidence:   append(evidence, cpuFact(in)),
	})
}
