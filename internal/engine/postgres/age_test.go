// SPDX-License-Identifier: FSL-1.1-ALv2

package postgres

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"
)

func TestStoredAge(t *testing.T) {
	ctx := context.Background()
	query := fmt.Sprintf(stateSQLFormat, parameterPrivilege)
	state := func(persisted any, age rows, fail error) time.Duration {
		t.Helper()
		q := healthy(16)
		q.results[query] = rows{{"setting": "4096", "source": "configuration file", "context": "user",
			"persisted": persisted, "may_alter": true}}
		q.results[storedAgeSQL] = age
		if fail != nil {
			q.errs[storedAgeSQL] = fail
		}
		s, err := adapter(q).State(ctx, "work_mem")
		if err != nil {
			t.Fatal(err)
		}
		return s.StoredAge
	}
	// The file's time is cut to whole seconds, so a second is taken off.
	if got := state("4MB", rows{{"age": 90.5}}, nil); got != 89500*time.Millisecond {
		t.Errorf("age = %v", got)
	}
	for name, got := range map[string]time.Duration{
		"no entry":   state(nil, rows{{"age": 90.0}}, nil),
		"no file":    state("4MB", rows{{"age": nil}}, nil),
		"unreadable": state("4MB", nil, errors.New("permission denied")),
	} {
		if got != 0 {
			t.Errorf("%s: %v", name, got)
		}
	}
}
