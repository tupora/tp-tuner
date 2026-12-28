// SPDX-License-Identifier: FSL-1.1-ALv2

package prometheus

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/tupora/tp-tuner/internal/config"
)

const emptyMatrix = `{"status":"success","data":{"resultType":"matrix","result":[]}}`

// redirectConfigs are the configurations with and without credentials.
func redirectConfigs(t *testing.T) map[string]config.Prometheus {
	t.Setenv("PROM_TOKEN", "tok-secret-123")
	t.Setenv("PROM_PASSWORD", "pw-secret-456")
	return map[string]config.Prometheus{
		"bearer":   {BearerTokenEnv: "PROM_TOKEN"},
		"basic":    {Username: "u", PasswordEnv: "PROM_PASSWORD"},
		"username": {Username: "u"},
	}
}

func queryOnce(t *testing.T, cfg config.Prometheus) error {
	t.Helper()
	client, err := NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.QueryRange(context.Background(), "secret_query_text", from, to, minStep)
	return err
}

func TestRedirectToAnotherOriginIsRefused(t *testing.T) {
	for name, cfg := range redirectConfigs(t) {
		t.Run(name, func(t *testing.T) {
			reached := false
			other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				reached = true
				_, _ = fmt.Fprint(w, emptyMatrix)
			}))
			t.Cleanup(other.Close)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, other.URL+r.URL.RequestURI(), http.StatusTemporaryRedirect)
			}))
			t.Cleanup(server.Close)

			cfg.URL = server.URL
			err := queryOnce(t, cfg)
			if reached || err == nil {
				t.Fatalf("redirect followed = %v, err = %v", reached, err)
			}
			if !strings.Contains(err.Error(), "set the final URL in the prometheus block") {
				t.Errorf("err = %v", err)
			}
			for _, secret := range []string{"tok-secret", "pw-secret", "secret_query_text"} {
				if strings.Contains(err.Error(), secret) {
					t.Errorf("error holds %q: %v", secret, err)
				}
			}
		})
	}
}

func TestRedirectWithinTheOrigin(t *testing.T) {
	for name, cfg := range redirectConfigs(t) {
		t.Run(name, func(t *testing.T) {
			authorized := false
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !strings.HasPrefix(r.URL.Path, "/moved/") {
					http.Redirect(w, r, "/moved"+r.URL.RequestURI(), http.StatusFound)
					return
				}
				authorized = r.Header.Get("Authorization") != ""
				_, _ = fmt.Fprint(w, emptyMatrix)
			}))
			t.Cleanup(server.Close)

			cfg.URL = server.URL
			if err := queryOnce(t, cfg); err != nil || !authorized {
				t.Errorf("authorized = %v, err = %v", authorized, err)
			}
		})
	}
}

func TestRedirectLimit(t *testing.T) {
	cfg := redirectConfigs(t)["bearer"]
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		http.Redirect(w, r, r.URL.RequestURI(), http.StatusFound)
	}))
	t.Cleanup(server.Close)

	cfg.URL = server.URL
	err := queryOnce(t, cfg)
	if err == nil || !strings.Contains(err.Error(), "stopped after 10 redirects") || calls != maxRedirects {
		t.Errorf("calls = %d, err = %v", calls, err)
	}
}

func TestRedirectWithoutCredentials(t *testing.T) {
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, emptyMatrix)
	}))
	t.Cleanup(other.Close)
	server := httptest.NewServer(http.RedirectHandler(other.URL, http.StatusFound))
	t.Cleanup(server.Close)

	if err := queryOnce(t, config.Prometheus{URL: server.URL}); err != nil {
		t.Error(err)
	}
}

func TestSameOrigin(t *testing.T) {
	request := func(raw string) *http.Request {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		return &http.Request{URL: u}
	}
	for _, c := range []struct {
		from, to string
		allowed  bool
	}{
		{"https://prom/a", "https://prom/b", true},
		{"https://prom", "https://PROM:443/b", true},
		{"http://prom:80", "http://prom", true},
		{"https://prom", "http://prom", false},
		{"https://prom", "http://prom:443", false},
		{"http://prom", "https://prom", false},
		{"https://prom", "https://prom:8443", false},
		{"https://prom", "https://other", false},
		{"https://prom", "https://sub.prom", false},
	} {
		err := sameOrigin(request(c.to), []*http.Request{request(c.from)})
		if (err == nil) != c.allowed {
			t.Errorf("%s -> %s: err = %v", c.from, c.to, err)
		}
	}
}
