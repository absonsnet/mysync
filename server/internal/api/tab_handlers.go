package api

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"mysync-server/internal/models"
)

// uploadSnapshot handles POST /tabs/snapshot
//
// Snapshots overwrite the device's entire tab set, so they carry the
// destructive-write floors: an empty tab list is rejected unless the client
// confirms an intentional clear with allow_empty:true (the v1.2.0 client
// only uploads non-empty snapshots, so this cannot break it), the tab count
// is capped, and non-http(s) tabs are skipped rather than stored.
//
// Optimistic concurrency via `base_version`: when the field is present —
// including an explicit 0, meaning "I last saw an empty server" — it must
// match the user's current version or the upload is a 409. Omitting the
// field stays accepted for v1.2.0 compatibility (its popup/options
// direct-sync paths never send it, and background sync omits it at
// last-seen 0); a snapshot only replaces the uploading device's own tabs,
// so the legacy omission cannot clobber another device.
func (r *Router) uploadSnapshot(w http.ResponseWriter, req *http.Request) {
	userID := getUserID(req.Context())
	deviceID := getDeviceID(req.Context())

	var request models.SnapshotRequest
	if err := json.NewDecoder(req.Body).Decode(&request); err != nil {
		writeError(w, "Invalid JSON payload", http.StatusBadRequest)
		return
	}
	if len(request.Tabs) > maxTabsPerSnapshot {
		writeTooLarge(w, "Too many tabs in snapshot")
		return
	}
	// Filter before touching stored state: if every tab is unstoreable the
	// result would be an empty set, which needs the same explicit
	// allow_empty confirmation as a literally empty list.
	tabs := make([]models.TabInfo, 0, len(request.Tabs))
	skippedTabs := 0
	for _, tab := range request.Tabs {
		if !isSyncableURL(tab.URL) {
			skippedTabs++
			continue
		}
		tab.URL = strings.TrimSpace(tab.URL)
		tab.Title = truncateRunes(tab.Title, maxTitleRunes)
		tab.FaviconURL = sanitizeFaviconURL(tab.FaviconURL)
		if tab.LastActiveAt.IsZero() ||
			tab.LastActiveAt.After(time.Now().Add(maxEventClockSkew)) {
			// Clamp like events: a far-future snapshot timestamp would
			// make every later event/close for the tab look stale.
			tab.LastActiveAt = time.Now()
		}
		tab.LastActiveAt = tab.LastActiveAt.UTC()
		tabs = append(tabs, tab)
	}
	if len(tabs) == 0 && !request.AllowEmpty {
		writeError(w, "Empty snapshot rejected; send allow_empty:true to clear this device's tabs", http.StatusBadRequest)
		return
	}

	// Start transaction
	tx, err := r.db.Begin()
	if err != nil {
		log.Printf("Failed to start transaction: %v", err)
		writeError(w, "Database error", http.StatusInternalServerError)
		return
	}
	defer tx.Rollback()

	// Optimistic-concurrency gate: enforce whenever base_version is
	// present, including explicit 0. Only an omitted field (legacy v1.2.0
	// paths, see above) skips the check.
	if request.BaseVersion != nil {
		currentVersion, err := r.getCurrentVersion(tx, userID)
		if err != nil {
			log.Printf("Failed to read current version: %v", err)
			writeError(w, "Database error", http.StatusInternalServerError)
			return
		}
		if currentVersion != *request.BaseVersion {
			writeJSONStatus(w, http.StatusConflict, models.SnapshotConflictResponse{
				Error:         "version_conflict",
				ServerVersion: currentVersion,
				BaseVersion:   *request.BaseVersion,
				Hint:          "pull /tabs/current then retry the snapshot",
			})
			return
		}
	}

	// Get current server version for this user
	serverVersion, err := r.getNextVersion(tx, userID)
	if err != nil {
		log.Printf("Failed to get server version: %v", err)
		writeError(w, "Database error", http.StatusInternalServerError)
		return
	}

	// Clear existing current tabs for this device
	if err := r.clearCurrentTabs(tx, userID, deviceID); err != nil {
		log.Printf("Failed to clear current tabs: %v", err)
		writeError(w, "Database error", http.StatusInternalServerError)
		return
	}

	// Count hash uses so duplicate URL+window (legacy) or same-hash rows get
	// distinct tab_id_hash values in one snapshot.
	snapshotHashCount := make(map[string]int)

	// Insert new current tabs (already filtered to storeable URLs above).
	for i := range tabs {
		tab := tabs[i] // local copy per iteration

		baseHash := r.tabIDHashForSnapshot(&tab)
		suffix := snapshotHashCount[baseHash]
		snapshotHashCount[baseHash] = suffix + 1
		tabIDHash := baseHash
		if suffix > 0 {
			tabIDHash = fmt.Sprintf("%s#%d", baseHash, suffix)
		}
		tabCurrent := &models.TabCurrent{
			ID:           uuid.New().String(),
			UserID:       userID,
			DeviceID:     deviceID,
			TabIDHash:    tabIDHash,
			URL:          tab.URL,
			Title:        tab.Title,
			FaviconURL:   tab.FaviconURL,
			WindowID:     tab.WindowID,
			Pinned:       tab.Pinned,
			Discarded:    tab.Discarded,
			LastActiveAt: tab.LastActiveAt,
			UpdatedAt:    time.Now(),
			Version:      serverVersion,
		}

		if err := r.insertCurrentTab(tx, tabCurrent); err != nil {
			log.Printf("Failed to insert current tab: %v", err)
			writeError(w, "Database error", http.StatusInternalServerError)
			return
		}

	}

	// Quota accounting is best-effort: a prune/accounting failure must
	// never fail the upload itself. The snapshot is the user's data; quota
	// drift self-heals because prune recomputes from SUM(size_bytes).
	quotaStatus := &models.QuotaStatus{Status: "ok"}
	if qs, err := r.getQuotaStatus(tx, userID); err != nil {
		log.Printf("snapshot: quota status unavailable, continuing: %v", err)
	} else {
		quotaStatus = qs
		if quotaStatus.Status == "prune" {
			if err := r.pruneHistoryToQuota(tx, userID); err != nil {
				log.Printf("snapshot: prune failed, continuing: %v", err)
			} else if qs, err := r.getQuotaStatus(tx, userID); err == nil {
				quotaStatus = qs
			}
		}
	}

	if err := r.updateDeviceVersion(tx, userID, deviceID, serverVersion); err != nil {
		log.Printf("Failed to update device version: %v", err)
		writeError(w, "Database error", http.StatusInternalServerError)
		return
	}

	// Commit transaction
	if err := tx.Commit(); err != nil {
		log.Printf("Failed to commit transaction: %v", err)
		writeError(w, "Database error", http.StatusInternalServerError)
		return
	}

	r.notifyUser(userID, fmt.Sprintf("{\"type\":\"tab_change\",\"device_id\":\"%s\",\"version\":%d}", deviceID, serverVersion))

	response := &models.SnapshotResponse{
		Acknowledged:  true,
		ServerVersion: serverVersion,
		QuotaStatus:   *quotaStatus,
		SkippedTabs:   skippedTabs,
	}

	writeJSON(w, response)
}

// maxEventClockSkew bounds how far in the future a client event timestamp
// may be before it is clamped to server time. A device clock set ahead
// would otherwise win every last-writer-wins comparison for hours and make
// every later (correctly timestamped) event look stale.
const maxEventClockSkew = 5 * time.Minute

// normalizeEventTime fills a missing occurred_at and clamps implausible
// future timestamps. Past timestamps are left alone: offline queues and
// history backfill legitimately carry old times, and ordering between a
// device's own events is judged against that device's own last event time
// (tabs_current.last_active_at), not the server receipt time — so a client
// clock running behind the server no longer freezes its tabs.
func normalizeEventTime(event *models.TabEvent, now time.Time) {
	if event.OccurredAt.IsZero() {
		event.OccurredAt = now
	}
	if event.OccurredAt.After(now.Add(maxEventClockSkew)) {
		event.OccurredAt = now
	}
	// Store in UTC so occurred_at text ordering and the (occurred_at, id)
	// history keyset compare instants, not local offsets.
	event.OccurredAt = event.OccurredAt.UTC()
}

// uploadEvents handles POST /tabs/events
func (r *Router) uploadEvents(w http.ResponseWriter, req *http.Request) {
	userID := getUserID(req.Context())
	deviceID := getDeviceID(req.Context())

	var request models.EventsRequest
	if err := json.NewDecoder(req.Body).Decode(&request); err != nil {
		writeError(w, "Invalid JSON payload", http.StatusBadRequest)
		return
	}

	if len(request.Events) > maxEventsPerRequest {
		writeTooLarge(w, "Too many events in request")
		return
	}
	// No per-event logging: URLs and user/device ids are browsing history
	// and do not belong in server logs. Counts only, below.

	// Start transaction
	tx, err := r.db.Begin()
	if err != nil {
		log.Printf("Failed to start transaction: %v", err)
		writeError(w, "Database error", http.StatusInternalServerError)
		return
	}
	defer tx.Rollback()

	appliedCount := 0
	conflictsCreated := 0
	serverVersion := int64(0)
	deviceVersion := int64(0)
	totalSizeBytes := int64(0)
	// Per-event failures are reported, not swallowed: the client drops its
	// queue on acknowledgement, so claiming success for an event we failed
	// to store is silent data loss.
	failed := []models.FailedEvent{}
	fail := func(index int, event *models.TabEvent, msg string, retryable bool) {
		failed = append(failed, models.FailedEvent{
			Index:            index,
			EventType:        event.EventType,
			TabCorrelationID: event.TabCorrelationID,
			Error:            msg,
			Retryable:        retryable,
		})
	}
	now := time.Now()
	// Lazily counted tabs_current rows for this device, for the per-device
	// bound on event-created rows (snapshots are bounded by their own cap).
	currentTabCount := -1

	for idx := range request.Events {
		event := request.Events[idx]
		event.URL = strings.TrimSpace(event.URL)
		event.Title = truncateRunes(event.Title, maxTitleRunes)
		event.FaviconURL = sanitizeFaviconURL(event.FaviconURL)
		event.UpdateTriggers = truncateRunes(event.UpdateTriggers, maxTriggersRunes)
		if len(event.TabCorrelationID) > maxCorrelationIDLen {
			fail(idx, &event, "tab_correlation_id too long", false)
			continue
		}
		// Only http(s) URLs are stored. A non-http(s) create/update/history
		// event is a non-retryable per-event failure (reported in
		// failed_events, batch still applies) rather than a silent skip or
		// a whole-batch rejection: the client drops it from its queue and
		// everything else syncs. A close for such a tab still deletes the
		// current row; it just records no history entry.
		suppressHistory := false
		switch event.EventType {
		case "create", "update", "focus", "history":
			if !isSyncableURL(event.URL) {
				fail(idx, &event, "unsupported or over-long url", false)
				continue
			}
		case "close":
			if event.URL != "" && !isSyncableURL(event.URL) {
				suppressHistory = true
			}
		}
		normalizeEventTime(&event, now)
		eventTime := event.OccurredAt

		// Process event based on type
		switch event.EventType {
		case "history":
			// Browser history API backfill: tab_history row only (no tabs_current).
			if strings.TrimSpace(event.URL) == "" {
				fail(idx, &event, "history event missing url", false)
				continue
			}
			if event.TabCorrelationID == "" {
				event.TabCorrelationID = "hist:" + r.generateTabIDHash(event.URL, event.WindowID)
			}
		case "create", "update", "focus":
			// focus: same tabs_current merge rules as create/update, but no tab_history row
			// (user-visible timeline stays create/update/close/history/conflict only).
			skipTabHistory := event.EventType == "focus"
			tabIDHash := event.TabCorrelationID
			if tabIDHash == "" {
				tabIDHash = r.generateTabIDHash(event.URL, event.WindowID)
			}

			existing, err := r.getCurrentTabByHash(tx, userID, deviceID, tabIDHash)
			if err != nil {
				log.Printf("Failed to load current tab: %v", err)
				fail(idx, &event, "database error loading current tab", true)
				continue
			}
			// Last-writer-wins by the device's own event clock: compare
			// against last_active_at (the occurred_at of the last event or
			// snapshot that wrote this row), NOT updated_at (server receipt
			// time). Comparing client time to server time meant a device
			// whose clock ran behind the server had every event judged
			// stale and its tabs froze. If the stored state is strictly
			// newer than this event, record a conflict history entry so the
			// user can see what lost, but do NOT overwrite the fresher state.
			if existing != nil && !existing.LastActiveAt.IsZero() &&
				existing.LastActiveAt.After(eventTime) {
				// Same page (URL) as current row: treat as out-of-order/title-paint
				// noise — do not record a conflict. Title-only changes while the URL
				// is unchanged should not spam history (client also coalesces the queue).
				if strings.TrimSpace(existing.URL) == strings.TrimSpace(event.URL) {
					continue
				}
				conflictsCreated++
				conflictBytes := r.estimateEventSize(&event)
				if err := r.insertStaleEventHistory(tx, userID, deviceID, &event); err != nil {
					log.Printf("Failed to insert conflict history: %v", err)
					fail(idx, &event, "database error recording conflict", true)
				} else {
					totalSizeBytes += conflictBytes
				}
				continue
			}

			if existing == nil {
				if currentTabCount < 0 {
					var n int
					if err := tx.QueryRow(`SELECT COUNT(*) FROM tabs_current WHERE user_id = ? AND device_id = ?`,
						userID, deviceID).Scan(&n); err != nil {
						fail(idx, &event, "database error counting current tabs", true)
						continue
					}
					currentTabCount = n
				}
				if currentTabCount >= maxCurrentTabsPerDev {
					fail(idx, &event, "too many current tabs for device", false)
					continue
				}
			}
			version, err := r.processTabCreateUpdate(tx, userID, deviceID, tabIDHash, &event)
			if err != nil {
				log.Printf("Failed to process tab event: %v", err)
				fail(idx, &event, "database error applying event", true)
				continue
			}
			if version > serverVersion {
				serverVersion = version
			}
			if version > deviceVersion {
				deviceVersion = version
			}
			if existing == nil && currentTabCount >= 0 {
				currentTabCount++
			}
			if skipTabHistory {
				continue
			}
		case "close":
			tabIDHash := event.TabCorrelationID
			if tabIDHash == "" {
				tabIDHash = r.generateTabIDHash(event.URL, event.WindowID)
			}
			existing, err := r.getCurrentTabByHash(tx, userID, deviceID, tabIDHash)
			if err != nil {
				log.Printf("Failed to load current tab for close: %v", err)
				fail(idx, &event, "database error loading current tab", true)
				continue
			}
			if existing == nil {
				continue // already gone; nothing to propagate
			}
			// A delayed close must not delete a tab that was reopened or
			// navigated after the close was queued.
			if !existing.LastActiveAt.IsZero() && existing.LastActiveAt.After(eventTime) {
				conflictsCreated++
				continue
			}
			version, err := r.getNextVersion(tx, userID)
			if err != nil {
				log.Printf("Failed to get next version: %v", err)
				fail(idx, &event, "database error applying close", true)
				continue
			}
			if err := r.processTabClose(tx, userID, deviceID, &event); err != nil {
				log.Printf("Failed to process tab close: %v", err)
				fail(idx, &event, "database error applying close", true)
				continue
			}
			if version > serverVersion {
				serverVersion = version
			}
			if version > deviceVersion {
				deviceVersion = version
			}
		default:
			log.Printf("unknown event_type %q, skipping event", event.EventType)
			fail(idx, &event, "unknown event_type", false)
			continue
		}

		if event.EventType == "close" && currentTabCount > 0 {
			currentTabCount--
		}
		if suppressHistory {
			appliedCount++
			continue
		}

		// Add to history (drop near-identical "update" rows: same tab+url+type within window)
		record, err := r.shouldRecordTabHistory(tx, userID, deviceID, &event)
		if err != nil {
			log.Printf("shouldRecordTabHistory: %v", err)
			fail(idx, &event, "database error checking history dedupe", true)
			continue
		}
		if !record {
			continue
		}

		sizeBytes := r.estimateEventSize(&event)

		title := strings.TrimSpace(event.Title)
		if title == "" {
			title = strings.TrimSpace(event.URL)
		}
		if title == "" {
			title = "(no title)"
		}

		historyEntry := &models.TabHistory{
			ID:               uuid.New().String(),
			UserID:           userID,
			DeviceID:         deviceID,
			EventType:        event.EventType,
			URL:              event.URL,
			Title:            title,
			FaviconURL:       event.FaviconURL,
			WindowID:         event.WindowID,
			TabCorrelationID: event.TabCorrelationID,
			OccurredAt:       event.OccurredAt,
			SizeBytes:        sizeBytes,
			UpdateTriggers:   event.UpdateTriggers,
		}

		if err := r.insertTabHistory(tx, historyEntry); err != nil {
			log.Printf("Failed to insert tab history: %v", err)
			fail(idx, &event, "database error recording history", true)
			continue
		}
		totalSizeBytes += sizeBytes

		appliedCount++
	}

	log.Printf("POST /tabs/events events_in=%d applied=%d conflicts=%d failed=%d",
		len(request.Events), appliedCount, conflictsCreated, len(failed))

	// Quota accounting is best-effort and must never 500 the upload: the
	// events are the user's data, and accounting drift self-heals because
	// prune recomputes quota_used_bytes from SUM(size_bytes).
	if err := r.updateQuotaUsage(tx, userID, totalSizeBytes); err != nil {
		log.Printf("events: quota usage update failed, continuing: %v", err)
	}
	if quotaStatus, err := r.getQuotaStatus(tx, userID); err != nil {
		log.Printf("events: quota status unavailable, continuing: %v", err)
	} else if quotaStatus.Status == "prune" {
		if err := r.pruneHistoryToQuota(tx, userID); err != nil {
			log.Printf("events: prune failed, continuing: %v", err)
		}
	}

	if deviceVersion > 0 {
		if err := r.updateDeviceVersion(tx, userID, deviceID, deviceVersion); err != nil {
			log.Printf("Failed to update device version: %v", err)
			writeError(w, "Database error", http.StatusInternalServerError)
			return
		}
	}

	// Commit transaction
	if err := tx.Commit(); err != nil {
		log.Printf("Failed to commit transaction: %v", err)
		writeError(w, "Database error", http.StatusInternalServerError)
		return
	}

	if appliedCount > 0 || conflictsCreated > 0 || serverVersion > 0 {
		r.notifyUser(userID, fmt.Sprintf("{\"type\":\"tab_change\",\"device_id\":\"%s\",\"version\":%d}", deviceID, serverVersion))
	}

	response := &models.EventsResponse{
		Acknowledged:     len(failed) == 0,
		AppliedCount:     appliedCount,
		ConflictsCreated: conflictsCreated,
		ServerVersion:    serverVersion,
		FailedCount:      len(failed),
		FailedEvents:     failed,
	}

	writeJSON(w, response)
}

// getCurrentTabs handles GET /tabs/current
func (r *Router) getCurrentTabs(w http.ResponseWriter, req *http.Request) {
	userID := getUserID(req.Context())

	// Parse since parameter. Invalid values are a client bug; answer 400
	// instead of silently treating them as a full pull. v1.2.0 sends
	// since only as a positive integer, or omits it.
	sinceVersion := int64(0)
	if since := req.URL.Query().Get("since"); since != "" {
		v, err := strconv.ParseInt(since, 10, 64)
		if err != nil || v < 0 {
			writeError(w, "Invalid since parameter", http.StatusBadRequest)
			return
		}
		sinceVersion = v
	}

	devices, err := r.getCurrentTabsForUser(userID, sinceVersion)
	if err != nil {
		log.Printf("Failed to get current tabs: %v", err)
		writeError(w, "Database error", http.StatusInternalServerError)
		return
	}

	// Additive server_version: the exact current user version, so a client
	// retrying a snapshot after a 409 need not guess from device versions.
	var serverVersion int64
	if err := r.db.QueryRow(`SELECT COALESCE((SELECT version FROM user_versions WHERE user_id = ?), 0)`,
		userID).Scan(&serverVersion); err != nil {
		log.Printf("Failed to read server version: %v", err)
		writeError(w, "Database error", http.StatusInternalServerError)
		return
	}

	response := &models.TabsCurrentResponse{
		Devices:       devices,
		ServerVersion: serverVersion,
	}

	writeJSON(w, response)
}

// Helper functions

func (r *Router) generateTabIDHash(url string, windowID int) string {
	data := fmt.Sprintf("%s:%d", url, windowID)
	hash := sha256.Sum256([]byte(data))
	return hex.EncodeToString(hash[:8]) // Use first 8 bytes for shorter hash
}

// tabIDHashForSnapshot builds a stable per-tab id for current-tabs storage.
// Hash uses only the browser tab id (URL changes on navigation must not change
// the id) so events/history and tabs_current refer to the same row across navigations.
// When tab_id is missing, the legacy url+window hash is used; uploadSnapshot appends
// #1, #2, … for collisions in the same request.
func (r *Router) tabIDHashForSnapshot(tab *models.TabInfo) string {
	if tab != nil && tab.TabID != 0 {
		data := fmt.Sprintf("id:%d", tab.TabID)
		hash := sha256.Sum256([]byte(data))
		return hex.EncodeToString(hash[:8])
	}
	return r.generateTabIDHash(tab.URL, tab.WindowID)
}

func (r *Router) getNextVersion(tx *sql.Tx, userID string) (int64, error) {
	if _, err := tx.Exec(`INSERT OR IGNORE INTO user_versions (user_id, version) VALUES (?, 0)`, userID); err != nil {
		return 0, err
	}
	if _, err := tx.Exec(`UPDATE user_versions SET version = version + 1, updated_at = CURRENT_TIMESTAMP WHERE user_id = ?`, userID); err != nil {
		return 0, err
	}

	var version int64
	err := tx.QueryRow(`SELECT version FROM user_versions WHERE user_id = ?`, userID).Scan(&version)
	return version, err
}

// getCurrentVersion returns the current user_versions value without
// bumping it. It lazily seeds the row so new users compare against 0.
func (r *Router) getCurrentVersion(tx *sql.Tx, userID string) (int64, error) {
	if _, err := tx.Exec(`INSERT OR IGNORE INTO user_versions (user_id, version) VALUES (?, 0)`, userID); err != nil {
		return 0, err
	}
	var version int64
	err := tx.QueryRow(`SELECT version FROM user_versions WHERE user_id = ?`, userID).Scan(&version)
	return version, err
}

func (r *Router) updateDeviceVersion(tx *sql.Tx, userID, deviceID string, version int64) error {
	_, err := tx.Exec(`
		INSERT INTO device_versions (device_id, user_id, version, updated_at)
		VALUES (?, ?, ?, CURRENT_TIMESTAMP)
		ON CONFLICT(device_id) DO UPDATE SET version = excluded.version, updated_at = CURRENT_TIMESTAMP
	`, deviceID, userID, version)
	return err
}

func (r *Router) clearCurrentTabs(tx *sql.Tx, userID, deviceID string) error {
	query := `DELETE FROM tabs_current WHERE user_id = ? AND device_id = ?`
	_, err := tx.Exec(query, userID, deviceID)
	return err
}

func (r *Router) insertCurrentTab(tx *sql.Tx, tab *models.TabCurrent) error {
	query := `INSERT INTO tabs_current 
		(id, user_id, device_id, tab_id_hash, url, title, favicon_url, window_id, pinned, discarded, last_active_at, updated_at, version)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`
	_, err := tx.Exec(query, tab.ID, tab.UserID, tab.DeviceID, tab.TabIDHash, tab.URL, tab.Title, tab.FaviconURL,
		tab.WindowID, tab.Pinned, tab.Discarded, tab.LastActiveAt, tab.UpdatedAt, tab.Version)
	return err
}

func (r *Router) insertTabHistory(tx *sql.Tx, history *models.TabHistory) error {
	query := `INSERT INTO tab_history 
		(id, user_id, device_id, event_type, url, title, favicon_url, window_id, tab_correlation_id, occurred_at, size_bytes, update_triggers)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`
	_, err := tx.Exec(query, history.ID, history.UserID, history.DeviceID, history.EventType, history.URL,
		history.Title, history.FaviconURL, history.WindowID, history.TabCorrelationID, history.OccurredAt, history.SizeBytes, history.UpdateTriggers)
	return err
}

func (r *Router) processTabCreateUpdate(tx *sql.Tx, userID, deviceID, tabIDHash string, event *models.TabEvent) (int64, error) {
	// For MVP, we'll update the current tabs table with the latest info
	query := `INSERT OR REPLACE INTO tabs_current 
		(id, user_id, device_id, tab_id_hash, url, title, favicon_url, window_id, pinned, discarded, last_active_at, updated_at, version)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

	version, err := r.getNextVersion(tx, userID)
	if err != nil {
		return 0, err
	}

	_, err = tx.Exec(query, uuid.New().String(), userID, deviceID, tabIDHash, event.URL, event.Title,
		event.FaviconURL, event.WindowID, false, false, event.OccurredAt, time.Now(), version)
	return version, err
}

func (r *Router) getCurrentTabByHash(tx *sql.Tx, userID, deviceID, tabIDHash string) (*models.TabCurrent, error) {
	query := `
		SELECT id, user_id, device_id, tab_id_hash, url, title, favicon_url, window_id, pinned, discarded,
		       last_active_at, updated_at, version
		FROM tabs_current
		WHERE user_id = ? AND device_id = ? AND tab_id_hash = ?
		LIMIT 1
	`
	var tab models.TabCurrent
	err := tx.QueryRow(query, userID, deviceID, tabIDHash).Scan(
		&tab.ID, &tab.UserID, &tab.DeviceID, &tab.TabIDHash, &tab.URL, &tab.Title, &tab.FaviconURL,
		&tab.WindowID, &tab.Pinned, &tab.Discarded, &tab.LastActiveAt, &tab.UpdatedAt, &tab.Version,
	)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	return &tab, nil
}

// insertStaleEventHistory records the *rejected* event as a conflict so the
// options UI can surface it to the user.  This is the inverse of the old
// behaviour (which logged the existing/winning state); storing the loser
// makes "recent conflicts" more actionable because the user can see what
// didn't apply and retry if needed.
func (r *Router) insertStaleEventHistory(tx *sql.Tx, userID, deviceID string, event *models.TabEvent) error {
	historyEntry := &models.TabHistory{
		ID:               uuid.New().String(),
		UserID:           userID,
		DeviceID:         deviceID,
		EventType:        "conflict",
		URL:              event.URL,
		Title:            event.Title,
		FaviconURL:       event.FaviconURL,
		WindowID:         event.WindowID,
		TabCorrelationID: event.TabCorrelationID,
		OccurredAt:       event.OccurredAt,
		SizeBytes:        r.estimateEventSize(event),
		UpdateTriggers:   event.UpdateTriggers,
	}
	return r.insertTabHistory(tx, historyEntry)
}

func (r *Router) processTabClose(tx *sql.Tx, userID, deviceID string, event *models.TabEvent) error {
	tabIDHash := event.TabCorrelationID
	if tabIDHash == "" {
		tabIDHash = r.generateTabIDHash(event.URL, event.WindowID)
	}

	query := `DELETE FROM tabs_current WHERE user_id = ? AND device_id = ? AND tab_id_hash = ?`
	_, err := tx.Exec(query, userID, deviceID, tabIDHash)
	return err
}

func (r *Router) estimateEventSize(event *models.TabEvent) int64 {
	size := int64(len(event.URL) + len(event.Title) + len(event.FaviconURL) + len(event.UpdateTriggers) + 50) // 50 bytes overhead
	return size
}

// tabHistoryDedupeWindow: same tab + same URL + same event type from multiple
// tabs.onUpdated calls (e.g. status:loading, status:complete, title) should collapse
// to one history row. 2s was too short for slow pages and the >= boundary let pairs
// exactly 2.0s apart through as duplicates.
const tabHistoryDedupeWindow = 6 * time.Second

// shouldRecordHistoryBackfill avoids duplicate rows when the client retries
// overlapping browser-history windows, and also prevents backfill rows from
// duplicating tab-event rows (create/update) for the same URL.
func (r *Router) shouldRecordHistoryBackfill(tx *sql.Tx, userID, deviceID string, event *models.TabEvent) (bool, error) {
	u := strings.TrimSpace(event.URL)
	if u == "" {
		return false, nil
	}
	// Account-wide dedup: if the same URL was already recorded for this
	// account within 30s (by any device), skip the duplicate.  This handles
	// the common case where Chrome Sync already unified browser history
	// across two PCs and both extensions upload the same visits.
	// Suppress only a near-duplicate in time, in either direction. The old
	// check compared against the LATEST row for the URL with no lower
	// bound, so once a URL had any recent row every older visit had a
	// negative diff, counted as "within 30s", and could never backfill.
	var found int
	err := tx.QueryRow(`
		SELECT COUNT(*) FROM tab_history
		WHERE user_id = ? AND url = ? AND event_type IN ('history', 'create', 'update')
		  AND occurred_at > ? AND occurred_at < ?
	`, userID, u,
		event.OccurredAt.Add(-30*time.Second),
		event.OccurredAt.Add(30*time.Second)).Scan(&found)
	if err != nil {
		return false, err
	}
	return found == 0, nil
}

// shouldRecordTabHistory returns false when the same tab (correlation id) just got
// the same URL+event_type within tabHistoryDedupeWindow.
func (r *Router) shouldRecordTabHistory(tx *sql.Tx, userID, deviceID string, event *models.TabEvent) (bool, error) {
	switch event.EventType {
	case "history":
		return r.shouldRecordHistoryBackfill(tx, userID, deviceID, event)
	case "create", "update":
	default:
		return true, nil
	}
	cid := strings.TrimSpace(event.TabCorrelationID)
	if cid == "" {
		return true, nil
	}
	// Same both-directions window as the backfill dedupe: an event older
	// than the latest row by more than the window is a distinct visit,
	// not a duplicate of it.
	var found int
	err := tx.QueryRow(`
		SELECT COUNT(*) FROM tab_history
		WHERE user_id = ? AND device_id = ? AND tab_correlation_id = ?
		  AND url = ? AND event_type = ?
		  AND occurred_at > ? AND occurred_at < ?
	`, userID, deviceID, cid, event.URL, event.EventType,
		event.OccurredAt.Add(-tabHistoryDedupeWindow),
		event.OccurredAt.Add(tabHistoryDedupeWindow)).Scan(&found)
	if err != nil {
		return false, err
	}
	return found == 0, nil
}

func (r *Router) updateQuotaUsage(tx *sql.Tx, userID string, additionalBytes int64) error {
	query := `UPDATE users SET quota_used_bytes = quota_used_bytes + ? WHERE id = ?`
	_, err := tx.Exec(query, additionalBytes, userID)
	return err
}

func (r *Router) getQuotaStatus(tx *sql.Tx, userID string) (*models.QuotaStatus, error) {
	query := `SELECT quota_used_bytes, quota_limit_mb FROM users WHERE id = ?`
	var usedBytes, limitMB int64
	err := tx.QueryRow(query, userID).Scan(&usedBytes, &limitMB)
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

// pruneHistoryToQuota deletes the oldest tab_history rows until the user is
// back under quota, in one batch statement, and recomputes
// quota_used_bytes from SUM(size_bytes) rather than trusting the cached
// counter. The cached counter drifts (legacy over-counts, failed accounting
// updates that are deliberately non-fatal to uploads); SUM is the truth, so
// every prune also repairs drift in either direction. Bookmarks and
// tabs_current are not quota-counted: both are bounded by the request caps
// (full-tree bookmark replace, per-device tab cap), so history is the only
// unbounded-by-count store and the only one quota needs to bound.
//
// Callers treat an error here as non-fatal to the upload (log + continue).
func (r *Router) pruneHistoryToQuota(tx *sql.Tx, userID string) error {
	var limitMB int64
	if err := tx.QueryRow(`SELECT quota_limit_mb FROM users WHERE id = ?`, userID).Scan(&limitMB); err != nil {
		return err
	}
	limitBytes := limitMB * 1024 * 1024

	var usedBytes int64
	if err := tx.QueryRow(
		`SELECT COALESCE(SUM(size_bytes), 0) FROM tab_history WHERE user_id = ?`, userID,
	).Scan(&usedBytes); err != nil {
		return err
	}

	if usedBytes > limitBytes {
		excess := usedBytes - limitBytes
		// One statement: delete the oldest prefix whose cumulative size
		// covers the excess. cum - size_bytes is the cumulative size
		// before this row, so rows are deleted while the rows before them
		// have not yet covered the excess — the minimal oldest set that
		// brings usage to or under the limit. (occurred_at, id) ordering
		// matches the history keyset, so ties delete deterministically.
		if _, err := tx.Exec(`
			DELETE FROM tab_history
			WHERE user_id = ? AND id IN (
				SELECT id FROM (
					SELECT id, size_bytes,
					       SUM(size_bytes) OVER (ORDER BY occurred_at ASC, id ASC) AS cum
					FROM tab_history WHERE user_id = ?
				) WHERE cum - size_bytes < ?
			)`, userID, userID, excess); err != nil {
			return err
		}
		if err := tx.QueryRow(
			`SELECT COALESCE(SUM(size_bytes), 0) FROM tab_history WHERE user_id = ?`, userID,
		).Scan(&usedBytes); err != nil {
			return err
		}
	}

	_, err := tx.Exec(`UPDATE users SET quota_used_bytes = ? WHERE id = ?`, usedBytes, userID)
	return err
}

func (r *Router) getCurrentTabsForUser(userID string, sinceVersion int64) ([]models.TabSnapshot, error) {
	// Omit revoked devices so /tabs/current matches GET /devices (active only).
	// Stale tabs_current rows for old pairings would otherwise look like duplicate machines.
	query := `
		SELECT d.id, d.browser, d.device_name, COALESCE(dv.version, 0) as version
		FROM devices d
		LEFT JOIN device_versions dv ON d.id = dv.device_id
		WHERE d.user_id = ? AND (? = 0 OR COALESCE(dv.version, 0) > ?) AND d.revoked_at IS NULL
		ORDER BY COALESCE(dv.version, 0) DESC
	`

	rows, err := r.db.Query(query, userID, sinceVersion, sinceVersion)
	if err != nil {
		return nil, err
	}
	type devRow struct {
		id, browser, name string
		ver               int64
	}
	var pending []devRow
	for rows.Next() {
		var d devRow
		if err := rows.Scan(&d.id, &d.browser, &d.name, &d.ver); err != nil {
			_ = rows.Close()
			return nil, err
		}
		pending = append(pending, d)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}

	// getTabsForDevice issues another Query. With a single SQLite connection
	// in the pool, the outer rows must be closed first or we deadlock.
	var devices []models.TabSnapshot
	for _, d := range pending {
		tabs, err := r.getTabsForDevice(d.id)
		if err != nil {
			return nil, err
		}
		devices = append(devices, models.TabSnapshot{
			DeviceID:   d.id,
			Browser:    d.browser,
			DeviceName: d.name,
			Version:    d.ver,
			Tabs:       tabs,
		})
	}

	return devices, nil
}

func (r *Router) getTabsForDevice(deviceID string) ([]models.TabInfo, error) {
	query := `
		SELECT tab_id_hash, url, title, favicon_url, window_id, pinned, discarded, last_active_at
		FROM tabs_current
		WHERE device_id = ?
		ORDER BY window_id, last_active_at DESC
	`

	rows, err := r.db.Query(query, deviceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var tabs []models.TabInfo
	for rows.Next() {
		var tab models.TabInfo
		if err := rows.Scan(
			&tab.TabIDHash, &tab.URL, &tab.Title, &tab.FaviconURL, &tab.WindowID,
			&tab.Pinned, &tab.Discarded, &tab.LastActiveAt,
		); err != nil {
			return nil, err
		}
		tabs = append(tabs, tab)
	}

	return tabs, nil
}
