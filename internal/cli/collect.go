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
			if len(engine.MetricKinds(c.target.Engine)) == 0 {
				c.warn("engine %q declares no metric kinds yet: the snapshots are stored, "+
					"but recommend --source %s cannot use them", c.target.Engine, sourceSnapshots)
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

// run stores one snapshot at once, then one per interval, and a last one when
// the duration has passed since the first: the snapshots then span at least the
// duration. Canceling ctx stops it without a last snapshot. Only a failure of
// the first snapshot is returned.
func (c *collection) run(ctx context.Context) error {
	defer c.disconnect()
	if err := c.snapshot(ctx); err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return err
	}
	// Collections during the run end with it, so that a stalled one cannot
	// delay the last snapshot.
	running, cancel := context.WithTimeout(ctx, c.duration)
	defer cancel()
	tick := time.NewTicker(c.interval)
	defer tick.Stop()
	for running.Err() == nil {
		select {
		case <-running.Done():
		case <-tick.C:
			// A tick due at the deadline can arrive before the context says it
			// expired; the last snapshot covers that moment. The clock is the
			// real one, not now, which tests replace.
			if end, _ := running.Deadline(); running.Err() == nil && time.Now().Before(end) {
				c.attempt(ctx, running)
			}
		}
	}
	if ctx.Err() == nil {
		c.attempt(ctx, ctx) // the last one, bounded by the timeout only
	}
	return nil
}

// attempt takes a snapshot within limit and reports a failure, unless the run
// was interrupted through ctx.
func (c *collection) attempt(ctx, limit context.Context) {
	if err := c.snapshot(limit); err != nil && ctx.Err() == nil {
		c.warn("collection failed: %v", err)
		c.disconnect() // reconnect next time
	}
}

// read connects if needed and reads one snapshot within the timeout.
func (c *collection) read(ctx context.Context) (engine.Snapshot, error) {
	limited, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	snap, err := c.connectAndCollect(limited)
	// An interrupt cancels ctx and is neither case. The cause is dropped
	// because it can name the server.
	switch {
	case err == nil:
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		err = errors.New("collection cut off at the end of the run")
	case ctx.Err() == nil && errors.Is(limited.Err(), context.DeadlineExceeded):
		err = fmt.Errorf("collection timed out after %s", c.timeout)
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
