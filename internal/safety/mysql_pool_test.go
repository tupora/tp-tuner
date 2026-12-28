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
		if c.raise != (len(out) == 1) || c.raise == contains(warnings, "innodb_buffer_pool_chunk_size was configured") {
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
		if got := p.atStart(int64(c.sizeMB)<<20, int64(c.chunkMB)<<20, int64(c.instances)); got != c.want {
			t.Errorf("%+v: got %d", c, got)
		}
	}
}
