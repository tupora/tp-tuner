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

// stopSignals end a command: a change already begun is finished and recorded.
var stopSignals = []os.Signal{os.Interrupt, syscall.SIGTERM, syscall.SIGHUP}

func main() {
	// The first interrupt cancels the command, which finishes and records a
	// change it has begun; a second one ends the process at once.
	ctx, stop := signal.NotifyContext(context.Background(), stopSignals...)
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
