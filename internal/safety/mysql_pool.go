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

// MySQLInstancesSource is the name under which the MySQL adapter reports where
// innodb_buffer_pool_instances got its value, as performance_schema's
// variables_info names it. It is missing when that could not be read.
const MySQLInstancesSource = "innodb_buffer_pool_instances.source"

// MySQLChunkSource is the same for innodb_buffer_pool_chunk_size.
const MySQLChunkSource = "innodb_buffer_pool_chunk_size.source"

// MySQLReadIOSource and MySQLParallelSource are the same for the two thread
// counts whose defaults 8.4 derives from the CPUs it sees.
const (
	MySQLReadIOSource   = "innodb_read_io_threads.source"
	MySQLParallelSource = "innodb_parallel_read_threads.source"
)

// MySQLPersisted follows a variable's name to name its value in
// performance_schema.persisted_variables, which the next start applies.
const MySQLPersisted = ".persisted"

// MySQLSizeSource is the same for innodb_buffer_pool_size. DYNAMIC means it
// was set while the server was running.
const MySQLSizeSource = poolKnob + ".source"

const (
	poolKnob  = "innodb_buffer_pool_size"
	poolChunk = 128 << 20 // innodb_buffer_pool_chunk_size by default
	// Below this size the server starts with one instance, whatever was
	// configured, and refuses to shrink to it online with more than one.
	poolOneInstance = 1 << 30
	// poolChunkStep is what a chunk size cut at startup is rounded up to.
	poolChunkStep = 1 << 20
)

// MySQLPool is a model of how a MySQL server sizes its buffer pool, as seen on
// 8.0 and 8.4.
//
// Set online, the size is rounded up to a multiple of the running chunk size
// times the running number of instances. With more than one instance a size
// below 1 GB is refused and the pool stays as it is.
//
// At startup, the size as configured, before any rounding, picks the number of
// instances: one below 1 GB, otherwise the configured number or the default.
// The default is 8 before 8.4. From 8.4 it is half the number of chunks in the
// pool, at most a quarter of the CPUs of the host, which ignores the cpuset
// and quota of a container.
// A chunk size whose product with that number exceeds the size is cut to the
// size divided by the number. The size is then rounded up to a multiple of the
// two.
type MySQLPool struct {
	Version string
	CPUs    int                      // of the database host; zero when unknown
	Setting func(name string) string // server variables, in bytes where they are sizes
}

func (p MySQLPool) number(name string, fallback int64) int64 {
	if v, err := strconv.ParseInt(p.Setting(name), 10, 64); err == nil && v > 0 {
		return v
	}
	return fallback
}

// A source that could not be read may be either.
func (p MySQLPool) maybeConfigured(source string) bool { return p.Setting(source) != "COMPILED" }

func (p MySQLPool) maybeDefault(source string) bool {
	v := p.Setting(source)
	return v == "" || v == "COMPILED"
}

// changedOnline reports whether the running size may differ from the one the
// server started with.
func (p MySQLPool) changedOnline() bool {
	v := p.Setting(MySQLSizeSource)
	return v == "" || v == "DYNAMIC"
}

func (p MySQLPool) size() int64      { return p.number(poolKnob, 0) }
func (p MySQLPool) chunk() int64     { return p.number("innodb_buffer_pool_chunk_size", poolChunk) }
func (p MySQLPool) instances() int64 { return p.number("innodb_buffer_pool_instances", 1) }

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
	case knobs.CompareVersion(p.Version, "8.4") < 0:
		instances = 8
	default:
		instances = max(min(size/chunk/2, quarter, 64), 1)
	}
	if chunk*instances > size {
		chunk = roundUp(roundUp(size, instances)/instances, poolChunkStep)
	}
	return roundUp(size, chunk*instances)
}

// quarters lists what a quarter of the server's CPUs can be. The default of
// innodb_read_io_threads is half the CPUs, from 4 to 64, and that of
// innodb_parallel_read_threads an eighth, at least 4. Without such evidence
// the count the tool was given and the running number of instances are taken,
// and guessed reports it.
func (p MySQLPool) quarters() (quarters []int64, guessed bool) {
	// A default number of instances above one is at most the quarter.
	var least int64
	if p.Setting(MySQLInstancesSource) == "COMPILED" && p.instances() > 1 {
		least = p.instances()
	}
	if readers := p.number("innodb_read_io_threads", 0); p.Setting(MySQLReadIOSource) == "COMPILED" && readers >= 4 {
		low, high := readers/2, readers/2
		switch {
		case readers == 4:
			low, high = 1, 2
		case readers >= 64:
			low, high = 32, 64
		}
		if n := p.number("innodb_parallel_read_threads", 0); p.Setting(MySQLParallelSource) == "COMPILED" && n > 4 {
			low, high = max(low, min(2*n, 64)), min(high, 2*n+1)
		}
		for q := max(low, least); q <= high; q++ {
			quarters = append(quarters, q)
		}
		if len(quarters) > 0 {
			return quarters, false
		}
	}
	quarters = []int64{max(p.instances(), least)}
	if p.CPUs > 0 {
		quarters = append(quarters, max(int64(p.CPUs/4), least, 1))
	}
	return quarters, true
}

// startedSmall reports whether the server may have started below 1 GB, and so
// with one instance whatever was configured.
func (p MySQLPool) startedSmall() bool {
	size := p.size()
	// Rounding up to a chunk adds less than one.
	return size > 0 && (p.changedOnline() || size-p.chunk() < poolOneInstance)
}

// instancesAmbiguous reports that the one running instance may stand for a
// configured number: a small pool is given one whatever it is.
func (p MySQLPool) instancesAmbiguous() bool {
	return p.maybeConfigured(MySQLInstancesSource) && p.instances() == 1 && p.startedSmall()
}

// InstancesUnknown reports whether a pool of want bytes would start with a
// number of instances that cannot be known.
func (p MySQLPool) InstancesUnknown(want float64) bool {
	return want >= poolOneInstance && p.instancesAmbiguous()
}

// chunkUnknown reports whether the configured chunk size may be larger than
// the running one, which startup cuts to fit a smaller pool. It cannot be read
// back. A startup size above chunk times instances rules that out.
func (p MySQLPool) chunkUnknown() bool {
	return p.maybeConfigured(MySQLChunkSource) &&
		(p.changedOnline() || p.chunk()*p.instances() == p.size())
}

// keptAtStart reports whether a restart gives a pool of exactly size bytes,
// for every configuration that fits what the server reports.
func (p MySQLPool) keptAtStart(size int64) bool {
	if p.InstancesUnknown(float64(size)) {
		return false
	}
	var instances []int64
	if p.maybeDefault(MySQLInstancesSource) {
		instances = append(instances, 0)
	}
	if p.maybeConfigured(MySQLInstancesSource) {
		instances = append(instances, p.instances())
	}
	var chunks [][2]int64 // first and last of a range
	if p.maybeDefault(MySQLChunkSource) {
		chunks = append(chunks, [2]int64{poolChunk, poolChunk})
	}
	if p.maybeConfigured(MySQLChunkSource) {
		last := p.chunk()
		if p.chunkUnknown() {
			// Any size from the running one up. Sizes past the pool act alike.
			last = max(last, size)
		}
		chunks = append(chunks, [2]int64{p.chunk(), last})
	}
	quarters, _ := p.quarters()
	for _, n := range instances {
		for _, r := range chunks {
			for chunk := r[0]; chunk <= r[1]; chunk += poolChunkStep {
				for _, q := range quarters {
					if p.atStart(size, chunk, n, q) != size {
						return false
					}
				}
			}
		}
	}
	return true
}

// kept reports whether size can be set online and is still the size after a
// restart.
func (p MySQLPool) kept(size int64) bool {
	return p.setOnline(size) == size && p.keptAtStart(size)
}

// fit searches from want for a size the server keeps.
func (p MySQLPool) fit(want float64, step int64) float64 {
	// The running server rounds to a multiple of this.
	unit := p.chunk() * p.instances()
	k := int64(math.Floor(want / float64(unit)))
	if step > 0 {
		k = int64(math.Ceil(want / float64(unit)))
	}
	// A valid size is never more than this many steps away.
	for range 64 * 64 {
		if k <= 0 {
			break
		}
		if p.kept(k * unit) {
			return float64(k * unit)
		}
		k += step
	}
	return 0
}

// Floor is the largest size in bytes, at most want, that the server keeps as
// it is, or zero when there is none.
func (p MySQLPool) Floor(want float64) float64 { return p.fit(want, -1) }

// Ceil is the smallest size in bytes, at least want, that the server keeps as
// it is, or zero when there is none.
func (p MySQLPool) Ceil(want float64) float64 { return p.fit(want, 1) }

// poolRange is the sizes one run may move to, and the one it aims at.
type poolRange struct{ low, high, want int64 }

// reach is the range for a change from current towards want: a raise up to
// want and the memory budget, a reduction to no less than half of current, and
// not below half of RAM unless the aim is.
func reach(current, want, budget, ram float64) poolRange {
	if want > current {
		return poolRange{low: int64(current) + poolChunkStep, high: int64(min(want, budget)), want: int64(want)}
	}
	low := current / 2
	if want >= ram/2 {
		low = max(low, ram/2)
	}
	return poolRange{low: int64(low), high: int64(current) - poolChunkStep, want: int64(want)}
}

// afterRestart is a size in the range that a restart keeps and the running
// server does not, the nearest below the aim first, or zero.
func (p MySQLPool) afterRestart(r poolRange) int64 {
	fits := func(size int64) bool { return p.setOnline(size) != size && p.keptAtStart(size) }
	low := roundUp(r.low, poolChunkStep)
	for size := min(r.want, r.high) / poolChunkStep * poolChunkStep; size >= low; size -= poolChunkStep {
		if fits(size) {
			return size
		}
	}
	for size := roundUp(max(r.want, low), poolChunkStep); size <= r.high; size += poolChunkStep {
		if fits(size) {
			return size
		}
	}
	return 0
}

// Unknown reports whether a setting that cannot be read back limits which
// sizes a restart keeps.
func (p MySQLPool) Unknown() bool { return p.chunkUnknown() || p.instancesAmbiguous() }

// guessedCPUs reports that a pool of size bytes starts with a number of
// instances that depends on a CPU count the server's settings do not show.
func (p MySQLPool) guessedCPUs(size int64) bool {
	_, guessed := p.quarters()
	return guessed && size >= poolOneInstance && p.maybeDefault(MySQLInstancesSource) &&
		knobs.CompareVersion(p.Version, "8.4") >= 0
}

const poolGuessedCPUs = "the server's CPU count could not be told from its settings: " +
	"a restart may round the size up if the server sees a different number of CPUs"

// restartHint names a size only a restart can give.
func (p MySQLPool) restartHint(size int64) string {
	hint := fmt.Sprintf("%d MB would be kept after a restart: set it in my.cnf (or with SET PERSIST_ONLY) and restart",
		size>>20)
	if p.guessedCPUs(size) {
		hint += "; " + poolGuessedCPUs
	}
	return hint
}

// pending names a setting whose persisted value is not the running one.
func (p MySQLPool) pending() string {
	for _, name := range []string{"innodb_buffer_pool_chunk_size", "innodb_buffer_pool_instances"} {
		persisted := p.number(name+MySQLPersisted, 0)
		if name == "innodb_buffer_pool_chunk_size" {
			// The server rounds a chunk size down to whole megabytes.
			persisted -= persisted % poolChunkStep
		}
		if persisted > 0 && persisted != p.number(name, 0) {
			return fmt.Sprintf("performance_schema.persisted_variables holds %s = %s and the running value is %s: "+
				"a change waiting for a restart, or one that startup adjusted; restart first if it is pending, "+
				"and otherwise choose the size by hand", name, p.Setting(name+MySQLPersisted), p.Setting(name))
		}
	}
	return ""
}

func mysqlPool(c Context) MySQLPool {
	return MySQLPool{Version: c.Version, CPUs: c.Host.CPUs, Setting: func(name string) string { return c.Current[name].Value }}
}

const poolInstancesWhy = "innodb_buffer_pool_instances may have been configured while one instance is running, " +
	"which a pool that started below 1 GB gets whatever the number (a configured 1 cannot be told apart), " +
	"so the number a pool of 1 GB or more would start with is unknown"

// byHand is the next step when a setting cannot be known.
func (p MySQLPool) byHand(setting string) string {
	step := "; check " + setting + " in my.cnf and choose the size by hand"
	if p.Setting(MySQLSizeSource) == "DYNAMIC" {
		step += "; the pool was resized online, so restarting and running again may settle it"
	}
	return step
}

// refusal says that the running server will not take a reduction below 1 GB,
// or nothing when that is not what stands in the way.
func (p MySQLPool) refusal(r poolRange) string {
	if r.high >= p.size() || r.want >= poolOneInstance || p.instances() <= 1 {
		return ""
	}
	return fmt.Sprintf("the running server refuses a size below 1 GB with %d buffer pool instances", p.instances())
}

// unsettled lists why more than one configuration fits what the server
// reports, so far as that matters to the sizes in the range.
func (p MySQLPool) unsettled(r poolRange) []string {
	var why []string
	switch {
	case p.chunkUnknown():
		why = append(why, "innodb_buffer_pool_chunk_size may have been configured and startup may have cut "+
			"the running value, so the size a restart would give is unknown"+p.byHand("innodb_buffer_pool_chunk_size"))
	case p.Setting(MySQLChunkSource) == "" && p.chunk() != poolChunk:
		why = append(why, "where innodb_buffer_pool_chunk_size comes from could not be read, so it may or may not "+
			"be configured"+p.byHand("innodb_buffer_pool_chunk_size"))
	}
	// Below 1 GB a pool has one instance, whatever else is so.
	if r.high < poolOneInstance {
		return why
	}
	quarters, guessed := p.quarters()
	switch {
	case p.instancesAmbiguous():
		why = append(why, poolInstancesWhy+p.byHand("innodb_buffer_pool_instances"))
	case p.Setting(MySQLInstancesSource) == "":
		why = append(why, "where innodb_buffer_pool_instances comes from could not be read, so it may or may not "+
			"be configured"+p.byHand("innodb_buffer_pool_instances"))
	case p.maybeDefault(MySQLInstancesSource) && knobs.CompareVersion(p.Version, "8.4") >= 0 &&
		(guessed || len(quarters) > 1):
		why = append(why, "the number of instances a pool of 1 GB or more starts with depends on the server's "+
			"CPU count, which its settings do not fix"+p.byHand("innodb_buffer_pool_instances"))
	}
	return why
}

// withheld says why no size in the range can be set, and what to do.
func (p MySQLPool) withheld(r poolRange) string {
	if size := p.afterRestart(r); size > 0 {
		cause := fmt.Sprintf("the running server would round it to %d MB", p.setOnline(size)>>20)
		if size < poolOneInstance && p.instances() > 1 {
			cause = p.refusal(poolRange{high: size, want: size})
		}
		return cause + "; " + p.restartHint(size)
	}
	if r.want > int64(p.size()) && r.high < r.low {
		return "the memory budget leaves no room above the current size"
	}
	why := p.unsettled(r)
	if len(why) == 0 {
		why = []string{"the server would round it and no size it keeps improves on the current one, " +
			"set online or after a restart, within this run's limits"}
	}
	if refused := p.refusal(r); refused != "" {
		why = append([]string{refused}, why...)
	}
	return strings.Join(why, "; ")
}

// unreadSources warns that some setting's origin could not be read.
func (p MySQLPool) unreadSources() string {
	for _, source := range []string{MySQLSizeSource, MySQLChunkSource, MySQLInstancesSource} {
		if p.Setting(source) == "" {
			return poolKnob + ": where the buffer pool settings come from could not be read " +
				"(performance_schema.variables_info), so they are taken as possibly configured"
		}
	}
	return ""
}

// guardMySQLPoolSize rounds a buffer pool recommendation that an earlier guard
// left at a size the server would not keep.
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
	var warnings []string
	if w := pool.unreadSources(); w != "" {
		warnings = append(warnings, w)
	}
	drop := func(why string) ([]recommend.Recommendation, []string) {
		warnings = append(warnings, fmt.Sprintf("%s: change to %s dropped, %s", poolKnob, recs[i].Recommended, why))
		return slices.Delete(recs, i, i+1), warnings
	}
	if why := pool.pending(); why != "" {
		return drop(why)
	}
	fitted := pool.Floor(want)
	// Rounding a reduction down must not take it past the 2x cap. Below 1 GB
	// there may be no size at all, and the next one up still helps.
	if want < current && fitted < current/2 {
		fitted = pool.Ceil(current / 2)
	}
	ram := float64(c.Host.RAMBytes)
	// An unknown setting must not push a reduction below half of RAM, which
	// the next run would want to raise again.
	overCut := want < current && want >= ram/2 && fitted < ram/2 && pool.Unknown()
	if fitted <= 0 || overCut || (want > current && fitted <= current) || (want < current && fitted >= current) {
		return drop(pool.withheld(reach(current, want, mysqlPoolBudget(c), ram)))
	}
	if pool.InstancesUnknown(want) {
		recs[i].Notes = append(recs[i].Notes, "kept below 1 GB: "+poolInstancesWhy+
			pool.byHand("innodb_buffer_pool_instances"))
	}
	if fitted != want {
		recs[i].Recommended = recommend.FormatNumber(fitted / float64(unit))
		recs[i].Notes = append(recs[i].Notes, "rounded to a size the server keeps, both set online and after a restart")
	}
	if pool.guessedCPUs(int64(fitted)) {
		recs[i].Notes = append(recs[i].Notes, poolGuessedCPUs)
	}
	return recs, warnings
}
