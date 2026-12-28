// SPDX-License-Identifier: FSL-1.1-ALv2

package safety

import (
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"

	"github.com/tupora/tp-tuner/internal/recommend"
)

// mysqlSessionBuffers are allocated by each MySQL connection.
var mysqlSessionBuffers = []string{
	"sort_buffer_size", "join_buffer_size", "read_buffer_size", "read_rnd_buffer_size", "thread_stack",
}

// mysqlScaled are the MySQL budget knobs whose increases are scaled back, in
// that order.
var mysqlScaled = []string{"innodb_buffer_pool_size", "max_connections"}

// mysqlPoolBudget is the largest buffer pool the memory budget allows beside
// the current connections and temporary tables, in bytes. There is none when
// guardMemoryMySQL cannot check the budget.
func mysqlPoolBudget(c Context) float64 {
	if c.Host.RAMBytes <= 0 {
		return math.Inf(1)
	}
	for _, name := range slices.Concat(mysqlScaled, mysqlSessionBuffers) {
		if _, ok := amount(c.Current[name].Value, c.Current[name].Unit); !ok {
			return math.Inf(1)
		}
	}
	value := func(name string) float64 {
		v, _ := amount(c.Current[name].Value, c.Current[name].Unit)
		return v
	}
	var perConnection, temporary float64
	for _, name := range mysqlSessionBuffers {
		perConnection += value(name)
	}
	if strings.EqualFold(c.Current["internal_tmp_mem_storage_engine"].Value, "MEMORY") {
		perConnection += min(value("tmp_table_size"), value("max_heap_table_size"))
	} else {
		temporary = value("temptable_max_ram")
	}
	ratio := c.RAMRatio
	if ratio <= 0 {
		ratio = DefaultRAMRatio
	}
	return ratio*float64(c.Host.RAMBytes) - value("max_connections")*perConnection - temporary
}

// guardMemoryMySQL scales back increases until the MySQL memory budget fits:
// innodb_buffer_pool_size + max_connections * the session buffers + the memory
// for temporary tables.
func guardMemoryMySQL(recs []recommend.Recommendation, c Context) ([]recommend.Recommendation, []string) {
	// The TempTable engine, the default, shares one cap. With the MEMORY
	// engine every connection has its own.
	memoryEngine := strings.EqualFold(c.Current["internal_tmp_mem_storage_engine"].Value, "MEMORY")
	tempKnobs := []string{"temptable_max_ram"}
	if memoryEngine {
		tempKnobs = []string{"tmp_table_size", "max_heap_table_size"}
	}
	// The 2x cap can leave a buffer pool size the server would round up.
	recs, warnings := guardMySQLPoolSize(recs, c)
	required := slices.Concat(mysqlScaled, mysqlSessionBuffers)
	budgetKnobs := slices.Concat(required, tempKnobs)
	touched := slices.ContainsFunc(recs, func(r recommend.Recommendation) bool { return slices.Contains(budgetKnobs, r.Knob) })
	if c.Host.RAMBytes <= 0 {
		if touched {
			return recs, append(warnings, "memory budget not checked: host RAM is unknown")
		}
		return recs, warnings
	}

	current := map[string]float64{}
	for _, name := range required {
		v, ok := amount(c.Current[name].Value, c.Current[name].Unit)
		if !ok {
			return recs, append(warnings, fmt.Sprintf("memory budget not checked: current value of %s is unknown", name))
		}
		current[name] = v
	}
	// A temporary table setting that cannot be read counts as zero, so that the
	// rest of the budget is still checked.
	for _, name := range tempKnobs {
		current[name], _ = amount(c.Current[name].Value, c.Current[name].Unit)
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
		if memoryEngine {
			// Each connection can hold an in-memory table of the smaller size.
			sum += min(proposed["tmp_table_size"], proposed["max_heap_table_size"])
		}
		return sum
	}
	total := func() float64 {
		sum := proposed["innodb_buffer_pool_size"] + proposed["max_connections"]*perConnection()
		if !memoryEngine {
			// A cap on all TempTable tables together.
			sum += proposed["temptable_max_ram"]
		}
		return sum
	}

	ratio := c.RAMRatio
	if ratio <= 0 {
		ratio = DefaultRAMRatio
	}
	budget := ratio * float64(c.Host.RAMBytes)
	// Temporary table limits give way first, as work_mem does for PostgreSQL.
	// Only the smaller of the two counts, so both are cut to the same value.
	smaller := func(m map[string]float64) float64 { return min(m["tmp_table_size"], m["max_heap_table_size"]) }
	if memoryEngine && total() > budget && smaller(proposed) > smaller(current) && proposed["max_connections"] > 0 {
		limit := smaller(proposed) - (total()-budget)/proposed["max_connections"]
		for _, name := range tempKnobs {
			i := slices.IndexFunc(recs, func(r recommend.Recommendation) bool { return r.Knob == name })
			if i < 0 || proposed[name] <= current[name] {
				continue
			}
			unit := float64(1)
			if b, ok := recommend.UnitBytes(recs[i].Unit); ok {
				unit = float64(b)
			}
			fitted := math.Floor(limit/unit) * unit
			switch {
			case fitted <= current[name]:
				proposed[name] = current[name]
				warnings = append(warnings, fmt.Sprintf("%s: increase dropped to keep memory within %g of RAM", name, ratio))
				recs = slices.Delete(recs, i, i+1)
			case fitted < proposed[name]:
				proposed[name] = fitted
				recs[i].Recommended = recommend.FormatNumber(fitted / unit)
				recs[i].Notes = append(recs[i].Notes, fmt.Sprintf("reduced to keep memory within %g of RAM", ratio))
			}
		}
	}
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
		var hint string
		if name == poolKnob {
			pool := mysqlPool(c)
			fits := reach(current[name], proposed[name], proposed[name]-excess, float64(c.Host.RAMBytes))
			if size := pool.afterRestart(fits); size > 0 {
				hint = "; " + pool.restartHint(size)
			}
			fitted = pool.Floor(fitted)
		}
		if fitted <= current[name] {
			proposed[name] = current[name]
			warnings = append(warnings,
				fmt.Sprintf("%s: increase dropped to keep memory within %g of RAM%s", name, ratio, hint))
			recs = slices.Delete(recs, i, i+1)
			continue
		}
		proposed[name] = fitted
		recs[i].Recommended = recommend.FormatNumber(fitted / unit)
		recs[i].Notes = append(recs[i].Notes, fmt.Sprintf("reduced to keep memory within %g of RAM", ratio))
	}
	if total() > budget {
		warnings = append(warnings, fmt.Sprintf(
			"memory settings add up to %.0f MB, above the %.0f MB budget (%g of RAM); "+
				"review max_connections and innodb_buffer_pool_size, and the temporary table memory (%s)",
			total()/(1<<20), budget/(1<<20), ratio, strings.Join(tempKnobs, ", ")))
	}
	return recs, warnings
}
