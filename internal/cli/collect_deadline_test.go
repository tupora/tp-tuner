// SPDX-License-Identifier: FSL-1.1-ALv2

package cli

import (
	"bytes"
	"context"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/tupora/tp-tuner/internal/config"
	"github.com/tupora/tp-tuner/internal/engine"
	"github.com/tupora/tp-tuner/internal/engine/fake"
	"github.com/tupora/tp-tuner/internal/store"
)

// slow is a fake adapter whose collections take a moment.
type slow struct{ *fake.Adapter }

func (a slow) Collect(ctx context.Context) (engine.Snapshot, error) {
	select {
	case <-ctx.Done():
		return engine.Snapshot{}, ctx.Err()
	case <-time.After(10 * time.Millisecond):
	}
	snap, err := a.Adapter.Collect(ctx)
	snap.CollectedAt = time.Now()
	return snap, err
}

// When the interval divides the duration, the last tick fires at the deadline,
// which may be before the context reports it. The last snapshot covers that
// moment. The order of the two is a matter of chance, so the run is repeated.
func TestCollectStartsNothingAtTheDeadline(t *testing.T) {
	useFake(t, fake.New()) // for the reconnect after a failure
	for range 40 {
		synctest.Test(t, func(t *testing.T) {
			s, err := store.Open(filepath.Join(t.TempDir(), "snapshots.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = s.Close() }()
			var out bytes.Buffer
			c := collection{
				name: "prod", target: config.Target{Engine: "postgres"}, store: s, errOut: &out,
				interval: time.Second, duration: 3 * time.Second, timeout: time.Minute,
				adapter: slow{fake.New()},
			}
			if err := c.run(t.Context()); err != nil {
				t.Fatal(err)
			}
			// The first, one at each of two ticks and the last.
			if out.Len() != 0 || c.stored != 4 {
				t.Fatalf("stored %d, output = %q", c.stored, out.String())
			}
		})
		if t.Failed() {
			return
		}
	}
}
