// SPDX-License-Identifier: FSL-1.1-ALv2

// Package postgres implements the engine adapter and tuning rules for
// PostgreSQL 13 and later.
package postgres

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/tupora/tp-tuner/internal/engine"
	"github.com/tupora/tp-tuner/internal/hostinfo"
	"github.com/tupora/tp-tuner/internal/recommend"
)

// Name is the engine name used in target configuration.
const Name = "postgres"

func init() {
	engine.Register(Name, Open)
}

// querier runs a query and returns each row keyed by column name. Tests
// replace it with canned rows.
type querier interface {
	Query(ctx context.Context, sql string, args ...any) ([]map[string]any, error)
}

type pgxQuerier struct{ conn *pgx.Conn }

func (q pgxQuerier) Query(ctx context.Context, sql string, args ...any) ([]map[string]any, error) {
	rows, err := q.conn.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToMap)
}

// Adapter reads one PostgreSQL server.
type Adapter struct {
	q        querier
	host     string
	endpoint string // host:port connected to
	now      func() time.Time
	close    func(context.Context) error
}

var _ engine.Adapter = (*Adapter)(nil)

// Open connects to the server. The session is read-only.
func Open(ctx context.Context, p engine.Params) (engine.Adapter, error) {
	cfg, err := connConfig(p)
	if err != nil {
		return nil, fmt.Errorf("postgres connection settings: %w", err)
	}
	// Set on the parsed config so the password never appears in a string that
	// could end up in an error message.
	if p.Password != "" {
		cfg.Password = p.Password
	}
	cfg.RuntimeParams["default_transaction_read_only"] = "on"
	cfg.RuntimeParams["application_name"] = "tp-tuner"
	if cfg.ConnectTimeout == 0 {
		cfg.ConnectTimeout = 10 * time.Second
	}
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return nil, connectError(err)
	}
	info := conn.PgConn().ConnectionInfo()
	return &Adapter{
		q: pgxQuerier{conn}, host: cfg.Host, endpoint: endpoint(info.Host, info.Port),
		now: time.Now, close: conn.Close,
	}, nil
}

// TargetHost returns the host the driver would connect to, taking PGHOST and
// service files into account. When it may try several, one that is not this
// machine is preferred.
func TargetHost(p engine.Params) (string, error) {
	cfg, err := pgx.ParseConfig(connString(p))
	if err != nil {
		return "", fmt.Errorf("postgres connection settings: %w", err)
	}
	if hostinfo.IsLocal(cfg.Host) {
		for _, f := range cfg.Fallbacks {
			if !hostinfo.IsLocal(f.Host) {
				return f.Host, nil
			}
		}
	}
	return cfg.Host, nil
}

// connConfig parses the connection settings. When the target sets no sslmode,
// TLS is required for any server that is not on this machine, because the
// driver's default would fall back to sending the password unencrypted.
func connConfig(p engine.Params) (*pgx.ConnConfig, error) {
	cfg, err := pgx.ParseConfig(connString(p))
	if err != nil || p.SSLMode != "" || !remotePlaintext(cfg) {
		return cfg, err
	}
	p.SSLMode = "require"
	return pgx.ParseConfig(connString(p))
}

// remotePlaintext reports whether cfg may connect to another machine without
// TLS. It looks at the hosts the driver resolved, so that PGHOST and service
// files are covered. A stricter mode from the environment, such as
// PGSSLMODE=verify-full, never connects in plain text and so is kept.
func remotePlaintext(cfg *pgx.ConnConfig) bool {
	if cfg.TLSConfig == nil && !hostinfo.IsLocal(cfg.Host) {
		return true
	}
	return slices.ContainsFunc(cfg.Fallbacks, func(f *pgconn.FallbackConfig) bool {
		return f.TLSConfig == nil && !hostinfo.IsLocal(f.Host)
	})
}

// connectError leads with what ended the connection attempts, and explains how
// to opt out when that is a server without TLS.
func connectError(err error) error {
	cause := finalCause(err)
	// pgx has no sentinel error for this case.
	if strings.Contains(cause.Error(), "server refused TLS connection") {
		return fmt.Errorf("connect to postgres: the server does not offer TLS; enable TLS on the server, "+
			"or set sslmode: disable on the target to connect without encryption: %w", err)
	}
	if cause != err {
		return fmt.Errorf("connect to postgres: %w\nall attempts: %w", cause, err)
	}
	return fmt.Errorf("connect to postgres: %w", err)
}

// finalCause returns the error that best explains several failed connection
// attempts, or err itself. pgx joins the errors of all attempts in order, for
// example the refused TLS attempt of sslmode=prefer before the plain one.
//
// An answer from a server says more than a refused TLS attempt or a failed
// dial. Among answers, a pg_hba.conf rejection is the least telling: with
// hostssl or hostnossl rules it only says that this kind of connection is not
// the one to use. Otherwise the last attempt that reached a server wins.
func finalCause(err error) error {
	var connectErr *pgconn.ConnectError
	var joined interface{ Unwrap() []error }
	if !errors.As(err, &connectErr) || !errors.As(connectErr.Unwrap(), &joined) {
		return err
	}
	attempts := joined.Unwrap()
	if len(attempts) < 2 {
		return err
	}
	rank := func(attempt error) int {
		var pgErr *pgconn.PgError
		switch {
		case errors.As(attempt, &pgErr):
			// The message is translated, but names the file in any language.
			if pgErr.Code == "28000" && strings.Contains(pgErr.Message, "pg_hba.conf") {
				return 2
			}
			return 3
		// pgx has no type for a failed dial.
		case strings.Contains(attempt.Error(), "): dial error: "):
			return 0
		}
		return 1
	}
	best := attempts[len(attempts)-1]
	for _, attempt := range slices.Backward(attempts) {
		if rank(attempt) > rank(best) {
			best = attempt
		}
	}
	return best
}

// connString builds a keyword/value connection string without the password.
func connString(p engine.Params) string {
	quote := strings.NewReplacer(`\`, `\\`, `'`, `\'`)
	var parts []string
	add := func(key, value string) {
		if value != "" {
			parts = append(parts, key+"='"+quote.Replace(value)+"'")
		}
	}
	add("host", p.Host)
	if p.Port != 0 {
		add("port", fmt.Sprint(p.Port))
	}
	add("user", p.User)
	add("dbname", p.Database)
	add("sslmode", p.SSLMode)
	return strings.Join(parts, " ")
}

// closeTimeout bounds saying goodbye to a server that no longer reads.
var closeTimeout = 2 * time.Second

// Close closes the connection.
func (a *Adapter) Close() error {
	if a.close == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), closeTimeout)
	defer cancel()
	return a.close(ctx)
}

// Apply is not supported yet.
func (a *Adapter) Apply(context.Context, []recommend.Recommendation) error {
	return fmt.Errorf("applying changes to PostgreSQL is not supported in this release: %w", engine.ErrNotImplemented)
}

// one runs a query that must return exactly one row.
func (a *Adapter) one(ctx context.Context, sql string) (map[string]any, error) {
	rows, err := a.q.Query(ctx, sql)
	if err != nil {
		return nil, err
	}
	if len(rows) != 1 {
		return nil, fmt.Errorf("query returned %d rows, want 1", len(rows))
	}
	return rows[0], nil
}

func number(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int64:
		return float64(n), true
	case int32:
		return float64(n), true
	case int:
		return float64(n), true
	}
	return 0, false
}

func text(v any) string {
	s, _ := v.(string)
	return s
}

func seconds(v any) time.Duration {
	n, _ := number(v)
	return time.Duration(max(n, 0) * float64(time.Second))
}
