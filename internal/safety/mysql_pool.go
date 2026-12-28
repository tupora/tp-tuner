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

const (
	poolKnob  = "innodb_buffer_pool_size"
	poolChunk = 128 << 20 // innodb_buffer_pool_chunk_size by default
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

// restartInstances is how many instances the server starts with for a pool of
// this many chunks.
func (p MySQLPool) restartInstances(chunks, chunk int64) int64 {
	current := p.number("innodb_buffer_pool_instances", 1)
	if source := p.Setting(MySQLInstancesSource); source != "" && source != "COMPILED" {
		return current
	}
	switch {
	case chunks*chunk < 1<<30:
		return 1
	case knobs.CompareVersion(p.Version, "8.4") < 0:
		return 8
	case p.CPUs <= 0:
		return current
	}
	return max(min(chunks/2, int64(p.CPUs/4), 64), 1)
}

// fit searches from want, a chunk at a time, for a size the server keeps.
func (p MySQLPool) fit(want float64, step int64) float64 {
	chunk := p.number("innodb_buffer_pool_chunk_size", poolChunk)
	current := p.number("innodb_buffer_pool_instances", 1)
	chunks := int64(math.Floor(want / float64(chunk)))
	if step > 0 {
		chunks = int64(math.Ceil(want / float64(chunk)))
	}
	// A valid size is never more than this many chunks away.
	for range 64 * 64 {
		if chunks <= 0 {
			break
		}
		if chunks%current == 0 && chunks%p.restartInstances(chunks, chunk) == 0 {
			return float64(chunks * chunk)
		}
		chunks += step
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
	if fitted <= 0 || (want > current && fitted <= current) || (want < current && fitted >= current) {
		return slices.Delete(recs, i, i+1), []string{fmt.Sprintf(
			"%s: change to %s dropped, the server would round it and no size it keeps improves on the current one",
			poolKnob, recs[i].Recommended)}
	}
	if fitted != want {
		recs[i].Recommended = recommend.FormatNumber(fitted / float64(unit))
		recs[i].Notes = append(recs[i].Notes, "rounded to a size the server keeps: a multiple of "+
			"innodb_buffer_pool_chunk_size times innodb_buffer_pool_instances")
	}
	return recs, nil
}
