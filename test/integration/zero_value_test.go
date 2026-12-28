// SPDX-License-Identifier: FSL-1.1-ALv2

//go:build integration

package integration

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/testcontainers/testcontainers-go"
)

func TestZeroValueWithheld(t *testing.T) {
	for _, image := range []string{"postgres:14", "postgres:17"} {
		t.Run(image, func(t *testing.T) {
			// The default must get the recommendation, or its absence at 0
			// would prove nothing.
			t.Run("default", func(t *testing.T) { testZeroValue(t, image, false) })
			t.Run("zero", func(t *testing.T) { testZeroValue(t, image, true) })
		})
	}
}

func testZeroValue(t *testing.T, image string, zero bool) {
	clearPGEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	const knob = "effective_io_concurrency"
	var opts []testcontainers.ContainerCustomizer
	if zero {
		opts = append(opts, testcontainers.WithCmdArgs("-c", knob+"=0"))
	}
	server := startServer(ctx, t, image, opts...)

	conn, err := pgx.Connect(ctx, server.loopback(ctx, t))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(ctx) }()
	var value string
	if err := conn.QueryRow(ctx, "SHOW "+knob).Scan(&value); err != nil {
		t.Fatal(err)
	}
	t.Logf("server: SHOW %s = %s", knob, value)
	if (value == "0") != zero {
		t.Fatalf("%s = %s on the server", knob, value)
	}

	out, err := runRecommend(ctx, t, server.loopbackTarget(ctx, t), server.password)
	if err != nil {
		t.Fatal(err)
	}
	report := decodeReport(t, out)

	var recommended bool
	for _, r := range report.Recommendations {
		if r.Knob == knob {
			recommended = true
			t.Logf("recommendation: %s %s -> %s", r.Knob, r.Current, r.Recommended)
		}
	}
	var withheld bool
	for _, w := range report.Warnings {
		if strings.HasPrefix(w, knob+": ") && strings.Contains(w, "withheld because the setting is currently 0") {
			withheld = true
			t.Logf("warning: %s", w)
		}
	}
	if recommended == zero || withheld != zero {
		t.Fatalf("recommended = %t, withheld warning = %t: %s", recommended, withheld, out)
	}
}
