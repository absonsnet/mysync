package tests_test

// Send-link-to-device: queue for another device of the same account,
// fetch pending on the target only, ack deletes, expiry purges, and
// the realtime nudge reaches only the target device.

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"mysync-server/internal/models"
)

func sendSharedLink(t *testing.T, server *TestServer, token, targetID, rawURL, title string) (int, []byte) {
	t.Helper()
	body, _ := json.Marshal(models.SharedLinkCreateRequest{
		TargetDeviceID: targetID, URL: rawURL, Title: title,
	})
	return authedRequest(t, "POST", server.URL+"/shared-links", token, body)
}

func pendingSharedLinks(t *testing.T, server *TestServer, token string) []models.SharedLink {
	t.Helper()
	status, body := authedRequest(t, "GET", server.URL+"/shared-links/pending", token, nil)
	if status != http.StatusOK {
		t.Fatalf("pending status=%d body=%s", status, body)
	}
	var out models.SharedLinksResponse
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("decode pending: %v (%s)", err, body)
	}
	if out.Links == nil {
		t.Fatalf("pending links must be [] not null: %s", body)
	}
	return out.Links
}

func TestSharedLinkSendFetchAck(t *testing.T) {
	server := webServer(t)
	defer server.Close()
	defer server.DB.Close()

	sender := makeDevice(t, server, "links@example.com", "Laptop Chrome", "chrome")
	target := makeDevice(t, server, "links@example.com", "Desktop Firefox", "firefox")
	third := makeDevice(t, server, "links@example.com", "Tablet Chrome", "chrome")

	before := time.Now().UTC()
	status, body := sendSharedLink(t, server, sender.DeviceToken, target.DeviceID,
		"https://example.com/article", "An article")
	if status != http.StatusCreated {
		t.Fatalf("send status=%d body=%s", status, body)
	}
	var created struct {
		Link models.SharedLink `json:"link"`
	}
	if err := json.Unmarshal(body, &created); err != nil {
		t.Fatalf("decode created: %v", err)
	}
	link := created.Link
	if link.ID == "" || link.SenderDeviceID != sender.DeviceID ||
		link.SenderDeviceName != "Laptop Chrome" ||
		link.TargetDeviceID != target.DeviceID ||
		link.URL != "https://example.com/article" || link.Title != "An article" {
		t.Fatalf("created link wrong: %+v", link)
	}
	// ~7 day expiry.
	if link.ExpiresAt.Before(before.Add(6*24*time.Hour)) ||
		link.ExpiresAt.After(time.Now().UTC().Add(8*24*time.Hour)) {
		t.Errorf("expires_at %v is not ~7d out", link.ExpiresAt)
	}

	// Fetch is for the target device only: sender and a third device
	// of the same account see nothing.
	if got := pendingSharedLinks(t, server, sender.DeviceToken); len(got) != 0 {
		t.Errorf("sender pending = %v, want empty", got)
	}
	if got := pendingSharedLinks(t, server, third.DeviceToken); len(got) != 0 {
		t.Errorf("third device pending = %v, want empty", got)
	}
	got := pendingSharedLinks(t, server, target.DeviceToken)
	if len(got) != 1 || got[0].ID != link.ID ||
		got[0].SenderDeviceName != "Laptop Chrome" {
		t.Fatalf("target pending = %+v, want the one link from Laptop Chrome", got)
	}

	// Only the target can ack; sender/third attempts are 404 and the
	// row survives them.
	for _, tok := range []string{sender.DeviceToken, third.DeviceToken} {
		status, _ := authedRequest(t, "POST",
			server.URL+"/shared-links/"+link.ID+"/ack", tok, []byte(`{}`))
		if status != http.StatusNotFound {
			t.Errorf("non-target ack status=%d, want 404", status)
		}
	}
	if got := pendingSharedLinks(t, server, target.DeviceToken); len(got) != 1 {
		t.Fatalf("link vanished after non-target ack attempts: %v", got)
	}

	// Target ack deletes; a second ack is 404 (already handled).
	status, _ = authedRequest(t, "POST",
		server.URL+"/shared-links/"+link.ID+"/ack", target.DeviceToken, []byte(`{}`))
	if status != http.StatusOK {
		t.Fatalf("target ack status=%d", status)
	}
	if got := pendingSharedLinks(t, server, target.DeviceToken); len(got) != 0 {
		t.Errorf("pending after ack = %v, want empty", got)
	}
	status, _ = authedRequest(t, "POST",
		server.URL+"/shared-links/"+link.ID+"/ack", target.DeviceToken, []byte(`{}`))
	if status != http.StatusNotFound {
		t.Errorf("second ack status=%d, want 404", status)
	}
}

func TestSharedLinkCrossAccountRejected(t *testing.T) {
	server := webServer(t)
	defer server.Close()
	defer server.DB.Close()

	sender := makeDevice(t, server, "owner@example.com", "Owner Laptop", "chrome")
	other := makeDevice(t, server, "other@example.com", "Other Desktop", "firefox")

	// A device of another account is indistinguishable from nonexistent.
	status, body := sendSharedLink(t, server, sender.DeviceToken, other.DeviceID,
		"https://example.com/", "x")
	if status != http.StatusNotFound {
		t.Fatalf("cross-account send status=%d body=%s, want 404", status, body)
	}
	status, _ = sendSharedLink(t, server, sender.DeviceToken,
		"00000000-0000-0000-0000-000000000000", "https://example.com/", "x")
	if status != http.StatusNotFound {
		t.Errorf("nonexistent target status=%d, want 404", status)
	}
	if got := pendingSharedLinks(t, server, other.DeviceToken); len(got) != 0 {
		t.Errorf("other account received links: %v", got)
	}

	// Unauthenticated send/fetch/ack are refused.
	for _, tc := range []struct{ method, path string }{
		{"POST", "/shared-links"},
		{"GET", "/shared-links/pending"},
		{"POST", "/shared-links/whatever/ack"},
	} {
		req, _ := http.NewRequest(tc.method, server.URL+tc.path, strings.NewReader(`{}`))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("unauth %s %s status=%d, want 401", tc.method, tc.path, resp.StatusCode)
		}
	}
}

func TestSharedLinkValidation(t *testing.T) {
	server := webServer(t)
	defer server.Close()
	defer server.DB.Close()

	sender := makeDevice(t, server, "valid@example.com", "Sender", "chrome")
	target := makeDevice(t, server, "valid@example.com", "Target", "firefox")

	for _, rawURL := range []string{
		"javascript:alert(1)",
		"data:text/html,<script>alert(1)</script>",
		"file:///etc/passwd",
		"chrome://settings/",
		"about:blank",
		"ftp://example.com/file",
		"https:///no-host",
		"not a url",
		"",
		"https://example.com/" + strings.Repeat("a", 20000),
	} {
		status, body := sendSharedLink(t, server, sender.DeviceToken,
			target.DeviceID, rawURL, "x")
		if status != http.StatusBadRequest {
			t.Errorf("send %q status=%d body=%s, want 400", rawURL, status, body)
		}
	}

	// Self-send and missing target are refused.
	if status, _ := sendSharedLink(t, server, sender.DeviceToken,
		sender.DeviceID, "https://example.com/", "x"); status != http.StatusBadRequest {
		t.Errorf("self-send status=%d, want 400", status)
	}
	if status, _ := sendSharedLink(t, server, sender.DeviceToken,
		"", "https://example.com/", "x"); status != http.StatusBadRequest {
		t.Errorf("missing target status=%d, want 400", status)
	}
	if got := pendingSharedLinks(t, server, target.DeviceToken); len(got) != 0 {
		t.Errorf("invalid sends were stored: %v", got)
	}

	// Over-long titles are truncated to the cap, not refused.
	status, body := sendSharedLink(t, server, sender.DeviceToken, target.DeviceID,
		"https://example.com/long", strings.Repeat("é", 3000))
	if status != http.StatusCreated {
		t.Fatalf("long-title send status=%d body=%s", status, body)
	}
	got := pendingSharedLinks(t, server, target.DeviceToken)
	if len(got) != 1 || utf8.RuneCountInString(got[0].Title) != 1024 {
		t.Errorf("title not truncated to 1024 runes: %d links, title runes=%d",
			len(got), utf8.RuneCountInString(got[0].Title))
	}

	// Control characters in the title are flattened for the
	// receiver's notification.
	if status, _ := sendSharedLink(t, server, sender.DeviceToken, target.DeviceID,
		"https://example.com/ctrl", "line one\nline two\t!"); status != http.StatusCreated {
		t.Fatalf("control-title send status=%d", status)
	}
	got = pendingSharedLinks(t, server, target.DeviceToken)
	found := false
	for _, l := range got {
		if l.URL == "https://example.com/ctrl" {
			found = true
			if l.Title != "line one line two !" {
				t.Errorf("title not flattened: %q", l.Title)
			}
		}
	}
	if !found {
		t.Error("control-title link not pending")
	}

	// A revoked target can no longer be sent to.
	status, _ = authedRequest(t, "DELETE",
		server.URL+"/devices/"+target.DeviceID, sender.DeviceToken, nil)
	if status != http.StatusOK {
		t.Fatalf("revoke target status=%d", status)
	}
	if status, _ := sendSharedLink(t, server, sender.DeviceToken,
		target.DeviceID, "https://example.com/", "x"); status != http.StatusNotFound {
		t.Errorf("send to revoked target status=%d, want 404", status)
	}
}

func TestSharedLinkExpiryPurged(t *testing.T) {
	server := webServer(t)
	defer server.Close()
	defer server.DB.Close()

	sender := makeDevice(t, server, "expiry@example.com", "Sender", "chrome")
	target := makeDevice(t, server, "expiry@example.com", "Target", "firefox")

	if status, body := sendSharedLink(t, server, sender.DeviceToken,
		target.DeviceID, "https://example.com/old", "old"); status != http.StatusCreated {
		t.Fatalf("send status=%d body=%s", status, body)
	}
	if status, body := sendSharedLink(t, server, sender.DeviceToken,
		target.DeviceID, "https://example.com/fresh", "fresh"); status != http.StatusCreated {
		t.Fatalf("send status=%d body=%s", status, body)
	}

	// Age the first link past its expiry, as 7 days passing would.
	if _, err := server.DB.Exec(
		`UPDATE shared_links SET expires_at = ? WHERE url = ?`,
		time.Now().UTC().Add(-time.Hour), "https://example.com/old",
	); err != nil {
		t.Fatal(err)
	}

	got := pendingSharedLinks(t, server, target.DeviceToken)
	if len(got) != 1 || got[0].URL != "https://example.com/fresh" {
		t.Fatalf("pending after expiry = %+v, want only the fresh link", got)
	}
	var rows int
	if err := server.DB.QueryRow(`SELECT COUNT(*) FROM shared_links`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 1 {
		t.Errorf("expired row not purged: %d rows remain", rows)
	}
}

func TestSharedLinkRateLimit(t *testing.T) {
	server := webServer(t)
	defer server.Close()
	defer server.DB.Close()

	sender := makeDevice(t, server, "flood@example.com", "Sender", "chrome")
	target := makeDevice(t, server, "flood@example.com", "Target", "firefox")

	// 60 sends per hour per sender device; the 61st is refused.
	for i := 0; i < 60; i++ {
		status, body := sendSharedLink(t, server, sender.DeviceToken,
			target.DeviceID, "https://example.com/", "x")
		if status != http.StatusCreated {
			t.Fatalf("send %d status=%d body=%s", i+1, status, body)
		}
	}
	status, _ := sendSharedLink(t, server, sender.DeviceToken,
		target.DeviceID, "https://example.com/", "x")
	if status != http.StatusTooManyRequests {
		t.Errorf("61st send status=%d, want 429", status)
	}
}

func TestSharedLinkRealtimeTargeted(t *testing.T) {
	server := webServer(t)
	defer server.Close()
	defer server.DB.Close()

	sender := makeDevice(t, server, "rt@example.com", "Sender Laptop", "chrome")
	target := makeDevice(t, server, "rt@example.com", "Target Desktop", "firefox")
	bystander := makeDevice(t, server, "rt@example.com", "Bystander", "chrome")

	targetWS := dialWS(t, server, target.DeviceToken)
	defer targetWS.Close()
	bystanderWS := dialWS(t, server, bystander.DeviceToken)
	defer bystanderWS.Close()
	// Let both registrations settle before sending.
	time.Sleep(100 * time.Millisecond)

	if status, body := sendSharedLink(t, server, sender.DeviceToken,
		target.DeviceID, "https://example.com/live", "Live link"); status != http.StatusCreated {
		t.Fatalf("send status=%d body=%s", status, body)
	}

	msg := readWSUntil(t, targetWS, `"shared_link"`)
	for _, want := range []string{
		`"sender_device_name":"Sender Laptop"`,
		`"url":"https://example.com/live"`,
		`"title":"Live link"`,
		`"target_device_id":"` + target.DeviceID + `"`,
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("realtime payload missing %s: %s", want, msg)
		}
	}

	// The bystander device of the same account must not receive it.
	bystanderWS.SetReadDeadline(time.Now().Add(600 * time.Millisecond))
	if _, data, err := bystanderWS.ReadMessage(); err == nil {
		t.Errorf("bystander received a shared-link event: %s", data)
	}
}
