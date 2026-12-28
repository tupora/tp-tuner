// SPDX-License-Identifier: FSL-1.1-ALv2

package cli

import (
	"bytes"
	"strings"
	"testing"
)

func run(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	cmd := NewRootCmd()
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return out.String(), err
}

func TestKnobsList(t *testing.T) {
	out, err := run(t, "knobs", "list", "--engine", "postgres")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"shared_buffers", "work_mem", "max_wal_size", "fsync", "4194304"} {
		if !strings.Contains(out, want) {
			t.Errorf("output misses %s:\n%s", want, out)
		}
	}
}

func TestKnobsListUnknownEngine(t *testing.T) {
	_, err := run(t, "knobs", "list", "--engine", "oracle")
	if err == nil || !strings.Contains(err.Error(), `unknown engine "oracle"`) {
		t.Fatalf("err = %v", err)
	}
}
