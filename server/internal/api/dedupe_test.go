package api

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"mysync-server/internal/models"
)

func strptr(s string) *string { return &s }

func folder(id, parent, title string, pos int) models.BookmarkNode {
	n := models.BookmarkNode{ID: id, Title: title, Position: pos}
	if parent != "" {
		n.ParentID = strptr(parent)
	}
	return n
}

func bookmark(id, parent, title, url string, pos int) models.BookmarkNode {
	n := folder(id, parent, title, pos)
	n.URL = strptr(url)
	return n
}

func TestNormalizeBookmarkURL(t *testing.T) {
	cases := []struct{ in, want string }{
		{"http://EXAMPLE.com/", "http://example.com"},
		{"http://example.com", "http://example.com"},
		{"http://example.com:80/a", "http://example.com/a"},
		{"https://Example.COM:443/a/B?x=1#frag", "https://example.com/a/B?x=1#frag"},
		{"https://example.com:8443/a", "https://example.com:8443/a"},
		{"http://example.com/a/", "http://example.com/a/"},
		{"  https://example.com/  ", "https://example.com"},
	}
	for _, c := range cases {
		if got := normalizeBookmarkURL(c.in); got != c.want {
			t.Errorf("normalizeBookmarkURL(%q) = %q, want %q", c.in, got, c.want)
		}
	}
	// Path case and query stay significant.
	if normalizeBookmarkURL("https://example.com/A") == normalizeBookmarkURL("https://example.com/a") {
		t.Error("path case must remain significant")
	}
	if normalizeBookmarkURL("https://example.com/?a=1") == normalizeBookmarkURL("https://example.com/?a=2") {
		t.Error("query must remain significant")
	}
}

func TestPlanDedupeTierABookmarks(t *testing.T) {
	nodes := []models.BookmarkNode{
		folder("root", "", "Bookmarks bar", 0),
		folder("f1", "root", "News", 0),
		bookmark("b1", "f1", "Example", "http://EXAMPLE.com:80/", 2),
		bookmark("b2", "f1", "Example", "http://example.com", 1),
		bookmark("b3", "f1", "Other", "https://other.example/", 3),
	}
	plan := planDedupe(nodes)
	if len(plan.RemovedNodes) != 1 {
		t.Fatalf("removed %d nodes, want 1: %+v", len(plan.RemovedNodes), plan.RemovedNodes)
	}
	// Survivor is the lowest position (b2 at 1), so b1 goes.
	if plan.RemovedNodes[0].ID != "b1" {
		t.Errorf("removed %q, want b1 (lowest position survives)", plan.RemovedNodes[0].ID)
	}
	if len(plan.TierB) != 0 {
		t.Errorf("TierB = %+v, want none after Tier A", plan.TierB)
	}
	if plan.NeedsExtraConfirm {
		t.Error("plan must not need extra confirm")
	}
}

func TestPlanDedupeTierBOnly(t *testing.T) {
	nodes := []models.BookmarkNode{
		folder("root", "", "Bookmarks bar", 0),
		folder("f1", "root", "News", 0),
		folder("f2", "root", "Reading", 1),
		bookmark("b1", "f1", "Example", "https://example.com/", 0),
		bookmark("b2", "f2", "Example", "https://example.com", 0),         // different folder
		bookmark("b3", "f1", "Example (copy)", "https://example.com/", 1), // different title
	}
	plan := planDedupe(nodes)
	if len(plan.RemovedNodes) != 0 {
		t.Fatalf("Tier B must never be removed by the exact plan, removed %+v", plan.RemovedNodes)
	}
	if len(plan.TierB) != 1 || len(plan.TierB[0].Nodes) != 3 {
		t.Fatalf("TierB = %+v, want one group of 3", plan.TierB)
	}
}

func TestPlanDedupeIdenticalFoldersRecursive(t *testing.T) {
	nodes := []models.BookmarkNode{
		folder("root", "", "Bookmarks bar", 0),
		folder("g1", "root", "Recipes", 0),
		folder("g1-sub", "g1", "Vegan", 0),
		bookmark("g1-b", "g1-sub", "Soup", "https://soup.example/", 0),
		folder("g2", "root", "Recipes", 1),
		folder("g2-sub", "g2", "Vegan", 0),
		bookmark("g2-b", "g2-sub", "Soup", "https://soup.example/", 0),
		// Same title, different contents: must survive.
		folder("g3", "root", "Recipes", 2),
		bookmark("g3-b", "g3", "Salad", "https://salad.example/", 0),
	}
	plan := planDedupe(nodes)
	for _, id := range []string{"g2", "g2-sub", "g2-b"} {
		if !plan.RemovedIDs[id] {
			t.Errorf("%s should be removed with the duplicate folder subtree", id)
		}
	}
	for _, id := range []string{"root", "g1", "g1-sub", "g1-b", "g3", "g3-b"} {
		if plan.RemovedIDs[id] {
			t.Errorf("%s must survive", id)
		}
	}
	if len(plan.Groups) != 1 || plan.Groups[0].Kind != "folder" {
		t.Errorf("groups = %+v, want one folder group", plan.Groups)
	}
}

func TestPlanDedupeRootsUntouched(t *testing.T) {
	// Two identical root folders: roots are never merged, and their
	// children sit in different parents so they are Tier B only.
	nodes := []models.BookmarkNode{
		folder("root1", "", "Bookmarks bar", 0),
		bookmark("b1", "root1", "Example", "https://example.com/", 0),
		folder("root2", "", "Bookmarks bar", 1),
		bookmark("b2", "root2", "Example", "https://example.com/", 0),
		// A bookmark at the top level is a root too.
		bookmark("b3", "", "Example", "https://example.com/", 2),
		bookmark("b4", "", "Example", "https://example.com/", 3),
	}
	plan := planDedupe(nodes)
	if len(plan.RemovedNodes) != 0 {
		t.Fatalf("roots must never be removed, removed %+v", plan.RemovedNodes)
	}
}

func TestPlanDedupeNeedsExtraConfirmOverHalf(t *testing.T) {
	nodes := []models.BookmarkNode{
		folder("root", "", "Bookmarks bar", 0),
		folder("f1", "root", "Dupes", 0),
	}
	for i := 0; i < 10; i++ {
		nodes = append(nodes, bookmark(
			"b"+string(rune('a'+i)), "f1", "Example", "https://example.com/", i))
	}
	plan := planDedupe(nodes)
	if len(plan.RemovedNodes) != 9 {
		t.Fatalf("removed %d, want 9", len(plan.RemovedNodes))
	}
	if !plan.NeedsExtraConfirm {
		t.Error("removing 9 of 12 nodes must need extra confirm")
	}
}

func TestStripTombstonedDescendants(t *testing.T) {
	nodes := []models.BookmarkNode{
		folder("root", "", "Bookmarks bar", 0),
		folder("gone", "root", "Gone", 0),
		bookmark("gone-kid", "gone", "Kid", "https://kid.example/", 0),
		bookmark("orphan-of-gone", "missing-gone", "Orphan", "https://o.example/", 1),
		bookmark("kept", "root", "Kept", "https://kept.example/", 2),
	}
	kept, stripped := stripTombstoned(nodes, map[string]bool{"gone": true, "missing-gone": true})
	if stripped != 3 {
		t.Fatalf("stripped %d, want 3", stripped)
	}
	if len(kept) != 2 || kept[0].ID != "root" || kept[1].ID != "kept" {
		t.Errorf("kept = %+v", kept)
	}
}

func TestPlanDedupeFolderMergeAfterBookmarkDedupe(t *testing.T) {
	// Folders differ only by a duplicate bookmark inside one of them:
	// pass 1 removes the duplicate, pass 2 merges the now-identical
	// folders.
	nodes := []models.BookmarkNode{
		folder("root", "", "Bookmarks bar", 0),
		folder("f1", "root", "News", 0),
		bookmark("f1-b1", "f1", "Example", "https://example.com/", 0),
		bookmark("f1-b2", "f1", "Example", "https://example.com/", 1),
		folder("f2", "root", "News", 1),
		bookmark("f2-b1", "f2", "Example", "https://example.com/", 0),
		bookmark("u1", "root", "U1", "https://u1.example/", 2),
		bookmark("u2", "root", "U2", "https://u2.example/", 3),
	}
	plan := planDedupe(nodes)
	for _, id := range []string{"f1-b2", "f2", "f2-b1"} {
		if !plan.RemovedIDs[id] {
			t.Errorf("%s should be removed", id)
		}
	}
	for _, id := range []string{"root", "f1", "f1-b1", "u1", "u2"} {
		if plan.RemovedIDs[id] {
			t.Errorf("%s must survive", id)
		}
	}
}

func TestPlanDedupeMassiveFolderDuplicationCounting(t *testing.T) {
	// One folder subtree (folder + subfolder + 3 bookmarks = 5 nodes)
	// duplicated 27 times under the root, plus root itself.
	// Total = 1 + 27*5 = 136; survivors = 1 + 5 = 6; removed = 130.
	nodes := []models.BookmarkNode{folder("root", "", "Bookmarks bar", 0)}
	for c := 0; c < 27; c++ {
		p := "c" + itoa(c) + "-"
		nodes = append(nodes,
			folder(p+"f", "root", "News", c),
			folder(p+"sub", p+"f", "Tech", 0),
			bookmark(p+"b1", p+"sub", "A", "https://a.example/", 0),
			bookmark(p+"b2", p+"sub", "B", "https://b.example/", 1),
			bookmark(p+"b3", p+"f", "C", "https://c.example/", 1),
		)
	}
	plan := planDedupe(nodes)
	if plan.TotalNodes != 136 {
		t.Fatalf("total %d, want 136", plan.TotalNodes)
	}
	if len(plan.RemovedNodes) != 130 {
		t.Errorf("removed %d, want exactly 130 (no double-count of nested descendants)", len(plan.RemovedNodes))
	}
	if len(plan.RemovedIDs) != len(plan.RemovedNodes) {
		t.Errorf("removed IDs %d != removed nodes %d (duplicate entries)", len(plan.RemovedIDs), len(plan.RemovedNodes))
	}
	survivors := plan.TotalNodes - len(plan.RemovedNodes)
	if survivors != 6 {
		t.Errorf("survivors %d, want 6", survivors)
	}
	if !plan.NeedsExtraConfirm {
		t.Error("removing 130 of 136 must need extra confirm")
	}
	for _, id := range []string{"root", "c0-f", "c0-sub", "c0-b1", "c0-b2", "c0-b3"} {
		if plan.RemovedIDs[id] {
			t.Errorf("survivor %s wrongly removed", id)
		}
	}
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	s := ""
	for i > 0 {
		s = string(rune('0'+i%10)) + s
		i /= 10
	}
	return s
}

// crossTree is a tree with two Tier B groups and folder shapes that
// exercise empty-folder cleanup:
//
//	root
//	├─ News            (b-news: Example)
//	├─ Reading         (b-reading: Example, other: Other)
//	├─ Archive/2024    (b-archive: Example)   -> both folders empty out
//	├─ Empty           (pre-existing empty, must survive)
//	└─ Docs            (d1: Doc)  +  root2/Guides (d2: Doc)
func crossTree() []models.BookmarkNode {
	return []models.BookmarkNode{
		folder("root", "", "Bookmarks bar", 0),
		folder("root2", "", "Other bookmarks", 1),
		folder("f-news", "root", "News", 0),
		folder("f-reading", "root", "Reading", 1),
		folder("f-archive", "root", "Archive", 2),
		folder("f-2024", "f-archive", "2024", 0),
		folder("f-empty", "root", "Empty", 3),
		folder("f-docs", "root", "Docs", 4),
		folder("f-guides", "root2", "Guides", 0),
		bookmark("b-news", "f-news", "Example", "https://example.com/", 0),
		bookmark("b-reading", "f-reading", "Example (reading)", "https://example.com", 0),
		bookmark("other", "f-reading", "Other", "https://other.example/", 1),
		bookmark("b-archive", "f-2024", "Example", "https://EXAMPLE.com:443/", 0),
		bookmark("d1", "f-docs", "Doc", "https://doc.example/", 0),
		bookmark("d2", "f-guides", "Doc copy", "https://doc.example", 0),
		bookmark("u1", "f-news", "U1", "https://u1.example/", 1),
	}
}

func TestTierBFolderPathsAndOrder(t *testing.T) {
	plan := planDedupe(crossTree())
	if len(plan.TierB) != 2 {
		t.Fatalf("TierB groups = %d, want 2: %+v", len(plan.TierB), plan.TierB)
	}
	// Groups sorted by normalised URL: doc.example before example.com.
	example := plan.TierB[1]
	if example.URL != "https://example.com" || len(example.Nodes) != 3 {
		t.Fatalf("example group = %+v", example)
	}
	// Copies sorted by folder path: Archive/2024, News, Reading.
	wantIDs := []string{"b-archive", "b-news", "b-reading"}
	wantPaths := []string{
		"Bookmarks bar / Archive / 2024",
		"Bookmarks bar / News",
		"Bookmarks bar / Reading",
	}
	for i := range wantIDs {
		if example.Nodes[i].ID != wantIDs[i] || example.Nodes[i].FolderPath != wantPaths[i] {
			t.Errorf("copy %d = %q in %q, want %q in %q",
				i, example.Nodes[i].ID, example.Nodes[i].FolderPath, wantIDs[i], wantPaths[i])
		}
	}
}

func TestPlanCrossFolderRemovalAndEmptyFolderCleanup(t *testing.T) {
	nodes := crossTree()
	plan := planDedupe(nodes)
	// Group 0 = doc.example (keep d1), group 1 = example.com (keep b-news).
	cross := planCrossFolderRemoval(nodes, plan, map[int]string{0: "d1", 1: "b-news"})
	for _, id := range []string{"d2", "f-guides", "b-reading", "b-archive", "f-2024", "f-archive"} {
		if !cross.RemovedIDs[id] {
			t.Errorf("%s should be removed", id)
		}
	}
	for _, id := range []string{"root", "root2", "f-news", "b-news", "f-reading", "other",
		"f-empty", "f-docs", "d1", "u1"} {
		if cross.RemovedIDs[id] {
			t.Errorf("%s must survive (root, kept copy, non-empty or pre-existing empty folder)", id)
		}
	}
	if cross.Bookmarks != 3 || cross.EmptyFolders != 3 {
		t.Errorf("bookmarks=%d emptyFolders=%d, want 3/3", cross.Bookmarks, cross.EmptyFolders)
	}
	if len(cross.RemovedNodes) != 6 || len(cross.RemovedIDs) != 6 {
		t.Errorf("removed %d nodes / %d ids, want 6/6", len(cross.RemovedNodes), len(cross.RemovedIDs))
	}
	if cross.NeedsExtraConfirm {
		t.Error("removing 6 of 16 must not need extra confirm")
	}
}

func TestPlanCrossFolderKeepAllForgedAndStaleIgnored(t *testing.T) {
	nodes := crossTree()
	plan := planDedupe(nodes)

	// Keep-all in every group removes nothing.
	cross := planCrossFolderRemoval(nodes, plan,
		map[int]string{0: keepAllSelection, 1: keepAllSelection})
	if len(cross.RemovedNodes) != 0 {
		t.Errorf("keep-all removed %+v", cross.RemovedNodes)
	}

	// No selections at all (e.g. groups beyond the preview cap) removes nothing.
	if cross := planCrossFolderRemoval(nodes, plan, nil); len(cross.RemovedNodes) != 0 {
		t.Errorf("no selections removed %+v", cross.RemovedNodes)
	}

	// Forged keep id, a keep id from the other group, a non-Tier-B node
	// id, and an out-of-range group index are all ignored; the one valid
	// group still applies.
	cross = planCrossFolderRemoval(nodes, plan, map[int]string{
		0: "does-not-exist",
		1: "b-news",
		7: "d1",
	})
	if cross.RemovedIDs["d1"] || cross.RemovedIDs["d2"] {
		t.Error("forged keep id must not remove the doc group")
	}
	if !cross.RemovedIDs["b-reading"] || !cross.RemovedIDs["b-archive"] || cross.RemovedIDs["b-news"] {
		t.Errorf("valid group not applied alongside forged one: %v", cross.RemovedIDs)
	}
	cross = planCrossFolderRemoval(nodes, plan, map[int]string{0: "b-news", 1: "other"})
	if len(cross.RemovedNodes) != 0 {
		t.Errorf("cross-group / non-Tier-B keep ids removed %+v", cross.RemovedNodes)
	}
}

func TestPlanCrossFolderBulkKeepFirst(t *testing.T) {
	nodes := crossTree()
	plan := planDedupe(nodes)
	selections := defaultCrossSelections(plan, dedupeListCap)
	// First copy per group by folder path: d1 (Bookmarks bar / Docs
	// before Other bookmarks / Guides), b-archive (Archive/2024 first).
	if selections[0] != "d1" || selections[1] != "b-archive" {
		t.Fatalf("default selections = %v, want keep d1 + b-archive", selections)
	}
	cross := planCrossFolderRemoval(nodes, plan, selections)
	for _, id := range []string{"d2", "f-guides", "b-news", "b-reading"} {
		if !cross.RemovedIDs[id] {
			t.Errorf("bulk keep-first should remove %s", id)
		}
	}
	// f-news still holds u1 and f-reading still holds other, so neither
	// folder is cleaned up; the kept archive folders stay.
	for _, id := range []string{"d1", "b-archive", "f-archive", "f-2024", "f-news", "f-reading", "root", "root2"} {
		if cross.RemovedIDs[id] {
			t.Errorf("bulk keep-first must keep %s", id)
		}
	}
}

func TestPlanCrossFolderNeedsExtraConfirmOverHalf(t *testing.T) {
	// 3 folders each holding the same 10 URLs: keeping one folder's
	// copies removes 20 bookmarks + 2 emptied folders of 34 nodes.
	nodes := []models.BookmarkNode{folder("root", "", "Bookmarks bar", 0)}
	for f := 0; f < 3; f++ {
		fid := "f" + itoa(f)
		nodes = append(nodes, folder(fid, "root", "Folder "+itoa(f), f))
		for i := 0; i < 10; i++ {
			nodes = append(nodes, bookmark(
				fid+"-b"+itoa(i), fid, "Site "+itoa(i),
				"https://site"+itoa(i)+".example/", i))
		}
	}
	plan := planDedupe(nodes)
	if len(plan.TierB) != 10 {
		t.Fatalf("TierB groups = %d, want 10", len(plan.TierB))
	}
	cross := planCrossFolderRemoval(nodes, plan, defaultCrossSelections(plan, dedupeListCap))
	if len(cross.RemovedNodes) != 22 {
		t.Errorf("removed %d, want 22 (20 copies + 2 emptied folders)", len(cross.RemovedNodes))
	}
	if !cross.NeedsExtraConfirm {
		t.Error("removing 22 of 34 must need extra confirm")
	}
}

func TestParseAndLimitCrossSelections(t *testing.T) {
	form := url.Values{
		"keep_0":    {"keep:b1"},
		"keep_1":    {"all"},
		"keep_2":    {"b2"},                 // missing keep: prefix
		"keep_3":    {"keep:b3", "keep:b4"}, // duplicated field
		"keep_x":    {"keep:b5"},            // unparseable index
		"keep_-1":   {"keep:b6"},            // negative index
		"keep_150":  {"keep:b7"},            // beyond the preview cap
		"unrelated": {"keep:b8"},
	}
	req, err := http.NewRequest("POST", "/account/dedupe/cross-folder/apply",
		strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	selections := limitCrossSelections(parseCrossSelections(req), dedupeListCap)
	if len(selections) != 2 || selections[0] != "b1" || selections[1] != keepAllSelection {
		t.Errorf("selections = %v, want only keep_0=b1 and keep_1=all", selections)
	}
}

func TestValidateBookmarkNodesDepthCap(t *testing.T) {
	// Deep chain: must reject fast (linear), not walk O(n^2).
	var nodes []models.BookmarkNode
	parent := ""
	for i := 0; i < 5000; i++ {
		id := fmt.Sprintf("n%d", i)
		n := models.BookmarkNode{ID: id, Title: "f"}
		if parent != "" {
			p := parent
			n.ParentID = &p
		}
		nodes = append(nodes, n)
		parent = id
	}
	if _, _, errMsg := validateBookmarkNodes(nodes); errMsg == "" {
		t.Fatal("deep chain accepted, want depth rejection")
	}
	// Shallow tree still validates.
	url := "https://example.com/"
	shallow := []models.BookmarkNode{
		{ID: "root", Title: "root"},
		{ID: "leaf", Title: "leaf", ParentID: strptr("root"), URL: &url},
	}
	if _, _, errMsg := validateBookmarkNodes(shallow); errMsg != "" {
		t.Fatalf("shallow tree rejected: %s", errMsg)
	}
}

func TestDedupeIdempotentDistinctSurviveRepeatedRuns(t *testing.T) {
	nodes := []models.BookmarkNode{
		folder("mysync-root-toolbar", "", "Toolbar", 0),
		folder("mysync-root-other", "", "Other", 1),
		folder("f1", "mysync-root-toolbar", "News", 0),
		folder("f2", "mysync-root-other", "Reading", 0),
		bookmark("b1", "f1", "Example", "https://example.com/", 0),
		bookmark("b2", "f1", "Example", "https://example.com", 1), // exact dup
		bookmark("b3", "f1", "Example A", "https://example.com/a", 2),
		bookmark("b4", "f1", "Example B", "https://example.com/b", 3),
		bookmark("b5", "f2", "Example", "https://example.com/", 0), // Tier B
		bookmark("b6", "f1", "Query 1", "https://example.com/?q=1", 4),
		bookmark("b7", "f1", "Query 2", "https://example.com/?q=2", 5),
	}
	plan := planDedupe(nodes)
	if len(plan.RemovedNodes) != 1 || plan.RemovedNodes[0].ID != "b2" {
		t.Fatalf("first plan removed %+v, want only b2", plan.RemovedNodes)
	}
	var survivors []models.BookmarkNode
	for _, n := range nodes {
		if !plan.RemovedIDs[n.ID] {
			survivors = append(survivors, n)
		}
	}
	// Second and third runs find zero exact duplicates; distinct
	// bookmarks (different path/query/folder) all survive.
	for run := 2; run <= 3; run++ {
		again := planDedupe(survivors)
		if len(again.RemovedNodes) != 0 {
			t.Fatalf("run %d removed %+v, want zero (idempotent)", run, again.RemovedNodes)
		}
	}
	if len(survivors) != len(nodes)-1 {
		t.Fatalf("survivors %d, want %d", len(survivors), len(nodes)-1)
	}
}

func TestStripReintroducedExactDuplicates(t *testing.T) {
	nodes := []models.BookmarkNode{
		folder("mysync-root-toolbar", "", "Toolbar", 0),
		bookmark("b1", "mysync-root-toolbar", "Example", "https://example.com/", 0),
		bookmark("b9", "mysync-root-toolbar", "Example", "https://example.com", 1), // new id reintroduction
		bookmark("b3", "mysync-root-toolbar", "Other", "https://other.example/", 2),
	}
	kept, stripped := stripReintroducedExactDuplicates(nodes, map[string]bool{
		"mysync-root-toolbar": true, "b1": true, "b3": true,
	})
	if len(stripped) != 1 || stripped[0] != "b9" {
		t.Fatalf("stripped %v, want [b9]", stripped)
	}
	if len(kept) != 3 {
		t.Fatalf("kept %d, want 3", len(kept))
	}
	// All copies new: intentional duplicates created together survive.
	_, stripped = stripReintroducedExactDuplicates(nodes, map[string]bool{})
	if len(stripped) != 0 {
		t.Fatalf("all-new stripped %v, want none", stripped)
	}
	// Both copies already server-side: pre-existing duplicates survive.
	_, stripped = stripReintroducedExactDuplicates(nodes, map[string]bool{
		"mysync-root-toolbar": true, "b1": true, "b9": true, "b3": true,
	})
	if len(stripped) != 0 {
		t.Fatalf("pre-existing stripped %v, want none", stripped)
	}
}

func TestCrossFolderApplyAllBeyondCap(t *testing.T) {
	nodes := []models.BookmarkNode{
		folder("mysync-root-toolbar", "", "Toolbar", 0),
		folder("mysync-root-other", "", "Other", 1),
	}
	for i := 0; i < 150; i++ {
		u := fmt.Sprintf("https://example.com/%d", i)
		nodes = append(nodes,
			bookmark(fmt.Sprintf("a%d", i), "mysync-root-toolbar", "T", u, i),
			bookmark(fmt.Sprintf("b%d", i), "mysync-root-other", "T", u, i))
	}
	plan := planDedupe(nodes)
	if len(plan.TierB) != 150 {
		t.Fatalf("TierB %d, want 150", len(plan.TierB))
	}
	cross := planCrossFolderRemoval(nodes, plan, defaultCrossSelections(plan, len(plan.TierB)))
	if cross.Bookmarks != 150 {
		t.Fatalf("apply-all removed %d copies, want 150 (one per group)", cross.Bookmarks)
	}
}
