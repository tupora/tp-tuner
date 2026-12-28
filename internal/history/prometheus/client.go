// SPDX-License-Identifier: FSL-1.1-ALv2

// Package prometheus reads a server's metric history from a Prometheus server
// that scrapes the engine's exporter.
package prometheus

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/tupora/tp-tuner/internal/config"
)

// maxResponse bounds how much of a response is read.
const maxResponse = 64 << 20

// Client runs range queries against one Prometheus server.
type Client struct {
	base     string
	token    string
	username string
	password string
	http     *http.Client
}

// NewClient returns a client for the configured server. It reads the token or
// password the configuration names.
func NewClient(cfg config.Prometheus) (*Client, error) {
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("prometheus: %w", err)
	}
	token, err := cfg.BearerToken()
	if err != nil {
		return nil, fmt.Errorf("prometheus: %w", err)
	}
	password, err := cfg.Password()
	if err != nil {
		return nil, fmt.Errorf("prometheus: %w", err)
	}
	c := &Client{
		base:  strings.TrimRight(cfg.URL, "/"),
		token: token, username: cfg.Username, password: password,
		http: &http.Client{Timeout: 30 * time.Second},
	}
	if c.token != "" || c.username != "" {
		c.http.CheckRedirect = sameOrigin
	}
	return c, nil
}

// maxRedirects is the limit net/http applies by default.
const maxRedirects = 10

// sameOrigin refuses a redirect to another scheme, host or port. net/http keeps
// the Authorization header while the host name stays the same, so a redirect
// from https to http would send the credentials in clear text.
func sameOrigin(req *http.Request, via []*http.Request) error {
	if to := origin(req.URL); to != origin(via[0].URL) {
		return fmt.Errorf("refused a redirect to %s: credentials are sent to the configured server only; "+
			"set the final URL in the prometheus block", to)
	}
	if len(via) >= maxRedirects {
		return fmt.Errorf("stopped after %d redirects", maxRedirects)
	}
	return nil
}

// origin is the scheme, host and port of a URL, with the default port filled
// in.
func origin(u *url.URL) string {
	port := u.Port()
	if port == "" {
		port = "80"
		if u.Scheme == "https" {
			port = "443"
		}
	}
	return u.Scheme + "://" + net.JoinHostPort(strings.ToLower(u.Hostname()), port)
}

// Point is one value of a series.
type Point struct {
	At    time.Time
	Value float64
}

// Series is one result of a range query.
type Series struct {
	Labels map[string]string
	Points []Point
}

type response struct {
	Status    string `json:"status"`
	ErrorType string `json:"errorType"`
	Error     string `json:"error"`
	Data      struct {
		ResultType string `json:"resultType"`
		Result     []struct {
			Metric map[string]string `json:"metric"`
			Values [][2]any          `json:"values"`
		} `json:"result"`
	} `json:"data"`
}

// QueryRange evaluates a query at every step between start and end. Values
// that are not finite are left out.
func (c *Client) QueryRange(ctx context.Context, query string, start, end time.Time,
	step time.Duration) ([]Series, error) {
	params := url.Values{
		"query": {query},
		"start": {seconds(start)},
		"end":   {seconds(end)},
		"step":  {strconv.FormatFloat(step.Seconds(), 'f', -1, 64)},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+"/api/v1/query_range?"+params.Encode(), nil)
	if err != nil {
		return nil, c.scrub(fmt.Errorf("prometheus request: %w", err))
	}
	switch {
	case c.token != "":
		req.Header.Set("Authorization", "Bearer "+c.token)
	case c.username != "":
		req.SetBasicAuth(c.username, c.password)
	}
	res, err := c.http.Do(req)
	if err != nil {
		// url.Error repeats the whole request URL; keep only the cause.
		var u *url.Error
		if errors.As(err, &u) {
			err = u.Err
		}
		return nil, c.scrub(fmt.Errorf("prometheus request: %w", err))
	}
	defer func() { _ = res.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(res.Body, maxResponse))
	if err != nil {
		return nil, c.scrub(fmt.Errorf("read prometheus response: %w", err))
	}

	var r response
	decodeErr := json.Unmarshal(body, &r)
	switch {
	case res.StatusCode/100 != 2:
		message := r.Error
		if message == "" {
			message = excerpt(body)
		}
		return nil, c.scrub(fmt.Errorf("prometheus returned %s: %s", res.Status, message))
	case decodeErr != nil:
		return nil, c.scrub(fmt.Errorf("decode prometheus response: %w", decodeErr))
	case r.Status != "success":
		return nil, c.scrub(fmt.Errorf("prometheus query failed: %s: %s", r.ErrorType, r.Error))
	case r.Data.ResultType != "matrix":
		return nil, c.scrub(fmt.Errorf("prometheus returned a %q result, want a matrix", r.Data.ResultType))
	}

	out := make([]Series, 0, len(r.Data.Result))
	for _, result := range r.Data.Result {
		s := Series{Labels: result.Metric}
		for _, pair := range result.Values {
			at, okAt := pair[0].(float64)
			text, okValue := pair[1].(string)
			value, err := strconv.ParseFloat(text, 64)
			if !okAt || !okValue || err != nil {
				return nil, errors.New("decode prometheus response: malformed sample")
			}
			if math.IsNaN(value) || math.IsInf(value, 0) {
				continue
			}
			s.Points = append(s.Points, Point{At: time.UnixMilli(int64(math.Round(at * 1000))).UTC(), Value: value})
		}
		if len(s.Points) > 0 {
			out = append(out, s)
		}
	}
	return out, nil
}

// scrub removes the credentials from an error, in case a server or a library
// echoed them.
func (c *Client) scrub(err error) error {
	secrets := []string{c.token, c.password}
	if c.username != "" && c.password != "" {
		secrets = append(secrets, base64.StdEncoding.EncodeToString([]byte(c.username+":"+c.password)))
	}
	message := err.Error()
	clean := message
	for _, s := range secrets {
		if s != "" {
			clean = strings.ReplaceAll(clean, s, "***")
		}
	}
	if clean == message {
		return err
	}
	return errors.New(clean)
}

func seconds(t time.Time) string {
	return strconv.FormatFloat(float64(t.UnixMilli())/1000, 'f', -1, 64)
}

// excerpt is the start of a body that is not a Prometheus error.
func excerpt(body []byte) string {
	const limit = 200
	s := strings.TrimSpace(string(body))
	if len(s) > limit {
		s = s[:limit]
	}
	return s
}
