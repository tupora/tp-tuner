// SPDX-License-Identifier: FSL-1.1-ALv2

package knobs

import (
	"strings"
	"testing"
)

func TestCatalogValid(t *testing.T) {
	engines := Engines()
	if len(engines) == 0 {
		t.Fatal("no catalogs embedded")
	}
	for _, e := range engines {
		if _, err := Load(e); err != nil {
			t.Errorf("%s: %v", e, err)
		}
	}
}

func TestPostgresMarkers(t *testing.T) {
	c, err := Load("postgres")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"fsync", "synchronous_commit", "full_page_writes"} {
		if k, ok := c.Get(name, "16"); !ok || !k.Durability {
			t.Errorf("%s should be a durability knob", name)
		}
	}
	for _, name := range []string{"shared_buffers", "work_mem", "maintenance_work_mem", "max_connections", "autovacuum_max_workers"} {
		if k, ok := c.Get(name, "16"); !ok || !k.Memory {
			t.Errorf("%s should be a memory knob", name)
		}
	}
	for version, want := range map[string]string{"17.2": ReloadRestart, "18.0": ReloadDynamic} {
		if k, _ := c.Get("autovacuum_max_workers", version); k.Reload != want {
			t.Errorf("autovacuum_max_workers on %s: reload = %q, want %q", version, k.Reload, want)
		}
	}
}

func TestMySQLMarkers(t *testing.T) {
	c, err := Load("mysql")
	if err != nil {
		t.Fatal(err)
	}
	for _, version := range []string{"8.0.36", "8.4.3"} {
		for _, name := range []string{"innodb_flush_log_at_trx_commit", "sync_binlog", "innodb_doublewrite"} {
			if k, ok := c.Get(name, version); !ok || !k.Durability {
				t.Errorf("%s on %s should be a durability knob", name, version)
			}
		}
		for _, name := range []string{"innodb_buffer_pool_size", "max_connections", "tmp_table_size", "max_heap_table_size"} {
			if k, ok := c.Get(name, version); !ok || !k.Memory {
				t.Errorf("%s on %s should be a memory knob", name, version)
			}
		}
	}
}

func TestLoadUnknownEngine(t *testing.T) {
	_, err := Load("oracle")
	if err == nil || !strings.Contains(err.Error(), `unknown engine "oracle"`) {
		t.Fatalf("Load = %v", err)
	}
}

func TestValidateRejectsBadEntries(t *testing.T) {
	lo, hi := 2.0, 1.0
	c := &Catalog{Engine: "x", Knobs: []Knob{
		{Name: "a", MinVersion: "1", Reload: "sometimes", Min: &lo, Max: &hi},
		{Name: "a", MinVersion: "1", Reload: ReloadDynamic, Risk: "safe", ApplyMethod: "alter-system"},
	}}
	err := c.Validate()
	if err == nil {
		t.Fatal("want error")
	}
	for _, want := range []string{"reload must be", "min is above max", "risk is required", "apply_method is required", "overlaps"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error misses %q: %v", want, err)
		}
	}
}

func TestCompareVersion(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{{"16.4", "16", 1}, {"13", "14", -1}, {"8.0.36", "8.0", 0}, {"17beta1", "17", 0}}
	for _, c := range cases {
		if got := CompareVersion(c.a, c.b); got != c.want {
			t.Errorf("CompareVersion(%q, %q) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
}

func TestValidateBoundsAndUnits(t *testing.T) {
	bound := 1.0
	knob := func(edit func(*Knob)) Knob {
		k := Knob{Name: "a", MinVersion: "1", Reload: ReloadDynamic, Min: &bound, Max: &bound, Risk: "safe", ApplyMethod: "alter-system"}
		edit(&k)
		return k
	}
	for _, c := range []struct {
		name string
		edit func(*Knob)
		want string // empty means valid
	}{
		{name: "numeric", edit: func(*Knob) {}},
		{name: "no min", edit: func(k *Knob) { k.Min = nil }, want: "min and max are required"},
		{name: "no max", edit: func(k *Knob) { k.Max = nil }, want: "min and max are required"},
		{name: "boolean", edit: func(k *Knob) { k.Type, k.Min, k.Max = TypeBoolean, nil, nil }},
		{name: "enum", edit: func(k *Knob) { k.Type, k.Min, k.Max = TypeEnum, nil, nil }},
		{name: "unknown type", edit: func(k *Knob) { k.Type = "text" }, want: `unknown type "text"`},
		{name: "known unit", edit: func(k *Knob) { k.Unit = "MB" }},
		{name: "unknown unit", edit: func(k *Knob) { k.Unit = "mb" }, want: `unknown unit "mb"`},
	} {
		err := (&Catalog{Engine: "x", Knobs: []Knob{knob(c.edit)}}).Validate()
		if (err == nil) != (c.want == "") || (err != nil && !strings.Contains(err.Error(), c.want)) {
			t.Errorf("%s: err = %v, want %q", c.name, err, c.want)
		}
	}
}
