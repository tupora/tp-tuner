// SPDX-License-Identifier: FSL-1.1-ALv2

package hostinfo

import (
	"errors"
	"strings"
	"testing"
)

func TestParseSize(t *testing.T) {
	ok := map[string]int64{
		"16GB": 16 << 30, "16GiB": 16 << 30, "16g": 16 << 30, "1.5 GB": 3 << 29,
		"512MB": 512 << 20, "2TB": 2 << 40, "64KiB": 64 << 10,
	}
	for in, want := range ok {
		if got, err := ParseSize(in); err != nil || got != want {
			t.Errorf("ParseSize(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, in := range []string{"", "16", "GB", "-1GB", "16XB", "0GB", "1..5GB", "99999999999TB"} {
		if _, err := ParseSize(in); err == nil {
			t.Errorf("ParseSize(%q): want error", in)
		}
	}
}

func TestRemotePostgresNeedsRAM(t *testing.T) {
	remote := Target{Engine: "postgres", Host: "db.example.com"}
	_, _, err := Resolve(remote, Flags{CPUs: 4}, Info{})
	if err == nil || !strings.Contains(err.Error(), "--ram") {
		t.Fatalf("err = %v, want it to name --ram", err)
	}
	if strings.Contains(err.Error(), "--cpus") {
		t.Fatalf("err = %v, --cpus was given", err)
	}
	_, _, err = Resolve(Target{Engine: "mysql", Host: "10.0.0.5"}, Flags{}, Info{})
	if err == nil || !strings.Contains(err.Error(), "--ram and --cpus") {
		t.Fatalf("err = %v", err)
	}
	got, warnings, err := Resolve(remote, Flags{RAM: "8GB", CPUs: 4, Storage: "SSD"}, Info{})
	if err != nil || len(warnings) != 0 || got != (Info{RAMBytes: 8 << 30, CPUs: 4, Storage: StorageSSD}) {
		t.Fatalf("Resolve = %+v, %v, %v", got, warnings, err)
	}
}

func TestLocalDetection(t *testing.T) {
	oldRAM, oldCPUs := detectRAM, detectCPUs
	t.Cleanup(func() { detectRAM, detectCPUs = oldRAM, oldCPUs })
	detectRAM = func() (int64, error) { return 4 << 30, nil }
	detectCPUs = func() int { return 2 }

	for _, host := range []string{"", "localhost", "127.0.0.1", "::1", "/var/run/postgresql"} {
		got, warnings, err := Resolve(Target{Engine: "postgres", Host: host}, Flags{}, Info{})
		if err != nil || got.RAMBytes != 4<<30 || got.CPUs != 2 || len(warnings) != 2 {
			t.Errorf("%q: %+v, %v, %v", host, got, warnings, err)
		}
	}

	detectRAM = func() (int64, error) { return 0, errors.New("boom") }
	if _, _, err := Resolve(Target{Engine: "postgres", Host: "localhost"}, Flags{}, Info{}); err == nil || !strings.Contains(err.Error(), "--ram") {
		t.Fatalf("err = %v", err)
	}
}

func TestReportedValuesForOtherEngines(t *testing.T) {
	got, _, err := Resolve(Target{Engine: "mongodb", Host: "db.example.com"}, Flags{CPUs: 8}, Info{RAMBytes: 1 << 30, CPUs: 2})
	if err != nil || got.RAMBytes != 1<<30 || got.CPUs != 8 {
		t.Fatalf("Resolve = %+v, %v", got, err)
	}
}

func TestBadFlags(t *testing.T) {
	for _, f := range []Flags{{RAM: "lots"}, {CPUs: -1}, {Storage: "tape"}} {
		if _, _, err := Resolve(Target{Engine: "postgres"}, f, Info{}); err == nil {
			t.Errorf("%+v: want error", f)
		}
	}
}

func TestParseMeminfo(t *testing.T) {
	got, err := parseMeminfo(strings.NewReader("MemTotal:  2048 kB\nMemFree: 1 kB\n"))
	if err != nil || got != 2<<20 {
		t.Fatalf("parseMeminfo = %d, %v", got, err)
	}
}
