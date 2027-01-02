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

// keyBuffer is the MyISAM index cache, one for the whole server.
const keyBuffer = "key_buffer_size"

// mysqlScaled are the MySQL budget knobs whose increases are scaled back, in
// that order.
var mysqlScaled = []string{"innodb_buffer_pool_size", "max_connections"}

// guardMemoryMySQL scales back increases until the MySQL memory budget fits:
// innodb_buffer_pool_size + max_connections * the session buffers + the memory
// for temporary tables + key_buffer_size, which the server allocates once for
// MyISAM indexes and which is never changed here. A buffer pool raise that no
// size is given for is explained with the room the other settings leave it.
func guardMemoryMySQL(recs []recommend.Recommendation, c Context) (_ []recommend.Recommendation, warnings []string) {
	// The TempTable engine, the default, shares one cap. With the MEMORY
	// engine every connection has its own.
	memoryEngine := strings.EqualFold(c.Current["internal_tmp_mem_storage_engine"].Value, "MEMORY")
	tempKnobs := []string{"temptable_max_ram"}
	// What the warnings add to the session buffers.
	inMemory := ""
	if memoryEngine {
		tempKnobs = []string{"tmp_table_size", "max_heap_table_size"}
		inMemory = " and in-memory temporary tables"
	}
	ratio := c.RAMRatio
	if ratio <= 0 {
		ratio = DefaultRAMRatio
	}
	// The 2x cap can leave a buffer pool size the server would round up.
	recs, held := guardMySQLPoolSize(recs, c)
	// Unbounded until the budget is checked. A restart names no size past room;
	// later runs have more where a temporary table raise gives way to the pool.
	room, later := math.Inf(1), math.Inf(1)
	// What else uses the budget, told once it is worked out.
	others := ""
	poolDropped := func() string {
		return fmt.Sprintf("%s: increase dropped to keep memory within %g of RAM", poolKnob, ratio) + others
	}
	if held != nil {
		defer func() {
			warning := held(room, later)
			if warning == "" {
				warning = poolDropped()
			}
			warnings = slices.Insert(warnings, 0, warning)
		}()
	}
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
	// A temporary table setting or the key buffer that cannot be read counts as
	// zero, so that the rest of the budget is still checked.
	for _, name := range append([]string{keyBuffer}, tempKnobs...) {
		current[name], _ = amount(c.Current[name].Value, c.Current[name].Unit)
	}
	// A pool that shows more than it holds may be that large after the next
	// resize or start, so the larger size counts, unless it is being lowered.
	shown, _ := amount(c.Current[MySQLPoolShown].Value, "B")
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
	pool := func() float64 {
		if size := proposed[poolKnob]; size < current[poolKnob] {
			return size
		}
		return max(proposed[poolKnob], shown)
	}
	total := func() float64 {
		sum := pool() + proposed["max_connections"]*perConnection() + proposed[keyBuffer]
		if !memoryEngine {
			// A cap on all TempTable tables together.
			sum += proposed["temptable_max_ram"]
		}
		return sum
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
	room = budget - (total() - pool())
	later = room
	if memoryEngine {
		later += proposed["max_connections"] * max(smaller(proposed)-smaller(current), 0)
	}
	cutAt := -1 // where the warning about the pool goes
	for _, name := range mysqlScaled {
		excess := total() - budget
		if excess <= 0 {
			break
		}
		if name == poolKnob {
			// A raise replaces the size shown, so that one does not limit it.
			if excess = proposed[name] - room; excess <= 0 {
				continue
			}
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
		if name == poolKnob {
			fitted = mysqlPool(c).Floor(fitted)
		}
		if fitted <= current[name] {
			proposed[name] = current[name]
			if name == poolKnob {
				// Worded below, once max_connections has given way too.
				cutAt = len(warnings)
			} else {
				warnings = append(warnings, fmt.Sprintf("%s: increase dropped to keep memory within %g of RAM", name, ratio))
			}
			recs = slices.Delete(recs, i, i+1)
			continue
		}
		proposed[name] = fitted
		recs[i].Recommended = recommend.FormatNumber(fitted / unit)
		// A lower size may no longer be one the server can lose chunks from.
		if name == poolKnob && fitted <= mysqlPool(c).bound() {
			recs[i].Notes = slices.DeleteFunc(recs[i].Notes, func(n string) bool { return n == lossNote })
		}
		recs[i].Notes = append(recs[i].Notes, fmt.Sprintf("reduced to keep memory within %g of RAM", ratio))
	}
	sessions := fmt.Sprintf("max_connections times the session buffers%s takes %.0f MB",
		inMemory, proposed["max_connections"]*perConnection()/(1<<20))
	parts := []string{sessions}
	// Zero when it could not be read.
	if all := proposed["temptable_max_ram"]; all > 0 {
		parts = append(parts, fmt.Sprintf("temptable_max_ram %.0f MB", all/(1<<20)))
	}
	// A key buffer that would print as 0 MB is counted but not named.
	nameKeyBuffer := math.RoundToEven(proposed[keyBuffer]/(1<<20)) > 0
	if size := proposed[keyBuffer]; nameKeyBuffer {
		parts = append(parts, fmt.Sprintf("%s %.0f MB", keyBuffer, size/(1<<20)))
	}
	others = "; " + parts[0]
	if last := len(parts) - 1; last > 0 {
		others = "; " + strings.Join(parts[:last], ", ") + " and " + parts[last]
	}
	if cutAt >= 0 {
		warnings = slices.Insert(warnings, cutAt, poolDropped())
	}
	if total() > budget {
		// What to review, ahead of the temporary table memory.
		review := "max_connections and innodb_buffer_pool_size, and"
		if size := proposed[keyBuffer]; nameKeyBuffer {
			review = fmt.Sprintf("max_connections, innodb_buffer_pool_size, %s (%.0f MB) and", keyBuffer, size/(1<<20))
		}
		counting := ""
		if pool() > proposed[poolKnob] {
			counting = fmt.Sprintf(", counting the %.0f MB that %s shows but the pool does not hold", shown/(1<<20), poolKnob)
		}
		warnings = append(warnings, fmt.Sprintf(
			"memory settings add up to %.0f MB, above the %.0f MB budget (%g of RAM)%s; "+
				"review %s the temporary table memory (%s)",
			total()/(1<<20), budget/(1<<20), ratio, counting, review, strings.Join(tempKnobs, ", ")))
	}
	return recs, warnings
}
