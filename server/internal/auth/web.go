package auth

import (
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"mysync-server/internal/models"
)

// Web account sign-in. This is a deliberately separate credential family
// from device pairing:
//
//   - The emailed sign-in token has type "web_login" in auth_tokens. Every
//     device-creation path (magic "magic", invite, pairing) matches on its
//     own type, so a web_login token cannot pair a device.
//   - A device token (JWT, type "device") or a magic/invite/pairing token
//     cannot open a web session: ConsumeWebLoginToken only matches
//     "web_login" rows, and a JWT's hash is never such a row.
//   - The session cookie value is an opaque random token whose hash lives
//     in web_sessions. It is not a JWT and ValidateDeviceToken rejects it,
//     so a leaked session cannot sync tabs/bookmarks/history.

const (
	// WebLoginTokenTTL is how long an emailed account sign-in link lives.
	WebLoginTokenTTL = 15 * time.Minute
	// WebSessionTTL is the account-page session lifetime (~30 days).
	WebSessionTTL = 30 * 24 * time.Hour
)

// ErrWebSessionInvalid covers unknown, expired, and revoked web sessions
// and web-login tokens alike; callers must not distinguish them to the
// client.
var ErrWebSessionInvalid = errors.New("invalid or expired web session")

// GenerateWebLoginToken mints a single-use account sign-in token for an
// email address, revoking any prior unused one (same one-live-token rule
// as magic links). The plaintext is returned once for the email.
func (s *Service) GenerateWebLoginToken(email string) (string, error) {
	token, err := generateRandomToken(32)
	if err != nil {
		return "", fmt.Errorf("failed to generate token: %w", err)
	}
	user, err := s.createOrGetUser(email)
	if err != nil {
		return "", fmt.Errorf("failed to create/get user: %w", err)
	}
	now := time.Now()
	authToken := &models.AuthToken{
		ID:        uuid.New().String(),
		UserID:    user.ID,
		Type:      "web_login",
		TokenHash: hashToken(token),
		ExpiresAt: now.Add(WebLoginTokenTTL),
		CreatedAt: now,
	}
	if err := s.storeAuthTokenReplacingPrior(authToken); err != nil {
		return "", fmt.Errorf("failed to store web login token: %w", err)
	}
	return token, nil
}

// ConsumeWebLoginToken atomically consumes a web_login token and returns
// the user it signs in. Consumption is a conditional UPDATE with a
// rows-affected check, so concurrent redemptions cannot both succeed.
func (s *Service) ConsumeWebLoginToken(token string) (userID string, err error) {
	now := time.Now()
	tx, err := s.db.Begin()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()

	var tokenID string
	var expiresAt time.Time
	err = tx.QueryRow(
		`SELECT id, user_id, expires_at FROM auth_tokens
		 WHERE token_hash = ? AND type = 'web_login' AND revoked = FALSE`,
		hashToken(token),
	).Scan(&tokenID, &userID, &expiresAt)
	if err == sql.ErrNoRows {
		return "", ErrWebSessionInvalid
	}
	if err != nil {
		return "", err
	}
	// Expiry is judged in Go: stored timestamps carry mixed timezone
	// offsets, so SQL time comparison misjudges on non-UTC hosts.
	if !expiresAt.After(now) {
		return "", ErrWebSessionInvalid
	}
	res, err := tx.Exec(
		`UPDATE auth_tokens SET revoked = TRUE WHERE id = ? AND revoked = FALSE`,
		tokenID,
	)
	if err != nil {
		return "", err
	}
	if rows, _ := res.RowsAffected(); rows != 1 {
		return "", ErrWebSessionInvalid
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	return userID, nil
}

// CreateWebSession starts a server-side session for a user and returns
// the cookie value (plaintext, shown once) and its expiry. Only the hash
// is stored. Expired/revoked sessions for the user are swept here so the
// table stays bounded without a background job.
func (s *Service) CreateWebSession(userID string) (string, time.Time, error) {
	token, err := generateRandomToken(32)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("failed to generate session token: %w", err)
	}
	now := time.Now()
	expiresAt := now.Add(WebSessionTTL)

	tx, err := s.db.Begin()
	if err != nil {
		return "", time.Time{}, err
	}
	defer tx.Rollback()

	rows, err := tx.Query(
		`SELECT id, expires_at, revoked_at FROM web_sessions WHERE user_id = ?`, userID)
	if err != nil {
		return "", time.Time{}, err
	}
	var dead []string
	for rows.Next() {
		var id string
		var exp time.Time
		var revokedAt sql.NullTime
		if err := rows.Scan(&id, &exp, &revokedAt); err != nil {
			rows.Close()
			return "", time.Time{}, err
		}
		if revokedAt.Valid || !exp.After(now) {
			dead = append(dead, id)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return "", time.Time{}, err
	}
	rows.Close()
	for _, id := range dead {
		if _, err := tx.Exec(`DELETE FROM web_sessions WHERE id = ?`, id); err != nil {
			return "", time.Time{}, err
		}
	}

	if _, err := tx.Exec(
		`INSERT INTO web_sessions (id, user_id, token_hash, created_at, expires_at)
		 VALUES (?, ?, ?, ?, ?)`,
		uuid.New().String(), userID, hashToken(token), now, expiresAt,
	); err != nil {
		return "", time.Time{}, fmt.Errorf("failed to store web session: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return "", time.Time{}, err
	}
	return token, expiresAt, nil
}

// ValidateWebSession resolves a session cookie value to its user.
// Unknown, expired, and revoked all return ErrWebSessionInvalid.
func (s *Service) ValidateWebSession(token string) (string, error) {
	if token == "" {
		return "", ErrWebSessionInvalid
	}
	var userID string
	var expiresAt time.Time
	var revokedAt sql.NullTime
	err := s.db.QueryRow(
		`SELECT user_id, expires_at, revoked_at FROM web_sessions WHERE token_hash = ?`,
		hashToken(token),
	).Scan(&userID, &expiresAt, &revokedAt)
	if err == sql.ErrNoRows {
		return "", ErrWebSessionInvalid
	}
	if err != nil {
		return "", err
	}
	if revokedAt.Valid || !expiresAt.After(time.Now()) {
		return "", ErrWebSessionInvalid
	}
	return userID, nil
}

// RevokeWebSession signs one session out. Unknown tokens are a no-op so
// logout is idempotent.
func (s *Service) RevokeWebSession(token string) error {
	if token == "" {
		return nil
	}
	_, err := s.db.Exec(
		`UPDATE web_sessions SET revoked_at = ? WHERE token_hash = ? AND revoked_at IS NULL`,
		time.Now(), hashToken(token),
	)
	return err
}

// DevWebLogin creates-or-gets a user and starts a web session without
// email. DEV_MODE only — the caller gates on config, mirroring DevLogin.
func (s *Service) DevWebLogin(email string) (string, time.Time, error) {
	user, err := s.createOrGetUserMode(email, true)
	if err != nil {
		return "", time.Time{}, err
	}
	return s.CreateWebSession(user.ID)
}
