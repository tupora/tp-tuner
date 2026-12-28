// SPDX-License-Identifier: FSL-1.1-ALv2

// Package rules holds the registry of typed tuning rules.
package rules

import (
	"cmp"
	"slices"
	"sync"

	"github.com/tupora/tp-tuner/internal/engine"
	"github.com/tupora/tp-tuner/internal/hostinfo"
	"github.com/tupora/tp-tuner/internal/knobs"
	"github.com/tupora/tp-tuner/internal/recommend"
)

// Workload profiles.
const (
	ProfileAuto  = "auto"
	ProfileOLTP  = "oltp"
	ProfileOLAP  = "olap"
	ProfileMixed = "mixed"
)

// Input is everything a rule may look at.
type Input struct {
	Version  string
	Snapshot engine.Snapshot
	Config   engine.Config
	HostInfo hostinfo.Info
	Catalog  *knobs.Catalog
	Profile  string
}

// Rule produces recommendations for one engine.
type Rule interface {
	ID() string
	Engine() string
	Applies(version string) bool
	Evaluate(in Input) []recommend.Recommendation
}

// Registry is a set of rules.
type Registry struct {
	mu    sync.RWMutex
	rules map[string]Rule
}

// Register adds a rule. It panics on a duplicate ID.
func (r *Registry) Register(rule Rule) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.rules == nil {
		r.rules = map[string]Rule{}
	}
	if _, ok := r.rules[rule.ID()]; ok {
		panic("rule registered twice: " + rule.ID())
	}
	r.rules[rule.ID()] = rule
}

// For returns the rules that apply to an engine version, ordered by ID.
func (r *Registry) For(engineName, version string) []Rule {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var out []Rule
	for _, rule := range r.rules {
		if rule.Engine() == engineName && rule.Applies(version) {
			out = append(out, rule)
		}
	}
	slices.SortFunc(out, func(a, b Rule) int { return cmp.Compare(a.ID(), b.ID()) })
	return out
}

// Run evaluates every applicable rule. Results are ordered by rule ID, then
// in the order each rule returns them.
func (r *Registry) Run(engineName string, in Input) []recommend.Recommendation {
	out := []recommend.Recommendation{}
	for _, rule := range r.For(engineName, in.Version) {
		out = append(out, rule.Evaluate(in)...)
	}
	return out
}

// Default is the registry engines add their rules to.
var Default = &Registry{}

// Register adds a rule to the default registry.
func Register(rule Rule) { Default.Register(rule) }

// For returns the applicable rules of the default registry.
func For(engineName, version string) []Rule { return Default.For(engineName, version) }

// Run evaluates the default registry.
func Run(engineName string, in Input) []recommend.Recommendation {
	return Default.Run(engineName, in)
}
