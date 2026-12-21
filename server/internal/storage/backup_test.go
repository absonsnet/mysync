package storage

import (
	"database/sql"
	"path/filepath"
	"testing"

	_ "modernc.org/sqlite"
)

func TestBackupProducesValidDatabase(t *testing.T) {
	dir := t.TempDir()
	db, err := NewDB(filepath.Join(dir, "mysync.db"))
	if err != nil {
		t.Fatalf("NewDB: %v", err)
	}
	defer db.Close()
	if err := Migrate(db); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	if _, err := db.Exec(
		`INSERT INTO users (id, email) VALUES ('u1', 'a@example.com')`); err != nil {
		t.Fatalf("insert user: %v", err)
	}

	dest := filepath.Join(dir, "backups", "snap.db")
	if err := Backup(db, dest); err != nil {
		t.Fatalf("Backup: %v", err)
	}
	// Refuses to overwrite.
	if err := Backup(db, dest); err == nil {
		t.Fatal("second Backup to same path should fail")
	}

	raw, err := sql.Open("sqlite", dest)
	if err != nil {
		t.Fatalf("open backup: %v", err)
	}
	defer raw.Close()
	var tables int
	if err := raw.QueryRow(
		`SELECT COUNT(*) FROM sqlite_master WHERE type='table'`).Scan(&tables); err != nil {
		t.Fatalf("count tables: %v", err)
	}
	if tables < 8 {
		t.Fatalf("backup has %d tables, want >= 8", tables)
	}
	var email string
	if err := raw.QueryRow(`SELECT email FROM users WHERE id='u1'`).Scan(&email); err != nil {
		t.Fatalf("read user from backup: %v", err)
	}
	if email != "a@example.com" {
		t.Fatalf("backup user email = %q", email)
	}
}
