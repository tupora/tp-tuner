// SPDX-License-Identifier: FSL-1.1-ALv2

package mysql

import (
	"fmt"
	"maps"
	"math"
	"math/rand/v2"
	"os"
	"regexp"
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
	cfgReaders             int64 // innodb_read_io_threads, zero for the default
	toolCPUs               int   // what the tool was told, apart from cpus
	unread                 int   // bit per source that could not be read
	pendInstances          int64 // persisted for the next start
	pendChunk              int64
	connections            int64 // max_connections with session buffers, zero for unknown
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

var sessionBuffers = map[string]int64{
	"sort_buffer_size": testMiB / 4, "join_buffer_size": testMiB / 4, "read_buffer_size": testMiB / 8,
	"read_rnd_buffer_size": testMiB / 4, "thread_stack": testMiB,
}

// budget is the largest pool the memory budget leaves room for.
func (s poolServer) budget(ramMB int64) int64 {
	if s.connections == 0 {
		return math.MaxInt64
	}
	var per int64
	for _, v := range sessionBuffers {
		per += v
	}
	return ramMB*testMiB*3/4 - s.connections*per - testGiB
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
	readers, parallel := s.cfgReaders, max(s.cpus/8, 4)
	if readers == 0 {
		readers = max(min(s.cpus/2, 64), 4)
	}
	number := func(v int64) engine.Setting { return engine.Setting{Value: strconv.FormatInt(v, 10)} }
	settings := map[string]engine.Setting{
		"innodb_read_io_threads":        number(readers),
		"innodb_parallel_read_threads":  number(parallel),
		safety.MySQLReadIOSource:        {Value: source(s.cfgReaders)},
		safety.MySQLParallelSource:      {Value: "COMPILED"},
		"innodb_buffer_pool_size":       {Value: strconv.FormatInt(s.size, 10), Unit: "B"},
		"innodb_buffer_pool_chunk_size": {Value: strconv.FormatInt(s.chunk, 10), Unit: "B"},
		"innodb_buffer_pool_instances":  {Value: strconv.FormatInt(s.instances, 10)},
		safety.MySQLSizeSource:          {Value: size},
		safety.MySQLChunkSource:         {Value: source(s.cfgChunk)},
		safety.MySQLInstancesSource:     {Value: source(s.cfgInstances)},
	}
	for i, name := range []string{safety.MySQLSizeSource, safety.MySQLChunkSource, safety.MySQLInstancesSource} {
		if s.unread&(1<<i) != 0 {
			delete(settings, name)
		}
	}
	if s.pendInstances != 0 {
		settings["innodb_buffer_pool_instances"+safety.MySQLPersisted] = number(s.pendInstances)
	}
	if s.pendChunk != 0 {
		settings["innodb_buffer_pool_chunk_size"+safety.MySQLPersisted] = number(s.pendChunk)
	}
	if s.connections != 0 {
		settings["max_connections"] = number(s.connections)
		for name, v := range sessionBuffers {
			settings[name] = engine.Setting{Value: strconv.FormatInt(v, 10), Unit: "B"}
		}
		settings["internal_tmp_mem_storage_engine"] = engine.Setting{Value: "TempTable"}
		settings["temptable_max_ram"] = engine.Setting{Value: strconv.FormatInt(testGiB, 10), Unit: "B"}
	}
	return settings
}

// poolAdvice runs the pool rule and the guardrails on the server's report.
func poolAdvice(in rules.Input, s poolServer, ramMB int64, changed bool) ([]recommend.Recommendation, []string) {
	in.HostInfo.RAMBytes = ramMB * testMiB
	in.HostInfo.CPUs = s.toolCPUs
	if !s.old {
		in.Version = "8.4.3"
	}
	in.Config.Settings = maps.Clone(in.Config.Settings)
	// The fixture's sources must not stand in for unread ones.
	for _, name := range []string{safety.MySQLSizeSource, safety.MySQLChunkSource, safety.MySQLInstancesSource} {
		delete(in.Config.Settings, name)
	}
	maps.Copy(in.Config.Settings, s.settings(changed))
	current := map[string]safety.Setting{}
	for name, setting := range in.Config.Settings {
		current[name] = safety.Setting{Value: setting.Value, Unit: setting.Unit}
	}
	return safety.Apply(bufferPoolSize(in), safety.Context{
		Catalog: in.Catalog, Version: in.Version, Host: in.HostInfo, Current: current, Uptime: in.Snapshot.Uptime,
	})
}

var (
	restartSize = regexp.MustCompile(`(\d+) MB would be kept after a restart`)
	refusedWith = regexp.MustCompile(`refuses a size below 1 GB with (\d+)`)
)

// checkAdvice reports a size that would not do what it says, a reason that is
// not true of the server, or advice that is withheld without a word.
func checkAdvice(s poolServer, ramMB int64, recs []recommend.Recommendation, warnings []string) string {
	current, ram := float64(s.size/testMiB), float64(ramMB)
	var pool []string
	for _, w := range warnings {
		if strings.HasPrefix(w, "innodb_buffer_pool_size:") && !strings.Contains(w, "could not be read (") {
			pool = append(pool, w)
		}
	}
	all := strings.Join(pool, "\n")
	target := max(math.Floor(0.65*ram/128)*128, 128)
	tooLarge := current > 0.8*ram && target < current
	tooSmall := current < 0.5*ram && target > current && differs(current, target)
	if (tooLarge || tooSmall) && len(recs) == 0 && all == "" {
		return fmt.Sprintf("no advice and no reason, warnings %q", warnings)
	}
	if !tooLarge && !tooSmall && (len(recs) > 0 || all != "") {
		return fmt.Sprintf("a healthy server gets %v %q", recs, warnings)
	}
	pending := s.pendInstances != 0 && s.pendInstances != s.instances || s.pendChunk != 0 && s.pendChunk != s.chunk
	if pending {
		if len(recs) > 0 || (tooLarge || tooSmall) && !strings.Contains(all, "persisted_variables holds") {
			return fmt.Sprintf("pending change: %v %q", recs, warnings)
		}
		return ""
	}
	// The range open to this run.
	low, high := (s.size+1)/2, s.size-testMiB
	if tooSmall {
		low, high = s.size+testMiB, min(2*s.size, int64(target)*testMiB, s.budget(ramMB))
	} else if target >= ram/2 {
		low = max(low, ramMB*testMiB/2)
	}
	if m := restartSize.FindStringSubmatch(all); m != nil {
		mb, _ := strconv.ParseInt(m[1], 10, 64)
		size := mb * testMiB
		// A restart size may go past the target, within the cap and budget.
		top := high
		if tooSmall {
			top = min(2*s.size, s.budget(ramMB))
		}
		switch {
		case s.start(size).size != size && !(strings.Contains(all, "different number of CPUs") && int64(s.toolCPUs) != s.cpus):
			return fmt.Sprintf("named %d MB, a restart gives %d", mb, s.start(size).size/testMiB)
		case s.online(size) == size:
			return fmt.Sprintf("named %d MB for a restart, it can be set online", mb)
		case size < (s.size+1)/2 || size > top || tooLarge && size >= s.size || tooSmall && size <= s.size:
			return fmt.Sprintf("named %d MB, outside this run's limits", mb)
		}
	}
	if m := refusedWith.FindStringSubmatch(all); m != nil && (s.instances <= 1 || m[1] != strconv.FormatInt(s.instances, 10)) {
		return fmt.Sprintf("%s instances run, warnings %q", m[1], warnings)
	}
	if strings.Contains(all, "may have been configured while one instance") && s.instances != 1 {
		return fmt.Sprintf("not one instance: %q", warnings)
	}
	if strings.Contains(all, "leaves no room above") && s.budget(ramMB) >= s.size+testMiB {
		return fmt.Sprintf("there is room: %q", warnings)
	}
	// "No size it keeps" must be true of the real server.
	if strings.Contains(all, "no size it keeps") {
		for size := up(low, testMiB); size <= high; size += testMiB {
			if s.start(size).size == size {
				return fmt.Sprintf("%d MB would do, warnings %q", size/testMiB, warnings)
			}
		}
	}
	if len(recs) == 0 || recs[0].Knob != "innodb_buffer_pool_size" {
		return ""
	}
	mb, err := strconv.ParseFloat(recs[0].Recommended, 64)
	if err != nil {
		return err.Error()
	}
	size := int64(mb * float64(testMiB))
	guessed := strings.Contains(strings.Join(recs[0].Notes, "\n"), "different number of CPUs")
	switch {
	case s.online(size) != size:
		return fmt.Sprintf("%v MB set online gives %d", mb, s.online(size)/testMiB)
	case s.start(size).size != size && !(guessed && int64(s.toolCPUs) != s.cpus):
		return fmt.Sprintf("%v MB after a restart gives %d", mb, s.start(size).size/testMiB)
	case tooSmall && (size <= s.size || size > 2*s.size || size > s.budget(ramMB)):
		return fmt.Sprintf("raise to %v MB", mb)
	case tooLarge && size >= s.size:
		return fmt.Sprintf("reduction to %v MB", mb)
	}
	return ""
}

// The whole grid takes over a minute, so a plain run checks one case in
// poolSample, drawn from a fixed seed. Set TP_TUNER_FULL_POOL_GRID=1 to check
// them all.
const poolSample = 20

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
		s := poolServer{old: c.old, cpus: 8, toolCPUs: 8, cfgChunk: c.chunkMB * testMiB, cfgInstances: c.instances}.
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
	var cases, emitted, named, failures int
	full := os.Getenv("TP_TUNER_FULL_POOL_GRID") != ""
	// Apart from the generator of the cases, so that both runs see the same ones.
	sample := rand.New(rand.NewPCG(3, 4))
	check := func(s poolServer, label string, ramMB int64, grown bool) {
		if !full && sample.IntN(poolSample) != 0 {
			return
		}
		cases++
		recs, warnings := poolAdvice(base, s, ramMB, grown)
		emitted += len(recs)
		if restartSize.MatchString(strings.Join(warnings, "\n")) {
			named++
		}
		if msg := checkAdvice(s, ramMB, recs, warnings); msg != "" {
			if failures++; failures <= 15 {
				t.Errorf("%s %+v RAM=%d grown=%t: %s", label, s, ramMB, grown, msg)
			}
		}
	}
	rams := []int64{1024, 1536, 2048, 3584, 4096, 8192, 16384, 32768}
	sizes := []int64{96, 128, 512, 640, 1000, 1024, 1280, 1536, 2048, 3072, 4096, 8192, 12288}
	run := func(v poolServer, chunk, instances, sizeMB int64, grown bool, label string) {
		v.cfgChunk, v.cfgInstances = chunk*testMiB, instances
		s := v.start(sizeMB * testMiB)
		if grown {
			s.size = s.online(max(2*s.size, testGiB))
		}
		for _, ramMB := range rams {
			check(s, label, ramMB, grown)
		}
	}
	// Settings at their sources, the tool seeing the server's CPUs.
	for _, v := range []poolServer{{old: true, cpus: 8}, {cpus: 4}, {cpus: 8}, {cpus: 64}} {
		v.toolCPUs = int(v.cpus)
		for _, chunk := range []int64{0, 16, 64, 256, 1024} {
			for _, instances := range []int64{0, 1, 2, 4, 8, 12, 16, 32, 64} {
				for _, sizeMB := range sizes {
					for _, grown := range []bool{false, true} {
						run(v, chunk, instances, sizeMB, grown, "known")
					}
				}
			}
		}
	}
	// The rest is drawn at random, from a fixed seed.
	r := rand.New(rand.NewPCG(1, 2))
	pick := func(v ...int64) int64 { return v[r.IntN(len(v))] }
	for range 12000 {
		v := poolServer{old: r.IntN(5) == 0, cpus: 1 + r.Int64N(128)}
		if r.IntN(3) == 0 {
			v.cpus = pick(1, 2, 4, 8, 9, 10, 16, 128)
		}
		v.toolCPUs = int(pick(0, 1, 2, 4, 8, 32, v.cpus))
		if r.IntN(4) == 0 {
			v.cfgReaders = pick(1, 4, 8, 12, 64)
		}
		if r.IntN(4) == 0 {
			v.unread = 1 + r.IntN(7)
		}
		if r.IntN(3) == 0 {
			v.connections = pick(10, 151, 1000)
		}
		chunk, instances := pick(0, 0, 16, 64, 256, 1024), pick(0, 0, 1, 2, 4, 8, 12, 32, 64)
		if r.IntN(8) == 0 {
			v.pendInstances = pick(1, 4, 8)
		}
		if r.IntN(8) == 0 {
			v.pendChunk = pick(64, 128, 256) * testMiB
		}
		run(v, chunk, instances, sizes[r.IntN(len(sizes))], r.IntN(2) == 0, "random")
	}
	t.Logf("%d cases, %d sizes emitted, %d restart sizes named, %d failures", cases, emitted, named, failures)
	if failures > 0 || emitted < 1000 || named < 100 {
		t.Errorf("%d failures, %d sizes emitted, %d named", failures, emitted, named)
	}
}
