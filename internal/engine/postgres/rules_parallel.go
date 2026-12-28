// SPDX-License-Identifier: FSL-1.1-ALv2

package postgres

import (
	"github.com/tupora/tp-tuner/internal/recommend"
	"github.com/tupora/tp-tuner/internal/rules"
)

func init() { register(parallelRules) }

var parallelRules = []rule{
	{"postgres.parallel.max_worker_processes", parallel("max_worker_processes",
		"the worker pool should cover every CPU",
		func(cpus int, _ string, current float64) float64 { return max(float64(cpus), current) })},
	{"postgres.parallel.max_parallel_workers", parallel("max_parallel_workers",
		"parallel query workers should match the CPU count",
		func(cpus int, _ string, _ float64) float64 { return float64(cpus) })},
	{"postgres.parallel.max_parallel_workers_per_gather", parallel("max_parallel_workers_per_gather",
		"workers per query should fit the CPU count and the workload",
		func(cpus int, profile string, _ float64) float64 {
			switch profile {
			case rules.ProfileOLTP:
				return float64(min(2, cpus/2))
			case rules.ProfileOLAP:
				return float64(cpus / 2)
			}
			return float64(min(4, cpus/2))
		})},
	{"postgres.parallel.max_parallel_maintenance_workers", parallel("max_parallel_maintenance_workers",
		"parallel maintenance workers should be about half the CPUs, up to 4",
		func(cpus int, _ string, _ float64) float64 { return float64(min(4, cpus/2)) })},
}

func parallel(knob, reason string, target func(cpus int, profile string, current float64) float64) func(rules.Input) []recommend.Recommendation {
	return func(in rules.Input) []recommend.Recommendation {
		current, ok := setting(in, knob)
		if !ok || in.HostInfo.CPUs <= 0 {
			return nil
		}
		p := profile(in)
		evidence := []recommend.Evidence{cpuFact(in)}
		// The only one of these values that the profile changes.
		if knob == "max_parallel_workers_per_gather" {
			evidence = append(evidence, profileEvidence(in)...)
		}
		return build(in, proposal{
			knob: knob, current: current, want: target(in.HostInfo.CPUs, p, current),
			reason:     reason + " (profile: " + p + ")",
			confidence: recommend.ConfidenceMedium,
			evidence:   evidence,
		})
	}
}
