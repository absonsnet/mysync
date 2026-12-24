package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"

	"mysync-server/internal/config"
	"mysync-server/internal/models"
	"mysync-server/internal/storage"
)

// lastSeenThrottleInterval avoids hammering the devices row on every
// authed request while snapshot/events hold other table locks.
const lastSeenThrottleInterval = 5 * time.Second

// maxLastSeenEntries bounds the in-process last-seen throttle map. Entries
// older than the throttle interval can never cause a skip, so sweeping them
// once the map grows past this size loses nothing; without a bound, every
// device that ever authenticated left a permanent entry.
const maxLastSeenEntries = 1024

// Device-token failure classes. The API layer maps these to stable client
// codes (device_token_expired / device_revoked / device_token_invalid) so
// the extension can tell "heal by refreshing" from "re-pair required"
// instead of treating every 401 alike. Wrap, never replace, these errors.
var (
	// ErrTokenExpired: signature valid, device still active, but the JWT
	// expiry has passed. Healable via RefreshDeviceToken.
	ErrTokenExpired = errors.New("device token expired")
	// ErrTokenRevoked: the token, or its device, was revoked (rotation,
	// device removal, unpair-all) or superseded by a newer token.
	ErrTokenRevoked = errors.New("token has been revoked")
	// ErrTokenInvalid: malformed, bad signature, wrong type, or claims
	// that do not reference a device token this server issued.
	ErrTokenInvalid = errors.New("invalid token")
	// ErrRegistrationClosed: REGISTRATION_MODE=invite and the email has
	// no account yet. Handlers must answer exactly as for a known
	// account (no email sent) so existence is not leaked.
	ErrRegistrationClosed = errors.New("registration is invite-only")
	// ErrDeviceLimit: account already has MaxDevicesPerUser devices.
	ErrDeviceLimit = errors.New("device limit reached for this account")
)

// Service handles authentication operations
type Service struct {
	db     *storage.DB
	config *config.Config

	// lastSeenAt maps deviceID -> time of the last successful last_seen
	// write (in-process, best-effort, bounded by maxLastSeenEntries).
	lastSeenMu sync.Mutex
	lastSeenAt map[string]time.Time
}

// NewService creates a new authentication service
func NewService(db *storage.DB, config *config.Config) *Service {
	return &Service{
		db:         db,
		config:     config,
		lastSeenAt: make(map[string]time.Time),
	}
}

// Claims represents JWT token claims
type Claims struct {
	UserID   string `json:"user_id"`
	DeviceID string `json:"device_id"`
	Type     string `json:"type"`
	jwt.RegisteredClaims
}

// GenerateMagicLink creates a magic link token for user authentication
func (s *Service) GenerateMagicLink(email, deviceName string) (string, error) {
	// Generate random token
	token, err := generateRandomToken(32)
	if err != nil {
		return "", fmt.Errorf("failed to generate token: %w", err)
	}

	// Create or get user
	user, err := s.createOrGetUser(email)
	if err != nil {
		return "", err
	}

	// Store magic link token
	tokenHash := hashToken(token)
	authToken := &models.AuthToken{
		ID:        uuid.New().String(),
		UserID:    user.ID,
		Type:      "magic",
		TokenHash: tokenHash,
		ExpiresAt: time.Now().Add(15 * time.Minute), // 15 minute expiry
		CreatedAt: time.Now(),
	}

	if err := s.storeAuthTokenReplacingPrior(authToken); err != nil {
		return "", fmt.Errorf("failed to store magic token: %w", err)
	}

	return token, nil
}

// CountDevices returns the total number of non-revoked devices across all
// users. Used at boot time to decide whether to auto-mint a bootstrap invite
// token for the first device.
func (s *Service) CountDevices() (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM devices WHERE revoked_at IS NULL`).Scan(&n)
	if err != nil {
		return 0, err
	}
	return n, nil
}

// GenerateInviteToken creates a long-lived, single-use invite token that an
// admin can hand off over any secure channel (no SMTP required). The token
// is returned in plaintext exactly once so the caller can print it; the DB
// only stores a SHA-256 hash.
//
// Use this as the primary bootstrap path for self-hosted deployments that
// don't want to run a mail server. Runtime rate limits at the HTTP layer
// still apply when the token is later redeemed.
func (s *Service) GenerateInviteToken(email string, ttl time.Duration) (string, error) {
	if ttl <= 0 {
		ttl = 24 * time.Hour
	}

	token, err := generateRandomToken(24)
	if err != nil {
		return "", fmt.Errorf("failed to generate invite token: %w", err)
	}

	user, err := s.createOrGetUserMode(email, true)
	if err != nil {
		return "", fmt.Errorf("failed to create/get user: %w", err)
	}

	authToken := &models.AuthToken{
		ID:        uuid.New().String(),
		UserID:    user.ID,
		Type:      "invite",
		TokenHash: hashToken(token),
		ExpiresAt: time.Now().Add(ttl),
		CreatedAt: time.Now(),
	}

	// Minting a fresh invite (including the first-boot bootstrap invite on
	// every restart) revokes any prior unused invite for this user, so old
	// log lines / copies stop being valid credentials.
	if err := s.storeAuthTokenReplacingPrior(authToken); err != nil {
		return "", fmt.Errorf("failed to store invite token: %w", err)
	}

	return token, nil
}

// ActivateWithInvite consumes an invite token and returns device credentials.
// Behaves the same as ActivateDevice / RegisterDeviceWithPairing but from a
// different token source.
func (s *Service) ActivateWithInvite(token, deviceName, browser string) (*models.ActivateResponse, error) {
	return s.consumeTokenAndCreateDevice(token, "invite", deviceName, browser)
}

// GeneratePairingCode creates a short-lived pairing code for the given
// (already authenticated) user. The caller must have proven control of an
// existing device for this user; codes are never minted for a bare email
// address. Minting revokes any prior unused pairing code for the user so
// only the newest code can be redeemed.
func (s *Service) GeneratePairingCode(userID string) (string, error) {
	// Redemption looks a code up by hash alone, so an active code must
	// be unique across ALL accounts or it could pair into a stranger's
	// account. Regenerate on collision (6 digits: collisions become
	// likely once many codes are live at once).
	var code string
	for attempt := 0; attempt < 20; attempt++ {
		candidate, err := generateNumericCode(6)
		if err != nil {
			return "", fmt.Errorf("failed to generate pairing code: %w", err)
		}
		var clash int
		if err := s.db.QueryRow(
			`SELECT COUNT(*) FROM auth_tokens
			 WHERE token_hash = ? AND type = 'pairing'
			   AND revoked = FALSE AND expires_at > ?`,
			hashToken(candidate), time.Now(),
		).Scan(&clash); err != nil {
			return "", err
		}
		if clash == 0 {
			code = candidate
			break
		}
	}
	if code == "" {
		return "", fmt.Errorf("failed to generate a unique pairing code; try again")
	}

	authToken := &models.AuthToken{
		ID:        uuid.New().String(),
		UserID:    userID,
		Type:      "pairing",
		TokenHash: hashToken(code),
		ExpiresAt: time.Now().Add(15 * time.Minute),
		CreatedAt: time.Now(),
	}

	if err := s.storeAuthTokenReplacingPrior(authToken); err != nil {
		return "", fmt.Errorf("failed to store pairing token: %w", err)
	}

	return code, nil
}

// ActivateDevice activates a device using a magic link token
func (s *Service) ActivateDevice(token, deviceName, browser string) (*models.ActivateResponse, error) {
	return s.consumeTokenAndCreateDevice(token, "magic", deviceName, browser)
}

// RegisterDeviceWithPairing registers a device using a pairing code.
func (s *Service) RegisterDeviceWithPairing(code, deviceName, browser string) (*models.ActivateResponse, error) {
	return s.consumeTokenAndCreateDevice(code, "pairing", deviceName, browser)
}

// consumeTokenAndCreateDevice atomically consumes a single-use auth token
// (magic / invite / pairing) and creates the device it authorises, all in
// one transaction. Consumption is a conditional UPDATE ... WHERE
// revoked = FALSE with a rows-affected check, so two concurrent redemptions
// of the same token cannot both succeed, and a failure part-way through
// leaves neither an orphan device nor a half-consumed token.
func (s *Service) consumeTokenAndCreateDevice(token, tokenType, deviceName, browser string) (*models.ActivateResponse, error) {
	tokenHash := hashToken(token)
	now := time.Now()

	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	// Fetch up to two live matches: a pairing code that somehow matches
	// two accounts must redeem into neither.
	rows, err := tx.Query(
		`SELECT id, user_id FROM auth_tokens
		 WHERE token_hash = ? AND type = ? AND expires_at > ? AND revoked = FALSE
		 LIMIT 2`,
		tokenHash, tokenType, now,
	)
	if err != nil {
		return nil, err
	}
	var matches [][2]string
	for rows.Next() {
		var id, uid string
		if err := rows.Scan(&id, &uid); err != nil {
			rows.Close()
			return nil, err
		}
		matches = append(matches, [2]string{id, uid})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(matches) != 1 {
		return nil, fmt.Errorf("invalid or expired %s token", tokenType)
	}
	tokenID, userID := matches[0][0], matches[0][1]

	if s.config != nil && s.config.MaxDevicesPerUser > 0 {
		var deviceCount int
		if err := tx.QueryRow(
			`SELECT COUNT(*) FROM devices WHERE user_id = ? AND revoked_at IS NULL`,
			userID,
		).Scan(&deviceCount); err != nil {
			return nil, err
		}
		if deviceCount >= s.config.MaxDevicesPerUser {
			return nil, ErrDeviceLimit
		}
	}

	res, err := tx.Exec(
		`UPDATE auth_tokens SET revoked = TRUE
		 WHERE id = ? AND revoked = FALSE AND expires_at > ?`,
		tokenID, now,
	)
	if err != nil {
		return nil, err
	}
	if rows, _ := res.RowsAffected(); rows != 1 {
		return nil, fmt.Errorf("invalid or expired %s token: already consumed", tokenType)
	}

	device := &models.Device{
		ID:         uuid.New().String(),
		UserID:     userID,
		Browser:    browser,
		DeviceName: deviceName,
		CreatedAt:  now,
		LastSeenAt: now,
	}
	if _, err := tx.Exec(
		`INSERT INTO devices (id, user_id, browser, device_name, created_at, last_seen_at)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		device.ID, device.UserID, device.Browser, device.DeviceName, device.CreatedAt, device.LastSeenAt,
	); err != nil {
		return nil, fmt.Errorf("failed to create device: %w", err)
	}
	if _, err := tx.Exec(
		`INSERT INTO device_versions (device_id, user_id, version) VALUES (?, ?, 0)`,
		device.ID, device.UserID,
	); err != nil {
		return nil, fmt.Errorf("failed to create device version: %w", err)
	}

	deviceToken, expiresAt, err := s.generateDeviceToken(userID, device.ID)
	if err != nil {
		return nil, fmt.Errorf("failed to generate device token: %w", err)
	}
	if _, err := tx.Exec(
		`INSERT INTO auth_tokens (id, user_id, device_id, type, token_hash, expires_at, created_at, revoked)
		 VALUES (?, ?, ?, 'device', ?, ?, ?, FALSE)`,
		uuid.New().String(), userID, device.ID, hashToken(deviceToken), expiresAt, now,
	); err != nil {
		return nil, fmt.Errorf("failed to store device token: %w", err)
	}
	_ = cleanupAuthTokensTx(tx, now)

	if err := tx.Commit(); err != nil {
		return nil, err
	}

	email, _ := s.getUserEmail(userID)
	return &models.ActivateResponse{
		DeviceToken: deviceToken,
		UserID:      userID,
		DeviceID:    device.ID,
		Email:       email,
		ExpiresAt:   expiresAt,
	}, nil
}

// cleanupAuthTokensTx deletes dead auth_tokens rows in bounded batches:
// expired single-use rows (magic/invite/pairing), and revoked rows older
// than a week. Expired DEVICE rows are kept while not revoked: they are
// the record that an expired-but-not-revoked token may heal via
// RefreshDeviceToken, and deleting one on another device's mint used to
// silently unpair idle browsers. Growth stays bounded because rotation
// revokes the superseded row, which then ages out here. Run on every
// mint; failures are the caller's to treat as best-effort or fatal.
func cleanupAuthTokensTx(tx *sql.Tx, now time.Time) error {
	// Evaluated in Go, not SQL: stored timestamps carry mixed timezone
	// offsets (server-local vs UTC), so lexical or SQLite time-function
	// comparison misjudges expiry on non-UTC hosts. Bounded batch of the
	// oldest rows; called on every mint, so the table drains steadily.
	rows, err := tx.Query(`SELECT id, type, expires_at, created_at, revoked
		FROM auth_tokens ORDER BY created_at ASC LIMIT 1000`)
	if err != nil {
		return err
	}
	var dead []string
	for rows.Next() {
		var id, tokenType string
		var expires, created time.Time
		var revoked bool
		if err := rows.Scan(&id, &tokenType, &expires, &created, &revoked); err != nil {
			rows.Close()
			return err
		}
		expiredSingleUse := tokenType != "device" && !expires.After(now)
		revokedOld := revoked && created.Before(now.Add(-7*24*time.Hour))
		if expiredSingleUse || revokedOld {
			dead = append(dead, id)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, id := range dead {
		if _, err := tx.Exec(`DELETE FROM auth_tokens WHERE id = ?`, id); err != nil {
			return err
		}
	}
	return nil
}

// storeAuthTokenReplacingPrior stores a single-use token after revoking any
// prior unused token of the same type for the same user, in one
// transaction. At most one magic link / invite / pairing code per user is
// live at a time.
func (s *Service) storeAuthTokenReplacingPrior(token *models.AuthToken) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.Exec(
		`UPDATE auth_tokens SET revoked = TRUE
		 WHERE user_id = ? AND type = ? AND revoked = FALSE`,
		token.UserID, token.Type,
	); err != nil {
		return err
	}
	if _, err := tx.Exec(
		`INSERT INTO auth_tokens (id, user_id, device_id, type, token_hash, expires_at, created_at, revoked)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		token.ID, token.UserID, nil, token.Type, token.TokenHash, token.ExpiresAt, token.CreatedAt, token.Revoked,
	); err != nil {
		return err
	}
	// Best-effort housekeeping on mint; never block issuing a token on it.
	_ = cleanupAuthTokensTx(tx, time.Now())
	return tx.Commit()
}

// DevLogin creates a device and returns a device token without magic link.
// Intended for local testing when DEV_MODE=true.
func (s *Service) DevLogin(email, deviceName, browser string) (*models.ActivateResponse, error) {
	if deviceName == "" {
		deviceName = "Dev Device"
	}
	if browser == "" {
		browser = "unknown"
	}

	user, err := s.createOrGetUserMode(email, true)
	if err != nil {
		return nil, fmt.Errorf("failed to create/get user: %w", err)
	}

	device := &models.Device{
		ID:         uuid.New().String(),
		UserID:     user.ID,
		Browser:    browser,
		DeviceName: deviceName,
		CreatedAt:  time.Now(),
		LastSeenAt: time.Now(),
	}

	if err := s.createDevice(device); err != nil {
		return nil, fmt.Errorf("failed to create device: %w", err)
	}

	deviceToken, expiresAt, err := s.generateDeviceToken(user.ID, device.ID)
	if err != nil {
		return nil, fmt.Errorf("failed to generate device token: %w", err)
	}

	deviceTokenHash := hashToken(deviceToken)
	deviceAuthToken := &models.AuthToken{
		ID:        uuid.New().String(),
		UserID:    user.ID,
		DeviceID:  device.ID,
		Type:      "device",
		TokenHash: deviceTokenHash,
		ExpiresAt: expiresAt,
		CreatedAt: time.Now(),
	}

	if err := s.storeDeviceToken(deviceAuthToken); err != nil {
		return nil, fmt.Errorf("failed to store device token: %w", err)
	}

	return &models.ActivateResponse{
		DeviceToken: deviceToken,
		UserID:      user.ID,
		DeviceID:    device.ID,
		Email:       email,
		ExpiresAt:   expiresAt,
	}, nil
}

// parseDeviceToken verifies the JWT signature and shape. Expiry is
// reported separately (expired=true, err=nil): the jwt library verifies
// the signature before claim validation, so an expired result still
// proves this server issued the token — the basis for healing. Every
// other failure is ErrTokenInvalid.
func (s *Service) parseDeviceToken(tokenString string) (claims *Claims, expired bool, err error) {
	token, parseErr := jwt.ParseWithClaims(tokenString, &Claims{}, func(token *jwt.Token) (interface{}, error) {
		if _, ok := token.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, fmt.Errorf("unexpected signing method: %v", token.Header["alg"])
		}
		return []byte(s.config.JWTSecret), nil
	}, jwt.WithValidMethods([]string{"HS256"}), jwt.WithExpirationRequired())

	if token == nil {
		// Not even three dot-separated parts.
		return nil, false, fmt.Errorf("%w: malformed token", ErrTokenInvalid)
	}
	claims, ok := token.Claims.(*Claims)
	if !ok || claims == nil {
		return nil, false, fmt.Errorf("%w: invalid token claims", ErrTokenInvalid)
	}
	if parseErr != nil {
		if errors.Is(parseErr, jwt.ErrTokenExpired) {
			expired = true
		} else {
			return nil, false, fmt.Errorf("%w: %v", ErrTokenInvalid, parseErr)
		}
	} else if !token.Valid {
		return nil, false, fmt.Errorf("%w: invalid token claims", ErrTokenInvalid)
	}
	if claims.Type != "device" || claims.UserID == "" || claims.DeviceID == "" ||
		claims.ExpiresAt == nil || claims.IssuedAt == nil {
		return nil, false, fmt.Errorf("%w: not a device token", ErrTokenInvalid)
	}
	return claims, expired, nil
}

// tokenRowState classifies the auth_tokens record for a presented device
// token. query is s.db or a transaction. Rules:
//   - a live (non-revoked) row for this hash: usable (subject to expiry).
//   - rows exist but all revoked: ErrTokenRevoked.
//   - no row and token not expired: ErrTokenRevoked (never issued here,
//     or its record aged out after revocation).
//   - no row and token expired: healable ONLY when no newer device token
//     was issued for the device after this one. Older servers deleted
//     expired device rows on mint, so a missing row alone cannot mean
//     revoked for an expired token; a newer row means this token was
//     superseded by rotation and must stay dead.
type rowQuerier interface {
	QueryRow(query string, args ...interface{}) *sql.Row
	Query(query string, args ...interface{}) (*sql.Rows, error)
}

func tokenRowState(query rowQuerier, claims *Claims, tokenHash string, expired bool) error {
	var live, total int
	if err := query.QueryRow(
		`SELECT COALESCE(SUM(CASE WHEN revoked = FALSE THEN 1 ELSE 0 END), 0), COUNT(*)
		 FROM auth_tokens WHERE token_hash = ? AND type = 'device'`, tokenHash,
	).Scan(&live, &total); err != nil {
		return fmt.Errorf("failed to check token status: %w", err)
	}
	if live > 0 {
		return nil
	}
	if total > 0 || !expired {
		return ErrTokenRevoked
	}
	// Expired with no record: superseded if a different device token for
	// this device was created after this token was issued. Row timestamps
	// are compared in Go (mixed timezone offsets; see cleanup).
	rows, err := query.Query(
		`SELECT created_at FROM auth_tokens
		 WHERE device_id = ? AND user_id = ? AND type = 'device' AND token_hash != ?`,
		claims.DeviceID, claims.UserID, tokenHash)
	if err != nil {
		return fmt.Errorf("failed to check token status: %w", err)
	}
	defer rows.Close()
	issuedAt := claims.IssuedAt.Time
	for rows.Next() {
		var created time.Time
		if err := rows.Scan(&created); err != nil {
			return fmt.Errorf("failed to check token status: %w", err)
		}
		if created.After(issuedAt) {
			return ErrTokenRevoked
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("failed to check token status: %w", err)
	}
	return nil
}

// ValidateDeviceToken validates a device JWT token. In addition to signature
// + expiry checks, we require that the backing device still exists and has
// not been revoked. This lets `DELETE /devices/{id}` invalidate every token
// for a device in O(1) without maintaining a large token blacklist.
// Failures wrap ErrTokenExpired / ErrTokenRevoked / ErrTokenInvalid;
// revocation wins over expiry so a revoked device is never told to heal.
func (s *Service) ValidateDeviceToken(tokenString string) (*Claims, error) {
	claims, expired, err := s.parseDeviceToken(tokenString)
	if err != nil {
		return nil, err
	}
	if err := s.checkDeviceActive(claims.DeviceID, claims.UserID); err != nil {
		return nil, err
	}
	if err := tokenRowState(s.db, claims, hashToken(tokenString), expired); err != nil {
		return nil, err
	}
	if expired {
		return nil, ErrTokenExpired
	}
	return claims, nil
}

// checkDeviceActive returns nil when a device exists, belongs to userID, and
// has not been revoked. Any other state yields an error.
func (s *Service) checkDeviceActive(deviceID, userID string) error {
	var revokedAt sql.NullTime
	err := s.db.QueryRow(
		`SELECT revoked_at FROM devices WHERE id = ? AND user_id = ?`,
		deviceID, userID,
	).Scan(&revokedAt)
	if err == sql.ErrNoRows {
		return fmt.Errorf("%w: device no longer exists", ErrTokenRevoked)
	}
	if err != nil {
		return fmt.Errorf("failed to check device status: %w", err)
	}
	if revokedAt.Valid {
		return fmt.Errorf("%w: device has been revoked", ErrTokenRevoked)
	}
	return nil
}

// RevokeDevice marks a device as revoked and invalidates any device tokens
// issued for it.  Callers must verify ownership before invoking this.
func (s *Service) RevokeDevice(deviceID, userID string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	res, err := tx.Exec(
		`UPDATE devices SET revoked_at = ? WHERE id = ? AND user_id = ? AND revoked_at IS NULL`,
		time.Now(), deviceID, userID,
	)
	if err != nil {
		return err
	}
	rows, _ := res.RowsAffected()
	if rows == 0 {
		return sql.ErrNoRows
	}

	// Revoke every auth token we've issued for this device so even a
	// valid-looking JWT held by the revoked device is rejected immediately.
	if _, err := tx.Exec(
		`UPDATE auth_tokens SET revoked = TRUE WHERE device_id = ? AND type = 'device'`,
		deviceID,
	); err != nil {
		return err
	}

	if err := tx.Commit(); err != nil {
		return err
	}
	s.lastSeenMu.Lock()
	delete(s.lastSeenAt, deviceID)
	s.lastSeenMu.Unlock()
	return nil
}

// UpdateDeviceLastSeen updates the last seen timestamp for a device
func (s *Service) UpdateDeviceLastSeen(deviceID string) error {
	if deviceID == "" {
		return nil
	}
	now := time.Now()
	s.lastSeenMu.Lock()
	if s.lastSeenAt == nil {
		s.lastSeenAt = make(map[string]time.Time)
	}
	if t, ok := s.lastSeenAt[deviceID]; ok && now.Sub(t) < lastSeenThrottleInterval {
		s.lastSeenMu.Unlock()
		return nil
	}
	s.lastSeenMu.Unlock()
	query := `UPDATE devices SET last_seen_at = ? WHERE id = ?`
	var err error
	for attempt := 0; attempt < 2; attempt++ {
		_, err = s.db.Exec(query, now, deviceID)
		if err == nil {
			s.lastSeenMu.Lock()
			if len(s.lastSeenAt) >= maxLastSeenEntries {
				// Sweep entries too old to throttle anything.
				for id, t := range s.lastSeenAt {
					if now.Sub(t) >= lastSeenThrottleInterval {
						delete(s.lastSeenAt, id)
					}
				}
			}
			// Still full of fresh entries (more distinct devices than the
			// bound inside one throttle window): skip recording rather
			// than growing without limit. Worst case is an extra
			// last_seen write for this device.
			if len(s.lastSeenAt) < maxLastSeenEntries {
				s.lastSeenAt[deviceID] = now
			}
			s.lastSeenMu.Unlock()
			return nil
		}
		if !isSQLBusy(err) {
			return err
		}
		if attempt < 1 {
			time.Sleep(20 * time.Millisecond)
			now = time.Now()
		}
	}
	return err
}

func isSQLBusy(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "SQLITE_BUSY") || strings.Contains(msg, "database is locked")
}

// Helper functions

func generateRandomToken(length int) (string, error) {
	bytes := make([]byte, length)
	if _, err := rand.Read(bytes); err != nil {
		return "", err
	}
	return hex.EncodeToString(bytes), nil
}

func generateNumericCode(length int) (string, error) {
	// Rejection sampling: byte % 10 is biased toward low digits.
	out := make([]byte, 0, length)
	buf := make([]byte, length*2)
	for len(out) < length {
		if _, err := rand.Read(buf); err != nil {
			return "", err
		}
		for _, b := range buf {
			if b < 250 { // largest multiple of 10 within a byte
				out = append(out, '0'+(b%10))
				if len(out) == length {
					break
				}
			}
		}
	}
	return string(out), nil
}

func hashToken(token string) string {
	hash := sha256.Sum256([]byte(token))
	return hex.EncodeToString(hash[:])
}

// UserEmail returns the email for a user ID (exported for handlers that
// need to bind a request to the authenticated account).
func (s *Service) UserEmail(userID string) (string, error) {
	return s.getUserEmail(userID)
}

// getUserEmail looks up the email for a user by their ID.
func (s *Service) getUserEmail(userID string) (string, error) {
	var email string
	err := s.db.QueryRow(`SELECT email FROM users WHERE id = ?`, userID).Scan(&email)
	if err != nil {
		return "", err
	}
	return email, nil
}

// createOrGetUser returns the user for an email, creating it on first use.
// The email is normalised (trimmed, lower-cased) here so every path —
// magic link, invite CLI, bootstrap, dev login — agrees on identity:
// Admin@Example.com and admin@example.com are the same account.
// INSERT OR IGNORE + re-select makes concurrent first-use requests safe:
// the loser of the race reads back the winner's row instead of failing on
// the unique-email constraint.
func (s *Service) createOrGetUser(email string) (*models.User, error) {
	return s.createOrGetUserMode(email, false)
}

// createOrGetUserMode: allowCreate=false honours REGISTRATION_MODE=invite
// (magic-link / web-login sign-in); admin invite and dev paths pass true.
func (s *Service) createOrGetUserMode(email string, allowCreate bool) (*models.User, error) {
	email = strings.ToLower(strings.TrimSpace(email))
	if len(email) > 254 {
		return nil, fmt.Errorf("email address too long")
	}
	if !allowCreate && s.config != nil &&
		s.config.RegistrationMode == "invite" {
		var exists int
		if err := s.db.QueryRow(
			`SELECT COUNT(*) FROM users WHERE email = ?`, email,
		).Scan(&exists); err != nil {
			return nil, err
		}
		if exists == 0 {
			return nil, ErrRegistrationClosed
		}
	}

	if _, err := s.db.Exec(
		`INSERT OR IGNORE INTO users (id, email, created_at, quota_limit_mb, quota_used_bytes)
		 VALUES (?, ?, ?, ?, 0)`,
		uuid.New().String(), email, time.Now(), s.config.QuotaLimitMB,
	); err != nil {
		return nil, err
	}

	var user models.User
	err := s.db.QueryRow(
		`SELECT id, email, created_at, quota_limit_mb, quota_used_bytes FROM users WHERE email = ?`,
		email,
	).Scan(&user.ID, &user.Email, &user.CreatedAt, &user.QuotaLimitMB, &user.QuotaUsedBytes)
	if err != nil {
		return nil, err
	}

	if _, err := s.db.Exec(
		`INSERT OR IGNORE INTO user_versions (user_id, version) VALUES (?, 0)`, user.ID,
	); err != nil {
		return nil, err
	}

	return &user, nil
}

func (s *Service) createDevice(device *models.Device) error {
	query := `INSERT INTO devices (id, user_id, browser, device_name, created_at, last_seen_at) 
			  VALUES (?, ?, ?, ?, ?, ?)`
	_, err := s.db.Exec(query, device.ID, device.UserID, device.Browser, device.DeviceName, device.CreatedAt, device.LastSeenAt)
	if err != nil {
		return err
	}

	_, err = s.db.Exec(`INSERT INTO device_versions (device_id, user_id, version) VALUES (?, ?, 0)`,
		device.ID, device.UserID)
	return err
}

func (s *Service) generateDeviceToken(userID, deviceID string) (string, time.Time, error) {
	ttl := s.config.TokenTTL
	if ttl <= 0 {
		// Direct-constructed configs (tests, embeddings) may leave TTL
		// unset; never mint an already-expired token.
		ttl = config.DefaultTokenTTL
	}
	expiresAt := time.Now().Add(ttl)
	claims := &Claims{
		UserID:   userID,
		DeviceID: deviceID,
		Type:     "device",
		RegisteredClaims: jwt.RegisteredClaims{
			// Unique jti per mint: without it, two tokens minted in the
			// same second for one device are byte-identical, so rotating
			// (revoke old + issue new) would revoke the new token too.
			ID:        uuid.New().String(),
			ExpiresAt: jwt.NewNumericDate(expiresAt),
			IssuedAt:  jwt.NewNumericDate(time.Now()),
			Issuer:    "mysync-server",
		},
	}

	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	tokenString, err := token.SignedString([]byte(s.config.JWTSecret))
	if err != nil {
		return "", time.Time{}, err
	}

	return tokenString, expiresAt, nil
}

func (s *Service) storeDeviceToken(token *models.AuthToken) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(
		`INSERT INTO auth_tokens (id, user_id, device_id, type, token_hash, expires_at, created_at, revoked)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		token.ID, token.UserID, token.DeviceID, token.Type, token.TokenHash, token.ExpiresAt, token.CreatedAt, token.Revoked,
	); err != nil {
		return err
	}
	_ = cleanupAuthTokensTx(tx, time.Now())
	return tx.Commit()
}

// RefreshDeviceToken rotates a device token, healing an expired one:
// the presented token may be valid or expired-but-not-revoked (signature
// verified, device still active, not superseded — see tokenRowState).
// Either way a fresh long-lived token is minted for the same user/device
// and the presented token is revoked atomically, so a leaked or ageing
// token can be replaced without re-pairing, and an idle browser whose
// token lapsed while it was closed recovers on its next run instead of
// silently stopping sync. Revoked/invalid tokens get the matching
// sentinel error; the client must re-pair.
func (s *Service) RefreshDeviceToken(oldToken string) (*models.RefreshTokenResponse, error) {
	claims, expired, err := s.parseDeviceToken(oldToken)
	if err != nil {
		return nil, err
	}
	return s.rotateDeviceToken(claims, oldToken, expired)
}

// RotateDeviceToken is RefreshDeviceToken for callers that already
// authenticated the token and know the expected user/device.
func (s *Service) RotateDeviceToken(userID, deviceID, oldToken string) (*models.RefreshTokenResponse, error) {
	claims, expired, err := s.parseDeviceToken(oldToken)
	if err != nil {
		return nil, err
	}
	if claims.UserID != userID || claims.DeviceID != deviceID {
		return nil, fmt.Errorf("%w: token does not match device", ErrTokenInvalid)
	}
	return s.rotateDeviceToken(claims, oldToken, expired)
}

func (s *Service) rotateDeviceToken(claims *Claims, oldToken string, expired bool) (*models.RefreshTokenResponse, error) {
	now := time.Now()
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	// Re-check inside the transaction so a device revoked concurrently
	// cannot refresh or heal.
	var revokedAt sql.NullTime
	err = tx.QueryRow(
		`SELECT revoked_at FROM devices WHERE id = ? AND user_id = ?`,
		claims.DeviceID, claims.UserID,
	).Scan(&revokedAt)
	if err == sql.ErrNoRows {
		return nil, fmt.Errorf("%w: device no longer exists", ErrTokenRevoked)
	}
	if err != nil {
		return nil, err
	}
	if revokedAt.Valid {
		return nil, fmt.Errorf("%w: device has been revoked", ErrTokenRevoked)
	}
	if err := tokenRowState(tx, claims, hashToken(oldToken), expired); err != nil {
		return nil, err
	}

	res, err := tx.Exec(
		`UPDATE auth_tokens SET revoked = TRUE
		 WHERE token_hash = ? AND device_id = ? AND user_id = ? AND type = 'device' AND revoked = FALSE`,
		hashToken(oldToken), claims.DeviceID, claims.UserID,
	)
	if err != nil {
		return nil, err
	}
	if rows, _ := res.RowsAffected(); rows == 0 {
		// Expired token whose record an older server cleaned up (the only
		// way to reach here; tokenRowState rejected every other missing
		// row). Leave a revoked tombstone so this exact token can never
		// heal twice, even after the replacement row ages out.
		if _, err := tx.Exec(
			`INSERT INTO auth_tokens (id, user_id, device_id, type, token_hash, expires_at, created_at, revoked)
			 VALUES (?, ?, ?, 'device', ?, ?, ?, TRUE)`,
			uuid.New().String(), claims.UserID, claims.DeviceID,
			hashToken(oldToken), claims.ExpiresAt.Time, now,
		); err != nil {
			return nil, fmt.Errorf("failed to tombstone healed token: %w", err)
		}
	}

	deviceToken, expiresAt, err := s.generateDeviceToken(claims.UserID, claims.DeviceID)
	if err != nil {
		return nil, fmt.Errorf("failed to generate device token: %w", err)
	}
	if _, err := tx.Exec(
		`INSERT INTO auth_tokens (id, user_id, device_id, type, token_hash, expires_at, created_at, revoked)
		 VALUES (?, ?, ?, 'device', ?, ?, ?, FALSE)`,
		uuid.New().String(), claims.UserID, claims.DeviceID, hashToken(deviceToken), expiresAt, now,
	); err != nil {
		return nil, fmt.Errorf("failed to store device token: %w", err)
	}
	if _, err := tx.Exec(
		`UPDATE devices SET last_seen_at = ? WHERE id = ?`, now, claims.DeviceID,
	); err != nil {
		return nil, err
	}
	_ = cleanupAuthTokensTx(tx, now)

	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &models.RefreshTokenResponse{
		DeviceToken: deviceToken,
		DeviceID:    claims.DeviceID,
		ExpiresAt:   expiresAt.UTC().Format(time.RFC3339),
	}, nil
}
