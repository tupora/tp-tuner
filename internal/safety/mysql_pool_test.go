// SPDX-License-Identifier: FSL-1.1-ALv2

package safety

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"testing"

	"github.com/tupora/tp-tuner/internal/recommend"
)

// poolContext is a server that reports these buffer pool settings, sizes in MB.
func poolContext(t *testing.T, version string, ramMB, sizeMB, chunkMB, instances int, sources ...string) Context {
	t.Helper()
	c := mysqlContext(t)
	c.Version = version
	c.Host.RAMBytes = int64(ramMB) << 20
	for name, v := range map[string]int{
		"innodb_buffer_pool_size": sizeMB << 20, "innodb_buffer_pool_chunk_size": chunkMB << 20,
		"innodb_buffer_pool_instances": instances,
	} {
		c.Current[name] = Setting{Value: strconv.Itoa(v)}
	}
	c.Current["innodb_buffer_pool_size"] = Setting{Value: strconv.Itoa(sizeMB << 20), Unit: "B"}
	c.Current["innodb_page_size"] = Setting{Value: "16384"}
	for i, name := range []string{MySQLSizeSource, MySQLChunkSource, MySQLInstancesSource} {
		c.Current[name] = Setting{Value: sources[i]}
	}
	return c
}

func guardPool(c Context, current, proposed int) ([]recommend.Recommendation, []string) {
	out, held := guardMySQLPoolSize([]recommend.Recommendation{
		rec("innodb_buffer_pool_size", strconv.Itoa(current), strconv.Itoa(proposed), "MB")}, c)
	if held == nil {
		return out, nil
	}
	// Without a memory budget.
	return out, []string{held(math.Inf(1), math.Inf(1))}
}

const (
	file     = "COMMAND_LINE"
	compiled = "COMPILED"
)

// P1: with more than one instance the server refuses a size below 1 GB online.
func TestMySQLPoolNoOnlineReductionBelow1GB(t *testing.T) {
	for _, version := range []string{"8.0.46", "8.4.13"} {
		c := poolContext(t, version, 1536, 1536, 128, 2, file, compiled, file)
		if out, warnings := guardPool(c, 1536, 768); len(out) != 1 || out[0].Recommended != "1024" {
			t.Errorf("%s: %+v %v", version, out, warnings)
		}
		// Nothing from 1 GB up is below the current size.
		c = poolContext(t, version, 1024, 1024, 128, 4, file, compiled, file)
		out, warnings := guardPool(c, 1024, 640)
		if len(out) != 0 || !contains(warnings, refusesBelow1GB) {
			t.Errorf("%s: %+v %v", version, out, warnings)
		}
		// One instance can shrink below 1 GB.
		c = poolContext(t, version, 1024, 1024, 128, 1, file, compiled, compiled)
		if out, warnings := guardPool(c, 1024, 640); len(out) != 1 || out[0].Recommended != "640" {
			t.Errorf("%s: %+v %v", version, out, warnings)
		}
	}
}

var refusesBelow1GB = "a running server with more than one innodb_buffer_pool_instances refuses a size below " +
	"1 GB: " + persist(1024, 128, 1)

const notAllowed = "the innodb_buffer_pool_chunk_size and innodb_buffer_pool_instances the server runs with or " +
	"would start with do not allow it: "

// persist and provider are the two requests to restart with a pool size, chunk
// size and number of instances, sizes in MB.
func persist(size, chunk, instances int) string {
	return fmt.Sprintf("SET PERSIST_ONLY innodb_buffer_pool_size = %d, PERSIST_ONLY innodb_buffer_pool_chunk_size = %d, "+
		"PERSIST_ONLY innodb_buffer_pool_instances = %d, restart, then run again", size<<20, chunk<<20, instances)
}

func provider(size, chunk, instances int) string {
	return fmt.Sprintf("set innodb_buffer_pool_size = %d, innodb_buffer_pool_chunk_size = %d and "+
		"innodb_buffer_pool_instances = %d through the provider (Amazon RDS), restart, then run again",
		size<<20, chunk<<20, instances)
}

// offReason is the whole reason on a server that loads no persisted settings.
func offReason(request string) string {
	request = strings.Replace(request, "restart, then", "turn it ON in the startup options, restart, then", 1)
	return "the server ignores persisted settings at startup because persisted_globals_load is OFF, so a size set " +
		"with SET PERSIST would not survive a restart: " + request + "; that restart also loads every other setting " +
		"in performance_schema.persisted_variables, so check those first"
}

// P2: a configured chunk size can show the value startup cut it to.
func TestMySQLPoolConfiguredChunkMayBeCut(t *testing.T) {
	for _, c := range []struct {
		name                   string
		size, chunk, instances int
		source                 string
		raise                  bool
	}{
		// chunk_size=256M shows 192M; a restart with 3072M gives 4096M.
		{name: "cut at startup", size: 1536, chunk: 192, instances: 8, source: file},
		{name: "set online since", size: 2048, chunk: 128, instances: 8, source: "DYNAMIC"},
		// Startup larger than chunk times instances: the chunk is as configured.
		{name: "not cut", size: 1280, chunk: 128, instances: 1, source: file, raise: true},
	} {
		ctx := poolContext(t, "8.0.46", 3584, c.size, c.chunk, c.instances, c.source, file, file)
		out, warnings := guardPool(ctx, c.size, 2*c.size)
		if c.raise != (len(out) == 1) || c.raise == contains(warnings, "innodb_buffer_pool_chunk_size cannot be told") {
			t.Errorf("%s: %+v %v", c.name, out, warnings)
		}
	}
}

// P3: the instance count comes from the size before rounding, and stays 1 when
// the pool grows online.
func TestMySQLPoolInstancesAmbiguousAbove1GB(t *testing.T) {
	for _, c := range []struct {
		name   string
		size   int
		source string
	}{
		{"1000M rounded up to 1024M", 1024, file},
		{"grown online", 2048, "DYNAMIC"},
	} {
		ctx := poolContext(t, "8.0.46", 8192, c.size, 128, 1, c.source, compiled, file)
		out, warnings := guardPool(ctx, c.size, 2*c.size)
		if len(out) != 0 || !contains(warnings, "innodb_buffer_pool_instances") || !contains(warnings, "cannot be told") {
			t.Errorf("%s: %+v %v", c.name, out, warnings)
		}
	}
	// Started well above 1 GB: the one instance is the configured number.
	ctx := poolContext(t, "8.0.46", 8192, 2048, 128, 1, file, compiled, file)
	if out, warnings := guardPool(ctx, 2048, 4096); len(out) != 1 || out[0].Recommended != "4096" || len(warnings) != 0 {
		t.Errorf("healthy: %+v %v", out, warnings)
	}
}

// P4: startup cuts the chunk when the product exceeds the size, so such sizes
// are kept.
func TestMySQLPoolSizeKeptByCutChunk(t *testing.T) {
	ctx := poolContext(t, "8.0.46", 3072, 1024, 32, 32, file, compiled, file)
	if out, warnings := guardPool(ctx, 1024, 2048); len(out) != 1 || out[0].Recommended != "2048" || len(warnings) != 0 {
		t.Errorf("%+v %v", out, warnings)
	}
}

// The model against sizes read from 8.0 and 8.4 servers, in MB and bytes.
func TestMySQLPoolModelAtStart(t *testing.T) {
	for _, c := range []struct {
		sizeMB, chunkMB, instances int
		want                       int64
	}{
		{1536, 256, 8, 1610612736}, {3072, 256, 8, 4294967296}, {1000, 128, 12, 1073741824},
		{2048, 128, 12, 3221225472}, {2048, 128, 32, 2147483648}, {1280, 128, 12, 1346371584},
		{1025, 128, 24, 1082130432}, {1100, 128, 64, 1207959552}, {2000, 128, 7, 2818572288},
		{96, 128, 0, 100663296},
	} {
		p := MySQLPool{Version: "8.0.46", Setting: func(string) string { return "" }}
		if got := p.atStart(int64(c.sizeMB)<<20, int64(c.chunkMB)<<20, int64(c.instances), 2); got != c.want {
			t.Errorf("%+v: got %d", c, got)
		}
	}
}

// threads adds the thread counts 8.4 derives from the CPUs, at their defaults.
func threads(c Context, readers, parallel int) Context {
	for name, v := range map[string]int{"innodb_read_io_threads": readers, "innodb_parallel_read_threads": parallel} {
		c.Current[name] = Setting{Value: strconv.Itoa(v)}
		c.Current[name+".source"] = Setting{Value: compiled}
	}
	return c
}

func notes(recs []recommend.Recommendation) []string {
	if len(recs) != 1 {
		return nil
	}
	return recs[0].Notes
}

// Q1: the server counts the host's CPUs, whatever a container is limited to;
// its thread counts show them.
func TestMySQLPoolServerCPUs(t *testing.T) {
	for _, c := range []struct {
		name              string
		readers, parallel int
		want              string
	}{
		// Up to 9 CPUs: 1 or 2 instances, so multiples of 256 MB.
		{"8 CPUs", 4, 4, "1536"},
		// 16 CPUs: 4 instances, multiples of 512 MB.
		{"16 CPUs", 8, 4, "1536"},
		// 24 CPUs: 6 instances, multiples of 768 MB.
		{"24 CPUs", 12, 4, "1536"},
		// 40 CPUs: 10 instances, or the 6 that 1536 MB has chunks for.
		{"40 CPUs", 20, 5, "1536"},
	} {
		ctx := threads(poolContext(t, "8.4.13", 4096, 896, 128, 1, file, compiled, compiled), c.readers, c.parallel)
		if out, warnings := guardPool(ctx, 896, 1664); len(out) != 1 || out[0].Recommended != c.want {
			t.Errorf("%s: %+v %v", c.name, out, warnings)
		}
	}
	// Configured read threads say nothing, and a parallel count of 4 only that
	// there are at most 39 CPUs.
	ctx := threads(poolContext(t, "8.4.13", 4096, 896, 128, 1, file, compiled, compiled), 4, 4)
	ctx.Current[MySQLReadIOSource] = Setting{Value: file}
	if out, warnings := guardPool(ctx, 896, 1664); len(out) != 0 ||
		!contains(warnings, "next start's innodb_buffer_pool_instances cannot be told") {
		t.Errorf("configured: %+v %v", out, warnings)
	}
}

// R1: a persisted value is what the next start takes, pending or applied.
func TestMySQLPoolPersistedValues(t *testing.T) {
	const instances, chunk = "innodb_buffer_pool_instances", "innodb_buffer_pool_chunk_size"
	for _, c := range []struct {
		name                           string
		version                        string
		size, chunk, running, proposed int
		settings                       map[string]string
		want, warning                  string
	}{
		// A pending 4 makes 512 MB steps.
		{"pending", "8.0.46", 1024, 128, 2, 1792, map[string]string{instances + MySQLPersisted: "4"}, "1536", ""},
		// A pending default is 8 instances on 8.0: 1536 MB would become 2048.
		// SET PERSIST_ONLY innodb_buffer_pool_instances = DEFAULT stores 0.
		{"pending default", "8.0.46", 1024, 128, 2, 2048, map[string]string{instances + MySQLPersisted: "0"}, "",
			"innodb_buffer_pool_instances = 0 is persisted"},
		{"applied", "8.0.46", 1520, 190, 4, 3040, map[string]string{
			chunk + MySQLPersisted: "200000000", instances + MySQLPersisted: "4",
			MySQLChunkSource: "PERSISTED", MySQLInstancesSource: "PERSISTED"}, "3040", ""},
		// Below 1 GB one instance runs whatever is persisted: nothing is unknown.
		{"below 1 GB", "8.0.46", 512, 128, 1, 1024, map[string]string{
			instances + MySQLPersisted: "8", MySQLInstancesSource: "PERSISTED"}, "1024", ""},
		{"not loaded", "8.0.46", 1024, 128, 2, 1792, map[string]string{
			instances + MySQLPersisted: "4", "persisted_globals_load": "OFF"}, "", "persisted_globals_load is OFF"},
		{"reset", "8.0.46", 1024, 128, 2, 2048,
			map[string]string{MySQLInstancesSource: "PERSISTED"}, "", "RESET PERSIST), so its value at the next start"},
		{"rows unread", "8.0.46", 1024, 128, 2, 1792,
			map[string]string{MySQLPersistedRead: ""}, "", "could not be read"},
		{"8.4 crashes on 0", "8.4.13", 1024, 128, 2, 2048,
			map[string]string{instances + MySQLPersisted: "0"}, "", "innodb_buffer_pool_instances = 0 is persisted"},
	} {
		ctx := poolContext(t, c.version, 8192, c.size, c.chunk, c.running, file, compiled, compiled)
		if c.running > 1 {
			ctx.Current[MySQLInstancesSource] = Setting{Value: file}
		}
		for name, v := range c.settings {
			ctx.Current[name] = Setting{Value: v}
		}
		out, warnings := guardPool(ctx, c.size, c.proposed)
		var got string
		if len(out) == 1 {
			got = out[0].Recommended
		}
		if got != c.want || c.warning != "" && !contains(warnings, c.warning) || c.warning == "" && len(warnings) != 0 {
			t.Errorf("%s: %q %q", c.name, got, warnings)
		}
	}
}

// R2: each piece of CPU evidence counts, whatever the others.
func TestMySQLPoolCPUEvidence(t *testing.T) {
	// 48 CPUs with configured read threads: the parallel ones say 12 or 13.
	ctx := threads(poolContext(t, "8.4.13", 16384, 1024, 128, 4, file, compiled, compiled), 8, 6)
	ctx.Current[MySQLReadIOSource] = Setting{Value: file}
	if out, warnings := guardPool(ctx, 1024, 4096); len(out) != 1 || out[0].Recommended != "3072" {
		t.Errorf("parallel threads: %+v %v", out, warnings)
	}
	// 32 instances are far fewer than half of 512 chunks: a quarter of the
	// CPUs is 32 exactly, though 64 read threads only say 32 or more.
	ctx = threads(poolContext(t, "8.4.13", 524288, 65536, 128, 32, file, compiled, compiled), 64, 16)
	ctx.Current[MySQLParallelSource] = Setting{Value: file}
	if out, warnings := guardPool(ctx, 65536, 131072); len(out) != 1 || out[0].Recommended != "131072" {
		t.Errorf("instances: %+v %v", out, warnings)
	}
	// Set online, the running number only bounds it from below.
	ctx.Current[MySQLSizeSource] = Setting{Value: "DYNAMIC"}
	if low, high := mysqlPool(ctx).quarters(); low != 32 || high != 64 {
		t.Errorf("quarters = %d to %d", low, high)
	}
}

// R3: a chunk that startup cannot have cut is as configured.
func TestMySQLPoolChunkNeverCut(t *testing.T) {
	for name, ctx := range map[string]Context{
		"8.4 default instances": poolContext(t, "8.4.13", 16384, 2048, 128, 4, "DYNAMIC", file, compiled),
		"product below 1 GB":    poolContext(t, "8.0.46", 16384, 2048, 64, 8, "DYNAMIC", file, file),
		"8.4 from 1 GB up":      poolContext(t, "8.4.13", 16384, 2048, 512, 4, "DYNAMIC", file, compiled),
	} {
		if out, warnings := guardPool(threads(ctx, 8, 4), 2048, 4096); len(out) != 1 || out[0].Recommended != "4096" {
			t.Errorf("%s: %+v %v", name, out, warnings)
		}
	}
}

// Q3: the reason given is the one that applies, with a next step.
func TestMySQLPoolWithheldReasons(t *testing.T) {
	finer := func(size, chunk, instances int) []string {
		return []string{"; " + notAllowed + persist(size, chunk, instances)}
	}
	for _, c := range []struct {
		name              string
		ctx               Context
		current, proposed int
		want              []string
	}{
		{"steps of 8 GB", poolContext(t, "8.0.46", 8192, 8192, 1024, 8, file, compiled, file), 8192, 5248,
			finer(8192, 128, 8)},
		{"100 MB pool", poolContext(t, "8.0.46", 4096, 100, 100, 1, file, compiled, compiled), 100, 128,
			finer(112, 16, 1)},
		{"steps of 4 GB", poolContext(t, "8.0.46", 4096, 4096, 64, 64, file, compiled, file), 4096, 2560,
			finer(4096, 8, 64)},
		{"below 1 GB, unknown chunk", poolContext(t, "8.0.46", 1024, 1024, 128, 8, file, file, file), 1024, 640,
			[]string{refusesBelow1GB}},
		{"unknown chunk", poolContext(t, "8.0.46", 4096, 1536, 192, 8, file, file, file), 1536, 3072,
			[]string{"next start's innodb_buffer_pool_chunk_size cannot be told"}},
		// 8.4 with 128 CPUs or more: the 1 GB refusal, not the instance count.
		{"below 1 GB, unknown CPUs", threads(poolContext(t, "8.4.13", 1024, 1024, 128, 8, file, compiled, compiled), 64, 16),
			1024, 640, []string{refusesBelow1GB}},
		// The CPUs are certain, or the change stays below 1 GB: the instance
		// count is not what holds these back.
		{"CPUs known", threads(poolContext(t, "8.4.13", 8192, 4096, 1024, 4, file, file, compiled), 8, 4), 4096, 2560,
			finer(4096, 128, 4)},
		{"below 1 GB on 8.4", threads(poolContext(t, "8.4.13", 4096, 100, 100, 1, file, compiled, compiled), 4, 4), 100, 128,
			finer(112, 16, 1)},
		{"instances", poolContext(t, "8.0.46", 4096, 1024, 128, 1, file, compiled, file), 1024, 2048,
			[]string{"next start's innodb_buffer_pool_instances cannot be told",
				persist(1024, 128, 1)}},
		// The next start takes 128 MB chunks, not the running ones.
		{"default chunk next", poolContext(t, "8.0.46", 4096, 96, 96, 1, file, compiled, compiled), 96, 192,
			[]string{"; " + notAllowed + persist(96, 96, 1)}},
	} {
		out, warnings := guardPool(c.ctx, c.current, c.proposed)
		if len(out) != 0 || len(warnings) != 1 {
			t.Errorf("%s: %+v %q", c.name, out, warnings)
		}
		for _, want := range c.want {
			if !contains(warnings, want) {
				t.Errorf("%s: no %q in %q", c.name, want, warnings)
			}
		}
	}
}

// Q4: an unknown must not take a reduction below half of RAM.
func TestMySQLPoolUnknownDoesNotOverCut(t *testing.T) {
	for _, size := range []int{1792, 1920} {
		ctx := poolContext(t, "8.0.46", 2048, size, 128, 1, "DYNAMIC", compiled, file)
		out, warnings := guardPool(ctx, size, 1280)
		if len(out) != 0 || !contains(warnings, "the next start's innodb_buffer_pool_instances cannot be told from "+
			"what the server reports: "+persist(size, 128, 1)) {
			t.Errorf("%d: %+v %v", size, out, warnings)
		}
	}
}

// Q5: with an unread source no size is given, whatever it would have been.
func TestMySQLPoolMissingSources(t *testing.T) {
	for _, c := range []struct {
		name              string
		ctx               Context
		current, proposed int
	}{
		{"instances may be default", poolContext(t, "8.0.46", 8192, 2048, 128, 4, file, compiled, ""), 2048, 3584},
		{"instances may be configured", poolContext(t, "8.0.46", 8192, 1536, 128, 12, file, compiled, ""), 1536, 2560},
		{"chunk may be default", poolContext(t, "8.0.46", 1024, 384, 64, 1, file, "", compiled), 384, 576},
		{"chunk may be configured", poolContext(t, "8.0.46", 8192, 1024, 128, 8, file, "", compiled), 1024, 2048},
		{"size", poolContext(t, "8.0.46", 8192, 1024, 128, 8, "", compiled, compiled), 1024, 2048},
	} {
		if out, warnings := guardPool(c.ctx, c.current, c.proposed); len(out) != 0 || len(warnings) != 1 ||
			!contains(warnings, "could not be read") || !contains(warnings, "make both readable") {
			t.Errorf("%s: %+v %q", c.name, out, warnings)
		}
	}
}

// With 64 read threads there are 32 CPU quarters or more; the parallel read
// threads say which.
func TestMySQLPoolParallelThreadsNarrowCPUs(t *testing.T) {
	// 200 CPUs: 50 instances from 12800 MB.
	ctx := threads(poolContext(t, "8.4.13", 32768, 6400, 128, 25, file, compiled, compiled), 64, 25)
	if out, warnings := guardPool(ctx, 6400, 12800); len(out) != 1 || out[0].Recommended != "12800" {
		t.Errorf("%+v %v", out, warnings)
	}
}

// R4: nothing is named for a restart that the rest of the report could take
// away, and the budget's own reason stands.
func TestMySQLPoolSettledWithTheReport(t *testing.T) {
	pool := func(current, proposed string) recommend.Recommendation {
		return rec("innodb_buffer_pool_size", current, proposed, "MB")
	}
	// 32 instances grow by 1 GB, past the budget.
	ctx := poolContext(t, "8.0.46", 4096, 1024, 32, 32, file, compiled, file)
	ctx.RAMRatio = 0.445
	out, warnings := guardMemoryMySQL([]recommend.Recommendation{pool("1024", "2048"),
		rec("max_connections", "151", "300", "")}, ctx)
	if len(out) != 1 || !contains(warnings, "innodb_buffer_pool_size: increase dropped to keep memory within") ||
		contains(warnings, "after a restart") {
		t.Errorf("over budget: %+v %v", out, warnings)
	}
}

// R6: the way to set a setting is SET PERSIST_ONLY, which overrides the files
// and the command line, unless persisted values are not loaded.
func TestMySQLPoolRestartHint(t *testing.T) {
	const statement = "SET PERSIST_ONLY innodb_buffer_pool_size = 117440512, " +
		"PERSIST_ONLY innodb_buffer_pool_chunk_size = 16777216, PERSIST_ONLY innodb_buffer_pool_instances = 1"
	ctx := poolContext(t, "8.0.46", 4096, 100, 100, 1, file, compiled, compiled)
	_, warnings := guardPool(ctx, 100, 128)
	if !contains(warnings, statement+", restart, then run again") || contains(warnings, "my.cnf") {
		t.Errorf("%v", warnings)
	}
	ctx.Current["persisted_globals_load"] = Setting{Value: "OFF"}
	_, warnings = guardPool(ctx, 100, 128)
	if !contains(warnings, "persisted_globals_load is OFF") ||
		!contains(warnings, statement+", turn it ON in the startup options, restart, then run again; that restart "+
			"also loads every other setting in performance_schema.persisted_variables, so check those first") {
		t.Errorf("not loaded: %v", warnings)
	}
}

// A pool that does not hold what the variable reads is advised from the size it
// holds. Persisting that size would make a failed resize permanent, so no size
// to restart with is named for it.
func TestMySQLPoolNoRestartSizeForAPoolNotHeld(t *testing.T) {
	const less = "the pool holds less than the server shows, so no size can be given yet: if a rollback is " +
		"still open, finish it first (where it cannot resize the pool, set a size between the applied and the earlier " +
		"one, other than the one shown, with SET GLOBAL and run the rollback again); otherwise restart the server, or " +
		"set another size with SET GLOBAL, which is temporary and not one to persist, then run again"
	// shown says what the server shows, and held is the size it holds, in MB.
	shown := func(c Context, shownMB, heldMB int) Context {
		c.Current[MySQLPoolShown] = Setting{Value: strconv.Itoa(shownMB << 20), Unit: "B"}
		c.Current[MySQLPoolHeld] = Setting{Value: strconv.Itoa(heldMB << 20), Unit: "B"}
		return c
	}
	for _, version := range []string{"8.0.46", "8.4.13"} {
		for _, c := range []struct{ ram, shown, held, proposed, chunk, instances int }{
			{1536, 768, 480, 998, 32, 1}, {2048, 768, 480, 998, 32, 1}, {32768, 8192, 5120, 10240, 128, 8},
		} {
			for name, set := range map[string][2]string{
				"self-managed": {},
				"managed":      {MySQLManagedService, "Amazon RDS"},
				"not loaded":   {"persisted_globals_load", "OFF"},
			} {
				name = fmt.Sprintf("%s %v %s", version, c, name)
				ctx := poolContext(t, version, c.ram, c.held, c.chunk, c.instances, "DYNAMIC", file, compiled)
				if set[0] != "" {
					ctx.Current[set[0]] = Setting{Value: set[1]}
				}
				ctx.ManagedService = ctx.Current[MySQLManagedService].Value
				// Without the shown size a restart with the size is asked for.
				size := fmt.Sprintf("innodb_buffer_pool_size = %d, ", c.held<<20)
				if _, warnings := guardPool(ctx, c.held, c.proposed); !contains(warnings, size) {
					t.Errorf("%s: %q", name, warnings)
				}
				heldFor(t, name, shown(ctx, c.shown, c.held), c.held, c.proposed, less)
			}
		}
	}

	ctx := shown(poolContext(t, "8.4.13", 1536, 480, 32, 1, "DYNAMIC", file, compiled), 256, 480)
	heldFor(t, "holds more", ctx, 480, 998, strings.Replace(less, "holds less", "holds more", 1))
	// Only the budget stands in the way.
	if why := mysqlPool(ctx).held(480<<20, 998<<20, 1536<<20, 480<<20, 480<<20); why != "" {
		t.Errorf("no room: %q", why)
	}
	// What the user has to fix, and names no size, is still said.
	delete(ctx.Current, MySQLPersistedRead)
	if _, warnings := guardPool(ctx, 480, 998); !contains(warnings, "make both readable to the tp-tuner user") {
		t.Errorf("unreadable: %q", warnings)
	}
}

// R7: rather than below half of RAM, the next size above the target.
func TestMySQLPoolNextSizeAboveTarget(t *testing.T) {
	ctx := poolContext(t, "8.0.46", 1100, 1024, 256, 1, file, file, compiled)
	if out, warnings := guardPool(ctx, 1024, 640); len(out) != 1 || out[0].Recommended != "768" ||
		!contains(notes(out), "above 640 MB") {
		t.Errorf("%+v %v", out, warnings)
	}
}

// heldFor fails unless the change is dropped with exactly this reason.
func heldFor(t *testing.T, name string, c Context, current, proposed int, reason string) {
	t.Helper()
	out, warnings := guardPool(c, current, proposed)
	if len(out) != 0 || len(warnings) != 1 || !strings.HasSuffix(warnings[0], "after a restart; "+reason) {
		t.Errorf("%s: %+v %q", name, out, warnings)
	}
}

// A SET PERSIST is lost at a restart that does not load persisted settings.
func TestMySQLPoolPersistedSettingsNotLoaded(t *testing.T) {
	for _, version := range []string{"8.0.46", "8.4.13"} {
		for _, c := range []struct{ size, proposed int }{{512, 1024}, {4096, 2048}} {
			ctx := threads(poolContext(t, version, 8192, c.size, 128, 1, file, compiled, compiled), 4, 4)
			if out, _ := guardPool(ctx, c.size, c.proposed); len(out) != 1 {
				t.Fatalf("%s %d: nothing to hold back", version, c.size)
			}
			ctx.Current["persisted_globals_load"] = Setting{Value: "OFF"}
			heldFor(t, version, ctx, c.size, c.proposed, offReason(persist(c.size, 128, 1)))
		}
	}
}

// A size set online is certain with at most as many chunks as a chunk has
// pages. Past that only chunks of 128 MB or more are given a size, with a note.
func TestMySQLPoolOnlineBound(t *testing.T) {
	const none = "no innodb_buffer_pool_chunk_size and innodb_buffer_pool_instances were found that allow it"
	for _, version := range []string{"8.0.46", "8.4.13"} {
		for _, c := range []struct {
			page             string // empty when the server did not report it
			chunk, instances int
			bound            int // in MB, the largest size with no more chunks than pages
		}{
			{"16384", 8, 1, 4096}, {"16384", 9, 1, 5184}, {"16384", 11, 1, 7744}, {"16384", 8, 2, 4096},
			{"65536", 8, 1, 1024}, {"65536", 16, 4, 4096}, {"4096", 4, 1, 4096}, {"32768", 16, 1, 8192}, {"", 8, 1, 1024},
		} {
			name := fmt.Sprintf("%s page %q chunk %d x %d", version, c.page, c.chunk, c.instances)
			contextAt := func(size int) Context {
				ctx := poolContext(t, version, 4*c.bound, size, c.chunk, c.instances, file, file, file)
				ctx.Current["innodb_page_size"] = Setting{Value: c.page}
				ctx.Current[chunkVariable+MySQLPersisted] = Setting{Value: strconv.Itoa(c.chunk << 20)}
				ctx.Current[instancesVariable+MySQLPersisted] = Setting{Value: strconv.Itoa(c.instances)}
				return threads(ctx, 4, 4)
			}
			step := c.chunk * c.instances
			start := max(c.bound/2/step*step, 1024)
			if start >= c.bound {
				start = c.bound - step
			}
			for _, proposed := range []int{c.bound, c.bound + step} {
				out, warnings := guardPool(contextAt(start), start, proposed)
				if len(out) != 1 || out[0].Recommended != strconv.Itoa(c.bound) {
					t.Errorf("%s to %d: %+v %q", name, proposed, out, warnings)
				}
			}
			if out, warnings := guardPool(contextAt(c.bound), c.bound, c.bound+step); len(out) != 0 || len(warnings) != 1 {
				t.Errorf("%s one step past: %+v %q", name, out, warnings)
			}
		}
		// Past the bound with chunks too small for the note: the default chunk
		// is named, unless no chunk and instances would do.
		ctx := poolContext(t, version, 16384, 4096, 8, 1, file, file, file)
		ctx.Current[instancesVariable+MySQLPersisted] = Setting{Value: "1"}
		ctx = threads(ctx, 4, 4)
		heldFor(t, version, ctx, 4096, 4224, notAllowed+persist(4096, 128, 1))
		heldFor(t, version, ctx, 4096, 4097, none)

		// Chunks of 128 MB and up are given sizes past the bound, 1 TB with
		// 16 KB pages, with a note in place of the one that the size is kept.
		for _, c := range []struct {
			chunk, proposed int
			want            string
			note            bool
		}{{128, 1048576, "1048576", false}, {128, 1048704, "1048704", true}, {127, 1048704, "", false},
			{256, 4194304, "4194304", false}, {256, 4194560, "4194560", true}} {
			size := c.proposed / 2 / c.chunk * c.chunk
			ctx := poolContext(t, version, 4*c.proposed, size, c.chunk, 1, file, file, file)
			ctx.Current[instancesVariable+MySQLPersisted] = Setting{Value: "1"}
			out, warnings := guardPool(threads(ctx, 4, 4), size, c.proposed)
			if c.want == "" {
				if len(out) != 1 || out[0].Recommended != "1032256" {
					t.Errorf("%s chunk %d: %+v %q", version, c.chunk, out, warnings)
				}
				continue
			}
			got := strings.Join(notes(out), "; ")
			if len(out) != 1 || out[0].Recommended != c.want ||
				strings.Contains(got, "a few chunks less until the next restart") != c.note ||
				c.note && strings.Contains(got, "a size the server keeps") {
				t.Errorf("%s chunk %d to %d: %+v %q", version, c.chunk, c.proposed, out, warnings)
			}
		}
	}
}

// A size set online would be lost by the restart, so it is named.
func TestMySQLPoolSetOnlineOnly(t *testing.T) {
	for _, c := range []struct{ name, source, persisted string }{
		{"set globally", "DYNAMIC", ""},
		{"persisted at another size", "DYNAMIC", "134217728"},
		{"persisted online", "DYNAMIC", "4294967296"},
		// A resize that ended below what SET PERSIST stored.
		{"persisted above", "DYNAMIC", "4303355904"},
		// SET PERSIST_ONLY stores the size as given, which a start rounds up.
		{"persisted between chunks", "DYNAMIC", "4288675840"},
		{"configured", file, ""},
	} {
		ctx := poolContext(t, "8.0.46", 16384, 4096, 8, 1, c.source, file, file)
		ctx.Current[chunkVariable+MySQLPersisted] = Setting{Value: "8388608"}
		if c.persisted != "" {
			ctx.Current[poolKnob+MySQLPersisted] = Setting{Value: c.persisted}
		}
		ctx.Current[instancesVariable+MySQLPersisted] = Setting{Value: "1"}
		heldFor(t, c.name, ctx, 4096, 4224, notAllowed+persist(4096, 128, 1))
		// Nothing to restart for.
		if _, warnings := guardPool(ctx, 4096, 4097); len(warnings) != 1 || strings.Contains(warnings[0], "restart, then") {
			t.Errorf("%s, none found: %q", c.name, warnings)
		}
	}
}

// The server changes these persisted values at startup, or crashes on them.
func TestMySQLPoolPersistedOutOfRange(t *testing.T) {
	instances := func(v int) string {
		return fmt.Sprintf("innodb_buffer_pool_instances = %d is persisted, which a start does not take as it is", v)
	}
	chunk := func(v int) string {
		return fmt.Sprintf("innodb_buffer_pool_chunk_size = %d is persisted, below 1 MB", v)
	}
	for _, version := range []string{"8.0.46", "8.4.13"} {
		// Also below 1 GB, where 8.4 starts whatever is persisted.
		for _, size := range []struct{ current, proposed int }{{256, 512}, {2048, 4096}} {
			for _, c := range []struct {
				name, value, reason string
			}{
				{instancesVariable, "-1", instances(-1)},
				{instancesVariable, "0", instances(0)},
				{instancesVariable, "65", instances(65)},
				{instancesVariable, "100", instances(100)},
				{chunkVariable, "0", chunk(0)},
				{chunkVariable, "1048575", chunk(1048575)},
				{chunkVariable, "1048576", ""},
				{chunkVariable, "8388607", ""},
				{instancesVariable, "1", ""},
				{instancesVariable, "64", ""},
				{chunkVariable, "8388608", ""},
			} {
				ctx := threads(poolContext(t, version, 65536, size.current, 128, 1, file, compiled, compiled), 4, 4)
				ctx.Current[c.name+MySQLPersisted] = Setting{Value: c.value}
				if c.reason != "" {
					heldFor(t, version+" "+c.value, ctx, size.current, size.proposed, c.reason+": "+persist(size.current, 128, 1))
				} else if _, warnings := guardPool(ctx, size.current, size.proposed); contains(warnings, "is persisted") {
					t.Errorf("%s %s = %s: %q", version, c.name, c.value, warnings)
				}
			}
		}
	}
}

// Each bound on a quarter of the CPUs, from what gives it.
func TestMySQLPoolQuarters(t *testing.T) {
	for _, c := range []struct {
		name                   string
		readers, parallel      int // zero for a configured count, which says nothing
		size, chunk, instances int
		source                 string // of the size
		low, high              int64
	}{
		{"up to 9 CPUs", 4, 4, 896, 128, 1, file, 1, 2},
		{"16 CPUs", 8, 4, 896, 128, 1, file, 4, 4},
		{"parallel 4 alone", 0, 4, 896, 128, 1, file, 1, 9},
		{"parallel 5 alone", 0, 5, 896, 128, 1, file, 10, 11},
		{"parallel 6 alone", 0, 6, 896, 128, 1, file, 12, 13},
		{"128 CPUs", 64, 16, 896, 128, 1, file, 32, 33},
		{"320 CPUs", 64, 40, 896, 128, 1, file, 64, 64},
		{"nothing", 0, 0, 896, 128, 1, file, 1, 64},
		{"two instances of up to 9 CPUs", 4, 4, 1024, 128, 2, file, 2, 2},
		// Instances bound the quarter from below, and from above once the
		// pool had more than twice their number of chunks to spare.
		{"4 chunks to spare", 0, 0, 1536, 128, 4, file, 4, 64},
		{"6 chunks to spare", 0, 0, 2048, 128, 4, file, 4, 4},
		{"set online", 0, 0, 2048, 128, 4, "DYNAMIC", 4, 64},
		{"one instance below 1 GB", 0, 0, 1000, 128, 1, file, 1, 64},
		{"one instance well above", 0, 0, 2048, 128, 1, file, 1, 1},
		{"one instance, 1 GB chunk", 0, 0, 3072, 1024, 1, file, 1, 64},
	} {
		ctx := threads(poolContext(t, "8.4.13", 65536, c.size, c.chunk, c.instances, c.source, compiled, compiled),
			c.readers, c.parallel)
		if c.readers == 0 {
			ctx.Current[MySQLReadIOSource] = Setting{Value: file}
		}
		if c.parallel == 0 {
			ctx.Current[MySQLParallelSource] = Setting{Value: file}
		}
		if low, high := mysqlPool(ctx).quarters(); low != c.low || high != c.high {
			t.Errorf("%s: %d to %d, want %d to %d", c.name, low, high, c.low, c.high)
		}
	}
}

// Where the server keeps no size from the floor of a reduction up, it gets
// none, and a deeper cut takes every setting to be known.
func TestMySQLPoolDeeperCut(t *testing.T) {
	// Configured read threads leave the CPUs open: 896M grown to 1792M.
	open := threads(poolContext(t, "8.4.13", 2048, 1792, 128, 1, "DYNAMIC", compiled, compiled), 8, 4)
	open.Current[MySQLReadIOSource] = Setting{Value: file}
	if out, warnings := guardPool(open, 1792, 1280); len(out) != 0 || len(warnings) != 1 {
		t.Errorf("open CPU range: %+v %q", out, warnings)
	}
	// Fewer than half of RAM, sizes in MB: fitted is the largest kept size at
	// most want, and a size from the floor up is looked for first.
	for _, c := range []struct {
		name, version          string
		size, chunk, instances int
		sources                [3]string // size, chunk, instances
		persisted              map[string]string
		ram, want              int
		fitted, chosen         float64
	}{
		// A size from the floor up is kept, above the current one.
		{"all known", "8.0.46", 4096, 256, 2, [3]string{"DYNAMIC", file, compiled}, nil, 4796, 3072, 2048, 2048},
		{"unknown chunk", "8.0.46", 2048, 512, 2, [3]string{"DYNAMIC", file, compiled}, nil, 2549, 1536, 1024, 0},
		{"unknown instances", "8.4.13", 512, 256, 1, [3]string{file, file, file}, nil, 597, 384, 256, 0},
		// Nothing from the floor up is kept at all.
		{"nothing above", "8.4.13", 2784, 8, 12, [3]string{"DYNAMIC", compiled, compiled},
			map[string]string{chunkVariable: "268435456"}, 3319, 2048, 1536, 0},
	} {
		ctx := threads(poolContext(t, c.version, c.ram, c.size, c.chunk, c.instances, c.sources[:]...), 4, 4)
		for name, v := range c.persisted {
			ctx.Current[name+MySQLPersisted] = Setting{Value: v}
		}
		pool := mysqlPool(ctx)
		mb := func(v int) float64 { return float64(v) * (1 << 20) }
		fitted := pool.Floor(mb(c.want)) / (1 << 20)
		if got := pool.choose(mb(c.size), mb(c.want), mb(c.ram)) / (1 << 20); fitted != c.fitted || got != c.chosen {
			t.Errorf("%s: fitted %v chosen %v, want %v and %v", c.name, fitted, got, c.fitted, c.chosen)
		}
	}
}

// A running chunk of an odd number of MB meets 64 instances of 128 MB only
// every 64*128 steps.
func TestMySQLPoolSearchReach(t *testing.T) {
	ctx := poolContext(t, "8.0.46", 4194304, 900, 129, 1, file, file, compiled)
	ctx.Current[instancesVariable+MySQLPersisted] = Setting{Value: "64"}
	ctx.Current[chunkVariable+MySQLPersisted] = Setting{Value: "134217728"}
	if got := mysqlPool(ctx).Floor((2*1056768 - 1) << 20); got != 1056768<<20 {
		t.Errorf("floor = %v MB", got/(1<<20))
	}
}

// A search down starts at the bound, however far above it the target is: here
// 25600 chunks of 100 MB, 24400 steps below the target.
func TestMySQLPoolSearchStartsAtBound(t *testing.T) {
	ctx := poolContext(t, "8.0.46", 8388608, 900, 100, 1, file, file, compiled)
	ctx.Current["innodb_page_size"] = Setting{Value: "4096"}
	ctx.Current[instancesVariable+MySQLPersisted] = Setting{Value: "1"}
	ctx.Current[chunkVariable+MySQLPersisted] = Setting{Value: "104857600"}
	if got := mysqlPool(ctx).Floor(5000000 << 20); got != 2560000<<20 {
		t.Errorf("floor = %v MB", got/(1<<20))
	}
}

// The settings named keep the instances if any chunk size does with them, and
// go down to chunks of 8 MB.
func TestMySQLPoolSettingsNamed(t *testing.T) {
	for _, c := range []struct {
		size, proposed, instances int
		persisted                 int // size in MB, the running one being set online; zero for neither
		chunk, want               int // chunk in MB
	}{
		{1024, 1032, 1, 0, 8, 1},
		{2048, 2080, 8, 0, 8, 4},
		// A larger persisted size changes nothing: the size is named.
		{1024, 1032, 1, 4096, 8, 1},
	} {
		ctx := poolContext(t, "8.0.46", 16384, c.size, 128, c.instances, file, file, file)
		if c.persisted > 0 {
			ctx.Current[MySQLSizeSource] = Setting{Value: "DYNAMIC"}
			ctx.Current[MySQLChunkSource] = Setting{Value: compiled}
			ctx.Current[poolKnob+MySQLPersisted] = Setting{Value: strconv.Itoa(c.persisted << 20)}
		}
		ctx.Current[instancesVariable+MySQLPersisted] = Setting{Value: strconv.Itoa(c.instances)}
		heldFor(t, strconv.Itoa(c.proposed), ctx, c.size, c.proposed, notAllowed+persist(c.size, c.chunk, c.want))
	}
}

// Where the budget has no room for any raise, it says so: nothing done about
// the pool would help.
func TestMySQLPoolNoBudgetRoom(t *testing.T) {
	raise := func(ramMB int) ([]recommend.Recommendation, []string) {
		ctx := poolContext(t, "8.0.46", ramMB, 1024, 128, 8, file, compiled, compiled)
		return guardMemoryMySQL([]recommend.Recommendation{rec("innodb_buffer_pool_size", "1024", "1280", "MB")}, ctx)
	}
	out, warnings := raise(1536)
	if len(out) != 0 || len(warnings) == 0 ||
		warnings[0] != "innodb_buffer_pool_size: increase dropped to keep memory within 0.75 of RAM"+
			"; max_connections times the session buffers takes 283 MB" ||
		strings.Count(strings.Join(warnings, "\n"), "innodb_buffer_pool_size:") != 1 {
		t.Errorf("no room: %+v %q", out, warnings)
	}
	// With room, the pool's own reason stands.
	if out, warnings = raise(16384); len(out) != 0 || !contains(warnings, "do not allow it") {
		t.Errorf("room: %+v %q", out, warnings)
	}
}

// A dropped increase names what else fills the budget: the memory of the
// connections and, with TempTable, temptable_max_ram.
func TestMySQLPoolDroppedNamesTheOtherParts(t *testing.T) {
	const dropped = "innodb_buffer_pool_size: increase dropped to keep memory within 0.75 of RAM"
	// A default server: 151 connections of 1.875 MB and 1 GB of temptable_max_ram.
	for name, c := range map[string]struct {
		engine         string
		maxConnections string // proposed
		kept           int    // recommendations left
		want           string
	}{
		"TempTable": {"TempTable", "151", 0,
			dropped + "; max_connections times the session buffers takes 283 MB and temptable_max_ram 1024 MB"},
		// The amounts are those left after max_connections gave way too.
		"a connection raise": {"TempTable", "300", 1,
			dropped + "; max_connections times the session buffers takes 382 MB and temptable_max_ram 1024 MB"},
		"MEMORY": {"MEMORY", "151", 0,
			dropped + "; max_connections times the session buffers and in-memory temporary tables takes 2699 MB"},
	} {
		ctx := poolContext(t, "8.0.46", 2048, 128, 128, 1, compiled, compiled, compiled)
		for knob, v := range map[string]int{"sort_buffer_size": 256 << 10, "join_buffer_size": 256 << 10,
			"read_buffer_size": 128 << 10, "read_rnd_buffer_size": 256 << 10, "thread_stack": 1 << 20,
			"temptable_max_ram": 1 << 30, "tmp_table_size": 16 << 20, "max_heap_table_size": 16 << 20} {
			ctx.Current[knob] = Setting{Value: strconv.Itoa(v), Unit: "B"}
		}
		ctx.Current["max_connections"] = Setting{Value: "151"}
		ctx.Current["internal_tmp_mem_storage_engine"] = Setting{Value: c.engine}
		recs := []recommend.Recommendation{rec("innodb_buffer_pool_size", "128", "1280", "MB")}
		if c.maxConnections != "151" {
			recs = append(recs, rec("max_connections", "151", c.maxConnections, ""))
		}
		out, warnings := guardMemoryMySQL(recs, ctx)
		if len(out) != c.kept || len(warnings) == 0 || warnings[0] != c.want {
			t.Errorf("%s: %+v %q, want %q", name, out, warnings, c.want)
		}
	}
}

// A restart names no size past the room the memory budget leaves the pool, and
// is not asked for where only the budget holds the raise back.
func TestMySQLPoolSettingsWithinBudget(t *testing.T) {
	const dropped = "innodb_buffer_pool_size: increase dropped to keep memory within 0.75 of RAM"
	for _, c := range []struct {
		name                                               string
		ram, size, chunk, instances, connections, proposed int
		managed                                            bool
		want                                               string
	}{
		// Room for 629 MB.
		{"600 MB chunk", 1774, 600, 600, 1, 340, 1152, true, dropped},
		// Room for 948 MB.
		{"896 MB pool", 2600, 896, 128, 1, 500, 1664, true, provider(896, 16, 1)},
		// Room for 1026 MB.
		{"1 GB pool", 2704, 1024, 128, 1, 500, 1664, true, dropped},
		// Room for 1218 MB. Configured with chunks of 192 MB, which startup cut.
		{"8 instances", 2960, 1152, 144, 8, 500, 1920, false, persist(1152, 8, 8)},
	} {
		ctx := poolContext(t, "8.0.46", c.ram, c.size, c.chunk, c.instances, file, file, file)
		if c.managed {
			ctx = onService(ctx)
			ctx.Current["persisted_globals_load"] = Setting{Value: "OFF"}
		}
		for name, v := range map[string]int{"sort_buffer_size": 256 << 10, "join_buffer_size": 256 << 10,
			"read_buffer_size": 128 << 10, "read_rnd_buffer_size": 256 << 10, "thread_stack": 1 << 20,
			"temptable_max_ram": 64 << 20} {
			ctx.Current[name] = Setting{Value: strconv.Itoa(v), Unit: "B"}
		}
		ctx.Current["max_connections"] = Setting{Value: strconv.Itoa(c.connections)}
		out, warnings := guardMemoryMySQL([]recommend.Recommendation{
			rec("innodb_buffer_pool_size", strconv.Itoa(c.size), strconv.Itoa(c.proposed), "MB")}, ctx)
		if len(out) != 0 || len(warnings) != 1 || !contains(warnings, c.want) {
			t.Errorf("%s: %+v, no %q in %q", c.name, out, c.want, warnings)
		}
	}
}

// With the MEMORY engine a temporary table raise gives way to a later pool
// raise, so the restart is chosen for the room that leaves.
func TestMySQLPoolSettingsWithTemporaryTableRaise(t *testing.T) {
	ctx := poolContext(t, "8.0.46", 32768, 3072, 256, 12, file, file, file)
	for name, v := range map[string]int{"sort_buffer_size": 256 << 10, "join_buffer_size": 256 << 10,
		"read_buffer_size": 128 << 10, "read_rnd_buffer_size": 256 << 10, "thread_stack": 1 << 20,
		"tmp_table_size": 16 << 20, "max_heap_table_size": 16 << 20} {
		ctx.Current[name] = Setting{Value: strconv.Itoa(v), Unit: "B"}
	}
	ctx.Current["max_connections"] = Setting{Value: "1130"}
	ctx.Current["internal_tmp_mem_storage_engine"] = Setting{Value: "MEMORY"}
	_, warnings := guardMemoryMySQL([]recommend.Recommendation{
		rec("innodb_buffer_pool_size", "3072", "6144", "MB"),
		rec("tmp_table_size", "16", "32", "MB"), rec("max_heap_table_size", "16", "32", "MB")}, ctx)
	if want := "innodb_buffer_pool_instances = 12, restart"; !contains(warnings, want) {
		t.Errorf("no %q in %q", want, warnings)
	}
}

// onService is c on Amazon RDS.
func onService(c Context) Context {
	c.ManagedService = "Amazon RDS"
	return c
}

// A customer of a managed service can only set things through the provider, and
// is told the same values.
func TestMySQLPoolManagedReasons(t *testing.T) {
	persisted := func(c Context, values map[string]string) Context {
		for name, v := range values {
			c.Current[name] = Setting{Value: v}
		}
		return c
	}
	smallChunk := func(source string) Context {
		return poolContext(t, "8.0.46", 16384, 4096, 8, 1, source, compiled, compiled)
	}
	const override = "persisted settings override what is set through the provider (Amazon RDS): the provider " +
		"must remove the persisted innodb_buffer_pool_size, innodb_buffer_pool_chunk_size and " +
		"innodb_buffer_pool_instances, then run again"
	for _, c := range []struct {
		name              string
		ctx               Context
		current, proposed int
		reason            string
	}{
		{"persisted size", persisted(smallChunk(file),
			map[string]string{poolKnob + MySQLPersisted: "4294967296"}), 4096, 4224, override},
		{"persisted chunk", persisted(smallChunk(file),
			map[string]string{chunkVariable + MySQLPersisted: "8388608"}), 4096, 4224, override},
		{"persisted instances", persisted(poolContext(t, "8.4.13", 65536, 2048, 128, 1, file, compiled, compiled),
			map[string]string{instancesVariable + MySQLPersisted: "100"}), 2048, 4096, override},
		{"below 1 GB", poolContext(t, "8.0.46", 1024, 1024, 128, 8, file, file, file), 1024, 640,
			"a running server with more than one innodb_buffer_pool_instances refuses a size below 1 GB: " +
				provider(1024, 128, 1)},
		{"unknown instances", poolContext(t, "8.0.46", 4096, 1024, 128, 1, file, compiled, file), 1024, 2048,
			"the next start's innodb_buffer_pool_instances cannot be told from what the server reports: " +
				provider(1088, 64, 1)},
		{"unknown both", poolContext(t, "8.0.46", 4096, 1024, 128, 1, "DYNAMIC", file, file), 1024, 2048,
			"the next start's innodb_buffer_pool_chunk_size and innodb_buffer_pool_instances cannot be told from " +
				"what the server reports: " + provider(1088, 64, 1)},
		{"unknown chunk", poolContext(t, "8.0.46", 4096, 1536, 192, 8, file, file, file), 1536, 3072,
			"the next start's innodb_buffer_pool_chunk_size cannot be told from what the server reports: " +
				provider(1536, 64, 8)},
		{"finer", smallChunk(file), 4096, 4224, notAllowed + provider(4096, 128, 1)},
		{"finer, set online", smallChunk("DYNAMIC"), 4096, 4224, notAllowed + provider(4096, 128, 1)},
		{"none", smallChunk(file), 4096, 4097,
			"no innodb_buffer_pool_chunk_size and innodb_buffer_pool_instances were found that allow it"},
		{"reset", persisted(poolContext(t, "8.0.46", 8192, 1024, 128, 2, file, compiled, "PERSISTED"), nil), 1024, 2048,
			"innodb_buffer_pool_instances was removed from the persisted settings, so its value at " +
				"the next start is unknown: " + provider(1024, 128, 2)},
		{"unread", poolContext(t, "8.0.46", 8192, 1024, 128, 8, "", compiled, compiled), 1024, 2048,
			"what the next start takes could not be read (performance_schema.variables_info and " +
				"persisted_variables): make both readable to the tp-tuner user and run again"},
	} {
		ctx := onService(c.ctx)
		heldFor(t, c.name, ctx, c.current, c.proposed, c.reason)
		_, warnings := guardPool(ctx, c.current, c.proposed)
		for _, forbidden := range []string{"SET PERSIST", "startup options", "server's configuration"} {
			if contains(warnings, forbidden) {
				t.Errorf("%s: %q in %q", c.name, forbidden, warnings)
			}
		}
	}
}

// A managed service that does not load persisted settings stores the size
// itself: it gets the size a plain configured server gets, whatever is
// persisted. A self-managed server is held back.
func TestMySQLPoolManagedNotLoaded(t *testing.T) {
	for _, version := range []string{"8.0.46", "8.4.13"} {
		for _, c := range []struct{ size, proposed int }{{512, 1024}, {2048, 4096}, {4096, 2048}} {
			plain := func() Context {
				return threads(poolContext(t, version, 8192, c.size, 128, 1, file, compiled, compiled), 4, 4)
			}
			want, _ := guardPool(plain(), c.size, c.proposed)
			for name, values := range map[string]map[string]string{
				"nothing persisted": nil,
				"rows": {chunkVariable + MySQLPersisted: "268435456", instancesVariable + MySQLPersisted: "16",
					poolKnob + MySQLPersisted: "134217728"},
				"rows out of range": {chunkVariable + MySQLPersisted: "0", instancesVariable + MySQLPersisted: "100"},
			} {
				ctx := plain()
				ctx.Current["persisted_globals_load"] = Setting{Value: "OFF"}
				for n, v := range values {
					ctx.Current[n] = Setting{Value: v}
				}
				if out, warnings := guardPool(ctx, c.size, c.proposed); len(out) != 0 || !contains(warnings, "is OFF") {
					t.Errorf("%s %d %s, self-managed: %+v %q", version, c.size, name, out, warnings)
				}
				out, warnings := guardPool(onService(ctx), c.size, c.proposed)
				if len(want) != 1 || len(out) != 1 || out[0].Recommended != want[0].Recommended {
					t.Errorf("%s %d %s: %+v %q, want %+v", version, c.size, name, out, warnings, want)
				}
			}
			// Without the sources nothing is known.
			ctx := onService(plain())
			ctx.Current["persisted_globals_load"] = Setting{Value: "OFF"}
			delete(ctx.Current, MySQLSizeSource)
			if out, warnings := guardPool(ctx, c.size, c.proposed); len(out) != 0 || !contains(warnings, "could not be read") {
				t.Errorf("%s %d unread: %+v %q", version, c.size, out, warnings)
			}
		}
		// Settings are named only if the next run can tell them from what runs:
		// without persisted values, a chunk that 64 instances cut down cannot be.
		cut := onService(poolContext(t, version, 16384, 2048, 1, 64, file, file, file))
		cut.Current["persisted_globals_load"] = Setting{Value: "OFF"}
		_, warnings := guardPool(threads(cut, 4, 4), 2048, 4096)
		if !contains(warnings, provider(2048, 16, 32)) {
			t.Errorf("%s cut chunk: %q", version, warnings)
		}
		// The settings named are those of a start with them, loaded or not.
		ctx := onService(poolContext(t, version, 16384, 4096, 8, 1, file, file, file))
		ctx.Current["persisted_globals_load"] = Setting{Value: "OFF"}
		_, warnings = guardPool(threads(ctx, 4, 4), 4096, 4224)
		if !contains(warnings, provider(4096, 128, 1)) {
			t.Errorf("%s named: %q", version, warnings)
		}
	}
}

// The size named is the running one: a larger persisted size, which a restart
// would otherwise take past the wanted side, counts for nothing.
func TestMySQLPoolSettingsNamedRunningSize(t *testing.T) {
	for _, version := range []string{"8.0.46", "8.4.13"} {
		for _, c := range []struct {
			name                  string
			size, persisted, want int
		}{{"above a cut", 512, 2048, 256}, {"back from a cut", 2048, 4096, 1024}, {"smaller pending", 4096, 1024, 8192}} {
			ctx := threads(poolContext(t, version, 32768, c.size, 1, 1, file, file, file), 4, 4)
			ctx.Current[poolKnob+MySQLPersisted] = Setting{Value: strconv.Itoa(c.persisted << 20)}
			heldFor(t, version+" "+c.name, ctx, c.size, c.want, notAllowed+persist(c.size, 128, 1))
		}
	}
}

// The persisted size is not computed with: a start takes the one named.
func TestMySQLPoolPersistedSizeNotComputedWith(t *testing.T) {
	for _, version := range []string{"8.0.46", "8.4.13"} {
		for _, stored := range []string{"0", "-1", "-2000000", "134217728"} {
			ctx := threads(poolContext(t, version, 16384, 4096, 8, 1, file, file, file), 4, 4)
			ctx.Current[instancesVariable+MySQLPersisted] = Setting{Value: "1"}
			ctx.Current[poolKnob+MySQLPersisted] = Setting{Value: stored}
			heldFor(t, version+" "+stored, ctx, 4096, 4224, notAllowed+persist(4096, 128, 1))
			ctx.Current["persisted_globals_load"] = Setting{Value: "OFF"}
			heldFor(t, version+" "+stored+" off", ctx, 4096, 4224, offReason(persist(4096, 128, 1)))
		}
	}
}

// A followed reduction rounds the running size down to what is named: rounding
// it up would take memory the host may not have.
func TestMySQLPoolReductionNeverNamesMore(t *testing.T) {
	for _, version := range []string{"8.0.46", "8.4.13"} {
		ctx := threads(poolContext(t, version, 3000, 3000, 2, 1, file, file, file), 4, 4)
		ctx.Current[instancesVariable+MySQLPersisted] = Setting{Value: "1"}
		heldFor(t, version, ctx, 3000, 1920, notAllowed+persist(2944, 128, 1))
		// No chunk size of 8 MB and up divides 3002 MB.
		ctx = threads(poolContext(t, version, 3002, 3002, 2, 1, file, file, file), 4, 4)
		ctx.Current[instancesVariable+MySQLPersisted] = Setting{Value: "1"}
		heldFor(t, version, ctx, 3002, 1920, notAllowed+persist(2944, 128, 1))
	}
}

// The note on a loss is for the size left after the memory budget.
func TestMySQLPoolLossNoteAfterBudget(t *testing.T) {
	// 2048 chunks of 128 MB, 256 GB, have as many chunks as a 64 KB page size
	// gives each pages.
	for _, c := range []struct {
		ramMB int
		note  bool
	}{{1048576, true}, {400000, true}, {349912, false}, {340000, false}} {
		ctx := poolContext(t, "8.0.46", c.ramMB, 204800, 128, 1, file, file, compiled)
		ctx.Current["innodb_page_size"] = Setting{Value: "65536"}
		out, warnings := guardMemoryMySQL([]recommend.Recommendation{
			rec("innodb_buffer_pool_size", "204800", "409600", "MB")}, ctx)
		if len(out) != 1 || strings.Contains(strings.Join(out[0].Notes, "\n"), "a few chunks less") != c.note {
			t.Errorf("RAM %d MB: %+v %q", c.ramMB, out, warnings)
		}
	}
}

// The bound of 1 TB chunks does not fit in an int64.
func TestMySQLPoolHugeChunkBound(t *testing.T) {
	ctx := poolContext(t, "8.0.46", 16<<20, 1<<20, 1<<20, 1, file, file, compiled)
	out, warnings := guardPool(ctx, 1<<20, 2<<20)
	if len(out) != 1 || out[0].Recommended != "2097152" || len(out[0].Notes) != 0 {
		t.Errorf("%+v %q", out, warnings)
	}
}

// Chunks below 128 MB get no size past the bound: here the only sizes a
// reduction may take are above it.
func TestMySQLPoolReductionPastBound(t *testing.T) {
	for _, version := range []string{"8.0.46", "8.4.13"} {
		for _, c := range []struct{ chunk, size, proposed int }{{100, 1300000, 700000}, {127, 2100000, 1100000}} {
			size, proposed := c.size/c.chunk*c.chunk, c.proposed/c.chunk*c.chunk
			ctx := threads(poolContext(t, version, 4<<20, size, c.chunk, 1, file, file, file), 4, 4)
			ctx.Current[instancesVariable+MySQLPersisted] = Setting{Value: "1"}
			if out, warnings := guardPool(ctx, size, proposed); len(out) != 0 || len(warnings) != 1 {
				t.Errorf("%s chunk %d: %+v %q", version, c.chunk, out, warnings)
			}
		}
	}
}

// The restart named leads where the advice ends, not back to the same size or
// on to another restart.
func TestMySQLPoolBestSettings(t *testing.T) {
	const instances = "the next start's innodb_buffer_pool_instances cannot be told from what the server reports: "
	for _, version := range []string{"8.0.46", "8.4.13"} {
		// A managed service gets past 1 GB with one instance.
		grown := onService(poolContext(t, version, 4200, 896, 128, 1, "DYNAMIC", compiled, file))
		grown.Current["persisted_globals_load"] = Setting{Value: "OFF"}
		heldFor(t, version+" managed, grown", grown, 896, 1792, instances+provider(1152, 128, 1))
		heldFor(t, version+" managed at 1 GB", onService(poolContext(t, version, 3686, 1024, 128, 1, file, compiled, file)),
			1024, 2048, instances+provider(1088, 64, 1))
		// One instance can then go below 1 GB.
		heldFor(t, version+" 5 instances", poolContext(t, version, 640, 1280, 128, 5, file, compiled, file), 1280, 640,
			"a running server with more than one innodb_buffer_pool_instances refuses a size below 1 GB: "+
				persist(1280, 128, 1))
		heldFor(t, version+" chunk 256", poolContext(t, version, 614, 512, 256, 1, file, file, file), 512, 384,
			notAllowed+persist(512, 128, 1))
		heldFor(t, version+" chunk 1000", poolContext(t, version, 12000, 10000, 1000, 5, "DYNAMIC", file, file),
			10000, 7680, "the next start's innodb_buffer_pool_chunk_size cannot be told from what the server reports: "+
				persist(9920, 64, 5))
		heldFor(t, version+" running chunk", poolContext(t, version, 460, 384, 192, 1, file, file, file), 384, 256,
			notAllowed+persist(384, 128, 1))
	}
}

// The restart keeps the instances and chunk size of the server, though settings
// with one instance or small chunks would end a few MB closer.
func TestMySQLPoolSettingsKeepLayout(t *testing.T) {
	for _, c := range []struct {
		name                              string
		ram, size, chunk, instances, want int
		sizeSource                        string
		named                             [3]int // size, chunk, instances
	}{
		// Only the running chunk size keeps 1700 MB.
		{"running chunk", 8212, 1700, 340, 5, 3400, file, [3]int{1700, 340, 5}},
		{"after an online change", 12000, 5000, 1000, 5, 7680, "DYNAMIC", [3]int{5120, 128, 5}},
		{"eight instances", 16384, 2000, 250, 8, 4000, file, [3]int{2000, 250, 8}},
		{"reduction", 24310, 24696, 3087, 8, 15744, file, [3]int{24576, 128, 8}},
		{"tiny chunk", 91246, 112992, 1, 32, 59264, "DYNAMIC", [3]int{110592, 128, 32}},
	} {
		ctx := poolContext(t, "8.0.46", c.ram, c.size, c.chunk, c.instances, c.sizeSource, file, file)
		_, warnings := guardPool(ctx, c.size, c.want)
		if want := persist(c.named[0], c.named[1], c.named[2]); !contains(warnings, want) {
			t.Errorf("%s: no %q in %q", c.name, want, warnings)
		}
	}
}

// Persisted numbers past what an int64, or its product with the instances,
// holds: startup cuts such a chunk to fit.
func TestMySQLPoolHugePersistedChunk(t *testing.T) {
	for _, version := range []string{"8.0.46", "8.4.13"} {
		for _, chunk := range []string{"2305843009213693952", "18446744073709551615"} {
			ctx := poolContext(t, version, 8192, 1024, 128, 8, file, "PERSISTED", file)
			ctx.Current[chunkVariable+MySQLPersisted] = Setting{Value: chunk}
			ctx.Current[instancesVariable+MySQLPersisted] = Setting{Value: "8"}
			out, warnings := guardPool(threads(ctx, 4, 4), 1024, 2048)
			if len(out) != 1 || out[0].Recommended != "2048" || len(warnings) != 0 {
				t.Errorf("%s %s: %+v %q", version, chunk, out, warnings)
			}
		}
	}
}

// With no settings found on a server that loads no persisted ones, the running
// size is named in whole units. Where that rounds a raise above the running
// size and what the budget leaves, only the budget is in the way: nothing is
// named, neither a size rounded down nor a restart.
func TestMySQLPoolNotLoadedNamesNoMoreThanRoom(t *testing.T) {
	const dropped = "innodb_buffer_pool_size: increase dropped to keep memory within %g of RAM"
	for _, c := range []struct {
		ramMB, size, chunk, proposed int
		ratio                        float64
		named                        int // zero for the budget's reason
	}{
		// Room for 8850 MB.
		{11800, 8704, 128, 9728, 0.75, 0},
		// Room for 9216 MB.
		{12288, 8704, 128, 9728, 0.75, 9216},
		// Room for 2000 MB, below one unit of 2048 MB.
		{4000, 1920, 256, 2000, 0.5, 0},
	} {
		ctx := poolContext(t, "8.0.46", c.ramMB, c.size, c.chunk, 8, file, compiled, compiled)
		ctx.Current["persisted_globals_load"] = Setting{Value: "OFF"}
		ctx.RAMRatio = c.ratio
		for _, name := range mysqlSessionBuffers {
			ctx.Current[name] = Setting{Value: "0", Unit: "B"}
		}
		ctx.Current["max_connections"] = Setting{Value: "1"}
		ctx.Current["temptable_max_ram"] = Setting{Value: "0", Unit: "B"}
		out, warnings := guardMemoryMySQL([]recommend.Recommendation{
			rec("innodb_buffer_pool_size", strconv.Itoa(c.size), strconv.Itoa(c.proposed), "MB")}, ctx)
		all := strings.Join(warnings, "\n")
		if c.named == 0 {
			// One connection without session buffers.
			if want := fmt.Sprintf(dropped, c.ratio) + "; max_connections times the session buffers takes 0 MB"; len(out) != 0 || len(warnings) == 0 || warnings[0] != want ||
				strings.Contains(all, "SET PERSIST") {
				t.Errorf("RAM %d MB: %+v %q, want %q", c.ramMB, out, warnings, want)
			}
		} else if want := offReason(persist(c.named, c.chunk, 8)); len(out) != 0 || !strings.Contains(all, want) {
			t.Errorf("RAM %d MB: %+v %q, want %q", c.ramMB, out, warnings, want)
		}
	}
}

// A reduction is never named a size of zero: a pool below one chunk for each
// instance has no running layout a start keeps.
func TestMySQLPoolNotLoadedNamesNoZeroSize(t *testing.T) {
	ctx := poolContext(t, "8.0.46", 400, 100, 16, 8, "DYNAMIC", compiled, compiled)
	ctx.Current["persisted_globals_load"] = Setting{Value: "OFF"}
	room := math.Inf(1)
	got := mysqlPool(ctx).held(100<<20, 99<<20, 400<<20, room, room)
	want := offReason("restart, then run again")
	if got != want {
		t.Errorf("%q, want %q", got, want)
	}
}

// With no settings found on a server that loads no persisted ones, the running
// size rounded up to whole units is named where it is above the running size,
// as long as it is no more than what is left to the raise.
func TestMySQLPoolNotLoadedNamesRoundedUpSize(t *testing.T) {
	// 1008 MB is rounded up to 1024 MB, in units of 8 chunks of 16 MB.
	ctx := poolContext(t, "8.0.46", 8192, 1008, 16, 8, file, file, file)
	ctx.Current["persisted_globals_load"] = Setting{Value: "OFF"}
	pool := mysqlPool(ctx)
	for _, room := range []float64{1037, 1024} {
		left := room * (1 << 20)
		// Otherwise the size named is not the rounded running one.
		if s, c, n, ok := pool.allowing(left, left, 8192<<20, left); ok {
			t.Fatalf("room %g MB: allowing found %d, %d, %d", room, s, c, n)
		}
		heldSize(t, fmt.Sprintf("room %g MB", room), ctx, 1037, room, offReason(persist(1024, 16, 8)))
	}
}

// heldSize checks the settings a restart is asked to name for a change from
// the running size to want MB, with room MB left to the pool by the budget.
func heldSize(t *testing.T, name string, c Context, want int, room float64, named string) {
	t.Helper()
	pool := mysqlPool(c)
	got := pool.held(float64(pool.size()), float64(int64(want)<<20), float64(c.Host.RAMBytes), room*(1<<20), room*(1<<20))
	if named == "" && got != "" || !strings.Contains(got, named) {
		t.Errorf("%s: %q, want %q", name, got, named)
	}
}

// A raise of at least 2x goes on to the target of the buffer pool rule, but no
// further than the room the memory budget leaves.
func TestMySQLPoolSettingsGoalWithinRoom(t *testing.T) {
	// The target is 1792 MB.
	c := threads(onService(poolContext(t, "8.0.46", 2926, 590, 2, 1, file, file, file)), 5, 4)
	heldSize(t, "room 1216 MB", c, 1180, 1216, provider(1088, 64, 1))
}

// A capped reduction is done anywhere from the goal to 80% of RAM, so the
// settings that end highest in that range are no closer to it.
func TestMySQLPoolSettingsCappedReductionRange(t *testing.T) {
	c := threads(poolContext(t, "8.0.46", 1148, 1440, 32, 45, file, compiled, file), 64, 32)
	heldSize(t, "half of 1440 MB", c, 720, math.Inf(1), persist(1440, 32, 1))
}

// Between settings that end alike, the running chunk size is kept.
func TestMySQLPoolSettingsKeepRunningChunk(t *testing.T) {
	c := threads(onService(poolContext(t, "8.0.46", 1008, 1152, 8, 1, "DYNAMIC", file, compiled)), 4, 4)
	heldSize(t, "8 MB chunks", c, 640, math.Inf(1), provider(1152, 8, 1))
}

// The running chunk size is given up only for more than 1000 chunks.
func TestMySQLPoolSettingsChunkCount(t *testing.T) {
	for _, c := range []struct{ size, chunk int }{{16000, 16}, {16016, 128}} {
		ctx := threads(poolContext(t, "8.4.13", 16670, c.size, 16, 1, "DYNAMIC", file, "PERSISTED"), 16, 4)
		ctx.Current[poolKnob+MySQLPersisted] = Setting{Value: strconv.Itoa(c.size << 20)}
		ctx.Current[instancesVariable+MySQLPersisted] = Setting{Value: "1"}
		// 16016 MB is no multiple of 128 MB: it is rounded down to 16000.
		heldSize(t, strconv.Itoa(c.size/16)+" chunks", ctx, 10752, math.Inf(1), persist(16000, c.chunk, 1))
	}
}

// Where only the budget stands in the way, nothing is said about the settings:
// without it no restart would be found wanting either.
func TestMySQLPoolHeldByBudgetAlone(t *testing.T) {
	c := threads(onService(poolContext(t, "8.4.13", 990, 494, 494, 1, file, file, file)), 16, 4)
	heldSize(t, "room 600 MB", c, 640, 600, "")
}

// A restart names no size past the room left beside the key buffer.
func TestMySQLPoolSettingsWithKeyBuffer(t *testing.T) {
	request := func(keyBuffer int) []string {
		ctx := poolContext(t, "8.0.46", 2600, 896, 128, 1, file, file, file)
		for name, v := range map[string]int{"sort_buffer_size": 256 << 10, "join_buffer_size": 256 << 10,
			"read_buffer_size": 128 << 10, "read_rnd_buffer_size": 256 << 10, "thread_stack": 1 << 20,
			"temptable_max_ram": 64 << 20, "key_buffer_size": keyBuffer} {
			ctx.Current[name] = Setting{Value: strconv.Itoa(v), Unit: "B"}
		}
		ctx.Current["max_connections"] = Setting{Value: "500"}
		_, warnings := guardMemoryMySQL([]recommend.Recommendation{
			rec("innodb_buffer_pool_size", "896", "1664", "MB")}, ctx)
		return warnings
	}
	// Room for 948 MB holds a start at 896 MB, room for 692 MB does not.
	if warnings := request(0); !contains(warnings, persist(896, 16, 1)) {
		t.Errorf("no key buffer: %q", warnings)
	}
	if warnings := request(256 << 20); contains(warnings, "restart") || !contains(warnings, "key_buffer_size 256 MB") {
		t.Errorf("256 MB key buffer: %q", warnings)
	}
}
