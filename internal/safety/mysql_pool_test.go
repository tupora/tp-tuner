// SPDX-License-Identifier: FSL-1.1-ALv2

package safety

import (
	"strconv"
	"testing"

	"github.com/tupora/tp-tuner/internal/recommend"
)

// poolContext is a server that reports these buffer pool settings, sizes in MB.
func poolContext(t *testing.T, version string, ramMB, sizeMB, chunkMB, instances int, sources ...string) Context {
	t.Helper()
	c := mysqlContext(t)
	c.Version = version
	c.Host.RAMBytes = int64(ramMB) << 20
	c.Host.CPUs = 8
	for name, v := range map[string]int{
		"innodb_buffer_pool_size": sizeMB << 20, "innodb_buffer_pool_chunk_size": chunkMB << 20,
		"innodb_buffer_pool_instances": instances,
	} {
		c.Current[name] = Setting{Value: strconv.Itoa(v)}
	}
	c.Current["innodb_buffer_pool_size"] = Setting{Value: strconv.Itoa(sizeMB << 20), Unit: "B"}
	for i, name := range []string{MySQLSizeSource, MySQLChunkSource, MySQLInstancesSource} {
		c.Current[name] = Setting{Value: sources[i]}
	}
	return c
}

func guardPool(c Context, current, proposed int) ([]recommend.Recommendation, []string) {
	return guardMySQLPoolSize([]recommend.Recommendation{
		rec("innodb_buffer_pool_size", strconv.Itoa(current), strconv.Itoa(proposed), "MB")}, c)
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
		if len(out) != 0 || !contains(warnings, "refuses a size below 1 GB with 4") || !contains(warnings, "SET PERSIST_ONLY") {
			t.Errorf("%s: %+v %v", version, out, warnings)
		}
		// One instance can shrink below 1 GB.
		c = poolContext(t, version, 1024, 1024, 128, 1, file, compiled, compiled)
		if out, warnings := guardPool(c, 1024, 640); len(out) != 1 || out[0].Recommended != "640" {
			t.Errorf("%s: %+v %v", version, out, warnings)
		}
	}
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
		if c.raise != (len(out) == 1) || c.raise == contains(warnings, "innodb_buffer_pool_chunk_size may have been configured") {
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
		if len(out) != 0 || !contains(warnings, "innodb_buffer_pool_instances") || !contains(warnings, "configured 1") {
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

// Q1: the server counts the host's CPUs, whatever a container is limited to.
func TestMySQLPoolServerCPUs(t *testing.T) {
	for _, c := range []struct {
		name                    string
		cpus, readers, parallel int
		want                    string
	}{
		// An 8 CPU host: 1 or 2 instances, so multiples of 256 MB.
		{"cpuset of 4", 4, 4, 4, "1536"},
		{"quota of 2", 2, 4, 4, "1536"},
		// 16 CPUs: 4 instances, multiples of 512 MB.
		{"16 CPUs", 4, 8, 4, "1536"},
		// 24 CPUs: 6 instances, multiples of 768 MB.
		{"24 CPUs", 4, 12, 4, "1536"},
		// 40 CPUs: 10 instances, or the 6 that 1536 MB has chunks for.
		{"40 CPUs", 4, 20, 5, "1536"},
		{"CPUs unknown", 0, 4, 4, "1536"},
	} {
		ctx := threads(poolContext(t, "8.4.13", 4096, 896, 128, 1, file, compiled, compiled), c.readers, c.parallel)
		ctx.Host.CPUs = c.cpus
		out, warnings := guardPool(ctx, 896, 1664)
		if len(out) != 1 || out[0].Recommended != c.want || contains(notes(out), "CPU count") {
			t.Errorf("%s: %+v %v", c.name, out, warnings)
		}
	}
	// Configured threads say nothing: the tool's count and the running number
	// of instances are all there is.
	for _, cpus := range []int{0, 8} {
		ctx := threads(poolContext(t, "8.4.13", 4096, 896, 128, 1, file, compiled, compiled), 4, 4)
		ctx.Current[MySQLReadIOSource] = Setting{Value: file}
		ctx.Host.CPUs = cpus
		if out, warnings := guardPool(ctx, 896, 1664); len(out) != 1 || !contains(notes(out), "CPU count") {
			t.Errorf("configured, %d CPUs: %+v %v", cpus, out, warnings)
		}
	}
}

// Q2: a change waiting for a restart moves every size.
func TestMySQLPoolPendingChange(t *testing.T) {
	for name, value := range map[string]string{
		"innodb_buffer_pool_instances": "4", "innodb_buffer_pool_chunk_size": "268435456",
	} {
		ctx := poolContext(t, "8.0.46", 4096, 1024, 128, 2, file, compiled, file)
		ctx.Current[name+MySQLPersisted] = Setting{Value: value}
		out, warnings := guardPool(ctx, 1024, 1792)
		if len(out) != 0 || !contains(warnings, "restart first") || !contains(warnings, name+" = "+value) {
			t.Errorf("%s: %+v %v", name, out, warnings)
		}
	}
	// Persisted and running: nothing is pending. Startup takes a chunk size
	// down to whole megabytes.
	ctx := poolContext(t, "8.0.46", 4096, 1520, 190, 4, file, "PERSISTED", "PERSISTED")
	ctx.Current["innodb_buffer_pool_chunk_size"+MySQLPersisted] = Setting{Value: "200000000"}
	ctx.Current["innodb_buffer_pool_instances"+MySQLPersisted] = Setting{Value: "4"}
	if out, warnings := guardPool(ctx, 1520, 3040); len(out) != 1 || len(warnings) != 0 {
		t.Errorf("applied: %+v %v", out, warnings)
	}
}

// Q3: the reason given is the one that applies, with a next step.
func TestMySQLPoolWithheldReasons(t *testing.T) {
	for _, c := range []struct {
		name              string
		ctx               Context
		current, proposed int
		want              []string
	}{
		{"steps of 8 GB", poolContext(t, "8.0.46", 8192, 8192, 1024, 8, file, file, file), 8192, 5248,
			[]string{"5248 MB would be kept after a restart", "SET PERSIST_ONLY"}},
		{"steps of 4 GB", poolContext(t, "8.0.46", 4096, 4096, 64, 64, file, compiled, file), 4096, 2560,
			[]string{"2560 MB would be kept after a restart"}},
		{"100 MB pool", poolContext(t, "8.0.46", 4096, 100, 100, 1, file, compiled, compiled), 100, 128,
			[]string{"128 MB would be kept after a restart"}},
		{"refusal and unknown chunk", poolContext(t, "8.0.46", 1024, 1024, 128, 8, file, file, file), 1024, 640,
			[]string{"refuses a size below 1 GB with 8", "check innodb_buffer_pool_chunk_size in my.cnf"}},
		{"over budget", poolContext(t, "8.0.46", 1536, 1024, 128, 8, file, compiled, compiled), 1024, 1280,
			[]string{"the memory budget leaves no room above the current size"}},
		{"instances", poolContext(t, "8.0.46", 4096, 1024, 128, 1, file, compiled, file), 1024, 2048,
			[]string{"innodb_buffer_pool_instances may have been configured", "check innodb_buffer_pool_instances in my.cnf",
				"choose the size by hand"}},
		{"instances, grown online", poolContext(t, "8.0.46", 4096, 1024, 128, 1, "DYNAMIC", compiled, file), 1024, 2048,
			[]string{"check innodb_buffer_pool_instances in my.cnf", "restarting and running again may settle it"}},
	} {
		out, warnings := guardPool(c.ctx, c.current, c.proposed)
		if len(out) != 0 {
			t.Errorf("%s: %+v", c.name, out)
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
		if len(out) != 0 || !contains(warnings, "check innodb_buffer_pool_instances in my.cnf") {
			t.Errorf("%d: %+v %v", size, out, warnings)
		}
	}
}

// Q5: a source that could not be read may be either. Each case depends on one.
func TestMySQLPoolMissingSources(t *testing.T) {
	for _, c := range []struct {
		name              string
		ctx               Context
		current, proposed int
		want, warning     string
	}{
		// Only the default of 8 instances would turn 3584 MB into 4096.
		{"instances may be default", poolContext(t, "8.0.46", 8192, 2048, 128, 4, file, compiled, ""),
			2048, 3584, "3072", "could not be read"},
		// 2048 MB would be kept by the default but not by 12 instances.
		{"instances may be configured", poolContext(t, "8.0.46", 8192, 1536, 128, 12, file, compiled, ""),
			1536, 2560, "", "where innodb_buffer_pool_instances comes from could not be read"},
		// Only the default chunk would turn 576 MB into 640.
		{"chunk may be default", poolContext(t, "8.0.46", 1024, 384, 64, 1, file, "", compiled),
			384, 576, "512", "could not be read"},
		// Only a configured chunk that startup cut would move 2048 MB.
		{"chunk may be configured", poolContext(t, "8.0.46", 8192, 1024, 128, 8, file, "", compiled),
			1024, 2048, "", "innodb_buffer_pool_chunk_size may have been configured"},
	} {
		out, warnings := guardPool(c.ctx, c.current, c.proposed)
		var got string
		if len(out) == 1 {
			got = out[0].Recommended
		}
		if got != c.want || !contains(warnings, c.warning) || !contains(warnings, "could not be read") {
			t.Errorf("%s: %q %q", c.name, got, warnings)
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

// A budget that cannot be checked does not rule a restart size out.
func TestMySQLPoolNamedSizeWithoutBudget(t *testing.T) {
	ctx := poolContext(t, "8.0.46", 4096, 100, 100, 1, file, compiled, compiled)
	delete(ctx.Current, "join_buffer_size")
	if _, warnings := guardPool(ctx, 100, 128); !contains(warnings, "128 MB would be kept after a restart") {
		t.Errorf("%v", warnings)
	}
}

// Q3: a size the memory budget allows only after a restart is named too.
func TestMySQLPoolNamedSizeUnderBudget(t *testing.T) {
	// 32 instances grow by 1 GB, past the budget; a restart can cut the chunk.
	// 0.445 of 4 GB leaves 1539 MB beside the connections.
	ctx := poolContext(t, "8.0.46", 4096, 1024, 32, 32, file, compiled, file)
	ctx.RAMRatio = 0.445
	out, warnings := guardMemoryMySQL([]recommend.Recommendation{
		rec("innodb_buffer_pool_size", "1024", "2048", "MB")}, ctx)
	if len(out) != 0 || !contains(warnings, "of RAM; 1536 MB would be kept after a restart") {
		t.Errorf("%+v %v", out, warnings)
	}
}
