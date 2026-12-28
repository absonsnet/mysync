package tests_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"mysync-server/internal/models"
)

// A device that was offline for a purge still holds the pre-purge tree.
// Its next push (base predating the purge) must be refused as
// data_purged, not merged back to life; a push based at/after the purge
// version is the fresh-restart path and must succeed. GET must carry
// purged_version so pull-only devices learn the purge too.
func TestPurgeGuardBlocksPrePurgePush(t *testing.T) {
	server := devServer(t)
	defer server.Close()
	defer server.DB.Close()
	_, tokenA := activateDevMode(t, server, "purgeguard@example.com")
	_, tokenB := activateDevMode(t, server, "purgeguard@example.com")

	bmVer, _ := putBookmarks(t, server, tokenA, 0, "Before purge")

	status, body := authedRequest(t, "POST", server.URL+"/account/purge-synced-data", tokenA, nil)
	if status != http.StatusOK {
		t.Fatalf("purge: %d %s", status, body)
	}
	var purgeOut map[string]interface{}
	if err := json.Unmarshal(body, &purgeOut); err != nil {
		t.Fatalf("decode purge: %v", err)
	}
	bookmarkVersion := int64(purgeOut["bookmark_version"].(float64))
	if bookmarkVersion <= bmVer {
		t.Fatalf("purge bookmark_version %d must exceed pre-purge %d", bookmarkVersion, bmVer)
	}

	// GET carries purged_version and an empty tree.
	status, body = authedRequest(t, "GET", server.URL+"/bookmarks", tokenB, nil)
	if status != http.StatusOK {
		t.Fatalf("get bookmarks: %d %s", status, body)
	}
	var bm models.BookmarksResponse
	if err := json.Unmarshal(body, &bm); err != nil {
		t.Fatalf("decode bookmarks: %v", err)
	}
	if bm.PurgedVersion != bookmarkVersion {
		t.Fatalf("purged_version = %d, want %d", bm.PurgedVersion, bookmarkVersion)
	}
	if len(bm.Nodes) != 0 {
		t.Fatalf("nodes after purge = %d, want 0", len(bm.Nodes))
	}

	// Offline device B pushes its pre-purge tree at the old base: refused.
	url := "https://bookmark.example/"
	payload := models.BookmarksPutRequest{
		BaseVersion: &bmVer,
		Nodes: []models.BookmarkNode{
			{ID: "root", Title: "Toolbar", Position: 0},
			{ID: "n1", ParentID: strPtr("root"), Title: "Before purge", URL: &url, Position: 0},
		},
	}
	buf, _ := json.Marshal(payload)
	status, body = authedRequest(t, "PUT", server.URL+"/bookmarks", tokenB, buf)
	if status != http.StatusConflict {
		t.Fatalf("pre-purge push: %d %s, want 409", status, body)
	}
	var conflict models.BookmarksConflictResponse
	if err := json.Unmarshal(body, &conflict); err != nil {
		t.Fatalf("decode conflict: %v", err)
	}
	if conflict.Error != "data_purged" {
		t.Fatalf("conflict error = %q, want data_purged", conflict.Error)
	}
	if conflict.PurgedVersion != bookmarkVersion {
		t.Fatalf("conflict purged_version = %d, want %d", conflict.PurgedVersion, bookmarkVersion)
	}

	// The tree is still empty: nothing was resurrected.
	status, body = authedRequest(t, "GET", server.URL+"/bookmarks", tokenA, nil)
	if status != http.StatusOK {
		t.Fatalf("get bookmarks after refused push: %d %s", status, body)
	}
	if err := json.Unmarshal(body, &bm); err != nil {
		t.Fatalf("decode bookmarks: %v", err)
	}
	if len(bm.Nodes) != 0 {
		t.Fatalf("nodes after refused push = %d, want 0", len(bm.Nodes))
	}

	// Fresh restart: push based at the purge version succeeds.
	newVer, _ := putBookmarks(t, server, tokenB, bookmarkVersion, "Fresh import")
	if newVer <= bookmarkVersion {
		t.Fatalf("fresh push version %d must exceed purge version %d", newVer, bookmarkVersion)
	}
}
