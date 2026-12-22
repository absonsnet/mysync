package tests_test

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

func getPage(t *testing.T, url, accept string) (int, http.Header, string) {
	t.Helper()
	req, _ := http.NewRequest("GET", url, nil)
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, string(body)
}

func TestLandingPage(t *testing.T) {
	server := p3Server(t)
	defer server.Close()
	defer server.DB.Close()

	status, header, body := getPage(t, server.URL+"/", "text/html")
	if status != http.StatusOK {
		t.Fatalf("GET / status=%d", status)
	}
	if ct := header.Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Errorf("Content-Type=%q", ct)
	}
	for _, want := range []string{"MySync", "Server online", "chromewebstore.google.com", "addons.mozilla.org", "ABSONS Technologies"} {
		if !strings.Contains(body, want) {
			t.Errorf("landing page missing %q", want)
		}
	}
}

func TestNotFoundNegotiation(t *testing.T) {
	server := p3Server(t)
	defer server.Close()
	defer server.DB.Close()

	status, header, body := getPage(t, server.URL+"/no-such-page", "text/html,application/xhtml+xml")
	if status != http.StatusNotFound || !strings.Contains(body, "Page not found") {
		t.Errorf("browser 404: status=%d body=%.80q", status, body)
	}
	if ct := header.Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Errorf("browser 404 Content-Type=%q", ct)
	}

	status, header, body = getPage(t, server.URL+"/no-such-page", "application/json")
	if status != http.StatusNotFound || !strings.Contains(body, `"error"`) {
		t.Errorf("api 404: status=%d body=%.80q", status, body)
	}
	if ct := header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Errorf("api 404 Content-Type=%q", ct)
	}
}

func TestActivatePageDoesNotConsumeToken(t *testing.T) {
	server := p3Server(t)
	defer server.Close()
	defer server.DB.Close()

	status, header, body := getPage(t, server.URL+"/auth/activate?token=abc123", "text/html")
	if status != http.StatusOK {
		t.Fatalf("activate status=%d", status)
	}
	if !strings.Contains(body, `value="abc123"`) || !strings.Contains(body, "Copy") {
		t.Errorf("activate page missing token/copy button: %.200q", body)
	}
	if cc := header.Get("Cache-Control"); cc != "no-store" {
		t.Errorf("activate Cache-Control=%q, want no-store", cc)
	}
	if csp := header.Get("Content-Security-Policy"); !strings.Contains(csp, "default-src 'none'") {
		t.Errorf("activate CSP=%q", csp)
	}
}
