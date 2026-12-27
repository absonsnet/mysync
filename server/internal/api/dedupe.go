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
// goes). Tier B: the same normalised URL surviving in different folders
// or under different titles — plausibly intentional, so nothing is
// removed automatically: the preview lists every copy with its folder
// path and the user picks, per URL, which copy to keep (or keeps them
// all). The two tiers are separate forms/applies, so confirming exact
// duplicates can never silently remove a cross-folder copy.
//
// Safety rails: root folders (no parent) are never removed or merged;
// the Tier A survivor of a group is the lowest-position copy; a plan
// that would remove more than half the tree (the signature of repeated
// past duplication, e.g. union merges) requires extra explicit
// confirmation in the UI and is rejected server-side without it; every
// removal is tombstoned so stale clients cannot resurrect it, and
// backed up as JSON in dedupe_runs because the extension trash never
// sees server removals. Cross-folder apply recomputes the Tier B groups
// from the current tree and only ever removes a node that is still in
// one of those groups and is not the copy the user chose to keep, so
// stale or forged keep ids cannot remove anything else.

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
	ID          string
	Title       string
	ParentTitle string
	// FolderPath is the full ancestor folder path, root first, joined
	// with " / " ("(top level)" for a parentless bookmark).
	FolderPath string
	Position   int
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
	// folderPath walks ancestors root-first. Cycle-guarded like the
	// subtree hash: corrupt rows must never hang the preview.
	folderPath := func(n models.BookmarkNode) string {
		var parts []string
		seen := map[string]bool{n.ID: true}
		for parentID := nodeParent(n); parentID != ""; {
			parent, ok := byID[parentID]
			if !ok || seen[parent.ID] {
				break
			}
			seen[parent.ID] = true
			title := parent.Title
			if strings.TrimSpace(title) == "" {
				title = "(untitled folder)"
			}
			parts = append(parts, title)
			parentID = nodeParent(parent)
		}
		if len(parts) == 0 {
			return "(top level)"
		}
		for i, j := 0, len(parts)-1; i < j; i, j = i+1, j-1 {
			parts[i], parts[j] = parts[j], parts[i]
		}
		return strings.Join(parts, " / ")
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
			tb.Nodes = append(tb.Nodes, tierBNode{
				ID: n.ID, Title: n.Title, ParentTitle: parentTitle(n),
				FolderPath: folderPath(n), Position: n.Position,
			})
		}
		// Deterministic copy order (folder path, then position) so the
		// "first copy" default and the bulk keep-first control mean the
		// same thing in the preview and at apply time, whatever order
		// the rows were loaded in.
		sort.SliceStable(tb.Nodes, func(i, j int) bool {
			a, b := tb.Nodes[i], tb.Nodes[j]
			if a.FolderPath != b.FolderPath {
				return a.FolderPath < b.FolderPath
			}
			if a.Position != b.Position {
				return a.Position < b.Position
			}
			if a.Title != b.Title {
				return a.Title < b.Title
			}
			return a.ID < b.ID
		})
		plan.TierB = append(plan.TierB, tb)
	}

	plan.NeedsExtraConfirm = plan.TotalNodes > 0 && len(plan.RemovedNodes)*2 > plan.TotalNodes
	return plan
}

// keepAllSelection is the per-group choice that removes nothing.
const keepAllSelection = "all"

// crossFolderPlan is what a cross-folder apply would remove: the
// non-kept Tier B copies, plus folders left empty by that removal.
type crossFolderPlan struct {
	RemovedNodes      []models.BookmarkNode
	RemovedIDs        map[string]bool
	Bookmarks         int // non-kept copies removed
	EmptyFolders      int // folders cleaned up because the removal emptied them
	NeedsExtraConfirm bool
}

// defaultCrossSelections is keep-first for the first cap groups — the
// preview's radio defaults and what the bulk keep-first control selects.
func defaultCrossSelections(plan *dedupePlan, cap int) map[int]string {
	selections := map[int]string{}
	for i, g := range plan.TierB {
		if i >= cap {
			break
		}
		if len(g.Nodes) > 0 {
			selections[i] = g.Nodes[0].ID
		}
	}
	return selections
}

// planCrossFolderRemoval validates submitted keep choices against the
// Tier B groups recomputed from the current tree. selections maps group
// index -> kept node id, or keepAllSelection. A group with no selection,
// a keep-all selection, an out-of-range index, or a keep id that is not
// one of that group's current copies removes nothing for that group —
// stale or forged ids are ignored, never trusted. Only non-kept copies
// of a validated group are removed, plus non-root folders that the
// removal leaves empty (cascading up; folders that were already empty,
// or still hold anything, are left alone).
func planCrossFolderRemoval(nodes []models.BookmarkNode, plan *dedupePlan, selections map[int]string) *crossFolderPlan {
	out := &crossFolderPlan{RemovedIDs: map[string]bool{}}
	byID := make(map[string]models.BookmarkNode, len(nodes))
	children := map[string][]string{}
	for _, n := range nodes {
		byID[n.ID] = n
		children[nodeParent(n)] = append(children[nodeParent(n)], n.ID)
	}

	// Ancestors of removed copies: the only folders eligible for empty
	// cleanup, so pre-existing empty folders elsewhere survive.
	emptiedBy := map[string]bool{}
	for i, g := range plan.TierB {
		keep, ok := selections[i]
		if !ok || keep == keepAllSelection {
			continue
		}
		valid := false
		for _, n := range g.Nodes {
			if n.ID == keep {
				valid = true
				break
			}
		}
		if !valid {
			continue
		}
		for _, n := range g.Nodes {
			if n.ID == keep || out.RemovedIDs[n.ID] {
				continue
			}
			node, ok := byID[n.ID]
			if !ok {
				continue
			}
			out.RemovedIDs[n.ID] = true
			out.RemovedNodes = append(out.RemovedNodes, node)
			out.Bookmarks++
			seen := map[string]bool{n.ID: true}
			for parentID := nodeParent(node); parentID != "" && !seen[parentID]; {
				seen[parentID] = true
				emptiedBy[parentID] = true
				parent, ok := byID[parentID]
				if !ok {
					break
				}
				parentID = nodeParent(parent)
			}
		}
	}

	// Empty-folder cleanup to a fixpoint: removing an emptied subfolder
	// can empty its parent. Root folders (no parent) are never removed.
	for {
		var emptied []models.BookmarkNode
		for _, n := range nodes {
			if out.RemovedIDs[n.ID] || !emptiedBy[n.ID] {
				continue
			}
			if nodeURL(n) != "" || nodeParent(n) == "" {
				continue
			}
			stillHasChild := false
			for _, kidID := range children[n.ID] {
				if !out.RemovedIDs[kidID] {
					stillHasChild = true
					break
				}
			}
			if !stillHasChild {
				emptied = append(emptied, n)
			}
		}
		if len(emptied) == 0 {
			break
		}
		// Deterministic order in the backup: by id within each cascade
		// level (deepest levels are found first).
		sort.Slice(emptied, func(i, j int) bool { return emptied[i].ID < emptied[j].ID })
		for _, n := range emptied {
			out.RemovedIDs[n.ID] = true
			out.RemovedNodes = append(out.RemovedNodes, n)
			out.EmptyFolders++
		}
	}

	out.NeedsExtraConfirm = len(nodes) > 0 && len(out.RemovedNodes)*2 > len(nodes)
	return out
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
		r.dedupePreviewBody(plan, nodes, version, sessionCSRFToken(sessionToken), req.URL.Query().Get("msg"), nil))
}

// crossPreviewState carries a rejected cross-folder submit back into the
// preview: the user's keep choices stay selected, and the extra
// confirmation fields are shown even if the default choices alone would
// not have needed them.
type crossPreviewState struct {
	selections   map[int]string
	forceConfirm bool
}

func (r *Router) dedupePreviewBody(plan *dedupePlan, nodes []models.BookmarkNode, version int64, csrf, msg string, cross *crossPreviewState) string {
	var b strings.Builder
	b.WriteString(`<h1>Remove duplicate bookmarks</h1>`)
	b.WriteString(noticeHTML(msg))
	after := plan.TotalNodes - len(plan.RemovedNodes)
	fmt.Fprintf(&b, `<p class="tagline">Your synced tree has %d nodes. `+
		`Exact duplicates that can be removed safely: <strong>%d</strong>. `+
		`After removing those: <strong>%d nodes</strong>. `+
		`Same URL in different folders or under different titles: `+
		`<strong>%d</strong> URLs — choose which copy to keep below.</p>`,
		plan.TotalNodes, len(plan.RemovedNodes), after, len(plan.TierB))

	if plan.NeedsExtraConfirm {
		fmt.Fprintf(&b, `<div class="alert">This removes more than half of your `+
			`bookmark tree: <strong>%d of %d nodes</strong>, leaving %d. That is `+
			`what repeated duplication over time looks like — the same bookmarks `+
			`copied again and again — but check the sample groups below first. `+
			`If they look like your real bookmarks repeated, confirm explicitly `+
			`in the exact-duplicates section to proceed. A downloadable backup of everything `+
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
			`<p class="note">This removes exact duplicates only — it never touches `+
			`the same-URL copies below. A backup of everything removed is saved on `+
			`this server and downloadable from your account page. Your browsers `+
			`will drop the duplicates on their next sync.</p>`, len(plan.RemovedNodes))
	}

	b.WriteString(`<h2>Kept — same URL, different folder or title</h2>`)
	if len(plan.TierB) == 0 {
		b.WriteString(`<p class="note">None found.</p>`)
	} else {
		b.WriteString(`<p class="note">These may be intentional, so nothing here is ` +
			`removed unless you apply this section. For each URL, choose the copy ` +
			`to keep. "Keep all copies" is selected by default, so applying ` +
			`without choosing removes nothing. ` +
			`Folders left empty by a removal are removed too (root folders never are).</p>`)
		if len(plan.RemovedNodes) > 0 {
			b.WriteString(`<p class="note">Tip: remove the exact duplicates above ` +
				`first, then review this list again — it shows the copies that ` +
				`would remain after that.</p>`)
		}
		defaultPlan := planCrossFolderRemoval(nodes, plan, defaultCrossSelections(plan, dedupeListCap))
		allPlan := planCrossFolderRemoval(nodes, plan, defaultCrossSelections(plan, len(plan.TierB)))
		shownSelections := map[int]string{}
		forceConfirm := false
		if cross != nil {
			for i, sel := range cross.selections {
				shownSelections[i] = sel
			}
			forceConfirm = cross.forceConfirm
		}
		shownPlan := planCrossFolderRemoval(nodes, plan, shownSelections)
		fmt.Fprintf(&b, `<p class="note">Keeping the first copy of every group `+
			`shown (use the button below) would remove <strong>%d %s</strong> and %d %s left `+
			`empty, out of %d nodes.</p>`,
			defaultPlan.Bookmarks, plural(defaultPlan.Bookmarks, "copy", "copies"),
			defaultPlan.EmptyFolders, plural(defaultPlan.EmptyFolders, "folder", "folders"),
			plan.TotalNodes)
		if defaultPlan.NeedsExtraConfirm || allPlan.NeedsExtraConfirm || shownPlan.NeedsExtraConfirm || forceConfirm {
			b.WriteString(`<div class="alert">Removing the copies you do not keep ` +
				`here can remove more than half of your bookmark tree. Check the ` +
				`groups below, then confirm explicitly at the end of this section. ` +
				`A downloadable backup of everything removed is saved either way.</div>`)
		}
		fmt.Fprintf(&b, `<form method="post" action="/account/dedupe/cross-folder/apply">`+
			`<input type="hidden" name="csrf" value="%s">`+
			`<input type="hidden" name="version" value="%d">`+
			`<div class="actions"><button class="btn secondary" type="button" `+
			`id="keep-first-all">Keep first copy of every group</button></div>`,
			html.EscapeString(csrf), version)
		for i, g := range plan.TierB {
			if i >= dedupeListCap {
				fmt.Fprintf(&b, `<p class="note">…and %d more URLs. Apply, then `+
					`review again to choose for the rest — groups not shown here `+
					`are not changed.</p>`, len(plan.TierB)-dedupeListCap)
				break
			}
			selected, hasSelection := "", false
			if cross != nil {
				selected, hasSelection = cross.selections[i]
			}
			fmt.Fprintf(&b, `<div class="row"><div><span class="mono">%s</span>`,
				html.EscapeString(g.URL))
			for j, n := range g.Nodes {
				checked := ""
				if hasSelection {
					if selected == n.ID {
						checked = " checked"
					}
				}
				first := ""
				if j == 0 {
					first = ` data-keep-first="1"`
				}
				fmt.Fprintf(&b, `<label class="choice"><input type="radio" `+
					`name="keep_%d" value="keep:%s"%s%s> Keep <strong>%s</strong> `+
					`<span class="note">in %s</span></label>`,
					i, html.EscapeString(n.ID), first, checked,
					html.EscapeString(displayTitle(n.Title)),
					html.EscapeString(n.FolderPath))
			}
			keepAllChecked := ""
			if !hasSelection || selected == keepAllSelection {
				keepAllChecked = " checked"
			}
			fmt.Fprintf(&b, `<label class="choice"><input type="radio" `+
				`name="keep_%d" value="%s"%s> Keep all copies</label>`,
				i, keepAllSelection, keepAllChecked)
			b.WriteString(`</div></div>`)
		}
		if defaultPlan.NeedsExtraConfirm || allPlan.NeedsExtraConfirm || shownPlan.NeedsExtraConfirm || forceConfirm {
			b.WriteString(`<label class="field"><input type="checkbox" ` +
				`name="confirm_massive" value="yes" required> ` +
				`I checked the groups above and want to remove the copies I did ` +
				`not keep, plus any folders left empty — more than half of my ` +
				`tree with the choices shown.</label>` +
				`<label class="field">Type REMOVE to confirm` +
				`<input type="text" name="confirm_text" autocomplete="off" required ` +
				`placeholder="REMOVE"></label>`)
		}
		fmt.Fprintf(&b, `<div class="actions"><button class="btn" type="submit">`+
			`Remove copies I did not keep</button>`+
			`<button class="btn secondary" type="submit" name="apply_all_keep_first" value="1">`+
			`Keep first copy of ALL %d groups and remove the rest (%d copies)</button></div></form>`,
			len(plan.TierB), allPlan.Bookmarks)
		b.WriteString(`<p class="note">A backup of everything removed is saved on this ` +
			`server and downloadable from your account page. Your browsers will ` +
			`drop the removed copies on their next sync.</p>` +
			`<script>document.getElementById('keep-first-all')` +
			`.addEventListener('click',function(){` +
			`document.querySelectorAll('input[data-keep-first]')` +
			`.forEach(function(r){r.checked=true;});});</script>`)
	}
	b.WriteString(`<div class="footer"><a href="/account">Back to your account</a> · MySync by ABSONS Technologies</div>`)
	return b.String()
}

func plural(n int, singular, pluralForm string) string {
	if n == 1 {
		return singular
	}
	return pluralForm
}

func displayTitle(title string) string {
	if strings.TrimSpace(title) == "" {
		return "(untitled)"
	}
	return title
}

// dedupeApplyContext is the shared start of both dedupe applies:
// session, CSRF, preview-version check, and the current tree loaded
// inside the transaction the removal will commit in. handled=true means
// a response (redirect or error) has already been written.
type dedupeApplyContext struct {
	userID       string
	sessionToken string
	tx           *sql.Tx
	version      int64
	nodes        []models.BookmarkNode
	plan         *dedupePlan
}

func (r *Router) beginDedupeApply(w http.ResponseWriter, req *http.Request, label string) (*dedupeApplyContext, bool) {
	userID, sessionToken, ok := r.requireWebSession(w, req)
	if !ok {
		return nil, true
	}
	if !checkSessionCSRF(req, sessionToken) {
		writePage(w, http.StatusForbidden, "MySync — forbidden", errorBody("Your session form expired. Go back and try again."))
		return nil, true
	}
	previewVersion, err := strconv.ParseInt(req.FormValue("version"), 10, 64)
	if err != nil {
		http.Redirect(w, req, "/account/dedupe?msg=changed", http.StatusSeeOther)
		return nil, true
	}
	tx, err := r.db.Begin()
	if err != nil {
		log.Printf("%s: begin: %v", label, err)
		writePage(w, http.StatusInternalServerError, "MySync — error", errorBody("Something went wrong. Nothing was changed."))
		return nil, true
	}
	version, err := r.loadBookmarkVersion(tx, userID)
	if err != nil {
		tx.Rollback()
		log.Printf("%s: version: %v", label, err)
		writePage(w, http.StatusInternalServerError, "MySync — error", errorBody("Something went wrong. Nothing was changed."))
		return nil, true
	}
	if version != previewVersion {
		tx.Rollback()
		// The tree moved since the preview; make the user re-confirm
		// against what would actually be removed now.
		http.Redirect(w, req, "/account/dedupe?msg=changed", http.StatusSeeOther)
		return nil, true
	}
	nodes, err := r.loadBookmarkNodes(tx, userID)
	if err != nil {
		tx.Rollback()
		log.Printf("%s: nodes: %v", label, err)
		writePage(w, http.StatusInternalServerError, "MySync — error", errorBody("Something went wrong. Nothing was changed."))
		return nil, true
	}
	return &dedupeApplyContext{
		userID: userID, sessionToken: sessionToken, tx: tx,
		version: version, nodes: nodes, plan: planDedupe(nodes),
	}, false
}

func dedupeExtraConfirmed(req *http.Request) bool {
	return req.FormValue("confirm_massive") == "yes" &&
		strings.TrimSpace(req.FormValue("confirm_text")) == "REMOVE"
}

// commitDedupeRemoval is the shared tail of both applies: backup JSON
// in dedupe_runs, delete + tombstone every removed node, bump the tree
// version, commit, and notify browsers — all in the apply transaction,
// so a failure anywhere changes nothing. kind is recorded in the backup
// ("exact" or "cross-folder"). Returns false after writing an error.
func (r *Router) commitDedupeRemoval(w http.ResponseWriter, ctx *dedupeApplyContext, label, kind string, removed []models.BookmarkNode) bool {
	tx := ctx.tx
	newVersion := ctx.version + 1
	runID := uuid.New().String()
	backup, err := json.Marshal(map[string]any{
		"run_id":              runID,
		"kind":                kind,
		"created_at":          time.Now().UTC().Format(time.RFC3339),
		"tree_version_before": ctx.version,
		"tree_version_after":  newVersion,
		"removed_count":       len(removed),
		"removed":             removed,
	})
	if err != nil {
		log.Printf("%s: backup marshal: %v", label, err)
		writePage(w, http.StatusInternalServerError, "MySync — error", errorBody("Something went wrong. Nothing was changed."))
		return false
	}
	fail := func(step string, err error) bool {
		log.Printf("%s: %s: %v", label, step, err)
		writePage(w, http.StatusInternalServerError, "MySync — error", errorBody("Something went wrong. Nothing was changed."))
		return false
	}
	if _, err := tx.Exec(
		`INSERT INTO dedupe_runs (id, user_id, created_at, removed_count, tree_version, backup_json)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		runID, ctx.userID, time.Now(), len(removed), newVersion, string(backup),
	); err != nil {
		return fail("insert run", err)
	}
	for _, n := range removed {
		if _, err := tx.Exec(
			`DELETE FROM bookmark_nodes WHERE user_id = ? AND id = ?`, ctx.userID, n.ID,
		); err != nil {
			return fail("delete node", err)
		}
		if _, err := tx.Exec(
			`INSERT OR IGNORE INTO bookmark_tombstones (user_id, node_id, tree_version, created_at)
			 VALUES (?, ?, ?, ?)`,
			ctx.userID, n.ID, newVersion, time.Now(),
		); err != nil {
			return fail("tombstone", err)
		}
	}
	if _, err := tx.Exec(
		`INSERT OR IGNORE INTO bookmark_state (user_id, version) VALUES (?, 0)`, ctx.userID,
	); err != nil {
		return fail("seed state", err)
	}
	if _, err := tx.Exec(
		`UPDATE bookmark_state SET version = ?, updated_at = CURRENT_TIMESTAMP WHERE user_id = ?`,
		newVersion, ctx.userID,
	); err != nil {
		return fail("bump version", err)
	}
	if err := tx.Commit(); err != nil {
		return fail("commit", err)
	}
	// Browsers pull on this instead of waiting for their poll; the
	// tombstones in the GET response tell them which local copies to drop.
	r.notifyUser(ctx.userID, fmt.Sprintf(
		`{"type":"bookmark_change","device_id":"account-page","version":%d}`, newVersion))
	return true
}

// dedupeApply handles POST /account/dedupe/apply (exact duplicates).
// The plan is recomputed inside the transaction and the tree version
// must match the preview the user confirmed, so what is applied is
// exactly what was shown.
func (r *Router) dedupeApply(w http.ResponseWriter, req *http.Request) {
	ctx, handled := r.beginDedupeApply(w, req, "dedupe apply")
	if handled {
		return
	}
	defer ctx.tx.Rollback()
	plan := ctx.plan
	if len(plan.RemovedNodes) == 0 {
		http.Redirect(w, req, "/account?msg=dedupe-none", http.StatusSeeOther)
		return
	}
	if plan.NeedsExtraConfirm && !dedupeExtraConfirmed(req) {
		// Removing most of the tree needs the explicit checkbox + typed
		// confirmation from the preview; a plain or crafted submit is
		// rejected and nothing changes.
		writeWidePage(w, http.StatusUnprocessableEntity, "MySync — confirmation needed",
			r.dedupePreviewBody(plan, ctx.nodes, ctx.version, sessionCSRFToken(ctx.sessionToken), "confirm-needed", nil))
		return
	}
	if !r.commitDedupeRemoval(w, ctx, "dedupe apply", "exact", plan.RemovedNodes) {
		return
	}
	http.Redirect(w, req, "/account?msg=dedupe-done", http.StatusSeeOther)
}

// parseCrossSelections reads keep_<group> radio values from the form:
// "keep:<node id>" or keepAllSelection. Anything else — a missing or
// duplicated field, an unparseable group index, an unknown value — is
// dropped here or ignored by planCrossFolderRemoval's validation
// against the recomputed groups, so it can never remove a node.
func parseCrossSelections(req *http.Request) map[int]string {
	selections := map[int]string{}
	if err := req.ParseForm(); err != nil {
		return selections
	}
	for name, values := range req.Form {
		if !strings.HasPrefix(name, "keep_") || len(values) != 1 {
			continue
		}
		idx, err := strconv.Atoi(strings.TrimPrefix(name, "keep_"))
		if err != nil || idx < 0 {
			continue
		}
		switch {
		case values[0] == keepAllSelection:
			selections[idx] = keepAllSelection
		case strings.HasPrefix(values[0], "keep:"):
			selections[idx] = strings.TrimPrefix(values[0], "keep:")
		}
	}
	return selections
}

// limitCrossSelections drops choices for groups beyond the preview cap:
// groups the user was not shown are never changed by an apply, however
// the submit was crafted.
func limitCrossSelections(selections map[int]string, cap int) map[int]string {
	for idx := range selections {
		if idx >= cap {
			delete(selections, idx)
		}
	}
	return selections
}

// crossFolderDedupeApply handles POST /account/dedupe/cross-folder/apply
// (same-URL copies in different folders or under different titles). The
// Tier B groups are recomputed inside the transaction and submitted
// keep ids are validated against them; only validated non-kept copies
// (and folders they leave empty) are removed, through the same backup /
// tombstone / extra-confirm machinery as exact dedupe.
func (r *Router) crossFolderDedupeApply(w http.ResponseWriter, req *http.Request) {
	ctx, handled := r.beginDedupeApply(w, req, "cross-folder dedupe apply")
	if handled {
		return
	}
	defer ctx.tx.Rollback()
	selections := limitCrossSelections(parseCrossSelections(req), dedupeListCap)
	if req.FormValue("apply_all_keep_first") == "1" {
		// Explicit bulk action: every Tier B group, not just the 100
		// shown, so repeated applies are never needed to finish.
		selections = defaultCrossSelections(ctx.plan, len(ctx.plan.TierB))
	}
	cross := planCrossFolderRemoval(ctx.nodes, ctx.plan, selections)
	if len(cross.RemovedNodes) == 0 {
		http.Redirect(w, req, "/account?msg=cross-dedupe-none", http.StatusSeeOther)
		return
	}
	if cross.NeedsExtraConfirm && !dedupeExtraConfirmed(req) {
		writeWidePage(w, http.StatusUnprocessableEntity, "MySync — confirmation needed",
			r.dedupePreviewBody(ctx.plan, ctx.nodes, ctx.version,
				sessionCSRFToken(ctx.sessionToken), "cross-confirm-needed",
				&crossPreviewState{selections: selections, forceConfirm: true}))
		return
	}
	if !r.commitDedupeRemoval(w, ctx, "cross-folder dedupe apply", "cross-folder", cross.RemovedNodes) {
		return
	}
	http.Redirect(w, req, "/account?msg=cross-dedupe-done", http.StatusSeeOther)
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

// stripReintroducedExactDuplicates drops exact-duplicate copies that
// arrive under brand-new ids while an identical copy already exists on
// the server. Tombstones only know ids, so a fresh profile (or a device
// whose id maps were lost) could re-upload the same bookmark under a
// new UUID after every dedupe, and the preview would find "more
// duplicates" forever. Copies that already exist server-side are never
// stripped, so pre-existing intentional duplicates survive; only the
// newly-minted reintroduction goes. Stripped ids are returned so the
// caller can tombstone them and the client sweeps its local copy.
func stripReintroducedExactDuplicates(nodes []models.BookmarkNode, existingIDs map[string]bool) ([]models.BookmarkNode, []string) {
	plan := planDedupe(nodes)
	if len(plan.RemovedNodes) == 0 {
		return nodes, nil
	}
	// A group is only stripped when its survivor already exists on the
	// server; if every copy is new, the client created them together
	// and they may be intentional.
	strip := map[string]bool{}
	for _, g := range plan.Groups {
		if !existingIDs[g.SurvivorID] {
			continue
		}
		for _, dup := range g.Removed {
			if !existingIDs[dup.ID] {
				strip[dup.ID] = true
			}
		}
	}
	if len(strip) == 0 {
		return nodes, nil
	}
	// Folder duplicates: descendants of a stripped folder go too, but
	// only when they are themselves new.
	children := map[string][]string{}
	for _, n := range nodes {
		children[nodeParent(n)] = append(children[nodeParent(n)], n.ID)
	}
	queue := make([]string, 0, len(strip))
	for id := range strip {
		queue = append(queue, id)
	}
	for len(queue) > 0 {
		cur := queue[len(queue)-1]
		queue = queue[:len(queue)-1]
		for _, kid := range children[cur] {
			if !strip[kid] && !existingIDs[kid] {
				strip[kid] = true
				queue = append(queue, kid)
			}
		}
	}
	kept := make([]models.BookmarkNode, 0, len(nodes))
	var stripped []string
	for _, n := range nodes {
		if strip[n.ID] {
			stripped = append(stripped, n.ID)
			continue
		}
		kept = append(kept, n)
	}
	sort.Strings(stripped)
	return kept, stripped
}

// --- Restore from dedupe backup ---
//
// Every dedupe run backs up exactly what it removed. Restore re-inserts
// those nodes under their original ids and clears their tombstones, so
// an over-aggressive cleanup is reversible from the account page. Nodes
// already present are skipped; a node whose parent is neither present
// nor in the backup is reparented to Other Bookmarks (or top level) so
// nothing restored is orphaned.

type dedupeBackup struct {
	Removed []models.BookmarkNode `json:"removed"`
}

func (r *Router) restoreRemovedNodes(userID string, removed []models.BookmarkNode) (int, error) {
	tx, err := r.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	existingNodes, err := r.loadBookmarkNodes(tx, userID)
	if err != nil {
		return 0, err
	}
	present := map[string]bool{}
	for _, n := range existingNodes {
		present[n.ID] = true
	}
	// Dedupe the backup itself (restore-all unions many runs).
	byID := map[string]models.BookmarkNode{}
	for _, n := range removed {
		if n.ID == "" || present[n.ID] {
			continue
		}
		if u := nodeURL(n); u != "" && !isSyncableURL(u) {
			continue
		}
		byID[n.ID] = n
	}
	restored := 0
	// Parent-first: repeat until no progress, then reparent the rest.
	for len(byID) > 0 {
		progress := false
		for id, n := range byID {
			parent := nodeParent(n)
			if parent != "" && !present[parent] {
				continue
			}
			var parentArg, urlArg any
			if parent != "" {
				parentArg = parent
			}
			if u := nodeURL(n); u != "" {
				urlArg = u
			}
			if _, err := tx.Exec(
				`INSERT OR IGNORE INTO bookmark_nodes (id, user_id, parent_id, title, url, position)
				 VALUES (?, ?, ?, ?, ?, ?)`,
				id, userID, parentArg, n.Title, urlArg, n.Position,
			); err != nil {
				return 0, err
			}
			if _, err := tx.Exec(
				`DELETE FROM bookmark_tombstones WHERE user_id = ? AND node_id = ?`,
				userID, id,
			); err != nil {
				return 0, err
			}
			present[id] = true
			delete(byID, id)
			restored++
			progress = true
		}
		if !progress {
			// Parents missing everywhere: attach to Other Bookmarks if
			// it exists, else top level, rather than losing the node.
			fallback := ""
			if present["mysync-root-other"] {
				fallback = "mysync-root-other"
			}
			for id, n := range byID {
				var parentArg, urlArg any
				if fallback != "" && id != fallback {
					parentArg = fallback
				}
				if u := nodeURL(n); u != "" {
					urlArg = u
				}
				if _, err := tx.Exec(
					`INSERT OR IGNORE INTO bookmark_nodes (id, user_id, parent_id, title, url, position)
					 VALUES (?, ?, ?, ?, ?, ?)`,
					id, userID, parentArg, n.Title, urlArg, n.Position,
				); err != nil {
					return 0, err
				}
				if _, err := tx.Exec(
					`DELETE FROM bookmark_tombstones WHERE user_id = ? AND node_id = ?`,
					userID, id,
				); err != nil {
					return 0, err
				}
				present[id] = true
				restored++
			}
			break
		}
	}
	if restored == 0 {
		return 0, tx.Commit()
	}
	version, err := r.loadBookmarkVersion(tx, userID)
	if err != nil {
		return 0, err
	}
	newVersion := version + 1
	if _, err := tx.Exec(
		`INSERT OR IGNORE INTO bookmark_state (user_id, version) VALUES (?, 0)`, userID,
	); err != nil {
		return 0, err
	}
	if _, err := tx.Exec(
		`UPDATE bookmark_state SET version = ?, updated_at = CURRENT_TIMESTAMP WHERE user_id = ?`,
		newVersion, userID,
	); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	r.notifyUser(userID, fmt.Sprintf(
		`{"type":"bookmark_change","device_id":"account-page","version":%d}`, newVersion))
	return restored, nil
}

func (r *Router) dedupeRestoreRun(w http.ResponseWriter, req *http.Request) {
	userID, sessionToken, ok := r.requireWebSession(w, req)
	if !ok {
		return
	}
	if !checkSessionCSRF(req, sessionToken) {
		writePage(w, http.StatusForbidden, "MySync — forbidden", errorBody("Your session form expired. Go back and try again."))
		return
	}
	var backupJSON string
	err := r.db.QueryRow(
		`SELECT backup_json FROM dedupe_runs WHERE id = ? AND user_id = ?`,
		mux.Vars(req)["id"], userID,
	).Scan(&backupJSON)
	if err == sql.ErrNoRows {
		writePage(w, http.StatusNotFound, "MySync — not found", errorBody("That dedupe backup does not exist."))
		return
	}
	if err != nil {
		writePage(w, http.StatusInternalServerError, "MySync — error", errorBody("Something went wrong."))
		return
	}
	var backup dedupeBackup
	if err := json.Unmarshal([]byte(backupJSON), &backup); err != nil {
		writePage(w, http.StatusInternalServerError, "MySync — error", errorBody("That backup could not be read."))
		return
	}
	if _, err := r.restoreRemovedNodes(userID, backup.Removed); err != nil {
		log.Printf("dedupe restore: %v", err)
		writePage(w, http.StatusInternalServerError, "MySync — error", errorBody("Restore failed. Nothing was changed."))
		return
	}
	http.Redirect(w, req, "/account?msg=dedupe-restored", http.StatusSeeOther)
}

// dedupeRestoreAll restores the union of every backup run for the user —
// the recovery path after repeated dedupe runs removed too much.
func (r *Router) dedupeRestoreAll(w http.ResponseWriter, req *http.Request) {
	userID, sessionToken, ok := r.requireWebSession(w, req)
	if !ok {
		return
	}
	if !checkSessionCSRF(req, sessionToken) {
		writePage(w, http.StatusForbidden, "MySync — forbidden", errorBody("Your session form expired. Go back and try again."))
		return
	}
	rows, err := r.db.Query(
		`SELECT backup_json FROM dedupe_runs WHERE user_id = ? ORDER BY created_at ASC`, userID)
	if err != nil {
		writePage(w, http.StatusInternalServerError, "MySync — error", errorBody("Something went wrong."))
		return
	}
	defer rows.Close()
	var removed []models.BookmarkNode
	for rows.Next() {
		var backupJSON string
		if err := rows.Scan(&backupJSON); err != nil {
			continue
		}
		var backup dedupeBackup
		if err := json.Unmarshal([]byte(backupJSON), &backup); err == nil {
			removed = append(removed, backup.Removed...)
		}
	}
	if _, err := r.restoreRemovedNodes(userID, removed); err != nil {
		log.Printf("dedupe restore all: %v", err)
		writePage(w, http.StatusInternalServerError, "MySync — error", errorBody("Restore failed. Nothing was changed."))
		return
	}
	http.Redirect(w, req, "/account?msg=dedupe-restored", http.StatusSeeOther)
}

// dedupeRestoreUpload restores from a downloaded backup JSON file.
func (r *Router) dedupeRestoreUpload(w http.ResponseWriter, req *http.Request) {
	userID, sessionToken, ok := r.requireWebSession(w, req)
	if !ok {
		return
	}
	if err := req.ParseMultipartForm(32 << 20); err != nil {
		writePage(w, http.StatusBadRequest, "MySync — error", errorBody("That upload could not be read."))
		return
	}
	if !checkSessionCSRF(req, sessionToken) {
		writePage(w, http.StatusForbidden, "MySync — forbidden", errorBody("Your session form expired. Go back and try again."))
		return
	}
	file, _, err := req.FormFile("backup")
	if err != nil {
		writePage(w, http.StatusBadRequest, "MySync — error", errorBody("Choose a backup JSON file first."))
		return
	}
	defer file.Close()
	var backup dedupeBackup
	if err := json.NewDecoder(file).Decode(&backup); err != nil || len(backup.Removed) == 0 {
		writePage(w, http.StatusBadRequest, "MySync — error", errorBody("That file is not a MySync dedupe backup."))
		return
	}
	if _, err := r.restoreRemovedNodes(userID, backup.Removed); err != nil {
		log.Printf("dedupe restore upload: %v", err)
		writePage(w, http.StatusInternalServerError, "MySync — error", errorBody("Restore failed. Nothing was changed."))
		return
	}
	http.Redirect(w, req, "/account?msg=dedupe-restored", http.StatusSeeOther)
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
