// SPDX-License-Identifier: FSL-1.1-ALv2

package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/tupora/tp-tuner/internal/config"
	"github.com/tupora/tp-tuner/internal/engine"
	"github.com/tupora/tp-tuner/internal/store"
)

func init() { Register(newCollectCmd) }

func newCollectCmd() *cobra.Command {
	var interval, duration, retention, timeout string
	cmd := &cobra.Command{
		Use:   "collect <target>",
		Short: "Save metric snapshots of a target to the local store",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c := collection{name: args[0], errOut: cmd.ErrOrStderr()}
			var err error
			if c.interval, err = durationFlag("interval", interval, false); err != nil {
				return err
			}
			if c.duration, err = durationFlag("duration", duration, false); err != nil {
				return err
			}
			if c.retention, err = durationFlag("retention", retention, true); err != nil {
				return err
			}
			if c.timeout, err = durationFlag("timeout", timeout, false); err != nil {
				return err
			}
			if c.target, err = loadTarget(c.name); err != nil {
				return err
			}
			path, err := store.DefaultPath()
			if err != nil {
				return err
			}
			if c.store, err = store.Open(path); err != nil {
				return err
			}
			defer func() { _ = c.store.Close() }()

			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			if err := c.run(ctx); err != nil {
				return err
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "stored %d snapshot(s) of %s in %s\n", c.stored, c.name, path)
			return err
		},
	}
	f := cmd.Flags()
	f.StringVar(&interval, "interval", "60s", "time between snapshots")
	f.StringVar(&duration, "duration", "24h", "how long to collect, for example 24h or 7d")
	f.StringVar(&retention, "retention", "30d", "delete snapshots of this target older than this; 0 keeps all")
	f.StringVar(&timeout, "timeout", "30s", "give up on a collection that takes longer than this")
	return cmd
}

// collection is one run of "collect".
type collection struct {
	name      string
	target    config.Target
	store     *store.Store
	errOut    io.Writer
	interval  time.Duration
	duration  time.Duration
	retention time.Duration
	timeout   time.Duration // limit for connecting and reading one snapshot

	adapter engine.Adapter // nil until connected
	done    func()         // closes adapter
	stored  int
}

// run collects until the duration has passed or ctx is canceled. Only a
// failure of the first snapshot is returned.
func (c *collection) run(ctx context.Context) error {
	defer c.disconnect()
	end := time.NewTimer(c.duration)
	defer end.Stop()
	tick := time.NewTicker(c.interval)
	defer tick.Stop()
	for {
		if err := c.snapshot(ctx); err != nil && ctx.Err() == nil {
			if c.stored == 0 {
				return err
			}
			c.warn("collection failed: %v", err)
			c.disconnect() // reconnect on the next tick
		}
		select {
		case <-ctx.Done():
			return nil
		case <-end.C:
			return nil
		case <-tick.C:
		}
	}
}

// read connects if needed and reads one snapshot within the timeout.
func (c *collection) read(ctx context.Context) (engine.Snapshot, error) {
	limited, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	snap, err := c.connectAndCollect(limited)
	// An interrupt cancels ctx and is not a timeout. The cause is dropped
	// because it can name the server.
	if err != nil && ctx.Err() == nil && errors.Is(limited.Err(), context.DeadlineExceeded) {
		return engine.Snapshot{}, fmt.Errorf("collection timed out after %s", c.timeout)
	}
	return snap, err
}

func (c *collection) connectAndCollect(ctx context.Context) (engine.Snapshot, error) {
	if c.adapter == nil {
		a, done, err := connect(ctx, c.target)
		if err != nil {
			return engine.Snapshot{}, err
		}
		c.adapter, c.done = a, done
	}
	return c.adapter.Collect(ctx)
}

// snapshot collects and stores one snapshot, then prunes old ones.
func (c *collection) snapshot(ctx context.Context) error {
	snap, err := c.read(ctx)
	if err != nil {
		return err
	}
	if c.stored == 0 {
		for _, w := range snap.Warnings {
			c.warn("%s", w)
		}
	}
	// A snapshot that was read is stored even when an interrupt arrives now.
	save := context.WithoutCancel(ctx)
	if err := c.store.Save(save, c.name, c.target.Engine, snap, engine.MetricKinds(c.target.Engine)); err != nil {
		return err
	}
	c.stored++
	if c.retention > 0 {
		if _, err := c.store.Prune(save, c.name, now().Add(-c.retention)); err != nil {
			c.warn("%v", err)
		}
	}
	return nil
}

func (c *collection) disconnect() {
	if c.done != nil {
		c.done()
	}
	c.adapter, c.done = nil, nil
}

func (c *collection) warn(format string, args ...any) {
	_, _ = fmt.Fprintf(c.errOut, "warning: "+format+"\n", args...)
}
