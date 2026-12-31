// SPDX-License-Identifier: FSL-1.1-ALv2

//go:build !windows

package main

import (
	"context"
	"os/signal"
	"syscall"
	"testing"
	"time"
)

// A lost terminal ends a command as an interrupt does; without this the signal
// would end the process, the test's included.
func TestHangupStopsTheCommand(t *testing.T) {
	ctx, stop := signal.NotifyContext(context.Background(), stopSignals...)
	defer stop()
	if err := syscall.Kill(syscall.Getpid(), syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ctx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("SIGHUP did not cancel")
	}
}
