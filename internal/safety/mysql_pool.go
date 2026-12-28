// SPDX-License-Identifier: FSL-1.1-ALv2

package safety

import (
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/tupora/tp-tuner/internal/knobs"
	"github.com/tupora/tp-tuner/internal/recommend"
)

// The sources are the names under which the MySQL adapter reports where a
// variable got its value, as performance_schema's variables_info names it.
// MySQLPersisted follows a variable's name to name its value in
// persisted_variables, which the next start takes over every other source.
const (
	poolKnob          = "innodb_buffer_pool_size"
	chunkVariable     = "innodb_buffer_pool_chunk_size"
	instancesVariable = "innodb_buffer_pool_instances"

	MySQLSizeSource      = poolKnob + ".source" // DYNAMIC once set online
	MySQLChunkSource     = chunkVariable + ".source"
	MySQLInstancesSource = instancesVariable + ".source"
	MySQLReadIOSource    = "innodb_read_io_threads.source"
	MySQLParallelSource  = "innodb_parallel_read_threads.source"
	MySQLPersisted       = ".persisted"
	MySQLPersistedRead   = "persisted_variables.read"

	poolChunk       = 128 << 20 // innodb_buffer_pool_chunk_size by default
	poolOneInstance = 1 << 30   // below it a server starts with one instance
	poolChunkStep   = 1 << 20   // what a cut chunk size is rounded up to
)

// MySQLPool models how MySQL 8.0 and 8.4 size the buffer pool.
//
// Set online, the size is rounded up to a multiple of the running chunk size
// times the running number of instances. With more than one instance a size
// below 1 GB is refused and the pool stays as it is.
//
// At startup, the size as configured, before any rounding, picks the number of
// instances: one below 1 GB, otherwise the configured number or the default.
// The default is 8 before 8.4. From 8.4 it is half the number of chunks in the
// pool, at most a quarter of the CPUs of the host, which ignores the cpuset
// and quota of a container. A chunk size whose product with that number
// exceeds the size is cut to the size divided by the number. The size is then
// rounded up to a multiple of the two.
//
// A size is given only when what the next start takes can be told from what the
// server reports, and a server started with that keeps the size.
type MySQLPool struct {
	Version string
	Setting func(name string) string // server variables, in bytes where they are sizes
}

func mysqlPool(c Context) MySQLPool {
	return MySQLPool{Version: c.Version, Setting: func(name string) string { return c.Current[name].Value }}
}

func (p MySQLPool) number(name string, fallback int64) int64 {
	if v, err := strconv.ParseInt(p.Setting(name), 10, 64); err == nil && v > 0 {
		return v
	}
	return fallback
}

func (p MySQLPool) size() int64          { return p.number(poolKnob, 0) }
func (p MySQLPool) chunk() int64         { return p.number(chunkVariable, poolChunk) }
func (p MySQLPool) instances() int64     { return p.number(instancesVariable, 1) }
func (p MySQLPool) from84() bool         { return knobs.CompareVersion(p.Version, "8.4") >= 0 }
func (p MySQLPool) loadsPersisted() bool { return p.Setting("persisted_globals_load") != "OFF" }

// persisted is the value the next start takes from mysqld-auto.cnf, applied
// already or not.
func (p MySQLPool) persisted(name string) (int64, bool) {
	v, err := strconv.ParseInt(p.Setting(name+MySQLPersisted), 10, 64)
	return v, err == nil && p.loadsPersisted()
}

// next is what the next start has configured for a variable, zero for nothing:
// the persisted value, or else the running one unless that is the default. It
// cannot be told after RESET PERSIST took away the value the server started
// with.
func (p MySQLPool) next(name string, running int64) (int64, bool) {
	if v, ok := p.persisted(name); ok {
		return v, true
	}
	switch p.Setting(name + ".source") {
	case "COMPILED":
		return 0, true
	case "PERSISTED":
		return 0, false
	}
	return running, true
}

// unreadable reports that the adapter could not read what the next start takes.
func (p MySQLPool) unreadable() bool {
	return p.Setting(MySQLPersistedRead) == "" || p.Setting(MySQLSizeSource) == "" ||
		p.Setting(MySQLChunkSource) == "" || p.Setting(MySQLInstancesSource) == ""
}

// changedOnline reports whether the running size may differ from the one the
// server started with.
func (p MySQLPool) changedOnline() bool { return p.Setting(MySQLSizeSource) == "DYNAMIC" }

func roundUp(v, unit int64) int64 { return (v + unit - 1) / unit * unit }

// setOnline is the pool size after SET GLOBAL innodb_buffer_pool_size.
func (p MySQLPool) setOnline(size int64) int64 {
	if p.instances() > 1 && size < poolOneInstance {
		return p.size()
	}
	return roundUp(size, p.chunk()*p.instances())
}

// atStart is the pool size of a server started with these settings. Zero
// instances means that they were not configured; quarter is a quarter of the
// CPUs the server sees, which only 8.4 then uses.
func (p MySQLPool) atStart(size, chunk, instances, quarter int64) int64 {
	switch {
	case size < poolOneInstance:
		instances = 1
	case instances > 0:
	case !p.from84():
		instances = 8
	default:
		instances = max(min(size/chunk/2, quarter, 64), 1)
	}
	if chunk*instances > size {
		chunk = roundUp(roundUp(size, instances)/instances, poolChunkStep)
	}
	return roundUp(size, chunk*instances)
}

// quarters is the range a quarter of the server's CPUs is in, from what the
// server derives from them: innodb_read_io_threads is half the CPUs, from 4 to
// 64, innodb_parallel_read_threads an eighth, at least 4, and the default
// number of instances at most a quarter. The --cpus of this tool says nothing
// about what the server sees.
func (p MySQLPool) quarters() (low, high int64) {
	low, high = 1, 64
	if r := p.number("innodb_read_io_threads", 0); p.Setting(MySQLReadIOSource) == "COMPILED" && r >= 4 {
		low, high = r/2, r/2
		if r == 4 {
			low, high = 1, 2
		} else if r >= 64 {
			high = 64
		}
	}
	if t := p.number("innodb_parallel_read_threads", 0); p.Setting(MySQLParallelSource) == "COMPILED" {
		switch {
		case t == 4:
			high = min(high, 9)
		case t > 4:
			low, high = max(low, min(2*t, 64)), min(high, 2*t+1)
		}
	}
	if n := p.instances(); p.Setting(MySQLInstancesSource) == "COMPILED" {
		low = max(low, n)
		// Fewer than half the chunks the pool started with, whatever its size
		// before rounding: the quarter set the number.
		rest := p.size() - p.chunk()*n
		if !p.changedOnline() && (n > 1 || rest >= poolOneInstance) && rest/p.chunk()/2 > n {
			high = min(high, n)
		}
	}
	if low > high {
		return 1, 64
	}
	return low, high
}

// instancesAmbiguous reports that the one running instance may stand for a
// configured number: a pool that may have started below 1 GB is given one
// whatever it is. Rounding up to a chunk adds less than one.
func (p MySQLPool) instancesAmbiguous() bool {
	_, persisted := p.persisted(instancesVariable)
	return !persisted && p.Setting(MySQLInstancesSource) != "COMPILED" && p.instances() == 1 &&
		p.size() > 0 && (p.changedOnline() || p.size()-p.chunk() < poolOneInstance)
}

// InstancesUnknown reports whether a pool of want bytes would start with a
// number of instances that cannot be known.
func (p MySQLPool) InstancesUnknown(want float64) bool {
	return want >= poolOneInstance && p.instancesAmbiguous()
}

// chunkUnknown reports whether the configured chunk size may be larger than
// the running one, which startup cuts to fit a smaller pool. A cut leaves
// chunk times instances at the size the server started with. Several instances
// mean a start from 1 GB up, and 8.4 never picks a number that needs a cut.
func (p MySQLPool) chunkUnknown() bool {
	_, persisted := p.persisted(chunkVariable)
	n, unit := p.instances(), p.chunk()*p.instances()
	if persisted || p.Setting(MySQLChunkSource) == "COMPILED" ||
		n > 1 && (unit < poolOneInstance || p.from84() && p.Setting(MySQLInstancesSource) == "COMPILED") {
		return false
	}
	return p.changedOnline() || unit == p.size()
}

// crashesAtStart reports that 0 instances are persisted, with which 8.4.13
// crashes when it starts from 1 GB up.
func (p MySQLPool) crashesAtStart() bool {
	v, ok := p.persisted(instancesVariable)
	return ok && v == 0 && p.from84()
}

// keptAtStart reports whether a restart gives a pool of exactly size bytes,
// for every configuration that fits what the server reports.
func (p MySQLPool) keptAtStart(size int64) bool {
	instances, toldInstances := p.next(instancesVariable, p.instances())
	chunk, toldChunk := p.next(chunkVariable, p.chunk())
	if p.unreadable() || !toldInstances || !toldChunk || p.InstancesUnknown(float64(size)) ||
		size >= poolOneInstance && p.crashesAtStart() {
		return false
	}
	if chunk == 0 {
		chunk = poolChunk
	}
	// Startup takes whole megabytes, at least one.
	first := max(chunk-chunk%poolChunkStep, poolChunkStep)
	last := first
	if chunk == p.chunk() && p.chunkUnknown() {
		// Any size from the running one up. Sizes past the pool act alike.
		last = max(first, size)
	}
	low, high := p.quarters()
	for c := first; c <= last; c += poolChunkStep {
		for q := low; q <= high; q++ {
			if p.atStart(size, c, instances, q) != size {
				return false
			}
		}
	}
	return true
}

// fit searches from want for a size that can be set online and is still the
// size after a restart.
func (p MySQLPool) fit(want float64, step int64) float64 {
	// The running server rounds to a multiple of this.
	unit := p.chunk() * p.instances()
	k := int64(math.Floor(want / float64(unit)))
	if step > 0 {
		k = int64(math.Ceil(want / float64(unit)))
	}
	// A valid size is never more than this many steps away.
	for i := 0; i < 64*64 && k > 0; i, k = i+1, k+step {
		if p.setOnline(k*unit) == k*unit && p.keptAtStart(k*unit) {
			return float64(k * unit)
		}
	}
	return 0
}

// Floor is the largest size in bytes, at most want, that the server keeps as
// it is, and Ceil the smallest, at least want; zero when there is none.
func (p MySQLPool) Floor(want float64) float64 { return p.fit(want, -1) }
func (p MySQLPool) Ceil(want float64) float64  { return p.fit(want, 1) }

// choose is the size to move to from current towards want, or zero. A
// reduction goes to no less than half of current and, rather than below half
// of RAM, to the next size the server keeps above want.
func (p MySQLPool) choose(current, want, ram float64) float64 {
	fitted := p.Floor(want)
	if want > current {
		if fitted > current {
			return fitted
		}
		return 0
	}
	floor := current / 2
	if want >= ram/2 {
		floor = max(floor, ram/2)
	}
	if fitted < floor {
		switch above := p.Ceil(floor); {
		case above > 0 && above < current:
			return above
		// A deeper cut is taken only when every setting is known.
		case fitted < current/2 || p.chunkUnknown() || p.instancesAmbiguous():
			return 0
		}
	}
	return fitted
}

// atStartup says how to give a variable a value for the next start.
func (p MySQLPool) atStartup(assignment string) string {
	if !p.loadsPersisted() {
		return "set " + assignment + " in the server's startup options (persisted_globals_load is OFF) and restart"
	}
	return "SET PERSIST_ONLY " + assignment + " and restart"
}

// held says why a change that reaches largest bytes may have no size, as far
// as the settings tell, and what to do about it.
func (p MySQLPool) held(largest float64) string {
	if p.unreadable() {
		return "what the next start takes could not be read (performance_schema.variables_info and " +
			"persisted_variables): make both readable to the tp-tuner user and run again"
	}
	var unknown []string
	for _, name := range []string{chunkVariable, instancesVariable} {
		if _, told := p.next(name, 0); !told {
			return name + " was removed from the persisted settings (RESET PERSIST), so its value at the next " +
				"start is unknown: restart first and run again"
		}
	}
	if largest >= poolOneInstance && p.crashesAtStart() {
		return instancesVariable + " = 0 is persisted, with which MySQL 8.4.13 crashes at startup from 1 GB: " +
			p.atStartup(instancesVariable+" to a number")
	}
	if p.chunkUnknown() {
		unknown = append(unknown, chunkVariable)
	}
	instances, _ := p.next(instancesVariable, p.instances())
	low, high := p.quarters()
	if p.InstancesUnknown(largest) || largest >= poolOneInstance && p.from84() && instances == 0 && low < high {
		unknown = append(unknown, instancesVariable)
	}
	if len(unknown) > 0 {
		settings := strings.Join(unknown, " and ")
		return "the next start's " + settings + " cannot be told from what the server reports: " +
			p.atStartup(settings+" to the value you mean") + ", then run again"
	}
	finer := "a smaller " + chunkVariable
	if p.instances() > 1 {
		finer = "fewer " + instancesVariable + " or " + finer
	}
	return finer + " gives finer steps: " + p.atStartup("one") + ", then run again"
}

// guardMySQLPoolSize moves a buffer pool recommendation to a size the server
// keeps, or takes it out and says why.
func guardMySQLPoolSize(recs []recommend.Recommendation, c Context) ([]recommend.Recommendation, []string) {
	i := slices.IndexFunc(recs, func(r recommend.Recommendation) bool { return r.Knob == poolKnob })
	if i < 0 {
		return recs, nil
	}
	current, okCurrent := amount(recs[i].Current, recs[i].Unit)
	want, okWant := amount(recs[i].Recommended, recs[i].Unit)
	unit, okUnit := recommend.UnitBytes(recs[i].Unit)
	if !okCurrent || !okWant || !okUnit {
		return recs, nil
	}
	pool := mysqlPool(c)
	fitted := pool.choose(current, want, float64(c.Host.RAMBytes))
	if fitted <= 0 {
		warning := fmt.Sprintf("%s: change to %s dropped, no size within this run's limits is certain to be kept "+
			"both when set online and after a restart; %s", poolKnob, recs[i].Recommended, pool.held(max(current, want)))
		return slices.Delete(recs, i, i+1), []string{warning}
	}
	if fitted != want {
		recs[i].Recommended = recommend.FormatNumber(fitted / float64(unit))
	}
	if fitted < poolOneInstance && pool.InstancesUnknown(want) {
		recs[i].Notes = append(recs[i].Notes, "kept below 1 GB: a pool that starts from 1 GB up takes the "+
			"configured "+instancesVariable+", which cannot be read back while one instance is running")
	}
	switch {
	case fitted > want:
		recs[i].Notes = append(recs[i].Notes, fmt.Sprintf(
			"the next size the server keeps, both set online and after a restart, above %d MB", int64(want)>>20))
	case fitted < want:
		recs[i].Notes = append(recs[i].Notes, "rounded to a size the server keeps, both set online and after a restart")
	}
	return recs, nil
}
