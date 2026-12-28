// SPDX-License-Identifier: FSL-1.1-ALv2

package cli

import (
	"context"
	"fmt"
	"io"

	"github.com/tupora/tp-tuner/internal/config"
	"github.com/tupora/tp-tuner/internal/engine"

	_ "github.com/tupora/tp-tuner/internal/engine/mysql"    // registers the adapter and rules
	_ "github.com/tupora/tp-tuner/internal/engine/postgres" // registers the adapter and rules
)

// openAdapter is replaced in tests.
var openAdapter = engine.Open

func loadTarget(name string) (config.Target, error) {
	path, err := config.Path()
	if err != nil {
		return config.Target{}, err
	}
	c, err := config.Load(path)
	if err != nil {
		return config.Target{}, fmt.Errorf("%w (define targets in %s or set %s)", err, path, config.EnvPath)
	}
	return c.Target(name)
}

// connect opens the adapter of a target. The returned function closes it.
func connect(ctx context.Context, t config.Target) (engine.Adapter, func(), error) {
	password, err := t.ResolveSecret()
	if err != nil {
		return nil, nil, err
	}
	a, err := openAdapter(ctx, t.Engine, engine.Params{
		Host: t.Host, Port: t.Port, User: t.User,
		Database: t.Database, SSLMode: t.SSLMode, Password: password,
	})
	if err != nil {
		return nil, nil, err
	}
	closer := func() {
		if c, ok := a.(io.Closer); ok {
			_ = c.Close()
		}
	}
	return a, closer, nil
}
