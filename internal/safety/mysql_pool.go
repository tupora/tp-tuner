// SPDX-License-Identifier: FSL-1.1-ALv2

package safety

import (
	"fmt"
	"math"
	"slices"
	"strconv"

	"github.com/tupora/tp-tuner/internal/knobs"
	"github.com/tupora/tp-tuner/internal/recommend"
)

// MySQLInstancesSource is the name under which the MySQL adapter reports where
// innodb_buffer_pool_instances got its value, as performance_schema's
// variables_info names it. It is missing when that could not be read.
const MySQLInstancesSource = "innodb_buffer_pool_instances.source"

// MySQLChunkSource is the same for innodb_buffer_pool_chunk_size.
const MySQLChunkSource = "innodb_buffer_pool_chunk_size.source"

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

func (p MySQLPool) configured(source string) bool {
	v := p.Setting(source)
	return v != "" && v != "COMPILED"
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
// instances means that they were not configured.
func (p MySQLPool) atStart(size, chunk, instances int64) int64 {
	switch {
	case size < poolOneInstance:
		instances = 1
	case instances > 0:
	case knobs.CompareVersion(p.Version, "8.4") < 0:
		instances = 8
	case p.CPUs <= 0:
		instances = p.instances()
	default:
		instances = max(min(size/chunk/2, int64(p.CPUs/4), 64), 1)
	}
	if chunk*instances > size {
		chunk = roundUp(roundUp(size, instances)/instances, poolChunkStep)
	}
	return roundUp(size, chunk*instances)
}

// startedSmall reports whether the server may have started below 1 GB, and so
// with one instance whatever was configured.
func (p MySQLPool) startedSmall() bool {
	size := p.size()
	// Rounding up to a chunk adds less than one.
	return size > 0 && (p.changedOnline() || size-p.chunk() < poolOneInstance)
}

// InstancesUnknown reports whether a pool of want bytes would start with a
// number of instances that cannot be known: the count was configured, but the
// one running instance may be what a small pool was given instead.
func (p MySQLPool) InstancesUnknown(want float64) bool {
	return want >= poolOneInstance && p.configured(MySQLInstancesSource) && p.instances() == 1 && p.startedSmall()
}

// chunkUnknown reports whether the configured chunk size may be larger than
// the running one, which startup cuts to fit a smaller pool. It cannot be read
// back. A startup size above chunk times instances rules that out.
func (p MySQLPool) chunkUnknown() bool {
	return p.configured(MySQLChunkSource) && (p.changedOnline() || p.chunk()*p.instances() == p.size())
}

// keptAtStart reports whether a restart gives a pool of exactly size bytes,
// for every configuration that fits what the server reports.
func (p MySQLPool) keptAtStart(size int64) bool {
	if p.InstancesUnknown(float64(size)) {
		return false
	}
	var instances []int64
	switch {
	case p.configured(MySQLInstancesSource):
		instances = []int64{p.instances()}
	case p.Setting(MySQLInstancesSource) == "":
		instances = []int64{0, p.instances()}
	default:
		instances = []int64{0}
	}
	first, last := int64(poolChunk), int64(poolChunk)
	switch {
	case p.chunkUnknown():
		// Any size from the running one up. Sizes past the pool all act alike.
		first, last = p.chunk(), max(p.chunk(), size)
	case p.configured(MySQLChunkSource):
		first, last = p.chunk(), p.chunk()
	case p.Setting(MySQLChunkSource) == "":
		last = max(p.chunk(), poolChunk)
	}
	for _, n := range instances {
		step := int64(poolChunkStep)
		if !p.chunkUnknown() {
			step = max(last-first, 1)
		}
		for chunk := first; chunk <= last; chunk += step {
			if p.atStart(size, chunk, n) != size {
				return false
			}
		}
	}
	return true
}

// kept reports whether size can be set online and is still the size after a
// restart.
func (p MySQLPool) kept(size int64) bool {
	// No raise on a chunk size that is a guess.
	if p.chunkUnknown() && size > p.size() {
		return false
	}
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

func mysqlPool(c Context) MySQLPool {
	return MySQLPool{Version: c.Version, CPUs: c.Host.CPUs, Setting: func(name string) string { return c.Current[name].Value }}
}

// instancesWhy says why the instance count a restart would use is unknown.
func (p MySQLPool) instancesWhy() string {
	return "innodb_buffer_pool_instances was configured but one instance is running, which a pool that " +
		"started below 1 GB gets whatever the number (a configured 1 cannot be told apart), so the number " +
		"a pool of 1 GB or more would start with is unknown"
}

// withheld says why no size on the way to want can be emitted.
func (p MySQLPool) withheld(current, want float64) string {
	switch {
	case p.chunkUnknown():
		return "innodb_buffer_pool_chunk_size was configured and startup may have cut the running value, so " +
			"the size a restart would give is unknown; choose the size by hand"
	case p.InstancesUnknown(want):
		return p.instancesWhy()
	case want < current && want < poolOneInstance && p.instances() > 1:
		return fmt.Sprintf("the running server refuses a size below 1 GB with %d buffer pool instances; to go "+
			"below 1 GB, set it in my.cnf (or with SET PERSIST_ONLY) and restart", p.instances())
	}
	return "the server would round it and no size it keeps improves on the current one"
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
	fitted := pool.Floor(want)
	// Rounding a reduction down must not take it past the 2x cap. Below 1 GB
	// there may be no size at all, and the next one up still helps.
	if want < current && fitted < current/2 {
		fitted = pool.Ceil(current / 2)
	}
	if fitted <= 0 || (want > current && fitted <= current) || (want < current && fitted >= current) {
		warning := fmt.Sprintf("%s: change to %s dropped, %s", poolKnob, recs[i].Recommended, pool.withheld(current, want))
		return slices.Delete(recs, i, i+1), []string{warning}
	}
	if pool.InstancesUnknown(want) {
		recs[i].Notes = append(recs[i].Notes, "kept below 1 GB: "+pool.instancesWhy())
	}
	if fitted != want {
		recs[i].Recommended = recommend.FormatNumber(fitted / float64(unit))
		recs[i].Notes = append(recs[i].Notes, "rounded to a size the server keeps, both set online and after a restart")
	}
	return recs, nil
}
