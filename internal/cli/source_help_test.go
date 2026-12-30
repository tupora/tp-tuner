// SPDX-License-Identifier: FSL-1.1-ALv2

package cli

import (
	"strings"
	"testing"
)

func TestSourceHelpNamesPrometheusEngines(t *testing.T) {
	usage := newRecommendCmd().Flags().Lookup("source").Usage
	// Both engines have a mapping, so the help names no exception.
	if !strings.Contains(usage, "prometheus") || strings.Contains(usage, "only") {
		t.Errorf("--source help = %q", usage)
	}
}
