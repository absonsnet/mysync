package api

import (
	"database/sql"
	"encoding/json"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/mux"

	"mysync-server/internal/models"
)

// Send-link-to-device: one paired device queues an http(s) link for
// another device of the SAME account. The link is stored until the
// target device fetches and acks it, or it expires after
// sharedLinkTTL — whichever comes first. A realtime event nudges the
// target device when it is connected; the stored row is the source of
// truth, so an offline target still receives the link on its next
// fetch (startup / periodic sync).
const (
	sharedLinkTTL = 7 * 24 * time.Hour
	// A shared link's title is a notification label, not synced tab
	// metadata, so it is capped tighter than tab titles. Longer titles
	// are truncated, never a reason to refuse the link.
	maxSharedLinkTitleRunes = 1024
	// Bound on rows returned per fetch; a target that has been offline
	// for a week of heavy sending still drains in a few fetches because
	// acked rows are deleted.
	maxPendingSharedLinks = 100
)

// sharedLinkRateLimit caps link sending per sender device. The general
// per-device limiter already bounds request rate; this tighter cap is
// about the stored rows and notifications a sender can generate for
// another device.
func (r *Router) sharedLinkRateLimit(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		deviceID := getDeviceID(req.Context())
		if deviceID == "" {
			deviceID = r.clientIP(req)
		}
		if allowed, retryAfter := r.sharedLinkLimiter.allow(deviceID); !allowed {
			writeTooManyRequests(w, retryAfter)
			return
		}
		next.ServeHTTP(w, req)
	})
}

// createSharedLink handles POST /shared-links. The sender is the
// authenticated device; the target must be another active device of
// the same account. A target belonging to a different account is
// indistinguishable from a nonexistent one (404 either way), so device
// ids of other accounts cannot be probed.
func (r *Router) createSharedLink(w http.ResponseWriter, req *http.Request) {
	userID := getUserID(req.Context())
	senderID := getDeviceID(req.Context())

	var payload models.SharedLinkCreateRequest
	if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
		writeError(w, "Invalid JSON payload", http.StatusBadRequest)
		return
	}
	payload.TargetDeviceID = strings.TrimSpace(payload.TargetDeviceID)
	payload.URL = strings.TrimSpace(payload.URL)
	if payload.TargetDeviceID == "" {
		writeError(w, "Target device is required", http.StatusBadRequest)
		return
	}
	if payload.TargetDeviceID == senderID {
		writeError(w, "Cannot send a link to this device", http.StatusBadRequest)
		return
	}
	// http/https with a host, within the URL length cap — the same
	// allowlist as synced tabs. javascript:/data:/file: links must
	// never reach another device's tabs.create or notification click.
	if !isSyncableURL(payload.URL) {
		writeError(w, "Only http/https links can be sent", http.StatusBadRequest)
		return
	}
	title := sanitizeSharedLinkTitle(payload.Title)

	// Sender name is read from the device row, never trusted from the
	// payload, so the receiver's "Link from <device>" cannot be spoofed
	// by the sending client.
	var senderName string
	err := r.db.QueryRow(
		`SELECT device_name FROM devices WHERE id = ? AND user_id = ? AND revoked_at IS NULL`,
		senderID, userID).Scan(&senderName)
	if err == sql.ErrNoRows {
		writeError(w, "Sender device not found", http.StatusNotFound)
		return
	}
	if err != nil {
		log.Printf("createSharedLink: sender lookup: %v", err)
		writeError(w, "Database error", http.StatusInternalServerError)
		return
	}

	// Same-account, still-paired target only.
	var targetName string
	err = r.db.QueryRow(
		`SELECT device_name FROM devices WHERE id = ? AND user_id = ? AND revoked_at IS NULL`,
		payload.TargetDeviceID, userID).Scan(&targetName)
	if err == sql.ErrNoRows {
		writeError(w, "Target device not found", http.StatusNotFound)
		return
	}
	if err != nil {
		log.Printf("createSharedLink: target lookup: %v", err)
		writeError(w, "Database error", http.StatusInternalServerError)
		return
	}

	now := time.Now().UTC()
	link := models.SharedLink{
		ID:               uuid.New().String(),
		SenderDeviceID:   senderID,
		SenderDeviceName: senderName,
		TargetDeviceID:   payload.TargetDeviceID,
		URL:              payload.URL,
		Title:            title,
		CreatedAt:        now,
		ExpiresAt:        now.Add(sharedLinkTTL),
	}
	// Sweep expired rows for everyone (offline targets otherwise
	// accumulate forever) and cap pending per target.
	_, _ = r.db.Exec(`DELETE FROM shared_links WHERE expires_at <= ?`, now)
	var pending int
	if err := r.db.QueryRow(
		`SELECT COUNT(*) FROM shared_links
		 WHERE user_id = ? AND target_device_id = ? AND expires_at > ?`,
		userID, payload.TargetDeviceID, now,
	).Scan(&pending); err == nil && pending >= maxPendingSharedLinks {
		writeError(w, "That device already has too many undelivered links", http.StatusTooManyRequests)
		return
	}
	if _, err := r.db.Exec(`
		INSERT INTO shared_links
			(id, user_id, sender_device_id, sender_device_name,
			 target_device_id, url, title, created_at, expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		link.ID, userID, link.SenderDeviceID, link.SenderDeviceName,
		link.TargetDeviceID, link.URL, link.Title, link.CreatedAt, link.ExpiresAt,
	); err != nil {
		log.Printf("createSharedLink: insert: %v", err)
		writeError(w, "Database error", http.StatusInternalServerError)
		return
	}

	// Nudge only the target device's realtime streams. The payload
	// carries the whole link so a connected receiver can act without a
	// fetch; the stored row + ack remain authoritative, and the
	// receiver dedupes by link id when both paths deliver.
	if payloadJSON, err := json.Marshal(map[string]interface{}{
		"type":             "shared_link",
		"target_device_id": link.TargetDeviceID,
		"link":             link,
	}); err == nil {
		r.notifyDevice(userID, link.TargetDeviceID, string(payloadJSON))
	} else {
		log.Printf("createSharedLink: realtime payload: %v", err)
	}

	writeJSONStatus(w, http.StatusCreated, map[string]interface{}{"link": link})
}

// listPendingSharedLinks handles GET /shared-links/pending: unexpired
// links queued for the calling device, oldest first. Expired rows for
// this target are purged here (and never returned), so expiry needs no
// background job.
func (r *Router) listPendingSharedLinks(w http.ResponseWriter, req *http.Request) {
	userID := getUserID(req.Context())
	deviceID := getDeviceID(req.Context())
	now := time.Now().UTC()

	if _, err := r.db.Exec(
		`DELETE FROM shared_links WHERE user_id = ? AND target_device_id = ? AND expires_at <= ?`,
		userID, deviceID, now,
	); err != nil {
		log.Printf("listPendingSharedLinks: purge expired: %v", err)
		writeError(w, "Database error", http.StatusInternalServerError)
		return
	}

	rows, err := r.db.Query(`
		SELECT id, sender_device_id, sender_device_name, target_device_id,
		       url, title, created_at, expires_at
		FROM shared_links
		WHERE user_id = ? AND target_device_id = ? AND expires_at > ?
		ORDER BY created_at ASC, id ASC
		LIMIT ?`,
		userID, deviceID, now, maxPendingSharedLinks)
	if err != nil {
		log.Printf("listPendingSharedLinks: query: %v", err)
		writeError(w, "Database error", http.StatusInternalServerError)
		return
	}
	defer rows.Close()

	links := []models.SharedLink{}
	for rows.Next() {
		var link models.SharedLink
		if err := rows.Scan(&link.ID, &link.SenderDeviceID, &link.SenderDeviceName,
			&link.TargetDeviceID, &link.URL, &link.Title,
			&link.CreatedAt, &link.ExpiresAt); err != nil {
			log.Printf("listPendingSharedLinks: scan: %v", err)
			writeError(w, "Database error", http.StatusInternalServerError)
			return
		}
		links = append(links, link)
	}
	if err := rows.Err(); err != nil {
		log.Printf("listPendingSharedLinks: rows: %v", err)
		writeError(w, "Database error", http.StatusInternalServerError)
		return
	}

	writeJSON(w, models.SharedLinksResponse{Links: links})
}

// ackSharedLink handles POST /shared-links/{id}/ack: the target device
// has handled the link (opened it or shown its notification), so the
// row is deleted and never delivered again. Only the target device of
// the owning account can ack; anything else is a 404, which the client
// treats as "already acked" when the realtime and fetch paths race.
func (r *Router) ackSharedLink(w http.ResponseWriter, req *http.Request) {
	userID := getUserID(req.Context())
	deviceID := getDeviceID(req.Context())
	linkID := mux.Vars(req)["id"]
	if linkID == "" {
		writeError(w, "Link id is required", http.StatusBadRequest)
		return
	}

	result, err := r.db.Exec(
		`DELETE FROM shared_links WHERE id = ? AND user_id = ? AND target_device_id = ?`,
		linkID, userID, deviceID)
	if err != nil {
		log.Printf("ackSharedLink: delete: %v", err)
		writeError(w, "Database error", http.StatusInternalServerError)
		return
	}
	if rows, _ := result.RowsAffected(); rows == 0 {
		writeError(w, "Link not found", http.StatusNotFound)
		return
	}

	writeJSON(w, map[string]string{"message": "Link acknowledged", "id": linkID})
}

// sanitizeSharedLinkTitle bounds a shared link's title and flattens
// control characters (newlines included) to spaces: the title is shown
// in a notification on another device, where embedded line breaks
// could impersonate extra notification lines.
func sanitizeSharedLinkTitle(raw string) string {
	cleaned := strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, raw)
	return truncateRunes(strings.TrimSpace(cleaned), maxSharedLinkTitleRunes)
}
