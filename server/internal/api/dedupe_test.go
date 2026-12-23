package api

import (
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
		t.Fatalf("Tier B must never be removed, removed %+v", plan.RemovedNodes)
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
