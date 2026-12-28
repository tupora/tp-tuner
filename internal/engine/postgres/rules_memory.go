// SPDX-License-Identifier: FSL-1.1-ALv2

package postgres

import (
	"math"

	"github.com/tupora/tp-tuner/internal/recommend"
	"github.com/tupora/tp-tuner/internal/rules"
)

func init() { register(memoryRules) }

var memoryRules = []rule{
	{"postgres.memory.shared_buffers", sharedBuffers},
	{"postgres.memory.effective_cache_size", effectiveCacheSize},
	{"postgres.memory.work_mem", workMem},
	{"postgres.memory.maintenance_work_mem", maintenanceWorkMem},
}

// sharedBuffers targets a quarter of RAM. Values between 25% and 40% of RAM
// are left alone.
func sharedBuffers(in rules.Input) []recommend.Recommendation {
	current, ok := settingIn(in, "shared_buffers", "MB")
	ram := float64(in.HostInfo.RAMBytes) / mib
	if !ok || ram <= 0 {
		return nil
	}
	want := math.Floor(ram / 4)
	tooSmall := differs(current, want) && current < want
	if !tooSmall && current <= 0.4*ram {
		return nil
	}

	p := proposal{
		knob: "shared_buffers", current: current, want: want,
		reason:     "shared_buffers should be about 25% of RAM",
		confidence: recommend.ConfidenceLow,
		evidence:   []recommend.Evidence{ramFact(in)},
	}
	// With one of the two unknown the ratio would read as 0% or 100%.
	hit, okHit := metric(in, "pg_stat_database.blks_hit")
	read, okRead := metric(in, "pg_stat_database.blks_read")
	if okHit && okRead && hit+read > 0 {
		ratio := hit / (hit + read)
		p.evidence = append(p.evidence, counterFrom(in, "pg_stat_database", "cache_hit_ratio", math.Round(ratio*10_000)/10_000))
		p.confidence = recommend.ConfidenceMedium
		if tooSmall && ratio < 0.99 {
			p.confidence = recommend.ConfidenceHigh
			p.reason += "; the buffer cache hit ratio is below 99%"
		}
	}
	return build(in, p)
}

// effectiveCacheSize tells the planner how much memory caches data.
func effectiveCacheSize(in rules.Input) []recommend.Recommendation {
	current, ok := settingIn(in, "effective_cache_size", "MB")
	ram := float64(in.HostInfo.RAMBytes) / mib
	want := math.Floor(ram * 0.75)
	if !ok || ram <= 0 || !differs(current, want) {
		return nil
	}
	return build(in, proposal{
		knob: "effective_cache_size", current: current, want: want,
		reason:     "effective_cache_size should reflect the RAM available for caching, about 75% on a dedicated server",
		confidence: recommend.ConfidenceMedium,
		evidence:   []recommend.Evidence{ramFact(in)},
	})
}

// workMem grows only when queries spill to temporary files.
func workMem(in rules.Input) []recommend.Recommendation {
	current, ok := settingIn(in, "work_mem", "kB")
	connections, okConn := setting(in, "max_connections")
	files, _ := metric(in, "pg_stat_database.temp_files")
	bytes, okBytes := metric(in, "pg_stat_database.temp_bytes")
	ram := float64(in.HostInfo.RAMBytes)
	if !ok || !okConn || connections <= 0 || ram <= 0 || files <= 0 || !okBytes {
		return nil
	}
	// Leave room for every connection to use it at once.
	share := 0.25
	if profile(in) == rules.ProfileOLAP {
		share = 0.5
	}
	ceiling := math.Floor(ram * share / connections / 1024)
	averageFile := math.Ceil(bytes / files / 1024)
	want := min(max(2*current, averageFile), ceiling)
	if want <= current {
		return nil
	}
	confidence := recommend.ConfidenceMedium
	if files < 10 {
		confidence = recommend.ConfidenceLow
	}
	return build(in, proposal{
		knob: "work_mem", current: current, want: want,
		reason:     "queries spill sorts or hashes to temporary files",
		confidence: confidence,
		evidence: []recommend.Evidence{
			counter(in, "pg_stat_database.temp_files", files),
			counter(in, "pg_stat_database.temp_bytes", bytes),
		},
	})
}

// maintenanceWorkMem targets 1/16 of RAM, up to 2 GB.
func maintenanceWorkMem(in rules.Input) []recommend.Recommendation {
	current, ok := settingIn(in, "maintenance_work_mem", "MB")
	ram := float64(in.HostInfo.RAMBytes) / mib
	want := min(math.Floor(ram/16), 2047)
	if !ok || ram <= 0 || want <= current || !differs(current, want) {
		return nil
	}
	evidence := []recommend.Evidence{ramFact(in)}
	if workers, ok := setting(in, "autovacuum_max_workers"); ok {
		evidence = append(evidence, hostFact("autovacuum_max_workers", recommend.FormatNumber(workers)))
	}
	return build(in, proposal{
		knob: "maintenance_work_mem", current: current, want: want,
		reason:     "more memory speeds up VACUUM and index builds",
		confidence: recommend.ConfidenceMedium,
		evidence:   evidence,
	})
}
