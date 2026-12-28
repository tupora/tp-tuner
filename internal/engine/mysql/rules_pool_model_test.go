// SPDX-License-Identifier: FSL-1.1-ALv2

package mysql

import (
	"fmt"
	"maps"
	"math"
	"strconv"
	"strings"
	"testing"

	"github.com/tupora/tp-tuner/internal/engine"
	"github.com/tupora/tp-tuner/internal/recommend"
	"github.com/tupora/tp-tuner/internal/rules"
	"github.com/tupora/tp-tuner/internal/safety"
)

// poolServer is a reference for how a server sizes its buffer pool, written
// apart from the one in package safety. Sizes are in bytes and a zero
// configured chunk or instance count means the default.
type poolServer struct {
	old                    bool // before 8.4
	cpus                   int64
	cfgChunk, cfgInstances int64
	size, chunk, instances int64 // running
}

const (
	testMiB = int64(1) << 20
	testGiB = int64(1) << 30
)

func up(v, unit int64) int64 {
	if r := v % unit; r != 0 {
		return v + unit - r
	}
	return v
}

// start returns what a restart with size stored would give.
func (s poolServer) start(size int64) poolServer {
	chunk := s.cfgChunk
	if chunk == 0 {
		chunk = 128 * testMiB
	}
	n := s.cfgInstances
	switch {
	case size < testGiB:
		n = 1
	case n != 0:
	case s.old:
		n = 8
	default:
		n = max(1, min(size/chunk/2, s.cpus/4, 64))
	}
	if chunk*n > size {
		chunk = up(size/n+min(size%n, 1), testMiB)
	}
	s.size, s.chunk, s.instances = up(size, chunk*n), chunk, n
	return s
}

func (s poolServer) online(size int64) int64 {
	if s.instances > 1 && size < testGiB {
		return s.size
	}
	return up(size, s.chunk*s.instances)
}

func (s poolServer) settings(changed bool) map[string]engine.Setting {
	source := func(configured int64) string {
		if configured == 0 {
			return "COMPILED"
		}
		return "COMMAND_LINE"
	}
	size := "COMMAND_LINE"
	if changed {
		size = "DYNAMIC"
	}
	return map[string]engine.Setting{
		"innodb_buffer_pool_size":       {Value: strconv.FormatInt(s.size, 10), Unit: "B"},
		"innodb_buffer_pool_chunk_size": {Value: strconv.FormatInt(s.chunk, 10), Unit: "B"},
		"innodb_buffer_pool_instances":  {Value: strconv.FormatInt(s.instances, 10)},
		safety.MySQLSizeSource:          {Value: size},
		safety.MySQLChunkSource:         {Value: source(s.cfgChunk)},
		safety.MySQLInstancesSource:     {Value: source(s.cfgInstances)},
	}
}

// poolAdvice runs the pool rule and the guardrails on the server's report.
func poolAdvice(in rules.Input, s poolServer, ramMB int64, changed bool) ([]recommend.Recommendation, []string) {
	in.HostInfo.RAMBytes = ramMB * testMiB
	in.HostInfo.CPUs = int(s.cpus)
	if !s.old {
		in.Version = "8.4.3"
	}
	in.Config.Settings = maps.Clone(in.Config.Settings)
	maps.Copy(in.Config.Settings, s.settings(changed))
	current := map[string]safety.Setting{}
	for name, setting := range in.Config.Settings {
		current[name] = safety.Setting{Value: setting.Value, Unit: setting.Unit}
	}
	return safety.Apply(bufferPoolSize(in), safety.Context{
		Catalog: in.Catalog, Version: in.Version, Host: in.HostInfo, Current: current, Uptime: in.Snapshot.Uptime,
	})
}

// checkAdvice reports a size that would not do what it says, or advice that is
// withheld without a word.
func checkAdvice(s poolServer, ramMB int64, recs []recommend.Recommendation, warnings []string) string {
	current, ram := float64(s.size/testMiB), float64(ramMB)
	warned := strings.Contains(strings.Join(warnings, "\n"), "innodb_buffer_pool_size")
	target := max(math.Floor(0.65*ram/128)*128, 128)
	tooLarge := current > 0.8*ram && target < current
	tooSmall := current < 0.5*ram && target > current && differs(current, target)
	if len(recs) == 0 {
		if (tooLarge || tooSmall) != warned {
			return fmt.Sprintf("no advice, warnings %q", warnings)
		}
		// "No size it keeps" and "refuses below 1 GB" must be true of the
		// real server: nothing in the range open to this run may do.
		all := strings.Join(warnings, "\n")
		if !strings.Contains(all, "no size it keeps") && !strings.Contains(all, "refuses a size below") {
			return ""
		}
		low, high := (s.size+1)/2, s.size-testMiB
		if tooSmall {
			low, high = s.size+testMiB, min(2*s.size, int64(target)*testMiB)
		}
		for size := up(low, testMiB); size <= high; size += testMiB {
			if s.online(size) == size && s.start(size).size == size {
				return fmt.Sprintf("%d MB would do, warnings %q", size/testMiB, warnings)
			}
		}
		return ""
	}
	mb, err := strconv.ParseFloat(recs[0].Recommended, 64)
	if err != nil {
		return err.Error()
	}
	size := int64(mb * float64(testMiB))
	switch {
	case !tooLarge && !tooSmall:
		return fmt.Sprintf("a healthy server is told %v MB", mb)
	case s.online(size) != size:
		return fmt.Sprintf("%v MB set online gives %d", mb, s.online(size)/testMiB)
	case s.start(size).size != size:
		return fmt.Sprintf("%v MB after a restart gives %d", mb, s.start(size).size/testMiB)
	case tooSmall && (size <= s.size || size > 2*s.size):
		return fmt.Sprintf("raise to %v MB", mb)
	case tooLarge && size >= s.size:
		return fmt.Sprintf("reduction to %v MB", mb)
	}
	return ""
}

// Every size emitted is compared with the reference server, which knows the
// configuration that the adapter cannot read back.
func TestBufferPoolAgainstServerModel(t *testing.T) {
	// The named cases of the review.
	for _, c := range []struct {
		name               string
		old                bool
		ramMB, sizeMB      int64
		chunkMB, instances int64
		online             int64 // MB set while running
		want, warning      string
	}{
		{name: "P1 8.4 defaults shrink to 1 GB", ramMB: 1536, sizeMB: 1536, want: "1024"},
		{name: "P1 nothing from 1 GB up", old: true, ramMB: 1024, sizeMB: 1024, instances: 4,
			warning: "refuses a size below 1 GB"},
		{name: "P2 chunk cut at startup", old: true, ramMB: 3584, sizeMB: 1536, chunkMB: 256, instances: 8,
			warning: "innodb_buffer_pool_chunk_size"},
		{name: "P3 12 instances from 1000M", old: true, ramMB: 4096, sizeMB: 1000, instances: 12,
			warning: "innodb_buffer_pool_instances"},
		{name: "P3 grown online", old: true, ramMB: 8192, sizeMB: 1000, instances: 12, online: 2048,
			warning: "innodb_buffer_pool_instances"},
		{name: "P4 32 instances", old: true, ramMB: 3200, sizeMB: 1024, instances: 32, want: "2048"},
	} {
		s := poolServer{old: c.old, cpus: 8, cfgChunk: c.chunkMB * testMiB, cfgInstances: c.instances}.
			start(c.sizeMB * testMiB)
		if c.online > 0 {
			s.size = s.online(c.online * testMiB)
		}
		recs, warnings := poolAdvice(fixture(t), s, c.ramMB, c.online > 0)
		got := ""
		if len(recs) == 1 {
			got = recs[0].Recommended
		}
		if got != c.want || !strings.Contains(strings.Join(warnings, "\n"), c.warning) {
			t.Errorf("%s: %q, warnings %q", c.name, got, warnings)
		}
		if msg := checkAdvice(s, c.ramMB, recs, warnings); msg != "" {
			t.Errorf("%s: %s", c.name, msg)
		}
	}

	base := fixture(t)
	var cases, emitted, failures int
	for _, v := range []poolServer{{old: true, cpus: 8}, {cpus: 4}, {cpus: 8}, {cpus: 64}} {
		for _, chunk := range []int64{0, 16, 64, 256, 1024} {
			for _, instances := range []int64{0, 1, 2, 4, 8, 12, 16, 32, 64} {
				for _, sizeMB := range []int64{96, 128, 512, 640, 1000, 1024, 1280, 1536, 2048, 3072, 4096, 8192, 12288} {
					for _, grown := range []bool{false, true} {
						v.cfgChunk, v.cfgInstances = chunk*testMiB, instances
						s := v.start(sizeMB * testMiB)
						if grown {
							s.size = s.online(max(2*s.size, testGiB))
						}
						for _, ramMB := range []int64{1024, 1536, 2048, 3584, 4096, 8192, 16384, 32768} {
							recs, warnings := poolAdvice(base, s, ramMB, grown)
							cases++
							emitted += len(recs)
							if msg := checkAdvice(s, ramMB, recs, warnings); msg != "" {
								if failures++; failures <= 15 {
									t.Errorf("old=%t cpus=%d chunk=%d instances=%d start=%d grown=%t RAM=%d: %s",
										v.old, v.cpus, chunk, instances, sizeMB, grown, ramMB, msg)
								}
							}
						}
					}
				}
			}
		}
	}
	t.Logf("%d cases, %d sizes emitted, %d failures", cases, emitted, failures)
	if failures > 0 || emitted < 1000 {
		t.Errorf("%d failures, %d sizes emitted", failures, emitted)
	}
}
