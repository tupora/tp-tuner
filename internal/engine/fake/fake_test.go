// SPDX-License-Identifier: FSL-1.1-ALv2

package fake_test

import (
	"context"
	"errors"
	"testing"

	"github.com/tupora/tp-tuner/internal/engine"
	"github.com/tupora/tp-tuner/internal/engine/fake"
)

var _ engine.Adapter = (*fake.Adapter)(nil)

func TestOpenThroughRegistry(t *testing.T) {
	ctx := context.Background()
	engine.Register("fake-test", func(context.Context, engine.Params) (engine.Adapter, error) {
		return fake.New(), nil
	})
	a, err := engine.Open(ctx, "fake-test", engine.Params{})
	if err != nil {
		t.Fatal(err)
	}
	if info, err := a.Inspect(ctx); err != nil || info.Version != "16.4" {
		t.Fatalf("Inspect = %+v, %v", info, err)
	}
	if err := a.Apply(ctx, nil); !errors.Is(err, engine.ErrNotImplemented) {
		t.Fatalf("Apply = %v, want ErrNotImplemented", err)
	}
	if _, err := engine.Open(ctx, "nope", engine.Params{}); err == nil {
		t.Fatal("want error for unknown engine")
	}
}
