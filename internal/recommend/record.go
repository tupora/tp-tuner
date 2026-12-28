// SPDX-License-Identifier: FSL-1.1-ALv2

// Package recommend defines the recommendation record shared by rules,
// safety guardrails and report renderers.
package recommend

import (
	"fmt"
	"slices"
	"time"
)

// Confidence says how strongly the evidence supports a recommendation.
type Confidence string

// Confidence levels.
const (
	ConfidenceHigh   Confidence = "high"
	ConfidenceMedium Confidence = "medium"
	ConfidenceLow    Confidence = "low"
)

// UnmarshalText rejects unknown confidence levels.
func (c *Confidence) UnmarshalText(b []byte) error {
	return unmarshalEnum(c, b, "confidence", ConfidenceHigh, ConfidenceMedium, ConfidenceLow)
}

// Risk says how much can go wrong when a recommendation is applied.
type Risk string

// Risk levels.
const (
	RiskSafe      Risk = "safe"
	RiskCaution   Risk = "caution"
	RiskDangerous Risk = "dangerous"
)

// UnmarshalText rejects unknown risk levels.
func (r *Risk) UnmarshalText(b []byte) error {
	return unmarshalEnum(r, b, "risk", RiskSafe, RiskCaution, RiskDangerous)
}

// ApplyMethod says how a recommendation is put into effect.
type ApplyMethod string

// Apply methods.
const (
	ApplyAlterSystem ApplyMethod = "alter-system"
	ApplyAdviceOnly  ApplyMethod = "advice-only"
	ApplySetPersist  ApplyMethod = "set-persist"
	ApplyMyCnf       ApplyMethod = "my-cnf"
)

// UnmarshalText rejects unknown apply methods.
func (a *ApplyMethod) UnmarshalText(b []byte) error {
	return unmarshalEnum(a, b, "apply method", ApplyAlterSystem, ApplyAdviceOnly, ApplySetPersist, ApplyMyCnf)
}

func unmarshalEnum[T ~string](dst *T, b []byte, kind string, valid ...T) error {
	v := T(b)
	if !slices.Contains(valid, v) {
		return fmt.Errorf("unknown %s %q", kind, b)
	}
	*dst = v
	return nil
}

// Evidence is one observed value that supports a recommendation.
type Evidence struct {
	Metric string `json:"metric"`
	Value  string `json:"value"`
	Window string `json:"window"`
	// Source is the statistics view a counter was read from, so that the
	// guardrails can judge how long it has been counting. It is not reported.
	Source string `json:"-"`
}

// Recommendation is a single proposed knob change. Current and Recommended
// are expressed in Unit.
type Recommendation struct {
	Knob            string      `json:"knob"`
	Current         string      `json:"current"`
	Recommended     string      `json:"recommended"`
	Unit            string      `json:"unit"`
	Reason          string      `json:"reason"`
	Evidence        []Evidence  `json:"evidence"`
	Confidence      Confidence  `json:"confidence"`
	Risk            Risk        `json:"risk"`
	RequiresRestart bool        `json:"requires_restart"`
	ApplyMethod     ApplyMethod `json:"apply_method"`
	Notes           []string    `json:"notes,omitempty"`
}

// Report is the result of analyzing one target.
type Report struct {
	Target          string           `json:"target"`
	Engine          string           `json:"engine"`
	Version         string           `json:"version"`
	GeneratedAt     time.Time        `json:"generated_at"`
	Warnings        []string         `json:"warnings,omitempty"`
	Recommendations []Recommendation `json:"recommendations"`
}
