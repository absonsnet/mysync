package tests_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"mysync-server/internal/models"
)

// Cross-folder dedupe: same-URL copies in different folders or under
// different titles, actionable from the account dedupe page with a
// per-group keep choice (or keep all), through the same backup /
// tombstone / extra-confirm machinery as exact-duplicate dedupe.

func crossFolderTree() []models.BookmarkNode {
	return []models.BookmarkNode{
		wFolder("root", "", "Bookmarks bar", 0),
		wFolder("root2", "", "Other bookmarks", 1),
		wFolder("f-news", "root", "News", 0),
		wFolder("f-reading", "root", "Reading", 1),
		wFolder("f-archive", "root", "Archive", 2),
		wFolder("f-2024", "f-archive", "2024", 0),
		wFolder("f-empty", "root", "Empty", 3),
		wFolder("f-docs", "root", "Docs", 4),
		wFolder("f-guides", "root2", "Guides", 0),
		wBookmark("b-news", "f-news", "Example", "https://example.com/", 0),
		wBookmark("b-reading", "f-reading", "Example (reading)", "https://example.com", 0),
		wBookmark("other", "f-reading", "Other", "https://other.example/", 1),
		wBookmark("b-archive", "f-2024", "Example", "https://EXAMPLE.com:443/", 0),
		wBookmark("d1", "f-docs", "Doc", "https://doc.example/", 0),
		wBookmark("d2", "f-guides", "Doc copy", "https://doc.example", 0),
		wBookmark("u1", "f-news", "U1", "https://u1.example/", 1),
	}
}

func seedCrossFolder(t *testing.T, server *TestServer, email string) (*models.ActivateResponse, *http.Cookie) {
	t.Helper()
	device := makeDevice(t, server, email, "Cross Device", "chrome")
	if status, out := putTree(t, server, device.DeviceToken, 0, crossFolderTree()); status != http.StatusOK {
		t.Fatalf("seed PUT status=%d out=%v", status, out)
	}
	return device, loginWeb(t, server, email)
}

func crossForm(csrf, version string, selections map[string]string) url.Values {
	form := url.Values{"csrf": {csrf}, "version": {version}}
	for name, value := range selections {
		form.Set(name, value)
	}
	return form
}

func TestCrossFolderDedupeEndToEnd(t *testing.T) {
	server := webServer(t)
	defer server.Close()
	defer server.DB.Close()
	device, session := seedCrossFolder(t, server, "cross@example.com")

	// Account page points at the choice, not a report.
	_, _, body := doReq(t, "GET", server.URL+"/account", nil, session)
	if !strings.Contains(body, "choose which copies to keep") {
		t.Errorf("account page does not offer cross-folder choice: %.400q", body)
	}

	// Preview: folder paths, per-group radios with keep-all checked by
	// default (applying without choosing removes nothing), bulk control.
	status, _, body := doReq(t, "GET", server.URL+"/account/dedupe", nil, session)
	if status != http.StatusOK {
		t.Fatalf("preview status=%d", status)
	}
	for _, want := range []string{
		`action="/account/dedupe/cross-folder/apply"`,
		"Bookmarks bar / Archive / 2024",
		"Bookmarks bar / News",
		"Other bookmarks / Guides",
		`name="keep_1" value="keep:b-archive" data-keep-first="1">`,
		`name="keep_1" value="keep:b-news"`,
		`name="keep_1" value="all" checked`,
		"Keep all copies",
		`id="keep-first-all"`,
		"Keep first copy of every group",
		"input[data-keep-first]",
		"remove <strong>3 copies</strong> and 1 folder left empty",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("preview missing %q", want)
		}
	}
	csrf := formCSRF(t, body)

	// CSRF is required exactly like the exact-duplicate apply.
	status, _, _ = doReq(t, "POST", server.URL+"/account/dedupe/cross-folder/apply",
		url.Values{"version": {"1"}, "keep_1": {"keep:b-news"}}, session)
	if status != http.StatusForbidden {
		t.Errorf("cross apply without csrf: status=%d, want 403", status)
	}

	// Keep d1 (doc group 0) and b-news (example group 1, not the first).
	status, header, _ := doReq(t, "POST", server.URL+"/account/dedupe/cross-folder/apply",
		crossForm(csrf, "1", map[string]string{
			"keep_0": "keep:d1",
			"keep_1": "keep:b-news",
		}), session)
	if status != http.StatusSeeOther || header.Get("Location") != "/account?msg=cross-dedupe-done" {
		t.Fatalf("cross apply status=%d location=%q", status, header.Get("Location"))
	}

	view := getTree(t, server, device.DeviceToken)
	ids := nodeIDs(view.Nodes)
	for _, gone := range []string{"d2", "f-guides", "b-reading", "b-archive", "f-2024", "f-archive"} {
		if ids[gone] {
			t.Errorf("node %s survived cross-folder dedupe", gone)
		}
	}
	for _, kept := range []string{"root", "root2", "f-news", "b-news", "f-reading", "other",
		"f-empty", "f-docs", "d1", "u1"} {
		if !ids[kept] {
			t.Errorf("node %s wrongly removed", kept)
		}
	}
	if view.Version != 2 {
		t.Errorf("tree version=%d, want 2 (seed PUT + cross dedupe)", view.Version)
	}
	tomb := map[string]bool{}
	for _, id := range view.Tombstones {
		tomb[id] = true
	}
	for _, gone := range []string{"d2", "f-guides", "b-reading", "b-archive", "f-2024", "f-archive"} {
		if !tomb[gone] {
			t.Errorf("GET tombstones missing %s: %v", gone, view.Tombstones)
		}
	}

	// Backup JSON is listed on the account page and holds every removed
	// node, emptied folders included.
	_, _, body = doReq(t, "GET", server.URL+"/account", nil, session)
	dlRe := regexp.MustCompile(`href="(/account/dedupe/runs/[0-9a-f-]+/download)"`)
	dm := dlRe.FindStringSubmatch(body)
	if dm == nil {
		t.Fatalf("account page lists no dedupe backup: %.400q", body)
	}
	status, _, body = doReq(t, "GET", server.URL+dm[1], nil, session)
	if status != http.StatusOK {
		t.Fatalf("backup download status=%d", status)
	}
	var backup struct {
		Kind         string                `json:"kind"`
		RemovedCount int                   `json:"removed_count"`
		Removed      []models.BookmarkNode `json:"removed"`
	}
	if err := json.Unmarshal([]byte(body), &backup); err != nil {
		t.Fatalf("backup JSON: %v", err)
	}
	if backup.Kind != "cross-folder" || backup.RemovedCount != 6 ||
		!nodeIDs(backup.Removed)["b-archive"] || !nodeIDs(backup.Removed)["f-archive"] {
		t.Errorf("backup = kind %q count %d removed %v", backup.Kind, backup.RemovedCount, backup.Removed)
	}
}

func TestCrossFolderKeepAllRemovesNothing(t *testing.T) {
	server := webServer(t)
	defer server.Close()
	defer server.DB.Close()
	device, session := seedCrossFolder(t, server, "keepall@example.com")

	_, _, body := doReq(t, "GET", server.URL+"/account/dedupe", nil, session)
	status, header, _ := doReq(t, "POST", server.URL+"/account/dedupe/cross-folder/apply",
		crossForm(formCSRF(t, body), "1", map[string]string{
			"keep_0": "all",
			"keep_1": "all",
		}), session)
	if status != http.StatusSeeOther || header.Get("Location") != "/account?msg=cross-dedupe-none" {
		t.Fatalf("keep-all apply status=%d location=%q", status, header.Get("Location"))
	}
	view := getTree(t, server, device.DeviceToken)
	if len(view.Nodes) != 16 || view.Version != 1 || len(view.Tombstones) != 0 {
		t.Errorf("keep-all changed state: %d nodes, version %d, tombstones %v",
			len(view.Nodes), view.Version, view.Tombstones)
	}
	_, _, body = doReq(t, "GET", server.URL+"/account", nil, session)
	if strings.Contains(body, "/account/dedupe/runs/") {
		t.Error("keep-all created a dedupe backup run")
	}
}

func TestCrossFolderForgedAndStaleIDsIgnored(t *testing.T) {
	server := webServer(t)
	defer server.Close()
	defer server.DB.Close()
	device, session := seedCrossFolder(t, server, "forged@example.com")

	_, _, body := doReq(t, "GET", server.URL+"/account/dedupe", nil, session)
	csrf := formCSRF(t, body)

	// Stale preview version: nothing applies, whatever the choices.
	status, header, _ := doReq(t, "POST", server.URL+"/account/dedupe/cross-folder/apply",
		crossForm(csrf, "99", map[string]string{"keep_0": "keep:d1", "keep_1": "keep:b-news"}), session)
	if status != http.StatusSeeOther || header.Get("Location") != "/account/dedupe?msg=changed" {
		t.Fatalf("stale apply status=%d location=%q", status, header.Get("Location"))
	}
	if view := getTree(t, server, device.DeviceToken); len(view.Nodes) != 16 || len(view.Tombstones) != 0 {
		t.Fatalf("stale apply changed state: %d nodes, tombstones %v", len(view.Nodes), view.Tombstones)
	}

	// Forged choices for group 0 (raw id without the keep: prefix), an
	// out-of-range group, and a duplicated field are ignored; the valid
	// group 1 choice still applies and group 0 is untouched.
	form := crossForm(csrf, "1", map[string]string{
		"keep_0":  "d1",
		"keep_1":  "keep:b-news",
		"keep_99": "keep:d1",
	})
	form["keep_2"] = []string{"keep:d1", "keep:d2"}
	status, header, _ = doReq(t, "POST", server.URL+"/account/dedupe/cross-folder/apply", form, session)
	if status != http.StatusSeeOther || header.Get("Location") != "/account?msg=cross-dedupe-done" {
		t.Fatalf("forged+valid apply status=%d location=%q", status, header.Get("Location"))
	}
	view := getTree(t, server, device.DeviceToken)
	ids := nodeIDs(view.Nodes)
	for _, kept := range []string{"d1", "d2", "f-guides", "b-news"} {
		if !ids[kept] {
			t.Errorf("node %s removed by a forged/stale choice", kept)
		}
	}
	for _, gone := range []string{"b-reading", "b-archive", "f-2024", "f-archive"} {
		if ids[gone] {
			t.Errorf("valid group choice did not remove %s", gone)
		}
	}
}

func TestCrossFolderBulkKeepFirst(t *testing.T) {
	server := webServer(t)
	defer server.Close()
	defer server.DB.Close()
	device, session := seedCrossFolder(t, server, "bulk@example.com")

	_, _, body := doReq(t, "GET", server.URL+"/account/dedupe", nil, session)
	// Build the submit exactly as the bulk control leaves the form: the
	// data-keep-first radio of every group checked.
	firstRe := regexp.MustCompile(`name="(keep_\d+)" value="(keep:[^"]+)" data-keep-first="1"`)
	matches := firstRe.FindAllStringSubmatch(body, -1)
	if len(matches) != 2 {
		t.Fatalf("bulk keep-first radios = %d, want 2 (one per group): %v", len(matches), matches)
	}
	selections := map[string]string{}
	for _, m := range matches {
		selections[m[1]] = m[2]
	}
	status, header, _ := doReq(t, "POST", server.URL+"/account/dedupe/cross-folder/apply",
		crossForm(formCSRF(t, body), "1", selections), session)
	if status != http.StatusSeeOther || header.Get("Location") != "/account?msg=cross-dedupe-done" {
		t.Fatalf("bulk apply status=%d location=%q", status, header.Get("Location"))
	}
	ids := nodeIDs(getTree(t, server, device.DeviceToken).Nodes)
	// First copies kept: d1 and b-archive (Archive/2024 sorts first).
	for _, kept := range []string{"d1", "b-archive", "f-archive", "f-2024", "f-news", "f-reading"} {
		if !ids[kept] {
			t.Errorf("bulk keep-first removed kept/first node %s", kept)
		}
	}
	for _, gone := range []string{"d2", "f-guides", "b-news", "b-reading"} {
		if ids[gone] {
			t.Errorf("bulk keep-first left non-first copy %s", gone)
		}
	}
}

func TestCrossFolderMassiveNeedsExtraConfirm(t *testing.T) {
	server := webServer(t)
	defer server.Close()
	defer server.DB.Close()
	email := "crossmassive@example.com"
	device := makeDevice(t, server, email, "Cross Massive", "chrome")

	// 3 folders each holding the same 10 URLs: keeping the first
	// folder's copies removes 20 copies + 2 emptied folders of 34 nodes.
	tree := []models.BookmarkNode{wFolder("root", "", "Bookmarks bar", 0)}
	for f := 0; f < 3; f++ {
		fid := fmt.Sprintf("f%d", f)
		tree = append(tree, wFolder(fid, "root", fmt.Sprintf("Folder %d", f), f))
		for i := 0; i < 10; i++ {
			tree = append(tree, wBookmark(
				fmt.Sprintf("%s-b%d", fid, i), fid,
				fmt.Sprintf("Site %d", i),
				fmt.Sprintf("https://site%d.example/", i), i))
		}
	}
	if status, out := putTree(t, server, device.DeviceToken, 0, tree); status != http.StatusOK {
		t.Fatalf("seed PUT status=%d out=%v", status, out)
	}
	session := loginWeb(t, server, email)

	_, _, body := doReq(t, "GET", server.URL+"/account/dedupe", nil, session)
	for _, want := range []string{
		"remove <strong>20 copies</strong> and 2 folders left empty",
		`name="confirm_massive"`, `name="confirm_text"`,
		`action="/account/dedupe/cross-folder/apply"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("preview missing %q", want)
		}
	}
	csrf := formCSRF(t, body)
	selections := map[string]string{}
	for i := 0; i < 10; i++ {
		selections[fmt.Sprintf("keep_%d", i)] = fmt.Sprintf("keep:f0-b%d", i)
	}

	// Plain submit and checkbox-only submit are both rejected, and the
	// re-rendered preview keeps the choices selected.
	status, _, body := doReq(t, "POST", server.URL+"/account/dedupe/cross-folder/apply",
		crossForm(csrf, "1", selections), session)
	if status != http.StatusUnprocessableEntity {
		t.Errorf("apply without extra confirm: status=%d, want 422", status)
	}
	if !strings.Contains(body, `value="keep:f0-b0" data-keep-first="1" checked`) ||
		!strings.Contains(body, `name="confirm_text"`) {
		t.Error("rejected apply did not re-render choices + confirm fields")
	}
	form := crossForm(csrf, "1", selections)
	form.Set("confirm_massive", "yes")
	status, _, _ = doReq(t, "POST", server.URL+"/account/dedupe/cross-folder/apply", form, session)
	if status != http.StatusUnprocessableEntity {
		t.Errorf("apply checkbox-only: status=%d, want 422", status)
	}
	view := getTree(t, server, device.DeviceToken)
	if len(view.Nodes) != 34 || view.Version != 1 || len(view.Tombstones) != 0 {
		t.Fatalf("rejected cross dedupe changed state: %d nodes, version %d, tombstones %d",
			len(view.Nodes), view.Version, len(view.Tombstones))
	}

	// Full explicit confirmation applies with a backup.
	form.Set("confirm_text", "REMOVE")
	status, header, _ := doReq(t, "POST", server.URL+"/account/dedupe/cross-folder/apply", form, session)
	if status != http.StatusSeeOther || header.Get("Location") != "/account?msg=cross-dedupe-done" {
		t.Fatalf("confirmed apply status=%d location=%q", status, header.Get("Location"))
	}
	view = getTree(t, server, device.DeviceToken)
	if len(view.Nodes) != 12 || len(view.Tombstones) != 22 {
		t.Errorf("survivors %d tombstones %d, want 12/22", len(view.Nodes), len(view.Tombstones))
	}
	ids := nodeIDs(view.Nodes)
	for _, kept := range []string{"root", "f0", "f0-b0", "f0-b9"} {
		if !ids[kept] {
			t.Errorf("survivor %s missing", kept)
		}
	}
	for _, gone := range []string{"f1", "f2", "f1-b0", "f2-b9"} {
		if ids[gone] {
			t.Errorf("node %s survived confirmed cross dedupe", gone)
		}
	}
	_, _, acctBody := doReq(t, "GET", server.URL+"/account", nil, session)
	dlRe := regexp.MustCompile(`href="(/account/dedupe/runs/[0-9a-f-]+/download)"`)
	dm := dlRe.FindStringSubmatch(acctBody)
	if dm == nil {
		t.Fatalf("account page lists no dedupe backup")
	}
	status, _, body = doReq(t, "GET", server.URL+dm[1], nil, session)
	if status != http.StatusOK {
		t.Fatalf("backup download status=%d", status)
	}
	var backup struct {
		Kind         string                `json:"kind"`
		RemovedCount int                   `json:"removed_count"`
		Removed      []models.BookmarkNode `json:"removed"`
	}
	if err := json.Unmarshal([]byte(body), &backup); err != nil {
		t.Fatalf("backup JSON: %v", err)
	}
	if backup.Kind != "cross-folder" || backup.RemovedCount != 22 || len(backup.Removed) != 22 {
		t.Errorf("backup kind=%q count=%d len=%d, want cross-folder/22/22",
			backup.Kind, backup.RemovedCount, len(backup.Removed))
	}
}
