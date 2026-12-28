// SPDX-License-Identifier: FSL-1.1-ALv2

package cli

import (
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

func TestNoSecretFlags(t *testing.T) {
	var walk func(c *cobra.Command)
	walk = func(c *cobra.Command) {
		check := func(f *pflag.Flag) {
			name := strings.ToLower(f.Name)
			for _, word := range []string{"password", "passwd", "secret", "token", "dsn"} {
				if strings.Contains(name, word) {
					t.Errorf("command %q defines secret flag --%s", c.CommandPath(), f.Name)
				}
			}
		}
		c.Flags().VisitAll(check)
		c.PersistentFlags().VisitAll(check)
		for _, sub := range c.Commands() {
			walk(sub)
		}
	}
	walk(NewRootCmd())
}
