package tests_test

// Token longevity: expired-but-not-revoked device tokens heal via
// POST /devices/refresh-token, and auth failures carry distinct codes
// (device_token_expired / device_revoked / device_token_invalid) so the
// extension can tell heal from re-pair from garbage.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"

	"mysync-server/internal/config"
	"mysync-server/internal/models"
)

func healServer(t *testing.T) *TestServer {
	t.Helper()
	return setupTestServerWith(t, func(cfg *config.Config) {
		cfg.DevMode = true
		cfg.RateLimitPerMinute = 100000
		cfg.TokenTTL = config.DefaultTokenTTL
	})
}

func healIDs(t *testing.T, server *TestServer, email string) (userID, deviceID string) {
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

// mintDeviceJWT signs a device token exactly as the server does, with
// caller-chosen iat/exp so tests can present genuinely expired tokens.
func mintDeviceJWT(t *testing.T, secret, userID, deviceID string, issuedAt, expiresAt time.Time) string {
	t.Helper()
	claims := jwt.MapClaims{
		"user_id":   userID,
		"device_id": deviceID,
		"type":      "device",
		"jti":       uuid.New().String(),
		"iat":       issuedAt.Unix(),
		"exp":       expiresAt.Unix(),
		"iss":       "mysync-server",
	}
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte(secret))
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func insertDeviceTokenRow(t *testing.T, server *TestServer, userID, deviceID, token string, createdAt, expiresAt time.Time, revoked bool) {
	t.Helper()
	hash := sha256.Sum256([]byte(token))
	if _, err := server.DB.Exec(
		`INSERT INTO auth_tokens (id, user_id, device_id, type, token_hash, expires_at, created_at, revoked)
		 VALUES (?, ?, ?, 'device', ?, ?, ?, ?)`,
		uuid.New().String(), userID, deviceID, hex.EncodeToString(hash[:]), expiresAt, createdAt, revoked,
	); err != nil {
		t.Fatal(err)
	}
}

func authCode(t *testing.T, body []byte) string {
	t.Helper()
	var out map[string]string
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("decode error body %s: %v", body, err)
	}
	return out["code"]
}

func TestExpiredTokenHealsViaRefresh(t *testing.T) {
	server := healServer(t)
	defer server.Close()
	defer server.DB.Close()
	_, liveToken := activateDevMode(t, server, "heal@example.com")
	userID, deviceID := healIDs(t, server, "heal@example.com")

	now := time.Now()
	expired := mintDeviceJWT(t, server.Config.JWTSecret, userID, deviceID,
		now.Add(-40*24*time.Hour), now.Add(-10*24*time.Hour))
	insertDeviceTokenRow(t, server, userID, deviceID, expired,
		now.Add(-40*24*time.Hour), now.Add(-10*24*time.Hour), false)
	// The activation token is newer than the expired one; remove its row
	// so the expired token is the device's current credential, as it is
	// for a browser idle since before expiry.
	if _, err := server.DB.Exec(
		`DELETE FROM auth_tokens WHERE device_id = ? AND token_hash != ?`,
		deviceID, func() string { h := sha256.Sum256([]byte(expired)); return hex.EncodeToString(h[:]) }(),
	); err != nil {
		t.Fatal(err)
	}
	_ = liveToken

	// Authed call: distinct expired code, not a generic 401.
	status, body := authedRequest(t, "GET", server.URL+"/devices", expired, nil)
	if status != http.StatusUnauthorized || authCode(t, body) != "device_token_expired" {
		t.Fatalf("expired GET /devices: %d %s, want 401 device_token_expired", status, body)
	}

	// Heal: refresh accepts the expired token and mints a long-lived one.
	status, body = authedRequest(t, "POST", server.URL+"/devices/refresh-token", expired, nil)
	if status != http.StatusOK {
		t.Fatalf("heal refresh: %d %s, want 200", status, body)
	}
	var out models.RefreshTokenResponse
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatal(err)
	}
	if out.DeviceID != deviceID || out.DeviceToken == "" || out.DeviceToken == expired {
		t.Fatalf("heal response=%+v", out)
	}
	expiresAt, err := time.Parse(time.RFC3339, out.ExpiresAt)
	if err != nil {
		t.Fatalf("expires_at %q: %v", out.ExpiresAt, err)
	}
	if time.Until(expiresAt) < 9*365*24*time.Hour {
		t.Errorf("healed token expires %v, want ~10 years out", expiresAt)
	}

	// New token works; the expired one is now revoked, not healable again.
	status, _ = authedRequest(t, "GET", server.URL+"/devices", out.DeviceToken, nil)
	if status != http.StatusOK {
		t.Errorf("healed token GET /devices: %d, want 200", status)
	}
	status, body = authedRequest(t, "POST", server.URL+"/devices/refresh-token", expired, nil)
	if status != http.StatusUnauthorized || authCode(t, body) != "device_revoked" {
		t.Errorf("replay heal: %d %s, want 401 device_revoked", status, body)
	}
	status, body = authedRequest(t, "GET", server.URL+"/devices", expired, nil)
	if status != http.StatusUnauthorized || authCode(t, body) != "device_revoked" {
		t.Errorf("expired token after heal: %d %s, want 401 device_revoked", status, body)
	}
}

func TestExpiredTokenHealsWhenRecordCleanedUp(t *testing.T) {
	server := healServer(t)
	defer server.Close()
	defer server.DB.Close()
	activateDevMode(t, server, "cleaned@example.com")
	userID, deviceID := healIDs(t, server, "cleaned@example.com")

	now := time.Now()
	expired := mintDeviceJWT(t, server.Config.JWTSecret, userID, deviceID,
		now.Add(-40*24*time.Hour), now.Add(-10*24*time.Hour))
	// Older servers deleted expired device rows on any mint. Simulate the
	// record being gone entirely: no row for this token, none newer.
	if _, err := server.DB.Exec(`DELETE FROM auth_tokens WHERE device_id = ?`, deviceID); err != nil {
		t.Fatal(err)
	}

	status, body := authedRequest(t, "GET", server.URL+"/devices", expired, nil)
	if status != http.StatusUnauthorized || authCode(t, body) != "device_token_expired" {
		t.Fatalf("cleaned expired GET: %d %s, want 401 device_token_expired", status, body)
	}
	status, body = authedRequest(t, "POST", server.URL+"/devices/refresh-token", expired, nil)
	if status != http.StatusOK {
		t.Fatalf("cleaned heal refresh: %d %s, want 200", status, body)
	}
	// Tombstone + newer replacement row: the same expired token cannot
	// heal a second time.
	status, body = authedRequest(t, "POST", server.URL+"/devices/refresh-token", expired, nil)
	if status != http.StatusUnauthorized || authCode(t, body) != "device_revoked" {
		t.Errorf("cleaned replay heal: %d %s, want 401 device_revoked", status, body)
	}
}

func TestSupersededExpiredTokenCannotHeal(t *testing.T) {
	server := healServer(t)
	defer server.Close()
	defer server.DB.Close()
	activateDevMode(t, server, "superseded@example.com")
	userID, deviceID := healIDs(t, server, "superseded@example.com")

	// An older expired token with no record, while the activation token
	// (newer) exists: this token was rotated away and must stay dead.
	now := time.Now()
	old := mintDeviceJWT(t, server.Config.JWTSecret, userID, deviceID,
		now.Add(-40*24*time.Hour), now.Add(-10*24*time.Hour))
	status, body := authedRequest(t, "GET", server.URL+"/devices", old, nil)
	if status != http.StatusUnauthorized || authCode(t, body) != "device_revoked" {
		t.Errorf("superseded GET: %d %s, want 401 device_revoked", status, body)
	}
	status, body = authedRequest(t, "POST", server.URL+"/devices/refresh-token", old, nil)
	if status != http.StatusUnauthorized || authCode(t, body) != "device_revoked" {
		t.Errorf("superseded heal: %d %s, want 401 device_revoked", status, body)
	}

	// A revoked record also wins over expiry.
	revoked := mintDeviceJWT(t, server.Config.JWTSecret, userID, deviceID,
		now.Add(-time.Hour), now.Add(-time.Minute))
	insertDeviceTokenRow(t, server, userID, deviceID, revoked, now.Add(-time.Hour), now.Add(-time.Minute), true)
	status, body = authedRequest(t, "POST", server.URL+"/devices/refresh-token", revoked, nil)
	if status != http.StatusUnauthorized || authCode(t, body) != "device_revoked" {
		t.Errorf("revoked-row heal: %d %s, want 401 device_revoked", status, body)
	}
}

func TestRevokedDeviceExpiredTokenReportsRevoked(t *testing.T) {
	server := healServer(t)
	defer server.Close()
	defer server.DB.Close()
	deviceA, tokenA := activateDevMode(t, server, "revoked-heal@example.com")
	_, tokenB := activateDevMode(t, server, "revoked-heal@example.com")
	userID, _ := healIDs(t, server, "revoked-heal@example.com")

	status, body := authedRequest(t, "DELETE", server.URL+"/devices/"+deviceA, tokenB, nil)
	if status != http.StatusOK {
		t.Fatalf("revoke: %d %s", status, body)
	}
	// Valid token of a revoked device: device_revoked.
	status, body = authedRequest(t, "GET", server.URL+"/devices", tokenA, nil)
	if status != http.StatusUnauthorized || authCode(t, body) != "device_revoked" {
		t.Errorf("revoked device GET: %d %s, want 401 device_revoked", status, body)
	}
	// Expired token of a revoked device: revoked wins, never "heal me".
	now := time.Now()
	expired := mintDeviceJWT(t, server.Config.JWTSecret, userID, deviceA,
		now.Add(-40*24*time.Hour), now.Add(-10*24*time.Hour))
	insertDeviceTokenRow(t, server, userID, deviceA, expired,
		now.Add(-40*24*time.Hour), now.Add(-10*24*time.Hour), false)
	status, body = authedRequest(t, "GET", server.URL+"/devices", expired, nil)
	if status != http.StatusUnauthorized || authCode(t, body) != "device_revoked" {
		t.Errorf("revoked+expired GET: %d %s, want 401 device_revoked", status, body)
	}
	status, body = authedRequest(t, "POST", server.URL+"/devices/refresh-token", expired, nil)
	if status != http.StatusUnauthorized || authCode(t, body) != "device_revoked" {
		t.Errorf("revoked+expired heal: %d %s, want 401 device_revoked", status, body)
	}
}

func TestInvalidTokenCodes(t *testing.T) {
	server := healServer(t)
	defer server.Close()
	defer server.DB.Close()
	activateDevMode(t, server, "invalid@example.com")
	userID, deviceID := healIDs(t, server, "invalid@example.com")
	now := time.Now()

	cases := map[string]string{
		"garbage":      "not-a-jwt",
		"empty":        "",
		"wrong secret": mintDeviceJWT(t, "a-different-secret-entirely", userID, deviceID, now.Add(-time.Hour), now.Add(time.Hour)),
		"wrong secret expired": mintDeviceJWT(t, "a-different-secret-entirely", userID, deviceID,
			now.Add(-40*24*time.Hour), now.Add(-10*24*time.Hour)),
		"unknown device": mintDeviceJWT(t, server.Config.JWTSecret, userID, uuid.New().String(),
			now.Add(-time.Hour), now.Add(time.Hour)),
	}
	for name, token := range cases {
		status, body := authedRequest(t, "GET", server.URL+"/devices", token, nil)
		want := "device_token_invalid"
		if name == "unknown device" {
			want = "device_revoked"
		}
		if status != http.StatusUnauthorized || authCode(t, body) != want {
			t.Errorf("%s GET: %d %s, want 401 %s", name, status, body, want)
		}
		status, body = authedRequest(t, "POST", server.URL+"/devices/refresh-token", token, nil)
		if status != http.StatusUnauthorized || authCode(t, body) != want {
			t.Errorf("%s refresh: %d %s, want 401 %s", name, status, body, want)
		}
	}
}

func TestConcurrentHealExactlyOneWins(t *testing.T) {
	server := healServer(t)
	defer server.Close()
	defer server.DB.Close()
	activateDevMode(t, server, "race-heal@example.com")
	userID, deviceID := healIDs(t, server, "race-heal@example.com")
	now := time.Now()
	expired := mintDeviceJWT(t, server.Config.JWTSecret, userID, deviceID,
		now.Add(-40*24*time.Hour), now.Add(-10*24*time.Hour))
	if _, err := server.DB.Exec(`DELETE FROM auth_tokens WHERE device_id = ?`, deviceID); err != nil {
		t.Fatal(err)
	}
	insertDeviceTokenRow(t, server, userID, deviceID, expired,
		now.Add(-40*24*time.Hour), now.Add(-10*24*time.Hour), false)

	var wg sync.WaitGroup
	statuses := make([]int, 2)
	for i := range statuses {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			st, _ := authedRequest(t, "POST", server.URL+"/devices/refresh-token", expired, nil)
			statuses[i] = st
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
		t.Fatalf("concurrent heal statuses=%v, want exactly one 200", statuses)
	}
}

func TestCleanupKeepsExpiredDeviceTokenRows(t *testing.T) {
	server := healServer(t)
	defer server.Close()
	defer server.DB.Close()
	_, token := activateDevMode(t, server, "cleanup-heal@example.com")
	userID, deviceID := healIDs(t, server, "cleanup-heal@example.com")
	now := time.Now().UTC()

	expiredDevice := mintDeviceJWT(t, server.Config.JWTSecret, userID, deviceID,
		now.Add(-40*24*time.Hour), now.Add(-10*24*time.Hour))
	insertDeviceTokenRow(t, server, userID, deviceID, expiredDevice,
		now.Add(-40*24*time.Hour), now.Add(-10*24*time.Hour), false)
	if _, err := server.DB.Exec(
		`INSERT INTO auth_tokens (id, user_id, device_id, type, token_hash, expires_at, created_at, revoked)
		 VALUES ('expired-magic', ?, NULL, 'magic', 'hash-expired-magic', ?, ?, FALSE)`,
		userID, now.Add(-time.Hour), now.Add(-2*time.Hour),
	); err != nil {
		t.Fatal(err)
	}

	// Minting a pairing code runs cleanup.
	status, body := authedRequest(t, "POST", server.URL+"/auth/pairing", token,
		[]byte(`{"email":"cleanup-heal@example.com"}`))
	if status != http.StatusOK {
		t.Fatalf("pairing mint: %d %s", status, body)
	}
	var deviceRows, magicRows int
	hash := sha256.Sum256([]byte(expiredDevice))
	if err := server.DB.QueryRow(
		`SELECT COUNT(*) FROM auth_tokens WHERE token_hash = ?`, hex.EncodeToString(hash[:]),
	).Scan(&deviceRows); err != nil {
		t.Fatal(err)
	}
	if err := server.DB.QueryRow(
		`SELECT COUNT(*) FROM auth_tokens WHERE id = 'expired-magic'`,
	).Scan(&magicRows); err != nil {
		t.Fatal(err)
	}
	if deviceRows != 1 {
		t.Errorf("expired device row count=%d, want 1 (kept for heal)", deviceRows)
	}
	if magicRows != 0 {
		t.Errorf("expired magic row count=%d, want 0 (cleaned)", magicRows)
	}
}
