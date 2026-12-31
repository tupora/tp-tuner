// SPDX-License-Identifier: FSL-1.1-ALv2

// Package mysql implements the engine adapter and tuning rules for MySQL 8.0
// and later. MariaDB is not supported.
//
// The session is read-only. A least-privilege user needs:
//
//	GRANT PROCESS, REPLICATION CLIENT ON *.* TO 'tuner'@'%';
//	GRANT SELECT ON performance_schema.* TO 'tuner'@'%';
//	GRANT SELECT ON sys.* TO 'tuner'@'%';
//
// apply and rollback change global variables, which also work in a read-only
// session, and need:
//
//	GRANT SYSTEM_VARIABLES_ADMIN ON *.* TO 'tuner'@'%';
//
// Changing innodb_buffer_pool_size when it has no persisted entry also needs
// PERSIST_RO_VARIABLES_ADMIN, which MySQL asks for to remove the entry again:
//
//	GRANT PERSIST_RO_VARIABLES_ADMIN ON *.* TO 'tuner'@'%';
package mysql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"net"
	"strconv"
	"strings"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"

	"github.com/tupora/tp-tuner/internal/engine"
	"github.com/tupora/tp-tuner/internal/hostinfo"
)

// Name is the engine name used in target configuration.
const Name = "mysql"

const (
	defaultHost    = "127.0.0.1"
	defaultPort    = 3306
	connectTimeout = 10 * time.Second

	readOnlySQL = `SET SESSION TRANSACTION READ ONLY`
)

func init() {
	engine.Register(Name, Open)
}

// querier runs a query and returns each row keyed by column name. Tests
// replace it with canned rows.
type querier interface {
	Query(ctx context.Context, sql string, args ...any) ([]map[string]any, error)
}

type sqlQuerier struct{ conn *sql.Conn }

func (q sqlQuerier) Query(ctx context.Context, query string, args ...any) ([]map[string]any, error) {
	rows, err := q.conn.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	columns, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	var out []map[string]any
	for rows.Next() {
		values := make([]any, len(columns))
		targets := make([]any, len(columns))
		for i := range values {
			targets[i] = &values[i]
		}
		if err := rows.Scan(targets...); err != nil {
			return nil, err
		}
		row := make(map[string]any, len(columns))
		for i, column := range columns {
			if b, ok := values[i].([]byte); ok {
				values[i] = string(b)
			}
			row[column] = values[i]
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// Adapter reads and, for apply and rollback, changes one MySQL server.
type Adapter struct {
	q        querier
	host     string
	endpoint string // the address dialled
	now      func() time.Time
	close    func() error
	// abort closes the network connection under close.
	abort func() error

	// performanceSchemaReported is set once Inspect has named
	// performance_schema as missing.
	performanceSchemaReported bool
	// poolReported is set once CurrentConfig has said something of the buffer
	// pool size.
	poolReported bool
	// missingGrants are the grants Inspect has named as missing.
	missingGrants map[string]bool
}

var _ engine.Adapter = (*Adapter)(nil)

// Open connects to the server. The session is read-only.
func Open(ctx context.Context, p engine.Params) (engine.Adapter, error) {
	cfg, err := connConfig(p)
	if err != nil {
		return nil, fmt.Errorf("mysql connection settings: %w", err)
	}
	// Close needs the network connection, which the driver does not give out.
	var netConn net.Conn
	cfg.DialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := (&net.Dialer{}).DialContext(ctx, network, addr)
		netConn = c
		return c, err
	}
	connector, err := mysqldriver.NewConnector(cfg)
	if err != nil {
		return nil, fmt.Errorf("mysql connection settings: %w", err)
	}
	db := sql.OpenDB(connector)

	// Covers the handshake too, which the driver's dial timeout does not.
	ctx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()
	conn, err := db.Conn(ctx)
	if err != nil {
		_ = db.Close()
		return nil, connectError(err)
	}
	a := &Adapter{
		q: sqlQuerier{conn}, host: p.Host, endpoint: endpoint(cfg.Net, cfg.Addr), now: time.Now,
		close: func() error { return errors.Join(conn.Close(), db.Close()) },
		abort: netConn.Close,
	}
	if err := conn.PingContext(ctx); err != nil {
		_ = a.Close()
		return nil, connectError(err)
	}
	if _, err := conn.ExecContext(ctx, readOnlySQL); err != nil {
		_ = a.Close()
		return nil, fmt.Errorf("connect to mysql: make the session read-only: %w", err)
	}
	return a, nil
}

// connConfig builds the driver settings. The password is set on the struct, so
// it never appears in a connection string that could end up in an error.
func connConfig(p engine.Params) (*mysqldriver.Config, error) {
	mode, err := tlsMode(p)
	if err != nil {
		return nil, err
	}
	cfg := mysqldriver.NewConfig()
	cfg.User = p.User
	cfg.Passwd = p.Password
	cfg.DBName = p.Database
	if strings.HasPrefix(p.Host, "/") {
		cfg.Net, cfg.Addr = "unix", p.Host
	} else {
		host, port := p.Host, p.Port
		if host == "" {
			host = defaultHost
		}
		if port == 0 {
			port = defaultPort
		}
		cfg.Net = "tcp"
		cfg.Addr = net.JoinHostPort(strings.Trim(host, "[]"), strconv.Itoa(port))
	}
	cfg.TLSConfig = mode
	cfg.Timeout = connectTimeout
	cfg.ConnectionAttributes = "program_name:tp-tuner"
	// The driver would otherwise print its own messages to stderr.
	cfg.Logger = &mysqldriver.NopLogger{}
	return cfg, nil
}

// tlsMode maps the target's sslmode to the driver's TLS setting. When the
// target sets none, TLS is required for any server that is not on this
// machine. "require" encrypts without verifying the certificate, like the
// PostgreSQL mode of the same name.
func tlsMode(p engine.Params) (string, error) {
	mode := p.SSLMode
	if mode == "" {
		mode = "require"
		if hostinfo.IsLocal(p.Host) {
			mode = "prefer"
		}
	}
	switch mode {
	case "disable":
		return "false", nil
	case "prefer":
		return "preferred", nil
	case "require":
		return "skip-verify", nil
	case "verify-full":
		return "true", nil
	}
	return "", fmt.Errorf("unknown sslmode %q (want disable, prefer, require or verify-full)", mode)
}

// connectError explains how to opt out when the server does not offer TLS.
func connectError(err error) error {
	if errors.Is(err, mysqldriver.ErrNoTLS) {
		return fmt.Errorf("connect to mysql: the server does not offer TLS; enable TLS on the server, "+
			"or set sslmode: disable on the target to connect without encryption: %w", err)
	}
	return fmt.Errorf("connect to mysql: %w", err)
}

// closeTimeout bounds saying goodbye to a server that no longer reads.
var closeTimeout = 2 * time.Second

// Close closes the connection. The driver sends its goodbye without a
// deadline, so the network connection is closed under it when that takes too
// long.
func (a *Adapter) Close() error {
	if a.close == nil {
		return nil
	}
	if a.abort != nil {
		timer := time.AfterFunc(closeTimeout, func() { _ = a.abort() })
		defer timer.Stop()
	}
	return a.close()
}

// one runs a query that must return exactly one row.
func (a *Adapter) one(ctx context.Context, query string) (map[string]any, error) {
	rows, err := a.q.Query(ctx, query)
	if err != nil {
		return nil, err
	}
	if len(rows) != 1 {
		return nil, fmt.Errorf("query returned %d rows, want 1", len(rows))
	}
	return rows[0], nil
}

// number converts a column value. MySQL reports status values and decimals as
// text.
func number(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int64:
		return float64(n), true
	case uint64:
		return float64(n), true
	case int32:
		return float64(n), true
	case int:
		return float64(n), true
	case string:
		f, err := strconv.ParseFloat(n, 64)
		return f, err == nil && !math.IsNaN(f) && !math.IsInf(f, 0)
	}
	return 0, false
}

func text(v any) string {
	s, _ := v.(string)
	return s
}

func firstLine(err error) string {
	line, _, _ := strings.Cut(err.Error(), "\n")
	return line
}
