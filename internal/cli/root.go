// SPDX-License-Identifier: FSL-1.1-ALv2

// Package cli builds the tp-tuner command tree.
package cli

import "github.com/spf13/cobra"

var registry []func() *cobra.Command

// Register adds a subcommand factory to the root command. Call it from init.
func Register(f func() *cobra.Command) {
	registry = append(registry, f)
}

// NewRootCmd returns the tp-tuner root command with all registered subcommands.
func NewRootCmd() *cobra.Command {
	root := &cobra.Command{
		Use:          "tp-tuner",
		Short:        "Tune database and search engine configurations",
		SilenceUsage: true,
	}
	for _, f := range registry {
		root.AddCommand(f())
	}
	return root
}
