// SPDX-License-Identifier: FSL-1.1-ALv2

// Command tp-tuner tunes database and search engine configurations.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/tupora/tp-tuner/internal/cli"
)

func main() {
	// The first interrupt cancels the command, which finishes and records a
	// change it has begun; a second one ends the process at once.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	go func() {
		<-ctx.Done()
		stop()
	}()
	err := cli.NewRootCmd().ExecuteContext(ctx)
	stop()
	if err != nil {
		os.Exit(1)
	}
}
