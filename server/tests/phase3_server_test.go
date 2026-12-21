package tests_test

// Phase 3 server tests: destructive-write floors, caps, URL scheme
// allowlist, quota prune integrity, history keyset pagination, visits /
// sessions query fixes, privacy headers, token cleanup and rotation.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"mysync-server/internal/config"
	"mysync-server/internal/models"
)

func p3Server(t *testing.T) *TestServer {
	t.Helper()
	return setupTestServerWith(t, func(cfg *config.Config) {
		cfg.DevMode = true
		cfg.RateLimitPerMinute = 100000
		cfg.MaxBodyBytes = 64 * 1024 * 1024
	})
}

func p3IDs(t *testing.T, server *TestServer, email string) (userID, deviceID string) {
	t.Helper()
	err := server.DB.QueryRow(
		`SELECT u.id, d.id FROM users u JOIN devices d ON d.user_id = u.id
		 WHERE u.email = ? ORDER BY d.created_at DESC LIMIT 1`, email,
	).Scan(&userID, &deviceID)
	if err != nil {
		t.Fatalf("lookup ids for %s: %v", email, err)
	}
	return userID, deviceID
}

func p3Post(t *testing.T, server *TestServer, path, token string, payload any) (int, []byte) {
	t.Helper()
	buf, _ := json.Marshal(payload)
	return authedRequest(t, "POST", server.URL+path, token, buf)
}

func p3Snapshot(t *testing.T, server *TestServer, token string, payload map[string]any) (int, models.SnapshotResponse, []byte) {
	t.Helper()
	status, body := p3Post(t, server, "/tabs/snapshot", token, payload)
	var out models.SnapshotResponse
	_ = json.Unmarshal(body, &out)
	return status, out, body
}

func p3Tab(url string) map[string]any {
	return map[string]any{"url": url, "title": "t", "window_id": 1, "last_active_at": time.Now().UTC()}
}

func p3CurrentTabURLs(t *testing.T, server *TestServer, token string) []string {
	t.Helper()
	status, body := authedRequest(t, "GET", server.URL+"/tabs/current", token, nil)
	if status != http.StatusOK {
		t.Fatalf("GET /tabs/current: %d %s", status, body)
	}
	var out models.TabsCurrentResponse
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("decode current: %v", err)
	}
	var urls []string
	for _, d := range out.Devices {
		for _, tab := range d.Tabs {
			urls = append(urls, tab.URL)
		}
	}
	return urls
}

func TestPhase3SnapshotEmptyFloorAndSchemeSkip(t *testing.T) {
	server := p3Server(t)
	defer server.Close()
	defer server.DB.Close()
	_, token := activateDevMode(t, server, "snap@example.com")

	status, _, body := p3Snapshot(t, server, token, map[string]any{
		"version": 1, "tabs": []map[string]any{p3Tab("https://keep.example/")},
	})
	if status != http.StatusOK {
		t.Fatalf("initial snapshot: %d %s", status, body)
	}

	// Empty without allow_empty: rejected, stored tabs untouched.
	status, _, _ = p3Snapshot(t, server, token, map[string]any{
		"version": 2, "tabs": []map[string]any{},
	})
	if status != http.StatusBadRequest {
		t.Fatalf("empty snapshot status=%d, want 400", status)
	}
	if urls := p3CurrentTabURLs(t, server, token); len(urls) != 1 {
		t.Fatalf("tabs after rejected empty snapshot: %v", urls)
	}

	// All-unstoreable tabs are an empty set in effect: same floor.
	status, _, _ = p3Snapshot(t, server, token, map[string]any{
		"version": 3, "tabs": []map[string]any{p3Tab("javascript:alert(1)"), p3Tab("data:text/html,x")},
	})
	if status != http.StatusBadRequest {
		t.Fatalf("all-javascript snapshot status=%d, want 400", status)
	}

	// Mixed: https stored, javascript:/view-source: skipped and counted.
	status, resp, body := p3Snapshot(t, server, token, map[string]any{
		"version": 4,
		"tabs": []map[string]any{
			p3Tab("https://ok.example/"), p3Tab("javascript:alert(1)"), p3Tab("view-source:https://ok.example/"),
		},
	})
	if status != http.StatusOK {
		t.Fatalf("mixed snapshot: %d %s", status, body)
	}
	if resp.SkippedTabs != 2 {
		t.Errorf("skipped_tabs=%d, want 2", resp.SkippedTabs)
	}
	if urls := p3CurrentTabURLs(t, server, token); len(urls) != 1 || urls[0] != "https://ok.example/" {
		t.Fatalf("stored urls=%v", urls)
	}

	// Intentional clear with allow_empty.
	status, _, body = p3Snapshot(t, server, token, map[string]any{
		"version": 5, "tabs": []map[string]any{}, "allow_empty": true,
	})
	if status != http.StatusOK {
		t.Fatalf("allow_empty snapshot: %d %s", status, body)
	}
	if urls := p3CurrentTabURLs(t, server, token); len(urls) != 0 {
		t.Fatalf("tabs after allow_empty clear: %v", urls)
	}
}

func TestPhase3SnapshotBaseVersionSemantics(t *testing.T) {
	server := p3Server(t)
	defer server.Close()
	defer server.DB.Close()
	_, token := activateDevMode(t, server, "base@example.com")

	// Legacy v1.2.0 popup/options path: no base_version at all. Must work
	// even though the server version is non-zero after the first upload.
	status, first, body := p3Snapshot(t, server, token, map[string]any{
		"version": 1, "tabs": []map[string]any{p3Tab("https://a.example/")},
	})
	if status != http.StatusOK {
		t.Fatalf("first snapshot: %d %s", status, body)
	}
	status, _, body = p3Snapshot(t, server, token, map[string]any{
		"version": 2, "tabs": []map[string]any{p3Tab("https://b.example/")},
	})
	if status != http.StatusOK {
		t.Fatalf("legacy omitted base_version snapshot: %d %s", status, body)
	}

	// Explicit base_version 0 against a non-empty server is a stale claim.
	status, _, _ = p3Snapshot(t, server, token, map[string]any{
		"version": 3, "base_version": 0, "tabs": []map[string]any{p3Tab("https://c.example/")},
	})
	if status != http.StatusConflict {
		t.Fatalf("explicit base_version=0 status=%d, want 409", status)
	}

	// /tabs/current carries the exact server_version for a retry.
	status, body = authedRequest(t, "GET", server.URL+"/tabs/current", token, nil)
	if status != http.StatusOK {
		t.Fatalf("current: %d %s", status, body)
	}
	var cur models.TabsCurrentResponse
	if err := json.Unmarshal(body, &cur); err != nil {
		t.Fatal(err)
	}
	if cur.ServerVersion <= first.ServerVersion {
		t.Fatalf("server_version=%d, want > %d", cur.ServerVersion, first.ServerVersion)
	}
	status, _, body = p3Snapshot(t, server, token, map[string]any{
		"version": 4, "base_version": cur.ServerVersion, "tabs": []map[string]any{p3Tab("https://d.example/")},
	})
	if status != http.StatusOK {
		t.Fatalf("snapshot with correct base_version: %d %s", status, body)
	}

	// Invalid since is a 400, not a silent full pull.
	status, _ = authedRequest(t, "GET", server.URL+"/tabs/current?since=abc", token, nil)
	if status != http.StatusBadRequest {
		t.Fatalf("since=abc status=%d, want 400", status)
	}
	status, _ = authedRequest(t, "GET", server.URL+"/tabs/current?since=-1", token, nil)
	if status != http.StatusBadRequest {
		t.Fatalf("since=-1 status=%d, want 400", status)
	}
}

func TestPhase3SnapshotCapsAndFieldLimits(t *testing.T) {
	server := p3Server(t)
	defer server.Close()
	defer server.DB.Close()
	_, token := activateDevMode(t, server, "caps@example.com")

	tabs := make([]map[string]any, 10001)
	for i := range tabs {
		tabs[i] = p3Tab("https://e.example/")
	}
	status, _, _ := p3Snapshot(t, server, token, map[string]any{"version": 1, "tabs": tabs})
	if status != http.StatusRequestEntityTooLarge {
		t.Fatalf("10001 tabs status=%d, want 413", status)
	}

	// Title truncated, data: favicon dropped, over-long URL skipped.
	longTitle := strings.Repeat("x", 5000)
	status, resp, body := p3Snapshot(t, server, token, map[string]any{
		"version": 2,
		"tabs": []map[string]any{
			{"url": "https://ok.example/", "title": longTitle, "favicon_url": "data:image/png;base64,AAAA",
				"window_id": 1, "last_active_at": time.Now().UTC()},
			p3Tab("https://ok.example/" + strings.Repeat("a", 20000)),
		},
	})
	if status != http.StatusOK {
		t.Fatalf("field-cap snapshot: %d %s", status, body)
	}
	if resp.SkippedTabs != 1 {
		t.Errorf("skipped_tabs=%d, want 1 (over-long URL)", resp.SkippedTabs)
	}
	status, body = authedRequest(t, "GET", server.URL+"/tabs/current", token, nil)
	var cur models.TabsCurrentResponse
	if err := json.Unmarshal(body, &cur); err != nil || len(cur.Devices) == 0 || len(cur.Devices[0].Tabs) != 1 {
		t.Fatalf("current after field caps: %d %s err=%v", status, body, err)
	}
	got := cur.Devices[0].Tabs[0]
	if len([]rune(got.Title)) != 4096 {
		t.Errorf("title runes=%d, want 4096", len([]rune(got.Title)))
	}
	if got.FaviconURL != "" {
		t.Errorf("data: favicon stored: %q", got.FaviconURL)
	}
}

func p3PutBookmarks(t *testing.T, server *TestServer, token string, payload map[string]any) (int, []byte) {
	t.Helper()
	buf, _ := json.Marshal(payload)
	return authedRequest(t, "PUT", server.URL+"/bookmarks", token, buf)
}

func p3BookmarkNodes(t *testing.T, server *TestServer, token string) models.BookmarksResponse {
	t.Helper()
	status, body := authedRequest(t, "GET", server.URL+"/bookmarks", token, nil)
	if status != http.StatusOK {
		t.Fatalf("GET /bookmarks: %d %s", status, body)
	}
	var out models.BookmarksResponse
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestPhase3BookmarkEmptyFloorAndBaseRequired(t *testing.T) {
	server := p3Server(t)
	defer server.Close()
	defer server.DB.Close()
	_, token := activateDevMode(t, server, "bm@example.com")

	tree := []map[string]any{
		{"id": "root", "title": "Toolbar", "position": 0},
		{"id": "n1", "parentId": "root", "title": "One", "url": "https://one.example/", "position": 0},
	}
	status, body := p3PutBookmarks(t, server, token, map[string]any{"base_version": 0, "nodes": tree})
	if status != http.StatusOK {
		t.Fatalf("first PUT: %d %s", status, body)
	}

	// Empty without allow_empty: 400, tree intact.
	status, _ = p3PutBookmarks(t, server, token, map[string]any{"base_version": 1, "nodes": []map[string]any{}})
	if status != http.StatusBadRequest {
		t.Fatalf("empty PUT status=%d, want 400", status)
	}
	if got := p3BookmarkNodes(t, server, token); len(got.Nodes) != 2 || got.Version != 1 {
		t.Fatalf("tree after rejected empty PUT: %+v", got)
	}

	// Omitted base_version against a non-empty server: 409 with the tree,
	// the shape v1.2.0 merges from. Explicit 0 likewise.
	status, body = p3PutBookmarks(t, server, token, map[string]any{"nodes": tree})
	if status != http.StatusConflict {
		t.Fatalf("omitted base_version status=%d, want 409 (%s)", status, body)
	}
	var conflict models.BookmarksConflictResponse
	if err := json.Unmarshal(body, &conflict); err != nil || conflict.ServerVersion != 1 || len(conflict.Nodes) != 2 {
		t.Fatalf("conflict body: %s err=%v", body, err)
	}
	status, _ = p3PutBookmarks(t, server, token, map[string]any{"base_version": 0, "nodes": tree})
	if status != http.StatusConflict {
		t.Fatalf("base_version=0 status=%d, want 409", status)
	}

	// Intentional clear.
	status, body = p3PutBookmarks(t, server, token, map[string]any{
		"base_version": 1, "nodes": []map[string]any{}, "allow_empty": true,
	})
	if status != http.StatusOK {
		t.Fatalf("allow_empty PUT: %d %s", status, body)
	}
	if got := p3BookmarkNodes(t, server, token); len(got.Nodes) != 0 || got.Version != 2 {
		t.Fatalf("tree after clear: %+v", got)
	}
}

func TestPhase3BookmarkSkipInvalidNodesAndCap(t *testing.T) {
	server := p3Server(t)
	defer server.Close()
	defer server.DB.Close()
	_, token := activateDevMode(t, server, "bm2@example.com")

	status, body := p3PutBookmarks(t, server, token, map[string]any{
		"base_version": 0,
		"nodes": []map[string]any{
			{"id": "root", "title": "Toolbar", "position": 0},
			{"id": "ok", "parentId": "root", "title": "OK", "url": "https://ok.example/", "position": 0},
			{"id": "let", "parentId": "root", "title": "Bookmarklet", "url": "javascript:alert(1)", "position": 1},
			{"id": "place", "parentId": "root", "title": "Recent", "url": "place:sort=8&maxResults=10", "position": 2},
			{"id": "child", "parentId": "let", "title": "Child", "url": "https://child.example/", "position": 0},
		},
	})
	if status != http.StatusOK {
		t.Fatalf("PUT with bookmarklet: %d %s", status, body)
	}
	var resp map[string]int64
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatal(err)
	}
	if resp["skipped_nodes"] != 2 {
		t.Errorf("skipped_nodes=%d, want 2", resp["skipped_nodes"])
	}
	got := p3BookmarkNodes(t, server, token)
	byID := map[string]models.BookmarkNode{}
	for _, n := range got.Nodes {
		byID[n.ID] = n
		if n.URL != nil && !strings.HasPrefix(*n.URL, "https://") {
			t.Errorf("stored non-https bookmark url %q", *n.URL)
		}
	}
	if len(got.Nodes) != 3 {
		t.Fatalf("stored nodes=%+v, want root+ok+child", got.Nodes)
	}
	child, ok := byID["child"]
	if !ok || child.ParentID == nil || *child.ParentID != "root" {
		t.Errorf("child of skipped node not reparented to root: %+v", child)
	}

	// Node cap.
	nodes := make([]map[string]any, 50001)
	for i := range nodes {
		nodes[i] = map[string]any{"id": fmt.Sprintf("n%d", i), "title": "t", "position": 0}
	}
	status, _ = p3PutBookmarks(t, server, token, map[string]any{"base_version": 1, "nodes": nodes})
	if status != http.StatusRequestEntityTooLarge {
		t.Fatalf("50001 nodes status=%d, want 413", status)
	}
}

func TestPhase3EventsSchemeFailuresAndCap(t *testing.T) {
	server := p3Server(t)
	defer server.Close()
	defer server.DB.Close()
	_, token := activateDevMode(t, server, "ev@example.com")
	now := time.Now().UTC()

	// Seed a current tab to close with a non-http URL later.
	status, body := p3Post(t, server, "/tabs/events", token, map[string]any{"events": []map[string]any{
		{"event_type": "create", "url": "https://seed.example/", "title": "seed",
			"tab_correlation_id": "corr-seed", "occurred_at": now},
	}})
	if status != http.StatusOK {
		t.Fatalf("seed event: %d %s", status, body)
	}

	status, body = p3Post(t, server, "/tabs/events", token, map[string]any{"events": []map[string]any{
		{"event_type": "create", "url": "https://good.example/", "title": "good",
			"tab_correlation_id": "corr-good", "occurred_at": now.Add(time.Second)},
		{"event_type": "create", "url": "javascript:alert(1)", "title": "bad",
			"tab_correlation_id": "corr-bad", "occurred_at": now.Add(2 * time.Second)},
		{"event_type": "history", "url": "data:text/html,x", "title": "bad2",
			"tab_correlation_id": "hist:bad", "occurred_at": now.Add(3 * time.Second)},
		{"event_type": "close", "url": "about:blank", "title": "",
			"tab_correlation_id": "corr-seed", "occurred_at": now.Add(4 * time.Second)},
	}})
	if status != http.StatusOK {
		t.Fatalf("mixed events: %d %s", status, body)
	}
	var resp models.EventsResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Acknowledged {
		t.Error("acknowledged=true despite failed events")
	}
	if resp.FailedCount != 2 || len(resp.FailedEvents) != 2 {
		t.Fatalf("failed=%+v, want 2", resp.FailedEvents)
	}
	for _, f := range resp.FailedEvents {
		if f.Retryable {
			t.Errorf("failed event %+v marked retryable", f)
		}
	}
	if resp.FailedEvents[0].Index != 1 || resp.FailedEvents[1].Index != 2 {
		t.Errorf("failed indexes=%+v, want 1 and 2", resp.FailedEvents)
	}
	// Good tab stored, seed tab closed despite about:blank close URL.
	urls := p3CurrentTabURLs(t, server, token)
	if len(urls) != 1 || urls[0] != "https://good.example/" {
		t.Fatalf("current urls=%v", urls)
	}
	// No javascript:/data:/about: rows in history.
	var bad int
	if err := server.DB.QueryRow(
		`SELECT COUNT(*) FROM tab_history WHERE url NOT LIKE 'http%'`).Scan(&bad); err != nil {
		t.Fatal(err)
	}
	if bad != 0 {
		t.Errorf("%d non-http history rows stored", bad)
	}

	// Event count cap: v1.2.0 queue max is 1000, chunk 80.
	events := make([]map[string]any, 2001)
	for i := range events {
		events[i] = map[string]any{"event_type": "history", "url": "https://e.example/",
			"title": "t", "occurred_at": now}
	}
	status, _ = p3Post(t, server, "/tabs/events", token, map[string]any{"events": events})
	if status != http.StatusRequestEntityTooLarge {
		t.Fatalf("2001 events status=%d, want 413", status)
	}
}

func TestPhase3EventsCurrentTabsBound(t *testing.T) {
	server := p3Server(t)
	defer server.Close()
	defer server.DB.Close()
	_, token := activateDevMode(t, server, "bound@example.com")
	userID, deviceID := p3IDs(t, server, "bound@example.com")

	tx, err := server.DB.Begin()
	if err != nil {
		t.Fatal(err)
	}
	stmt, err := tx.Prepare(`INSERT INTO tabs_current
		(id, user_id, device_id, tab_id_hash, url, title, favicon_url, window_id, pinned, discarded, last_active_at, updated_at, version)
		VALUES (?, ?, ?, ?, 'https://e.example/', 't', '', 1, 0, 0, ?, ?, 1)`)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	for i := 0; i < 10000; i++ {
		if _, err := stmt.Exec(fmt.Sprintf("row-%d", i), userID, deviceID, fmt.Sprintf("hash-%d", i), now, now); err != nil {
			t.Fatal(err)
		}
	}
	stmt.Close()
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	// A brand-new tab beyond the per-device bound fails non-retryably;
	// updating an existing row still works.
	status, body := p3Post(t, server, "/tabs/events", token, map[string]any{"events": []map[string]any{
		{"event_type": "create", "url": "https://new.example/", "title": "new",
			"tab_correlation_id": "hash-new", "occurred_at": now.Add(time.Minute)},
		{"event_type": "update", "url": "https://e.example/2", "title": "t2",
			"tab_correlation_id": "hash-0", "occurred_at": now.Add(time.Minute)},
	}})
	if status != http.StatusOK {
		t.Fatalf("bound events: %d %s", status, body)
	}
	var resp models.EventsResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatal(err)
	}
	if resp.FailedCount != 1 || resp.FailedEvents[0].Index != 0 || resp.FailedEvents[0].Retryable {
		t.Fatalf("failed=%+v, want only index 0 non-retryable", resp.FailedEvents)
	}
}

func TestPhase3QuotaPruneBatchAndRecompute(t *testing.T) {
	server := p3Server(t)
	defer server.Close()
	defer server.DB.Close()
	_, token := activateDevMode(t, server, "quota@example.com")
	userID, deviceID := p3IDs(t, server, "quota@example.com")

	// Limit 1MB, three 600KB rows oldest-first, cached counter drifted high.
	if _, err := server.DB.Exec(
		`UPDATE users SET quota_limit_mb = 1, quota_used_bytes = 999999999 WHERE id = ?`, userID); err != nil {
		t.Fatal(err)
	}
	base := time.Now().UTC().Add(-time.Hour)
	for i := 0; i < 3; i++ {
		if _, err := server.DB.Exec(`INSERT INTO tab_history
			(id, user_id, device_id, event_type, url, title, favicon_url, window_id, tab_correlation_id, occurred_at, size_bytes)
			VALUES (?, ?, ?, 'history', ?, 't', '', 0, ?, ?, 600000)`,
			fmt.Sprintf("h%d", i), userID, deviceID,
			fmt.Sprintf("https://h%d.example/", i), fmt.Sprintf("hist:%d", i),
			base.Add(time.Duration(i)*time.Minute)); err != nil {
			t.Fatal(err)
		}
	}

	// A snapshot upload triggers the prune check.
	status, _, body := p3Snapshot(t, server, token, map[string]any{
		"version": 1, "tabs": []map[string]any{p3Tab("https://now.example/")},
	})
	if status != http.StatusOK {
		t.Fatalf("snapshot triggering prune: %d %s", status, body)
	}
	var remaining []string
	rows, err := server.DB.Query(`SELECT id FROM tab_history WHERE user_id = ? ORDER BY occurred_at`, userID)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		remaining = append(remaining, id)
	}
	rows.Close()
	if len(remaining) != 1 || remaining[0] != "h2" {
		t.Fatalf("remaining history=%v, want only newest h2", remaining)
	}
	var used int64
	if err := server.DB.QueryRow(`SELECT quota_used_bytes FROM users WHERE id = ?`, userID).Scan(&used); err != nil {
		t.Fatal(err)
	}
	if used != 600000 {
		t.Errorf("quota_used_bytes=%d, want recomputed 600000", used)
	}
}

func TestPhase3PruneFailureDoesNotFailUpload(t *testing.T) {
	server := p3Server(t)
	defer server.Close()
	defer server.DB.Close()
	_, token := activateDevMode(t, server, "prunefail@example.com")
	userID, _ := p3IDs(t, server, "prunefail@example.com")
	if _, err := server.DB.Exec(
		`UPDATE users SET quota_limit_mb = 1, quota_used_bytes = 999999999 WHERE id = ?`, userID); err != nil {
		t.Fatal(err)
	}
	// Break prune's SUM source; the snapshot itself does not need history.
	if _, err := server.DB.Exec(`DROP TABLE tab_history`); err != nil {
		t.Fatal(err)
	}
	status, _, body := p3Snapshot(t, server, token, map[string]any{
		"version": 1, "tabs": []map[string]any{p3Tab("https://now.example/")},
	})
	if status != http.StatusOK {
		t.Fatalf("snapshot with broken prune: %d %s, want 200", status, body)
	}
}

func p3SeedHistory(t *testing.T, server *TestServer, userID, deviceID, id, corr, url, title string, at time.Time) {
	t.Helper()
	if _, err := server.DB.Exec(`INSERT INTO tab_history
		(id, user_id, device_id, event_type, url, title, favicon_url, window_id, tab_correlation_id, occurred_at, size_bytes)
		VALUES (?, ?, ?, 'create', ?, ?, '', 1, ?, ?, 100)`,
		id, userID, deviceID, url, title, corr, at); err != nil {
		t.Fatalf("seed history %s: %v", id, err)
	}
}

func TestPhase3HistoryKeysetPagination(t *testing.T) {
	server := p3Server(t)
	defer server.Close()
	defer server.DB.Close()
	_, token := activateDevMode(t, server, "hist@example.com")
	userID, deviceID := p3IDs(t, server, "hist@example.com")

	same := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	// Five rows sharing one timestamp, plus one newer and one older.
	p3SeedHistory(t, server, userID, deviceID, "id-newer", "c0", "https://n.example/", "n", same.Add(time.Hour))
	for _, id := range []string{"id-a", "id-b", "id-c", "id-d", "id-e"} {
		p3SeedHistory(t, server, userID, deviceID, id, "c-"+id, "https://s.example/", "s", same)
	}
	p3SeedHistory(t, server, userID, deviceID, "id-older", "c9", "https://o.example/", "o", same.Add(-time.Hour))

	var got []string
	cursor := ""
	for page := 0; page < 10; page++ {
		path := "/history?limit=2"
		if cursor != "" {
			path += "&cursor=" + cursor
		}
		status, body := authedRequest(t, "GET", server.URL+path, token, nil)
		if status != http.StatusOK {
			t.Fatalf("history page %d: %d %s", page, status, body)
		}
		var out models.HistoryResponse
		if err := json.Unmarshal(body, &out); err != nil {
			t.Fatal(err)
		}
		for _, item := range out.Items {
			got = append(got, item.ID)
		}
		cursor = out.NextCursor
		if cursor == "" {
			break
		}
	}
	want := []string{"id-newer", "id-e", "id-d", "id-c", "id-b", "id-a", "id-older"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("paginated ids=%v, want %v (no same-timestamp skips/dupes)", got, want)
	}

	// Legacy bare-timestamp cursor from an older server still works.
	legacy := same.Add(time.Hour).Format(time.RFC3339Nano)
	status, body := authedRequest(t, "GET", server.URL+"/history?limit=10&cursor="+legacy, token, nil)
	if status != http.StatusOK {
		t.Fatalf("legacy cursor: %d %s", status, body)
	}
	var out models.HistoryResponse
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Items) != 6 {
		t.Errorf("legacy cursor items=%d, want 6 (all before newer)", len(out.Items))
	}

	for _, path := range []string{
		"/history?limit=0", "/history?limit=1001", "/history?limit=abc",
		"/history?from=garbage", "/history?to=2026-13-40", "/history?cursor=v2.!!!",
		"/history?cursor=not-a-cursor",
	} {
		status, _ := authedRequest(t, "GET", server.URL+path, token, nil)
		if status != http.StatusBadRequest {
			t.Errorf("GET %s status=%d, want 400", path, status)
		}
	}
}

func TestPhase3VisitsIncludeHistoryAndEscapeSearch(t *testing.T) {
	server := p3Server(t)
	defer server.Close()
	defer server.DB.Close()
	_, token := activateDevMode(t, server, "visits@example.com")
	userID, deviceID := p3IDs(t, server, "visits@example.com")
	base := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

	// Backfilled history events only.
	for i, at := range []time.Time{base, base.Add(5 * time.Minute)} {
		if _, err := server.DB.Exec(`INSERT INTO tab_history
			(id, user_id, device_id, event_type, url, title, favicon_url, window_id, tab_correlation_id, occurred_at, size_bytes)
			VALUES (?, ?, ?, 'history', 'https://imported.example/', 'Imported', '', 0, ?, ?, 100)`,
			fmt.Sprintf("imp-%d", i), userID, deviceID, fmt.Sprintf("hist:%d", i), at); err != nil {
			t.Fatal(err)
		}
	}
	p3SeedHistory(t, server, userID, deviceID, "pct", "c-pct", "https://pct.example/", "100% done", base.Add(time.Hour))
	p3SeedHistory(t, server, userID, deviceID, "num", "c-num", "https://num.example/", "1000 done", base.Add(2*time.Hour))

	status, body := authedRequest(t, "GET", server.URL+"/history/visits?limit=50", token, nil)
	if status != http.StatusOK {
		t.Fatalf("visits: %d %s", status, body)
	}
	var out models.VisitsResponse
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatal(err)
	}
	foundImported := false
	for _, v := range out.Visits {
		if v.URL == "https://imported.example/" {
			foundImported = true
			if v.EventCount != 2 {
				t.Errorf("imported visit event_count=%d, want 2", v.EventCount)
			}
		}
	}
	if !foundImported {
		t.Fatalf("backfilled history missing from visits: %+v", out.Visits)
	}

	// % in search matches literally.
	status, body = authedRequest(t, "GET", server.URL+"/history/visits?search=100%25", token, nil)
	if status != http.StatusOK {
		t.Fatalf("visits search: %d %s", status, body)
	}
	out = models.VisitsResponse{}
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Visits) != 1 || out.Visits[0].URL != "https://pct.example/" {
		t.Fatalf("search 100%% visits=%+v, want only pct", out.Visits)
	}

	for _, path := range []string{"/history/visits?limit=0", "/history/visits?limit=x", "/history/visits?from=nope"} {
		status, _ := authedRequest(t, "GET", server.URL+path, token, nil)
		if status != http.StatusBadRequest {
			t.Errorf("GET %s status=%d, want 400", path, status)
		}
	}
}

func TestPhase3SessionsLikeEscapeAndStrictParams(t *testing.T) {
	server := p3Server(t)
	defer server.Close()
	defer server.DB.Close()
	_, token := activateDevMode(t, server, "sess@example.com")
	userID, deviceID := p3IDs(t, server, "sess@example.com")
	base := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	p3SeedHistory(t, server, userID, deviceID, "s1", "corr-1", "https://a.example/", "a_b title", base)
	p3SeedHistory(t, server, userID, deviceID, "s2", "corr-2", "https://b.example/", "acb title", base.Add(time.Hour))

	status, body := authedRequest(t, "GET", server.URL+"/history/sessions?title=a_b", token, nil)
	if status != http.StatusOK {
		t.Fatalf("sessions: %d %s", status, body)
	}
	var out models.HistorySessionsResponse
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatal(err)
	}
	if out.Total != 1 || len(out.Sessions) != 1 || out.Sessions[0].Title != "a_b title" {
		t.Fatalf("title=a_b sessions=%+v, want only literal a_b", out)
	}

	for _, path := range []string{
		"/history/sessions?limit=0", "/history/sessions?limit=501", "/history/sessions?offset=-1",
		"/history/sessions?status=bogus", "/history/sessions?sort=bogus",
		"/history/sessions?opened_from=whenever", "/history/sessions?closed_to=2026-99-99",
	} {
		status, _ := authedRequest(t, "GET", server.URL+path, token, nil)
		if status != http.StatusBadRequest {
			t.Errorf("GET %s status=%d, want 400", path, status)
		}
	}
	// Valid v1.2.0-shaped request still works.
	status, _ = authedRequest(t, "GET",
		server.URL+"/history/sessions?limit=100&offset=0&sort=opened_desc", token, nil)
	if status != http.StatusOK {
		t.Errorf("valid sessions request status=%d, want 200", status)
	}
}

func TestPhase3RefreshTokenRotation(t *testing.T) {
	server := p3Server(t)
	defer server.Close()
	defer server.DB.Close()
	deviceID, token := activateDevMode(t, server, "rotate@example.com")

	// Unauthenticated.
	status, _ := authedRequest(t, "POST", server.URL+"/devices/refresh-token", "", nil)
	if status != http.StatusUnauthorized {
		t.Fatalf("unauth refresh status=%d, want 401", status)
	}

	status, body := authedRequest(t, "POST", server.URL+"/devices/refresh-token", token, nil)
	if status != http.StatusOK {
		t.Fatalf("refresh: %d %s", status, body)
	}
	var out models.RefreshTokenResponse
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatal(err)
	}
	if out.DeviceID != deviceID || out.DeviceToken == "" || out.DeviceToken == token {
		t.Fatalf("refresh response=%+v", out)
	}
	if _, err := time.Parse(time.RFC3339, out.ExpiresAt); err != nil {
		t.Errorf("expires_at %q not RFC3339: %v", out.ExpiresAt, err)
	}

	// Old token dead, new token works, and can rotate again.
	status, _ = authedRequest(t, "GET", server.URL+"/devices", token, nil)
	if status != http.StatusUnauthorized {
		t.Errorf("old token after rotation status=%d, want 401", status)
	}
	status, _ = authedRequest(t, "GET", server.URL+"/devices", out.DeviceToken, nil)
	if status != http.StatusOK {
		t.Errorf("new token status=%d, want 200", status)
	}
	status, body = authedRequest(t, "POST", server.URL+"/devices/refresh-token", out.DeviceToken, nil)
	if status != http.StatusOK {
		t.Fatalf("second refresh: %d %s", status, body)
	}
}

func TestPhase3RefreshRevokedDeviceAndConcurrentRotation(t *testing.T) {
	server := p3Server(t)
	defer server.Close()
	defer server.DB.Close()
	deviceA, tokenA := activateDevMode(t, server, "revoke-rotate@example.com")
	_, tokenB := activateDevMode(t, server, "revoke-rotate@example.com")

	// Concurrent rotation of one token: exactly one wins.
	var wg sync.WaitGroup
	statuses := make([]int, 2)
	for i := range statuses {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			st, _ := authedRequest(t, "POST", server.URL+"/devices/refresh-token", tokenB, nil)
			statuses[i] = st
		}(i)
	}
	wg.Wait()
	okCount := 0
	for _, st := range statuses {
		if st == http.StatusOK {
			okCount++
		}
	}
	if okCount != 1 {
		t.Fatalf("concurrent refresh statuses=%v, want exactly one 200", statuses)
	}

	// Revoked device cannot refresh.
	status, body := authedRequest(t, "DELETE", server.URL+"/devices/"+deviceA, tokenB, nil)
	// tokenB was rotated above; if it lost the race it is dead, so revoke
	// via a fresh device instead when needed.
	if status == http.StatusUnauthorized {
		_, tokenC := activateDevMode(t, server, "revoke-rotate@example.com")
		status, body = authedRequest(t, "DELETE", server.URL+"/devices/"+deviceA, tokenC, nil)
	}
	if status != http.StatusOK {
		t.Fatalf("revoke: %d %s", status, body)
	}
	status, _ = authedRequest(t, "POST", server.URL+"/devices/refresh-token", tokenA, nil)
	if status != http.StatusUnauthorized {
		t.Fatalf("revoked device refresh status=%d, want 401", status)
	}
}

func TestPhase3CacheControlNoStore(t *testing.T) {
	server := p3Server(t)
	defer server.Close()
	defer server.DB.Close()
	_, token := activateDevMode(t, server, "cache@example.com")

	for _, path := range []string{"/history", "/bookmarks", "/tabs/current", "/devices"} {
		req, _ := http.NewRequest("GET", server.URL+path, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if cc := resp.Header.Get("Cache-Control"); cc != "no-store" {
			t.Errorf("GET %s Cache-Control=%q, want no-store", path, cc)
		}
	}
	req, _ := http.NewRequest("POST", server.URL+"/devices/refresh-token", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if cc := resp.Header.Get("Cache-Control"); cc != "no-store" {
		t.Errorf("refresh Cache-Control=%q, want no-store", cc)
	}
}

func TestPhase3AuthTokenCleanupOnMint(t *testing.T) {
	server := p3Server(t)
	defer server.Close()
	defer server.DB.Close()
	_, token := activateDevMode(t, server, "cleanup@example.com")
	userID, _ := p3IDs(t, server, "cleanup@example.com")
	now := time.Now().UTC()
	seed := func(id string, expires, created time.Time, revoked int) {
		if _, err := server.DB.Exec(`INSERT INTO auth_tokens
			(id, user_id, device_id, type, token_hash, expires_at, created_at, revoked)
			VALUES (?, ?, NULL, 'magic', ?, ?, ?, ?)`,
			id, userID, "hash-"+id, expires, created, revoked); err != nil {
			t.Fatal(err)
		}
	}
	seed("expired", now.Add(-time.Hour), now.Add(-2*time.Hour), 0)
	seed("revoked-old", now.Add(time.Hour), now.Add(-30*24*time.Hour), 1)
	seed("revoked-recent", now.Add(time.Hour), now, 1)

	// Minting a pairing code runs cleanup.
	status, body := p3Post(t, server, "/auth/pairing", token, map[string]any{"email": "cleanup@example.com"})
	if status != http.StatusOK {
		t.Fatalf("pairing mint: %d %s", status, body)
	}
	for id, want := range map[string]int{"expired": 0, "revoked-old": 0, "revoked-recent": 1} {
		var n int
		if err := server.DB.QueryRow(`SELECT COUNT(*) FROM auth_tokens WHERE id = ?`, id).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != want {
			t.Errorf("auth_tokens %s count=%d, want %d", id, n, want)
		}
	}
}

func TestPhase3DeviceNameAndEmailCaps(t *testing.T) {
	server := p3Server(t)
	defer server.Close()
	defer server.DB.Close()
	deviceID, token := activateDevMode(t, server, "names@example.com")

	buf, _ := json.Marshal(map[string]string{"device_name": strings.Repeat("n", 500)})
	status, body := authedRequest(t, "PUT", server.URL+"/devices/"+deviceID, token, buf)
	if status != http.StatusOK {
		t.Fatalf("rename: %d %s", status, body)
	}
	var name string
	if err := server.DB.QueryRow(`SELECT device_name FROM devices WHERE id = ?`, deviceID).Scan(&name); err != nil {
		t.Fatal(err)
	}
	if len([]rune(name)) != 200 {
		t.Errorf("device_name runes=%d, want 200", len([]rune(name)))
	}

	longEmail := strings.Repeat("a", 250) + "@example.com"
	status, _ = p3Post(t, server, "/auth/magic-link", "", map[string]any{"email": longEmail})
	if status != http.StatusBadRequest {
		t.Errorf("over-long email status=%d, want 400", status)
	}
}
