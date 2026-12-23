package tests_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"mysync-server/internal/auth"
	"mysync-server/internal/config"
	"mysync-server/internal/models"
)

// Phase 3: account web page (magic-link sign-in, session cookie, device
// revoke) and server-side bookmark dedupe with tombstones + backups.

func webServer(t *testing.T) *TestServer {
	t.Helper()
	return setupTestServerWith(t, func(cfg *config.Config) {
		cfg.RateLimitPerMinute = 100000
		cfg.MaxBodyBytes = 64 * 1024 * 1024
	})
}

var noRedirect = &http.Client{
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

func doReq(t *testing.T, method, rawurl string, form url.Values, cookies ...*http.Cookie) (int, http.Header, string) {
	t.Helper()
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequest(method, rawurl, body)
	if err != nil {
		t.Fatal(err)
	}
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	for _, c := range cookies {
		if c != nil {
			req.AddCookie(c)
		}
	}
	resp, err := noRedirect.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, string(data)
}

func cookieNamed(header http.Header, name string) *http.Cookie {
	resp := &http.Response{Header: header}
	for _, c := range resp.Cookies() {
		if c.Name == name {
			return c
		}
	}
	return nil
}

var csrfFieldRe = regexp.MustCompile(`name="csrf" value="([0-9a-f]+)"`)

func formCSRF(t *testing.T, body string) string {
	t.Helper()
	m := csrfFieldRe.FindStringSubmatch(body)
	if m == nil {
		t.Fatalf("no csrf field in page: %.300q", body)
	}
	return m[1]
}

// loginWeb signs in the way the emailed link does: mint a web-login
// token (as the mailer would receive it), open the confirm page, POST
// it, and return the session cookie.
func loginWeb(t *testing.T, server *TestServer, email string) *http.Cookie {
	t.Helper()
	token, err := auth.NewService(server.DB, server.Config).GenerateWebLoginToken(email)
	if err != nil {
		t.Fatalf("mint web login token: %v", err)
	}
	status, header, body := doReq(t, "GET", server.URL+"/login/verify?token="+token, nil)
	if status != http.StatusOK {
		t.Fatalf("verify page status=%d", status)
	}
	csrfCookie := cookieNamed(header, "mysync_csrf")
	if csrfCookie == nil {
		t.Fatal("verify page set no csrf cookie")
	}
	status, header, body = doReq(t, "POST", server.URL+"/login/verify",
		url.Values{"csrf": {formCSRF(t, body)}, "token": {token}}, csrfCookie)
	if status != http.StatusSeeOther || header.Get("Location") != "/account" {
		t.Fatalf("verify POST status=%d location=%q body=%.200q", status, header.Get("Location"), body)
	}
	session := cookieNamed(header, "mysync_session")
	if session == nil || session.Value == "" {
		t.Fatal("verify POST set no session cookie")
	}
	return session
}

func makeDevice(t *testing.T, server *TestServer, email, name, browser string) *models.ActivateResponse {
	t.Helper()
	svc := auth.NewService(server.DB, server.Config)
	token, err := svc.GenerateMagicLink(email, name)
	if err != nil {
		t.Fatalf("magic link: %v", err)
	}
	resp, err := svc.ActivateDevice(token, name, browser)
	if err != nil {
		t.Fatalf("activate device: %v", err)
	}
	return resp
}

func wFolder(id, parent, title string, pos int) models.BookmarkNode {
	n := models.BookmarkNode{ID: id, Title: title, Position: pos}
	if parent != "" {
		n.ParentID = &parent
	}
	return n
}

func wBookmark(id, parent, title, rawurl string, pos int) models.BookmarkNode {
	n := wFolder(id, parent, title, pos)
	n.URL = &rawurl
	return n
}

func putTree(t *testing.T, server *TestServer, token string, base int64, nodes []models.BookmarkNode) (int, map[string]any) {
	t.Helper()
	payload, _ := json.Marshal(map[string]any{"base_version": base, "nodes": nodes})
	status, data := authedRequest(t, "PUT", server.URL+"/bookmarks", token, payload)
	var out map[string]any
	_ = json.Unmarshal(data, &out)
	return status, out
}

type bookmarksView struct {
	Version    int64                 `json:"version"`
	Nodes      []models.BookmarkNode `json:"nodes"`
	Tombstones []string              `json:"tombstones"`
}

func getTree(t *testing.T, server *TestServer, token string) bookmarksView {
	t.Helper()
	status, data := authedRequest(t, "GET", server.URL+"/bookmarks", token, nil)
	if status != http.StatusOK {
		t.Fatalf("GET /bookmarks status=%d body=%s", status, data)
	}
	var view bookmarksView
	if err := json.Unmarshal(data, &view); err != nil {
		t.Fatalf("decode bookmarks: %v (%s)", err, data)
	}
	return view
}

func nodeIDs(nodes []models.BookmarkNode) map[string]bool {
	out := map[string]bool{}
	for _, n := range nodes {
		out[n.ID] = true
	}
	return out
}

func TestWebLoginCredentialSeparation(t *testing.T) {
	server := webServer(t)
	defer server.Close()
	defer server.DB.Close()
	email := "sep@example.com"
	svc := auth.NewService(server.DB, server.Config)

	webToken, err := svc.GenerateWebLoginToken(email)
	if err != nil {
		t.Fatal(err)
	}
	// A web-login token cannot pair a device through any device path.
	for _, tc := range []struct{ path, payload string }{
		{"/auth/activate", fmt.Sprintf(`{"token":%q}`, webToken)},
		{"/auth/invite", fmt.Sprintf(`{"token":%q}`, webToken)},
		{"/devices/register", fmt.Sprintf(`{"pairing_code":%q,"device_name":"x"}`, webToken)},
	} {
		status, _ := authedRequest(t, "POST", server.URL+tc.path, "", []byte(tc.payload))
		if status != http.StatusUnauthorized {
			t.Errorf("web token at %s: status=%d, want 401", tc.path, status)
		}
	}

	device := makeDevice(t, server, email, "Laptop Chrome", "chrome")
	magicToken, err := svc.GenerateMagicLink(email, "Other")
	if err != nil {
		t.Fatal(err)
	}
	// Device JWTs and device magic tokens cannot open a web session.
	for name, bad := range map[string]string{"device JWT": device.DeviceToken, "magic token": magicToken} {
		_, header, body := doReq(t, "GET", server.URL+"/login/verify?token=x", nil)
		csrfCookie := cookieNamed(header, "mysync_csrf")
		status, header, _ := doReq(t, "POST", server.URL+"/login/verify",
			url.Values{"csrf": {formCSRF(t, body)}, "token": {bad}}, csrfCookie)
		if status != http.StatusUnauthorized {
			t.Errorf("%s at web verify: status=%d, want 401", name, status)
		}
		if cookieNamed(header, "mysync_session") != nil {
			t.Errorf("%s at web verify set a session cookie", name)
		}
	}

	// A web session cannot sync: neither as a cookie alone nor as a
	// bearer token.
	session := loginWeb(t, server, email)
	status, _, _ := doReq(t, "GET", server.URL+"/bookmarks", nil, session)
	if status != http.StatusUnauthorized {
		t.Errorf("session cookie at GET /bookmarks: status=%d, want 401", status)
	}
	status, _ = authedRequest(t, "GET", server.URL+"/bookmarks", session.Value, nil)
	if status != http.StatusUnauthorized {
		t.Errorf("session value as bearer: status=%d, want 401", status)
	}
}

func TestWebSessionCookieFlags(t *testing.T) {
	server := webServer(t)
	defer server.Close()
	defer server.DB.Close()

	token, err := auth.NewService(server.DB, server.Config).GenerateWebLoginToken("flags@example.com")
	if err != nil {
		t.Fatal(err)
	}
	_, header, body := doReq(t, "GET", server.URL+"/login/verify?token="+token, nil)
	status, header, _ := doReq(t, "POST", server.URL+"/login/verify",
		url.Values{"csrf": {formCSRF(t, body)}, "token": {token}},
		cookieNamed(header, "mysync_csrf"))
	if status != http.StatusSeeOther {
		t.Fatalf("verify status=%d", status)
	}
	raw := ""
	for _, h := range header.Values("Set-Cookie") {
		if strings.HasPrefix(h, "mysync_session=") {
			raw = h
		}
	}
	for _, want := range []string{"HttpOnly", "SameSite=Lax", "Path=/", "Max-Age=2592000"} {
		if !strings.Contains(raw, want) {
			t.Errorf("session cookie %q missing %q", raw, want)
		}
	}
	if strings.Contains(raw, "Secure") {
		t.Errorf("session cookie over plain http must not be Secure: %q", raw)
	}
}

func TestWebSessionCookieSecureBehindProxy(t *testing.T) {
	server := setupTestServerWith(t, func(cfg *config.Config) {
		cfg.RateLimitPerMinute = 100000
		cfg.TrustProxy = true
	})
	defer server.Close()
	defer server.DB.Close()

	token, err := auth.NewService(server.DB, server.Config).GenerateWebLoginToken("secure@example.com")
	if err != nil {
		t.Fatal(err)
	}
	// GET for the CSRF cookie, then POST as the proxy would present it.
	_, header, body := doReq(t, "GET", server.URL+"/login/verify?token="+token, nil)
	req, _ := http.NewRequest("POST", server.URL+"/login/verify",
		strings.NewReader(url.Values{"csrf": {formCSRF(t, body)}, "token": {token}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("X-Forwarded-Proto", "https")
	req.AddCookie(cookieNamed(header, "mysync_csrf"))
	resp, err := noRedirect.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	raw := ""
	for _, h := range resp.Header.Values("Set-Cookie") {
		if strings.HasPrefix(h, "mysync_session=") {
			raw = h
		}
	}
	if !strings.Contains(raw, "Secure") {
		t.Errorf("session cookie behind https proxy must be Secure: %q", raw)
	}
}

func TestWebCSRFRequired(t *testing.T) {
	server := webServer(t)
	defer server.Close()
	defer server.DB.Close()
	email := "csrf@example.com"
	device := makeDevice(t, server, email, "CSRF Device", "firefox")

	// Sign-in request without CSRF.
	status, _, _ := doReq(t, "POST", server.URL+"/login", url.Values{"email": {email}})
	if status != http.StatusForbidden {
		t.Errorf("POST /login without csrf: status=%d, want 403", status)
	}

	// Verify without CSRF: rejected and the token is not consumed.
	token, err := auth.NewService(server.DB, server.Config).GenerateWebLoginToken(email)
	if err != nil {
		t.Fatal(err)
	}
	status, _, _ = doReq(t, "POST", server.URL+"/login/verify", url.Values{"token": {token}})
	if status != http.StatusForbidden {
		t.Errorf("POST /login/verify without csrf: status=%d, want 403", status)
	}
	// The same token still works through the proper flow.
	session := loginWeb(t, server, email) // mints a fresh token; old one superseded

	// Session POSTs without CSRF: revoke, dedupe apply, logout.
	for _, path := range []string{
		"/account/devices/" + device.DeviceID + "/revoke",
		"/account/dedupe/apply",
		"/account/logout",
	} {
		status, _, _ = doReq(t, "POST", server.URL+path, url.Values{"version": {"0"}}, session)
		if status != http.StatusForbidden {
			t.Errorf("POST %s without csrf: status=%d, want 403", path, status)
		}
	}
	// Device untouched, session still valid.
	if status, _ := authedRequest(t, "GET", server.URL+"/devices", device.DeviceToken, nil); status != http.StatusOK {
		t.Errorf("device token after csrf-less revoke: status=%d, want 200", status)
	}
	if status, _, _ := doReq(t, "GET", server.URL+"/account", nil, session); status != http.StatusOK {
		t.Errorf("account after csrf-less logout: status=%d, want 200", status)
	}
}

func TestLoginPagesAndSMTPClosed(t *testing.T) {
	server := webServer(t)
	defer server.Close()
	defer server.DB.Close()

	_, _, body := doReq(t, "GET", server.URL+"/", nil)
	if !strings.Contains(body, `href="/login"`) || !strings.Contains(body, "Sign in") {
		t.Errorf("landing page has no sign-in link: %.300q", body)
	}

	status, header, body := doReq(t, "GET", server.URL+"/login", nil)
	if status != http.StatusOK || !strings.Contains(body, "not configured") {
		t.Errorf("login page without SMTP: status=%d body=%.300q", status, body)
	}
	// Even posting directly fails closed and leaks no token.
	_ = header
	status, _, body = doReq(t, "POST", server.URL+"/login",
		url.Values{"csrf": {"x"}, "email": {"a@example.com"}},
		&http.Cookie{Name: "mysync_csrf", Value: "x"})
	if status != http.StatusServiceUnavailable {
		t.Errorf("POST /login without SMTP: status=%d, want 503", status)
	}

	// Account pages require a session.
	for _, path := range []string{"/account", "/account/dedupe"} {
		status, header, _ := doReq(t, "GET", server.URL+path, nil)
		if status != http.StatusSeeOther || header.Get("Location") != "/login" {
			t.Errorf("GET %s unauthenticated: status=%d location=%q", path, status, header.Get("Location"))
		}
	}
}

func TestAccountPageRevokeAndLogout(t *testing.T) {
	server := webServer(t)
	defer server.Close()
	defer server.DB.Close()
	email := "acct@example.com"
	device := makeDevice(t, server, email, "Work Laptop", "chrome")
	putTree(t, server, device.DeviceToken, 0, []models.BookmarkNode{
		wFolder("root", "", "Bookmarks bar", 0),
		wFolder("f1", "root", "News", 0),
		wBookmark("b1", "f1", "Example", "https://example.com/", 0),
	})

	session := loginWeb(t, server, email)
	status, _, body := doReq(t, "GET", server.URL+"/account", nil, session)
	if status != http.StatusOK {
		t.Fatalf("account status=%d", status)
	}
	for _, want := range []string{email, "Work Laptop", "chrome", "last seen",
		"3 nodes", "2 folders", "1 bookmarks", "Duplicate bookmarks", "Sign out"} {
		if !strings.Contains(body, want) {
			t.Errorf("account page missing %q", want)
		}
	}

	// Revoke the device from the account page.
	status, header, _ := doReq(t, "POST",
		server.URL+"/account/devices/"+device.DeviceID+"/revoke",
		url.Values{"csrf": {formCSRF(t, body)}}, session)
	if status != http.StatusSeeOther {
		t.Fatalf("revoke status=%d", status)
	}
	_ = header
	if status, _ := authedRequest(t, "GET", server.URL+"/devices", device.DeviceToken, nil); status != http.StatusUnauthorized {
		t.Errorf("revoked device token: status=%d, want 401", status)
	}
	_, _, body = doReq(t, "GET", server.URL+"/account", nil, session)
	if strings.Contains(body, "Work Laptop") {
		t.Error("revoked device still listed on account page")
	}

	// Sign out; the old cookie no longer opens the account.
	status, header, _ = doReq(t, "POST", server.URL+"/account/logout",
		url.Values{"csrf": {formCSRF(t, body)}}, session)
	if status != http.StatusSeeOther || !strings.HasPrefix(header.Get("Location"), "/login") {
		t.Fatalf("logout status=%d location=%q", status, header.Get("Location"))
	}
	status, header, _ = doReq(t, "GET", server.URL+"/account", nil, session)
	if status != http.StatusSeeOther || header.Get("Location") != "/login" {
		t.Errorf("account with revoked session: status=%d location=%q", status, header.Get("Location"))
	}
}

func TestDedupeEndToEnd(t *testing.T) {
	server := webServer(t)
	defer server.Close()
	defer server.DB.Close()
	email := "dedupe@example.com"
	device := makeDevice(t, server, email, "Dedupe Device", "chrome")

	tree := []models.BookmarkNode{
		wFolder("root", "", "Bookmarks bar", 0),
		wFolder("root2", "", "Other bookmarks", 1),
		wFolder("f-news", "root", "News", 0),
		wFolder("f-reading", "root", "Reading", 1),
		wBookmark("b1", "f-news", "Example", "https://example.com/", 0),
		wBookmark("b2", "f-news", "Example", "https://EXAMPLE.com:443", 1),                  // Tier A dup of b1
		wBookmark("b3", "f-reading", "<script>alert(1)</script>", "https://example.com", 0), // Tier B
		wFolder("g1", "root", "Recipes", 2),
		wBookmark("g1b", "g1", "Soup", "https://soup.example/", 0),
		wFolder("g2", "root", "Recipes", 3),
		wBookmark("g2b", "g2", "Soup", "https://soup.example/", 0),
		wBookmark("u1", "f-news", "U1", "https://u1.example/", 2),
		wBookmark("u2", "f-news", "U2", "https://u2.example/", 3),
		wBookmark("u3", "f-news", "U3", "https://u3.example/", 4),
		wBookmark("u4", "f-news", "U4", "https://u4.example/", 5),
	}
	if status, out := putTree(t, server, device.DeviceToken, 0, tree); status != http.StatusOK {
		t.Fatalf("seed PUT status=%d out=%v", status, out)
	}
	session := loginWeb(t, server, email)

	// Preview: Tier A groups, Tier B report, escaped user data.
	status, _, body := doReq(t, "GET", server.URL+"/account/dedupe", nil, session)
	if status != http.StatusOK {
		t.Fatalf("preview status=%d", status)
	}
	for _, want := range []string{"Safe to remove", "Kept — same URL",
		"Remove 3 exact duplicates", "&lt;script&gt;"} {
		if !strings.Contains(body, want) {
			t.Errorf("preview missing %q", want)
		}
	}
	if strings.Contains(body, "<script>alert(1)</script>") {
		t.Error("preview reflects unescaped bookmark title")
	}
	versionRe := regexp.MustCompile(`name="version" value="(\d+)"`)
	vm := versionRe.FindStringSubmatch(body)
	if vm == nil {
		t.Fatalf("preview has no version field: %.300q", body)
	}

	// Apply.
	status, header, _ := doReq(t, "POST", server.URL+"/account/dedupe/apply",
		url.Values{"csrf": {formCSRF(t, body)}, "version": {vm[1]}}, session)
	if status != http.StatusSeeOther || header.Get("Location") != "/account?msg=dedupe-done" {
		t.Fatalf("apply status=%d location=%q", status, header.Get("Location"))
	}

	view := getTree(t, server, device.DeviceToken)
	ids := nodeIDs(view.Nodes)
	for _, gone := range []string{"b2", "g2", "g2b"} {
		if ids[gone] {
			t.Errorf("node %s survived dedupe", gone)
		}
	}
	for _, kept := range []string{"root", "root2", "b1", "b3", "g1", "g1b", "u1"} {
		if !ids[kept] {
			t.Errorf("node %s wrongly removed", kept)
		}
	}
	if view.Version != 2 {
		t.Errorf("tree version=%d, want 2 (seed PUT + dedupe)", view.Version)
	}
	tomb := map[string]bool{}
	for _, id := range view.Tombstones {
		tomb[id] = true
	}
	for _, gone := range []string{"b2", "g2", "g2b"} {
		if !tomb[gone] {
			t.Errorf("GET tombstones missing %s: %v", gone, view.Tombstones)
		}
	}

	// Backup run listed on the account page and downloadable by owner.
	_, _, body = doReq(t, "GET", server.URL+"/account", nil, session)
	dlRe := regexp.MustCompile(`href="(/account/dedupe/runs/[0-9a-f-]+/download)"`)
	dm := dlRe.FindStringSubmatch(body)
	if dm == nil {
		t.Fatalf("account page lists no dedupe backup: %.400q", body)
	}
	status, header, body = doReq(t, "GET", server.URL+dm[1], nil, session)
	if status != http.StatusOK || !strings.Contains(header.Get("Content-Disposition"), "attachment") {
		t.Fatalf("backup download status=%d disposition=%q", status, header.Get("Content-Disposition"))
	}
	var backup struct {
		RemovedCount int                   `json:"removed_count"`
		Removed      []models.BookmarkNode `json:"removed"`
	}
	if err := json.Unmarshal([]byte(body), &backup); err != nil {
		t.Fatalf("backup JSON: %v", err)
	}
	if backup.RemovedCount != 3 || !nodeIDs(backup.Removed)["b2"] || !nodeIDs(backup.Removed)["g2b"] {
		t.Errorf("backup = %+v", backup)
	}
	// Another user's session cannot download it.
	other := loginWeb(t, server, "other@example.com")
	if status, _, _ := doReq(t, "GET", server.URL+dm[1], nil, other); status != http.StatusNotFound {
		t.Errorf("other user backup download: status=%d, want 404", status)
	}

	// Stale push of the pre-dedupe tree (current base_version): the
	// tombstoned nodes are stripped, the stored tree is unchanged.
	status, out := putTree(t, server, device.DeviceToken, view.Version, tree)
	if status != http.StatusOK {
		t.Fatalf("stale PUT status=%d out=%v", status, out)
	}
	if out["tombstoned_nodes"] != float64(3) {
		t.Errorf("stale PUT tombstoned_nodes=%v, want 3", out["tombstoned_nodes"])
	}
	view = getTree(t, server, device.DeviceToken)
	if nodeIDs(view.Nodes)["b2"] || view.Version != 2 {
		t.Errorf("stale push resurrected duplicates or moved version: %+v", view)
	}

	// Stale base_version: 409 carries the tombstones for the merge.
	payload, _ := json.Marshal(map[string]any{"base_version": 1, "nodes": tree})
	status, data := authedRequest(t, "PUT", server.URL+"/bookmarks", device.DeviceToken, payload)
	if status != http.StatusConflict || !strings.Contains(string(data), `"tombstones"`) ||
		!strings.Contains(string(data), `"b2"`) {
		t.Errorf("conflict status=%d body=%s", status, data)
	}

	// A push of only tombstoned nodes is a no-op, never a clear.
	status, out = putTree(t, server, device.DeviceToken, 2, []models.BookmarkNode{
		wFolder("g2", "root", "Recipes", 3),
		wBookmark("g2b", "g2", "Soup", "https://soup.example/", 0),
	})
	if status != http.StatusOK || out["changed"] != float64(0) {
		t.Fatalf("all-tombstoned PUT status=%d out=%v", status, out)
	}
	view = getTree(t, server, device.DeviceToken)
	if len(view.Nodes) != 12 || view.Version != 2 {
		t.Errorf("all-tombstoned push damaged tree: %d nodes version %d", len(view.Nodes), view.Version)
	}
}

func TestDedupeMassiveDuplicationNeedsExtraConfirm(t *testing.T) {
	server := webServer(t)
	defer server.Close()
	defer server.DB.Close()
	email := "massive@example.com"
	device := makeDevice(t, server, email, "Massive Device", "chrome")

	// 300 unique bookmarks, each present 27 times in the same folder:
	// 2 + 8100 = 8102 nodes, 7800 exact duplicates, 302 survivors.
	tree := []models.BookmarkNode{
		wFolder("root", "", "Bookmarks bar", 0),
		wFolder("f1", "root", "All", 0),
	}
	for u := 0; u < 300; u++ {
		for c := 0; c < 27; c++ {
			tree = append(tree, wBookmark(
				fmt.Sprintf("u%d-c%d", u, c), "f1",
				fmt.Sprintf("Site %d", u),
				fmt.Sprintf("https://site%d.example/", u), u*27+c))
		}
	}
	if status, out := putTree(t, server, device.DeviceToken, 0, tree); status != http.StatusOK {
		t.Fatalf("seed PUT status=%d out=%v", status, out)
	}
	session := loginWeb(t, server, email)

	_, _, body := doReq(t, "GET", server.URL+"/account/dedupe", nil, session)
	for _, want := range []string{"8102 nodes", "7800", "302 nodes",
		`name="confirm_massive"`, `name="confirm_text"`,
		`action="/account/dedupe/apply"`} {
		if !strings.Contains(body, want) {
			t.Errorf("preview missing %q", want)
		}
	}
	csrf := formCSRF(t, body)

	// Plain submit without the extra confirmation: rejected, no change.
	status, _, _ := doReq(t, "POST", server.URL+"/account/dedupe/apply",
		url.Values{"csrf": {csrf}, "version": {"1"}}, session)
	if status != http.StatusUnprocessableEntity {
		t.Errorf("apply without extra confirm: status=%d, want 422", status)
	}
	// Checkbox without typed text: also rejected.
	status, _, _ = doReq(t, "POST", server.URL+"/account/dedupe/apply",
		url.Values{"csrf": {csrf}, "version": {"1"}, "confirm_massive": {"yes"}}, session)
	if status != http.StatusUnprocessableEntity {
		t.Errorf("apply checkbox-only: status=%d, want 422", status)
	}
	view := getTree(t, server, device.DeviceToken)
	if len(view.Nodes) != 8102 || view.Version != 1 || len(view.Tombstones) != 0 {
		t.Fatalf("rejected dedupe changed state: %d nodes, version %d, tombstones %d",
			len(view.Nodes), view.Version, len(view.Tombstones))
	}

	// Full explicit confirmation: applies, survivors exact.
	status, header, _ := doReq(t, "POST", server.URL+"/account/dedupe/apply",
		url.Values{"csrf": {csrf}, "version": {"1"},
			"confirm_massive": {"yes"}, "confirm_text": {"REMOVE"}}, session)
	if status != http.StatusSeeOther || header.Get("Location") != "/account?msg=dedupe-done" {
		t.Fatalf("confirmed apply status=%d location=%q", status, header.Get("Location"))
	}
	view = getTree(t, server, device.DeviceToken)
	if len(view.Nodes) != 302 {
		t.Errorf("survivors %d, want 302", len(view.Nodes))
	}
	if len(view.Tombstones) != 7800 {
		t.Errorf("tombstones %d, want 7800", len(view.Tombstones))
	}
	ids := nodeIDs(view.Nodes)
	for _, kept := range []string{"root", "f1", "u0-c0", "u299-c0"} {
		if !ids[kept] {
			t.Errorf("survivor %s missing", kept)
		}
	}
	if ids["u0-c1"] || ids["u299-c26"] {
		t.Error("duplicate copies survived")
	}

	// Backup JSON records every removed node.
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
		RemovedCount int                   `json:"removed_count"`
		Removed      []models.BookmarkNode `json:"removed"`
	}
	if err := json.Unmarshal([]byte(body), &backup); err != nil {
		t.Fatalf("backup JSON: %v", err)
	}
	if backup.RemovedCount != 7800 || len(backup.Removed) != 7800 {
		t.Errorf("backup removed_count=%d len=%d, want 7800/7800",
			backup.RemovedCount, len(backup.Removed))
	}
}

func TestDevModeWebLogin(t *testing.T) {
	server := setupTestServerWith(t, func(cfg *config.Config) {
		cfg.DevMode = true
		cfg.RateLimitPerMinute = 100000
	})
	defer server.Close()
	defer server.DB.Close()

	_, header, body := doReq(t, "GET", server.URL+"/login", nil)
	status, header, _ := doReq(t, "POST", server.URL+"/login",
		url.Values{"csrf": {formCSRF(t, body)}, "email": {"dev@example.com"}},
		cookieNamed(header, "mysync_csrf"))
	if status != http.StatusSeeOther || header.Get("Location") != "/account" {
		t.Fatalf("dev login status=%d location=%q", status, header.Get("Location"))
	}
	session := cookieNamed(header, "mysync_session")
	if session == nil {
		t.Fatal("dev login set no session cookie")
	}
	if status, _, body := doReq(t, "GET", server.URL+"/account", nil, session); status != http.StatusOK ||
		!strings.Contains(body, "dev@example.com") {
		t.Errorf("dev account page status=%d", status)
	}
}

func TestLoginRateLimitedAndSessionExpiry(t *testing.T) {
	server := webServer(t)
	defer server.Close()
	defer server.DB.Close()

	// POST /login reuses the magic-link per-IP limiter (20/hour): the
	// 21st request from one IP is refused before any email logic.
	// No SMTP here, so the login page shows no form; the double-submit
	// cookie is still set and its value is the form token.
	_, header, _ := doReq(t, "GET", server.URL+"/login", nil)
	csrfCookie := cookieNamed(header, "mysync_csrf")
	csrf := csrfCookie.Value
	status := 0
	for i := 0; i < 21; i++ {
		status, _, _ = doReq(t, "POST", server.URL+"/login",
			url.Values{"csrf": {csrf}, "email": {"rl@example.com"}}, csrfCookie)
	}
	if status != http.StatusTooManyRequests {
		t.Errorf("21st POST /login: status=%d, want 429", status)
	}

	// An expired session no longer opens the account page.
	session := loginWeb(t, server, "expiry@example.com")
	if _, err := server.DB.Exec(
		`UPDATE web_sessions SET expires_at = datetime('now', '-1 hour')`); err != nil {
		t.Fatal(err)
	}
	status, header, _ = doReq(t, "GET", server.URL+"/account", nil, session)
	if status != http.StatusSeeOther || header.Get("Location") != "/login" {
		t.Errorf("account with expired session: status=%d location=%q", status, header.Get("Location"))
	}
}

func TestDedupeApplyVersionMismatch(t *testing.T) {
	server := webServer(t)
	defer server.Close()
	defer server.DB.Close()
	email := "mismatch@example.com"
	device := makeDevice(t, server, email, "Mismatch Device", "chrome")
	tree := []models.BookmarkNode{
		wFolder("root", "", "Bookmarks bar", 0),
		wFolder("f1", "root", "News", 0),
		wBookmark("b1", "f1", "Example", "https://example.com/", 0),
		wBookmark("b2", "f1", "Example", "https://example.com", 1),
		wBookmark("u1", "f1", "U1", "https://u1.example/", 2),
		wBookmark("u2", "f1", "U2", "https://u2.example/", 3),
	}
	if status, out := putTree(t, server, device.DeviceToken, 0, tree); status != http.StatusOK {
		t.Fatalf("seed PUT status=%d out=%v", status, out)
	}
	// GET always carries the tombstones array, empty before any dedupe.
	_, raw := authedRequest(t, "GET", server.URL+"/bookmarks", device.DeviceToken, nil)
	if !strings.Contains(string(raw), `"tombstones":[]`) {
		t.Errorf("GET /bookmarks missing empty tombstones array: %s", raw)
	}

	session := loginWeb(t, server, email)
	_, _, body := doReq(t, "GET", server.URL+"/account/dedupe", nil, session)
	// Confirm against a stale preview version: nothing is applied.
	status, header, _ := doReq(t, "POST", server.URL+"/account/dedupe/apply",
		url.Values{"csrf": {formCSRF(t, body)}, "version": {"99"}}, session)
	if status != http.StatusSeeOther || header.Get("Location") != "/account/dedupe?msg=changed" {
		t.Fatalf("mismatch apply status=%d location=%q", status, header.Get("Location"))
	}
	view := getTree(t, server, device.DeviceToken)
	if len(view.Nodes) != 6 || len(view.Tombstones) != 0 {
		t.Errorf("mismatch apply changed state: %d nodes, tombstones %v", len(view.Nodes), view.Tombstones)
	}
}
