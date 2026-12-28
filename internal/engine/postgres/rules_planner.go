// SPDX-License-Identifier: FSL-1.1-ALv2

package postgres

import (
	"github.com/tupora/tp-tuner/internal/hostinfo"
	"github.com/tupora/tp-tuner/internal/recommend"
	"github.com/tupora/tp-tuner/internal/rules"
)

func init() { register(plannerRules) }

var plannerRules = []rule{
	{"postgres.planner.random_page_cost", randomPageCost},
	{"postgres.planner.effective_io_concurrency", effectiveIOConcurrency},
}

func storageFact(in rules.Input) []recommend.Evidence {
	return []recommend.Evidence{hostFact("host.storage", in.HostInfo.Storage)}
}

func randomPageCost(in rules.Input) []recommend.Recommendation {
	current, ok := setting(in, "random_page_cost")
	if !ok {
		return nil
	}
	var want float64
	switch in.HostInfo.Storage {
	case hostinfo.StorageSSD, hostinfo.StorageNVMe:
		if current <= 1.5 {
			return nil
		}
		want = 1.1
	case hostinfo.StorageHDD:
		if current >= 3 {
			return nil
		}
		want = 4
	default:
		return nil
	}
	return build(in, proposal{
		knob: "random_page_cost", current: current, want: want,
		reason:     "random_page_cost should match the cost of random reads on " + in.HostInfo.Storage + " storage",
		confidence: recommend.ConfidenceMedium,
		evidence:   storageFact(in),
	})
}

func effectiveIOConcurrency(in rules.Input) []recommend.Recommendation {
	current, ok := setting(in, "effective_io_concurrency")
	// A maximum of zero means the platform cannot prefetch.
	if !ok || in.Config.Settings["effective_io_concurrency"].Max == "0" {
		return nil
	}
	want, known := map[string]float64{
		hostinfo.StorageSSD:  200,
		hostinfo.StorageNVMe: 256,
		hostinfo.StorageHDD:  2,
	}[in.HostInfo.Storage]
	if !known || !differs(current, want) {
		return nil
	}
	return build(in, proposal{
		knob: "effective_io_concurrency", current: current, want: want,
		reason:     "effective_io_concurrency should match the parallel reads " + in.HostInfo.Storage + " storage can serve",
		confidence: recommend.ConfidenceMedium,
		evidence:   storageFact(in),
	})
}
