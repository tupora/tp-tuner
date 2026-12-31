// SPDX-License-Identifier: FSL-1.1-ALv2

//go:build !windows

package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"testing"
	"time"
)

const (
	hangupChild = "TP_TUNER_HANGUP_CHILD"
	cancelled   = 3
)

// A lost terminal ends a command as an interrupt does, unless the command was
// started to ignore it, as under nohup. Each way is a child process, as that
// is inherited.
func TestHangup(t *testing.T) {
	if os.Getenv(hangupChild) != "" {
		ctx, stop := signal.NotifyContext(context.Background(), stopSignals()...)
		defer stop()
		if err := syscall.Kill(syscall.Getpid(), syscall.SIGHUP); err != nil {
			t.Fatal(err)
		}
		select {
		case <-ctx.Done():
			os.Exit(cancelled)
		case <-time.After(time.Second):
			os.Exit(0)
		}
	}
	// Caught here, a signal is at its default in a child, even if this test
	// itself was started to ignore it.
	caught := make(chan os.Signal, 1)
	signal.Notify(caught, syscall.SIGHUP)
	defer signal.Stop(caught)
	for name, tt := range map[string]struct {
		shell string
		want  int
	}{
		"not ignored": {`exec "$0" "$@"`, cancelled},
		"ignored":     {`trap "" HUP; exec "$0" "$@"`, 0},
	} {
		cmd := exec.Command("sh", "-c", tt.shell, os.Args[0], "-test.run=^TestHangup$")
		cmd.Env = append(os.Environ(), hangupChild+"=1")
		out, err := cmd.CombinedOutput()
		code := 0
		var exit *exec.ExitError
		switch {
		case errors.As(err, &exit):
			code = exit.ExitCode()
		case err != nil:
			t.Fatal(err)
		}
		if code != tt.want {
			t.Errorf("%s: exit %d, want %d\n%s", name, code, tt.want, out)
		}
	}
}
