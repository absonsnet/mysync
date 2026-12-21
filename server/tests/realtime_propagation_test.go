package tests_test

// Phase 2 regression tests: realtime through the real middleware stack,
// propagation notifications, purge monotonicity, history dedupe window,
// event-ack honesty, and clock-skew handling.

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"mysync-server/internal/config"
	"mysync-server/internal/models"
)

func devServer(t *testing.T) *TestServer {
	t.Helper()
	return setupTestServerWith(t, func(cfg *config.Config) {
		cfg.DevMode = true
		cfg.RateLimitPerMinute = 100000
	})
}

func wsURL(server *TestServer, token string) string {
	return "ws" + strings.TrimPrefix(server.URL, "http") + "/realtime/ws?token=" + token
}

func dialWS(t *testing.T, server *TestServer, token string) *websocket.Conn {
	t.Helper()
	header := http.Header{}
	header.Set("Origin", "chrome-extension://testextensionid")
	conn, resp, err := websocket.DefaultDialer.Dial(wsURL(server, token), header)
	if err != nil {
		status := 0
		if resp != nil {
			status = resp.StatusCode
		}
		t.Fatalf("WS dial through router failed (status %d): %v", status, err)
	}
	return conn
}

func readWSUntil(t *testing.T, conn *websocket.Conn, substr string) string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		conn.SetReadDeadline(deadline)
		_, msg, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("WS read waiting for %q: %v", substr, err)
		}
		if strings.Contains(string(msg), substr) {
			return string(msg)
		}
	}
	t.Fatalf("WS message %q not received", substr)
	return ""
}

// sseStream reads SSE data lines into a channel.
type sseStream struct {
	lines chan string
	resp  *http.Response
}

func openSSE(t *testing.T, server *TestServer, token string) *sseStream {
	t.Helper()
	req, _ := http.NewRequest("GET", server.URL+"/realtime/sse?token="+token, nil)
	req.Header.Set("Origin", "moz-extension://testextensionid")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("SSE connect: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("SSE status %d", resp.StatusCode)
	}
	s := &sseStream{lines: make(chan string, 64), resp: resp}
	go func() {
		defer close(s.lines)
		scanner := bufio.NewScanner(resp.Body)
		scanner.Buffer(make([]byte, 64*1024), 64*1024)
		for scanner.Scan() {
			s.lines <- scanner.Text()
		}
	}()
	return s
}

func (s *sseStream) waitFor(t *testing.T, substr string) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case line, ok := <-s.lines:
			if !ok {
				t.Fatalf("SSE closed waiting for %q", substr)
			}
			if strings.Contains(line, substr) {
				return
			}
		case <-deadline:
			t.Fatalf("SSE event %q not received", substr)
		}
	}
}

func uploadSnapshot(t *testing.T, server *TestServer, token, url string) models.SnapshotResponse {
	t.Helper()
	payload := map[string]any{
		"version": time.Now().UnixNano(),
		"tabs": []map[string]any{
			{"url": url, "title": "t", "window_id": 1, "last_active_at": time.Now()},
		},
	}
	buf, _ := json.Marshal(payload)
	status, body := authedRequest(t, "POST", server.URL+"/tabs/snapshot", token, buf)
	if status != http.StatusOK {
		t.Fatalf("snapshot: %d %s", status, body)
	}
	var out models.SnapshotResponse
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("decode snapshot: %v", err)
	}
	return out
}

func putBookmarks(t *testing.T, server *TestServer, token string, base int64, title string) (int64, int64) {
	t.Helper()
	url := "https://bookmark.example/"
	payload := models.BookmarksPutRequest{
		BaseVersion: &base,
		Nodes: []models.BookmarkNode{
			{ID: "root", Title: "Toolbar", Position: 0},
			{ID: "n1", ParentID: strPtr("root"), Title: title, URL: &url, Position: 0},
		},
	}
	buf, _ := json.Marshal(payload)
	status, body := authedRequest(t, "PUT", server.URL+"/bookmarks", token, buf)
	if status != http.StatusOK {
		t.Fatalf("PUT bookmarks: %d %s", status, body)
	}
	var out map[string]int64
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("decode bookmarks: %v", err)
	}
	return out["version"], out["changed"]
}

func strPtr(s string) *string { return &s }

// WS upgrade and SSE flush must work through the full middleware stack
// (the statusRecorder regression), and notifications must arrive.
func TestRealtimeThroughRouter(t *testing.T) {
	server := devServer(t)
	defer server.Close()
	defer server.DB.Close()
	_, tokenA := activateDevMode(t, server, "rt@example.com")
	_, tokenB := activateDevMode(t, server, "rt@example.com")

	ws := dialWS(t, server, tokenA)
	defer ws.Close()
	sse := openSSE(t, server, tokenA)
	defer sse.resp.Body.Close()
	sse.waitFor(t, `"connected"`)

	uploadSnapshot(t, server, tokenB, "https://realtime.example/")
	readWSUntil(t, ws, `"tab_change"`)
	sse.waitFor(t, `"tab_change"`)

	// Text ping is answered by the single writer goroutine.
	if err := ws.WriteMessage(websocket.TextMessage, []byte("ping")); err != nil {
		t.Fatalf("WS ping write: %v", err)
	}
	readWSUntil(t, ws, "pong")

	// Bookmark change propagates; an unchanged re-PUT does not notify.
	ver, changed := putBookmarks(t, server, tokenB, 0, "One")
	if changed != 1 {
		t.Fatalf("first bookmark PUT changed=%d, want 1", changed)
	}
	readWSUntil(t, ws, `"bookmark_change"`)
	sse.waitFor(t, `"bookmark_change"`)

	if _, changed := putBookmarks(t, server, tokenB, ver, "One"); changed != 0 {
		t.Fatalf("unchanged bookmark PUT changed=%d, want 0", changed)
	}
	select {
	case line := <-sse.lines:
		if strings.Contains(line, "bookmark_change") {
			t.Fatal("unchanged bookmark PUT must not notify")
		}
	case <-time.After(400 * time.Millisecond):
	}

	// History clear propagates.
	status, body := authedRequest(t, "POST", server.URL+"/history/clear", tokenB, nil)
	if status != http.StatusOK {
		t.Fatalf("history clear: %d %s", status, body)
	}
	sse.waitFor(t, `"history_cleared"`)
}

// Revoking a device closes its live WS and SSE streams.
func TestRealtimeRevocationClosesStreams(t *testing.T) {
	server := devServer(t)
	defer server.Close()
	defer server.DB.Close()
	_, tokenA := activateDevMode(t, server, "revoke-rt@example.com")
	deviceB, tokenB := activateDevMode(t, server, "revoke-rt@example.com")

	ws := dialWS(t, server, tokenB)
	defer ws.Close()
	sse := openSSE(t, server, tokenB)
	defer sse.resp.Body.Close()
	sse.waitFor(t, `"connected"`)

	status, body := authedRequest(t, "DELETE", server.URL+"/devices/"+deviceB, tokenA, nil)
	if status != http.StatusOK {
		t.Fatalf("revoke: %d %s", status, body)
	}

	readWSUntil(t, ws, `"device_revoked"`)
	ws.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, _, err := ws.ReadMessage(); err == nil {
		t.Fatal("WS should close after revocation")
	}

	sse.waitFor(t, `"device_revoked"`)
	deadline := time.After(5 * time.Second)
	for {
		select {
		case _, ok := <-sse.lines:
			if !ok {
				return // stream closed
			}
		case <-deadline:
			t.Fatal("SSE should close after revocation")
		}
	}
}

// Per-device connection cap rejects excess streams.
func TestRealtimeConnectionCap(t *testing.T) {
	server := devServer(t)
	defer server.Close()
	defer server.DB.Close()
	_, token := activateDevMode(t, server, "cap@example.com")

	var conns []*websocket.Conn
	for i := 0; i < 4; i++ {
		conns = append(conns, dialWS(t, server, token))
	}
	defer func() {
		for _, c := range conns {
			c.Close()
		}
	}()

	header := http.Header{}
	header.Set("Origin", "chrome-extension://testextensionid")
	_, resp, err := websocket.DefaultDialer.Dial(wsURL(server, token), header)
	if err == nil {
		t.Fatal("5th WS connection for one device should be rejected")
	}
	if resp == nil || resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("expected 429 over cap, got resp=%v err=%v", resp, err)
	}
}

// Concurrent connect/disconnect/notify must not panic or race (run with
// -race where the toolchain allows).
func TestRealtimeConcurrentStress(t *testing.T) {
	server := devServer(t)
	defer server.Close()
	defer server.DB.Close()
	_, tokenA := activateDevMode(t, server, "stress@example.com")
	_, tokenB := activateDevMode(t, server, "stress@example.com")

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			for j := 0; j < 10; j++ {
				header := http.Header{}
				header.Set("Origin", "chrome-extension://testextensionid")
				conn, _, err := websocket.DefaultDialer.Dial(wsURL(server, tokenA), header)
				if err == nil {
					conn.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
					_, _, _ = conn.ReadMessage()
					_ = conn.WriteMessage(websocket.TextMessage, []byte("ping"))
					conn.Close()
				}
				req, _ := http.NewRequest("GET", server.URL+"/realtime/sse?token="+tokenA, nil)
				if resp, err := http.DefaultClient.Do(req); err == nil {
					resp.Body.Close()
				}
			}
		}(i)
	}
	for i := 0; i < 20; i++ {
		uploadSnapshot(t, server, tokenB, fmt.Sprintf("https://stress.example/%d", i))
	}
	wg.Wait()
}

// Purge moves versions forward so incremental clients see the empty state.
func TestPurgeMonotonicVersions(t *testing.T) {
	server := devServer(t)
	defer server.Close()
	defer server.DB.Close()
	deviceA, tokenA := activateDevMode(t, server, "purge2@example.com")
	_, tokenB := activateDevMode(t, server, "purge2@example.com")

	snap := uploadSnapshot(t, server, tokenA, "https://purge.example/")
	bmVer, _ := putBookmarks(t, server, tokenA, 0, "Keep?")

	sse := openSSE(t, server, tokenB)
	defer sse.resp.Body.Close()
	sse.waitFor(t, `"connected"`)

	status, body := authedRequest(t, "POST", server.URL+"/account/purge-synced-data", tokenA, nil)
	if status != http.StatusOK {
		t.Fatalf("purge: %d %s", status, body)
	}
	var purgeOut map[string]interface{}
	if err := json.Unmarshal(body, &purgeOut); err != nil {
		t.Fatalf("decode purge: %v", err)
	}
	purgeVersion := int64(purgeOut["server_version"].(float64))
	if purgeVersion <= snap.ServerVersion {
		t.Fatalf("purge version %d must exceed pre-purge %d", purgeVersion, snap.ServerVersion)
	}
	sse.waitFor(t, `"data_purged"`)

	// Incremental pull from the pre-purge cursor returns devices (empty).
	status, body = authedRequest(t, "GET",
		fmt.Sprintf("%s/tabs/current?since=%d", server.URL, snap.ServerVersion), tokenB, nil)
	if status != http.StatusOK {
		t.Fatalf("current since: %d %s", status, body)
	}
	var current models.TabsCurrentResponse
	if err := json.Unmarshal(body, &current); err != nil {
		t.Fatalf("decode current: %v", err)
	}
	foundEmpty := false
	for _, dev := range current.Devices {
		if dev.DeviceID == deviceA && len(dev.Tabs) == 0 && dev.Version == purgeVersion {
			foundEmpty = true
		}
	}
	if !foundEmpty {
		t.Fatalf("incremental pull after purge must include purged device empty at version %d; got %+v",
			purgeVersion, current.Devices)
	}

	// Bookmark version moved past the old base; tree is empty.
	status, body = authedRequest(t, "GET", server.URL+"/bookmarks", tokenB, nil)
	if status != http.StatusOK {
		t.Fatalf("get bookmarks: %d %s", status, body)
	}
	var bm models.BookmarksResponse
	if err := json.Unmarshal(body, &bm); err != nil {
		t.Fatalf("decode bookmarks: %v", err)
	}
	if bm.Version <= bmVer {
		t.Fatalf("bookmark version after purge %d must exceed %d", bm.Version, bmVer)
	}
	if len(bm.Nodes) != 0 {
		t.Fatalf("bookmark nodes after purge = %d, want 0", len(bm.Nodes))
	}
}

// since=0 returns every device, including one that never synced (version 0).
func TestCurrentTabsSinceZeroIncludesUnsyncedDevice(t *testing.T) {
	server := devServer(t)
	defer server.Close()
	defer server.DB.Close()
	deviceA, tokenA := activateDevMode(t, server, "since0@example.com")

	status, body := authedRequest(t, "GET", server.URL+"/tabs/current", tokenA, nil)
	if status != http.StatusOK {
		t.Fatalf("current: %d %s", status, body)
	}
	var current models.TabsCurrentResponse
	if err := json.Unmarshal(body, &current); err != nil {
		t.Fatalf("decode: %v", err)
	}
	for _, dev := range current.Devices {
		if dev.DeviceID == deviceA {
			return
		}
	}
	t.Fatalf("since=0 must include unsynced device; got %+v", current.Devices)
}

func postEvents(t *testing.T, server *TestServer, token string, events []map[string]any) models.EventsResponse {
	t.Helper()
	buf, _ := json.Marshal(map[string]any{"events": events})
	status, body := authedRequest(t, "POST", server.URL+"/tabs/events", token, buf)
	if status != http.StatusOK {
		t.Fatalf("POST events: %d %s", status, body)
	}
	var out models.EventsResponse
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("decode events response: %v", err)
	}
	return out
}

// Older same-URL visits backfill even when a recent row exists; true
// near-duplicates still dedupe.
func TestHistoryBackfillDedupeWindow(t *testing.T) {
	server := devServer(t)
	defer server.Close()
	defer server.DB.Close()
	_, token := activateDevMode(t, server, "dedupe@example.com")
	now := time.Now()
	url := "https://dedupe.example/page"
	hist := func(at time.Time, cid string) map[string]any {
		return map[string]any{
			"event_type": "history", "url": url, "title": "p",
			"window_id": 0, "tab_correlation_id": cid, "occurred_at": at,
		}
	}

	if out := postEvents(t, server, token, []map[string]any{hist(now, "hist:1")}); out.AppliedCount != 1 {
		t.Fatalf("recent visit applied=%d, want 1", out.AppliedCount)
	}
	if out := postEvents(t, server, token, []map[string]any{hist(now.Add(-7*24*time.Hour), "hist:2")}); out.AppliedCount != 1 {
		t.Fatalf("7-day-old visit applied=%d, want 1 (dedupe lower bound)", out.AppliedCount)
	}
	if out := postEvents(t, server, token, []map[string]any{hist(now.Add(10*time.Second), "hist:3")}); out.AppliedCount != 0 {
		t.Fatalf("near-duplicate applied=%d, want 0", out.AppliedCount)
	}
	if out := postEvents(t, server, token, []map[string]any{hist(now.Add(-7*24*time.Hour+10*time.Second), "hist:4")}); out.AppliedCount != 0 {
		t.Fatalf("near-duplicate of old visit applied=%d, want 0", out.AppliedCount)
	}
}

// Failed events are named in the response and acknowledgement is honest.
func TestEventsAckHonesty(t *testing.T) {
	server := devServer(t)
	defer server.Close()
	defer server.DB.Close()
	_, token := activateDevMode(t, server, "ack@example.com")
	now := time.Now()

	out := postEvents(t, server, token, []map[string]any{
		{"event_type": "history", "url": "https://ack.example/", "title": "ok",
			"window_id": 0, "tab_correlation_id": "hist:ack", "occurred_at": now},
		{"event_type": "bogus", "url": "https://ack.example/2", "occurred_at": now},
		{"event_type": "history", "url": "", "occurred_at": now},
	})
	if out.Acknowledged {
		t.Fatal("acknowledged must be false when events failed")
	}
	if out.AppliedCount != 1 {
		t.Fatalf("applied=%d, want 1", out.AppliedCount)
	}
	if out.FailedCount != 2 || len(out.FailedEvents) != 2 {
		t.Fatalf("failed_count=%d len=%d, want 2/2", out.FailedCount, len(out.FailedEvents))
	}
	if out.FailedEvents[0].Index != 1 || out.FailedEvents[1].Index != 2 {
		t.Fatalf("failed indexes = %d,%d want 1,2",
			out.FailedEvents[0].Index, out.FailedEvents[1].Index)
	}
	for _, f := range out.FailedEvents {
		if f.Retryable {
			t.Fatalf("event %d should be non-retryable: %+v", f.Index, f)
		}
	}

	// Clean batch acknowledges.
	out = postEvents(t, server, token, []map[string]any{
		{"event_type": "history", "url": "https://ack.example/clean", "title": "ok",
			"window_id": 0, "tab_correlation_id": "hist:ack2", "occurred_at": now},
	})
	if !out.Acknowledged || out.FailedCount != 0 {
		t.Fatalf("clean batch ack=%v failed=%d", out.Acknowledged, out.FailedCount)
	}
}

// Client clock behind the server must not freeze tabs; stale close must
// not delete a reopened tab; far-future timestamps are clamped.
func TestClockSkewHandling(t *testing.T) {
	server := devServer(t)
	defer server.Close()
	defer server.DB.Close()
	_, token := activateDevMode(t, server, "skew@example.com")
	now := time.Now()

	// Snapshot as a device whose clock is 2h behind would send it.
	payload := map[string]any{
		"version": now.UnixNano(),
		"tabs": []map[string]any{
			{"tab_id": 42, "url": "https://skew.example/a", "title": "a",
				"window_id": 1, "last_active_at": now.Add(-2 * time.Hour)},
		},
	}
	buf, _ := json.Marshal(payload)
	if status, body := authedRequest(t, "POST", server.URL+"/tabs/snapshot", token, buf); status != http.StatusOK {
		t.Fatalf("snapshot: %d %s", status, body)
	}
	sum := sha256.Sum256([]byte("id:42"))
	cid := hex.EncodeToString(sum[:8])

	currentURL := func() string {
		status, body := authedRequest(t, "GET", server.URL+"/tabs/current", token, nil)
		if status != http.StatusOK {
			t.Fatalf("current: %d %s", status, body)
		}
		var current models.TabsCurrentResponse
		if err := json.Unmarshal(body, &current); err != nil {
			t.Fatalf("decode current: %v", err)
		}
		for _, dev := range current.Devices {
			for _, tab := range dev.Tabs {
				return tab.URL
			}
		}
		return ""
	}

	// Navigation 1h ago on the device clock (after its snapshot, before
	// server receipt): must apply, not be judged stale vs server time.
	postEvents(t, server, token, []map[string]any{
		{"event_type": "update", "url": "https://skew.example/b", "title": "b",
			"window_id": 1, "tab_correlation_id": cid, "occurred_at": now.Add(-time.Hour)},
	})
	if got := currentURL(); got != "https://skew.example/b" {
		t.Fatalf("skewed-clock navigation not applied, current=%q", got)
	}

	// Delayed close from before that navigation must not delete the tab.
	postEvents(t, server, token, []map[string]any{
		{"event_type": "close", "url": "https://skew.example/a", "title": "a",
			"window_id": 1, "tab_correlation_id": cid, "occurred_at": now.Add(-90 * time.Minute)},
	})
	if got := currentURL(); got != "https://skew.example/b" {
		t.Fatalf("stale close deleted reopened tab, current=%q", got)
	}

	// Far-future event is clamped, so a following sane event still wins.
	postEvents(t, server, token, []map[string]any{
		{"event_type": "update", "url": "https://skew.example/future", "title": "f",
			"window_id": 1, "tab_correlation_id": cid, "occurred_at": now.Add(24 * time.Hour)},
	})
	postEvents(t, server, token, []map[string]any{
		{"event_type": "update", "url": "https://skew.example/after", "title": "after",
			"window_id": 1, "tab_correlation_id": cid, "occurred_at": time.Now().Add(time.Minute)},
	})
	if got := currentURL(); got != "https://skew.example/after" {
		t.Fatalf("future-clamped event blocked later event, current=%q", got)
	}
}
