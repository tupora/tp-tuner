// SPDX-License-Identifier: FSL-1.1-ALv2

// Package store keeps metric snapshots in a local SQLite database. It takes no
// user name or password, so credentials cannot reach it.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"modernc.org/sqlite" // pure-Go SQLite driver

	"github.com/tupora/tp-tuner/internal/engine"
	"github.com/tupora/tp-tuner/internal/history"
)

// EnvPath overrides the location of the snapshot database.
const EnvPath = "TP_TUNER_STORE"

// busyWait is how long to wait for another process to release the database.
const busyWait = 5 * time.Second

// migrations bring the schema from user_version i to i+1. Append only.
var migrations = []string{
	`CREATE TABLE snapshots (
    id INTEGER PRIMARY KEY,
    target TEXT NOT NULL,
    engine TEXT NOT NULL,
    collected_at INTEGER NOT NULL, -- unix ms UTC
    uptime_ms INTEGER NOT NULL,
    server_id TEXT NOT NULL,
    endpoint TEXT NOT NULL,
    role TEXT NOT NULL,
    instance TEXT NOT NULL
);
-- Not unique: two snapshots may fall in the same millisecond.
CREATE INDEX snapshots_target_time ON snapshots(target, collected_at);
CREATE TABLE metrics (
    snapshot_id INTEGER NOT NULL REFERENCES snapshots(id) ON DELETE CASCADE,
    name TEXT NOT NULL,
    kind TEXT NOT NULL,
    value REAL NOT NULL,
    PRIMARY KEY(snapshot_id, name)
) WITHOUT ROWID;`,
}

// Store is an open snapshot database.
type Store struct{ db *sql.DB }

// Info describes one stored snapshot.
type Info struct {
	ID          int64
	CollectedAt time.Time
	Uptime      time.Duration
	Metrics     int // number of metrics
	Server      engine.Identity
}

// DefaultPath returns $TP_TUNER_STORE, or snapshots.db under
// $XDG_DATA_HOME/tp-tuner or ~/.local/share/tp-tuner.
func DefaultPath() (string, error) {
	if p := os.Getenv(EnvPath); p != "" {
		return p, nil
	}
	data := os.Getenv("XDG_DATA_HOME")
	if data == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("locate snapshot store: %w", err)
		}
		data = filepath.Join(home, ".local", "share")
	}
	return filepath.Join(data, "tp-tuner", "snapshots.db"), nil
}

// Open opens the database at path, creating it and its directory with
// owner-only permissions, and brings its schema up to date.
func Open(path string) (*Store, error) {
	return open(path, migrations)
}

func open(path string, steps []string) (*Store, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("snapshot store: %w", err)
	}
	if err := create(path); err != nil {
		return nil, fmt.Errorf("create snapshot store: %w", err)
	}
	// WAL and the busy timeout let one process read while another writes.
	dsn := url.URL{Scheme: "file", Path: filepath.ToSlash(path), RawQuery: url.Values{
		"_pragma": {fmt.Sprintf("busy_timeout(%d)", busyWait.Milliseconds()), "journal_mode(WAL)", "foreign_keys(1)"},
		"_txlock": {"immediate"},
	}.Encode()}
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return nil, fmt.Errorf("open snapshot store %s: %w", path, err)
	}
	db.SetMaxOpenConns(1)
	if err := migrate(db, steps); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("open snapshot store %s: %w", path, err)
	}
	return &Store{db: db}, nil
}

// create makes an empty file, so that SQLite does not pick the permissions.
func create(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if errors.Is(err, fs.ErrExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return f.Close()
}

// migrate applies the missing steps, each in its own transaction. Switching a
// new database to WAL fails at once, ignoring the busy timeout, while another
// process does the same, so a busy database is retried here.
func migrate(db *sql.DB, steps []string) error {
	deadline := time.Now().Add(busyWait)
	for {
		done, err := migrateOne(db, steps)
		switch {
		case busy(err) && time.Now().Before(deadline):
			time.Sleep(10 * time.Millisecond)
		case err != nil || done:
			return err
		}
	}
}

// busy reports whether err is SQLITE_BUSY or one of its extended codes.
func busy(err error) bool {
	const sqliteBusy = 5
	var e *sqlite.Error
	return errors.As(err, &e) && e.Code()&0xff == sqliteBusy
}

func migrateOne(db *sql.DB, steps []string) (done bool, err error) {
	tx, err := db.Begin()
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	var version int
	if err := tx.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		return false, fmt.Errorf("read schema version: %w", err)
	}
	switch {
	case version > len(steps):
		return false, fmt.Errorf("schema version %d is newer than this tp-tuner understands (%d): upgrade tp-tuner",
			version, len(steps))
	case version == len(steps):
		return true, nil
	}
	if _, err := tx.Exec(steps[version]); err != nil {
		return false, fmt.Errorf("migrate to version %d: %w", version+1, err)
	}
	// PRAGMA does not accept parameters; version is an integer we computed.
	if _, err := tx.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, version+1)); err != nil {
		return false, fmt.Errorf("set schema version: %w", err)
	}
	return false, tx.Commit()
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

// Save stores one snapshot of a target. A metric without a declared kind is
// stored with an empty kind, so that analysis reports it.
func (s *Store) Save(ctx context.Context, target, engineName string, snap engine.Snapshot,
	kinds map[string]engine.MetricKind) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("save snapshot: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx,
		`INSERT INTO snapshots (target, engine, collected_at, uptime_ms, server_id, endpoint, role, instance)
VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		target, engineName, snap.CollectedAt.UnixMilli(), snap.Uptime.Milliseconds(),
		snap.Server.ID, snap.Server.Endpoint, snap.Server.Role, snap.Server.Instance)
	if err != nil {
		return fmt.Errorf("save snapshot: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return fmt.Errorf("save snapshot: %w", err)
	}
	stmt, err := tx.PrepareContext(ctx, `INSERT INTO metrics (snapshot_id, name, kind, value) VALUES (?, ?, ?, ?)`)
	if err != nil {
		return fmt.Errorf("save snapshot: %w", err)
	}
	defer func() { _ = stmt.Close() }()
	for name, value := range snap.Metrics {
		if _, err := stmt.ExecContext(ctx, id, name, string(kinds[name]), value); err != nil {
			return fmt.Errorf("save metric %s: %w", name, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("save snapshot: %w", err)
	}
	return nil
}

// bounds converts a time range to milliseconds. A zero time is unbounded.
func bounds(from, to time.Time) (low, high int64) {
	low, high = math.MinInt64, math.MaxInt64
	if !from.IsZero() {
		low = from.UnixMilli()
	}
	if !to.IsZero() {
		high = to.UnixMilli()
	}
	return low, high
}

// List returns the snapshots of a target collected between from and to,
// inclusive, oldest first. A zero time leaves that side open.
func (s *Store) List(ctx context.Context, target string, from, to time.Time) ([]Info, error) {
	low, high := bounds(from, to)
	rows, err := s.db.QueryContext(ctx, `SELECT s.id, s.collected_at, s.uptime_ms,
       s.server_id, s.endpoint, s.role, s.instance, count(m.name)
FROM snapshots s LEFT JOIN metrics m ON m.snapshot_id = s.id
WHERE s.target = ? AND s.collected_at BETWEEN ? AND ?
GROUP BY s.id ORDER BY s.collected_at, s.id`, target, low, high)
	if err != nil {
		return nil, fmt.Errorf("list snapshots: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []Info
	for rows.Next() {
		var i Info
		var at, uptime int64
		if err := rows.Scan(&i.ID, &at, &uptime,
			&i.Server.ID, &i.Server.Endpoint, &i.Server.Role, &i.Server.Instance, &i.Metrics); err != nil {
			return nil, fmt.Errorf("list snapshots: %w", err)
		}
		i.CollectedAt = time.UnixMilli(at).UTC()
		i.Uptime = time.Duration(uptime) * time.Millisecond
		out = append(out, i)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list snapshots: %w", err)
	}
	return out, nil
}

// Prune deletes the snapshots of a target collected before the given time and
// returns how many were deleted.
func (s *Store) Prune(ctx context.Context, target string, before time.Time) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM snapshots WHERE target = ? AND collected_at < ?`,
		target, before.UnixMilli())
	if err != nil {
		return 0, fmt.Errorf("prune snapshots: %w", err)
	}
	return res.RowsAffected()
}

// Source returns the snapshots of a target as a history source.
func (s *Store) Source(target string) history.Source { return source{s, target} }

type source struct {
	store  *Store
	target string
}

// Series returns the snapshots between from and to, inclusive, and as
// history.Series.Before the newest one of each server collected before from.
func (s source) Series(ctx context.Context, from, to time.Time) (history.Series, error) {
	low, high := bounds(from, to)
	rows, err := s.store.db.QueryContext(ctx, `SELECT s.id, s.collected_at, s.uptime_ms,
       s.server_id, s.endpoint, s.role, s.instance, m.name, m.kind, m.value
FROM snapshots s LEFT JOIN metrics m ON m.snapshot_id = s.id
WHERE s.target = ?1 AND (s.collected_at BETWEEN ?2 AND ?3 OR s.id IN (
    SELECT id FROM (SELECT id, row_number() OVER (
        PARTITION BY server_id, endpoint, role, instance ORDER BY collected_at DESC, id DESC) AS n
    FROM snapshots WHERE target = ?1 AND collected_at < ?2) WHERE n = 1))
ORDER BY s.collected_at, s.id`, s.target, low, high)
	if err != nil {
		return history.Series{}, fmt.Errorf("read snapshots: %w", err)
	}
	defer func() { _ = rows.Close() }()
	series := history.Series{Kinds: map[string]engine.MetricKind{}}
	var sample history.Sample // the one being read
	last := int64(0)
	for rows.Next() {
		var id, at, uptime int64
		var name, kind sql.NullString
		var value sql.NullFloat64
		var server engine.Identity
		if err := rows.Scan(&id, &at, &uptime,
			&server.ID, &server.Endpoint, &server.Role, &server.Instance, &name, &kind, &value); err != nil {
			return history.Series{}, fmt.Errorf("read snapshots: %w", err)
		}
		if sample.Metrics == nil || id != last {
			last = id
			sample = history.Sample{
				At:      time.UnixMilli(at).UTC(),
				Uptime:  time.Duration(uptime) * time.Millisecond,
				Metrics: map[string]float64{},
				Server:  server,
			}
			if at < low {
				series.Before = append(series.Before, sample)
			} else {
				series.Samples = append(series.Samples, sample)
			}
		}
		if !name.Valid {
			continue
		}
		sample.Metrics[name.String] = value.Float64
		if kind.String != "" {
			series.Kinds[name.String] = engine.MetricKind(kind.String)
		}
	}
	if err := rows.Err(); err != nil {
		return history.Series{}, fmt.Errorf("read snapshots: %w", err)
	}
	return series, nil
}
