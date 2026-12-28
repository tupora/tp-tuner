// SPDX-License-Identifier: FSL-1.1-ALv2

// Package hostinfo resolves the RAM, CPU count and storage type of a target.
package hostinfo

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strconv"
	"strings"
)

// Storage types.
const (
	StorageSSD  = "ssd"
	StorageNVMe = "nvme"
	StorageHDD  = "hdd"
)

// Info describes the host a database runs on. Zero fields are unknown.
type Info struct {
	RAMBytes int64
	CPUs     int
	Storage  string
}

// Flags are the raw --ram, --cpus and --storage values; zero means unset.
type Flags struct {
	RAM     string
	CPUs    int
	Storage string
}

// Target is the part of a target that decides how host info is resolved.
type Target struct {
	Engine string
	Host   string
}

// Detection hooks, replaced in tests.
var (
	detectCPUs = runtime.NumCPU
	detectRAM  = localRAM
)

// ParseSize parses a memory size such as "16GB", "16GiB", "16G" or "512MB".
// All suffixes are binary multiples, as database memory settings are.
func ParseSize(s string) (int64, error) {
	str := strings.ToUpper(strings.TrimSpace(s))
	i := strings.IndexFunc(str, func(r rune) bool { return (r < '0' || r > '9') && r != '.' })
	if i <= 0 {
		return 0, fmt.Errorf("invalid size %q: want a number and a unit, for example 16GB", s)
	}
	shift := map[string]int{
		"K": 10, "KB": 10, "KIB": 10,
		"M": 20, "MB": 20, "MIB": 20,
		"G": 30, "GB": 30, "GIB": 30,
		"T": 40, "TB": 40, "TIB": 40,
	}
	n, err := strconv.ParseFloat(str[:i], 64)
	bits, ok := shift[strings.TrimSpace(str[i:])]
	if err != nil || !ok {
		return 0, fmt.Errorf("invalid size %q: want a number and a unit, for example 16GB", s)
	}
	v := n * float64(int64(1)<<bits)
	if v < 1 || v >= math.MaxInt64 {
		return 0, fmt.Errorf("invalid size %q: out of range", s)
	}
	return int64(v), nil
}

// IsLocal reports whether host is this machine: empty, a unix socket path,
// "localhost" or a loopback address.
func IsLocal(host string) bool {
	if host == "" || strings.HasPrefix(host, "/") || strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && ip.IsLoopback()
}

// Resolve combines flags, engine-reported values and, for local targets,
// detection on this machine. Flags win. PostgreSQL and MySQL do not report
// host RAM or CPU over SQL, so remote targets need --ram and --cpus. The
// returned warnings name every value that was detected locally.
func Resolve(t Target, f Flags, reported Info) (Info, []string, error) {
	info, err := fromFlags(f)
	if err != nil {
		return Info{}, nil, err
	}
	var warnings []string
	sqlOnly := slices.Contains([]string{"postgres", "mysql"}, t.Engine)
	if !sqlOnly {
		if info.RAMBytes == 0 {
			info.RAMBytes = reported.RAMBytes
		}
		if info.CPUs == 0 {
			info.CPUs = reported.CPUs
		}
		if info.Storage == "" {
			info.Storage = reported.Storage
		}
		return info, nil, nil
	}

	if IsLocal(t.Host) {
		if info.RAMBytes == 0 {
			ram, err := detectRAM()
			if err != nil {
				return Info{}, nil, fmt.Errorf("cannot detect RAM on this machine (%w): pass --ram", err)
			}
			info.RAMBytes = ram
			warnings = append(warnings, "RAM was detected on this machine; pass --ram if the database runs in a container, VM or through a tunnel")
		}
		if info.CPUs == 0 {
			info.CPUs = detectCPUs()
			warnings = append(warnings, "CPU count was detected on this machine; pass --cpus if the database runs elsewhere")
		}
		return info, warnings, nil
	}

	var missing []string
	if info.RAMBytes == 0 {
		missing = append(missing, "--ram")
	}
	if info.CPUs == 0 {
		missing = append(missing, "--cpus")
	}
	if len(missing) > 0 {
		return Info{}, nil, fmt.Errorf("remote %s target %q: host RAM and CPU are not available over SQL, pass %s",
			t.Engine, t.Host, strings.Join(missing, " and "))
	}
	return info, nil, nil
}

func fromFlags(f Flags) (Info, error) {
	var info Info
	if f.RAM != "" {
		ram, err := ParseSize(f.RAM)
		if err != nil {
			return Info{}, fmt.Errorf("--ram: %w", err)
		}
		info.RAMBytes = ram
	}
	if f.CPUs < 0 {
		return Info{}, errors.New("--cpus must be positive")
	}
	info.CPUs = f.CPUs
	switch s := strings.ToLower(f.Storage); s {
	case "", StorageSSD, StorageNVMe, StorageHDD:
		info.Storage = s
	default:
		return Info{}, fmt.Errorf("--storage must be ssd, nvme or hdd, not %q", f.Storage)
	}
	return info, nil
}

func localRAM() (int64, error) {
	switch runtime.GOOS {
	case "linux":
		f, err := os.Open("/proc/meminfo")
		if err != nil {
			return 0, err
		}
		defer func() { _ = f.Close() }()
		return parseMeminfo(f)
	case "darwin":
		out, err := exec.Command("/usr/sbin/sysctl", "-n", "hw.memsize").Output()
		if err != nil {
			return 0, err
		}
		return strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
	}
	return 0, fmt.Errorf("not supported on %s", runtime.GOOS)
}

func parseMeminfo(r io.Reader) (int64, error) {
	s := bufio.NewScanner(r)
	for s.Scan() {
		fields := strings.Fields(s.Text())
		if len(fields) >= 2 && fields[0] == "MemTotal:" {
			kb, err := strconv.ParseInt(fields[1], 10, 64)
			return kb << 10, err
		}
	}
	return 0, errors.New("MemTotal not found")
}
