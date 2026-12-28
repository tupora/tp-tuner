// SPDX-License-Identifier: FSL-1.1-ALv2

package postgres

import (
	"context"
	"fmt"

	"github.com/tupora/tp-tuner/internal/engine"
)

const settingsSQL = `SELECT name, setting, coalesce(unit, '') AS unit, context,
       coalesce(min_val, '') AS min_val, coalesce(max_val, '') AS max_val
FROM pg_settings`

// CurrentConfig reads pg_settings.
func (a *Adapter) CurrentConfig(ctx context.Context) (engine.Config, error) {
	if _, err := a.version(ctx); err != nil {
		return engine.Config{}, err
	}
	rows, err := a.q.Query(ctx, settingsSQL)
	if err != nil {
		return engine.Config{}, fmt.Errorf("read pg_settings: %w", err)
	}
	c := engine.Config{Settings: make(map[string]engine.Setting, len(rows))}
	for _, r := range rows {
		c.Settings[text(r["name"])] = engine.Setting{
			Value:   text(r["setting"]),
			Unit:    text(r["unit"]),
			Context: text(r["context"]),
			Min:     text(r["min_val"]),
			Max:     text(r["max_val"]),
		}
	}
	return c, nil
}
