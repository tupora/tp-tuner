// SPDX-License-Identifier: FSL-1.1-ALv2

package safety

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/tupora/tp-tuner/internal/knobs"
	"github.com/tupora/tp-tuner/internal/recommend"
)

// DefaultRAMRatio is the share of RAM the memory knobs may add up to.
const DefaultRAMRatio = 0.75

// Before PostgreSQL 17 an autovacuum worker uses at most 1 GB to remember dead
// tuples, whatever the setting says.
const workerMemCap = 1 << 30

// budgetKnobs are the terms of the memory budget, in the order their
// increases are scaled back:
// shared_buffers + max_connections*work_mem +
// autovacuum_max_workers*maintenance_work_mem.
// When autovacuum_work_mem is set, the workers use it instead of
// maintenance_work_mem. Either counts up to workerMemCap before version 17.
var budgetKnobs = []string{"work_mem", "maintenance_work_mem", "shared_buffers", "autovacuum_max_workers", "max_connections"}

// guardMemory scales back increases until the memory budget fits.
func guardMemory(recs []recommend.Recommendation, c Context) ([]recommend.Recommendation, []string) {
	if c.Catalog != nil && c.Catalog.Engine == "mysql" {
		return guardMemoryMySQL(recs, c)
	}
	touched := slices.ContainsFunc(recs, func(r recommend.Recommendation) bool { return slices.Contains(budgetKnobs, r.Knob) })
	if c.Host.RAMBytes <= 0 {
		if touched {
			return recs, []string{"memory budget not checked: host RAM is unknown"}
		}
		return recs, nil
	}

	current := map[string]float64{}
	for _, name := range budgetKnobs {
		v, ok := amount(c.Current[name].Value, c.Current[name].Unit)
		if !ok {
			return recs, []string{fmt.Sprintf("memory budget not checked: current value of %s is unknown", name)}
		}
		current[name] = v
	}
	proposed := map[string]float64{}
	for name, v := range current {
		proposed[name] = v
	}
	for _, r := range recs {
		if v, ok := amount(r.Recommended, r.Unit); ok && slices.Contains(budgetKnobs, r.Knob) {
			proposed[r.Knob] = v
		}
	}
	// -1, the default, leaves autovacuum on maintenance_work_mem.
	autovacuumMem, ownAutovacuumMem := amount(c.Current["autovacuum_work_mem"].Value, c.Current["autovacuum_work_mem"].Unit)
	ownAutovacuumMem = ownAutovacuumMem && autovacuumMem >= 0
	// An unknown version is not capped, which is the safe side.
	major := knobs.Major(c.Version)
	perWorker := math.Inf(1)
	if major > 0 && major < 17 {
		perWorker = workerMemCap
	}
	workerKnob := "maintenance_work_mem"
	if ownAutovacuumMem {
		workerKnob = "autovacuum_work_mem"
	}
	workerMem := func() float64 {
		if ownAutovacuumMem {
			return min(autovacuumMem, perWorker)
		}
		return min(proposed["maintenance_work_mem"], perWorker)
	}
	total := func() float64 {
		return proposed["shared_buffers"] +
			proposed["max_connections"]*proposed["work_mem"] +
			proposed["autovacuum_max_workers"]*workerMem()
	}
	// How many times one unit of a knob counts towards the total.
	weight := func(name string) float64 {
		switch name {
		case "work_mem":
			return proposed["max_connections"]
		case "maintenance_work_mem":
			// Above the cap a larger value costs the workers nothing.
			if ownAutovacuumMem || current[name] >= perWorker {
				return 0
			}
			return proposed["autovacuum_max_workers"]
		case "autovacuum_max_workers":
			return workerMem()
		case "max_connections":
			return proposed["work_mem"]
		}
		return 1
	}

	ratio := c.RAMRatio
	if ratio <= 0 {
		ratio = DefaultRAMRatio
	}
	budget := ratio * float64(c.Host.RAMBytes)
	var warnings []string
	for _, name := range budgetKnobs {
		excess := total() - budget
		if excess <= 0 {
			break
		}
		i := slices.IndexFunc(recs, func(r recommend.Recommendation) bool { return r.Knob == name })
		if i < 0 || proposed[name] <= current[name] || weight(name) <= 0 {
			continue
		}
		unit := float64(1)
		if b, ok := recommend.UnitBytes(recs[i].Unit); ok {
			unit = float64(b)
		}
		counted := proposed[name]
		if name == "maintenance_work_mem" {
			counted = workerMem()
		}
		fitted := math.Floor((counted-excess/weight(name))/unit) * unit
		if fitted <= current[name] {
			proposed[name] = current[name]
			warnings = append(warnings, fmt.Sprintf("%s: increase dropped to keep memory within %g of RAM", name, ratio))
			recs = slices.Delete(recs, i, i+1)
			continue
		}
		proposed[name] = fitted
		recs[i].Recommended = recommend.FormatNumber(fitted / unit)
		recs[i].Notes = append(recs[i].Notes, fmt.Sprintf("reduced to keep memory within %g of RAM", ratio))
	}
	if total() > budget {
		terms := []budgetTerm{
			{"shared_buffers", proposed["shared_buffers"]},
			{"max_connections and work_mem", proposed["max_connections"] * proposed["work_mem"]},
			{"autovacuum_max_workers and " + workerKnob, proposed["autovacuum_max_workers"] * workerMem()},
		}
		warnings = append(warnings, fmt.Sprintf(
			"memory settings add up to %.0f MB, above the %.0f MB budget (%g of RAM); review %s",
			total()/(1<<20), budget/(1<<20), ratio, behindExcess(terms, budget, total()-budget)))
	}
	return recs, warnings
}

// budgetTerm is one summand of the memory budget, in bytes.
type budgetTerm struct {
	settings string
	bytes    float64
}

// behindExcess names the terms worth reviewing, largest first: each one that
// takes at least a quarter of the budget or is as large as the excess. With
// three terms over budget, the largest always does.
func behindExcess(terms []budgetTerm, budget, excess float64) string {
	slices.SortStableFunc(terms, func(a, b budgetTerm) int { return cmp.Compare(b.bytes, a.bytes) })
	var names []string
	for _, t := range terms {
		if t.bytes >= min(budget/4, excess) {
			names = append(names, fmt.Sprintf("%s (%.0f MB)", t.settings, t.bytes/(1<<20)))
		}
	}
	return strings.Join(names, ", ")
}

// amount converts a setting to bytes, or to a plain count when it has no unit.
func amount(value, unit string) (float64, bool) {
	v, err := strconv.ParseFloat(value, 64)
	if err != nil {
		return 0, false
	}
	if b, ok := recommend.UnitBytes(unit); ok {
		v *= float64(b)
	}
	return v, true
}
