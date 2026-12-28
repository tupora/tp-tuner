// SPDX-License-Identifier: FSL-1.1-ALv2

package cli

import (
	"strings"
	"testing"
)

func TestSourceHelpNamesPrometheusEngines(t *testing.T) {
	usage := newRecommendCmd().Flags().Lookup("source").Usage
	if !strings.Contains(usage, "PostgreSQL only") {
		t.Errorf("--source help = %q", usage)
	}
}
