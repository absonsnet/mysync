package api

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html"
	"log"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/mux"

	"mysync-server/internal/models"
)

// Server-side bookmark dedupe, driven from the account page.
//
// Tier A (auto-removable, after explicit confirm): exact duplicates —
// same parent, same normalised URL, same title for bookmarks; identical-
// title folders under the same parent whose whole subtree content hashes
// match, merged recursively (the duplicate folder and everything in it
// goes). Tier B (report only): the same normalised URL surviving in
// different folders or under different titles — plausibly intentional,
// so a human decides in the browser, never here.
//
// Safety rails: root nodes (no parent) are never removed or merged; the
// survivor of a group is the lowest-position copy; a plan that would
// remove more than half the tree (the signature of repeated past
// duplication, e.g. union merges) requires extra explicit confirmation
// in the UI and is rejected server-side without it; every removal is
// tombstoned so stale clients cannot resurrect it, and backed up as JSON
// in dedupe_runs because the extension trash never sees server removals.

// dedupeGroup is one Tier A duplicate set: one survivor, the rest removed.
type dedupeGroup struct {
	Kind        string // "bookmark" or "folder"
	Title       string
	URL         string // bookmarks only
	ParentTitle string
	SurvivorID  string
	Removed     []models.BookmarkNode // direct duplicates (folder descendants not listed)
}

// tierBGroup is one normalised URL with several surviving copies.
type tierBGroup struct {
	URL   string
	Nodes []tierBNode
}

type tierBNode struct {
	Title       string
	ParentTitle string
}

type dedupePlan struct {
	TotalNodes   int
	RemovedIDs   map[string]bool
	RemovedNodes []models.BookmarkNode // every removed node, incl. folder descendants
	Groups       []dedupeGroup
	TierB        []tierBGroup
	// NeedsExtraConfirm is true when the plan would remove >50% of the
	// tree. That is exactly what years of repeated duplication look
	// like, so it is allowed — but only after the user explicitly
	// confirms the before/after counts, never on a plain submit.
	NeedsExtraConfirm bool
}

func nodeParent(n models.BookmarkNode) string {
	if n.ParentID == nil {
		return ""
	}
	return *n.ParentID
}

func nodeURL(n models.BookmarkNode) string {
	if n.URL == nil {
		return ""
	}
	return *n.URL
}

// normalizeBookmarkURL canonicalises a URL for duplicate comparison:
// scheme and host lower-cased, default port dropped, a lone root "/"
// path treated as empty. Path case, query, and fragment are significant
// and kept. Unparseable URLs compare as their trimmed lower-case selves.
func normalizeBookmarkURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	u, err := url.Parse(trimmed)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return strings.ToLower(trimmed)
	}
	u.Scheme = strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	port := u.Port()
	if (u.Scheme == "http" && port == "80") || (u.Scheme == "https" && port == "443") {
		port = ""
	}
	if port != "" {
		u.Host = net.JoinHostPort(host, port)
	} else if strings.Contains(host, ":") {
		u.Host = "[" + host + "]" // bare IPv6 literal
	} else {
		u.Host = host
	}
	if u.Path == "/" {
		u.Path = ""
		u.RawPath = ""
	}
	return u.String()
}

// planDedupe classifies a bookmark tree into Tier A removals and Tier B
// reports. Pure function of the node list; the caller loads/stores.
func planDedupe(nodes []models.BookmarkNode) *dedupePlan {
	plan := &dedupePlan{TotalNodes: len(nodes), RemovedIDs: map[string]bool{}}
	byID := make(map[string]models.BookmarkNode, len(nodes))
	for _, n := range nodes {
		byID[n.ID] = n
	}
	parentTitle := func(n models.BookmarkNode) string {
		if p, ok := byID[nodeParent(n)]; ok {
			if p.Title != "" {
				return p.Title
			}
			return "(untitled folder)"
		}
		return "(top level)"
	}

	// Passes repeat to a fixpoint: removing duplicate bookmarks inside
	// two folders can make the folders identical, and merging folders
	// can expose bookmark duplicates, so one pass is not enough.
	for {
		removedThisPass := 0
		remaining := make([]models.BookmarkNode, 0, len(nodes))
		children := map[string][]models.BookmarkNode{}
		for _, n := range nodes {
			if plan.RemovedIDs[n.ID] {
				continue
			}
			remaining = append(remaining, n)
			children[nodeParent(n)] = append(children[nodeParent(n)], n)
		}
		for parent := range children {
			kids := children[parent]
			sort.SliceStable(kids, func(i, j int) bool { return kids[i].Position < kids[j].Position })
			children[parent] = kids
		}

		// Subtree content hash per folder, over remaining children in
		// position order. Cycle-guarded: stored trees are validated on
		// PUT, but a hash walk must never hang on corrupt rows.
		hashMemo := map[string]string{}
		var subtreeHash func(n models.BookmarkNode, visiting map[string]bool) string
		subtreeHash = func(n models.BookmarkNode, visiting map[string]bool) string {
			if h, ok := hashMemo[n.ID]; ok {
				return h
			}
			if visiting[n.ID] {
				return "cycle:" + n.ID
			}
			visiting[n.ID] = true
			h := sha256.New()
			for _, kid := range children[n.ID] {
				if u := nodeURL(kid); u != "" {
					fmt.Fprintf(h, "b\x00%s\x00%s\x00", kid.Title, normalizeBookmarkURL(u))
				} else {
					fmt.Fprintf(h, "f\x00%s\x00%s\x00", kid.Title, subtreeHash(kid, visiting))
				}
			}
			delete(visiting, n.ID)
			sum := hex.EncodeToString(h.Sum(nil))
			hashMemo[n.ID] = sum
			return sum
		}

		markSubtreeRemoved := func(root models.BookmarkNode) int {
			count := 0
			stack := []models.BookmarkNode{root}
			for len(stack) > 0 {
				cur := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				if plan.RemovedIDs[cur.ID] {
					continue
				}
				plan.RemovedIDs[cur.ID] = true
				plan.RemovedNodes = append(plan.RemovedNodes, cur)
				count++
				stack = append(stack, children[cur.ID]...)
			}
			return count
		}

		// Folders first: merging an identical folder wholesale makes the
		// bookmark groups inside the losing copy moot.
		folderGroups := map[string][]models.BookmarkNode{}
		var folderKeys []string
		for _, n := range remaining {
			if nodeURL(n) != "" || nodeParent(n) == "" {
				continue // bookmarks, and roots (never touched)
			}
			key := nodeParent(n) + "\x00" + n.Title + "\x00" + subtreeHash(n, map[string]bool{})
			if _, seen := folderGroups[key]; !seen {
				folderKeys = append(folderKeys, key)
			}
			folderGroups[key] = append(folderGroups[key], n)
		}
		sort.Strings(folderKeys)
		for _, key := range folderKeys {
			group := folderGroups[key]
			if len(group) < 2 {
				continue
			}
			sort.SliceStable(group, func(i, j int) bool { return group[i].Position < group[j].Position })
			survivor := group[0]
			if plan.RemovedIDs[survivor.ID] {
				continue
			}
			var removed []models.BookmarkNode
			for _, dup := range group[1:] {
				if plan.RemovedIDs[dup.ID] {
					continue
				}
				removed = append(removed, dup)
				removedThisPass += markSubtreeRemoved(dup)
			}
			if len(removed) > 0 {
				plan.Groups = append(plan.Groups, dedupeGroup{
					Kind: "folder", Title: survivor.Title,
					ParentTitle: parentTitle(survivor),
					SurvivorID:  survivor.ID, Removed: removed,
				})
			}
		}

		// Bookmarks: same parent + normalised URL + title.
		bookmarkGroups := map[string][]models.BookmarkNode{}
		var bookmarkKeys []string
		for _, n := range remaining {
			u := nodeURL(n)
			if u == "" || nodeParent(n) == "" || plan.RemovedIDs[n.ID] {
				continue
			}
			key := nodeParent(n) + "\x00" + normalizeBookmarkURL(u) + "\x00" + n.Title
			if _, seen := bookmarkGroups[key]; !seen {
				bookmarkKeys = append(bookmarkKeys, key)
			}
			bookmarkGroups[key] = append(bookmarkGroups[key], n)
		}
		sort.Strings(bookmarkKeys)
		for _, key := range bookmarkKeys {
			group := bookmarkGroups[key]
			if len(group) < 2 {
				continue
			}
			sort.SliceStable(group, func(i, j int) bool { return group[i].Position < group[j].Position })
			survivor := group[0]
			var removed []models.BookmarkNode
			for _, dup := range group[1:] {
				if plan.RemovedIDs[dup.ID] {
					continue
				}
				removed = append(removed, dup)
				removedThisPass += markSubtreeRemoved(dup)
			}
			if len(removed) > 0 {
				plan.Groups = append(plan.Groups, dedupeGroup{
					Kind: "bookmark", Title: survivor.Title, URL: nodeURL(survivor),
					ParentTitle: parentTitle(survivor),
					SurvivorID:  survivor.ID, Removed: removed,
				})
			}
		}

		if removedThisPass == 0 {
			break
		}
	}

	// Tier B over what survives Tier A: same normalised URL, so the
	// copies necessarily differ by folder or title.
	byURL := map[string][]models.BookmarkNode{}
	var urls []string
	for _, n := range nodes {
		u := nodeURL(n)
		if u == "" || plan.RemovedIDs[n.ID] {
			continue
		}
		key := normalizeBookmarkURL(u)
		if _, seen := byURL[key]; !seen {
			urls = append(urls, key)
		}
		byURL[key] = append(byURL[key], n)
	}
	sort.Strings(urls)
	for _, u := range urls {
		group := byURL[u]
		if len(group) < 2 {
			continue
		}
		tb := tierBGroup{URL: u}
		for _, n := range group {
			tb.Nodes = append(tb.Nodes, tierBNode{Title: n.Title, ParentTitle: parentTitle(n)})
		}
		plan.TierB = append(plan.TierB, tb)
	}

	plan.NeedsExtraConfirm = plan.TotalNodes > 0 && len(plan.RemovedNodes)*2 > plan.TotalNodes
	return plan
}

// rowQuerier is satisfied by *sql.Tx and the router's DB wrapper.
type rowQuerier interface {
	Query(query string, args ...any) (*sql.Rows, error)
}

// loadTombstoneIDs returns every tombstoned node id for a user, oldest
// first. querier is *sql.Tx or *sql.DB-shaped (the router's DB).
func loadTombstoneIDs(query rowQuerier, userID string) ([]string, error) {
	rows, err := query.Query(
		`SELECT node_id FROM bookmark_tombstones WHERE user_id = ?
		 ORDER BY created_at ASC, node_id ASC`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// stripTombstoned drops tombstoned nodes — and their descendants in the
// same payload — from a client push, so a stale client cannot resurrect
// deduped nodes. A node whose parent id is tombstoned is a descendant
// even when the parent itself is not in the payload.
func stripTombstoned(nodes []models.BookmarkNode, tombstones map[string]bool) ([]models.BookmarkNode, int) {
	if len(tombstones) == 0 {
		return nodes, 0
	}
	children := map[string][]string{}
	dead := map[string]bool{}
	for _, n := range nodes {
		children[nodeParent(n)] = append(children[nodeParent(n)], n.ID)
		if tombstones[n.ID] || tombstones[nodeParent(n)] {
			dead[n.ID] = true
		}
	}
	// Propagate down: descendants of a dead node are dead.
	queue := make([]string, 0, len(dead))
	for id := range dead {
		queue = append(queue, id)
	}
	for len(queue) > 0 {
		cur := queue[len(queue)-1]
		queue = queue[:len(queue)-1]
		for _, kid := range children[cur] {
			if !dead[kid] {
				dead[kid] = true
				queue = append(queue, kid)
			}
		}
	}
	kept := make([]models.BookmarkNode, 0, len(nodes))
	for _, n := range nodes {
		if !dead[n.ID] {
			kept = append(kept, n)
		}
	}
	return kept, len(nodes) - len(kept)
}

// --- Account-page handlers ---

const dedupeListCap = 100 // groups listed per section on the preview page

func (r *Router) dedupePreviewPage(w http.ResponseWriter, req *http.Request) {
	userID, sessionToken, ok := r.requireWebSession(w, req)
	if !ok {
		return
	}
	version, nodes, err := r.loadBookmarkTree(userID)
	if err != nil {
		log.Printf("dedupe preview: %v", err)
		writePage(w, http.StatusInternalServerError, "MySync — error", errorBody("Something went wrong loading your bookmarks."))
		return
	}
	plan := planDedupe(nodes)
	writeWidePage(w, http.StatusOK, "MySync — remove duplicate bookmarks",
		r.dedupePreviewBody(plan, version, sessionCSRFToken(sessionToken), req.URL.Query().Get("msg")))
}

func (r *Router) dedupePreviewBody(plan *dedupePlan, version int64, csrf, msg string) string {
	var b strings.Builder
	b.WriteString(`<h1>Remove duplicate bookmarks</h1>`)
	b.WriteString(noticeHTML(msg))
	after := plan.TotalNodes - len(plan.RemovedNodes)
	fmt.Fprintf(&b, `<p class="tagline">Your synced tree has %d nodes. `+
		`Exact duplicates that can be removed safely: <strong>%d</strong>. `+
		`After dedupe: <strong>%d nodes</strong>. `+
		`Possible duplicates kept for your review: <strong>%d</strong> URLs.</p>`,
		plan.TotalNodes, len(plan.RemovedNodes), after, len(plan.TierB))

	if plan.NeedsExtraConfirm {
		fmt.Fprintf(&b, `<div class="alert">This removes more than half of your `+
			`bookmark tree: <strong>%d of %d nodes</strong>, leaving %d. That is `+
			`what repeated duplication over time looks like — the same bookmarks `+
			`copied again and again — but check the sample groups below first. `+
			`If they look like your real bookmarks repeated, confirm explicitly `+
			`at the bottom to proceed. A downloadable backup of everything `+
			`removed is saved either way.</div>`,
			len(plan.RemovedNodes), plan.TotalNodes, after)
	}

	b.WriteString(`<h2>Safe to remove (exact duplicates)</h2>`)
	if len(plan.Groups) == 0 {
		b.WriteString(`<p class="note">No exact duplicates found.</p>`)
	}
	for i, g := range plan.Groups {
		if i >= dedupeListCap {
			fmt.Fprintf(&b, `<p class="note">…and %d more groups.</p>`, len(plan.Groups)-dedupeListCap)
			break
		}
		kind := "Bookmark"
		if g.Kind == "folder" {
			kind = "Folder (identical contents)"
		}
		fmt.Fprintf(&b, `<div class="row"><div><strong>%s</strong> %s<br>`+
			`<span class="note">in %s · keeping 1, removing %d</span>`,
			kind, html.EscapeString(displayTitle(g.Title)),
			html.EscapeString(g.ParentTitle), len(g.Removed))
		if g.URL != "" {
			fmt.Fprintf(&b, `<br><span class="note mono">%s</span>`, html.EscapeString(g.URL))
		}
		b.WriteString(`</div></div>`)
	}

	b.WriteString(`<h2>Kept — same URL, different folder or title</h2>`)
	b.WriteString(`<p class="note">These may be intentional, so dedupe never removes them. ` +
		`Tidy them in your browser if you want them gone.</p>`)
	if len(plan.TierB) == 0 {
		b.WriteString(`<p class="note">None found.</p>`)
	}
	for i, g := range plan.TierB {
		if i >= dedupeListCap {
			fmt.Fprintf(&b, `<p class="note">…and %d more URLs.</p>`, len(plan.TierB)-dedupeListCap)
			break
		}
		fmt.Fprintf(&b, `<div class="row"><div><span class="mono">%s</span>`, html.EscapeString(g.URL))
		for _, n := range g.Nodes {
			fmt.Fprintf(&b, `<br><span class="note">%s — in %s</span>`,
				html.EscapeString(displayTitle(n.Title)), html.EscapeString(n.ParentTitle))
		}
		b.WriteString(`</div></div>`)
	}

	if len(plan.RemovedNodes) > 0 {
		fmt.Fprintf(&b, `<form method="post" action="/account/dedupe/apply" class="actions">`+
			`<input type="hidden" name="csrf" value="%s">`+
			`<input type="hidden" name="version" value="%d">`,
			html.EscapeString(csrf), version)
		if plan.NeedsExtraConfirm {
			fmt.Fprintf(&b, `<label class="field"><input type="checkbox" name="confirm_massive" value="yes" required> `+
				`I checked the groups above: these are duplicates, and I want to `+
				`remove %d of %d nodes, leaving %d.</label>`+
				`<label class="field">Type REMOVE to confirm`+
				`<input type="text" name="confirm_text" autocomplete="off" required `+
				`placeholder="REMOVE"></label>`,
				len(plan.RemovedNodes), plan.TotalNodes, after)
		}
		fmt.Fprintf(&b, `<button class="btn" type="submit">Remove %d exact duplicates</button></form>`+
			`<p class="note">A backup of everything removed is saved on this server `+
			`and downloadable from your account page. Your browsers will drop the `+
			`duplicates on their next sync.</p>`, len(plan.RemovedNodes))
	}
	b.WriteString(`<div class="footer"><a href="/account">Back to your account</a> · MySync by ABSONS Technologies</div>`)
	return b.String()
}

func displayTitle(title string) string {
	if strings.TrimSpace(title) == "" {
		return "(untitled)"
	}
	return title
}

// dedupeApply handles POST /account/dedupe/apply. The plan is recomputed
// inside the transaction and the tree version must match the preview the
// user confirmed, so what is applied is exactly what was shown.
func (r *Router) dedupeApply(w http.ResponseWriter, req *http.Request) {
	userID, sessionToken, ok := r.requireWebSession(w, req)
	if !ok {
		return
	}
	if !checkSessionCSRF(req, sessionToken) {
		writePage(w, http.StatusForbidden, "MySync — forbidden", errorBody("Your session form expired. Go back and try again."))
		return
	}
	previewVersion, err := strconv.ParseInt(req.FormValue("version"), 10, 64)
	if err != nil {
		http.Redirect(w, req, "/account/dedupe?msg=changed", http.StatusSeeOther)
		return
	}

	tx, err := r.db.Begin()
	if err != nil {
		log.Printf("dedupe apply: begin: %v", err)
		writePage(w, http.StatusInternalServerError, "MySync — error", errorBody("Something went wrong. Nothing was changed."))
		return
	}
	defer tx.Rollback()

	version, err := r.loadBookmarkVersion(tx, userID)
	if err != nil {
		log.Printf("dedupe apply: version: %v", err)
		writePage(w, http.StatusInternalServerError, "MySync — error", errorBody("Something went wrong. Nothing was changed."))
		return
	}
	if version != previewVersion {
		// The tree moved since the preview; make the user re-confirm
		// against what would actually be removed now.
		http.Redirect(w, req, "/account/dedupe?msg=changed", http.StatusSeeOther)
		return
	}
	nodes, err := r.loadBookmarkNodes(tx, userID)
	if err != nil {
		log.Printf("dedupe apply: nodes: %v", err)
		writePage(w, http.StatusInternalServerError, "MySync — error", errorBody("Something went wrong. Nothing was changed."))
		return
	}
	plan := planDedupe(nodes)
	if len(plan.RemovedNodes) == 0 {
		http.Redirect(w, req, "/account?msg=dedupe-none", http.StatusSeeOther)
		return
	}
	if plan.NeedsExtraConfirm &&
		(req.FormValue("confirm_massive") != "yes" ||
			strings.TrimSpace(req.FormValue("confirm_text")) != "REMOVE") {
		// Removing most of the tree needs the explicit checkbox + typed
		// confirmation from the preview; a plain or crafted submit is
		// rejected and nothing changes.
		writeWidePage(w, http.StatusUnprocessableEntity, "MySync — confirmation needed",
			r.dedupePreviewBody(plan, version, sessionCSRFToken(sessionToken), "confirm-needed"))
		return
	}

	newVersion := version + 1
	runID := uuid.New().String()
	backup, err := json.Marshal(map[string]any{
		"run_id":              runID,
		"created_at":          time.Now().UTC().Format(time.RFC3339),
		"tree_version_before": version,
		"tree_version_after":  newVersion,
		"removed_count":       len(plan.RemovedNodes),
		"removed":             plan.RemovedNodes,
	})
	if err != nil {
		log.Printf("dedupe apply: backup marshal: %v", err)
		writePage(w, http.StatusInternalServerError, "MySync — error", errorBody("Something went wrong. Nothing was changed."))
		return
	}
	if _, err := tx.Exec(
		`INSERT INTO dedupe_runs (id, user_id, created_at, removed_count, tree_version, backup_json)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		runID, userID, time.Now(), len(plan.RemovedNodes), newVersion, string(backup),
	); err != nil {
		log.Printf("dedupe apply: insert run: %v", err)
		writePage(w, http.StatusInternalServerError, "MySync — error", errorBody("Something went wrong. Nothing was changed."))
		return
	}
	for _, n := range plan.RemovedNodes {
		if _, err := tx.Exec(
			`DELETE FROM bookmark_nodes WHERE user_id = ? AND id = ?`, userID, n.ID,
		); err != nil {
			log.Printf("dedupe apply: delete node: %v", err)
			writePage(w, http.StatusInternalServerError, "MySync — error", errorBody("Something went wrong. Nothing was changed."))
			return
		}
		if _, err := tx.Exec(
			`INSERT OR IGNORE INTO bookmark_tombstones (user_id, node_id, tree_version, created_at)
			 VALUES (?, ?, ?, ?)`,
			userID, n.ID, newVersion, time.Now(),
		); err != nil {
			log.Printf("dedupe apply: tombstone: %v", err)
			writePage(w, http.StatusInternalServerError, "MySync — error", errorBody("Something went wrong. Nothing was changed."))
			return
		}
	}
	if _, err := tx.Exec(
		`INSERT OR IGNORE INTO bookmark_state (user_id, version) VALUES (?, 0)`, userID,
	); err != nil {
		log.Printf("dedupe apply: seed state: %v", err)
		writePage(w, http.StatusInternalServerError, "MySync — error", errorBody("Something went wrong. Nothing was changed."))
		return
	}
	if _, err := tx.Exec(
		`UPDATE bookmark_state SET version = ?, updated_at = CURRENT_TIMESTAMP WHERE user_id = ?`,
		newVersion, userID,
	); err != nil {
		log.Printf("dedupe apply: bump version: %v", err)
		writePage(w, http.StatusInternalServerError, "MySync — error", errorBody("Something went wrong. Nothing was changed."))
		return
	}
	if err := tx.Commit(); err != nil {
		log.Printf("dedupe apply: commit: %v", err)
		writePage(w, http.StatusInternalServerError, "MySync — error", errorBody("Something went wrong. Nothing was changed."))
		return
	}

	// Browsers pull on this instead of waiting for their poll; the
	// tombstones in the GET response tell them which local copies to drop.
	r.notifyUser(userID, fmt.Sprintf(
		`{"type":"bookmark_change","device_id":"account-page","version":%d}`, newVersion))
	http.Redirect(w, req, "/account?msg=dedupe-done", http.StatusSeeOther)
}

type dedupeRunSummary struct {
	ID           string
	CreatedAt    time.Time
	RemovedCount int
	TreeVersion  int64
}

func (r *Router) listDedupeRuns(userID string) ([]dedupeRunSummary, error) {
	rows, err := r.db.Query(
		`SELECT id, created_at, removed_count, tree_version FROM dedupe_runs
		 WHERE user_id = ? ORDER BY created_at DESC LIMIT 50`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []dedupeRunSummary
	for rows.Next() {
		var run dedupeRunSummary
		if err := rows.Scan(&run.ID, &run.CreatedAt, &run.RemovedCount, &run.TreeVersion); err != nil {
			return nil, err
		}
		out = append(out, run)
	}
	return out, rows.Err()
}

// dedupeRunDownload serves one run's backup JSON to its owner.
func (r *Router) dedupeRunDownload(w http.ResponseWriter, req *http.Request) {
	userID, _, ok := r.requireWebSession(w, req)
	if !ok {
		return
	}
	runID := mux.Vars(req)["id"]
	var backup string
	err := r.db.QueryRow(
		`SELECT backup_json FROM dedupe_runs WHERE id = ? AND user_id = ?`,
		runID, userID,
	).Scan(&backup)
	if err == sql.ErrNoRows {
		writePage(w, http.StatusNotFound, "MySync — not found", errorBody("That dedupe backup does not exist."))
		return
	}
	if err != nil {
		log.Printf("dedupe download: %v", err)
		writePage(w, http.StatusInternalServerError, "MySync — error", errorBody("Something went wrong."))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Disposition",
		fmt.Sprintf(`attachment; filename="mysync-dedupe-backup-%s.json"`, runID))
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	fmt.Fprint(w, backup)
}

// loadBookmarkTree reads version + nodes in one transaction.
func (r *Router) loadBookmarkTree(userID string) (int64, []models.BookmarkNode, error) {
	tx, err := r.db.Begin()
	if err != nil {
		return 0, nil, err
	}
	defer tx.Rollback()
	version, err := r.loadBookmarkVersion(tx, userID)
	if err != nil {
		return 0, nil, err
	}
	nodes, err := r.loadBookmarkNodes(tx, userID)
	if err != nil {
		return 0, nil, err
	}
	if err := tx.Commit(); err != nil {
		return 0, nil, err
	}
	if nodes == nil {
		nodes = []models.BookmarkNode{}
	}
	return version, nodes, nil
}
