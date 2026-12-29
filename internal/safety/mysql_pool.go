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

// The MySQL adapter reports where innodb_buffer_pool_instances, _chunk_size and
// _size got their values under these names, as performance_schema's
// variables_info names it. They are missing when that could not be read.
const (
	MySQLInstancesSource = "innodb_buffer_pool_instances.source"
	MySQLChunkSource     = "innodb_buffer_pool_chunk_size.source"
	MySQLPoolSizeSource  = "innodb_buffer_pool_size.source"
)

// MySQLPending, appended to the name of a setting, marks one that SET
// PERSIST_ONLY or RESET PERSIST has changed for the next start. The value is
// MySQLDiffers when the running value came from an earlier SET PERSIST_ONLY and
// is another one than the persisted: the server may also have adjusted it.
const (
	MySQLPending = ".pending"
	MySQLDiffers = "DIFFERS"
)

const (
	poolKnob      = "innodb_buffer_pool_size"
	instancesKnob = "innodb_buffer_pool_instances"
	chunkKnob     = "innodb_buffer_pool_chunk_size"
	poolChunk     = 128 << 20 // innodb_buffer_pool_chunk_size by default
	// Below this size the server runs one instance, whatever was configured.
	poolOneInstance = 1 << 30
)

// MySQLPool says which buffer pool sizes a server keeps. MySQL rounds
// innodb_buffer_pool_size up to a multiple of the chunk size times the number
// of instances, both when it is set and at the next start, and unless
// innodb_buffer_pool_instances was configured the start picks the number again
// from the new size. It refuses to shrink a running pool with several instances
// below 1 GB, with no more than a warning.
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

// restartChunk is the chunk size the server starts with. The running one can
// have been cut down to fit a small pool, and the default returns once the
// pool is large enough.
func (p MySQLPool) restartChunk() int64 {
	running := p.number(chunkKnob, poolChunk)
	switch p.Setting(MySQLChunkSource) {
	case "COMPILED":
		return poolChunk
	case "":
		return max(running, poolChunk)
	}
	return running
}

// resized reports whether the size was set since the server started. The
// number of instances and the chunk size still are those of the start.
func (p MySQLPool) resized() bool { return p.Setting(MySQLPoolSizeSource) == "DYNAMIC" }

// Doubt says why it cannot be known which sizes the next start keeps, for a
// pool of want bytes. It is empty when that is known.
func (p MySQLPool) Doubt(want float64) string {
	size := p.number(poolKnob, 0)
	chunk, instances := p.number(chunkKnob, poolChunk), p.number(instancesKnob, 1)
	changed := func(knob string) string {
		return knob + " was changed for the next start; restart the server and run this again"
	}
	nextChunk, nextInstances := p.Setting(chunkKnob+MySQLPending), p.Setting(instancesKnob+MySQLPending)
	// The server cuts the chunk size down when the pool it starts with has no
	// room for one chunk per instance, and reports only the result.
	switch {
	case nextChunk != "" && nextChunk != MySQLDiffers:
		return changed(chunkKnob)
	case p.configured(MySQLChunkSource) && (p.resized() || chunk*instances >= size):
		return chunkKnob + " was configured, and MySQL may have cut it down to fit the pool at the last start, " +
			"so the one a larger pool would start with is unknown; set the pool size by hand, to a multiple of " +
			"the configured chunk size times " + instancesKnob
	case nextChunk != "":
		return changed(chunkKnob)
	case want < poolOneInstance:
		return ""
	case nextInstances != "" && nextInstances != MySQLDiffers:
		return changed(instancesKnob)
	case p.configured(MySQLInstancesSource) && instances == 1 && size > 0 && size < poolOneInstance:
		return instancesKnob + " was configured and the running pool is below 1 GB, " +
			"so the number a pool of 1 GB or more would start with is unknown; to go further, set the pool size by hand, " +
			"to a multiple of " + chunkKnob + " times the configured number"
	case p.configured(MySQLInstancesSource) && instances == 1 && p.resized():
		return instancesKnob + " was configured and the pool was resized since the server started, " +
			"so the number the next start uses is unknown; restart the server and run this again"
	case nextInstances != "":
		return changed(instancesKnob)
	case p.otherCPUs(size, chunk, instances):
		return fmt.Sprintf("MySQL started with %d buffer pool instance(s), which does not fit a host with %d CPUs; "+
			"it counts all CPUs of its host, even in a container, so pass that number as --cpus", instances, p.CPUs)
	}
	return ""
}

// picksByCPUs reports whether the server picks the number of instances from
// the CPUs it sees.
func (p MySQLPool) picksByCPUs() bool {
	return p.CPUs > 0 && p.Setting(MySQLInstancesSource) == "COMPILED" && knobs.CompareVersion(p.Version, "8.4") >= 0
}

// byCPUs is the most instances the server picks for the given CPUs.
func (p MySQLPool) byCPUs() int64 { return max(min(int64(p.CPUs/4), 64), 1) }

// otherCPUs reports whether the running number of instances shows that the
// server sees another number of CPUs than the given one.
func (p MySQLPool) otherCPUs(size, chunk, instances int64) bool {
	if !p.picksByCPUs() || size < poolOneInstance {
		return false
	}
	if instances > p.byCPUs() {
		return true
	}
	// The pool can have started smaller, which allows fewer instances: by any
	// amount when it was resized since, else by what the server rounded up.
	return !p.resized() && instances < min((size/chunk-instances)/2, p.byCPUs())
}

// Assumption names what a pool of this size rests on that the server did not
// confirm. It is empty when there is nothing of the kind.
func (p MySQLPool) Assumption(size float64) string {
	switch {
	case p.Setting(MySQLInstancesSource) == "":
		return "could not read whether " + chunkKnob + " and " + instancesKnob + " are configured or changed for the next " +
			"start, which can make a restart round the size up; SELECT on performance_schema shows it"
	case size < poolOneInstance || !p.picksByCPUs() ||
		p.number(poolKnob, 0) >= poolOneInstance && p.number(instancesKnob, 1) == p.byCPUs():
		return ""
	}
	return fmt.Sprintf("assumes that MySQL sees %d CPUs; it counts all CPUs of its host, even in a container, "+
		"and with another number a restart can round the size up, by half at most", p.CPUs)
}

// restartInstances is how many instances the server starts with for a pool of
// this size.
func (p MySQLPool) restartInstances(size, chunk int64) int64 {
	current := p.number(instancesKnob, 1)
	if p.configured(MySQLInstancesSource) {
		return current
	}
	switch {
	case size < poolOneInstance:
		return 1
	case knobs.CompareVersion(p.Version, "8.4") < 0:
		return 8
	case p.CPUs <= 0:
		return current
	}
	return max(min(size/chunk/2, p.byCPUs()), 1)
}

// fit searches from want for a size the server keeps, both when it is set on
// the running server and at the next start.
func (p MySQLPool) fit(want float64, step int64) float64 {
	instances := p.number(instancesKnob, 1)
	// The running server rounds to a multiple of this.
	unit := p.number(chunkKnob, poolChunk) * instances
	chunk := p.restartChunk()
	k := int64(math.Floor(want / float64(unit)))
	if step > 0 {
		k = int64(math.Ceil(want / float64(unit)))
	}
	// A valid size is never more than this many steps away.
	for range 64 * 64 {
		if k <= 0 {
			break
		}
		size := k * unit
		refused := size < poolOneInstance && instances > 1
		if !refused && p.Doubt(float64(size)) == "" && size%(chunk*p.restartInstances(size, chunk)) == 0 {
			return float64(size)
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
	// Rounding a reduction down must not take it past the 2x cap.
	if want < current && fitted < current/2 {
		fitted = pool.Ceil(current / 2)
	}
	why := pool.Doubt(want)
	if fitted <= 0 || (want > current && fitted <= current) || (want < current && fitted >= current) {
		reason := "the server would round it and no size it keeps improves on the current one"
		switch {
		case why != "":
			reason = why
		case want < current && want < poolOneInstance && pool.number(instancesKnob, 1) > 1:
			reason = "a running server refuses to go below 1 GB with more than one buffer pool instance; " +
				"to shrink it, set the size in the option file and restart"
		}
		warning := fmt.Sprintf("%s: change to %s dropped, %s", poolKnob, recs[i].Recommended, reason)
		return slices.Delete(recs, i, i+1), []string{warning}
	}
	if why != "" {
		recs[i].Notes = append(recs[i].Notes, "kept below 1 GB: "+why)
	}
	if note := pool.Assumption(fitted); note != "" {
		recs[i].Notes = append(recs[i].Notes, note)
	}
	if fitted != want {
		recs[i].Recommended = recommend.FormatNumber(fitted / float64(unit))
		recs[i].Notes = append(recs[i].Notes, "rounded to a size the server keeps: a multiple of "+
			"innodb_buffer_pool_chunk_size times innodb_buffer_pool_instances")
	}
	return recs, nil
}
