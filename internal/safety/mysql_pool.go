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

const (
	poolKnob  = "innodb_buffer_pool_size"
	poolChunk = 128 << 20 // innodb_buffer_pool_chunk_size by default
	// Below this size the server runs one instance, whatever was configured.
	poolOneInstance = 1 << 30
)

// MySQLPool says which buffer pool sizes a server keeps. MySQL rounds
// innodb_buffer_pool_size up to a multiple of the chunk size times the number
// of instances, both when it is set and at the next start, and unless
// innodb_buffer_pool_instances was configured the start picks the number again
// from the new size.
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
	running := p.number("innodb_buffer_pool_chunk_size", poolChunk)
	switch p.Setting(MySQLChunkSource) {
	case "COMPILED":
		return poolChunk
	case "":
		return max(running, poolChunk)
	}
	return running
}

// InstancesUnknown reports whether a pool of want bytes would start with a
// number of instances that cannot be known: the count was configured, but the
// running pool is so small that the server uses one instead.
func (p MySQLPool) InstancesUnknown(want float64) bool {
	running := p.number("innodb_buffer_pool_size", 0)
	return want >= poolOneInstance && running > 0 && running < poolOneInstance &&
		p.configured(MySQLInstancesSource) && p.number("innodb_buffer_pool_instances", 1) == 1
}

// restartInstances is how many instances the server starts with for a pool of
// this size, or zero when that is unknown.
func (p MySQLPool) restartInstances(size, chunk int64) int64 {
	current := p.number("innodb_buffer_pool_instances", 1)
	if p.InstancesUnknown(float64(size)) {
		return 0
	}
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
	return max(min(size/chunk/2, int64(p.CPUs/4), 64), 1)
}

// fit searches from want for a size the server keeps, both when it is set on
// the running server and at the next start.
func (p MySQLPool) fit(want float64, step int64) float64 {
	// The running server rounds to a multiple of this.
	unit := p.number("innodb_buffer_pool_chunk_size", poolChunk) * p.number("innodb_buffer_pool_instances", 1)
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
		if n := p.restartInstances(size, chunk); n > 0 && size%(chunk*n) == 0 {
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
	var why string
	if pool.InstancesUnknown(want) {
		why = "innodb_buffer_pool_instances was configured and the running pool is below 1 GB, " +
			"so the number a pool of 1 GB or more would start with is unknown"
	}
	if fitted <= 0 || (want > current && fitted <= current) || (want < current && fitted >= current) {
		reason := "the server would round it and no size it keeps improves on the current one"
		if why != "" {
			reason = why
		}
		warning := fmt.Sprintf("%s: change to %s dropped, %s", poolKnob, recs[i].Recommended, reason)
		return slices.Delete(recs, i, i+1), []string{warning}
	}
	if why != "" {
		recs[i].Notes = append(recs[i].Notes, "kept below 1 GB: "+why)
	}
	if fitted != want {
		recs[i].Recommended = recommend.FormatNumber(fitted / float64(unit))
		recs[i].Notes = append(recs[i].Notes, "rounded to a size the server keeps: a multiple of "+
			"innodb_buffer_pool_chunk_size times innodb_buffer_pool_instances")
	}
	return recs, nil
}
