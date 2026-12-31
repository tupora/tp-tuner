// SPDX-License-Identifier: FSL-1.1-ALv2

// Package safety enforces the guardrails every recommendation passes through.
package safety

import (
	"slices"
	"time"

	"github.com/tupora/tp-tuner/internal/hostinfo"
	"github.com/tupora/tp-tuner/internal/knobs"
	"github.com/tupora/tp-tuner/internal/recommend"
)

// Setting is the current value of a server setting.
type Setting struct {
	Value string
	Unit  string
}

// Context is what the guardrails know about the target.
type Context struct {
	Catalog         *knobs.Catalog
	Version         string
	Host            hostinfo.Info
	Current         map[string]Setting
	RAMRatio        float64 // zero means DefaultRAMRatio
	Uptime          time.Duration
	Window          time.Duration // zero means the statistics cover the uptime
	ManagedService  string
	AllowDurability bool

	// SourceWindows is the age of each counter source that reports its own,
	// keyed by recommend.Evidence.Source. Zero means the start is unknown,
	// which caps confidence at medium.
	SourceWindows map[string]time.Duration
	// OldestWindows is the age of the earliest part of a summed source, zero
	// when unknown. The guardrails judge by SourceWindows; apply reads this one
	// to see whether counting began before a setting was last raised.
	OldestWindows map[string]time.Duration
}

type guard func([]recommend.Recommendation, Context) ([]recommend.Recommendation, []string)

// Apply runs the guardrails in a fixed order: durability, the 2x cap, the redo
// log disk note, the memory budget, the observation window and managed
// services. The disk note and the memory budget run after the cap because the
// cap changes the value that is applied, and can raise it. recs is not
// modified.
func Apply(recs []recommend.Recommendation, c Context) ([]recommend.Recommendation, []string) {
	out := slices.Clone(recs)
	for i := range out {
		out[i].Notes = slices.Clone(out[i].Notes)
	}
	var warnings []string
	for _, g := range []guard{guardDurability, guardCap, guardRedoDisk, guardMemory, guardWindow, guardManaged} {
		var w []string
		out, w = g(out, c)
		warnings = append(warnings, w...)
	}
	if out == nil {
		out = []recommend.Recommendation{}
	}
	return out, warnings
}
