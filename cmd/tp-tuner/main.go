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
// A hangup the command was started to ignore, as by nohup, stays ignored:
// subscribing to it would take that back.
func stopSignals() []os.Signal {
	signals := []os.Signal{os.Interrupt, syscall.SIGTERM}
	if !signal.Ignored(syscall.SIGHUP) {
		signals = append(signals, syscall.SIGHUP)
	}
	return signals
}

func main() {
	// The first interrupt cancels the command, which finishes and records a
	// change it has begun; a second one ends the process at once.
	ctx, stop := signal.NotifyContext(context.Background(), stopSignals()...)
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
