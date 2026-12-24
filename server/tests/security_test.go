package tests_test

// Security regression tests for the Phase 1 batch: authenticated pairing
// generation, fail-closed magic link, unauthenticated rate limits, CORS,
// atomic single-use tokens, removed /admin/quota, query-token restriction,
// localhost-only metrics.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"mysync-server/internal/auth"
	"mysync-server/internal/config"
	"mysync-server/internal/models"
)

func postJSON(t *testing.T, url string, payload interface{}, headers map[string]string) (int, []byte, http.Header) {
	t.Helper()
	body, _ := json.Marshal(payload)
	req, _ := http.NewRequest("POST", url, bytes.NewBuffer(body))
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", url, err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, data, resp.Header
}

// Minting a second pairing code revokes the first.
func TestPairingCodeMintRevokesPrior(t *testing.T) {
	server := setupTestServerWith(t, nil)
	defer server.Close()
	defer server.DB.Close()

	token := mintDeviceToken(t, server)
	gen := func() string {
		st, body, _ := postJSON(t, server.URL+"/auth/pairing",
			map[string]string{}, map[string]string{"Authorization": "Bearer " + token})
		if st != http.StatusOK {
			t.Fatalf("pairing generation: %d %s", st, body)
		}
		var out map[string]string
		if err := json.Unmarshal(body, &out); err != nil {
			t.Fatalf("decode: %v", err)
		}
		return out["pairing_code"]
	}

	first := gen()
	second := gen()
	if first == second {
		t.Skip("codes collided by chance; cannot distinguish revocation")
	}

	st, _, _ := postJSON(t, server.URL+"/devices/register",
		models.PairingRequest{PairingCode: first, DeviceName: "Stale"}, nil)
	if st != http.StatusUnauthorized {
		t.Fatalf("expected 401 redeeming superseded code, got %d", st)
	}
	st, body, _ := postJSON(t, server.URL+"/devices/register",
		models.PairingRequest{PairingCode: second, DeviceName: "Fresh"}, nil)
	if st != http.StatusOK {
		t.Fatalf("expected 200 redeeming newest code, got %d %s", st, body)
	}
}

// The emailed GET link must not consume the token; POST redemption works
// once and only once.
func TestMagicLinkLandingPageDoesNotConsume(t *testing.T) {
	server := setupTestServerWith(t, nil)
	defer server.Close()
	defer server.DB.Close()

	token, err := auth.NewService(server.DB, server.Config).
		GenerateMagicLink("landing@example.com", "Browser")
	if err != nil {
		t.Fatalf("GenerateMagicLink: %v", err)
	}

	resp, err := http.Get(server.URL + "/auth/activate?token=" + token)
	if err != nil {
		t.Fatalf("GET landing page: %v", err)
	}
	page, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("landing page status %d", resp.StatusCode)
	}
	if !strings.Contains(string(page), token) {
		t.Fatal("landing page should show the token for copy/paste")
	}

	st, body, _ := postJSON(t, server.URL+"/auth/activate",
		models.ActivateRequest{Token: token}, nil)
	if st != http.StatusOK {
		t.Fatalf("activate after landing page: %d %s", st, body)
	}
	st, _, _ = postJSON(t, server.URL+"/auth/activate",
		models.ActivateRequest{Token: token}, nil)
	if st != http.StatusUnauthorized {
		t.Fatalf("expected 401 on token reuse, got %d", st)
	}
}

// Pairing-code redemption is capped per IP: 10 attempts, then 429.
func TestRegisterRateLimit(t *testing.T) {
	server := setupTestServerWith(t, nil)
	defer server.Close()
	defer server.DB.Close()

	for i := 1; i <= 11; i++ {
		st, _, hdr := postJSON(t, server.URL+"/devices/register",
			models.PairingRequest{PairingCode: fmt.Sprintf("%06d", i), DeviceName: "Guess"},
			// Spoofed XFF must not reset the bucket without TRUST_PROXY.
			map[string]string{"X-Forwarded-For": fmt.Sprintf("203.0.113.%d", i)})
		if i <= 10 && st != http.StatusUnauthorized {
			t.Fatalf("attempt %d: expected 401, got %d", i, st)
		}
		if i == 11 {
			if st != http.StatusTooManyRequests {
				t.Fatalf("attempt 11: expected 429, got %d", st)
			}
			if hdr.Get("Retry-After") == "" {
				t.Fatal("429 must carry Retry-After")
			}
		}
	}
}

// With TRUST_PROXY, distinct forwarded IPs get distinct buckets.
func TestRegisterRateLimitTrustProxy(t *testing.T) {
	server := setupTestServerWith(t, func(c *config.Config) { c.TrustProxy = true })
	defer server.Close()
	defer server.DB.Close()

	for i := 1; i <= 12; i++ {
		st, _, _ := postJSON(t, server.URL+"/devices/register",
			models.PairingRequest{PairingCode: fmt.Sprintf("%06d", i), DeviceName: "Guess"},
			map[string]string{"X-Forwarded-For": fmt.Sprintf("203.0.113.%d", i)})
		if st != http.StatusUnauthorized {
			t.Fatalf("attempt %d from distinct IP: expected 401, got %d", i, st)
		}
	}
}

// Magic-link requests are capped per email (5/hour) and per IP (20/hour).
func TestMagicLinkRateLimits(t *testing.T) {
	server := setupTestServerWith(t, nil)
	defer server.Close()
	defer server.DB.Close()

	// SMTP unset => 503 until the per-email cap trips on the 6th request.
	for i := 1; i <= 6; i++ {
		st, _, hdr := postJSON(t, server.URL+"/auth/magic-link",
			models.MagicLinkRequest{Email: "victim@example.com"}, nil)
		if i <= 5 && st != http.StatusServiceUnavailable {
			t.Fatalf("request %d: expected 503, got %d", i, st)
		}
		if i == 6 {
			if st != http.StatusTooManyRequests {
				t.Fatalf("request 6: expected 429 (per-email cap), got %d", st)
			}
			if hdr.Get("Retry-After") == "" {
				t.Fatal("429 must carry Retry-After")
			}
		}
	}

	// Per-IP cap: distinct emails still trip after 20 requests from one IP
	// (6 already spent above, so 14 more pass and the 21st is refused).
	for i := 7; i <= 21; i++ {
		st, _, _ := postJSON(t, server.URL+"/auth/magic-link",
			models.MagicLinkRequest{Email: fmt.Sprintf("user%d@example.com", i)}, nil)
		if i <= 20 && st != http.StatusServiceUnavailable {
			t.Fatalf("request %d: expected 503, got %d", i, st)
		}
		if i == 21 && st != http.StatusTooManyRequests {
			t.Fatalf("request 21: expected 429 (per-IP cap), got %d", st)
		}
	}
}

// Activate/invite attempts are capped per IP.
func TestAuthAttemptRateLimit(t *testing.T) {
	server := setupTestServerWith(t, nil)
	defer server.Close()
	defer server.DB.Close()

	for i := 1; i <= 31; i++ {
		st, _, _ := postJSON(t, server.URL+"/auth/invite",
			map[string]string{"token": "bogus"}, nil)
		if i <= 30 && st != http.StatusUnauthorized {
			t.Fatalf("attempt %d: expected 401, got %d", i, st)
		}
		if i == 31 && st != http.StatusTooManyRequests {
			t.Fatalf("attempt 31: expected 429, got %d", st)
		}
	}
}

// Empty ALLOWED_ORIGINS must not mean allow-all; extension origins work.
func TestCORS(t *testing.T) {
	server := setupTestServerWith(t, func(c *config.Config) {
		c.AllowedOrigins = nil // the production default
	})
	defer server.Close()
	defer server.DB.Close()

	preflight := func(origin string) http.Header {
		req, _ := http.NewRequest("OPTIONS", server.URL+"/devices", nil)
		req.Header.Set("Origin", origin)
		req.Header.Set("Access-Control-Request-Method", "GET")
		req.Header.Set("Access-Control-Request-Headers", "authorization")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("preflight %s: %v", origin, err)
		}
		defer resp.Body.Close()
		io.Copy(io.Discard, resp.Body)
		return resp.Header
	}

	for _, origin := range []string{
		"chrome-extension://abcdefghijklmnopabcdefghijklmnop",
		"moz-extension://12345678-1234-1234-1234-123456789abc",
	} {
		h := preflight(origin)
		if got := h.Get("Access-Control-Allow-Origin"); got != origin {
			t.Errorf("origin %s: ACAO = %q, want the origin echoed", origin, got)
		}
		if got := h.Get("Access-Control-Allow-Credentials"); got == "true" {
			t.Errorf("origin %s: credentials must not be allowed", origin)
		}
	}

	h := preflight("https://evil.example")
	if got := h.Get("Access-Control-Allow-Origin"); got != "" {
		t.Errorf("evil origin: ACAO = %q, want empty", got)
	}
}

// Explicitly configured origins are allowed; unconfigured ones are not.
func TestCORSConfiguredOrigin(t *testing.T) {
	server := setupTestServerWith(t, func(c *config.Config) {
		c.AllowedOrigins = []string{"https://mysync.example.com"}
	})
	defer server.Close()
	defer server.DB.Close()

	req, _ := http.NewRequest("GET", server.URL+"/healthz", nil)
	req.Header.Set("Origin", "https://mysync.example.com")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("healthz: %v", err)
	}
	resp.Body.Close()
	if got := resp.Header.Get("Access-Control-Allow-Origin"); got != "https://mysync.example.com" {
		t.Errorf("configured origin ACAO = %q", got)
	}

	req, _ = http.NewRequest("GET", server.URL+"/healthz", nil)
	req.Header.Set("Origin", "https://other.example.com")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("healthz: %v", err)
	}
	resp.Body.Close()
	if got := resp.Header.Get("Access-Control-Allow-Origin"); got != "" {
		t.Errorf("unconfigured origin ACAO = %q, want empty", got)
	}
}

// Concurrent redemption of one invite token succeeds exactly once.
func TestConcurrentInviteRedemption(t *testing.T) {
	server := setupTestServerWith(t, nil)
	defer server.Close()
	defer server.DB.Close()

	invite, err := auth.NewService(server.DB, server.Config).
		GenerateInviteToken("race@example.com", time.Hour)
	if err != nil {
		t.Fatalf("mint invite: %v", err)
	}

	const attempts = 8
	statuses := make([]int, attempts)
	var wg sync.WaitGroup
	for i := 0; i < attempts; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			body, _ := json.Marshal(map[string]string{"token": invite, "device_name": "Racer"})
			resp, err := http.Post(server.URL+"/auth/invite", "application/json", bytes.NewBuffer(body))
			if err != nil {
				statuses[i] = -1
				return
			}
			defer resp.Body.Close()
			io.Copy(io.Discard, resp.Body)
			statuses[i] = resp.StatusCode
		}(i)
	}
	wg.Wait()

	ok := 0
	for _, st := range statuses {
		if st == http.StatusOK {
			ok++
		}
	}
	if ok != 1 {
		t.Fatalf("expected exactly one successful redemption, got %d (statuses %v)", ok, statuses)
	}
}

// Minting a new invite revokes prior unused invites; email case is
// normalised across paths.
func TestInviteMintRevokesPriorAndNormalisesEmail(t *testing.T) {
	server := setupTestServerWith(t, nil)
	defer server.Close()
	defer server.DB.Close()

	svc := auth.NewService(server.DB, server.Config)
	first, err := svc.GenerateInviteToken("Admin@Example.COM", time.Hour)
	if err != nil {
		t.Fatalf("mint first invite: %v", err)
	}
	second, err := svc.GenerateInviteToken("admin@example.com", time.Hour)
	if err != nil {
		t.Fatalf("mint second invite: %v", err)
	}

	st, _, _ := postJSON(t, server.URL+"/auth/invite",
		map[string]string{"token": first}, nil)
	if st != http.StatusUnauthorized {
		t.Fatalf("expected 401 redeeming superseded invite, got %d", st)
	}
	st, body, _ := postJSON(t, server.URL+"/auth/invite",
		map[string]string{"token": second}, nil)
	if st != http.StatusOK {
		t.Fatalf("expected 200 redeeming newest invite, got %d %s", st, body)
	}
	var out models.ActivateResponse
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if out.Email != "admin@example.com" {
		t.Fatalf("email not normalised: %q", out.Email)
	}
}

// Concurrent first use of one email (mixed case) creates one account.
func TestConcurrentCreateOrGetUser(t *testing.T) {
	server := setupTestServerWith(t, nil)
	defer server.Close()
	defer server.DB.Close()

	svc := auth.NewService(server.DB, server.Config)
	const n = 8
	userIDs := make([]string, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			email := "Mixed@Example.com"
			if i%2 == 0 {
				email = "mixed@example.com"
			}
			resp, err := svc.DevLogin(email, "Dev", "chrome")
			if err == nil {
				userIDs[i] = resp.UserID
			}
			errs[i] = err
		}(i)
	}
	wg.Wait()
	for i := 0; i < n; i++ {
		if errs[i] != nil {
			t.Fatalf("DevLogin %d: %v", i, errs[i])
		}
		if userIDs[i] != userIDs[0] {
			t.Fatalf("expected one account, got %q and %q", userIDs[0], userIDs[i])
		}
	}
}

// /admin/quota is gone.
func TestAdminQuotaRemoved(t *testing.T) {
	server := setupTestServerWith(t, nil)
	defer server.Close()
	defer server.DB.Close()

	token := mintDeviceToken(t, server)
	st, body := authedRequest(t, "POST", server.URL+"/admin/quota", token,
		[]byte(`{"new_limit_mb": 100000}`))
	if st != http.StatusNotFound {
		t.Fatalf("expected 404 for removed /admin/quota, got %d %s", st, body)
	}
}

// ?token= works only on realtime routes, not on sync routes.
func TestQueryTokenRestrictedToRealtime(t *testing.T) {
	server := setupTestServerWith(t, nil)
	defer server.Close()
	defer server.DB.Close()

	token := mintDeviceToken(t, server)

	resp, err := http.Get(server.URL + "/devices?token=" + token)
	if err != nil {
		t.Fatalf("GET /devices?token: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for ?token= on /devices, got %d", resp.StatusCode)
	}

	// No upgrade headers: auth must pass (not 401) and the WebSocket
	// upgrade itself then fails with a non-401 status.
	resp, err = http.Get(server.URL + "/realtime/ws?token=" + token)
	if err != nil {
		t.Fatalf("GET /realtime/ws?token: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		t.Fatal("?token= must still authenticate realtime routes")
	}
}

// /metrics is localhost-only, including behind a proxy.
func TestMetricsLocalhostOnly(t *testing.T) {
	server := setupTestServerWith(t, nil)
	defer server.Close()
	defer server.DB.Close()

	get := func(headers map[string]string) int {
		req, _ := http.NewRequest("GET", server.URL+"/metrics", nil)
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("GET /metrics: %v", err)
		}
		defer resp.Body.Close()
		io.Copy(io.Discard, resp.Body)
		return resp.StatusCode
	}

	if st := get(nil); st != http.StatusOK {
		t.Fatalf("localhost metrics: expected 200, got %d", st)
	}
	// Forwarded request without TRUST_PROXY: appears local via the proxy,
	// must be denied.
	if st := get(map[string]string{"X-Forwarded-For": "203.0.113.9"}); st != http.StatusForbidden {
		t.Fatalf("forwarded metrics without TRUST_PROXY: expected 403, got %d", st)
	}
}

func TestMetricsTrustProxy(t *testing.T) {
	server := setupTestServerWith(t, func(c *config.Config) { c.TrustProxy = true })
	defer server.Close()
	defer server.DB.Close()

	get := func(xff string) int {
		req, _ := http.NewRequest("GET", server.URL+"/metrics", nil)
		req.Header.Set("X-Forwarded-For", xff)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("GET /metrics: %v", err)
		}
		defer resp.Body.Close()
		io.Copy(io.Discard, resp.Body)
		return resp.StatusCode
	}

	if st := get("203.0.113.9"); st != http.StatusForbidden {
		t.Fatalf("public forwarded metrics: expected 403, got %d", st)
	}
	// Spoofed first entry must not help: last entry is what the proxy saw.
	if st := get("127.0.0.1, 203.0.113.9"); st != http.StatusForbidden {
		t.Fatalf("spoofed XFF metrics: expected 403, got %d", st)
	}
	if st := get("127.0.0.1"); st != http.StatusOK {
		t.Fatalf("local forwarded metrics: expected 200, got %d", st)
	}
}

// /healthz reports ok with version when the DB is reachable.
func TestHealthz(t *testing.T) {
	server := setupTestServerWith(t, nil)
	defer server.Close()
	defer server.DB.Close()

	resp, err := http.Get(server.URL + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz: %v", err)
	}
	defer resp.Body.Close()
	var out map[string]string
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode healthz: %v", err)
	}
	if resp.StatusCode != http.StatusOK || out["status"] != "ok" || out["version"] == "" {
		t.Fatalf("unexpected healthz: %d %+v", resp.StatusCode, out)
	}
}

// A 16-31 char JWT secret warns but does not refuse to start.
func TestJWTSecretShortWarningOnly(t *testing.T) {
	cfg := &config.Config{JWTSecret: "0123456789abcdef0123"} // 20 chars
	if err := cfg.Validate(); err != nil {
		t.Fatalf("20-char secret must not hard-fail: %v", err)
	}
	cfg = &config.Config{JWTSecret: "short"}
	if err := cfg.Validate(); err == nil {
		t.Fatal("sub-16-char secret must still fail")
	}
}

// ALLOWED_ORIGINS=* in production must not refuse to start and must not
// allow all origins: the wildcard is ignored, extension origins still work.
func TestWildcardOriginsInProductionFallBack(t *testing.T) {
	cfg := &config.Config{
		JWTSecret:      "0123456789abcdef0123456789abcdef",
		AllowedOrigins: []string{"*"},
		DevMode:        false,
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("wildcard origins must warn, not refuse to start: %v", err)
	}

	server := setupTestServerWith(t, func(c *config.Config) {
		c.AllowedOrigins = []string{"*"}
		c.DevMode = false
	})
	defer server.Close()
	defer server.DB.Close()

	preflight := func(origin string) string {
		req, _ := http.NewRequest("OPTIONS", server.URL+"/devices", nil)
		req.Header.Set("Origin", origin)
		req.Header.Set("Access-Control-Request-Method", "GET")
		req.Header.Set("Access-Control-Request-Headers", "authorization")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("preflight %s: %v", origin, err)
		}
		defer resp.Body.Close()
		io.Copy(io.Discard, resp.Body)
		return resp.Header.Get("Access-Control-Allow-Origin")
	}

	if got := preflight("https://evil.example"); got != "" {
		t.Errorf("wildcard in prod: evil origin ACAO = %q, want empty", got)
	}
	ext := "chrome-extension://abcdefghijklmnopabcdefghijklmnop"
	if got := preflight(ext); got != ext {
		t.Errorf("wildcard in prod: extension origin ACAO = %q, want %q", got, ext)
	}
}

// Placeholder SMTP credentials from .env.example count as unconfigured:
// magic-link fails closed with no token in the response.
func TestPlaceholderSMTPFailsClosed(t *testing.T) {
	server := setupTestServerWith(t, func(c *config.Config) {
		c.SMTPHost = "smtp.gmail.com"
		c.SMTPUsername = "your-email@gmail.com"
		c.SMTPPassword = "your-app-password"
	})
	defer server.Close()
	defer server.DB.Close()

	st, body, _ := postJSON(t, server.URL+"/auth/magic-link",
		models.MagicLinkRequest{Email: "someone@example.com"}, nil)
	if st != http.StatusServiceUnavailable {
		t.Fatalf("placeholder SMTP: expected 503, got %d %s", st, body)
	}
	if strings.Contains(string(body), `"token"`) {
		t.Fatalf("placeholder SMTP: token must not be returned: %s", body)
	}
}

// SMTP configured but DOMAIN unset: credential email fails closed rather
// than building the sign-in link from the (poisonable) request Host
// header. Both the device magic-link and the web sign-in refuse, and no
// token is returned.
func TestSMTPWithoutDomainFailsClosed(t *testing.T) {
	server := setupTestServerWith(t, func(c *config.Config) {
		c.SMTPHost = "smtp.example.com"
		c.SMTPUsername = "relay@example.com"
		c.SMTPPassword = "real-password"
		c.Domain = ""
	})
	defer server.Close()
	defer server.DB.Close()

	// Poisoned Host header: the refusal must not depend on it, and no
	// link may be built from it.
	payload, _ := json.Marshal(models.MagicLinkRequest{Email: "someone@example.com"})
	req, _ := http.NewRequest("POST", server.URL+"/auth/magic-link", bytes.NewBuffer(payload))
	req.Header.Set("Content-Type", "application/json")
	req.Host = "evil.example"
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("magic-link POST: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	st := resp.StatusCode
	if st != http.StatusServiceUnavailable {
		t.Fatalf("magic-link SMTP without DOMAIN: expected 503, got %d %s", st, body)
	}
	if strings.Contains(string(body), `"token"`) {
		t.Fatalf("magic-link SMTP without DOMAIN: token must not be returned: %s", body)
	}

	// Login page shows the not-configured notice instead of the form.
	status, header, page := doReq(t, "GET", server.URL+"/login", nil)
	if status != http.StatusOK || !strings.Contains(page, "not configured") {
		t.Fatalf("login page SMTP without DOMAIN: %d %.300q", status, page)
	}
	// And a direct POST (with valid CSRF) is refused, not emailed.
	csrfCookie := cookieNamed(header, "mysync_csrf")
	if csrfCookie == nil {
		t.Fatal("login page set no csrf cookie")
	}
	status, _, page = doReq(t, "POST", server.URL+"/login",
		url.Values{"csrf": {csrfCookie.Value}, "email": {"someone@example.com"}},
		csrfCookie)
	if status != http.StatusServiceUnavailable {
		t.Fatalf("web login SMTP without DOMAIN: expected 503, got %d %.300q", status, page)
	}
}

// DEV_MODE is unaffected: it signs in directly and never sends email, so
// SMTP-without-DOMAIN must not block the local shortcut.
func TestDevModeUnaffectedByMissingDomain(t *testing.T) {
	server := setupTestServerWith(t, func(c *config.Config) {
		c.DevMode = true
		c.SMTPHost = "smtp.example.com"
		c.SMTPUsername = "relay@example.com"
		c.SMTPPassword = "real-password"
		c.Domain = ""
	})
	defer server.Close()
	defer server.DB.Close()

	st, body, _ := postJSON(t, server.URL+"/auth/magic-link",
		models.MagicLinkRequest{Email: "dev@example.com"}, nil)
	if st != http.StatusOK {
		t.Fatalf("dev magic-link without DOMAIN: expected 200, got %d %s", st, body)
	}
}
