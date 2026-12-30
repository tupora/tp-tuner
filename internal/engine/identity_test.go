// SPDX-License-Identifier: FSL-1.1-ALv2

package engine

import "testing"

func TestIdentityMismatch(t *testing.T) {
	server := Identity{ID: "7", Endpoint: "db:5432", Role: RolePrimary, Instance: "start-1"}
	with := func(change func(*Identity)) Identity {
		i := server
		change(&i)
		return i
	}
	anonymous := with(func(i *Identity) { i.ID = "" })
	cases := map[string]struct {
		sample, connected Identity
		want              string
	}{
		"same":                {server, server, ""},
		"restart or failover": {with(func(i *Identity) { i.Instance = "start-0" }), server, ""},
		"other address":       {with(func(i *Identity) { i.Endpoint = "10.0.0.1:5432" }), server, ""},
		"clone or replica": {
			with(func(i *Identity) { i.Endpoint, i.Instance = "copy:5432", "start-2" }), server,
			"different endpoint and server process",
		},
		"no instance": {
			with(func(i *Identity) { i.Endpoint, i.Instance = "copy:5432", "" }),
			with(func(i *Identity) { i.Instance = "" }),
			"different endpoint and server process",
		},
		"replica role":    {with(func(i *Identity) { i.Role = RoleReplica }), server, "different role"},
		"other server":    {with(func(i *Identity) { i.ID = "8" }), server, "different server ID"},
		"ID on one side":  {anonymous, server, "server ID known on one side only"},
		"ID on the other": {server, anonymous, "server ID known on one side only"},
		"no ID, same":     {anonymous, anonymous, ""},
		"no ID, other endpoint": {
			with(func(i *Identity) { i.ID, i.Endpoint = "", "other:5432" }), anonymous, "different endpoint",
		},
		"no ID, other role": {
			with(func(i *Identity) { i.ID, i.Role = "", RoleReplica }), anonymous, "different role",
		},
	}
	for name, c := range cases {
		if got := c.sample.Mismatch(c.connected); got != c.want {
			t.Errorf("%s: Mismatch = %q, want %q", name, got, c.want)
		}
	}
}

// An unknown role, as MySQL reports for a group member whose role cannot be
// read, is no match for a known one: those samples may be a secondary's.
func TestIdentityMismatchUnknownRole(t *testing.T) {
	primary := Identity{ID: "7", Endpoint: "db:3306", Role: RolePrimary}
	unknown := primary
	unknown.Role = "unknown"
	if got := unknown.Mismatch(primary); got != "different role" {
		t.Errorf("unknown sample: %q", got)
	}
	if got := primary.Mismatch(unknown); got != "different role" {
		t.Errorf("unknown server: %q", got)
	}
	if got := unknown.Mismatch(unknown); got != "" {
		t.Errorf("unknown on both sides: %q", got)
	}
}
