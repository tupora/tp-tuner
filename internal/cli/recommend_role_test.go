// SPDX-License-Identifier: FSL-1.1-ALv2

package cli

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tupora/tp-tuner/internal/engine"
	"github.com/tupora/tp-tuner/internal/engine/fake"
	"github.com/tupora/tp-tuner/internal/store"
)

// storeRoles points the CLI at a new store holding one snapshot of each server,
// an hour apart, the last one taken an hour ago.
func storeRoles(t *testing.T, servers ...engine.Identity) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "snapshots.db")
	t.Setenv(store.EnvPath, path)
	s, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	for i, server := range servers {
		metrics := map[string]float64{}
		for name, delta := range fake.New().Snapshot.Metrics {
			metrics[name] = delta * float64(i+1)
		}
		snap := engine.Snapshot{
			Metrics: metrics, Server: server,
			CollectedAt: now().Add(-time.Duration(len(servers)-i) * time.Hour),
		}
		if err := s.Save(context.Background(), "prod", "postgres", snap, engine.MetricKinds("postgres")); err != nil {
			t.Fatal(err)
		}
	}
}

// roles is a primary that the CLI connects to, and the same server while it was
// a replica.
func roles(t *testing.T) (primary, replica engine.Identity) {
	t.Helper()
	primary = engine.Identity{ID: "7", Endpoint: "db:5432", Role: engine.RolePrimary, Instance: "start-1"}
	a := fake.New()
	a.Info.Server = primary
	useFake(t, a)
	replica = primary
	replica.Role = engine.RoleReplica
	return primary, replica
}

// The interval that joins the samples around a change of role is skipped.
func TestRecommendSnapshotsAcrossARoleChange(t *testing.T) {
	p, r := roles(t)
	args := slices.Concat([]string{"recommend", "prod", "--source", "snapshots"}, hostArgs)

	storeRoles(t, p, p, r, p)
	report := recommendJSON(t, "--source", "snapshots")
	warnings := strings.Join(report.Warnings, "\n")
	for _, want := range []string{"skipped 1 of 2 intervals", "1 with a role change", "data covers 1h0m0s"} {
		if !strings.Contains(warnings, want) {
			t.Errorf("warnings miss %q: %q", want, report.Warnings)
		}
	}

	storeRoles(t, p, r, p)
	_, err := run(t, args...)
	if err == nil || !strings.Contains(err.Error(), "no usable interval") ||
		!strings.Contains(err.Error(), "a change of role") {
		t.Errorf("err = %v", err)
	}
}
