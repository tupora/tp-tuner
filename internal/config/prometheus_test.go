// SPDX-License-Identifier: FSL-1.1-ALv2

package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLoadPrometheus(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	load := func(block string) (*Config, error) {
		t.Helper()
		content := "targets:\n  a:\n    engine: postgres\n    prometheus:\n" + block
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return Load(path)
	}

	c, err := load("      url: https://prom.example.com\n      selector: instance=\"db1:9187\"\n" +
		"      step: 2m\n      bearer_token_env: PROM_TOKEN\n")
	if err != nil {
		t.Fatal(err)
	}
	p := c.Targets["a"].Prometheus
	if p.Selector != `instance="db1:9187"` || p.Step != 2*time.Minute || p.BearerTokenEnv != "PROM_TOKEN" {
		t.Fatalf("prometheus = %+v", p)
	}
	// A saved config loads again.
	if err := Save(path, c); err != nil {
		t.Fatal(err)
	}
	again, err := Load(path)
	if err != nil || *again.Targets["a"].Prometheus != *p {
		t.Fatalf("reload = %+v, %v", again, err)
	}

	const url = "      url: http://prom:9090\n"
	for want, block := range map[string]string{
		"url is required":              "      selector: a=\"b\"\n",
		"http or https":                "      url: prom:9090\n",
		"user name or password":        "      url: http://u:hunter2@prom\n",
		"query or fragment":            "      url: http://prom?x=1\n",
		"without braces":               url + "      selector: '{a=\"b\"}'\n",
		"bearer_token_env and":         url + "      bearer_token_env: A\n      bearer_token_file: b\n",
		"password_env and":             url + "      username: u\n      password_env: A\n      password_file: b\n",
		"not both":                     url + "      bearer_token_env: A\n      username: u\n",
		"username is required":         url + "      password_env: A\n",
		"field bearer_token not found": url + "      bearer_token: hunter2\n",
	} {
		_, err := load(block)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: err = %v, want %q", block, err, want)
			continue
		}
		if strings.Contains(err.Error(), "hunter2") {
			t.Errorf("error quotes a secret: %v", err)
		}
	}
}

func TestPrometheusSecrets(t *testing.T) {
	file := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(file, []byte("from-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PROM_PASSWORD", "from-env")
	p := Prometheus{BearerTokenFile: file, PasswordEnv: "PROM_PASSWORD"}
	if got, err := p.BearerToken(); err != nil || got != "from-file" {
		t.Errorf("BearerToken = %q, %v", got, err)
	}
	if got, err := p.Password(); err != nil || got != "from-env" {
		t.Errorf("Password = %q, %v", got, err)
	}
	_, err := Prometheus{BearerTokenFile: file + "-missing"}.BearerToken()
	if err == nil || !strings.Contains(err.Error(), "bearer_token_file") {
		t.Errorf("err = %v", err)
	}
}

// An empty variable would silently send the query without credentials.
func TestPrometheusEmptySecretEnv(t *testing.T) {
	t.Setenv("TP_TEST_EMPTY", "")
	for name, read := range map[string]func() (string, error){
		"bearer_token_env": Prometheus{BearerTokenEnv: "TP_TEST_EMPTY"}.BearerToken,
		"password_env":     Prometheus{Username: "u", PasswordEnv: "TP_TEST_EMPTY"}.Password,
	} {
		// The whole message is compared, so that it cannot carry a secret.
		got, err := read()
		if got != "" || err == nil || err.Error() != "environment variable TP_TEST_EMPTY is empty" {
			t.Errorf("%s: secret of %d bytes, err = %v", name, len(got), err)
		}
	}
}
