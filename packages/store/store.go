// Package store is the durable system of record (SQLite, pure Go) for users,
// credentials, drives, leases, sessions, snapshots and events.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

var (
	ErrNotFound = errors.New("not found")
	ErrConflict = errors.New("conflict")
)

// DB wraps *sql.DB. Writers are serialised through one connection so lease
// transactions are strictly ordered; WAL keeps readers non-blocking.
type DB struct {
	*sql.DB
}

// Open opens (creating if needed) the database at path and applies migrations.
func Open(path string) (*DB, error) {
	dsn := fmt.Sprintf("file:%s?_pragma=journal_mode(WAL)&_pragma=synchronous(FULL)&_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)", path)
	sdb, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	sdb.SetMaxOpenConns(1)
	db := &DB{sdb}
	if err := db.migrate(context.Background()); err != nil {
		sdb.Close()
		return nil, err
	}
	return db, nil
}

// migrations are append-only. Never edit an applied entry; add a new one.
var migrations = []string{
	`CREATE TABLE users (
		id TEXT PRIMARY KEY,
		username TEXT NOT NULL UNIQUE COLLATE NOCASE,
		password_hash TEXT NOT NULL,
		role TEXT NOT NULL CHECK (role IN ('admin','user')),
		created_at INTEGER NOT NULL,
		disabled INTEGER NOT NULL DEFAULT 0
	);
	CREATE TABLE tokens (
		id TEXT PRIMARY KEY,
		user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		name TEXT NOT NULL,
		kind TEXT NOT NULL CHECK (kind IN ('login','api')),
		token_hash TEXT NOT NULL UNIQUE,
		created_at INTEGER NOT NULL,
		expires_at INTEGER,
		revoked_at INTEGER,
		last_used_at INTEGER
	);
	CREATE TABLE drives (
		id TEXT PRIMARY KEY,
		name TEXT NOT NULL UNIQUE COLLATE NOCASE,
		capacity_bytes INTEGER NOT NULL,
		filesystem TEXT NOT NULL,
		label TEXT NOT NULL,
		profile TEXT NOT NULL,
		usb_serial TEXT NOT NULL UNIQUE,
		usb_vendor_id INTEGER NOT NULL,
		usb_product_id INTEGER NOT NULL,
		usb_manufacturer TEXT NOT NULL,
		usb_product TEXT NOT NULL,
		image_path TEXT NOT NULL,
		epoch INTEGER NOT NULL DEFAULT 0,
		needs_check INTEGER NOT NULL DEFAULT 0,
		created_at INTEGER NOT NULL,
		archived_at INTEGER
	);
	CREATE TABLE drive_perms (
		drive_id TEXT NOT NULL REFERENCES drives(id) ON DELETE CASCADE,
		user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		access TEXT NOT NULL CHECK (access IN ('read','write')),
		PRIMARY KEY (drive_id, user_id)
	);
	CREATE TABLE leases (
		drive_id TEXT PRIMARY KEY REFERENCES drives(id) ON DELETE CASCADE,
		state TEXT NOT NULL CHECK (state IN ('free','active','fenced')),
		holder_user_id TEXT,
		holder_client TEXT,
		epoch INTEGER NOT NULL DEFAULT 0,
		acquired_at INTEGER,
		heartbeat_at INTEGER,
		expires_at INTEGER
	);
	CREATE TABLE sessions (
		id TEXT PRIMARY KEY,
		drive_id TEXT NOT NULL REFERENCES drives(id) ON DELETE CASCADE,
		user_id TEXT NOT NULL REFERENCES users(id),
		client_id TEXT NOT NULL,
		epoch INTEGER NOT NULL,
		token_hash TEXT NOT NULL UNIQUE,
		created_at INTEGER NOT NULL,
		closed_at INTEGER,
		close_reason TEXT
	);
	CREATE TABLE snapshots (
		id TEXT PRIMARY KEY,
		drive_id TEXT NOT NULL REFERENCES drives(id) ON DELETE CASCADE,
		created_at INTEGER NOT NULL,
		path TEXT NOT NULL,
		size_bytes INTEGER NOT NULL,
		sha256 TEXT NOT NULL,
		reason TEXT NOT NULL
	);
	CREATE TABLE events (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		ts INTEGER NOT NULL,
		type TEXT NOT NULL,
		drive_id TEXT,
		user_id TEXT,
		data TEXT NOT NULL DEFAULT '{}'
	);
	CREATE INDEX events_ts ON events(ts);`,
	`ALTER TABLE drives ADD COLUMN partition_scheme TEXT NOT NULL DEFAULT 'mbr';
	ALTER TABLE drives ADD COLUMN write_through INTEGER NOT NULL DEFAULT 0;
	CREATE TABLE storage_providers (
		id TEXT PRIMARY KEY,
		name TEXT NOT NULL UNIQUE COLLATE NOCASE,
		kind TEXT NOT NULL,
		config_enc TEXT NOT NULL,
		created_at INTEGER NOT NULL,
		updated_at INTEGER NOT NULL,
		last_tested_at INTEGER,
		last_error TEXT NOT NULL DEFAULT ''
	);
	CREATE TABLE sync_policies (
		drive_id TEXT PRIMARY KEY REFERENCES drives(id) ON DELETE CASCADE,
		provider_id TEXT NOT NULL REFERENCES storage_providers(id) ON DELETE CASCADE,
		mode TEXT NOT NULL CHECK (mode IN ('image_incremental','files_sync')),
		prefix TEXT NOT NULL DEFAULT '',
		sync_on_eject INTEGER NOT NULL DEFAULT 1,
		interval_minutes INTEGER NOT NULL DEFAULT 0,
		keep_snapshots INTEGER NOT NULL DEFAULT 10,
		enabled INTEGER NOT NULL DEFAULT 1,
		last_synced_at INTEGER,
		updated_at INTEGER NOT NULL
	);
	CREATE TABLE sync_jobs (
		id TEXT PRIMARY KEY,
		drive_id TEXT NOT NULL REFERENCES drives(id) ON DELETE CASCADE,
		provider_id TEXT NOT NULL REFERENCES storage_providers(id) ON DELETE CASCADE,
		mode TEXT NOT NULL,
		state TEXT NOT NULL CHECK (state IN ('queued','running','succeeded','failed')),
		trigger TEXT NOT NULL,
		bytes_total INTEGER NOT NULL DEFAULT 0,
		bytes_uploaded INTEGER NOT NULL DEFAULT 0,
		files_total INTEGER NOT NULL DEFAULT 0,
		files_uploaded INTEGER NOT NULL DEFAULT 0,
		manifest_key TEXT NOT NULL DEFAULT '',
		error TEXT NOT NULL DEFAULT '',
		created_at INTEGER NOT NULL,
		started_at INTEGER,
		finished_at INTEGER
	);
	CREATE INDEX sync_jobs_drive ON sync_jobs(drive_id, created_at DESC);
	CREATE TABLE webhooks (
		id TEXT PRIMARY KEY,
		name TEXT NOT NULL,
		url TEXT NOT NULL,
		secret_enc TEXT NOT NULL DEFAULT '',
		events TEXT NOT NULL DEFAULT '*',
		enabled INTEGER NOT NULL DEFAULT 1,
		created_at INTEGER NOT NULL
	);
	CREATE TABLE webhook_deliveries (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		webhook_id TEXT NOT NULL REFERENCES webhooks(id) ON DELETE CASCADE,
		event_type TEXT NOT NULL,
		status_code INTEGER NOT NULL DEFAULT 0,
		error TEXT NOT NULL DEFAULT '',
		attempt INTEGER NOT NULL DEFAULT 1,
		created_at INTEGER NOT NULL
	);
	CREATE INDEX webhook_deliveries_wh ON webhook_deliveries(webhook_id, created_at DESC);
	CREATE TABLE oidc_providers (
		id TEXT PRIMARY KEY,
		name TEXT NOT NULL UNIQUE COLLATE NOCASE,
		issuer_url TEXT NOT NULL,
		client_id TEXT NOT NULL,
		client_secret_enc TEXT NOT NULL DEFAULT '',
		scopes TEXT NOT NULL DEFAULT 'openid profile email',
		auto_provision INTEGER NOT NULL DEFAULT 1,
		default_role TEXT NOT NULL DEFAULT 'user' CHECK (default_role IN ('admin','user')),
		enabled INTEGER NOT NULL DEFAULT 1,
		created_at INTEGER NOT NULL
	);
	CREATE TABLE user_identities (
		provider_id TEXT NOT NULL REFERENCES oidc_providers(id) ON DELETE CASCADE,
		subject TEXT NOT NULL,
		user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		email TEXT NOT NULL DEFAULT '',
		created_at INTEGER NOT NULL,
		PRIMARY KEY (provider_id, subject)
	);`,
}

func (db *DB) migrate(ctx context.Context) error {
	if _, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (version INTEGER PRIMARY KEY, applied_at INTEGER NOT NULL)`); err != nil {
		return err
	}
	var cur int
	if err := db.QueryRowContext(ctx, `SELECT COALESCE(MAX(version),0) FROM schema_migrations`).Scan(&cur); err != nil {
		return err
	}
	if cur > len(migrations) {
		return fmt.Errorf("database schema v%d is newer than this binary (v%d); refusing to open (downgrade not supported)", cur, len(migrations))
	}
	for v := cur; v < len(migrations); v++ {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, migrations[v]); err != nil {
			tx.Rollback()
			return fmt.Errorf("migration %d: %w", v+1, err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations(version, applied_at) VALUES (?,?)`, v+1, time.Now().Unix()); err != nil {
			tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

// Tx runs fn in a transaction, rolling back on error.
func (db *DB) Tx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

// IsUnique reports whether err is a SQLite UNIQUE constraint violation.
func IsUnique(err error) bool {
	return err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed")
}
