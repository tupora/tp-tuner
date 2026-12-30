// SPDX-License-Identifier: FSL-1.1-ALv2

package postgres

import (
	"context"
	"fmt"
	"math/big"
	"slices"
	"strings"

	"github.com/tupora/tp-tuner/internal/engine"
	"github.com/tupora/tp-tuner/internal/recommend"
)

// waitingSQL pairs the last entry of each setting in postgresql.auto.conf with
// the running value. A row without an entry is a value that still comes from
// the file after the entry was removed.
const waitingSQL = `SELECT coalesce(s.name, f.name) AS name, f.setting AS stored, s.setting AS live,
       s.unit, s.context,
       coalesce(s.sourcefile = current_setting('data_directory') || '/postgresql.auto.conf', false) AS from_auto
FROM (SELECT DISTINCT ON (lower(name)) lower(name) AS name, setting FROM pg_file_settings
      WHERE sourcefile = current_setting('data_directory') || '/postgresql.auto.conf'
      ORDER BY lower(name), seqno DESC) AS f
FULL JOIN pg_settings s ON lower(s.name) = f.name
WHERE f.name IS NOT NULL OR s.sourcefile = current_setting('data_directory') || '/postgresql.auto.conf'
ORDER BY 1`

// waiting refuses while postgresql.auto.conf holds a change that a reload
// would activate and that is not own's. What it cannot prove to be in effect
// counts as waiting. It names settings only: values in that file can hold
// passwords.
func (a *Adapter) waiting(ctx context.Context, own engine.Owned) error {
	rows, err := a.q.Query(ctx, waitingSQL)
	if err != nil {
		return fmt.Errorf("check postgresql.auto.conf for changes that were not loaded: %w; %s", err, applyGrants)
	}
	var names []string
	for _, r := range rows {
		// A reload does not activate these.
		if text(r["context"]) == "postmaster" {
			continue
		}
		name := text(r["name"])
		var stored *string
		if v, ok := r["stored"].(string); ok {
			stored = &v
		}
		if states, ok := own[strings.ToLower(name)]; ok && holds(states, stored) {
			continue
		}
		fromAuto, _ := r["from_auto"].(bool)
		if stored != nil && fromAuto && inEffect(*stored, text(r["live"]), text(r["unit"])) {
			continue
		}
		names = append(names, name)
	}
	if len(names) == 0 {
		return nil
	}
	return fmt.Errorf("postgresql.auto.conf has changes that were not loaded, to: %s; reloading would activate "+
		"them too, so review them and run SELECT pg_reload_conf()", strings.Join(names, ", "))
}

// holds reports whether the entry, nil when there is none, is one of states.
func holds(states []*string, entry *string) bool {
	return slices.ContainsFunc(states, func(s *string) bool {
		if s == nil || entry == nil {
			return s == nil && entry == nil
		}
		return engine.SameValue(*s, *entry)
	})
}

// inEffect reports whether a value as written in a file is the running one,
// which pg_settings shows as a number of unit.
func inEffect(written, running, unit string) bool {
	if engine.SameValue(written, running) {
		return true
	}
	// A memory size such as 64MB.
	written = strings.TrimSpace(written)
	end := strings.LastIndexAny(written, "0123456789") + 1
	from, okFrom := recommend.UnitBytes(strings.TrimSpace(written[end:]))
	to, okTo := recommend.UnitBytes(unit)
	x, okX := new(big.Rat).SetString(written[:end])
	y, okY := new(big.Rat).SetString(running)
	if !okFrom || !okTo || !okX || !okY {
		return false
	}
	return x.Mul(x, big.NewRat(from, 1)).Cmp(y.Mul(y, big.NewRat(to, 1))) == 0
}
