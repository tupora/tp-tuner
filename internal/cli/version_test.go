// SPDX-License-Identifier: FSL-1.1-ALv2

package cli

import (
	"runtime/debug"
	"testing"
)

func TestResolveVersion(t *testing.T) {
	buildInfo := func(v string) *debug.BuildInfo {
		return &debug.BuildInfo{Main: debug.Module{Version: v}}
	}

	tests := []struct {
		name    string
		ldflags string
		info    *debug.BuildInfo
		want    string
	}{
		{"ldflags override wins", "v9.9.9", buildInfo("v1.2.3"), "v9.9.9"},
		{"module version used", "dev", buildInfo("v1.2.3"), "v1.2.3"},
		{"devel falls back to dev", "dev", buildInfo("(devel)"), "dev"},
		{"empty falls back to dev", "dev", buildInfo(""), "dev"},
		{"no build info falls back to dev", "dev", nil, "dev"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := resolveVersion(tt.ldflags, tt.info); got != tt.want {
				t.Fatalf("resolveVersion(%q) = %q, want %q", tt.ldflags, got, tt.want)
			}
		})
	}
}
