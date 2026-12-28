// SPDX-License-Identifier: FSL-1.1-ALv2

package cli

import (
	"bytes"
	"strings"
	"testing"
)

func TestRootHasVersionCommand(t *testing.T) {
	root := NewRootCmd()

	cmd, _, err := root.Find([]string{"version"})
	if err != nil {
		t.Fatalf("find version command: %v", err)
	}
	if cmd.Name() != "version" {
		t.Fatalf("got command %q, want %q", cmd.Name(), "version")
	}

	var out bytes.Buffer
	root.SetOut(&out)
	root.SetArgs([]string{"version"})
	if err := root.Execute(); err != nil {
		t.Fatalf("execute version: %v", err)
	}
	if strings.TrimSpace(out.String()) == "" {
		t.Fatal("version command printed nothing")
	}
}
