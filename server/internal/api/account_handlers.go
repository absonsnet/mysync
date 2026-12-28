package api

import (
	"fmt"
	"log"
	"net/http"
)

// purgeSyncedData removes all sync payloads for the authenticated user:
// tab history, live tabs, and bookmarks (not the user row or devices).
//
// Version counters move FORWARD, never back to 0. Clients pull
// incrementally with a `since` cursor and keep a bookmark base_version;
// resetting to 0 made purged state invisible to any client whose cursor
// was already past 0 (it never learned its cached tabs/bookmarks were
// gone) and let a stale bookmark base_version match the empty tree.
// Bumping the user version and stamping every device with it makes the
// next incremental pull return every device with an empty tab set, which
// existing clients merge as "cleared". The bookmark version likewise
// increments past any base a client may hold. The global server epoch is
// deliberately untouched: it identifies the whole database, so changing
// it for one user's purge would reset every other user's cursor too.
func (r *Router) purgeSyncedData(w http.ResponseWriter, req *http.Request) {
	userID := getUserID(req.Context())
	deviceID := getDeviceID(req.Context())

	tx, err := r.db.Begin()
	if err != nil {
		log.Printf("purgeSyncedData: begin: %v", err)
		writeError(w, "Database error", http.StatusInternalServerError)
		return
	}
	defer tx.Rollback()

	for _, q := range []struct{ name, sql string }{
		{"tab_history", `DELETE FROM tab_history WHERE user_id = ?`},
		{"tabs_current", `DELETE FROM tabs_current WHERE user_id = ?`},
		{"bookmark_nodes", `DELETE FROM bookmark_nodes WHERE user_id = ?`},
		// Tombstones and dedupe backups are bookmark data too (ids,
		// titles, URLs); a purge that kept them would not be a purge.
		{"bookmark_tombstones", `DELETE FROM bookmark_tombstones WHERE user_id = ?`},
		{"dedupe_runs", `DELETE FROM dedupe_runs WHERE user_id = ?`},
		// Queued shared links carry URLs/titles too; a purge that kept
		// them would deliver them after the purge.
		{"shared_links", `DELETE FROM shared_links WHERE user_id = ?`},
	} {
		if _, err := tx.Exec(q.sql, userID); err != nil {
			log.Printf("purgeSyncedData: %s: %v", q.name, err)
			writeError(w, "Database error", http.StatusInternalServerError)
			return
		}
	}

	// Bookmark version: keep the row, move it past any client's base.
	if _, err := tx.Exec(`INSERT OR IGNORE INTO bookmark_state (user_id, version) VALUES (?, 0)`, userID); err != nil {
		log.Printf("purgeSyncedData: bookmark_state seed: %v", err)
		writeError(w, "Database error", http.StatusInternalServerError)
		return
	}
	// Stamp purged_version with the new version: any client whose base
	// predates it still holds the pre-purge tree, and its next push must
	// be refused (409 data_purged) instead of merged back to life. This
	// is what makes the clean slate stick for devices that were offline
	// and never saw the realtime data_purged event.
	var bookmarkVersion int64
	if err := tx.QueryRow(
		`UPDATE bookmark_state
		 SET version = version + 1, purged_version = version + 1,
		     updated_at = CURRENT_TIMESTAMP
		 WHERE user_id = ?
		 RETURNING version`,
		userID).Scan(&bookmarkVersion); err != nil {
		log.Printf("purgeSyncedData: bookmark_state bump: %v", err)
		writeError(w, "Database error", http.StatusInternalServerError)
		return
	}

	// Tab version: one monotonic bump, stamped on every device of the user
	// (including devices with no device_versions row yet) so incremental
	// pulls surface the empty state to all of them.
	newVersion, err := r.getNextVersion(tx, userID)
	if err != nil {
		log.Printf("purgeSyncedData: next version: %v", err)
		writeError(w, "Database error", http.StatusInternalServerError)
		return
	}
	if _, err := tx.Exec(`
		INSERT INTO device_versions (device_id, user_id, version, updated_at)
		SELECT id, user_id, ?, CURRENT_TIMESTAMP FROM devices WHERE user_id = ?
		ON CONFLICT(device_id) DO UPDATE SET version = excluded.version, updated_at = CURRENT_TIMESTAMP
	`, newVersion, userID); err != nil {
		log.Printf("purgeSyncedData: device_versions: %v", err)
		writeError(w, "Database error", http.StatusInternalServerError)
		return
	}

	if _, err := tx.Exec(`UPDATE users SET quota_used_bytes = 0 WHERE id = ?`, userID); err != nil {
		log.Printf("purgeSyncedData: users quota: %v", err)
		writeError(w, "Database error", http.StatusInternalServerError)
		return
	}

	if err := tx.Commit(); err != nil {
		log.Printf("purgeSyncedData: commit: %v", err)
		writeError(w, "Database error", http.StatusInternalServerError)
		return
	}

	r.notifyUser(userID, fmt.Sprintf(
		`{"type":"data_purged","device_id":%q,"version":%d,"bookmark_version":%d}`,
		deviceID, newVersion, bookmarkVersion))

	writeJSON(w, map[string]interface{}{
		"message":          "Synced server data deleted",
		"server_version":   newVersion,
		"bookmark_version": bookmarkVersion,
	})
}
