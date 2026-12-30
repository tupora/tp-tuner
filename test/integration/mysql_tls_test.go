// SPDX-License-Identifier: FSL-1.1-ALv2

//go:build integration

package integration

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"strings"
	"testing"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"
	"github.com/testcontainers/testcontainers-go"

	"github.com/tupora/tp-tuner/internal/config"
	"github.com/tupora/tp-tuner/internal/hostinfo"
)

// secureTransportRequired is the server error for a plaintext connection when
// require_secure_transport is on.
const secureTransportRequired = 3159

func TestMySQLRemoteTLSDefault(t *testing.T) {
	for _, image := range mysqlImages {
		t.Run(image, func(t *testing.T) {
			t.Run("TLS server", func(t *testing.T) { testMySQLRemoteTLS(t, image) })
			t.Run("plain server", func(t *testing.T) { testMySQLRemotePlain(t, image) })
		})
	}
}

func testMySQLRemoteTLS(t *testing.T, image string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	server := startMySQL(ctx, t, image, "--require-secure-transport=ON")

	// Control: the server really does refuse plaintext.
	db, conn, err := server.connect(ctx, t, "false")
	if err == nil {
		_ = conn.Close()
		_ = db.Close()
		t.Fatal("the server accepted a plaintext connection")
	}
	var serverErr *mysqldriver.MySQLError
	if !errors.As(err, &serverErr) || serverErr.Number != secureTransportRequired {
		t.Fatalf("plaintext connection failed for another reason: %v", err)
	}
	t.Logf("plaintext connection refused: %v", err)

	out, err := runRecommend(ctx, t, server.remoteTarget(ctx, t), server.password)
	if err != nil {
		t.Fatalf("recommend without sslmode: %v", err)
	}
	report := decodeReport(t, out)
	t.Logf("remote without sslmode over TLS: version %s, %d recommendations", report.Version, len(report.Recommendations))

	// The server's certificate is self-signed, so verification must reject it.
	target := server.remoteTarget(ctx, t)
	target.SSLMode = "verify-full"
	out, err = runRecommend(ctx, t, target, server.password)
	if err == nil {
		t.Fatalf("verify-full accepted an untrusted certificate: %s", out)
	}
	t.Logf("verify-full: %v", err)
	if !strings.Contains(err.Error(), "certificate") {
		t.Errorf("not a certificate error: %v", err)
	}
	if strings.Contains(out, server.password) || strings.Contains(err.Error(), server.password) {
		t.Error("the password appears in the output or error")
	}
}

func testMySQLRemotePlain(t *testing.T, image string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	// An empty version list turns TLS off.
	server := startMySQL(ctx, t, image, "--tls-version=")
	remote := server.remoteTarget(ctx, t)

	// Control: the server really does not offer TLS.
	db, conn, err := server.connect(ctx, t, "skip-verify")
	if err == nil {
		_ = conn.Close()
		_ = db.Close()
		t.Fatal("the server accepted a TLS connection")
	}
	if !errors.Is(err, mysqldriver.ErrNoTLS) {
		t.Fatalf("TLS connection failed for another reason: %v", err)
	}
	t.Logf("TLS connection refused: %v", err)

	t.Run("remote without sslmode fails", func(t *testing.T) {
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
	})

	succeed := func(t *testing.T, target config.Target) {
		out, err := runRecommend(ctx, t, target, server.password)
		if err != nil {
			t.Fatal(err)
		}
		report := decodeReport(t, out)
		t.Logf("%s:%d sslmode=%q: version %s, %d recommendations", target.Host, target.Port,
			target.SSLMode, report.Version, len(report.Recommendations))
	}
	t.Run("remote with sslmode disable", func(t *testing.T) {
		target := remote
		target.SSLMode = "disable"
		succeed(t, target)
	})
	t.Run("loopback without sslmode", func(t *testing.T) {
		succeed(t, server.loopbackTarget(ctx, t))
	})
}

// remoteTarget reaches the server on the container's own address, which
// tp-tuner treats as another machine. It sets no sslmode.
func (s mysqlServer) remoteTarget(ctx context.Context, t *testing.T) config.Target {
	t.Helper()
	ip, err := s.container.ContainerIP(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if ip == "" || hostinfo.IsLocal(ip) {
		t.Fatalf("container address %q is not remote", ip)
	}
	t.Logf("remote address %s, hostinfo.IsLocal = %t", ip, hostinfo.IsLocal(ip))
	return config.Target{Engine: "mysql", Host: ip, Port: 3306, User: "root", PasswordEnv: passwordEnv}
}

// A certificate that names the address connected to gets past the host name
// check, so the failure can only be the chain.
func TestMySQLVerifyFullUnknownAuthority(t *testing.T) {
	for _, image := range mysqlImages {
		t.Run(image, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
			defer cancel()
			cert, key := serverCertificate(t, net.ParseIP("127.0.0.1"))
			server := startMySQLWith(ctx, t, image,
				testcontainers.WithFiles(
					testcontainers.ContainerFile{Reader: bytes.NewReader(cert), ContainerFilePath: "/tp-cert.pem", FileMode: 0o644},
					testcontainers.ContainerFile{Reader: bytes.NewReader(key), ContainerFilePath: "/tp-key.pem", FileMode: 0o644}),
				testcontainers.WithCmdArgs("--ssl-ca=/tp-cert.pem", "--ssl-cert=/tp-cert.pem", "--ssl-key=/tp-key.pem"))
			target := server.loopbackTarget(ctx, t)

			// Control: the server offers TLS with this certificate.
			target.SSLMode = "require"
			if out, err := runRecommend(ctx, t, target, server.password); err != nil {
				t.Fatalf("require: %v\n%s", err, out)
			}
			target.SSLMode = "verify-full"
			out, err := runRecommend(ctx, t, target, server.password)
			if err == nil {
				t.Fatalf("verify-full accepted an untrusted certificate: %s", out)
			}
			t.Logf("verify-full: %v", err)
			// The second wording is the macOS verifier's.
			if !strings.Contains(err.Error(), "unknown authority") && !strings.Contains(err.Error(), "not trusted") {
				t.Errorf("not an unknown authority error: %v", err)
			}
			if strings.Contains(out, server.password) || strings.Contains(err.Error(), server.password) {
				t.Error("the password appears in the output or error")
			}
		})
	}
}

// serverCertificate is a server certificate for ip, and its key, in PEM.
func serverCertificate(t *testing.T, ip net.IP) (cert, key []byte) {
	t.Helper()
	private, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "tp-tuner test server"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		IPAddresses:  []net.IP{ip},
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &private.PublicKey, private)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := x509.MarshalPKCS8PrivateKey(private)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: raw})
}
