// SPDX-License-Identifier: FSL-1.1-ALv2

package mysql

import (
	"fmt"
	"maps"
	"math"
	"math/rand/v2"
	"os"
	"regexp"
	"slices"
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
	cfgChunk, cfgInstances int64 // what it started with
	size, chunk, instances int64 // running

	cfgReaders, cfgParallel int64 // thread counts, zero for the default
	toolCPUs                int   // what the tool was told, apart from cpus
	unread                  int   // bit per source that could not be read

	// A size persisted and not applied yet, and the size configured, unrounded,
	// which a start takes without one.
	rowSize              bool
	persistSize, cfgSize int64

	// mysqld-auto.cnf: a row per variable, applied or pending, and where
	// RESET PERSIST removed the row the server started from, what the other
	// places configure.
	rowChunk, rowInstances     bool
	persistChunk, persistInst  int64
	resetChunk, resetInstances bool
	underChunk, underInstances int64
	loadOff, rowsUnread        bool

	connections int64 // max_connections with session buffers, zero for unknown
	peak        int64 // Max_used_connections
	memory      bool  // the MEMORY engine for temporary tables
	page        int64 // innodb_page_size, zero for 16 KB
	pageUnread  bool
	managed     bool // a managed service runs it
}

const testService = "Amazon RDS"

const (
	testMiB = int64(1) << 20
	testGiB = int64(1) << 30
	testTmp = 16 * testMiB
)

func up(v, unit int64) int64 {
	if r := v % unit; r != 0 {
		return v + unit - r
	}
	return v
}

// start returns what a start with size stored and these settings gives.
func (s poolServer) start(size int64) poolServer {
	chunk := s.cfgChunk
	if chunk == 0 {
		chunk = 128 * testMiB
	}
	chunk = max(chunk-chunk%testMiB, testMiB)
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

// restart is the pool size after a restart with size stored, or -1 when the
// server would not come up.
func (s poolServer) restart(size int64) int64 {
	if !s.loadOff {
		if s.rowChunk {
			s.cfgChunk = s.persistChunk
		}
		if s.rowInstances {
			s.cfgInstances = s.persistInst
			// 8.4.13 crashes on a persisted 0 from 1 GB up.
			if !s.old && s.persistInst == 0 && size >= testGiB {
				return -1
			}
		}
	}
	if s.resetChunk {
		s.cfgChunk = s.underChunk
	}
	if s.resetInstances {
		s.cfgInstances = s.underInstances
	}
	return s.start(size).size
}

// requested is the size the server goes for when size is set online, and shows
// while it resizes.
func (s poolServer) requested(size int64) int64 {
	if s.instances > 1 && size < testGiB {
		return s.size
	}
	return up(size, s.chunk*s.instances)
}

// online is the size once the resize is over, at worst: every chunk loses close
// to a page, and a chunk goes each time the pages add up to more than one.
func (s poolServer) online(size int64) int64 {
	to := s.requested(size)
	if to == s.size {
		return to
	}
	return to - (to/s.chunk-1)/(s.chunk/s.pageSize())*s.chunk
}

func (s poolServer) pageSize() int64 {
	if s.page == 0 {
		return 16 << 10
	}
	return s.page
}

func (s poolServer) settings(changed bool) map[string]engine.Setting {
	number := func(v int64) engine.Setting { return engine.Setting{Value: strconv.FormatInt(v, 10)} }
	text := func(v string) engine.Setting { return engine.Setting{Value: v} }
	bytes := func(v int64) engine.Setting { return engine.Setting{Value: strconv.FormatInt(v, 10), Unit: "B"} }
	source := func(configured int64, row, reset bool) engine.Setting {
		switch {
		case reset:
			return text("PERSISTED")
		case row && !s.loadOff && configured == 0:
			return text("COMPILED")
		case configured == 0:
			return text("COMPILED")
		}
		return text("COMMAND_LINE")
	}
	readers, parallel := s.cfgReaders, s.cfgParallel
	if readers == 0 {
		readers = max(min(s.cpus/2, 64), 4)
	}
	if parallel == 0 {
		parallel = max(s.cpus/8, 4)
	}
	settings := map[string]engine.Setting{
		"innodb_read_io_threads":        number(readers),
		"innodb_parallel_read_threads":  number(parallel),
		safety.MySQLReadIOSource:        source(s.cfgReaders, false, false),
		safety.MySQLParallelSource:      source(s.cfgParallel, false, false),
		"innodb_buffer_pool_size":       bytes(s.size),
		"innodb_buffer_pool_chunk_size": bytes(s.chunk),
		"innodb_buffer_pool_instances":  number(s.instances),
		safety.MySQLSizeSource:          text("COMMAND_LINE"),
		safety.MySQLChunkSource:         source(s.cfgChunk, s.rowChunk, s.resetChunk),
		safety.MySQLInstancesSource:     source(s.cfgInstances, s.rowInstances, s.resetInstances),
		"persisted_globals_load":        text("ON"),
	}
	if changed {
		settings[safety.MySQLSizeSource] = text("DYNAMIC")
	}
	if s.loadOff {
		settings["persisted_globals_load"] = text("OFF")
	}
	for i, name := range []string{safety.MySQLSizeSource, safety.MySQLChunkSource, safety.MySQLInstancesSource} {
		if s.unread&(1<<i) != 0 {
			delete(settings, name)
		}
	}
	if !s.rowsUnread {
		settings[safety.MySQLPersistedRead] = text("yes")
		if s.rowChunk {
			settings["innodb_buffer_pool_chunk_size"+safety.MySQLPersisted] = number(s.persistChunk)
		}
		if s.rowInstances {
			settings["innodb_buffer_pool_instances"+safety.MySQLPersisted] = number(s.persistInst)
		}
		if s.rowSize {
			settings["innodb_buffer_pool_size"+safety.MySQLPersisted] = number(s.persistSize)
		}
	}
	if s.connections != 0 {
		settings["max_connections"] = number(s.connections)
		for name, v := range sessionBuffers {
			settings[name] = bytes(v)
		}
		engineName := "TempTable"
		if s.memory {
			engineName = "MEMORY"
		}
		settings["internal_tmp_mem_storage_engine"] = text(engineName)
		settings["temptable_max_ram"] = bytes(testGiB)
		settings["tmp_table_size"] = bytes(testTmp)
		settings["max_heap_table_size"] = bytes(testTmp)
	}
	if s.managed {
		settings[safety.MySQLManagedService] = text(testService)
	}
	delete(settings, "innodb_page_size")
	if !s.pageUnread {
		settings["innodb_page_size"] = number(s.pageSize())
	}
	return settings
}

var sessionBuffers = map[string]int64{
	"sort_buffer_size": testMiB / 4, "join_buffer_size": testMiB / 4, "read_buffer_size": testMiB / 8,
	"read_rnd_buffer_size": testMiB / 4, "thread_stack": testMiB,
}

// room is the largest pool the memory budget leaves beside the other values
// of the report.
func (s poolServer) room(ramMB int64, recs []recommend.Recommendation) int64 {
	if s.connections == 0 {
		return math.MaxInt64 / 4
	}
	value := func(knob string, fallback int64) int64 {
		for _, r := range recs {
			if r.Knob == knob {
				v, _ := strconv.ParseFloat(r.Recommended, 64)
				if unit, ok := recommend.UnitBytes(r.Unit); ok {
					v *= float64(unit)
				}
				return int64(v)
			}
		}
		return fallback
	}
	var per int64
	for _, v := range sessionBuffers {
		per += v
	}
	temporary := int64(0)
	if s.memory {
		per += min(value("tmp_table_size", testTmp), value("max_heap_table_size", testTmp))
	} else {
		temporary = value("temptable_max_ram", testGiB)
	}
	return ramMB*testMiB*3/4 - value("max_connections", s.connections)*per - temporary
}

// poolAdvice runs every rule and the guardrails on the server's report.
func poolAdvice(in rules.Input, s poolServer, ramMB int64, changed bool) ([]recommend.Recommendation, []string) {
	in.HostInfo.RAMBytes = ramMB * testMiB
	in.HostInfo.CPUs = s.toolCPUs
	if !s.old {
		in.Version = "8.4.3"
	}
	in.Config.Settings = maps.Clone(in.Config.Settings)
	// The fixture's sources must not stand in for unread ones.
	for _, name := range []string{safety.MySQLSizeSource, safety.MySQLChunkSource, safety.MySQLInstancesSource, safety.MySQLPersistedRead,
		safety.MySQLManagedService, "innodb_page_size"} {
		delete(in.Config.Settings, name)
	}
	maps.Copy(in.Config.Settings, s.settings(changed))
	if s.peak != 0 {
		in.Snapshot.Metrics = maps.Clone(in.Snapshot.Metrics)
		in.Snapshot.Metrics["status.Max_used_connections"] = float64(s.peak)
	}
	current := map[string]safety.Setting{}
	for name, setting := range in.Config.Settings {
		current[name] = safety.Setting{Value: setting.Value, Unit: setting.Unit}
	}
	return safety.Apply(rules.Run(Name, in), safety.Context{
		Catalog: in.Catalog, Version: in.Version, Host: in.HostInfo, Current: current, Uptime: in.Snapshot.Uptime,
		ManagedService: in.Config.Settings[safety.MySQLManagedService].Value,
	})
}

func poolRec(recs []recommend.Recommendation) *recommend.Recommendation {
	i := slices.IndexFunc(recs, func(r recommend.Recommendation) bool { return r.Knob == "innodb_buffer_pool_size" })
	if i < 0 {
		return nil
	}
	return &recs[i]
}

var aboveNote = regexp.MustCompile(`both set online and after a restart, above (\d+) MB|of at least half of RAM and 128 MB, above the (\d+) MB target`)

// openRange is the reduction or raise a run is due, and the sizes open to it.
func (s poolServer) openRange(ramMB int64, recs []recommend.Recommendation) (tooSmall, tooLarge bool, low, high int64) {
	current, ram := float64(s.size/testMiB), float64(ramMB)
	target := max(math.Floor(0.65*ram/128)*128, 128)
	tooLarge = current > 0.8*ram && target < current
	tooSmall = current < 0.5*ram && target > current && differs(current, target)
	low, high = (s.size+1)/2, s.size-testMiB
	if tooSmall {
		low, high = s.size+testMiB, min(2*s.size, int64(target)*testMiB, s.room(ramMB, recs))
	} else if 2*int64(target) >= ramMB {
		low = max(low, ramMB*testMiB/2)
	}
	return tooSmall, tooLarge, low, high
}

// cpusSeen lists the CPU counts that fit the thread counts the server reports
// and are enough for the instances it runs.
func (s poolServer) cpusSeen() []int64 {
	if s.old {
		return []int64{s.cpus}
	}
	var seen []int64
	for c := int64(1); c <= 1024; c++ {
		if (s.cfgReaders != 0 || max(min(c/2, 64), 4) == max(min(s.cpus/2, 64), 4)) &&
			(s.cfgParallel != 0 || max(c/8, 4) == max(s.cpus/8, 4)) && max(c/4, 1) >= s.instances {
			seen = append(seen, c)
		}
	}
	return seen
}

func (s poolServer) quartersSeen() int {
	quarters := map[int64]bool{}
	for _, c := range s.cpusSeen() {
		quarters[min(max(c/4, 1), 64)] = true
	}
	return len(quarters)
}

var droppedSize = regexp.MustCompile(`change to (\d+) dropped`)

// checkAdvice reports a size that would not do what it says, a reason or note
// that is not true of the server, or advice that is withheld without a word.
func checkAdvice(s poolServer, ramMB int64, recs []recommend.Recommendation, warnings []string) string {
	current, ram := float64(s.size/testMiB), float64(ramMB)
	var pool []string
	for _, w := range warnings {
		if strings.HasPrefix(w, "innodb_buffer_pool_size:") {
			pool = append(pool, w)
		}
	}
	all := strings.Join(pool, "\n")
	rec := poolRec(recs)
	target := max(math.Floor(0.65*ram/128)*128, 128)
	tooLarge := current > 0.8*ram && target < current
	tooSmall := current < 0.5*ram && target > current && differs(current, target)
	fail := func(format string, args ...any) string {
		var got string
		if rec != nil {
			got = rec.Recommended + fmt.Sprint(rec.Notes)
		}
		return fmt.Sprintf(format, args...) + fmt.Sprintf("; size %q warnings %q", got, warnings)
	}
	switch {
	case (tooLarge || tooSmall) && rec == nil && all == "":
		return fail("no advice and no reason")
	case !tooLarge && !tooSmall && (rec != nil || all != ""):
		return fail("a healthy server is advised")
	case rec != nil && all != "" || len(pool) > 1:
		return fail("two answers")
	case !tooLarge && !tooSmall:
		return ""
	}
	room := s.room(ramMB, recs)
	_, _, low, high := s.openRange(ramMB, recs)
	unreadable := s.unread != 0 || s.rowsUnread
	if strings.Contains(all, "my.cnf") {
		return fail("my.cnf is named")
	}
	dropped := strings.Contains(all, "increase dropped")
	// Not loading persisted settings holds back only a self-managed server.
	notLoaded := s.loadOff && !s.managed
	if s.managed {
		for _, forbidden := range []string{"SET PERSIST", "startup options", "server's configuration"} {
			if strings.Contains(all, forbidden) {
				return fail("%s on a managed service", forbidden)
			}
		}
	} else if strings.Contains(all, "through the provider") {
		return fail("there is no provider")
	}
	if strings.Contains(all, "persisted_globals_load is OFF") != (notLoaded && all != "" && !dropped) {
		return fail("persisted_globals_load is misreported")
	}
	// A server that loads no persisted settings is named no size for a restart
	// above what runs and what the budget leaves.
	if m := restartRequest.FindStringSubmatch(all); m != nil && notLoaded {
		if size, _ := strconv.ParseInt(m[1], 10, 64); size > max(s.size, room) {
			return fail("%d MB is named, above what runs and the room of %d MB", size/testMiB, room/testMiB)
		}
	}
	// A restart is named a size, and a layout a start keeps.
	if m := restartRequest.FindStringSubmatch(all); m != nil {
		named := m[1:4]
		if s.managed {
			named = m[4:7]
		}
		var v [3]int64
		for i := range v {
			v[i], _ = strconv.ParseInt(named[i], 10, 64)
		}
		if v[0] <= 0 {
			return fail("a size of %d is named", v[0])
		}
		next := s
		next.cfgChunk, next.cfgInstances = v[1], v[2]
		if next = next.start(v[0]); next.size != v[0] || next.chunk != v[1] || next.instances != v[2] {
			return fail("a start gives %d, %d x %d", next.size, next.chunk, next.instances)
		}
	}
	// The setups that get no size at all.
	outOfRange := !s.loadOff && (s.rowInstances && (s.persistInst < 1 || s.persistInst > 64) ||
		s.rowChunk && s.persistChunk < testMiB)
	if rec != nil && (notLoaded || outOfRange) {
		return fail("a size in a setup that is held back")
	}
	if strings.Contains(all, "is persisted") && !outOfRange {
		return fail("no persisted value is out of range")
	}
	// On a managed service a persisted row beats the provider's configuration.
	overridden := s.managed && !s.loadOff && !unreadable && (s.rowSize || s.rowChunk || s.rowInstances)
	if overridden && rec != nil {
		return fail("a size that persisted settings override")
	}
	if strings.Contains(all, "override what is set through the provider") != (overridden && all != "" && !dropped) {
		return fail("the override by persisted settings is misreported")
	}
	if tooSmall && room <= s.size && strings.Contains(all, "no size within") {
		return fail("the budget has no room, and another reason is given")
	}
	var wanted int64
	if m := droppedSize.FindStringSubmatch(all); m != nil {
		wanted, _ = strconv.ParseInt(m[1], 10, 64)
	}
	// A restart without a size is asked for only where no start keeps the
	// running size in whole chunks and instances, rounded towards the change.
	if strings.Contains(all, "turn it ON in the startup options, restart, then") && !restartRequest.MatchString(all) {
		unit := s.chunk * s.instances
		size := s.size / unit * unit
		if wanted > s.size/testMiB {
			size = up(s.size, unit)
		}
		next := s
		next.cfgChunk, next.cfgInstances = s.chunk, s.instances
		if size > 0 {
			if next = next.start(size); next.size == size && next.chunk == s.chunk && next.instances == s.instances {
				return fail("no size is named, though %d MB keeps the running layout", size/testMiB)
			}
		}
	}
	if strings.Contains(all, "refuses a size below 1 GB") && (s.instances <= 1 || wanted >= 1024) {
		return fail("the server does not refuse it")
	}
	if strings.Contains(all, "RESET PERSIST), so") && !s.resetChunk && !s.resetInstances {
		return fail("nothing was reset")
	}
	if _, names, ok := strings.Cut(all, "the next start's "); ok {
		names, _, _ = strings.Cut(names, " cannot be told")
		if !s.loadOff && (s.rowChunk && strings.Contains(names, "chunk") || s.rowInstances && strings.Contains(names, "instances")) {
			return fail("a persisted value can be read")
		}
		if strings.Contains(names, "chunk") && s.cfgChunk == 0 {
			return fail("the chunk is at its default")
		}
		// Only from 1 GB up, for the one instance that may stand for a
		// configured number, or for a default that depends on the CPUs.
		configured := s.instances == 1 && s.cfgInstances != 0
		byCPUs := !s.old && s.cfgInstances == 0 && s.quartersSeen() > 1
		if strings.Contains(names, "instances") && (max(wanted, s.size/testMiB) < 1024 || (!configured && !byCPUs)) {
			return fail("the instances can be told")
		}
	}
	if strings.Contains(all, "could not be read") != (unreadable && !notLoaded && all != "" && !dropped) {
		return fail("what could not be read is misreported")
	}
	if strings.Contains(all, "fewer innodb_buffer_pool_instances") && s.instances <= 1 {
		return fail("there are no fewer instances")
	}
	// With nothing unknown, no size in the range may be one the server keeps.
	if heldForSteps(all) {
		// Unread, the page is taken to be the largest.
		if s.pageUnread {
			s.page = 64 << 10
		}
		for size := up(low, testMiB); size <= high; size += testMiB {
			if s.requested(size) == size && s.online(size) == size && s.restart(size) == size {
				return fail("%d MB would do", size/testMiB)
			}
		}
	}
	if rec == nil {
		return ""
	}
	mb, err := strconv.ParseFloat(rec.Recommended, 64)
	if err != nil {
		return err.Error()
	}
	size := int64(mb * float64(testMiB))
	notes := strings.Join(rec.Notes, "\n")
	if m := aboveNote.FindStringSubmatch(notes); m != nil {
		if above, _ := strconv.ParseInt(m[1]+m[2], 10, 64); size <= above*testMiB {
			return fail("not above %d MB", above)
		}
	}
	// Past the pages of a chunk, only chunks of 128 MB and up are given a size,
	// with a note.
	lossy := s.online(size) != size
	noted := strings.Contains(notes, "a few chunks less until the next restart")
	switch {
	case s.requested(size) != size || lossy && s.chunk < 128*testMiB:
		return fail("set online gives %d", s.online(size)/testMiB)
	case !s.pageUnread && noted != (size/s.chunk > s.chunk/s.pageSize()):
		return fail("the note on a loss is wrong")
	case noted && strings.Contains(notes, "both set online and after a restart"):
		return fail("two notes that disagree")
	case s.restart(size) != size:
		return fail("after a restart gives %d", s.restart(size)/testMiB)
	case unreadable:
		return fail("a size without reading the settings")
	case strings.Contains(notes, "CPU"):
		return fail("a size that depends on a guess")
	case strings.Contains(notes, "kept below 1 GB") && (size >= testGiB || s.instances != 1):
		return fail("not kept below 1 GB")
	case tooSmall && (size <= s.size || size > 2*s.size || size > room):
		return fail("raise")
	case tooLarge && (size >= s.size || 2*size < s.size):
		return fail("reduction")
	}
	return ""
}

// heldForSteps reports a reason that says the running chunk and instances do
// not allow the size.
func heldForSteps(warning string) bool {
	return strings.Contains(warning, "do not allow it") ||
		strings.Contains(warning, "after a restart; no innodb_buffer_pool_chunk_size")
}

// restartRequest is the whole of what a warning asks for before a restart: the
// size, chunk size and instances, to persist or to set through the provider.
var restartRequest = regexp.MustCompile(`(?:SET PERSIST_ONLY innodb_buffer_pool_size = (\d+), ` +
	`PERSIST_ONLY innodb_buffer_pool_chunk_size = (\d+), PERSIST_ONLY innodb_buffer_pool_instances = (\d+)|` +
	`set innodb_buffer_pool_size = (\d+), innodb_buffer_pool_chunk_size = (\d+) and ` +
	`innodb_buffer_pool_instances = (\d+) through the provider \(Amazon RDS\)), ` +
	`(turn it ON in the startup options, )?restart, then run again`)

var wantedSize = regexp.MustCompile(`change to ([\d.]+) dropped`)

// followed is what following the advice to its end took.
type followed struct {
	restarts int
	// unmet is the one exception to a restart that brings a size: with nothing
	// found to allow the change, a server that loads no persisted settings is
	// asked to keep what it runs with, and the next run says why it still gets
	// no size.
	unmet bool
	// overshot counts the excused reversals: a size given before any restart
	// went past the target, the server keeping none between, so the advice
	// turns back.
	overshot int
	final    int64 // the pool size the advice ends at
	// fewer is the first restart that names fewer instances than run.
	fewer *restartPoint
}

// restartPoint is a server about to be asked for a restart, what it is told and
// the restarts it was asked for before.
type restartPoint struct {
	s        poolServer
	recs     []recommend.Recommendation
	warnings []string
	before   int
}

// configured is the server restarted with all three settings named, set through
// the provider or persisted; turnOn turns persisted_globals_load on first.
func (s poolServer) configured(size, chunk, instances int64, turnOn bool) poolServer {
	if s.managed {
		// The provider configures them; persisted values are either not there
		// or not loaded.
		s.cfgSize, s.cfgChunk, s.cfgInstances = size, chunk, instances
		s.resetChunk, s.resetInstances = false, false
	} else {
		s.rowSize, s.rowChunk, s.rowInstances, s.resetChunk, s.resetInstances = true, true, true, false, false
		s.persistSize, s.persistChunk, s.persistInst = size, chunk, instances
		if turnOn {
			s.loadOff = false
		}
		if !s.loadOff {
			s.cfgChunk, s.cfgInstances = chunk, instances
		}
	}
	stored := s.cfgSize
	if !s.loadOff && s.rowSize {
		stored = s.persistSize
	}
	return s.start(stored)
}

// keepsInstances reports a restart that names fewer instances than run, though
// settings with the running number lead on to within 5% of the target with no
// more restarts, and that name no fewer instances later either.
func keepsInstances(base rules.Input, f followed, ramMB int64) string {
	at := f.fewer
	s := at.s
	w := wantedSize.FindStringSubmatch(strings.Join(at.warnings, "\n"))
	if w == nil {
		return ""
	}
	mb, _ := strconv.ParseFloat(w[1], 64)
	want := int64(mb * float64(testMiB))
	raise := want > s.size
	if raise {
		want = min(want, s.room(ramMB, at.recs))
	}
	target := int64(max(math.Floor(0.65*float64(ramMB)/128)*128, 128)) * testMiB
	for _, chunk := range []int64{s.chunk, 128 * testMiB, 64 * testMiB, 32 * testMiB, 16 * testMiB, 8 * testMiB} {
		unit := chunk * s.instances
		sizes := []int64{s.size / unit * unit}
		if raise {
			sizes = []int64{up(s.size, unit)}
			if want >= testGiB {
				sizes = append(sizes, up(max(s.size, testGiB+chunk), unit))
			}
		}
		for _, size := range sizes {
			if size <= 0 || size < min(s.size, want) || size > max(s.size, want) {
				continue
			}
			v := s.configured(size, chunk, s.instances, true)
			if v.size != size || v.chunk != chunk || v.instances != s.instances {
				continue
			}
			recs, warnings := poolAdvice(base, v, ramMB, false)
			if poolRec(recs) == nil {
				continue
			}
			g, msg := followAdvice(base, v, ramMB, recs, warnings)
			if msg == "" && !g.unmet && g.fewer == nil && 1+g.restarts <= f.restarts-at.before && max(g.final-target, target-g.final)*20 <= target {
				return fmt.Sprintf("fewer instances named in %q, though %d, %d x %d leads to %d MB",
					at.warnings, size/testMiB, chunk/testMiB, s.instances, g.final/testMiB)
			}
		}
	}
	return ""
}

// followAdvice does what the advice says and nothing else, run after run, until
// no size is given and no restart asked for. A restart must bring the size
// named, and no step may turn a raise into a reduction or the other way round.
// A self-managed server that is asked for a second restart fails; a managed one
// may be asked again.
func followAdvice(base rules.Input, s poolServer, ramMB int64, recs []recommend.Recommendation,
	warnings []string) (f followed, msg string) {
	start := s
	tooSmall, _, _, _ := s.openRange(ramMB, recs)
	changed := false
	fail := func(format string, args ...any) (followed, string) {
		return f, fmt.Sprintf(format, args...) + fmt.Sprintf("; now %+v, started as %+v", s, start)
	}
	target := int64(max(math.Floor(0.65*float64(ramMB)/128)*128, 128)) * testMiB
	past := false
	reverses := func(size int64) bool { return tooSmall && size < s.size || !tooSmall && size > s.size }
	for step := 0; ; step++ {
		if step == 40 {
			return fail("no end to the advice: %q", warnings)
		}
		all := strings.Join(warnings, "\n")
		rec := poolRec(recs)
		restarted := false
		switch {
		case rec != nil:
			mb, err := strconv.ParseFloat(rec.Recommended, 64)
			if err != nil {
				return fail("%v", err)
			}
			size := int64(mb * float64(testMiB))
			if reverses(size) {
				if !past {
					return fail("%d reverses the direction", size)
				}
				f.overshot++
				tooSmall, past = !tooSmall, false
			}
			if f.restarts == 0 && (tooSmall && size > target || !tooSmall && size < target) {
				past = true
			}
			// Set online and kept for the next start.
			s.size, changed = s.online(size), true
			if s.managed {
				s.cfgSize = size
			} else {
				s.rowSize, s.persistSize = true, size
			}
		case strings.Contains(all, "restart, then"):
			m := restartRequest.FindStringSubmatch(all)
			if m == nil {
				return fail("a restart that does not name all three settings: %q", warnings)
			}
			named := m[1:4]
			if s.managed {
				named = m[4:7]
			}
			number := func(i int) int64 {
				v, _ := strconv.ParseInt(named[i], 10, 64)
				return v
			}
			size, chunk, instances := number(0), number(1), number(2)
			if f.restarts++; f.restarts > 1 && !s.managed {
				return fail("a second restart: %q", warnings)
			}
			if reverses(size) {
				if !past {
					return fail("%q reverses the direction", warnings)
				}
				f.overshot++
				tooSmall, past = !tooSmall, false
			}
			if size > max(s.size, s.room(ramMB, recs)) {
				return fail("%q names more than runs and than the budget leaves", warnings)
			}
			if instances < s.instances && f.fewer == nil {
				f.fewer = &restartPoint{s: s, recs: recs, warnings: warnings, before: f.restarts - 1}
			}
			v := s.configured(size, chunk, instances, m[7] != "")
			if !v.managed && v.loadOff {
				return fail("persisted settings are still not loaded: %q", warnings)
			}
			if v.size != size || v.chunk != chunk || v.instances != instances {
				return fail("%q restarts with %d, %d x %d", warnings, v.size, v.chunk, v.instances)
			}
			if w := wantedSize.FindStringSubmatch(all); w != nil {
				mb, _ := strconv.ParseFloat(w[1], 64)
				wanted := int64(mb * float64(testMiB))
				if size < min(s.size, wanted) || size > max(s.size, wanted) {
					return fail("%q names a size outside %d to %d", warnings, s.size, wanted)
				}
			}
			s, changed, restarted = v, false, true
		default:
			f.final = s.size
			return f, ""
		}
		asked, before := warnings, s
		recs, warnings = poolAdvice(base, s, ramMB, changed)
		var pool []string
		for _, w := range warnings {
			if strings.HasPrefix(w, "innodb_buffer_pool_size:") && !strings.Contains(w, "increase dropped") {
				pool = append(pool, w)
			}
		}
		if restarted && poolRec(recs) == nil && len(pool) > 0 {
			// Or what could not be read before the restart still cannot be.
			kept := start.loadOff && !start.managed &&
				(before.chunk == start.chunk && before.instances == start.instances && f.restarts == 1 ||
					(start.unread != 0 || start.rowsUnread) && strings.Contains(strings.Join(pool, "\n"), "could not be read"))
			if !kept {
				return fail("%q, followed, gives %q", asked, pool)
			}
			f.unmet = true
		}
		if msg := checkAdvice(s, ramMB, recs, warnings); msg != "" {
			return fail("%q, followed: %s", asked, msg)
		}
	}
}

// The whole grid takes about five minutes, so a plain run checks one case in
// poolSample, drawn from a fixed seed. Set TP_TUNER_FULL_POOL_GRID=1 to check
// them all.
const poolSample = 15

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
		note               string
	}{
		{name: "P1 8.4 defaults shrink to 1 GB", ramMB: 1536, sizeMB: 1536, want: "1024"},
		{name: "P1 nothing from 1 GB up", old: true, ramMB: 1024, sizeMB: 1024, instances: 4,
			warning: "a running server with more than one innodb_buffer_pool_instances refuses a size below 1 GB"},
		// The rule asks for the target, so that the guardrails say why the
		// size stays below 1 GB.
		{name: "8 configured instances from 640M", old: true, ramMB: 4096, sizeMB: 640, instances: 8, want: "896",
			note: "kept below 1 GB"},
		{name: "P2 chunk cut at startup", old: true, ramMB: 3584, sizeMB: 1536, chunkMB: 256, instances: 8,
			warning: "innodb_buffer_pool_chunk_size cannot be told"},
		{name: "P3 12 instances from 1000M", old: true, ramMB: 4096, sizeMB: 1000, instances: 12,
			warning: "innodb_buffer_pool_instances cannot be told"},
		{name: "P3 grown online", old: true, ramMB: 8192, sizeMB: 1000, instances: 12, online: 2048,
			warning: "innodb_buffer_pool_instances cannot be told"},
		{name: "P4 32 instances", old: true, ramMB: 3200, sizeMB: 1024, instances: 32, want: "2048"},
	} {
		s := poolServer{old: c.old, cpus: 8, toolCPUs: 8, cfgChunk: c.chunkMB * testMiB, cfgInstances: c.instances}.
			start(c.sizeMB * testMiB)
		if c.online > 0 {
			s.size = s.online(c.online * testMiB)
		}
		recs, warnings := poolAdvice(fixture(t), s, c.ramMB, c.online > 0)
		var got string
		if r := poolRec(recs); r != nil {
			got = r.Recommended
		}
		var notes string
		if r := poolRec(recs); r != nil {
			notes = strings.Join(r.Notes, "\n")
		}
		if got != c.want || !strings.Contains(strings.Join(warnings, "\n"), c.warning) || !strings.Contains(notes, c.note) {
			t.Errorf("%s: %q %q, warnings %q", c.name, got, notes, warnings)
		}
		if msg := checkAdvice(s, c.ramMB, recs, warnings); msg != "" {
			t.Errorf("%s: %s", c.name, msg)
		}
	}

	// A running size that is no multiple of the chunk size times the instances,
	// with a budget that ends below the next one.
	uneven := poolServer{old: true, cpus: 8, toolCPUs: 8, loadOff: true, connections: 3800}.start(8704 * testMiB)
	uneven.size = 8704 * testMiB
	recs, warnings := poolAdvice(fixture(t), uneven, 18000, false)
	all := strings.Join(warnings, "\n")
	if msg := checkAdvice(uneven, 18000, recs, warnings); msg != "" || !strings.Contains(all, "increase dropped") ||
		strings.Contains(all, "SET PERSIST") {
		t.Errorf("uneven size: %s %q, room %d MB", msg, warnings, uneven.room(18000, recs)/testMiB)
	}

	base := fixture(t)
	var cases, emitted, coarse, fallbacks, failures, overshot, fewer int
	var restarts [2][4]int // self-managed and managed, by restarts asked for
	full := os.Getenv("TP_TUNER_FULL_POOL_GRID") != ""
	// Apart from the generator of the cases, so that both runs see the same ones.
	sample := rand.New(rand.NewPCG(3, 4))
	check := func(sample *rand.Rand, s poolServer, label string, ramMB int64, grown, follow bool) {
		if !full && sample.IntN(poolSample) != 0 {
			return
		}
		cases++
		recs, warnings := poolAdvice(base, s, ramMB, grown)
		if poolRec(recs) != nil {
			emitted++
		}
		if heldForSteps(strings.Join(warnings, "\n")) {
			coarse++
		}
		msg := checkAdvice(s, ramMB, recs, warnings)
		if msg == "" && follow {
			var f followed
			f, msg = followAdvice(base, s, ramMB, recs, warnings)
			if msg == "" && f.fewer != nil {
				fewer++
				msg = keepsInstances(base, f, ramMB)
			}
			if f.unmet {
				fallbacks++
			}
			overshot += f.overshot
			managed := 0
			if s.managed {
				managed = 1
			}
			restarts[managed][min(f.restarts, 3)]++
		}
		if msg != "" {
			if failures++; failures <= 15 {
				t.Errorf("%s %+v RAM=%d grown=%t: %s", label, s, ramMB, grown, msg)
			}
		}
	}
	rams := []int64{1024, 1536, 2048, 3584, 4096, 8192, 16384, 32768}
	sizes := []int64{96, 128, 512, 640, 1000, 1024, 1280, 1536, 2048, 3072, 4096, 8192, 12288}
	// v.cfgChunk and v.cfgInstances are what the server starts with.
	// Some have a size persisted that the next start would take: smaller or
	// larger than the running one, or one a start does not keep. Drawn apart,
	// so that the other settings of a case do not depend on it.
	pending := rand.New(rand.NewPCG(7, 8))
	// Where persisted settings are not loaded the running size is what a restart
	// is asked to keep, so those servers are checked again with one that is no
	// whole number of chunk size times instances: one chunk short of it, and
	// below one. Sampled apart, so that the other cases stay as they are. Only
	// the first answer is checked from these: followed, a reduction can be named
	// a size past what is asked for, and a raise a second restart.
	oddSample := rand.New(rand.NewPCG(9, 10))
	run := func(v poolServer, sizeMB int64, grown bool, label string, ramMB []int64) {
		// Unrounded, as configured.
		s := v.start(sizeMB * testMiB)
		s.cfgSize = sizeMB * testMiB
		if grown {
			s.size = s.online(max(2*s.size, testGiB))
		}
		if i := pending.IntN(5); i > 0 {
			s.rowSize, s.persistSize = true, []int64{s.size / 2, 2 * s.size, 0, -1}[i-1]
		}
		for _, ram := range ramMB {
			check(sample, s, label, ram, grown, true)
		}
		if !s.loadOff || s.managed {
			return
		}
		// The second as 1920 MB is of 8 chunks of 256 MB.
		for _, size := range []int64{s.size - s.chunk, s.chunk*s.instances - max(s.chunk/2/testMiB, 1)*testMiB} {
			if size <= 0 {
				continue
			}
			u := s
			u.size = size
			for _, ram := range ramMB {
				check(oddSample, u, label+" uneven", ram, grown, false)
			}
		}
	}
	// Settings at their sources, the tool seeing the server's CPUs.
	for _, v := range []poolServer{{old: true, cpus: 8}, {cpus: 4}, {cpus: 8}, {cpus: 64}} {
		v.toolCPUs = int(v.cpus)
		for _, chunk := range []int64{0, 16, 64, 256, 1024} {
			for _, instances := range []int64{0, 1, 2, 4, 8, 12, 16, 32, 64} {
				for _, sizeMB := range sizes {
					for _, grown := range []bool{false, true} {
						v.cfgChunk, v.cfgInstances = chunk*testMiB, instances
						run(v, sizeMB, grown, "known", rams)
					}
				}
			}
		}
	}
	// Some run on a managed service, half of those without loading persisted
	// settings.
	services := rand.New(rand.NewPCG(5, 6))
	manage := func(v *poolServer) {
		if v.managed = services.IntN(3) == 0; v.managed && services.IntN(2) == 0 {
			v.loadOff, v.resetChunk, v.resetInstances = true, false, false
		}
	}
	// The rest is drawn at random, from a fixed seed.
	r := rand.New(rand.NewPCG(1, 2))
	pick := func(v ...int64) int64 { return v[r.IntN(len(v))] }
	chunks := func() int64 { return pick(0, 0, 1, 4, 16, 64, 128, 256, 1024) * testMiB }
	instances := func() int64 { return pick(0, 0, 1, 2, 4, 8, 12, 32, 64) }
	for range 16000 {
		v := poolServer{old: r.IntN(3) == 0, cpus: 1 + r.Int64N(256)}
		if r.IntN(3) == 0 {
			v.cpus = pick(1, 2, 4, 8, 9, 10, 16, 48, 128, 224)
		}
		v.toolCPUs = int(pick(0, 1, 2, 4, 8, 32, v.cpus, v.cpus))
		v.cfgChunk, v.cfgInstances = chunks(), instances()
		if r.IntN(4) == 0 {
			v.cfgReaders = pick(1, 4, 8, 12, 64)
		}
		if r.IntN(8) == 0 {
			v.cfgParallel = pick(1, 4, 8, 16)
		}
		if r.IntN(5) == 0 {
			v.unread = 1 + r.IntN(7)
		}
		sizeMB, grown := sizes[r.IntN(len(sizes))], r.IntN(2) == 0
		if r.IntN(6) == 0 {
			sizeMB, grown = pick(32768, 65536, 102400), r.IntN(4) == 0
		}
		// Persisted rows: applied, pending, 0, or removed by RESET PERSIST.
		switch r.IntN(6) {
		case 0: // applied
			v.rowInstances, v.persistInst = true, v.cfgInstances
			if v.cfgChunk != 0 {
				v.rowChunk, v.persistChunk = true, v.cfgChunk
			}
		case 1: // pending
			if r.IntN(2) == 0 {
				v.rowInstances, v.persistInst = true, pick(-1, 0, 0, 1, 4, 8, 12, 100)
			} else {
				v.rowChunk, v.persistChunk = true, pick(0, 1, testMiB, 64*testMiB, 128*testMiB, 200000000, 256*testMiB)
			}
		case 2: // reset
			v.resetInstances, v.underInstances = r.IntN(2) == 0, instances()
			v.resetChunk, v.underChunk = !v.resetInstances, chunks()
		}
		v.rowsUnread = r.IntN(12) == 0
		v.loadOff = r.IntN(10) == 0
		if v.loadOff {
			v.resetInstances, v.resetChunk = false, false
		}
		if r.IntN(3) == 0 {
			v.connections, v.peak = pick(10, 151, 600, 1000), pick(5, 140, 900)
			v.memory = r.IntN(4) == 0
		}
		ram := rams
		if sizeMB > 16384 {
			ram = []int64{32768, 65536, 131072, 196608, 262144, 524288, 786432, 1048576}
		}
		manage(&v)
		run(v, sizeMB, grown, "random", ram)
	}
	// Every page size, with chunks small enough for a resize to lose some.
	for range 6000 {
		v := poolServer{old: r.IntN(2) == 0, cpus: pick(2, 8, 48)}
		v.toolCPUs = int(v.cpus)
		v.page, v.pageUnread = pick(4, 8, 16, 32, 64)<<10, r.IntN(8) == 0
		v.cfgChunk, v.cfgInstances = (1+r.Int64N(16))*testMiB, pick(0, 1, 1, 2, 8, 64)
		if r.IntN(2) == 0 {
			v.rowChunk, v.persistChunk = true, v.cfgChunk
			v.rowInstances, v.persistInst = v.cfgInstances != 0, v.cfgInstances
		}
		// Around as many chunks as a chunk has pages, and far past it.
		bound := v.cfgChunk / v.pageSize() * (v.cfgChunk / testMiB)
		sizeMB := max(pick(bound/4, bound/2, bound-v.cfgChunk/testMiB, bound, 2*bound, 4096, 16384, 65536), 128)
		ram := []int64{sizeMB * 3 / 2, sizeMB * 4, 1048576}
		if r.IntN(3) == 0 {
			ram = []int64{sizeMB, sizeMB * 3, sizeMB * 8}
		}
		manage(&v)
		run(v, sizeMB, r.IntN(4) == 0, "pages", ram)
	}
	t.Logf("%d cases, %d sizes emitted, %d held for coarse steps, %d kept as running and still held, %d failures",
		cases, emitted, coarse, fallbacks, failures)
	t.Logf("by restarts asked for (0, 1, 2, more): self-managed %v, managed %v; %d reversals excused; "+
		"%d name fewer instances, none where the running number would do",
		restarts[0], restarts[1], overshot, fewer)
	if failures > 0 || emitted < 1000 || coarse < 100 {
		t.Errorf("%d failures, %d sizes emitted, %d held for coarse steps", failures, emitted, coarse)
	}
}

// Servers with instances, chunk and thread counts at their defaults must not
// lose advice: where a size in the range is kept whatever the CPUs, among the
// counts that fit what the server reports, one is given. Left out, as sizes
// held back on purpose: 8.4 with 128 to 255 CPUs, and 8.4 with fewer than 8
// CPUs and a pool grown online from a size 128 MB does not divide.
func TestBufferPoolKeepsAdviceAtDefaults(t *testing.T) {
	base := fixture(t)
	var due, lost int
	check := func(s poolServer, ramMB, startMB int64) {
		recs, warnings := poolAdvice(base, s, ramMB, s.size != s.start(startMB*testMiB).size)
		tooSmall, tooLarge, low, high := s.openRange(ramMB, recs)
		if !tooSmall && !tooLarge {
			return
		}
		seen := s.cpusSeen()
		kept := func(size int64) bool {
			return s.requested(size) == size && !slices.ContainsFunc(seen, func(cpus int64) bool {
				v := s
				v.cpus = cpus
				return v.restart(size) != size
			})
		}
		for size := up(low, s.chunk*s.instances); size <= high; size += s.chunk * s.instances {
			if !kept(size) {
				continue
			}
			if due++; poolRec(recs) == nil {
				if lost++; lost <= 10 {
					t.Errorf("%+v RAM=%d start=%d: %d MB would do; %q", s, ramMB, startMB, size/testMiB, warnings)
				}
			}
			return
		}
	}
	for _, v := range []poolServer{{old: true, cpus: 8}, {cpus: 1}, {cpus: 4}, {cpus: 7}, {cpus: 8}, {cpus: 9},
		{cpus: 10}, {cpus: 16}, {cpus: 24}, {cpus: 40}, {cpus: 48}, {cpus: 96}, {cpus: 127}, {cpus: 256}, {cpus: 264},
		{cpus: 512}} {
		v.toolCPUs = int(v.cpus)
		for _, sizeMB := range []int64{100, 128, 512, 1000, 1024, 1280, 1536, 2048, 3072, 4096, 8192, 12288, 65536, 1048576, 1572864} {
			for _, grown := range []bool{false, true} {
				s := v.start(sizeMB * testMiB)
				if grown {
					s.size = s.online(max(2*s.size, testGiB))
					if !v.old && v.cpus < 8 && sizeMB%128 != 0 {
						continue
					}
				}
				for _, ram := range []int64{1024, 1536, 2048, 3584, 4096, 8192, 16384, 32768, 131072, 524288, 2097152, 4194304} {
					check(s, ram, sizeMB)
				}
			}
		}
	}
	t.Logf("%d runs with a size to give, %d without one", due, lost)
	if lost > 0 || due < 500 {
		t.Errorf("%d runs with a size to give, %d without one", due, lost)
	}
}

// A managed server that does not load persisted settings is advised like a
// configured one, by the rule as much as by the guardrails.
func TestBufferPoolManagedNotLoaded(t *testing.T) {
	base := fixture(t)
	var given int
	for _, old := range []bool{true, false} {
		for _, sizeMB := range []int64{128, 640, 1024, 2048, 4096, 12288} {
			for _, ram := range []int64{1024, 2048, 4096, 16384, 65536} {
				plain := poolServer{old: old, cpus: 8, toolCPUs: 8}.start(sizeMB * testMiB)
				managed := plain
				managed.managed, managed.loadOff = true, true
				managed.rowInstances, managed.persistInst = true, 100
				size := func(s poolServer) string {
					recs, _ := poolAdvice(base, s, ram, false)
					if r := poolRec(recs); r != nil {
						return r.Recommended
					}
					return ""
				}
				want := size(plain)
				if want != "" {
					given++
				}
				if got := size(managed); got != want {
					t.Errorf("8.0 %t, %d MB on %d MB: %q, want %q", old, sizeMB, ram, got, want)
				}
			}
		}
	}
	if given < 20 {
		t.Errorf("%d sizes given", given)
	}
}
