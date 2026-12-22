package api

import (
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"mysync-server/internal/models"

	"github.com/gorilla/mux"
)

// refreshDeviceToken handles POST /devices/refresh-token. The presented
// device token may be valid (rotation) or expired-but-not-revoked (heal:
// an idle browser recovers without re-pairing). This route sits outside
// the auth middleware for exactly that reason; RefreshDeviceToken itself
// verifies signature, device state and revocation before minting a
// replacement for the same user/device and revoking the presented token
// atomically. Returns {device_token, device_id, expires_at (RFC3339)}.
// The old token is dead the moment this succeeds — including for
// realtime revalidation, so clients should reconnect streams with the
// new token. Failures carry device_token_expired / device_revoked /
// device_token_invalid codes; only revoked/invalid require re-pairing.
func (r *Router) refreshDeviceToken(w http.ResponseWriter, req *http.Request) {
	parts := strings.SplitN(req.Header.Get("Authorization"), " ", 2)
	if len(parts) != 2 || parts[0] != "Bearer" || strings.TrimSpace(parts[1]) == "" {
		writeCodedUnauthorized(w, "device_token_invalid", "Authorization header required")
		return
	}
	response, err := r.authService.RefreshDeviceToken(strings.TrimSpace(parts[1]))
	if err != nil {
		writeDeviceAuthFailure(w, err)
		return
	}
	writeJSON(w, response)
}

// listDevices handles GET /devices
func (r *Router) listDevices(w http.ResponseWriter, req *http.Request) {
	userID := getUserID(req.Context())

	devices, err := r.getDevicesForUser(userID)
	if err != nil {
		log.Printf("Failed to get devices: %v", err)
		writeError(w, "Database error", http.StatusInternalServerError)
		return
	}

	response := &models.DeviceListResponse{
		Devices: devices,
	}

	writeJSON(w, response)
}

// updateDevice handles PUT /devices/{id}
func (r *Router) updateDevice(w http.ResponseWriter, req *http.Request) {
	userID := getUserID(req.Context())
	deviceID := mux.Vars(req)["id"]

	var payload struct {
		DeviceName string `json:"device_name"`
	}

	if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
		writeError(w, "Invalid JSON payload", http.StatusBadRequest)
		return
	}

	payload.DeviceName = sanitizeDeviceName(payload.DeviceName)
	if payload.DeviceName == "" {
		writeError(w, "Device name is required", http.StatusBadRequest)
		return
	}

	// Revoked devices are intentionally excluded — there is no value in
	// renaming a device whose tokens are dead.
	query := `UPDATE devices SET device_name = ? WHERE id = ? AND user_id = ? AND revoked_at IS NULL`
	result, err := r.db.Exec(query, payload.DeviceName, deviceID, userID)
	if err != nil {
		log.Printf("Failed to update device name: %v", err)
		writeError(w, "Database error", http.StatusInternalServerError)
		return
	}

	if rows, _ := result.RowsAffected(); rows == 0 {
		writeError(w, "Device not found", http.StatusNotFound)
		return
	}

	writeJSON(w, map[string]string{
		"message": "Device updated",
	})
}

// revokeDevice handles DELETE /devices/{id}
//
// Marks the target device as revoked (scoped to the authenticated user) and
// invalidates every device-type auth token issued to it. The caller is
// permitted to revoke their own device — that's the "sign out everywhere"
// path we want to support.  After revocation we publish a realtime event so
// any connected WebSocket/SSE clients on that device terminate immediately.
func (r *Router) revokeDevice(w http.ResponseWriter, req *http.Request) {
	userID := getUserID(req.Context())
	targetID := mux.Vars(req)["id"]
	if targetID == "" {
		writeError(w, "Device id is required", http.StatusBadRequest)
		return
	}

	if err := r.authService.RevokeDevice(targetID, userID); err != nil {
		if err == sql.ErrNoRows {
			writeError(w, "Device not found", http.StatusNotFound)
			return
		}
		log.Printf("Failed to revoke device: %v", err)
		writeError(w, "Database error", http.StatusInternalServerError)
		return
	}

	// Broadcast the revocation so any live connections owned by the target
	// device (or any of the user's other devices watching the device list)
	// can react.  Revoked devices should drop their WS, flush state, and
	// return the user to the setup screen.
	r.notifyUser(userID, fmt.Sprintf(
		`{"type":"device_revoked","device_id":%q}`, targetID,
	))

	writeJSON(w, map[string]string{
		"message":   "Device revoked",
		"device_id": targetID,
	})
}

// getHistory handles GET /history
func (r *Router) getHistory(w http.ResponseWriter, req *http.Request) {
	userID := getUserID(req.Context())

	// Parse query parameters
	deviceID := req.URL.Query().Get("device_id")
	fromStr := req.URL.Query().Get("from")
	toStr := req.URL.Query().Get("to")
	cursor := req.URL.Query().Get("cursor")

	// Strict parameter validation: invalid limit/from/to/cursor is a 400,
	// not a silently-defaulted query. v1.2.0 sends limit 200/500/1000 and
	// passes next_cursor back verbatim, so this cannot break it.
	limit, ok := parseLimitParam(req.URL.Query(), "limit", 50, 1, 1000)
	if !ok {
		writeError(w, "Invalid limit parameter", http.StatusBadRequest)
		return
	}
	var fromTime, toTime *time.Time
	if fromStr != "" {
		t, ok := parseFilterTimeStrict(fromStr)
		if !ok {
			writeError(w, "Invalid from parameter", http.StatusBadRequest)
			return
		}
		fromTime = &t
	}
	if toStr != "" {
		t, ok := parseFilterTimeStrict(toStr)
		if !ok {
			writeError(w, "Invalid to parameter", http.StatusBadRequest)
			return
		}
		toTime = &t
	}
	cur, err := parseHistoryCursor(cursor)
	if err != nil {
		writeError(w, "Invalid cursor parameter", http.StatusBadRequest)
		return
	}

	history, nextCursor, err := r.getHistoryForUser(userID, deviceID, fromTime, toTime, limit, cur)
	if err != nil {
		log.Printf("Failed to get history: %v", err)
		writeError(w, "Database error", http.StatusInternalServerError)
		return
	}

	response := &models.HistoryResponse{
		Items:      history,
		NextCursor: nextCursor,
	}

	writeJSON(w, response)
}

// clearHistory handles POST /history/clear
func (r *Router) clearHistory(w http.ResponseWriter, req *http.Request) {
	userID := getUserID(req.Context())
	deviceID := getDeviceID(req.Context())

	tx, err := r.db.Begin()
	if err != nil {
		log.Printf("Failed to start transaction: %v", err)
		writeError(w, "Database error", http.StatusInternalServerError)
		return
	}
	defer tx.Rollback()

	_, err = tx.Exec(`DELETE FROM tab_history WHERE user_id = ?`, userID)
	if err != nil {
		log.Printf("Failed to clear history: %v", err)
		writeError(w, "Database error", http.StatusInternalServerError)
		return
	}

	if _, err := tx.Exec(`UPDATE users SET quota_used_bytes = 0 WHERE id = ?`, userID); err != nil {
		log.Printf("Failed to reset quota usage: %v", err)
		writeError(w, "Database error", http.StatusInternalServerError)
		return
	}

	if err := tx.Commit(); err != nil {
		log.Printf("Failed to commit history clear: %v", err)
		writeError(w, "Database error", http.StatusInternalServerError)
		return
	}

	// Notify even when the table was already empty: other devices may
	// still be displaying a cached copy.
	r.notifyUser(userID, fmt.Sprintf(
		`{"type":"history_cleared","device_id":%q}`, deviceID))
	writeJSON(w, map[string]string{"message": "History cleared"})
}

// getQuota handles GET /quota
func (r *Router) getQuota(w http.ResponseWriter, req *http.Request) {
	userID := getUserID(req.Context())

	quota, err := r.getQuotaForUser(userID)
	if err != nil {
		log.Printf("Failed to get quota: %v", err)
		writeError(w, "Database error", http.StatusInternalServerError)
		return
	}

	if err := r.attachQuotaHistoryBreakdown(userID, quota); err != nil {
		log.Printf("quota history breakdown: %v", err)
	}

	writeJSON(w, quota)
}

// attachQuotaHistoryBreakdown fills tab_history aggregates and a recent sample.
func (r *Router) attachQuotaHistoryBreakdown(userID string, q *models.QuotaStatus) error {
	var n, sum int64
	if err := r.db.QueryRow(`
		SELECT COUNT(*), COALESCE(SUM(size_bytes), 0) FROM tab_history WHERE user_id = ?
	`, userID).Scan(&n, &sum); err != nil {
		return err
	}
	q.TabHistoryCount = n
	q.TabHistoryBytesSum = sum
	if n > 0 {
		q.AvgEventBytes = sum / n
	}
	const limit = 40
	rows, err := r.db.Query(`
		SELECT event_type, occurred_at, size_bytes, url
		FROM tab_history WHERE user_id = ? ORDER BY occurred_at DESC LIMIT ?
	`, userID, limit)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var et string
		var at time.Time
		var sz int64
		var url string
		if err := rows.Scan(&et, &at, &sz, &url); err != nil {
			return err
		}
		q.RecentEvents = append(q.RecentEvents, models.QuotaHistoryEvent{
			OccurredAt: at.UTC().Format(time.RFC3339Nano),
			EventType:  et,
			SizeBytes:  sz,
			URL:        url,
		})
	}
	return rows.Err()
}

// Helper functions

func (r *Router) getDevicesForUser(userID string) ([]models.Device, error) {
	// Revoked devices are filtered out entirely — the options UI treats
	// "listed" as "active", and callers that need revoked devices can query
	// the history table directly.
	query := `
		SELECT id, user_id, browser, device_name, created_at, last_seen_at, revoked_at
		FROM devices
		WHERE user_id = ? AND revoked_at IS NULL
		ORDER BY last_seen_at DESC
	`

	rows, err := r.db.Query(query, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var devices []models.Device
	for rows.Next() {
		var device models.Device
		var revokedAt sql.NullTime
		if err := rows.Scan(&device.ID, &device.UserID, &device.Browser, &device.DeviceName,
			&device.CreatedAt, &device.LastSeenAt, &revokedAt); err != nil {
			return nil, err
		}
		if revokedAt.Valid {
			t := revokedAt.Time
			device.RevokedAt = &t
		}
		devices = append(devices, device)
	}

	return devices, nil
}

// historyCursor is a keyset position in (occurred_at DESC, id DESC) order.
// The id tie-break is what fixes same-timestamp rows being skipped between
// pages: the old cursor was a bare timestamp with occurred_at < cursor, so
// every other row sharing the page-boundary timestamp vanished.
type historyCursor struct {
	occurredAt time.Time
	id         string // empty for a legacy bare-timestamp cursor
	legacy     bool
}

// encodeHistoryCursor renders the opaque cursor clients pass back verbatim
// (v1.2.0 stores next_cursor and returns it unchanged, so the format is
// free to change; the v2. prefix versions it).
func encodeHistoryCursor(t time.Time, id string) string {
	raw := t.UTC().Format(time.RFC3339Nano) + "|" + id
	return "v2." + base64.RawURLEncoding.EncodeToString([]byte(raw))
}

// parseHistoryCursor accepts the v2 keyset cursor and, for a cursor minted
// by an older server and still held by a client across the upgrade, the
// legacy bare RFC3339 timestamp (old semantics: strictly before it).
func parseHistoryCursor(cursor string) (*historyCursor, error) {
	if cursor == "" {
		return nil, nil
	}
	if strings.HasPrefix(cursor, "v2.") {
		raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(cursor, "v2."))
		if err != nil {
			return nil, err
		}
		parts := strings.SplitN(string(raw), "|", 2)
		if len(parts) != 2 || parts[1] == "" {
			return nil, fmt.Errorf("malformed cursor")
		}
		t, err := time.Parse(time.RFC3339Nano, parts[0])
		if err != nil {
			return nil, err
		}
		return &historyCursor{occurredAt: t, id: parts[1]}, nil
	}
	if t, ok := parseFilterTimeStrict(cursor); ok {
		return &historyCursor{occurredAt: t, legacy: true}, nil
	}
	return nil, fmt.Errorf("malformed cursor")
}

func (r *Router) getHistoryForUser(userID, deviceID string, fromTime, toTime *time.Time, limit int, cursor *historyCursor) ([]models.TabHistory, string, error) {
	query := `
		SELECT id, user_id, device_id, event_type, url, title, favicon_url, window_id,
			   tab_correlation_id, occurred_at, size_bytes, COALESCE(update_triggers, '')
		FROM tab_history
		WHERE user_id = ?
	`
	args := []interface{}{userID}

	if deviceID != "" {
		query += " AND device_id = ?"
		args = append(args, deviceID)
	}
	if fromTime != nil {
		query += " AND occurred_at >= ?"
		args = append(args, *fromTime)
	}
	if toTime != nil {
		query += " AND occurred_at <= ?"
		args = append(args, *toTime)
	}
	if cursor != nil {
		if cursor.legacy {
			query += " AND occurred_at < ?"
			args = append(args, cursor.occurredAt)
		} else {
			// Keyset: strictly after the cursor row in
			// (occurred_at DESC, id DESC) order.
			query += " AND (occurred_at < ? OR (occurred_at = ? AND id < ?))"
			args = append(args, cursor.occurredAt, cursor.occurredAt, cursor.id)
		}
	}

	query += " ORDER BY occurred_at DESC, id DESC LIMIT ?"
	args = append(args, limit+1) // one extra to detect a next page

	rows, err := r.db.Query(query, args...)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()

	var history []models.TabHistory
	for rows.Next() {
		var item models.TabHistory
		if err := rows.Scan(&item.ID, &item.UserID, &item.DeviceID, &item.EventType,
			&item.URL, &item.Title, &item.FaviconURL, &item.WindowID,
			&item.TabCorrelationID, &item.OccurredAt, &item.SizeBytes, &item.UpdateTriggers); err != nil {
			return nil, "", err
		}
		history = append(history, item)
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}

	var nextCursor string
	if len(history) > limit {
		history = history[:limit]
		last := history[len(history)-1]
		nextCursor = encodeHistoryCursor(last.OccurredAt, last.ID)
	}

	return history, nextCursor, nil
}

func (r *Router) getQuotaForUser(userID string) (*models.QuotaStatus, error) {
	query := `SELECT quota_used_bytes, quota_limit_mb FROM users WHERE id = ?`
	var usedBytes, limitMB int64
	err := r.db.QueryRow(query, userID).Scan(&usedBytes, &limitMB)
	if err != nil {
		return nil, err
	}

	limitBytes := limitMB * 1024 * 1024
	usageMB := usedBytes / (1024 * 1024)

	status := "ok"
	if usedBytes > limitBytes {
		status = "prune"
	} else if float64(usedBytes) > float64(limitBytes)*0.9 {
		status = "warn"
	}

	return &models.QuotaStatus{
		Status:     status,
		UsageMB:    usageMB,
		LimitMB:    limitMB,
		UsageBytes: usedBytes,
	}, nil
}
