package storage

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	_ "modernc.org/sqlite"
)

// DB wraps the database connection
type DB struct {
	*sql.DB
}

// NewDB creates a new database connection
func NewDB(databaseURL string) (*DB, error) {
	// Create directory if it doesn't exist (for SQLite)
	if filepath.Ext(databaseURL) == ".db" {
		dir := filepath.Dir(databaseURL)
		// History/bookmarks are private: owner-only data dir.
		if err := os.MkdirAll(dir, 0700); err != nil {
			return nil, fmt.Errorf("failed to create data directory: %w", err)
		}
	}

	// WAL + long busy_timeout: concurrent request bursts (snapshot, history,
	// /tabs/current) would otherwise return SQLITE_BUSY while another writer
	// holds a transaction.  Single open connection (below) also matches how
	// Go apps typically use a single on-disk SQLite file.
	dsn := databaseURL + "?_pragma=journal_mode(WAL)" +
		"&_pragma=foreign_keys(1)" +
		"&_pragma=busy_timeout(10000)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("failed to open database: %w", err)
	}

	// With multiple pooled connections, separate writers from different
	// requests can all hit SQLITE_BUSY at once. One connection serializes
	// access; WAL + busy_timeout still help when long writes overlap.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(0)

	// Test connection
	if err := db.Ping(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("failed to ping database: %w", err)
	}
	// Tighten DB/WAL/SHM to owner-only (also fixes pre-existing files
	// created under a permissive umask).
	for _, suffix := range []string{"", "-wal", "-shm"} {
		_ = os.Chmod(databaseURL+suffix, 0600)
	}

	return &DB{db}, nil
}

// Migrate runs all database migrations. The CREATE TABLE statements are
// idempotent (IF NOT EXISTS) so running this repeatedly is safe. Column
// additions are performed via addColumnIfMissing which silently ignores the
// "duplicate column" error SQLite returns when the column already exists.
func Migrate(db *DB) error {
	migrations := []string{
		createUsersTable,
		createUserVersionsTable,
		createDevicesTable,
		createDeviceVersionsTable,
		createTabsCurrentTable,
		createTabHistoryTable,
		createAuthTokensTable,
		createBookmarkStateTable,
		createBookmarkNodesTable,
		createServerMetaTable,
		createWebSessionsTable,
		createBookmarkTombstonesTable,
		createDedupeRunsTable,
		createSharedLinksTable,
	}

	for i, migration := range migrations {
		if _, err := db.Exec(migration); err != nil {
			return fmt.Errorf("failed to run migration %d: %w", i+1, err)
		}
	}

	// Additive column migrations.  SQLite doesn't support `ADD COLUMN IF NOT
	// EXISTS`, so we apply them one by one and swallow the duplicate-column
	// error.  Keep this list append-only.  These must run before
	// createIndices: on a database that predates a column (e.g. devices
	// without revoked_at), an index on that column fails the whole
	// migration if the column has not been added yet.
	additive := []struct {
		table, column, def string
	}{
		{"devices", "revoked_at", "DATETIME"},
		{"tab_history", "update_triggers", "TEXT"},
		// Bookmark version at which the account was last purged (0 = never).
		// Clients whose base predates it must not push: their tree is the
		// pre-purge tree and uploading it would resurrect the purge.
		{"bookmark_state", "purged_version", "INTEGER NOT NULL DEFAULT 0"},
	}
	for _, a := range additive {
		if err := addColumnIfMissing(db, a.table, a.column, a.def); err != nil {
			return fmt.Errorf("failed to add %s.%s: %w", a.table, a.column, err)
		}
	}

	if _, err := db.Exec(createIndices); err != nil {
		return fmt.Errorf("failed to create indices: %w", err)
	}

	return nil
}

// addColumnIfMissing issues `ALTER TABLE ... ADD COLUMN` but tolerates the
// column already existing.  We detect that case by matching the SQLite error
// text, which is the stable way to do it with modernc.org/sqlite.
func addColumnIfMissing(db *DB, table, column, def string) error {
	stmt := fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s", table, column, def)
	if _, err := db.Exec(stmt); err != nil {
		msg := err.Error()
		if strings.Contains(msg, "duplicate column") || strings.Contains(msg, "already exists") {
			return nil
		}
		return err
	}
	return nil
}

const createUsersTable = `
CREATE TABLE IF NOT EXISTS users (
    id TEXT PRIMARY KEY,
    email TEXT UNIQUE,
    created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
    quota_limit_mb INTEGER DEFAULT 100,
    quota_used_bytes INTEGER DEFAULT 0
);`

const createDevicesTable = `
CREATE TABLE IF NOT EXISTS devices (
    id TEXT PRIMARY KEY,
    user_id TEXT NOT NULL,
    browser TEXT NOT NULL,
    device_name TEXT NOT NULL,
    created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
    last_seen_at DATETIME DEFAULT CURRENT_TIMESTAMP,
    revoked_at DATETIME DEFAULT NULL,
    FOREIGN KEY (user_id) REFERENCES users (id) ON DELETE CASCADE
);`

const createUserVersionsTable = `
CREATE TABLE IF NOT EXISTS user_versions (
    user_id TEXT PRIMARY KEY,
    version INTEGER NOT NULL DEFAULT 0,
    updated_at DATETIME DEFAULT CURRENT_TIMESTAMP,
    FOREIGN KEY (user_id) REFERENCES users (id) ON DELETE CASCADE
);`

const createDeviceVersionsTable = `
CREATE TABLE IF NOT EXISTS device_versions (
    device_id TEXT PRIMARY KEY,
    user_id TEXT NOT NULL,
    version INTEGER NOT NULL DEFAULT 0,
    updated_at DATETIME DEFAULT CURRENT_TIMESTAMP,
    FOREIGN KEY (user_id) REFERENCES users (id) ON DELETE CASCADE,
    FOREIGN KEY (device_id) REFERENCES devices (id) ON DELETE CASCADE
);`

const createTabsCurrentTable = `
CREATE TABLE IF NOT EXISTS tabs_current (
    id TEXT PRIMARY KEY,
    user_id TEXT NOT NULL,
    device_id TEXT NOT NULL,
    tab_id_hash TEXT NOT NULL,
    url TEXT NOT NULL,
    title TEXT NOT NULL,
    favicon_url TEXT,
    window_id INTEGER NOT NULL,
    pinned BOOLEAN DEFAULT FALSE,
    discarded BOOLEAN DEFAULT FALSE,
    last_active_at DATETIME NOT NULL,
    updated_at DATETIME DEFAULT CURRENT_TIMESTAMP,
    version INTEGER NOT NULL,
    FOREIGN KEY (user_id) REFERENCES users (id) ON DELETE CASCADE,
    FOREIGN KEY (device_id) REFERENCES devices (id) ON DELETE CASCADE,
    UNIQUE (user_id, device_id, tab_id_hash)
);`

const createTabHistoryTable = `
CREATE TABLE IF NOT EXISTS tab_history (
    id TEXT PRIMARY KEY,
    user_id TEXT NOT NULL,
    device_id TEXT NOT NULL,
    event_type TEXT NOT NULL,
    url TEXT NOT NULL,
    title TEXT NOT NULL,
    favicon_url TEXT,
    window_id INTEGER NOT NULL,
    tab_correlation_id TEXT NOT NULL,
    occurred_at DATETIME NOT NULL,
    size_bytes INTEGER NOT NULL DEFAULT 0,
    FOREIGN KEY (user_id) REFERENCES users (id) ON DELETE CASCADE,
    FOREIGN KEY (device_id) REFERENCES devices (id) ON DELETE CASCADE
);`

const createAuthTokensTable = `
CREATE TABLE IF NOT EXISTS auth_tokens (
    id TEXT PRIMARY KEY,
    user_id TEXT NOT NULL,
    device_id TEXT,
    type TEXT NOT NULL,
    token_hash TEXT NOT NULL,
    expires_at DATETIME NOT NULL,
    created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
    revoked BOOLEAN DEFAULT FALSE,
    FOREIGN KEY (user_id) REFERENCES users (id) ON DELETE CASCADE,
    FOREIGN KEY (device_id) REFERENCES devices (id) ON DELETE CASCADE
);`

// bookmark_state: one row per user; version bumps on full-tree PUT.
const createBookmarkStateTable = `
CREATE TABLE IF NOT EXISTS bookmark_state (
    user_id TEXT PRIMARY KEY,
    version INTEGER NOT NULL DEFAULT 0,
    updated_at DATETIME DEFAULT CURRENT_TIMESTAMP,
    FOREIGN KEY (user_id) REFERENCES users (id) ON DELETE CASCADE
);`

// bookmark_nodes: flat tree (id is client bookmark id, stable per browser profile).
const createBookmarkNodesTable = `
CREATE TABLE IF NOT EXISTS bookmark_nodes (
    id TEXT NOT NULL,
    user_id TEXT NOT NULL,
    parent_id TEXT,
    title TEXT NOT NULL DEFAULT '',
    url TEXT,
    position INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (user_id, id),
    FOREIGN KEY (user_id) REFERENCES users (id) ON DELETE CASCADE
);`

const createIndices = `
CREATE INDEX IF NOT EXISTS idx_devices_user_id ON devices (user_id);
CREATE INDEX IF NOT EXISTS idx_devices_last_seen ON devices (last_seen_at);
CREATE INDEX IF NOT EXISTS idx_devices_revoked_at ON devices (revoked_at);

CREATE INDEX IF NOT EXISTS idx_user_versions_user_id ON user_versions (user_id);
CREATE INDEX IF NOT EXISTS idx_device_versions_user_id ON device_versions (user_id);

CREATE INDEX IF NOT EXISTS idx_tabs_current_user_id ON tabs_current (user_id);
CREATE INDEX IF NOT EXISTS idx_tabs_current_device_id ON tabs_current (device_id);
CREATE INDEX IF NOT EXISTS idx_tabs_current_updated_at ON tabs_current (updated_at);
CREATE INDEX IF NOT EXISTS idx_tabs_current_version ON tabs_current (user_id, version);

CREATE INDEX IF NOT EXISTS idx_tab_history_user_id ON tab_history (user_id);
CREATE INDEX IF NOT EXISTS idx_tab_history_device_id ON tab_history (device_id);
CREATE INDEX IF NOT EXISTS idx_tab_history_occurred_at ON tab_history (occurred_at);
CREATE INDEX IF NOT EXISTS idx_tab_history_correlation ON tab_history (tab_correlation_id);

CREATE INDEX IF NOT EXISTS idx_auth_tokens_user_id ON auth_tokens (user_id);
CREATE INDEX IF NOT EXISTS idx_auth_tokens_device_id ON auth_tokens (device_id);
CREATE INDEX IF NOT EXISTS idx_auth_tokens_hash ON auth_tokens (token_hash);
CREATE INDEX IF NOT EXISTS idx_auth_tokens_expires ON auth_tokens (expires_at);

CREATE INDEX IF NOT EXISTS idx_bookmark_nodes_user_id ON bookmark_nodes (user_id);
CREATE INDEX IF NOT EXISTS idx_web_sessions_user_id ON web_sessions (user_id);
CREATE INDEX IF NOT EXISTS idx_web_sessions_hash ON web_sessions (token_hash);
CREATE INDEX IF NOT EXISTS idx_bookmark_tombstones_user_id ON bookmark_tombstones (user_id);
CREATE INDEX IF NOT EXISTS idx_dedupe_runs_user_id ON dedupe_runs (user_id, created_at);
CREATE INDEX IF NOT EXISTS idx_shared_links_target ON shared_links (user_id, target_device_id, expires_at);

CREATE INDEX IF NOT EXISTS idx_tab_history_user_url_at ON tab_history (user_id, url, occurred_at);

-- Keyset history pagination and bounded visits scan: (user, occurred_at, id).
CREATE INDEX IF NOT EXISTS idx_tab_history_user_occurred_id ON tab_history (user_id, occurred_at DESC, id DESC);
-- Session aggregation grouping by tab lifetime.
CREATE INDEX IF NOT EXISTS idx_tab_history_user_device_corr_at ON tab_history (user_id, device_id, tab_correlation_id, occurred_at);
`

// server_meta holds installation-scoped values that must survive restarts but
// are regenerated when the database is recreated from scratch.
const createServerMetaTable = `
CREATE TABLE IF NOT EXISTS server_meta (
    key TEXT PRIMARY KEY,
    value TEXT NOT NULL
);`

// EnsureServerEpoch returns a stable identifier for this database. It is
// generated on first use and destroyed with the file, so a client that sees a
// different epoch than it last recorded knows the server was reset — rather
// than inferring it from an empty incremental pull, which is indistinguishable
// from "nothing changed".
func EnsureServerEpoch(db *DB) (string, error) {
	var epoch string
	err := db.QueryRow(`SELECT value FROM server_meta WHERE key = 'server_epoch'`).Scan(&epoch)
	if err == nil && epoch != "" {
		return epoch, nil
	}
	if err != nil && err != sql.ErrNoRows {
		return "", err
	}
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	epoch = hex.EncodeToString(buf)
	if _, err := db.Exec(`INSERT OR IGNORE INTO server_meta (key, value) VALUES ('server_epoch', ?)`, epoch); err != nil {
		return "", err
	}
	// Re-read: a concurrent starter may have won the INSERT.
	if err := db.QueryRow(`SELECT value FROM server_meta WHERE key = 'server_epoch'`).Scan(&epoch); err != nil {
		return "", err
	}
	return epoch, nil
}

// Backup writes a consistent snapshot of the database to dest using
// SQLite VACUUM INTO, which is safe while the server is running (it
// includes WAL content, unlike copying the .db file). It refuses to
// overwrite an existing file.
func Backup(db *DB, dest string) error {
	if _, err := os.Stat(dest); err == nil {
		return fmt.Errorf("backup destination already exists: %s", dest)
	}
	if dir := filepath.Dir(dest); dir != "." && dir != "" {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return fmt.Errorf("create backup directory: %w", err)
		}
	}
	// VACUUM INTO does not accept a bound parameter in all drivers;
	// quote the path as a SQL string literal with '' escaping.
	quoted := "'" + strings.ReplaceAll(dest, "'", "''") + "'"
	if _, err := db.Exec("VACUUM INTO " + quoted); err != nil {
		return fmt.Errorf("vacuum into %s: %w", dest, err)
	}
	return nil
}

// web_sessions: server-side sessions for the account web page. Only the
// SHA-256 hash of the cookie value is stored, so a database leak does not
// hand out live sessions. Distinct from device tokens: a web session can
// never sync, and a device token can never open the account page.
const createWebSessionsTable = `
CREATE TABLE IF NOT EXISTS web_sessions (
    id TEXT PRIMARY KEY,
    user_id TEXT NOT NULL,
    token_hash TEXT NOT NULL UNIQUE,
    created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
    expires_at DATETIME NOT NULL,
    revoked_at DATETIME DEFAULT NULL,
    FOREIGN KEY (user_id) REFERENCES users (id) ON DELETE CASCADE
);`

// bookmark_tombstones: node ids removed by a server-side dedupe run.
// Stale clients still holding those nodes get them stripped from pushes
// and learn the ids from GET /bookmarks so they can drop local copies
// instead of resurrecting the duplicates on the next sync.
const createBookmarkTombstonesTable = `
CREATE TABLE IF NOT EXISTS bookmark_tombstones (
    user_id TEXT NOT NULL,
    node_id TEXT NOT NULL,
    tree_version INTEGER NOT NULL DEFAULT 0,
    created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (user_id, node_id),
    FOREIGN KEY (user_id) REFERENCES users (id) ON DELETE CASCADE
);`

// dedupe_runs: one row per applied dedupe, holding a JSON backup of every
// removed node. The extension trash cannot capture server-side removals,
// so this record (downloadable from the account page) is the undo path.
const createDedupeRunsTable = `
CREATE TABLE IF NOT EXISTS dedupe_runs (
    id TEXT PRIMARY KEY,
    user_id TEXT NOT NULL,
    created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
    removed_count INTEGER NOT NULL DEFAULT 0,
    tree_version INTEGER NOT NULL DEFAULT 0,
    backup_json TEXT NOT NULL,
    FOREIGN KEY (user_id) REFERENCES users (id) ON DELETE CASCADE
);`

// shared_links: links queued by one device for another device of the
// same account ("Send to device"). Deleted when the target device acks
// (opened it or showed its notification) or after ~7 days, whichever
// comes first; expiry is enforced on fetch, no background job needed.
// sender_device_name is denormalized at send time so the receiver can
// show "Link from <device>" even if the sender is renamed or revoked
// afterwards — hence no foreign key on the sender, only on the target
// (revoking the target drops its undelivered links).
const createSharedLinksTable = `
CREATE TABLE IF NOT EXISTS shared_links (
    id TEXT PRIMARY KEY,
    user_id TEXT NOT NULL,
    sender_device_id TEXT NOT NULL,
    sender_device_name TEXT NOT NULL DEFAULT '',
    target_device_id TEXT NOT NULL,
    url TEXT NOT NULL,
    title TEXT NOT NULL DEFAULT '',
    created_at DATETIME NOT NULL,
    expires_at DATETIME NOT NULL,
    FOREIGN KEY (user_id) REFERENCES users (id) ON DELETE CASCADE,
    FOREIGN KEY (target_device_id) REFERENCES devices (id) ON DELETE CASCADE
);`
