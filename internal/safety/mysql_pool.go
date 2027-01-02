// SPDX-License-Identifier: FSL-1.1-ALv2

package safety

import (
	"errors"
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
	// MySQLPoolShown is what innodb_buffer_pool_size reads when the pool does
	// not hold that; the setting then has the size held, and MySQLPoolHeld the
	// bytes. MySQLPoolUnverified says why the size read could not be checked.
	MySQLPoolShown      = poolKnob + ".shown"
	MySQLPoolHeld       = poolKnob + ".held"
	MySQLPoolUnverified = poolKnob + ".unverified"
	// MySQLAgesUnreadable holds why the times settings were changed at could
	// not be read.
	MySQLAgesUnreadable = "variables_info.unreadable"
	MySQLManagedService = "managed_service" // the adapter's name for the service, if any

	poolChunk         = 128 << 20 // innodb_buffer_pool_chunk_size by default
	poolOneInstance   = 1 << 30   // below it a server starts with one instance
	poolChunkStep     = 1 << 20   // what a cut chunk size is rounded up to
	poolLeastChunk    = 1 << 20   // a start raises a smaller chunk to this
	poolMostInstances = 64        // innodb_buffer_pool_instances goes from 1 to this
	poolPage          = 64 << 10  // the largest innodb_page_size, assumed if unread

	lossNote = "right after the online change the server may show up to a few chunks less until the next restart"
)

// MySQLPoolTarget is the buffer pool size in MB that the rules aim for on a
// host with ram MB of memory.
func MySQLPoolTarget(ram float64) float64 { return max(math.Floor(0.65*ram/128)*128, 128) }

// MySQLPool models how MySQL 8.0 and 8.4 size the buffer pool.
//
// Set online, the size is rounded up to a multiple of the running chunk size
// times the running number of instances. With more than one instance a size
// below 1 GB is refused and the pool stays as it is.
// The resize can then end below that size until the next restart: each chunk
// can lose a page, and a whole chunk goes once the lost pages add up to one.
// No loss was seen with at most as many chunks as a chunk has pages. Beyond
// that a size is given only with chunks of 128 MB or more, where the loss is
// below 0.1% and a note says so.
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
//
// A managed service stores settings in its own configuration. Its customers are
// told to set them through it, and where its servers do not load persisted
// settings, those are left out of what the next start takes. Where they do, a
// persisted pool setting beats the provider's, so no size is given.
//
// A restart that is asked for names the size, chunk size and number of
// instances, so that it depends on nothing hidden.
type MySQLPool struct {
	Version string
	Setting func(name string) string // server variables, in bytes where they are sizes
}

func mysqlPool(c Context) MySQLPool {
	return MySQLPool{Version: c.Version, Setting: func(name string) string {
		if name == MySQLManagedService {
			return c.ManagedService
		}
		return c.Current[name].Value
	}}
}

func (p MySQLPool) number(name string, fallback int64) int64 {
	if v, err := strconv.ParseInt(p.Setting(name), 10, 64); err == nil && v > 0 {
		return v
	}
	return fallback
}

func (p MySQLPool) size() int64      { return p.number(poolKnob, 0) }
func (p MySQLPool) chunk() int64     { return p.number(chunkVariable, poolChunk) }
func (p MySQLPool) instances() int64 { return p.number(instancesVariable, 1) }
func (p MySQLPool) from84() bool     { return knobs.CompareVersion(p.Version, "8.4") >= 0 }

func (p MySQLPool) loadsPersisted() bool { return p.Setting("persisted_globals_load") != "OFF" }

// persisted is the value the next start takes from mysqld-auto.cnf, applied
// already or not. A start that does not load persisted settings takes none. A
// number too large for an int64 counts as the largest one.
func (p MySQLPool) persisted(name string) (int64, bool) {
	if !p.loadsPersisted() {
		return 0, false
	}
	v, err := strconv.ParseInt(p.Setting(name+MySQLPersisted), 10, 64)
	return v, err == nil || errors.Is(err, strconv.ErrRange)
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

// atStart is the pool size of a server started with these settings.
func (p MySQLPool) atStart(size, chunk, instances, quarter int64) int64 {
	size, _, _ = p.started(size, chunk, instances, quarter)
	return size
}

// started is the pool size, chunk size and number of instances of a server
// started with these settings. Zero instances means that they were not
// configured; quarter is a quarter of the CPUs the server sees, which only 8.4
// then uses.
func (p MySQLPool) started(size, chunk, instances, quarter int64) (int64, int64, int64) {
	switch {
	case size < poolOneInstance:
		instances = 1
	case instances > 0:
	case !p.from84():
		instances = 8
	default:
		instances = max(min(size/chunk/2, quarter, 64), 1)
	}
	if chunk > size/instances { // chunk*instances may overflow
		chunk = roundUp(roundUp(size, instances)/instances, poolChunkStep)
	}
	return roundUp(size, chunk*instances), chunk, instances
}

// startKeeps reports whether a server started with these settings runs with
// them as they are.
func (p MySQLPool) startKeeps(size, chunk, instances int64) bool {
	if size <= 0 {
		return false
	}
	s, c, n := p.started(size, chunk, instances, 0)
	return s == size && c == chunk && n == instances
}

// bound is the size with as many running chunks as one of them has pages. Above
// it the server may keep less than a size set online. A float, as huge chunks
// overflow an int64.
func (p MySQLPool) bound() float64 {
	chunk := p.chunk()
	return float64(chunk/p.number("innodb_page_size", poolPage)) * float64(chunk)
}

// keptOnline reports whether size bytes set online stay the size, or close
// enough to it with chunks of the default size and up.
func (p MySQLPool) keptOnline(size int64) bool {
	return p.setOnline(size) == size && (p.chunk() >= poolChunk || float64(size) <= p.bound())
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

// blocked says why no size at all can be given with these settings, or nothing,
// and whether a restart with all three settings named puts that right.
func (p MySQLPool) blocked() (cause string, restart bool) {
	service := p.Setting(MySQLManagedService)
	// On a managed service that stops nothing: it does not use SET PERSIST.
	if !p.loadsPersisted() && service == "" {
		return "the server ignores persisted settings at startup because persisted_globals_load is OFF, so a size " +
			"set with SET PERSIST would not survive a restart", true
	}
	if p.unreadable() {
		return "what the next start takes could not be read (performance_schema.variables_info and " +
			"persisted_variables): make both readable to the tp-tuner user and run again", false
	}
	for _, name := range []string{poolKnob, chunkVariable, instancesVariable} {
		if _, ok := p.persisted(name); ok && service != "" {
			return fmt.Sprintf("persisted settings override what is set through the provider (%s): the provider "+
				"must remove the persisted %s, %s and %s, then run again", service, poolKnob, chunkVariable,
				instancesVariable), false
		}
	}
	// The server changes these at startup, and crashes on some of them.
	if v, ok := p.persisted(instancesVariable); ok && (v < 1 || v > poolMostInstances) {
		return fmt.Sprintf("%s = %d is persisted, which a start does not take as it is", instancesVariable, v), true
	}
	if v, ok := p.persisted(chunkVariable); ok && v < poolLeastChunk {
		return fmt.Sprintf("%s = %d is persisted, below 1 MB", chunkVariable, v), true
	}
	return "", false
}

// cpusOpen reports that configured thread counts leave open how many instances
// 8.4 takes by default at the next start.
func (p MySQLPool) cpusOpen() bool {
	instances, _ := p.next(instancesVariable, p.instances())
	low, high := p.quarters()
	return p.from84() && instances == 0 && low < high &&
		(p.Setting(MySQLReadIOSource) != "COMPILED" || p.Setting(MySQLParallelSource) != "COMPILED")
}

// keptAtStart reports whether a restart gives a pool of exactly size bytes,
// for every configuration that fits what the server reports.
func (p MySQLPool) keptAtStart(size int64) bool {
	instances, toldInstances := p.next(instancesVariable, p.instances())
	chunk, toldChunk := p.next(chunkVariable, p.chunk())
	if !toldInstances || !toldChunk || p.InstancesUnknown(float64(size)) {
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
	for c := first; ; c += poolChunkStep {
		for q := low; q <= high; q++ {
			if p.atStart(size, c, instances, q) != size {
				return false
			}
		}
		// A persisted chunk size can be the largest int64.
		if last-c < poolChunkStep {
			break
		}
	}
	return true
}

// fit searches from want for a size that can be set online and is still the
// size after a restart.
func (p MySQLPool) fit(want float64, step int64) float64 {
	if cause, _ := p.blocked(); cause != "" {
		return 0
	}
	// No size past the bound passes, so a search down starts there.
	if step < 0 && p.chunk() < poolChunk {
		want = min(want, p.bound())
	}
	// The running server rounds to a multiple of this.
	unit := p.chunk() * p.instances()
	k := int64(math.Floor(want / float64(unit)))
	if step > 0 {
		k = int64(math.Ceil(want / float64(unit)))
	}
	// Far enough for one instance with a chunk of an odd number of MB now and
	// 64 instances of 128 MB at the next start, which meet every 64*128 steps.
	for i := 0; i < 64*128 && k > 0; i, k = i+1, k+step {
		if p.keptOnline(k*unit) && p.keptAtStart(k*unit) {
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
// of RAM, to the next size the server keeps above want. Where no size from that
// floor up is kept at all, there is none.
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
		case above == 0 || fitted < current/2 || p.chunkUnknown() || p.instancesAmbiguous() || p.cpusOpen():
			return 0
		}
	}
	return fitted
}

// restarted is the pool after a restart with all three settings persisted, or,
// on a managed service, configured: the next run then sees only what the server
// runs with. The server must take them as they are.
func (p MySQLPool) restarted(size, chunk, instances int64) MySQLPool {
	set := map[string]string{"persisted_globals_load": "ON"}
	for name, v := range map[string]int64{poolKnob: size, chunkVariable: chunk, instancesVariable: instances} {
		set[name] = strconv.FormatInt(v, 10)
		set[name+MySQLPersisted], set[name+".source"] = set[name], "PERSISTED"
		if p.Setting(MySQLManagedService) != "" {
			set[name+MySQLPersisted], set[name+".source"] = "", "COMMAND_LINE"
		}
	}
	return p.with(set)
}

// with is the pool reporting these settings in place of its own.
func (p MySQLPool) with(set map[string]string) MySQLPool {
	return MySQLPool{Version: p.Version, Setting: func(name string) string {
		if v, ok := set[name]; ok {
			return v
		}
		return p.Setting(name)
	}}
}

// setTo is the pool after its size was set online.
func (p MySQLPool) setTo(size int64) MySQLPool {
	return p.with(map[string]string{poolKnob: strconv.FormatInt(size, 10), MySQLSizeSource: "DYNAMIC"})
}

// rounded is the running size in whole units, rounded up for a raise to want
// bytes and down for a reduction.
func (p MySQLPool) rounded(unit int64, want float64) int64 {
	if want > float64(p.size()) {
		return roundUp(p.size(), unit)
	}
	return p.size() / unit * unit
}

// allowing is the size, chunk size and number of instances to restart with so
// that the next run is given a size for want: above the size running now for a
// raise and below it for a reduction, since a restart that only leads back to
// it is for nothing. The size is the running one, rounded towards want to what
// the other two keep, and never past it; a raise from 1 GB up also tries the
// smallest such size at which one instance is no longer ambiguous, the only way
// there for a managed service.
// What the restart can name is ranked by where the advice ends after it, and by
// how much of the server's layout it keeps, in this order:
//   - an end from which no further change is due, before one short of that;
//   - an end closer to the goal, in steps of 5% of it (a capped change is done
//     anywhere from half of RAM to the goal, or from it to 80% of RAM);
//   - more instances, so the running number first;
//   - a size within 12% of the running one;
//   - at most 1000 chunks;
//   - the running chunk size, then larger chunks;
//   - the smaller change of the running size.
//
// The goal is want, but a want at the 2x cap on a change is not the end: the
// advice then goes on to the target of the buffer pool rule. A raise goes to
// room at most after the restart, and names no size past limit.
func (p MySQLPool) allowing(want, limit, ram, room float64) (size, chunk, instances int64, ok bool) {
	running := p.size()
	raise := want > float64(running)
	// The advice ends at goal. Any end from low to high is as good as it.
	goal, low, high := want, want, want
	target := MySQLPoolTarget(ram/(1<<20)) * (1 << 20)
	switch {
	case raise && want >= 2*float64(running):
		goal = max(want, min(target, room))
		low, high = max(want, min(ram/2, goal)), goal
	// The rule rounded its target down to the running multiple: the next run
	// asks for the target again.
	case !raise && want < target && target < float64(running):
		goal, high = target, target
	// The cap rounds half of an odd number of MB up.
	case !raise && want < float64(running)/2+poolChunkStep:
		goal = min(want, target)
		low, high = goal, min(want, max(0.8*ram, goal))
	}
	// No further change is due from half of RAM up for a raise, and from 80% of
	// it down for a reduction.
	due := min(goal, ram/2)
	if !raise {
		due = max(goal, 0.8*ram)
	}
	// onwards reports a size further towards the goal than x.
	onwards := func(next, x float64) bool { return next > 0 && next != x && (next > x) == raise }
	// wanted is what a run asks for with x running.
	wanted := func(x float64) float64 {
		if raise {
			return max(want, min(2*x, goal))
		}
		return goal
	}
	// A rank orders what can be named, the smaller first.
	var best []float64
	try := func(s, c, n int64) {
		if s <= 0 || float64(s) < min(float64(running), want) || float64(s) > max(float64(running), limit) {
			return
		}
		change := math.Abs(float64(s - running))
		// The first two places are for the end, at their best until it is known.
		rank := []float64{0, 0, -float64(n), flag(change > 0.12*float64(running)), flag(s/c > 1000),
			flag(c != p.chunk()), -float64(c), change}
		if ok && slices.Compare(rank, best) >= 0 {
			return // cannot rank higher, and choose is slow
		}
		if s2, c2, n2 := p.started(s, c, n, 0); s2 != s || c2 != c || n2 != n {
			return
		}
		after := p.restarted(s, c, n)
		// Another size than the running one that needs no further change is the
		// end. Otherwise the next run has to be given a size, and the runs after it
		// set theirs online.
		got := float64(s)
		if s == running || onwards(due, got) {
			if got = after.choose(got, wanted(got), ram); !onwards(got, float64(running)) {
				return
			}
		}
		for onwards(due, got) {
			next := after.setTo(int64(got)).choose(got, wanted(got), ram)
			if !onwards(next, got) {
				break
			}
			got = next
		}
		if !onwards(got, float64(running)) {
			return
		}
		// Under the memory budget a restart for one step of 5% or less would be
		// followed by others for ever smaller ones.
		if raise && goal >= room && got-float64(running) <= 0.05*goal {
			return
		}
		rank[0], rank[1] = flag(onwards(due, got)), max(math.Ceil(max(low-got, got-high, 0)/(0.05*goal))-1, 0)
		if !ok || slices.Compare(rank, best) < 0 {
			size, chunk, instances, ok, best = s, c, n, true, rank
		}
	}
	candidate := func(c, n int64) {
		try(p.rounded(c*n, want), c, n)
		if raise && want >= poolOneInstance {
			try(roundUp(max(running, poolOneInstance+c), c*n), c, n)
		}
	}
	candidate(p.chunk(), p.instances())
	for n := p.instances(); n > 0; n /= 2 {
		for c := int64(poolChunk); c >= 8<<20; c /= 2 {
			candidate(c, n)
		}
	}
	return size, chunk, instances, ok
}

func flag(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

// advice words the request to configure a pool. It names all three settings,
// so that the restart depends on nothing hidden.
func (p MySQLPool) advice(size, chunk, instances int64, before string) string {
	format, through := "SET PERSIST_ONLY %s = %d, PERSIST_ONLY %s = %d, PERSIST_ONLY %s = %d%s", ""
	if service := p.Setting(MySQLManagedService); service != "" {
		format, through = "set %s = %d, %s = %d and %s = %d%s", " through the provider ("+service+")"
	}
	return fmt.Sprintf(format, poolKnob, size, chunkVariable, chunk, instancesVariable, instances, through) +
		", " + before + "restart, then run again"
}

// unknown says what about the running server or its next start holds back a
// change from current to want bytes, or nothing.
func (p MySQLPool) unknown(current, want float64) string {
	for _, name := range []string{chunkVariable, instancesVariable} {
		if _, told := p.next(name, 0); !told {
			removed := " was removed from the persisted settings"
			if p.Setting(MySQLManagedService) == "" {
				removed += " (RESET PERSIST)"
			}
			return name + removed + ", so its value at the next start is unknown"
		}
	}
	if want < poolOneInstance && p.instances() > 1 {
		return "a running server with more than one " + instancesVariable + " refuses a size below 1 GB"
	}
	var unknown []string
	if p.chunkUnknown() {
		unknown = append(unknown, chunkVariable)
	}
	largest := max(current, want)
	instances, _ := p.next(instancesVariable, p.instances())
	low, high := p.quarters()
	if p.InstancesUnknown(largest) || largest >= poolOneInstance && p.from84() && instances == 0 && low < high {
		unknown = append(unknown, instancesVariable)
	}
	if len(unknown) > 0 {
		return "the next start's " + strings.Join(unknown, " and ") + " cannot be told from what the server reports"
	}
	return ""
}

// unheld says that no size can be given for a pool that does not hold what the
// variable reads, or nothing. Every size here is worked out from the size held,
// and persisting one would make a resize that failed permanent. An open rollback
// comes first: it refuses a pool that has had another size persisted since.
func (p MySQLPool) unheld() string {
	shown := p.number(MySQLPoolShown, 0)
	if shown == 0 {
		return ""
	}
	than := "more"
	if p.number(MySQLPoolHeld, 0) < shown {
		than = "less"
	}
	return "the pool holds " + than + " than the server shows, so no size can be given yet: if a rollback is " +
		"still open, finish it first (where it cannot resize the pool, set a size between the applied and the earlier " +
		"one, other than the one shown, with SET GLOBAL and run the rollback again); otherwise restart the server, or " +
		"set another size with SET GLOBAL, which is temporary and not one to persist, then run again"
}

// held says why a change from current to want bytes may have no size, as far
// as the settings tell, and what to do about it. No size named for a restart
// raises the pool past room, what the memory budget leaves it now; the runs
// after it have later. Empty means that only the budget stands in the way.
//
// Where persisted settings are not loaded and no restart is found that leads
// further, the one asked for keeps the running size, in whole chunks and
// instances. A raise that this would round above both the running size and what
// is left to it has only the budget in the way. A reduction that it would round
// to a layout no start keeps, such as a size of zero, names no size.
//
// A pool that does not hold what the variable reads is named no size at all.
func (p MySQLPool) held(current, want, ram, room, later float64) string {
	wanted, limit := want, want
	if want > current {
		// No restart is for a raise there is no room for.
		if room <= current {
			return ""
		}
		wanted, limit = min(want, later), min(want, room)
	}
	cause, restart := p.blocked()
	if cause == "" {
		cause = p.unknown(current, limit)
	} else if !restart {
		return cause
	}
	size, chunk, instances, ok := p.allowing(wanted, limit, ram, later)
	if !p.loadsPersisted() && p.Setting(MySQLManagedService) == "" {
		if !ok {
			chunk, instances = p.chunk(), p.instances()
			size = p.rounded(chunk*instances, limit)
			if float64(size) > max(float64(p.size()), limit) {
				return ""
			}
		}
		if why := p.unheld(); why != "" {
			return why
		}
		const turnOn = "turn it ON in the startup options, "
		request := turnOn + "restart, then run again"
		// What allowing found is kept at a start; the fallback may not be.
		if ok || p.startKeeps(size, chunk, instances) {
			request = p.advice(size, chunk, instances, turnOn)
		}
		return cause + ": " + request +
			"; that restart also loads every other setting in performance_schema.persisted_variables, " +
			"so check those first"
	}
	if !ok && limit < want {
		if _, _, _, unbounded := p.allowing(want, want, ram, math.Inf(1)); unbounded {
			return ""
		}
	}
	if why := p.unheld(); why != "" {
		return why
	}
	if !ok {
		none := "no " + chunkVariable + " and " + instancesVariable + " were found that allow it"
		if cause != "" {
			none = cause + "; " + none
		}
		return none
	}
	if cause == "" {
		cause = "the " + chunkVariable + " and " + instancesVariable +
			" the server runs with or would start with do not allow it"
	}
	return cause + ": " + p.advice(size, chunk, instances, "")
}

// guardMySQLPoolSize moves a buffer pool recommendation to a size the server
// keeps, or takes it out and returns what says why, given the room the memory
// budget leaves the pool, as held takes it. That is empty when only the budget
// stands in the way.
func guardMySQLPoolSize(recs []recommend.Recommendation, c Context) ([]recommend.Recommendation, func(room, later float64) string) {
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
	ram := float64(c.Host.RAMBytes)
	fitted := pool.choose(current, want, ram)
	if fitted <= 0 {
		recommended := recs[i].Recommended
		return slices.Delete(recs, i, i+1), func(room, later float64) string {
			why := pool.held(current, want, ram, room, later)
			if why == "" {
				return ""
			}
			return fmt.Sprintf("%s: change to %s dropped, no size within this run's limits is certain to be kept "+
				"both when set online and after a restart; %s", poolKnob, recommended, why)
		}
	}
	if fitted != want {
		recs[i].Recommended = recommend.FormatNumber(fitted / float64(unit))
	}
	if fitted < poolOneInstance && pool.InstancesUnknown(want) {
		recs[i].Notes = append(recs[i].Notes, "kept below 1 GB: a pool that starts from 1 GB up takes the "+
			"configured "+instancesVariable+", which cannot be read back while one instance is running")
	}
	switch {
	case fitted > pool.bound():
		recs[i].Notes = append(recs[i].Notes, lossNote)
	case fitted > want:
		recs[i].Notes = append(recs[i].Notes, fmt.Sprintf(
			"the next size the server keeps, both set online and after a restart, above %d MB", int64(want)>>20))
	case fitted < want:
		recs[i].Notes = append(recs[i].Notes, "rounded to a size the server keeps, both set online and after a restart")
	}
	return recs, nil
}
