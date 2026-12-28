package api

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strings"

	"mysync-server/internal/models"
)

// getBookmarks handles GET /bookmarks
func (r *Router) getBookmarks(w http.ResponseWriter, req *http.Request) {
	userID := getUserID(req.Context())
	tx, err := r.db.Begin()
	if err != nil {
		log.Printf("getBookmarks: begin: %v", err)
		writeError(w, "Database error", http.StatusInternalServerError)
		return
	}
	defer tx.Rollback()

	version, purgedVersion, err := r.loadBookmarkVersions(tx, userID)
	if err != nil {
		log.Printf("getBookmarks: version: %v", err)
		writeError(w, "Database error", http.StatusInternalServerError)
		return
	}
	nodes, err := r.loadBookmarkNodes(tx, userID)
	if err != nil {
		log.Printf("getBookmarks: nodes: %v", err)
		writeError(w, "Database error", http.StatusInternalServerError)
		return
	}
	tombstones, err := loadTombstoneIDs(tx, userID)
	if err != nil {
		log.Printf("getBookmarks: tombstones: %v", err)
		writeError(w, "Database error", http.StatusInternalServerError)
		return
	}
	if err := tx.Commit(); err != nil {
		writeError(w, "Database error", http.StatusInternalServerError)
		return
	}
	if nodes == nil {
		nodes = []models.BookmarkNode{}
	}
	writeJSON(w, models.BookmarksResponse{
		Version: version, Nodes: nodes, Tombstones: tombstones,
		PurgedVersion: purgedVersion,
	})
}

// putBookmarks handles PUT /bookmarks (full tree replace, optimistic version).
func (r *Router) putBookmarks(w http.ResponseWriter, req *http.Request) {
	userID := getUserID(req.Context())
	deviceID := getDeviceID(req.Context())
	var body models.BookmarksPutRequest
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
		writeError(w, "Invalid JSON payload", http.StatusBadRequest)
		return
	}
	if len(body.Nodes) > maxBookmarkNodes {
		writeTooLarge(w, "Too many bookmark nodes")
		return
	}
	// Destructive-write floor: an empty tree needs explicit confirmation.
	// v1.2.0 always sends at least the root folders, even with no
	// bookmarks, so rejecting a bare empty list cannot break it — it only
	// stops a glitched read from wiping the synced tree.
	if len(body.Nodes) == 0 && !body.AllowEmpty {
		writeError(w, "Empty bookmark tree rejected; send allow_empty:true to clear bookmarks", http.StatusBadRequest)
		return
	}

	tx, err := r.db.Begin()
	if err != nil {
		log.Printf("putBookmarks: begin: %v", err)
		writeError(w, "Database error", http.StatusInternalServerError)
		return
	}
	defer tx.Rollback()

	_, _ = tx.Exec(`INSERT OR IGNORE INTO bookmark_state (user_id, version) VALUES (?, 0)`, userID)
	serverVer, purgedVersion, err := r.loadBookmarkVersions(tx, userID)
	if err != nil {
		log.Printf("putBookmarks: load version: %v", err)
		writeError(w, "Database error", http.StatusInternalServerError)
		return
	}

	// Purge guard: a push whose base predates the last purge carries the
	// pre-purge tree (a device that was offline for the purge, or one
	// whose local copy was never detached). Merging it would resurrect
	// everything the user explicitly deleted. Refuse with a distinct
	// error so the client detaches its local tree and starts from the
	// empty baseline instead of merging. A base at/after the purge
	// version has seen the clean slate and pushes normally.
	if purgedVersion > 0 {
		base := int64(0)
		if body.BaseVersion != nil {
			base = *body.BaseVersion
		}
		if base < purgedVersion {
			nodes, _ := r.loadBookmarkNodes(tx, userID)
			if nodes == nil {
				nodes = []models.BookmarkNode{}
			}
			tombstones, _ := loadTombstoneIDs(tx, userID)
			writeJSONStatus(w, http.StatusConflict, models.BookmarksConflictResponse{
				Error:         "data_purged",
				ServerVersion: serverVer,
				BaseVersion:   base,
				Nodes:         nodes,
				Tombstones:    tombstones,
				PurgedVersion: purgedVersion,
				Hint:          "Account data was purged after your base version; detach the local tree and sync from the empty baseline",
			})
			return
		}
	}

	// Optimistic locking is mandatory once the server holds a tree: every
	// v1.2.0 bookmark PUT sends base_version (including 0 on first push),
	// so an omitted field against a non-empty server is a client that has
	// not seen the current tree and must not silently overwrite it. Answer
	// 409 with the server tree — the shape v1.2.0 already merges from —
	// rather than 400. Omission is only accepted at server version 0
	// (nothing to clobber).
	if serverVer > 0 && (body.BaseVersion == nil || *body.BaseVersion != serverVer) {
		base := int64(0)
		if body.BaseVersion != nil {
			base = *body.BaseVersion
		}
		nodes, _ := r.loadBookmarkNodes(tx, userID)
		tombstones, _ := loadTombstoneIDs(tx, userID)
		writeJSONStatus(w, http.StatusConflict, models.BookmarksConflictResponse{
			Error:         "version_conflict",
			ServerVersion: serverVer,
			BaseVersion:   base,
			Nodes:         nodes,
			Tombstones:    tombstones,
			PurgedVersion: purgedVersion,
			Hint:          "GET /bookmarks then merge and retry with base_version = server version",
		})
		return
	}
	if body.BaseVersion != nil && *body.BaseVersion != serverVer {
		nodes, _ := r.loadBookmarkNodes(tx, userID)
		tombstones, _ := loadTombstoneIDs(tx, userID)
		writeJSONStatus(w, http.StatusConflict, models.BookmarksConflictResponse{
			Error:         "version_conflict",
			ServerVersion: serverVer,
			BaseVersion:   *body.BaseVersion,
			Nodes:         nodes,
			Tombstones:    tombstones,
			PurgedVersion: purgedVersion,
			Hint:          "GET /bookmarks then merge and retry with base_version = server version",
		})
		return
	}

	// Tombstone enforcement: nodes a server dedupe removed (and their
	// descendants in this payload) are stripped from stale pushes
	// before storing, so a client that has not pulled since the dedupe
	// cannot resurrect the duplicates. Stripping happens before
	// validation so a kept node's tombstoned parent is a removal, not
	// a missing-parent error.
	tombstoneIDs, err := loadTombstoneIDs(tx, userID)
	if err != nil {
		log.Printf("putBookmarks: tombstones: %v", err)
		writeError(w, "Database error", http.StatusInternalServerError)
		return
	}
	tombstoneSet := make(map[string]bool, len(tombstoneIDs))
	for _, id := range tombstoneIDs {
		tombstoneSet[id] = true
	}
	keptNodes, tombstonedNodes := stripTombstoned(body.Nodes, tombstoneSet)

	// Reintroduction guard: exact duplicates arriving under new ids
	// while an identical copy already exists server-side are stripped
	// (and tombstoned below), so a fresh profile cannot resurrect
	// deduped bookmarks under fresh UUIDs after every cleanup.
	existingNodes, err := r.loadBookmarkNodes(tx, userID)
	if err != nil {
		log.Printf("putBookmarks: existing nodes: %v", err)
		writeError(w, "Database error", http.StatusInternalServerError)
		return
	}
	existingIDs := make(map[string]bool, len(existingNodes))
	for _, n := range existingNodes {
		existingIDs[n.ID] = true
	}
	var strippedDuplicates []string
	keptNodes, strippedDuplicates = stripReintroducedExactDuplicates(keptNodes, existingIDs)

	clean, skippedNodes, verr := validateBookmarkNodes(keptNodes)
	if verr != "" {
		writeError(w, verr, http.StatusBadRequest)
		return
	}
	// A payload whose every node was skipped (e.g. only bookmarklets) is
	// an empty tree in effect and needs the same allow_empty confirmation.
	if len(clean) == 0 && tombstonedNodes > 0 {
		// Everything pushed was tombstoned: a no-op, not a clear. The
		// stored tree stays exactly as it is and the version does not
		// move; the client learns the tombstones from its next GET.
		writeJSON(w, map[string]int64{
			"version":          serverVer,
			"changed":          0,
			"skipped_nodes":    int64(skippedNodes),
			"tombstoned_nodes": int64(tombstonedNodes),
		})
		return
	}
	if len(clean) == 0 && !body.AllowEmpty {
		writeError(w, "Empty bookmark tree rejected; send allow_empty:true to clear bookmarks", http.StatusBadRequest)
		return
	}

	changed, err := r.applyBookmarkNodes(tx, userID, clean)
	if err != nil {
		log.Printf("putBookmarks: apply nodes: %v", err)
		writeError(w, "Database error", http.StatusInternalServerError)
		return
	}

	// A PUT that stores exactly what was already there is not an edit, so it
	// must not move the version. Bumping on every upload made idle devices
	// (periodic re-uploads, a manual "Sync now", a re-push of an unchanged
	// tree) invalidate every other device's base_version, which then reported
	// a "conflict" for bookmarks nobody had touched.
	newVer := serverVer
	if changed {
		newVer = serverVer + 1
		if _, err := tx.Exec(`UPDATE bookmark_state SET version = ?, updated_at = CURRENT_TIMESTAMP WHERE user_id = ?`, newVer, userID); err != nil {
			log.Printf("putBookmarks: bump version: %v", err)
			writeError(w, "Database error", http.StatusInternalServerError)
			return
		}
	}
	for _, id := range strippedDuplicates {
		if _, err := tx.Exec(
			`INSERT OR IGNORE INTO bookmark_tombstones (user_id, node_id, tree_version, created_at)
			 VALUES (?, ?, ?, CURRENT_TIMESTAMP)`,
			userID, id, newVer,
		); err != nil {
			log.Printf("putBookmarks: tombstone duplicate: %v", err)
			writeError(w, "Database error", http.StatusInternalServerError)
			return
		}
	}
	if err := tx.Commit(); err != nil {
		writeError(w, "Database error", http.StatusInternalServerError)
		return
	}
	if changed {
		// Other devices pull on this instead of waiting for their poll.
		r.notifyUser(userID, fmt.Sprintf(
			`{"type":"bookmark_change","device_id":%q,"version":%d}`, deviceID, newVer))
	}
	// skipped_nodes is additive: nodes dropped for non-http(s) URLs
	// (bookmarklets, place: queries) so the client can surface the count
	// instead of the nodes silently vanishing from the synced tree.
	writeJSON(w, map[string]int64{
		"version":                  newVer,
		"changed":                  boolToInt(changed),
		"skipped_nodes":            int64(skippedNodes),
		"tombstoned_nodes":         int64(tombstonedNodes),
		"duplicate_nodes_stripped": int64(len(strippedDuplicates)),
	})
}

func (r *Router) loadBookmarkVersion(tx *sql.Tx, userID string) (int64, error) {
	v, _, err := r.loadBookmarkVersions(tx, userID)
	return v, err
}

// loadBookmarkVersions returns the tree version and the version at which
// the account was last purged (0 = never purged).
func (r *Router) loadBookmarkVersions(tx *sql.Tx, userID string) (int64, int64, error) {
	var v, purged int64
	err := tx.QueryRow(
		`SELECT version, purged_version FROM bookmark_state WHERE user_id = ?`,
		userID).Scan(&v, &purged)
	if err == sql.ErrNoRows {
		return 0, 0, nil
	}
	return v, purged, err
}

func (r *Router) loadBookmarkNodes(tx *sql.Tx, userID string) ([]models.BookmarkNode, error) {
	rows, err := tx.Query(`
		SELECT id, parent_id, title, url, position FROM bookmark_nodes
		WHERE user_id = ? ORDER BY position ASC, title ASC
	`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []models.BookmarkNode
	for rows.Next() {
		var id, title string
		var parentID, url sql.NullString
		var pos int
		if err := rows.Scan(&id, &parentID, &title, &url, &pos); err != nil {
			return nil, err
		}
		n := models.BookmarkNode{ID: id, Title: title, Position: pos}
		if parentID.Valid && parentID.String != "" {
			p := parentID.String
			n.ParentID = &p
		}
		if url.Valid && url.String != "" {
			s := url.String
			n.URL = &s
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// normalizedNode is a validated bookmark_nodes row ready to persist.
type normalizedNode struct {
	ID       string
	ParentID sql.NullString
	Title    string
	URL      sql.NullString
	Position int
}

// validateBookmarkNodes rejects payloads that would corrupt the tree: blank
// or duplicate ids, parents that aren't in the same payload, and parent
// cycles. Without this the server happily stores orphans and loops, which
// clients then have to defend against while walking the tree.
//
// Nodes whose URL is not http(s) — javascript: bookmarklets, Firefox
// place: queries, about:/data: pages — are skipped and counted, not stored
// and not a whole-PUT failure: one bookmarklet must not break bookmark sync
// for the whole tree. Children of a skipped node are reparented to its
// nearest kept ancestor so skipping cannot orphan them. Titles are
// truncated to the field cap rather than rejecting the tree.
func validateBookmarkNodes(nodes []models.BookmarkNode) (clean []normalizedNode, skipped int, errMsg string) {
	type rawNode struct {
		id, parent, title string
		url               sql.NullString
		position          int
		skip              bool
	}
	byID := make(map[string]*rawNode, len(nodes))
	order := make([]*rawNode, 0, len(nodes))

	for _, n := range nodes {
		id := strings.TrimSpace(n.ID)
		if id == "" {
			return nil, 0, "Bookmark node is missing an id"
		}
		if len(id) > maxBookmarkIDLength {
			return nil, 0, "Bookmark node id too long"
		}
		if _, dup := byID[id]; dup {
			return nil, 0, "Duplicate bookmark node id: " + id
		}
		parent := ""
		if n.ParentID != nil {
			parent = strings.TrimSpace(*n.ParentID)
		}
		if len(parent) > maxBookmarkIDLength {
			return nil, 0, "Bookmark node parent id too long"
		}
		if parent == id {
			return nil, 0, "Bookmark node is its own parent: " + id
		}
		rn := &rawNode{
			id:       id,
			parent:   parent,
			title:    truncateRunes(n.Title, maxTitleRunes),
			position: n.Position,
		}
		if n.URL != nil {
			if trim := strings.TrimSpace(*n.URL); trim != "" {
				if isSyncableURL(trim) {
					rn.url = sql.NullString{String: trim, Valid: true}
				} else {
					rn.skip = true
					skipped++
				}
			}
		}
		byID[id] = rn
		order = append(order, rn)
	}

	// resolveParent walks up through skipped ancestors to the nearest kept
	// ancestor ("" = root), reporting missing parents and cycles.
	resolveParent := func(rn *rawNode) (string, string) {
		seen := map[string]bool{rn.id: true}
		cur := rn.parent
		for cur != "" {
			parentNode, ok := byID[cur]
			if !ok {
				return "", "Bookmark node references a missing parent: " + cur
			}
			if seen[cur] {
				return "", "Bookmark tree contains a parent cycle at: " + cur
			}
			seen[cur] = true
			if !parentNode.skip {
				return cur, ""
			}
			cur = parentNode.parent
		}
		return "", ""
	}

	out := make([]normalizedNode, 0, len(order))
	resolvedParent := make(map[string]string, len(order))
	for _, rn := range order {
		if rn.skip {
			continue
		}
		parent, verr := resolveParent(rn)
		if verr != "" {
			return nil, 0, verr
		}
		resolvedParent[rn.id] = parent
		var p sql.NullString
		if parent != "" {
			p = sql.NullString{String: parent, Valid: true}
		}
		out = append(out, normalizedNode{ID: rn.id, ParentID: p, Title: rn.title, URL: rn.url, Position: rn.position})
	}

	// Depth + cycle check in linear time (memoised): walking upward
	// from every node is O(n^2) on a deep chain and, inside the PUT
	// transaction on the single DB connection, freezes every user.
	// Real bookmark trees are shallow; cap depth well above any real
	// tree so dedupe recursion/ancestor walks stay bounded too.
	const maxBookmarkDepth = 100
	depth := make(map[string]int, len(resolvedParent))
	for id := range resolvedParent {
		if _, done := depth[id]; done {
			continue
		}
		var path []string
		seen := map[string]bool{}
		cur := id
		for cur != "" {
			if d, done := depth[cur]; done {
				for i, p := range path {
					depth[p] = d + len(path) - i
				}
				path = nil
				break
			}
			if seen[cur] {
				return nil, 0, "Bookmark tree contains a parent cycle at: " + cur
			}
			seen[cur] = true
			path = append(path, cur)
			if len(path) > maxBookmarkDepth {
				return nil, 0, "Bookmark tree is nested too deeply"
			}
			cur = resolvedParent[cur]
		}
		for i, p := range path {
			depth[p] = len(path) - i
		}
		if depth[id] > maxBookmarkDepth {
			return nil, 0, "Bookmark tree is nested too deeply"
		}
	}

	return out, skipped, ""
}

// applyBookmarkNodes reconciles the stored tree with the submitted one. The
// previous implementation deleted every row and re-inserted the whole payload,
// so renaming one bookmark rewrote thousands of rows; here we only touch what
// actually differs. The wire format is unchanged — this is purely how the
// full-tree PUT lands in the database.
func (r *Router) applyBookmarkNodes(tx *sql.Tx, userID string, nodes []normalizedNode) (bool, error) {
	changed := false
	existing := make(map[string]normalizedNode)
	rows, err := tx.Query(`SELECT id, parent_id, title, url, position FROM bookmark_nodes WHERE user_id = ?`, userID)
	if err != nil {
		return false, err
	}
	for rows.Next() {
		var cur normalizedNode
		if err := rows.Scan(&cur.ID, &cur.ParentID, &cur.Title, &cur.URL, &cur.Position); err != nil {
			rows.Close()
			return false, err
		}
		existing[cur.ID] = cur
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return false, err
	}

	incoming := make(map[string]bool, len(nodes))
	for _, n := range nodes {
		incoming[n.ID] = true
		prev, ok := existing[n.ID]
		if ok && prev.ParentID == n.ParentID && prev.Title == n.Title && prev.URL == n.URL && prev.Position == n.Position {
			continue
		}
		if ok {
			_, err = tx.Exec(`
				UPDATE bookmark_nodes SET parent_id = ?, title = ?, url = ?, position = ?
				WHERE user_id = ? AND id = ?`,
				n.ParentID, n.Title, n.URL, n.Position, userID, n.ID,
			)
		} else {
			_, err = tx.Exec(`
				INSERT INTO bookmark_nodes (id, user_id, parent_id, title, url, position)
				VALUES (?, ?, ?, ?, ?, ?)`,
				n.ID, userID, n.ParentID, n.Title, n.URL, n.Position,
			)
		}
		if err != nil {
			return false, err
		}
		changed = true
	}

	for id := range existing {
		if incoming[id] {
			continue
		}
		if _, err := tx.Exec(`DELETE FROM bookmark_nodes WHERE user_id = ? AND id = ?`, userID, id); err != nil {
			return false, err
		}
		changed = true
	}

	return changed, nil
}

func boolToInt(b bool) int64 {
	if b {
		return 1
	}
	return 0
}
