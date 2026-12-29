// SPDX-License-Identifier: FSL-1.1-ALv2

package mysql

import (
	"fmt"
	"math"

	"github.com/tupora/tp-tuner/internal/hostinfo"
	"github.com/tupora/tp-tuner/internal/recommend"
	"github.com/tupora/tp-tuner/internal/rules"
	"github.com/tupora/tp-tuner/internal/safety"
)

func init() { register(innodbRules) }

var innodbRules = []rule{
	{"mysql.innodb.buffer_pool_size", bufferPoolSize},
	{"mysql.innodb.redo_log_capacity", redoLogCapacity},
	{"mysql.innodb.io_capacity", ioCapacity},
	{"mysql.innodb.io_capacity_max", ioCapacityMax},
}

// bufferPoolSize targets 65% of RAM. Values between 50% and 80% of RAM are
// left alone.
func bufferPoolSize(in rules.Input) []recommend.Recommendation {
	current, ok := settingIn(in, "innodb_buffer_pool_size", "MB")
	ram := float64(in.HostInfo.RAMBytes) / mib
	if !ok || ram <= 0 {
		return nil
	}
	target := max(math.Floor(0.65*ram/128)*128, 128)
	pool := safety.MySQLPool{Version: in.Version, CPUs: in.HostInfo.CPUs,
		Setting: func(name string) string { return in.Config.Settings[name].Value }}
	// The server rounds the size up, so round down to one it keeps.
	want := pool.Floor(target*mib) / mib
	if want < 128 && current > 0.8*ram {
		// Nothing is kept below the target; the smallest kept size still
		// shrinks a pool that is too large.
		want = pool.Ceil(128*mib) / mib
	}
	// The guardrails say why the server keeps no such size, or fit it below 1 GB.
	oversized := current > 0.8*ram
	stuck := oversized && (want < 128 || want >= current)
	if stuck || (oversized || current < target) && pool.Doubt(target*mib) != "" {
		want = target
	}
	if want < 128 {
		return nil
	}
	tooSmall := current < 0.5*ram && want > current && differs(current, want)
	tooLarge := current > 0.8*ram && want < current
	if !tooSmall && !tooLarge {
		return nil
	}

	requests, _ := metric(in, "status.Innodb_buffer_pool_read_requests")
	reads, okReads := metric(in, "status.Innodb_buffer_pool_reads")
	free, okFree := metric(in, "status.Innodb_buffer_pool_pages_free")
	total, _ := metric(in, "status.Innodb_buffer_pool_pages_total")
	waitFree, _ := metric(in, "status.Innodb_buffer_pool_wait_free")
	// Free pages and no waits mean the data already fits. Waits that history
	// left out are unknown; keeping the current size is then the safe choice.
	if tooSmall && okFree && total > 0 && free/total > 0.2 && waitFree == 0 {
		return nil
	}

	p := proposal{
		knob: "innodb_buffer_pool_size", current: current, want: want,
		reason:     "innodb_buffer_pool_size should be about 65% of RAM on a dedicated server",
		confidence: recommend.ConfidenceLow,
		evidence:   []recommend.Evidence{ramFact(in)},
	}
	if want > target {
		p.notes = []string{fmt.Sprintf("the server keeps no size up to %.0f MB; this is the smallest it keeps", target)}
		if refused := pool.Refused(target * mib); refused != "" {
			p.notes = []string{fmt.Sprintf("the target is %.0f MB, but %s", target, refused)}
		}
	}
	if want < target {
		p.notes = []string{fmt.Sprintf("rounded down from %.0f MB to a size the server keeps: a multiple of "+
			"innodb_buffer_pool_chunk_size times innodb_buffer_pool_instances", target)}
	}
	ratio := 1.0
	if okReads && requests > 0 {
		ratio = 1 - reads/requests
		p.evidence = append(p.evidence, counter(in, "buffer_pool_hit_ratio", math.Round(ratio*10_000)/10_000))
		p.confidence = recommend.ConfidenceMedium
	}
	if pages := counters(in, "status.Innodb_buffer_pool_pages_free", "status.Innodb_buffer_pool_pages_total"); len(pages) > 0 {
		p.evidence = append(p.evidence, pages...)
		p.confidence = recommend.ConfidenceMedium
	}
	switch {
	case tooLarge:
		p.reason = "innodb_buffer_pool_size leaves too little RAM for everything else, " +
			"which risks swapping or the OOM killer"
		p.confidence = recommend.ConfidenceMedium
	case waitFree > 0:
		p.evidence = append(p.evidence, counter(in, "status.Innodb_buffer_pool_wait_free", waitFree))
		p.confidence = recommend.ConfidenceHigh
		p.reason += "; queries have waited for free pages"
	case ratio < 0.99:
		p.confidence = recommend.ConfidenceHigh
		p.reason += "; the buffer pool hit ratio is below 99%"
	}
	return build(in, p)
}

// redoLogCapacity sizes the redo log to hold one hour of writes. It never
// shrinks it.
func redoLogCapacity(in rules.Input) []recommend.Recommendation {
	// Aurora has no redo log files to size.
	if _, aurora := in.Config.Settings["aurora_version"]; aurora {
		return nil
	}
	written, ok := metric(in, "status.Innodb_os_log_written")
	// The time the bytes were written in, which in a history is not the uptime.
	span := in.Snapshot.CounterSpan().Seconds()
	if !ok || span < 60 {
		return nil
	}
	perHour := written / span * 3600
	want := math.Ceil(perHour/mib/64) * 64

	p := proposal{
		reason:     "the redo log should hold about an hour of writes, so that checkpoints are not forced",
		confidence: recommend.ConfidenceMedium,
		evidence: []recommend.Evidence{
			counter(in, "status.Innodb_os_log_written", written),
			counter(in, "redo_bytes_per_hour", math.Round(perHour)),
		},
	}
	p.evidence = append(p.evidence,
		counters(in, "innodb_metrics.log_lsn_checkpoint_age", "innodb_metrics.log_max_modified_age_async")...)
	age, _ := metric(in, "innodb_metrics.log_lsn_checkpoint_age")
	limit, _ := metric(in, "innodb_metrics.log_max_modified_age_async")
	if limit > 0 && age > 0.75*limit {
		p.confidence = recommend.ConfidenceHigh
		p.reason += "; the checkpoint age is close to the point where flushing is forced"
	}

	// innodb_redo_log_capacity exists from 8.0.30. The catalog cannot express
	// a patch version, so the gate is here.
	if parseVersion(in.Version).atLeast(8, 0, 30) {
		current, ok := settingIn(in, "innodb_redo_log_capacity", "MB")
		// A server sized with the older innodb_log_file_size settings keeps the
		// default in the variable, so prefer the capacity actually in use.
		// It describes the configuration, so it is read with the settings:
		// an old sample would not show a change made since.
		if used, found := setting(in, "status.Innodb_redo_log_capacity_resized"); found && used > 0 {
			current, ok = used/mib, true
			p.evidence = append(p.evidence, fact("status.Innodb_redo_log_capacity_resized", recommend.FormatNumber(used)))
		}
		if !ok || want <= current || !differs(current, want) {
			return nil
		}
		// The INNODB_METRICS counters above are disabled by default; these
		// status variables are always on.
		head, okHead := metric(in, "status.Innodb_redo_log_current_lsn")
		tail, okTail := metric(in, "status.Innodb_redo_log_checkpoint_lsn")
		if age := head - tail; okHead && okTail && age >= 0 {
			p.evidence = append(p.evidence, fact("redo_checkpoint_age", recommend.FormatNumber(age)))
			if p.confidence != recommend.ConfidenceHigh && age > 0.6*current*mib {
				p.confidence = recommend.ConfidenceHigh
				p.reason += "; the checkpoint age is above 60% of the redo log capacity"
			}
		}
		p.knob, p.current, p.want = "innodb_redo_log_capacity", current, want
		return build(in, p)
	}

	size, okSize := settingIn(in, "innodb_log_file_size", "MB")
	files, okFiles := setting(in, "innodb_log_files_in_group")
	if !okSize || !okFiles || files < 1 || want <= size*files || !differs(size*files, want) {
		return nil
	}
	p.knob, p.current, p.want = "innodb_log_file_size", size, math.Ceil(want/files)
	p.notes = []string{fmt.Sprintf(
		"total redo capacity is innodb_log_file_size times innodb_log_files_in_group (%g files)", files)}
	return build(in, p)
}

// ioTargets is the innodb_io_capacity for each storage type.
var ioTargets = map[string]float64{
	hostinfo.StorageHDD:  200,
	hostinfo.StorageSSD:  2000,
	hostinfo.StorageNVMe: 10000,
}

// ioProposal starts a proposal for one of the IO capacity knobs, with the
// storage type and the flushing statistics as evidence.
func ioProposal(in rules.Input, knob string, current, want float64) proposal {
	p := proposal{
		knob: knob, current: current, want: want,
		reason:     knob + " should match what the storage can do",
		confidence: recommend.ConfidenceLow,
		evidence:   []recommend.Evidence{fact("host.storage", in.HostInfo.Storage)},
	}
	stats := counters(in, "status.Innodb_buffer_pool_pages_dirty",
		"status.Innodb_buffer_pool_pages_total", "status.Innodb_buffer_pool_wait_free")
	if len(stats) == 0 {
		return p
	}
	p.evidence = append(p.evidence, stats...)
	p.confidence = recommend.ConfidenceMedium
	dirty, _ := metric(in, "status.Innodb_buffer_pool_pages_dirty")
	total, _ := metric(in, "status.Innodb_buffer_pool_pages_total")
	waitFree, _ := metric(in, "status.Innodb_buffer_pool_wait_free")
	if waitFree > 0 || (total > 0 && dirty/total > 0.5) {
		p.confidence = recommend.ConfidenceHigh
		p.reason += "; flushing is falling behind"
	}
	return p
}

// ioCapacity matches the background flushing rate to the storage.
func ioCapacity(in rules.Input) []recommend.Recommendation {
	want, known := ioTargets[in.HostInfo.Storage]
	current, ok := setting(in, "innodb_io_capacity")
	if !known || !ok {
		return nil
	}
	hdd := in.HostInfo.Storage == hostinfo.StorageHDD
	raise := !hdd && current < want && differs(current, want)
	lower := hdd && current > 2000
	if !raise && !lower {
		return nil
	}
	return build(in, ioProposal(in, "innodb_io_capacity", current, want))
}

// ioCapacityMax allows bursts of twice the IO capacity target. It only raises.
func ioCapacityMax(in rules.Input) []recommend.Recommendation {
	target, known := ioTargets[in.HostInfo.Storage]
	current, ok := setting(in, "innodb_io_capacity_max")
	want := 2 * target
	if !known || !ok || current >= want || !differs(current, want) {
		return nil
	}
	return build(in, ioProposal(in, "innodb_io_capacity_max", current, want))
}
