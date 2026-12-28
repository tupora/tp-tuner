// SPDX-License-Identifier: FSL-1.1-ALv2

//go:build integration

package integration

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"math/big"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/tupora/tp-tuner/internal/config"
	"github.com/tupora/tp-tuner/internal/hostinfo"
)

// hostsslOnly makes a plaintext TCP connection impossible.
const hostsslOnly = `local all all trust
hostssl all all all scram-sha-256
hostnossl all all all reject
`

// enableTLS runs after initdb, so that only the final server uses TLS.
const enableTLS = `#!/bin/sh
set -e
cp /tmp/server.crt /tmp/server.key "$PGDATA"/
chmod 600 "$PGDATA"/server.key
cp /tmp/tls_hba.conf "$PGDATA"/pg_hba.conf
echo "ssl = on" >>"$PGDATA"/postgresql.conf
`

// authorized is how the server logs a successful login by tp-tuner.
const authorized = "application_name=tp-tuner"

func TestRemoteTLSDefault(t *testing.T) {
	for _, image := range []string{"postgres:14", "postgres:17"} {
		t.Run(image, func(t *testing.T) {
			t.Run("TLS server", func(t *testing.T) { testRemoteTLS(t, image) })
			t.Run("plain server", func(t *testing.T) { testRemotePlain(t, image) })
		})
	}
}

func testRemoteTLS(t *testing.T, image string) {
	clearPGEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	cert, key := selfSigned(t)
	file := func(path, body string, mode int64) testcontainers.ContainerFile {
		return testcontainers.ContainerFile{ContainerFilePath: path, Reader: strings.NewReader(body), FileMode: mode}
	}
	// The key is a throwaway, readable so that the postgres user can copy it.
	server := startServer(ctx, t, image, testcontainers.WithFiles(
		file("/tmp/server.crt", cert, 0o644),
		file("/tmp/server.key", key, 0o644),
		file("/tmp/tls_hba.conf", hostsslOnly, 0o644),
		file("/docker-entrypoint-initdb.d/tls.sh", enableTLS, 0o755),
	))
	remote := server.remoteTarget(ctx, t)

	// Control: the server really does refuse plaintext.
	plain := server.loopback(ctx, t)
	conn, err := pgx.Connect(ctx, plain)
	if err == nil {
		_ = conn.Close(ctx)
		t.Fatal("the server accepted a plaintext connection")
	}
	t.Logf("plaintext connection refused: %v", err)

	out, err := runRecommend(ctx, t, remote, server.password)
	if err != nil {
		t.Fatalf("recommend without sslmode: %v", err)
	}
	decodeReport(t, out)
	line := server.waitLog(ctx, t, authorized, 1)[0]
	t.Logf("server log: %s", line)
	if !strings.Contains(line, "SSL enabled") || strings.Contains(line, "client=127.") {
		t.Fatalf("want a TLS login from a non-loopback address, got: %s", line)
	}
}

func testRemotePlain(t *testing.T, image string) {
	clearPGEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	server := startServer(ctx, t, image, testcontainers.WithCmdArgs("-c", "ssl=off"))
	remote := server.remoteTarget(ctx, t)

	t.Run("remote without sslmode fails", func(t *testing.T) {
		before := len(server.tcpConnections(ctx, t))
		out, err := runRecommend(ctx, t, remote, server.password)
		if err == nil {
			t.Fatalf("recommend succeeded without TLS: %s", out)
		}
		t.Logf("error: %v", err)
		for _, want := range []string{"the server does not offer TLS", "sslmode: disable"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error lacks %q: %v", want, err)
			}
		}
		if strings.Contains(out, server.password) || strings.Contains(err.Error(), server.password) {
			t.Error("the password appears in the output or error")
		}
		// The server saw the attempt arrive, and nobody logged in.
		var attempts []string
		for deadline := time.Now().Add(10 * time.Second); len(attempts) <= before; time.Sleep(100 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("the server logged no new TCP connection: %v", attempts)
			}
			attempts = server.tcpConnections(ctx, t)
		}
		t.Logf("server log: %s", attempts[len(attempts)-1])
		if lines := server.logLines(ctx, t, authorized); len(lines) != 0 {
			t.Errorf("tp-tuner logged in: %v", lines)
		}
	})

	succeed := func(t *testing.T, target config.Target, logins int) {
		out, err := runRecommend(ctx, t, target, server.password)
		if err != nil {
			t.Fatal(err)
		}
		report := decodeReport(t, out)
		line := server.waitLog(ctx, t, authorized, logins)[logins-1]
		t.Logf("%s:%d sslmode=%q: version %s, %d recommendations", target.Host, target.Port,
			target.SSLMode, report.Version, len(report.Recommendations))
		t.Logf("server log: %s", line)
		if strings.Contains(line, "SSL enabled") {
			t.Errorf("want a plaintext login, got: %s", line)
		}
	}
	t.Run("remote with sslmode disable", func(t *testing.T) {
		target := remote
		target.SSLMode = "disable"
		succeed(t, target, 1)
	})
	t.Run("loopback without sslmode", func(t *testing.T) {
		succeed(t, server.loopbackTarget(ctx, t), 2)
	})
}

type testServer struct {
	container *postgres.PostgresContainer
	password  string
}

// startServer starts a server that logs every connection with the client's
// address.
func startServer(ctx context.Context, t *testing.T, image string, opts ...testcontainers.ContainerCustomizer) testServer {
	t.Helper()
	password := rand.Text()
	opts = append([]testcontainers.ContainerCustomizer{
		postgres.WithDatabase("app"),
		postgres.WithUsername("tuner"),
		postgres.WithPassword(password),
		testcontainers.WithCmdArgs("-c", "log_connections=on", "-c", "log_line_prefix=%m client=%h "),
		postgres.BasicWaitStrategies(),
	}, opts...)
	container, err := postgres.Run(ctx, image, opts...)
	testcontainers.CleanupContainer(t, container)
	if err != nil {
		t.Fatal(err)
	}
	return testServer{container: container, password: password}
}

// remoteTarget reaches the server on the container's own address, which
// tp-tuner treats as another machine. It sets no sslmode.
func (s testServer) remoteTarget(ctx context.Context, t *testing.T) config.Target {
	t.Helper()
	ip, err := s.container.ContainerIP(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if ip == "" || hostinfo.IsLocal(ip) {
		t.Fatalf("container address %q is not remote", ip)
	}
	t.Logf("remote address %s, hostinfo.IsLocal = %t", ip, hostinfo.IsLocal(ip))
	return config.Target{
		Engine: "postgres", Host: ip, Port: 5432,
		User: "tuner", Database: "app", PasswordEnv: passwordEnv,
	}
}

// loopback returns a plaintext DSN for the mapped port.
func (s testServer) loopback(ctx context.Context, t *testing.T) string {
	t.Helper()
	dsn, err := s.container.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	return dsn
}

// loopbackTarget reaches the server on 127.0.0.1. It sets no sslmode.
func (s testServer) loopbackTarget(ctx context.Context, t *testing.T) config.Target {
	t.Helper()
	cfg, err := pgx.ParseConfig(s.loopback(ctx, t))
	if err != nil {
		t.Fatal(err)
	}
	return config.Target{
		Engine: "postgres", Host: "127.0.0.1", Port: int(cfg.Port),
		User: "tuner", Database: "app", PasswordEnv: passwordEnv,
	}
}

// logLines returns the server log lines containing substr.
func (s testServer) logLines(ctx context.Context, t *testing.T, substr string) []string {
	t.Helper()
	r, err := s.container.Logs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	b, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for line := range strings.Lines(string(b)) {
		if strings.Contains(line, substr) {
			lines = append(lines, strings.TrimSpace(line))
		}
	}
	return lines
}

// waitLog waits for at least n log lines containing substr, because the log
// can trail the client.
func (s testServer) waitLog(ctx context.Context, t *testing.T, substr string, n int) []string {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		lines := s.logLines(ctx, t, substr)
		if len(lines) >= n {
			return lines
		}
		if time.Now().After(deadline) {
			t.Fatalf("want %d log lines containing %q, got %v", n, substr, lines)
		}
	}
}

// tcpConnections returns the log lines for connections received over TCP.
func (s testServer) tcpConnections(ctx context.Context, t *testing.T) []string {
	t.Helper()
	return slices.DeleteFunc(s.logLines(ctx, t, "connection received"), func(line string) bool {
		return strings.Contains(line, "[local]")
	})
}

// clearPGEnv removes every PG* variable for the test, so that only the target
// decides how tp-tuner connects.
func clearPGEnv(t *testing.T) {
	t.Helper()
	for _, kv := range os.Environ() {
		if name, _, _ := strings.Cut(kv, "="); strings.HasPrefix(name, "PG") {
			t.Setenv(name, "") // restores the value after the test
			if err := os.Unsetenv(name); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// selfSigned returns a throwaway certificate and key in PEM form.
func selfSigned(t *testing.T) (cert, key string) {
	t.Helper()
	private, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "tp-tuner-test"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &private.PublicKey, private)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(private)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
		string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}))
}
