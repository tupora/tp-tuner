// SPDX-License-Identifier: FSL-1.1-ALv2

// Package config reads and writes the target configuration file.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"
)

// EnvPath overrides the location of the config file.
const EnvPath = "TP_TUNER_CONFIG"

// Target is one database to tune. Passwords are never stored inline: they are
// read from an environment variable or a file.
type Target struct {
	Engine       string  `yaml:"engine"`
	Host         string  `yaml:"host,omitempty"`
	Port         int     `yaml:"port,omitempty"`
	User         string  `yaml:"user,omitempty"`
	Database     string  `yaml:"database,omitempty"`
	SSLMode      string  `yaml:"sslmode,omitempty"`
	PasswordEnv  string  `yaml:"password_env,omitempty"`
	PasswordFile string  `yaml:"password_file,omitempty"`
	RAMRatio     float64 `yaml:"ram_ratio,omitempty"`
}

// Config is the content of the config file.
type Config struct {
	Targets map[string]Target `yaml:"targets"`
}

// Path returns $TP_TUNER_CONFIG or ~/.config/tp-tuner/config.yaml.
func Path() (string, error) {
	if p := os.Getenv(EnvPath); p != "" {
		return p, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("locate config file: %w", err)
	}
	return filepath.Join(home, ".config", "tp-tuner", "config.yaml"), nil
}

// Load reads the config file at path. Unknown keys are rejected.
func Load(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	var c Config
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	for name, t := range c.Targets {
		if t.RAMRatio < 0 || t.RAMRatio > 1 {
			return nil, fmt.Errorf("target %q: ram_ratio must be between 0 and 1", name)
		}
	}
	return &c, nil
}

// Save writes the config file with owner-only permissions.
func Save(path string, c *Config) error {
	b, err := yaml.Marshal(c)
	if err != nil {
		return fmt.Errorf("encode config: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create config directory: %w", err)
	}
	return os.WriteFile(path, b, 0o600)
}

// Target returns the named target.
func (c *Config) Target(name string) (Target, error) {
	t, ok := c.Targets[name]
	if !ok {
		return Target{}, fmt.Errorf("target %q is not defined in the config file", name)
	}
	if t.Engine == "" {
		return Target{}, fmt.Errorf("target %q: engine is required", name)
	}
	return t, nil
}

// ResolveSecret reads the password from the environment variable or file the
// target names. It returns an empty string when neither is set.
func (t Target) ResolveSecret() (string, error) {
	switch {
	case t.PasswordEnv != "" && t.PasswordFile != "":
		return "", errors.New("set only one of password_env and password_file")
	case t.PasswordEnv != "":
		v, ok := os.LookupEnv(t.PasswordEnv)
		if !ok {
			return "", fmt.Errorf("environment variable %s is not set", t.PasswordEnv)
		}
		if v == "" {
			return "", fmt.Errorf("environment variable %s is empty", t.PasswordEnv)
		}
		return v, nil
	case t.PasswordFile != "":
		path := t.PasswordFile
		if rest, ok := strings.CutPrefix(path, "~/"); ok {
			home, err := os.UserHomeDir()
			if err != nil {
				return "", err
			}
			path = filepath.Join(home, rest)
		}
		b, err := os.ReadFile(path)
		if errors.Is(err, fs.ErrNotExist) {
			return "", fmt.Errorf("password_file %s does not exist", t.PasswordFile)
		}
		if err != nil {
			return "", fmt.Errorf("read password_file: %w", err)
		}
		return strings.TrimRight(string(b), "\r\n"), nil
	}
	return "", nil
}
