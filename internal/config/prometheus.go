// SPDX-License-Identifier: FSL-1.1-ALv2

package config

import (
	"errors"
	"net/url"
	"strings"
	"time"
)

// Prometheus is the server holding a target's metric history. Tokens and
// passwords are read from an environment variable or a file.
type Prometheus struct {
	URL string `yaml:"url"`
	// Selector holds label matchers without braces, for example
	// instance="db1:9187".
	Selector        string        `yaml:"selector,omitempty"`
	Step            time.Duration `yaml:"step,omitempty"`
	BearerTokenEnv  string        `yaml:"bearer_token_env,omitempty"`
	BearerTokenFile string        `yaml:"bearer_token_file,omitempty"`
	Username        string        `yaml:"username,omitempty"`
	PasswordEnv     string        `yaml:"password_env,omitempty"`
	PasswordFile    string        `yaml:"password_file,omitempty"`
}

// Validate checks the settings. Its errors never quote the URL, which may
// wrongly hold a password.
func (p Prometheus) Validate() error {
	u, err := url.Parse(p.URL)
	switch {
	case p.URL == "":
		return errors.New("url is required")
	case err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "":
		return errors.New("url must be an http or https URL")
	case u.User != nil:
		return errors.New("url must not contain a user name or password; use the username and password settings")
	case u.RawQuery != "" || u.Fragment != "":
		return errors.New("url must not have a query or fragment")
	case strings.HasPrefix(strings.TrimSpace(p.Selector), "{") || strings.HasSuffix(strings.TrimSpace(p.Selector), "}"):
		return errors.New(`selector takes label matchers without braces, for example instance="db1:9187"`)
	case p.Step < 0:
		return errors.New("step must not be negative")
	case p.BearerTokenEnv != "" && p.BearerTokenFile != "":
		return errors.New("set only one of bearer_token_env and bearer_token_file")
	case p.PasswordEnv != "" && p.PasswordFile != "":
		return errors.New("set only one of password_env and password_file")
	}
	bearer := p.BearerTokenEnv != "" || p.BearerTokenFile != ""
	basic := p.Username != "" || p.PasswordEnv != "" || p.PasswordFile != ""
	if bearer && basic {
		return errors.New("set either a bearer token or basic authentication, not both")
	}
	if basic && p.Username == "" {
		return errors.New("username is required with a password")
	}
	return nil
}

// BearerToken reads the bearer token. It is empty when none is configured.
func (p Prometheus) BearerToken() (string, error) {
	return readSecret("bearer_token", p.BearerTokenEnv, p.BearerTokenFile)
}

// Password reads the basic authentication password. It is empty when none is
// configured.
func (p Prometheus) Password() (string, error) {
	return readSecret("password", p.PasswordEnv, p.PasswordFile)
}
