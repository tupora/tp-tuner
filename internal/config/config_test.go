// SPDX-License-Identifier: FSL-1.1-ALv2

package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "config.yaml")
	t.Setenv(EnvPath, path)
	got, err := Path()
	if err != nil || got != path {
		t.Fatalf("Path() = %q, %v", got, err)
	}
	in := &Config{Targets: map[string]Target{"prod": {
		Engine: "postgres", Host: "db.example.com", Port: 5432, User: "tuner",
		Database: "app", SSLMode: "require", PasswordEnv: "PGPW", RAMRatio: 0.6,
	}}}
	if err := Save(path, in); err != nil {
		t.Fatal(err)
	}
	out, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(in, out) {
		t.Fatalf("round trip mismatch: %+v != %+v", in, out)
	}
	fi, err := os.Stat(path)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %v, %v; want 0600", fi.Mode(), err)
	}
}

func TestLoadRejectsInlinePassword(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	body := "targets:\n  a:\n    engine: postgres\n    password: x\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err == nil {
		t.Fatal("want error for inline password")
	}
}

func TestResolveSecret(t *testing.T) {
	file := filepath.Join(t.TempDir(), "pw")
	if err := os.WriteFile(file, []byte("from-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TP_TEST_PW", "from-env")
	cases := []struct {
		name    string
		target  Target
		want    string
		wantErr bool
	}{
		{name: "none"},
		{name: "env", target: Target{PasswordEnv: "TP_TEST_PW"}, want: "from-env"},
		{name: "file", target: Target{PasswordFile: file}, want: "from-file"},
		{name: "unset env", target: Target{PasswordEnv: "TP_TEST_UNSET"}, wantErr: true},
		{name: "missing file", target: Target{PasswordFile: file + ".nope"}, wantErr: true},
		{name: "both", target: Target{PasswordEnv: "TP_TEST_PW", PasswordFile: file}, wantErr: true},
	}
	for _, c := range cases {
		got, err := c.target.ResolveSecret()
		if (err != nil) != c.wantErr || got != c.want {
			t.Errorf("%s: got %q, %v", c.name, got, err)
		}
	}
}

func TestTargetLookup(t *testing.T) {
	c := &Config{Targets: map[string]Target{"noengine": {}}}
	for _, name := range []string{"missing", "noengine"} {
		if _, err := c.Target(name); err == nil {
			t.Errorf("%s: want error", name)
		}
	}
}

// An empty variable would silently connect without a password.
func TestResolveSecretEmptyEnv(t *testing.T) {
	t.Setenv("TP_TEST_EMPTY", "")
	_, err := Target{PasswordEnv: "TP_TEST_EMPTY"}.ResolveSecret()
	if err == nil || !strings.Contains(err.Error(), "TP_TEST_EMPTY is empty") {
		t.Fatalf("err = %v, want it to name the empty variable", err)
	}
}
