// SPDX-License-Identifier: FSL-1.1-ALv2

// Package engine defines the contract every database engine implements.
package engine

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"
)

// Adapter is one connection to one database server. Only the methods of
// Changer change it.
type Adapter interface {
	// Inspect checks connectivity and describes the server.
	Inspect(ctx context.Context) (InspectResult, error)
	// Collect reads the metrics the rules use as evidence.
	Collect(ctx context.Context) (Snapshot, error)
	// CurrentConfig reads the current settings.
	CurrentConfig(ctx context.Context) (Config, error)
	Changer
}

// Replication roles reported in Topology.Role.
const (
	RolePrimary = "primary"
	RoleReplica = "replica"
)

// Topology describes the role of the server in replication.
type Topology struct {
	Role     string // RolePrimary, RoleReplica, or "unknown" when it cannot be told
	Replicas int
}

// Privilege names a privilege or extension the adapter is missing.
type Privilege struct {
	Name   string
	Detail string
}

// InspectResult describes a server.
type InspectResult struct {
	Version           string
	Topology          Topology
	ManagedService    string // empty when self-managed
	MissingPrivileges []Privilege
	Warnings          []string // what could not be read for another reason than a privilege
	Uptime            time.Duration
	Server            Identity // the connected server
	// Predecessors are the IDs of servers whose data this one continues. Only
	// engines whose replicas have IDs of their own need them.
	Predecessors []string
}

// Level says since when the samples of a history show a gauge at its last
// value.
type Level struct {
	Since time.Time // the first sample of the unbroken run at that value
	// Other is the last sample at another value, or of another server that did
	// not record the gauge; zero when there is none.
	Other time.Time
	First time.Time // the first sample that has the gauge
	Last  time.Time // the last sample that has the gauge
	Max   float64   // the highest value of all samples that have it
	// Rise is how far the gauge rose above the first sample of each unbroken
	// run of the data that has it, summed over the runs.
	Rise float64
}

// Span is a stretch of time between two samples.
type Span struct{ From, To time.Time }

// Snapshot is a set of metrics read at one point in time.
type Snapshot struct {
	Metrics     map[string]float64
	Collectors  []string // collectors that ran successfully
	Warnings    []string
	CollectedAt time.Time
	Uptime      time.Duration
	Server      Identity // the server a live read came from
	// Window is the age of the cumulative statistics when they were reset
	// after server start; zero means they cover the whole uptime, unless
	// Windows says the start is unknown. It covers the whole snapshot; for
	// PostgreSQL it is the current database's.
	Window time.Duration
	// Covered is set by history sources: the span of time the counter values
	// in Metrics are deltas over; zero for a live read.
	Covered time.Duration
	// From is set by history sources: when the first sample behind Covered was
	// taken. CollectedAt is when the last one was.
	From time.Time
	// Sampling is set by history sources: the usual time between the samples
	// behind Covered.
	Sampling time.Duration
	// Levels is set by history sources, for each gauge.
	Levels map[string]Level
	// Kept is set by history sources: the intervals the counters are summed
	// over, without those a restart or a reset made useless.
	Kept []Span
	// Handover is set by history sources when the samples are of more than one
	// server: the first of the unbroken run of the last server's.
	Handover time.Time
	// PrimarySince is set by history sources when another primary was seen at
	// the address: the first sample since the server last took it over. Unlike
	// Handover it is set too when that other one's samples were left out, as
	// after a failback, so it says nothing about the samples behind Covered.
	PrimarySince time.Time
	// Windows holds, per counter source such as "pg_stat_wal", how long its
	// counters had been accumulating at collection. Zero means the start is
	// unknown, which caps confidence at medium. A source without an entry is
	// covered by Window and Uptime. History sources set none.
	Windows map[string]time.Duration
	// OldestWindows holds, for a source whose counters are summed over parts
	// with their own start, how long ago the earliest of them began; zero means
	// that one is unknown. Windows has the latest. History sources set none.
	OldestWindows map[string]time.Duration
}

// Setting is one server setting as reported by the engine.
type Setting struct {
	Value   string
	Unit    string
	Context string
	Min     string
	Max     string
}

// Config holds the current settings keyed by name.
type Config struct {
	Settings map[string]Setting
}

// Params are the connection parameters for an adapter.
type Params struct {
	Host     string
	Port     int
	User     string
	Database string
	SSLMode  string
	Password string
}

// Factory opens an adapter.
type Factory func(ctx context.Context, p Params) (Adapter, error)

var (
	mu        sync.RWMutex
	factories = map[string]Factory{}
)

// Register adds the factory for an engine. It panics on a duplicate name.
func Register(name string, f Factory) {
	mu.Lock()
	defer mu.Unlock()
	if _, ok := factories[name]; ok {
		panic("engine registered twice: " + name)
	}
	factories[name] = f
}

// Open opens an adapter for the named engine.
func Open(ctx context.Context, name string, p Params) (Adapter, error) {
	mu.RLock()
	f, ok := factories[name]
	known := slices.Sorted(maps.Keys(factories))
	mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("unsupported engine %q (supported: %s)", name, strings.Join(known, ", "))
	}
	return f(ctx, p)
}
