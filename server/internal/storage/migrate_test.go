package storage

import (
	"path/filepath"
	"testing"
)

// An existing database from before the additive columns existed (devices
// without revoked_at, tab_history without update_triggers) must migrate in
// place: columns added, rows preserved, and a second Migrate is a no-op.
func TestMigrateOldSchemaAddsColumnsAndPreservesRows(t *testing.T) {
	db, err := NewDB(filepath.Join(t.TempDir(), "old.db"))
	if err != nil {
		t.Fatalf("NewDB: %v", err)
	}
	defer db.Close()

	oldSchema := []string{
		`CREATE TABLE users (
			id TEXT PRIMARY KEY,
			email TEXT UNIQUE,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			quota_limit_mb INTEGER DEFAULT 100,
			quota_used_bytes INTEGER DEFAULT 0
		)`,
		`CREATE TABLE devices (
			id TEXT PRIMARY KEY,
			user_id TEXT NOT NULL,
			browser TEXT NOT NULL,
			device_name TEXT NOT NULL,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			last_seen_at DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE TABLE tab_history (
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
			size_bytes INTEGER NOT NULL DEFAULT 0
		)`,
		`INSERT INTO users (id, email) VALUES ('u1', 'old@example.com')`,
		`INSERT INTO devices (id, user_id, browser, device_name)
			VALUES ('d1', 'u1', 'chrome', 'Old Laptop')`,
		`INSERT INTO tab_history
			(id, user_id, device_id, event_type, url, title, window_id, tab_correlation_id, occurred_at, size_bytes)
			VALUES ('h1', 'u1', 'd1', 'create', 'https://old.example/', 'Old', 1, 'c1', '2025-01-01 00:00:00', 42)`,
	}
	for _, stmt := range oldSchema {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("seed old schema: %v\n%s", err, stmt)
		}
	}

	if err := Migrate(db); err != nil {
		t.Fatalf("Migrate on old schema: %v", err)
	}

	hasColumn := func(table, column string) bool {
		rows, err := db.Query(`SELECT name FROM pragma_table_info(?)`, table)
		if err != nil {
			t.Fatalf("pragma_table_info(%s): %v", table, err)
		}
		defer rows.Close()
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				t.Fatal(err)
			}
			if name == column {
				return true
			}
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return false
	}
	if !hasColumn("devices", "revoked_at") {
		t.Error("devices.revoked_at not added by Migrate")
	}
	if !hasColumn("tab_history", "update_triggers") {
		t.Error("tab_history.update_triggers not added by Migrate")
	}

	// Pre-existing rows survive, with the new columns NULL.
	var deviceName string
	var revokedAt *string
	if err := db.QueryRow(
		`SELECT device_name, revoked_at FROM devices WHERE id = 'd1'`,
	).Scan(&deviceName, &revokedAt); err != nil {
		t.Fatalf("read migrated device: %v", err)
	}
	if deviceName != "Old Laptop" || revokedAt != nil {
		t.Errorf("device row after migrate: name=%q revoked_at=%v", deviceName, revokedAt)
	}
	var url string
	var triggers *string
	if err := db.QueryRow(
		`SELECT url, update_triggers FROM tab_history WHERE id = 'h1'`,
	).Scan(&url, &triggers); err != nil {
		t.Fatalf("read migrated history: %v", err)
	}
	if url != "https://old.example/" || triggers != nil {
		t.Errorf("history row after migrate: url=%q update_triggers=%v", url, triggers)
	}
	var email string
	if err := db.QueryRow(`SELECT email FROM users WHERE id = 'u1'`).Scan(&email); err != nil || email != "old@example.com" {
		t.Errorf("user row after migrate: email=%q err=%v", email, err)
	}

	// Tables that did not exist in the old schema are created too.
	for _, table := range []string{
		"user_versions", "device_versions", "tabs_current", "auth_tokens",
		"bookmark_state", "bookmark_nodes", "server_meta",
	} {
		var n int
		if err := db.QueryRow(
			`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, table,
		).Scan(&n); err != nil || n != 1 {
			t.Errorf("table %s after migrate: count=%d err=%v", table, n, err)
		}
	}

	// Idempotent: running Migrate again succeeds and changes nothing.
	if err := Migrate(db); err != nil {
		t.Fatalf("second Migrate: %v", err)
	}
	var devices int
	if err := db.QueryRow(`SELECT COUNT(*) FROM devices`).Scan(&devices); err != nil || devices != 1 {
		t.Errorf("devices after second Migrate: count=%d err=%v", devices, err)
	}
}
