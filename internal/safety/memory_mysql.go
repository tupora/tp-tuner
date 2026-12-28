// SPDX-License-Identifier: FSL-1.1-ALv2

package safety

import (
	"fmt"
	"maps"
	"math"
	"slices"

	"github.com/tupora/tp-tuner/internal/recommend"
)

// mysqlSessionBuffers are allocated by each MySQL connection.
var mysqlSessionBuffers = []string{
	"sort_buffer_size", "join_buffer_size", "read_buffer_size", "read_rnd_buffer_size", "thread_stack",
}

// mysqlScaled are the MySQL budget knobs whose increases are scaled back, in
// that order.
var mysqlScaled = []string{"innodb_buffer_pool_size", "max_connections"}

// guardMemoryMySQL scales back increases until the MySQL memory budget fits:
// innodb_buffer_pool_size + max_connections * the session buffers.
func guardMemoryMySQL(recs []recommend.Recommendation, c Context) ([]recommend.Recommendation, []string) {
	budgetKnobs := slices.Concat(mysqlScaled, mysqlSessionBuffers)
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
	proposed := maps.Clone(current)
	for _, r := range recs {
		if v, ok := amount(r.Recommended, r.Unit); ok && slices.Contains(budgetKnobs, r.Knob) {
			proposed[r.Knob] = v
		}
	}
	perConnection := func() float64 {
		var sum float64
		for _, name := range mysqlSessionBuffers {
			sum += proposed[name]
		}
		return sum
	}
	total := func() float64 {
		return proposed["innodb_buffer_pool_size"] + proposed["max_connections"]*perConnection()
	}

	ratio := c.RAMRatio
	if ratio <= 0 {
		ratio = DefaultRAMRatio
	}
	budget := ratio * float64(c.Host.RAMBytes)
	var warnings []string
	for _, name := range mysqlScaled {
		excess := total() - budget
		if excess <= 0 {
			break
		}
		// How many times one unit of the knob counts towards the total.
		weight := 1.0
		if name == "max_connections" {
			weight = perConnection()
		}
		i := slices.IndexFunc(recs, func(r recommend.Recommendation) bool { return r.Knob == name })
		if i < 0 || proposed[name] <= current[name] || weight <= 0 {
			continue
		}
		unit := float64(1)
		if b, ok := recommend.UnitBytes(recs[i].Unit); ok {
			unit = float64(b)
		}
		fitted := math.Floor((proposed[name]-excess/weight)/unit) * unit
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
		warnings = append(warnings, fmt.Sprintf(
			"memory settings add up to %.0f MB, above the %.0f MB budget (%g of RAM); review max_connections and innodb_buffer_pool_size",
			total()/(1<<20), budget/(1<<20), ratio))
	}
	return recs, warnings
}
