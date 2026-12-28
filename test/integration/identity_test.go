// SPDX-License-Identifier: FSL-1.1-ALv2

//go:build integration

package integration

import (
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"regexp"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/tupora/tp-tuner/internal/engine"
)

// TestServerIdentity checks that a role without any privilege can tell which
// server it is connected to.
func TestServerIdentity(t *testing.T) {
	for _, image := range []string{"postgres:14", "postgres:17"} {
		t.Run(image, func(t *testing.T) { testIdentity(t, image) })
	}
}

func testIdentity(t *testing.T, image string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	password := rand.Text()
	container, err := postgres.Run(ctx, image,
		postgres.WithDatabase("app"),
		postgres.WithUsername("tuner"),
		postgres.WithPassword(password),
		postgres.BasicWaitStrategies(),
	)
	testcontainers.CleanupContainer(t, container)
	if err != nil {
		t.Fatal(err)
	}
	dsn, err := container.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	server, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := pgx.ConnectConfig(ctx, server.Copy())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(ctx) }()
	if _, err := conn.Exec(ctx, fmt.Sprintf(`CREATE ROLE plain LOGIN PASSWORD '%s'`, password)); err != nil {
		t.Fatal("create role:", err)
	}

	identify := func() (engine.Identity, engine.Identity) {
		t.Helper()
		a, err := engine.Open(ctx, "postgres", engine.Params{
			Host: server.Host, Port: int(server.Port), User: "plain",
			Database: "app", SSLMode: "disable", Password: password,
		})
		if err != nil {
			t.Fatal(err)
		}
		if c, ok := a.(io.Closer); ok {
			defer func() { _ = c.Close() }()
		}
		info, err := a.Inspect(ctx)
		if err != nil {
			t.Fatal(err)
		}
		snap, err := a.Collect(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return info.Server, snap.Server
	}
	inspected, collected := identify()
	t.Logf("identity: %+v", inspected)
	if inspected.ID == "" || inspected.Instance == "" || inspected.Endpoint == "" ||
		inspected.Role != engine.RolePrimary {
		t.Errorf("identity = %+v", inspected)
	}
	// Whole seconds would not tell apart servers started together.
	if !regexp.MustCompile(`\.\d{6}Z$`).MatchString(inspected.Instance) {
		t.Errorf("instance = %q, want microseconds", inspected.Instance)
	}
	// A second connection to the same process must see the same server.
	again, _ := identify()
	if collected != inspected || again != inspected {
		t.Errorf("identity differs: %+v, %+v, %+v", inspected, collected, again)
	}
}
