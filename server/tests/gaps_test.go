package tests_test

// Happy-path and concurrency coverage for endpoints the earlier suites only
// exercised through their failure modes: bookmark round-trip / stale base /
// no-op, history sessions+visits+clear, incremental /tabs/current?since=,
// device rename, expired device JWT, and concurrent writers racing on the
// same base_version. Realtime notification behaviour for bookmark no-op and
// history clear is asserted in TestRealtimeThroughRouter.

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"mysync-server/internal/auth"
	"mysync-server/internal/models"
)

func gapTree(title string) []map[string]any {
	return []map[string]any{
		{"id": "root", "title": "Toolbar", "position": 0},
		{"id": "folder", "parentId": "root", "title": "Folder", "position": 1},
		{"id": "n1", "parentId": "folder", "title": title, "url": "https://one.example/", "position": 2},
		{"id": "n2", "parentId": "root", "title": "Two", "url": "https://two.example/", "position": 3},
	}
}

func TestBookmarksRoundTripStaleAndNoOp(t *testing.T) {
	server := p3Server(t)
	defer server.Close()
	defer server.DB.Close()
	_, token := activateDevMode(t, server, "bm-rt@example.com")

	// Empty account shape: version 0, no nodes.
	status, body := authedRequest(t, "GET", server.URL+"/bookmarks", token, nil)
	if status != http.StatusOK {
		t.Fatalf("GET empty bookmarks: %d %s", status, body)
	}
	var empty models.BookmarksResponse
	if err := json.Unmarshal(body, &empty); err != nil {
		t.Fatal(err)
	}
	if empty.Version != 0 || len(empty.Nodes) != 0 {
		t.Fatalf("empty bookmarks = %+v, want version 0 and no nodes", empty)
	}

	// First PUT round-trips through GET with structure intact.
	status, body = p3PutBookmarks(t, server, token, map[string]any{
		"base_version": 0, "nodes": gapTree("One"),
	})
	if status != http.StatusOK {
		t.Fatalf("first PUT: %d %s", status, body)
	}
	var putResp map[string]int64
	if err := json.Unmarshal(body, &putResp); err != nil {
		t.Fatal(err)
	}
	if putResp["version"] != 1 || putResp["changed"] != 1 || putResp["skipped_nodes"] != 0 {
		t.Fatalf("first PUT response = %v, want version=1 changed=1 skipped_nodes=0", putResp)
	}
	got := p3BookmarkNodes(t, server, token)
	if got.Version != 1 || len(got.Nodes) != 4 {
		t.Fatalf("GET after PUT: %+v", got)
	}
	byID := map[string]models.BookmarkNode{}
	for _, n := range got.Nodes {
		byID[n.ID] = n
	}
	if n1 := byID["n1"]; n1.Title != "One" || n1.URL == nil || *n1.URL != "https://one.example/" ||
		n1.ParentID == nil || *n1.ParentID != "folder" || n1.Position != 2 {
		t.Errorf("n1 round-trip mismatch: %+v", n1)
	}
	if root := byID["root"]; root.URL != nil || root.ParentID != nil {
		t.Errorf("root folder should have no url/parent: %+v", root)
	}

	// A real change bumps the version.
	status, body = p3PutBookmarks(t, server, token, map[string]any{
		"base_version": 1, "nodes": gapTree("One Renamed"),
	})
	if status != http.StatusOK {
		t.Fatalf("change PUT: %d %s", status, body)
	}
	if err := json.Unmarshal(body, &putResp); err != nil {
		t.Fatal(err)
	}
	if putResp["version"] != 2 || putResp["changed"] != 1 {
		t.Fatalf("change PUT response = %v, want version=2 changed=1", putResp)
	}

	// Identical re-PUT is a no-op: changed=0 and the version does not move
	// (so other devices' base_version stays valid; the matching
	// no-notification assertion lives in TestRealtimeThroughRouter).
	status, body = p3PutBookmarks(t, server, token, map[string]any{
		"base_version": 2, "nodes": gapTree("One Renamed"),
	})
	if status != http.StatusOK {
		t.Fatalf("no-op PUT: %d %s", status, body)
	}
	if err := json.Unmarshal(body, &putResp); err != nil {
		t.Fatal(err)
	}
	if putResp["version"] != 2 || putResp["changed"] != 0 {
		t.Fatalf("no-op PUT response = %v, want version=2 changed=0", putResp)
	}
	if got := p3BookmarkNodes(t, server, token); got.Version != 2 {
		t.Fatalf("version after no-op PUT = %d, want 2", got.Version)
	}

	// Stale base_version: 409 carrying the current server version and tree,
	// and the stored tree is untouched.
	status, body = p3PutBookmarks(t, server, token, map[string]any{
		"base_version": 1, "nodes": gapTree("Stale Write"),
	})
	if status != http.StatusConflict {
		t.Fatalf("stale PUT status=%d, want 409 (%s)", status, body)
	}
	var conflict models.BookmarksConflictResponse
	if err := json.Unmarshal(body, &conflict); err != nil {
		t.Fatalf("decode conflict: %v (%s)", err, body)
	}
	if conflict.Error != "version_conflict" || conflict.ServerVersion != 2 ||
		conflict.BaseVersion != 1 || len(conflict.Nodes) != 4 || conflict.Hint == "" {
		t.Fatalf("conflict body = %+v, want version_conflict server=2 base=1 nodes=4 hint set", conflict)
	}
	got = p3BookmarkNodes(t, server, token)
	if got.Version != 2 {
		t.Fatalf("version after stale PUT = %d, want 2", got.Version)
	}
	for _, n := range got.Nodes {
		if n.ID == "n1" && n.Title != "One Renamed" {
			t.Fatalf("stale PUT overwrote tree: n1 title %q", n.Title)
		}
	}
}

func TestHistorySessionsVisitsAndClear(t *testing.T) {
	server := p3Server(t)
	defer server.Close()
	defer server.DB.Close()
	_, tokenA := activateDevMode(t, server, "hist-a@example.com")
	_, tokenB := activateDevMode(t, server, "hist-b@example.com")

	base := time.Now().Add(-2 * time.Hour).UTC().Truncate(time.Second)
	ev := func(eventType, corr, url, title string, at time.Time) map[string]any {
		return map[string]any{
			"event_type": eventType, "tab_correlation_id": corr,
			"url": url, "title": title, "window_id": 1, "occurred_at": at,
		}
	}
	out := postEvents(t, server, tokenA, []map[string]any{
		ev("create", "tab1", "https://page1.example/", "Page One", base),
		ev("update", "tab1", "https://page2.example/", "Page Two", base.Add(time.Minute)),
		ev("close", "tab1", "https://page2.example/", "Page Two", base.Add(2*time.Minute)),
		ev("history", "hist:1", "https://imported.example/", "Imported", base.Add(3*time.Minute)),
	})
	if out.AppliedCount != 4 || !out.Acknowledged {
		t.Fatalf("seed events applied=%d ack=%v failed=%+v", out.AppliedCount, out.Acknowledged, out.FailedEvents)
	}
	postEvents(t, server, tokenB, []map[string]any{
		ev("history", "hist:b", "https://b.example/", "B Page", base),
	})

	// Sessions: tab1 aggregates create+update+close into one closed
	// session; the imported history row is its own session.
	status, body := authedRequest(t, "GET", server.URL+"/history/sessions", tokenA, nil)
	if status != http.StatusOK {
		t.Fatalf("GET sessions: %d %s", status, body)
	}
	var sessions models.HistorySessionsResponse
	if err := json.Unmarshal(body, &sessions); err != nil {
		t.Fatal(err)
	}
	if sessions.Total != 2 || len(sessions.Sessions) != 2 {
		t.Fatalf("sessions total=%d len=%d, want 2/2 (%+v)", sessions.Total, len(sessions.Sessions), sessions)
	}
	byCorr := map[string]models.TabHistorySession{}
	for _, s := range sessions.Sessions {
		byCorr[s.TabCorrelationID] = s
	}
	tab1, ok := byCorr["tab1"]
	if !ok {
		t.Fatalf("tab1 session missing: %+v", sessions.Sessions)
	}
	if tab1.EventCount != 3 || tab1.IsOpen || tab1.ClosedAt == nil ||
		tab1.URL != "https://page2.example/" || tab1.Title != "Page Two" ||
		!tab1.OpenedAt.Equal(base) || !tab1.ClosedAt.Equal(base.Add(2*time.Minute)) {
		t.Errorf("tab1 session = %+v, want 3 events, closed at +2m, latest url/title", tab1)
	}
	if imported, ok := byCorr["hist:1"]; !ok || imported.EventCount != 1 || imported.URL != "https://imported.example/" {
		t.Errorf("imported session = %+v (present=%v)", imported, ok)
	}

	// Visits: create/update/history count (close does not), newest first.
	status, body = authedRequest(t, "GET", server.URL+"/history/visits", tokenA, nil)
	if status != http.StatusOK {
		t.Fatalf("GET visits: %d %s", status, body)
	}
	var visits models.VisitsResponse
	if err := json.Unmarshal(body, &visits); err != nil {
		t.Fatal(err)
	}
	if len(visits.Visits) != 3 {
		t.Fatalf("visits = %+v, want 3 (page1, page2, imported)", visits.Visits)
	}
	if visits.Visits[0].URL != "https://imported.example/" {
		t.Errorf("newest visit = %q, want imported first", visits.Visits[0].URL)
	}

	// Clear empties A's history everywhere; B is unaffected. (The
	// history_cleared realtime notification is asserted in
	// TestRealtimeThroughRouter.)
	status, body = authedRequest(t, "POST", server.URL+"/history/clear", tokenA, nil)
	if status != http.StatusOK {
		t.Fatalf("POST clear: %d %s", status, body)
	}
	for path, decode := range map[string]func([]byte) int{
		"/history": func(b []byte) int {
			var r models.HistoryResponse
			_ = json.Unmarshal(b, &r)
			return len(r.Items)
		},
		"/history/sessions": func(b []byte) int {
			var r models.HistorySessionsResponse
			_ = json.Unmarshal(b, &r)
			return r.Total
		},
		"/history/visits": func(b []byte) int {
			var r models.VisitsResponse
			_ = json.Unmarshal(b, &r)
			return len(r.Visits)
		},
	} {
		status, body = authedRequest(t, "GET", server.URL+path, tokenA, nil)
		if status != http.StatusOK || decode(body) != 0 {
			t.Errorf("GET %s after clear: status=%d count=%d body=%s", path, status, decode(body), body)
		}
	}
	status, body = authedRequest(t, "GET", server.URL+"/history", tokenB, nil)
	if status != http.StatusOK {
		t.Fatalf("GET B history: %d %s", status, body)
	}
	var histB models.HistoryResponse
	if err := json.Unmarshal(body, &histB); err != nil {
		t.Fatal(err)
	}
	if len(histB.Items) != 1 || histB.Items[0].URL != "https://b.example/" {
		t.Fatalf("B history after A clear = %+v, want its 1 row intact", histB.Items)
	}
}

func gapCurrent(t *testing.T, server *TestServer, token, query string) models.TabsCurrentResponse {
	t.Helper()
	status, body := authedRequest(t, "GET", server.URL+"/tabs/current"+query, token, nil)
	if status != http.StatusOK {
		t.Fatalf("GET /tabs/current%s: %d %s", query, status, body)
	}
	var out models.TabsCurrentResponse
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestCurrentTabsSinceIncremental(t *testing.T) {
	server := p3Server(t)
	defer server.Close()
	defer server.DB.Close()
	deviceA, tokenA := activateDevMode(t, server, "since@example.com")
	deviceB, tokenB := activateDevMode(t, server, "since@example.com")

	snap := func(token string, base int64, url string) int64 {
		t.Helper()
		status, resp, body := p3Snapshot(t, server, token, map[string]any{
			"base_version": base, "tabs": []map[string]any{p3Tab(url)},
		})
		if status != http.StatusOK {
			t.Fatalf("snapshot base=%d: %d %s", base, status, body)
		}
		return resp.ServerVersion
	}

	if v := snap(tokenA, 0, "https://a1.example/"); v != 1 {
		t.Fatalf("A snapshot version=%d, want 1", v)
	}
	if v := snap(tokenB, 1, "https://b1.example/"); v != 2 {
		t.Fatalf("B snapshot version=%d, want 2", v)
	}

	full := gapCurrent(t, server, tokenA, "?since=0")
	if full.ServerVersion != 2 || len(full.Devices) != 2 {
		t.Fatalf("since=0: server_version=%d devices=%d, want 2/2", full.ServerVersion, len(full.Devices))
	}
	versions := map[string]int64{}
	for _, d := range full.Devices {
		versions[d.DeviceID] = d.Version
	}
	if versions[deviceA] != 1 || versions[deviceB] != 2 {
		t.Fatalf("device versions = %v, want A=1 B=2", versions)
	}
	if none := gapCurrent(t, server, tokenA, "?since=2"); len(none.Devices) != 0 || none.ServerVersion != 2 {
		t.Fatalf("since=current: devices=%+v server_version=%d, want none/2", none.Devices, none.ServerVersion)
	}

	// A moves; incremental pull from 2 returns only A, not unchanged B.
	if v := snap(tokenA, 2, "https://a2.example/"); v != 3 {
		t.Fatalf("A second snapshot version=%d, want 3", v)
	}
	inc := gapCurrent(t, server, tokenB, "?since=2")
	if inc.ServerVersion != 3 || len(inc.Devices) != 1 || inc.Devices[0].DeviceID != deviceA {
		t.Fatalf("since=2 after A snapshot: %+v, want only device A at server_version 3", inc)
	}
	if len(inc.Devices[0].Tabs) != 1 || inc.Devices[0].Tabs[0].URL != "https://a2.example/" ||
		inc.Devices[0].Version != 3 {
		t.Fatalf("incremental A device = %+v, want version 3 with a2 tab", inc.Devices[0])
	}
	if none := gapCurrent(t, server, tokenB, "?since=3"); len(none.Devices) != 0 {
		t.Fatalf("since=3 devices=%+v, want none", none.Devices)
	}

	// An event from B advances B's device version the same way.
	out := postEvents(t, server, tokenB, []map[string]any{{
		"event_type": "create", "tab_correlation_id": "b-tab",
		"url": "https://b2.example/", "title": "B2", "window_id": 1,
		"occurred_at": time.Now().UTC(),
	}})
	if out.ServerVersion != 4 {
		t.Fatalf("B event server_version=%d, want 4", out.ServerVersion)
	}
	inc = gapCurrent(t, server, tokenA, "?since=3")
	if len(inc.Devices) != 1 || inc.Devices[0].DeviceID != deviceB || inc.Devices[0].Version != 4 {
		t.Fatalf("since=3 after B event: %+v, want only device B at version 4", inc)
	}
}

func TestDeviceRename(t *testing.T) {
	server := p3Server(t)
	defer server.Close()
	defer server.DB.Close()
	deviceA, tokenA := activateDevMode(t, server, "rename-a@example.com")
	_, tokenB := activateDevMode(t, server, "rename-b@example.com")

	rename := func(token, id, name string) (int, []byte) {
		t.Helper()
		buf, _ := json.Marshal(map[string]string{"device_name": name})
		return authedRequest(t, "PUT", server.URL+"/devices/"+id, token, buf)
	}
	listedName := func(token, id string) string {
		t.Helper()
		status, body := authedRequest(t, "GET", server.URL+"/devices", token, nil)
		if status != http.StatusOK {
			t.Fatalf("GET /devices: %d %s", status, body)
		}
		var list models.DeviceListResponse
		if err := json.Unmarshal(body, &list); err != nil {
			t.Fatal(err)
		}
		for _, d := range list.Devices {
			if d.ID == id {
				return d.DeviceName
			}
		}
		t.Fatalf("device %s not listed in %+v", id, list.Devices)
		return ""
	}

	// Happy path (surrounding whitespace trimmed).
	if status, body := rename(tokenA, deviceA, "  Work Laptop  "); status != http.StatusOK {
		t.Fatalf("rename own device: %d %s", status, body)
	}
	if name := listedName(tokenA, deviceA); name != "Work Laptop" {
		t.Fatalf("listed name=%q, want %q", name, "Work Laptop")
	}

	// Another user's device: scoped update finds nothing -> 404, unchanged.
	if status, body := rename(tokenB, deviceA, "Hijacked"); status != http.StatusNotFound {
		t.Fatalf("rename other user's device status=%d, want 404 (%s)", status, body)
	}
	if name := listedName(tokenA, deviceA); name != "Work Laptop" {
		t.Fatalf("name after cross-user rename=%q, want unchanged", name)
	}

	// Unknown id for the owner is also 404.
	if status, _ := rename(tokenA, "no-such-device", "Nope"); status != http.StatusNotFound {
		t.Fatalf("rename unknown device status=%d, want 404", status)
	}

	// Empty / whitespace-only names are rejected, name unchanged.
	for _, name := range []string{"", "   "} {
		if status, body := rename(tokenA, deviceA, name); status != http.StatusBadRequest {
			t.Errorf("rename to %q status=%d, want 400 (%s)", name, status, body)
		}
	}
	if name := listedName(tokenA, deviceA); name != "Work Laptop" {
		t.Fatalf("name after rejected renames=%q, want unchanged", name)
	}

	// Oversize names are truncated to the 200-rune cap, not rejected.
	if status, body := rename(tokenA, deviceA, strings.Repeat("x", 250)); status != http.StatusOK {
		t.Fatalf("rename oversize: %d %s", status, body)
	}
	if name := listedName(tokenA, deviceA); len([]rune(name)) != 200 {
		t.Fatalf("oversize name stored as %d runes, want truncated to 200", len([]rune(name)))
	}
}

// Revoked-token rejection is covered by TestDeviceRevocation; this covers
// the expiry leg: a correctly signed device JWT whose exp is in the past.
func TestExpiredDeviceJWTRejected(t *testing.T) {
	server := p3Server(t)
	defer server.Close()
	defer server.DB.Close()
	deviceID, token := activateDevMode(t, server, "expired@example.com")
	userID, _ := p3IDs(t, server, "expired@example.com")

	if status, body := authedRequest(t, "GET", server.URL+"/devices", token, nil); status != http.StatusOK {
		t.Fatalf("valid token sanity check: %d %s", status, body)
	}

	now := time.Now()
	claims := &auth.Claims{
		UserID:   userID,
		DeviceID: deviceID,
		Type:     "device",
		RegisteredClaims: jwt.RegisteredClaims{
			ExpiresAt: jwt.NewNumericDate(now.Add(-time.Hour)),
			IssuedAt:  jwt.NewNumericDate(now.Add(-2 * time.Hour)),
			Issuer:    "mysync-server",
		},
	}
	expired, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).
		SignedString([]byte(server.Config.JWTSecret))
	if err != nil {
		t.Fatal(err)
	}
	if status, body := authedRequest(t, "GET", server.URL+"/devices", expired, nil); status != http.StatusUnauthorized {
		t.Fatalf("expired JWT status=%d, want 401 (%s)", status, body)
	}
}

// rawRequest is authedRequest without t.Fatalf, safe to call from goroutines.
func rawRequest(method, url, token string, payload any) (int, []byte, error) {
	buf, err := json.Marshal(payload)
	if err != nil {
		return 0, nil, err
	}
	req, err := http.NewRequest(method, url, bytes.NewReader(buf))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	return resp.StatusCode, body, err
}

// runConcurrent fires fn(i) from n goroutines released at the same instant
// and collects (status, body) per goroutine.
func runConcurrent(t *testing.T, n int, fn func(i int) (int, []byte, error)) ([]int, [][]byte) {
	t.Helper()
	statuses := make([]int, n)
	bodies := make([][]byte, n)
	errs := make([]error, n)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			statuses[i], bodies[i], errs[i] = fn(i)
		}(i)
	}
	close(start)
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("concurrent request %d: %v", i, err)
		}
	}
	return statuses, bodies
}

func TestConcurrentBookmarkPutSameBaseVersion(t *testing.T) {
	server := p3Server(t)
	defer server.Close()
	defer server.DB.Close()
	_, token := activateDevMode(t, server, "bm-race@example.com")

	if status, body := p3PutBookmarks(t, server, token, map[string]any{
		"base_version": 0, "nodes": gapTree("Original"),
	}); status != http.StatusOK {
		t.Fatalf("seed PUT: %d %s", status, body)
	}

	titles := []string{"Writer A", "Writer B"}
	statuses, _ := runConcurrent(t, 2, func(i int) (int, []byte, error) {
		return rawRequest("PUT", server.URL+"/bookmarks", token, map[string]any{
			"base_version": 1, "nodes": gapTree(titles[i]),
		})
	})
	wins, conflicts := 0, 0
	winner := ""
	for i, status := range statuses {
		switch status {
		case http.StatusOK:
			wins++
			winner = titles[i]
		case http.StatusConflict:
			conflicts++
		default:
			t.Fatalf("concurrent PUT %d status=%d, want 200 or 409", i, status)
		}
	}
	if wins != 1 || conflicts != 1 {
		t.Fatalf("concurrent PUTs on same base: wins=%d conflicts=%d, want exactly 1/1", wins, conflicts)
	}
	got := p3BookmarkNodes(t, server, token)
	if got.Version != 2 {
		t.Fatalf("version after race=%d, want 2 (single bump)", got.Version)
	}
	for _, n := range got.Nodes {
		if n.ID == "n1" && n.Title != winner {
			t.Fatalf("stored tree title=%q, want winner %q", n.Title, winner)
		}
	}
}

func TestConcurrentSnapshotSameBaseVersion(t *testing.T) {
	server := p3Server(t)
	defer server.Close()
	defer server.DB.Close()
	_, token := activateDevMode(t, server, "snap-race@example.com")

	status, resp, body := p3Snapshot(t, server, token, map[string]any{
		"base_version": 0, "tabs": []map[string]any{p3Tab("https://seed.example/")},
	})
	if status != http.StatusOK || resp.ServerVersion != 1 {
		t.Fatalf("seed snapshot: %d version=%d %s", status, resp.ServerVersion, body)
	}

	urls := []string{"https://writer-a.example/", "https://writer-b.example/"}
	statuses, _ := runConcurrent(t, 2, func(i int) (int, []byte, error) {
		return rawRequest("POST", server.URL+"/tabs/snapshot", token, map[string]any{
			"base_version": 1, "tabs": []map[string]any{p3Tab(urls[i])},
		})
	})
	wins, conflicts := 0, 0
	winner := ""
	for i, status := range statuses {
		switch status {
		case http.StatusOK:
			wins++
			winner = urls[i]
		case http.StatusConflict:
			conflicts++
		default:
			t.Fatalf("concurrent snapshot %d status=%d, want 200 or 409", i, status)
		}
	}
	if wins != 1 || conflicts != 1 {
		t.Fatalf("concurrent snapshots on same base: wins=%d conflicts=%d, want exactly 1/1", wins, conflicts)
	}
	current := gapCurrent(t, server, token, "")
	if current.ServerVersion != 2 || len(current.Devices) != 1 ||
		len(current.Devices[0].Tabs) != 1 || current.Devices[0].Tabs[0].URL != winner {
		t.Fatalf("current after race = %+v, want server_version 2 with winner tab %q", current, winner)
	}
}

// Legacy snapshots without base_version (published client paths) racing on
// the same device must all succeed with distinct, monotonic versions and
// no 500s; last writer wins the tab set.
func TestConcurrentSnapshotSameDeviceNoBaseVersion(t *testing.T) {
	server := p3Server(t)
	defer server.Close()
	defer server.DB.Close()
	_, token := activateDevMode(t, server, "snap-burst@example.com")

	const n = 8
	statuses, bodies := runConcurrent(t, n, func(i int) (int, []byte, error) {
		return rawRequest("POST", server.URL+"/tabs/snapshot", token, map[string]any{
			"tabs": []map[string]any{p3Tab("https://burst.example/")},
		})
	})
	seen := map[int64]bool{}
	for i, status := range statuses {
		if status != http.StatusOK {
			t.Fatalf("burst snapshot %d status=%d body=%s, want 200", i, status, bodies[i])
		}
		var resp models.SnapshotResponse
		if err := json.Unmarshal(bodies[i], &resp); err != nil {
			t.Fatal(err)
		}
		if seen[resp.ServerVersion] {
			t.Fatalf("duplicate server_version %d across concurrent snapshots", resp.ServerVersion)
		}
		seen[resp.ServerVersion] = true
	}
	if len(seen) != n {
		t.Fatalf("distinct versions=%d, want %d", len(seen), n)
	}
	current := gapCurrent(t, server, token, "")
	if current.ServerVersion != n || len(current.Devices) != 1 || len(current.Devices[0].Tabs) != 1 {
		t.Fatalf("current after burst = %+v, want server_version %d, one device, one tab", current, n)
	}
}
