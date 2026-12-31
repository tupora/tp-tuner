// SPDX-License-Identifier: FSL-1.1-ALv2

package mysql

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/tupora/tp-tuner/internal/change"
	"github.com/tupora/tp-tuner/internal/engine"
	"github.com/tupora/tp-tuner/internal/knobs"
	"github.com/tupora/tp-tuner/internal/recommend"
	"github.com/tupora/tp-tuner/internal/safety"
)

// SET_TIME of a setting nobody touched may be NULL or the time of the start,
// and neither may hold back a raise that rests on counters since the start.
func TestUntouchedSettingIsRaised(t *testing.T) {
	const up = 72 * time.Hour // as vars() has it
	catalog, err := knobs.Load(Name)
	if err != nil {
		t.Fatal(err)
	}
	type outcome int
	const (
		raised outcome = iota
		warned         // raised, with a warning
		refused
	)
	for name, c := range map[string]struct {
		source    string
		age       any
		history   time.Duration // zero for a live read
		persisted bool
		noUptime  bool
		want      outcome
	}{
		"default, NULL":                 {source: "COMPILED"},
		"default, at the start":         {source: "COMPILED", age: "259200"},
		"default, just after the start": {source: "COMPILED", age: "259195"},
		"default, just before it":       {source: "COMPILED", age: "259205"},
		"command line, NULL":            {source: "COMMAND_LINE"},
		"command line, at the start":    {source: "COMMAND_LINE", age: "259200"},
		"command line, just after":      {source: "COMMAND_LINE", age: "259195"},
		"command line, just before":     {source: "COMMAND_LINE", age: "259205"},
		"default, set since":            {source: "COMPILED", age: "3600", want: refused},
		"command line, set since":       {source: "COMMAND_LINE", age: "3600", want: refused},
		"SET GLOBAL":                    {source: "DYNAMIC", age: "3600", want: refused},
		"SET GLOBAL, at the start":      {source: "DYNAMIC", age: "259195", want: refused},
		"SET GLOBAL, time unknown":      {source: "DYNAMIC", want: refused},
		"uptime unreadable":             {source: "COMPILED", age: "259200", noUptime: true, want: refused},

		"history across a start, option file": {source: "GLOBAL", history: up + time.Hour, want: warned},
		"history across a start, command line": {source: "COMMAND_LINE", age: "259200",
			history: up + time.Hour, want: warned},
		"history across a start, default": {source: "COMPILED", history: up + time.Hour},
		"history since the start":         {source: "COMMAND_LINE", history: up},

		"persisted before the restart":        {source: "PERSISTED", age: "1000000", persisted: true},
		"persisted, loaded at the start":      {source: "PERSISTED", age: "259195", persisted: true},
		"persisted long ago, uptime unknown":  {source: "PERSISTED", age: "1000000", persisted: true, noUptime: true},
		"persisted, history across the start": {source: "PERSISTED", age: "259200", persisted: true, history: up + time.Hour, want: refused},
		"SET PERSIST":                         {source: "DYNAMIC", age: "3600", persisted: true, want: refused},

		// Stored samples are compared with SET_TIME itself.
		"persisted at the start, samples from just before": {source: "PERSISTED", age: "259200", persisted: true,
			history: up + 30*time.Second, want: refused},
		"persisted just before the start, samples before": {source: "PERSISTED", age: "259210", persisted: true,
			history: up + 30*time.Second, want: refused},
		"persisted at the start, samples well after": {source: "PERSISTED", age: "259200", persisted: true,
			history: up - time.Hour},
		"persisted before the samples": {source: "PERSISTED", age: "1000000", persisted: true,
			history: up + time.Hour},
		"SET PERSIST just after the start": {source: "DYNAMIC", age: "259195", persisted: true, want: refused},
		"SET PERSIST long before":          {source: "DYNAMIC", age: "1000000", persisted: true},
	} {
		v := vars()
		v.source, v.age = c.source, c.age
		v.global["innodb_io_capacity_max"] = "4000"
		if c.persisted {
			v.persisted["innodb_io_capacity"] = "200"
		}
		if c.noUptime {
			v.fail[uptimeSQL] = errors.New("boom")
		}
		in := change.Input{
			Guard:              safety.Context{Catalog: catalog, Version: "8.4.3", Uptime: up},
			AllowLowConfidence: true,
			Settings: map[string]engine.Setting{
				"innodb_io_capacity": {Value: "200"}, "innodb_io_capacity_max": {Value: "4000"},
			},
			Recs: []recommend.Recommendation{{
				Knob: "innodb_io_capacity", Current: "200", Recommended: "2000",
				ApplyMethod: recommend.ApplyAlterSystem,
				Evidence: []recommend.Evidence{{Metric: "status.Innodb_buffer_pool_wait_free", Value: "1",
					Window: "since server start"}},
			}},
		}
		if c.history > 0 {
			in.History = &change.History{Age: c.history}
		}
		got, err := change.Check(context.Background(), adapter(v), in, true)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		result := raised
		switch {
		case len(got.Plan.Apply) == 0:
			result = refused
		case len(got.Warnings) > 0:
			result = warned
			if !strings.Contains(got.Warnings[0], "apply does not refuse the raise") {
				t.Errorf("%s: %q", name, got.Warnings[0])
			}
		}
		if result != c.want {
			t.Errorf("%s: %d, want %d; %+v %q", name, result, c.want, got.Plan.Refused, got.Warnings)
		}
	}
}
