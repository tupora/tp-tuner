// SPDX-License-Identifier: FSL-1.1-ALv2

// Command tp-tuner tunes database and search engine configurations.
package main

import (
	"os"

	"github.com/tupora/tp-tuner/internal/cli"
)

func main() {
	if err := cli.NewRootCmd().Execute(); err != nil {
		os.Exit(1)
	}
}
