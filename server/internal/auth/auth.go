package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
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

// Service handles authentication operations
type Service struct {
	db     *storage.DB
	config *config.Config

	// lastSeenAt maps deviceID -> time of the last successful last_seen
	// write (in-process, best-effort).
	lastSeenAt sync.Map
}

// NewService creates a new authentication service
func NewService(db *storage.DB, config *config.Config) *Service {
	return &Service{
		db:     db,
		config: config,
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
		return "", fmt.Errorf("failed to create/get user: %w", err)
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

	user, err := s.createOrGetUser(email)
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
	code, err := generateNumericCode(6)
	if err != nil {
		return "", fmt.Errorf("failed to generate pairing code: %w", err)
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

	var tokenID, userID string
	err = tx.QueryRow(
		`SELECT id, user_id FROM auth_tokens
		 WHERE token_hash = ? AND type = ? AND expires_at > ? AND revoked = FALSE`,
		tokenHash, tokenType, now,
	).Scan(&tokenID, &userID)
	if err != nil {
		return nil, fmt.Errorf("invalid or expired %s token: %w", tokenType, err)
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

	user, err := s.createOrGetUser(email)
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

// ValidateDeviceToken validates a device JWT token. In addition to signature
// + expiry checks, we require that the backing device still exists and has
// not been revoked. This lets `DELETE /devices/{id}` invalidate every token
// for a device in O(1) without maintaining a large token blacklist.
func (s *Service) ValidateDeviceToken(tokenString string) (*Claims, error) {
	token, err := jwt.ParseWithClaims(tokenString, &Claims{}, func(token *jwt.Token) (interface{}, error) {
		if _, ok := token.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, fmt.Errorf("unexpected signing method: %v", token.Header["alg"])
		}
		return []byte(s.config.JWTSecret), nil
	}, jwt.WithValidMethods([]string{"HS256"}))

	if err != nil {
		return nil, fmt.Errorf("invalid token: %w", err)
	}

	claims, ok := token.Claims.(*Claims)
	if !ok || !token.Valid {
		return nil, fmt.Errorf("invalid token claims")
	}

	// Check if this specific token was revoked (e.g. rotated).
	tokenHash := hashToken(tokenString)
	if revoked, err := s.isTokenRevoked(tokenHash); err != nil {
		return nil, fmt.Errorf("failed to check token status: %w", err)
	} else if revoked {
		return nil, fmt.Errorf("token has been revoked")
	}

	// Check if the device itself is revoked or deleted.  The claims must
	// reference an existing, non-revoked device.
	if claims.DeviceID != "" {
		if err := s.checkDeviceActive(claims.DeviceID, claims.UserID); err != nil {
			return nil, err
		}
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
		return fmt.Errorf("device no longer exists")
	}
	if err != nil {
		return fmt.Errorf("failed to check device status: %w", err)
	}
	if revokedAt.Valid {
		return fmt.Errorf("device has been revoked")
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

	return tx.Commit()
}

// UpdateDeviceLastSeen updates the last seen timestamp for a device
func (s *Service) UpdateDeviceLastSeen(deviceID string) error {
	if deviceID == "" {
		return nil
	}
	now := time.Now()
	if t, ok := s.lastSeenAt.Load(deviceID); ok {
		if now.Sub(t.(time.Time)) < lastSeenThrottleInterval {
			return nil
		}
	}
	query := `UPDATE devices SET last_seen_at = ? WHERE id = ?`
	var err error
	for attempt := 0; attempt < 2; attempt++ {
		_, err = s.db.Exec(query, now, deviceID)
		if err == nil {
			s.lastSeenAt.Store(deviceID, now)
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
	bytes := make([]byte, length)
	if _, err := rand.Read(bytes); err != nil {
		return "", err
	}
	for i := range bytes {
		bytes[i] = '0' + (bytes[i] % 10)
	}
	return string(bytes), nil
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
	email = strings.ToLower(strings.TrimSpace(email))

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
	expiresAt := time.Now().Add(s.config.TokenTTL)
	claims := &Claims{
		UserID:   userID,
		DeviceID: deviceID,
		Type:     "device",
		RegisteredClaims: jwt.RegisteredClaims{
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
	query := `INSERT INTO auth_tokens (id, user_id, device_id, type, token_hash, expires_at, created_at, revoked) 
			  VALUES (?, ?, ?, ?, ?, ?, ?, ?)`
	_, err := s.db.Exec(query, token.ID, token.UserID, token.DeviceID, token.Type, token.TokenHash, token.ExpiresAt, token.CreatedAt, token.Revoked)
	return err
}

func (s *Service) isTokenRevoked(tokenHash string) (bool, error) {
	query := `SELECT revoked FROM auth_tokens WHERE token_hash = ?`
	var revoked bool
	err := s.db.QueryRow(query, tokenHash).Scan(&revoked)
	if err == sql.ErrNoRows {
		return true, nil // Token not found, consider revoked
	}
	return revoked, err
}
