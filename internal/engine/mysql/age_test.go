// SPDX-License-Identifier: FSL-1.1-ALv2

package mysql

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/tupora/tp-tuner/internal/engine"
)

func TestStoredAge(t *testing.T) {
	ctx := context.Background()
	v := vars()
	v.persisted["thread_cache_size"] = "9"
	v.age = "90.5"
	a := adapter(v)
	s, err := a.State(ctx, "thread_cache_size")
	if err != nil || s.StoredAge != 90500*time.Millisecond {
		t.Errorf("age = %v, %v", s.StoredAge, err)
	}
	v.age = nil
	if s, err = a.State(ctx, "thread_cache_size"); err != nil || s.StoredAge != 0 {
		t.Errorf("never set: %v, %v", s.StoredAge, err)
	}
	v.age = "90"
	v.fail[storedAgeSQL] = errors.New("denied")
	if s, err = a.State(ctx, "thread_cache_size"); err != nil || s.StoredAge != 0 {
		t.Errorf("unreadable: %v, %v", s.StoredAge, err)
	}
}

// A finished resize may leave the pool short by whole chunks, at most 0.5%.
func TestPoolShortByChunks(t *testing.T) {
	fast(t)
	ctx := context.Background()
	const want, chunk = "68719476736", 134217728
	for short, ok := range map[int]bool{0: true, chunk: true, 2 * chunk: true, 3 * chunk: false, 4096: false} {
		v := vars()
		v.global[poolChunkKey] = "134217728"
		v.short = short
		a := adapter(v)
		err := a.Set(ctx, bufferPool, want)
		if (err == nil) != ok {
			t.Errorf("short %d: %v", short, err)
		}
		if !ok {
			continue
		}
		if s, err := a.State(ctx, bufferPool); err != nil || s.Problem != "" || !s.Is(want) {
			t.Errorf("short %d: state %+v, %v", short, s, err)
		}
		// Restore takes the same shortfall, and does not set the pool twice.
		v.ran = nil
		old := want
		err = a.Restore(ctx, bufferPool, engine.SettingState{Live: want, Persisted: &old})
		if err != nil || len(v.ran) != 1 {
			t.Errorf("short %d: restore %v, ran %q", short, err, v.ran)
		}
		live := v.global[bufferPool]
		v.ran = nil
		if err := a.Restore(ctx, bufferPool, engine.SettingState{Live: live, Persisted: &old}); err != nil ||
			len(v.ran) != 1 {
			t.Errorf("short %d: restore of a short pool %v, ran %q", short, err, v.ran)
		}
	}
}

func TestResizeUnderWayIsBusy(t *testing.T) {
	v := vars()
	v.resize = []string{"Resizing buffer pool from a to b."}
	s, err := adapter(v).State(context.Background(), bufferPool)
	if err != nil || s.Busy == "" {
		t.Errorf("state = %+v, %v", s, err)
	}
}
