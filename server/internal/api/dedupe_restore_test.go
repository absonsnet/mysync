package api

import (
	"path/filepath"
	"testing"

	"mysync-server/internal/models"
	"mysync-server/internal/storage"
)

func TestRestoreRemovedNodes(t *testing.T) {
	db, err := storage.NewDB(filepath.Join(t.TempDir(), "mysync.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := storage.Migrate(db); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO users (id, email) VALUES ('u1', 'a@example.com')`); err != nil {
		t.Fatal(err)
	}
	// Survivor tree: root + one bookmark. Removed backup: folder + child
	// + a bookmark whose parent is gone entirely.
	if _, err := db.Exec(`INSERT INTO bookmark_nodes (id, user_id, parent_id, title, url, position) VALUES
		('mysync-root-other', 'u1', NULL, 'Other', NULL, 1),
		('keep', 'u1', 'mysync-root-other', 'Keep', 'https://keep.example/', 0)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO bookmark_tombstones (user_id, node_id, tree_version) VALUES
		('u1', 'f1', 2), ('u1', 'b1', 2), ('u1', 'orphan', 2)`); err != nil {
		t.Fatal(err)
	}
	r := &Router{db: db, realtime: newRealtimeHub()}
	removed := []models.BookmarkNode{
		folder("f1", "mysync-root-other", "News", 0),
		bookmark("b1", "f1", "Example", "https://example.com/", 0),
		bookmark("orphan", "gone-folder", "Orphan", "https://orphan.example/", 0),
		bookmark("keep", "mysync-root-other", "Keep", "https://keep.example/", 0), // already present
	}
	restored, err := r.restoreRemovedNodes("u1", removed)
	if err != nil {
		t.Fatal(err)
	}
	if restored != 3 {
		t.Fatalf("restored %d, want 3", restored)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	nodes, err := r.loadBookmarkNodes(tx, "u1")
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]models.BookmarkNode{}
	for _, n := range nodes {
		byID[n.ID] = n
	}
	for _, id := range []string{"keep", "f1", "b1", "orphan"} {
		if _, ok := byID[id]; !ok {
			t.Errorf("%s missing after restore", id)
		}
	}
	if got := nodeParent(byID["orphan"]); got != "mysync-root-other" {
		t.Errorf("orphan parent %q, want mysync-root-other", got)
	}
	tombs, err := loadTombstoneIDs(tx, "u1")
	if err != nil {
		t.Fatal(err)
	}
	if len(tombs) != 0 {
		t.Errorf("tombstones %v, want cleared for restored ids", tombs)
	}
	tx.Rollback()
	// Idempotent: restoring again changes nothing.
	again, err := r.restoreRemovedNodes("u1", removed)
	if err != nil {
		t.Fatal(err)
	}
	if again != 0 {
		t.Fatalf("second restore %d, want 0", again)
	}
}
