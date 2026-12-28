package models

import (
	"time"
)

// User represents a user in the system
type User struct {
	ID             string    `json:"id" db:"id"`
	Email          string    `json:"email,omitempty" db:"email"`
	CreatedAt      time.Time `json:"created_at" db:"created_at"`
	QuotaLimitMB   int64     `json:"quota_limit_mb" db:"quota_limit_mb"`
	QuotaUsedBytes int64     `json:"quota_used_bytes" db:"quota_used_bytes"`
}

// Device represents a browser/device registered to a user
type Device struct {
	ID         string     `json:"id" db:"id"`
	UserID     string     `json:"user_id" db:"user_id"`
	Browser    string     `json:"browser" db:"browser"` // chrome, firefox
	DeviceName string     `json:"device_name" db:"device_name"`
	CreatedAt  time.Time  `json:"created_at" db:"created_at"`
	LastSeenAt time.Time  `json:"last_seen_at" db:"last_seen_at"`
	RevokedAt  *time.Time `json:"revoked_at,omitempty" db:"revoked_at"`
}

// TabCurrent represents the current state of tabs for a device
type TabCurrent struct {
	ID           string    `json:"id" db:"id"`
	UserID       string    `json:"user_id" db:"user_id"`
	DeviceID     string    `json:"device_id" db:"device_id"`
	TabIDHash    string    `json:"tab_id_hash" db:"tab_id_hash"` // Hash of browser's internal tab ID
	URL          string    `json:"url" db:"url"`
	Title        string    `json:"title" db:"title"`
	FaviconURL   string    `json:"favicon_url" db:"favicon_url"`
	WindowID     int       `json:"window_id" db:"window_id"`
	Pinned       bool      `json:"pinned" db:"pinned"`
	Discarded    bool      `json:"discarded" db:"discarded"`
	LastActiveAt time.Time `json:"last_active_at" db:"last_active_at"`
	UpdatedAt    time.Time `json:"updated_at" db:"updated_at"`
	Version      int64     `json:"version" db:"version"`
}

// TabHistory represents historical tab events (append-only)
type TabHistory struct {
	ID               string    `json:"id" db:"id"`
	UserID           string    `json:"user_id" db:"user_id"`
	DeviceID         string    `json:"device_id" db:"device_id"`
	EventType        string    `json:"event_type" db:"event_type"` // create, update, close, history, conflict (not focus)
	URL              string    `json:"url" db:"url"`
	Title            string    `json:"title" db:"title"`
	FaviconURL       string    `json:"favicon_url" db:"favicon_url"`
	WindowID         int       `json:"window_id" db:"window_id"`
	TabCorrelationID string    `json:"tab_correlation_id" db:"tab_correlation_id"`
	OccurredAt       time.Time `json:"occurred_at" db:"occurred_at"`
	SizeBytes        int64     `json:"size_bytes" db:"size_bytes"` // Estimated storage size
	// UpdateTriggers: browser onUpdated changeInfo keys, e.g. "status,url,title" (client-side).
	UpdateTriggers string `json:"update_triggers,omitempty" db:"update_triggers"`
}

// AuthToken represents authentication tokens for devices
type AuthToken struct {
	ID        string    `json:"id" db:"id"`
	UserID    string    `json:"user_id" db:"user_id"`
	DeviceID  string    `json:"device_id,omitempty" db:"device_id"`
	Type      string    `json:"type" db:"type"`    // device, magic, pairing
	TokenHash string    `json:"-" db:"token_hash"` // Never expose in JSON
	ExpiresAt time.Time `json:"expires_at" db:"expires_at"`
	CreatedAt time.Time `json:"created_at" db:"created_at"`
	Revoked   bool      `json:"revoked" db:"revoked"`
}

// TabSnapshot represents a full snapshot of tabs for uploading/downloading
type TabSnapshot struct {
	DeviceID   string    `json:"device_id"`
	Browser    string    `json:"browser"`
	DeviceName string    `json:"device_name,omitempty"`
	Version    int64     `json:"version"`
	Tabs       []TabInfo `json:"tabs"`
}

// TabInfo represents individual tab information for API transfers
type TabInfo struct {
	// TabIDHash is the stable id for this row in tabs_current; matches
	// tab_correlation_id on events from the same browser tab (same tab id, any URL).
	TabIDHash string `json:"tab_id_hash,omitempty"`
	// TabID is the browser's tab id (e.g. chrome.tabs / browser.tabs). Required
	// to disambiguate two tabs with the same URL in the same window; omit only
	// in legacy clients (server will fall back with in-batch de-dupe).
	TabID        int       `json:"tab_id"`
	URL          string    `json:"url"`
	Title        string    `json:"title"`
	FaviconURL   string    `json:"favicon_url,omitempty"`
	WindowID     int       `json:"window_id"`
	Pinned       bool      `json:"pinned"`
	Discarded    bool      `json:"discarded"`
	LastActiveAt time.Time `json:"last_active_at"`
}

// TabEvent represents a tab change event
type TabEvent struct {
	EventType        string `json:"event_type"` // create, update, close, focus, history
	URL              string `json:"url"`
	Title            string `json:"title"`
	FaviconURL       string `json:"favicon_url,omitempty"`
	WindowID         int    `json:"window_id"`
	TabCorrelationID string `json:"tab_correlation_id"`
	// ClientTabID is the browser’s tabs.Tab.id (optional, for server debug logs only).
	ClientTabID    int       `json:"client_tab_id,omitempty"`
	OccurredAt     time.Time `json:"occurred_at"`
	UpdateTriggers string    `json:"update_triggers,omitempty"`
}

// QuotaStatus represents current quota usage
type QuotaStatus struct {
	Status     string `json:"status"` // ok, warn, prune
	UsageMB    int64  `json:"usage_mb"`
	LimitMB    int64  `json:"limit_mb"`
	UsageBytes int64  `json:"usage_bytes"`
	// Tab history breakdown (sum of size_bytes should match usage_bytes when
	// accounting is in sync; diverge if legacy drift or pre-fix over-count).
	TabHistoryCount    int64               `json:"tab_history_count,omitempty"`
	TabHistoryBytesSum int64               `json:"tab_history_bytes_sum,omitempty"`
	AvgEventBytes      int64               `json:"avg_event_bytes,omitempty"`
	RecentEvents       []QuotaHistoryEvent `json:"recent_events,omitempty"`
}

// QuotaHistoryEvent is a small sample of stored history rows for diagnostics.
type QuotaHistoryEvent struct {
	OccurredAt string `json:"occurred_at"`
	EventType  string `json:"event_type"`
	SizeBytes  int64  `json:"size_bytes"`
	URL        string `json:"url"`
}

// DeviceListResponse represents the response for device listing
type DeviceListResponse struct {
	Devices []Device `json:"devices"`
}

// TabsCurrentResponse represents the response for current tabs.
// ServerVersion is additive: the user's current version counter, so a
// client retrying after a snapshot 409 can use the exact base_version
// instead of guessing from per-device versions. Older clients ignore it.
type TabsCurrentResponse struct {
	Devices       []TabSnapshot `json:"devices"`
	ServerVersion int64         `json:"server_version,omitempty"`
}

// HistoryResponse represents paginated history response
type HistoryResponse struct {
	Items      []TabHistory `json:"items"`
	NextCursor string       `json:"next_cursor,omitempty"`
}

// TabHistorySession is one logical tab lifetime aggregated from tab_history
// joined with whether the tab still appears in tabs_current.
type TabHistorySession struct {
	DeviceID         string     `json:"device_id"`
	TabCorrelationID string     `json:"tab_correlation_id"`
	Title            string     `json:"title"`
	URL              string     `json:"url"`
	OpenedAt         time.Time  `json:"opened_at"`
	LastActiveAt     time.Time  `json:"last_active_at"`
	ClosedAt         *time.Time `json:"closed_at,omitempty"`
	IsOpen           bool       `json:"is_open"`
	EventCount       int        `json:"event_count"`
	WindowID         int        `json:"window_id"`
}

// HistorySessionsResponse lists tab sessions for the options History table.
type HistorySessionsResponse struct {
	Sessions []TabHistorySession `json:"sessions"`
	Total    int                 `json:"total"`
	Limit    int                 `json:"limit"`
	Offset   int                 `json:"offset"`
}

// BookmarkNode is one row in the synced bookmark tree (folder or link).
// parent_id empty string = top-level; folders have url = nil/empty.
type BookmarkNode struct {
	ID       string  `json:"id"`
	ParentID *string `json:"parentId,omitempty"`
	Title    string  `json:"title"`
	URL      *string `json:"url,omitempty"`
	Position int     `json:"position"`
}

// BookmarksResponse is the server bookmark tree + version.
type BookmarksResponse struct {
	Version int64          `json:"version"`
	Nodes   []BookmarkNode `json:"nodes"`
	// Tombstones is additive: ids removed by a server-side dedupe run.
	// Clients drop local copies (and descendants) instead of pushing
	// them back. Always present (possibly empty) so clients can tell
	// "server knows tombstones, none for you" from an older server.
	Tombstones []string `json:"tombstones"`
	// PurgedVersion is additive: the bookmark version at which the
	// account was last purged (0 = never). A client whose recorded
	// version predates it holds the pre-purge tree; it must detach
	// that tree instead of pushing/merging it back.
	PurgedVersion int64 `json:"purged_version"`
}

// BookmarksPutRequest replaces the entire tree when base_version matches.
// AllowEmpty is additive: an empty nodes list is rejected unless the client
// explicitly confirms an intentional clear with allow_empty:true, so a
// glitched client that momentarily reads an empty tree cannot wipe the
// synced bookmarks. Clients that never send empty trees are unaffected.
type BookmarksPutRequest struct {
	BaseVersion *int64         `json:"base_version,omitempty"`
	AllowEmpty  bool           `json:"allow_empty,omitempty"`
	Nodes       []BookmarkNode `json:"nodes"`
}

// BookmarksConflictResponse is returned with HTTP 409 for optimistic lock failure.
type BookmarksConflictResponse struct {
	Error         string         `json:"error"`
	ServerVersion int64          `json:"server_version"`
	BaseVersion   int64          `json:"base_version"`
	Nodes         []BookmarkNode `json:"nodes"`
	// Tombstones mirrors BookmarksResponse: a client merging from a
	// conflict needs the same do-not-resurrect list as a plain GET.
	Tombstones []string `json:"tombstones"`
	// PurgedVersion mirrors BookmarksResponse. When Error is
	// "data_purged" the push predates a purge and must not be merged.
	PurgedVersion int64  `json:"purged_version"`
	Hint          string `json:"hint,omitempty"`
}

// HistoryVisit is an aggregated "visit" session derived from tab_history.
type HistoryVisit struct {
	DeviceID         string    `json:"device_id"`
	URL              string    `json:"url"`
	Title            string    `json:"title"`
	FirstOccurredAt  time.Time `json:"first_occurred_at"`
	LastOccurredAt   time.Time `json:"last_occurred_at"`
	EventCount       int       `json:"event_count"`
	TabCorrelationID string    `json:"tab_correlation_id,omitempty"`
}

// VisitsResponse lists merged visits for the browsing-history UI.
type VisitsResponse struct {
	Visits     []HistoryVisit `json:"visits"`
	NextCursor string         `json:"next_cursor,omitempty"`
}

// API Request/Response structures

// MagicLinkRequest represents magic link authentication request
type MagicLinkRequest struct {
	Email      string `json:"email"`
	DeviceName string `json:"device_name,omitempty"`
}

// ActivateRequest represents device activation request
type ActivateRequest struct {
	Token string `json:"token"`
}

// ActivateResponse represents device activation response
type ActivateResponse struct {
	DeviceToken string    `json:"device_token"`
	UserID      string    `json:"user_id"`
	DeviceID    string    `json:"device_id"`
	Email       string    `json:"email,omitempty"`
	ExpiresAt   time.Time `json:"expires_at"`
}

// PairingRequest represents device pairing request
type PairingRequest struct {
	PairingCode string `json:"pairing_code"`
	DeviceName  string `json:"device_name"`
}

// SnapshotRequest represents tab snapshot upload request.
//
// BaseVersion is a pointer so an explicit 0 ("I last saw an empty server")
// is distinguishable from an omitted field. When present (including 0) the
// server enforces optimistic concurrency against the user's current
// version. Omitting it remains accepted for the published v1.2.0 client:
// its popup/options direct-sync paths never send base_version, and its
// background sync omits it whenever its last-seen version is 0 — requiring
// the field would break those paths against any non-empty server. A
// snapshot only replaces the uploading device's own tabs, so the legacy
// omission cannot clobber another device's state.
//
// AllowEmpty is additive: an empty tabs list is rejected unless the client
// explicitly confirms an intentional clear with allow_empty:true. The
// v1.2.0 client only uploads when it captured at least one tab, so the
// rejection cannot break it.
type SnapshotRequest struct {
	Version     int64     `json:"version"`
	BaseVersion *int64    `json:"base_version,omitempty"`
	AllowEmpty  bool      `json:"allow_empty,omitempty"`
	Tabs        []TabInfo `json:"tabs"`
}

// SnapshotResponse represents tab snapshot upload response.
// SkippedTabs counts tabs dropped for a non-http(s) or over-long URL;
// additive, older clients ignore it.
type SnapshotResponse struct {
	Acknowledged  bool        `json:"acknowledged"`
	ServerVersion int64       `json:"server_version"`
	QuotaStatus   QuotaStatus `json:"quota_status"`
	SkippedTabs   int         `json:"skipped_tabs,omitempty"`
}

// RefreshTokenResponse is returned by POST /devices/refresh-token.
// ExpiresAt is RFC3339.
type RefreshTokenResponse struct {
	DeviceToken string `json:"device_token"`
	DeviceID    string `json:"device_id"`
	ExpiresAt   string `json:"expires_at"`
}

// SnapshotConflictResponse is returned with HTTP 409 when base_version
// optimistic concurrency fails.  The client should pull /tabs/current to
// catch up before retrying.
type SnapshotConflictResponse struct {
	Error         string `json:"error"`
	ServerVersion int64  `json:"server_version"`
	BaseVersion   int64  `json:"base_version"`
	Hint          string `json:"hint,omitempty"`
}

// EventsRequest represents tab events upload request
type EventsRequest struct {
	Events []TabEvent `json:"events"`
}

// FailedEvent identifies one event from an upload batch that the server
// did not apply. Index is the position in the request's events array, so
// the client can keep exactly those events queued and drop the rest.
// Retryable=false means resending the same event will never succeed
// (unknown type, empty URL) and the client should drop it.
type FailedEvent struct {
	Index            int    `json:"index"`
	EventType        string `json:"event_type"`
	TabCorrelationID string `json:"tab_correlation_id,omitempty"`
	Error            string `json:"error"`
	Retryable        bool   `json:"retryable"`
}

// EventsResponse represents tab events upload response. Acknowledged is
// true only when every event was applied or deliberately skipped
// (restricted URL, dedupe, stale); if anything failed it is false and
// FailedEvents says what, so older clients keep the whole queue for retry
// instead of silently dropping events the server never stored.
type EventsResponse struct {
	Acknowledged     bool          `json:"acknowledged"`
	AppliedCount     int           `json:"applied_count"`
	ConflictsCreated int           `json:"conflicts_created"`
	ServerVersion    int64         `json:"server_version"`
	FailedCount      int           `json:"failed_count"`
	FailedEvents     []FailedEvent `json:"failed_events"`
}

// SharedLink is one link queued by a device for another device of the
// same account ("Send to device"). It lives on the server until the
// target device acks it or it expires (~7 days). SenderDeviceName is
// captured from the sender's device row at send time so the receiver
// can show "Link from <device>" even if the sender is later renamed.
type SharedLink struct {
	ID               string    `json:"id"`
	SenderDeviceID   string    `json:"sender_device_id"`
	SenderDeviceName string    `json:"sender_device_name"`
	TargetDeviceID   string    `json:"target_device_id"`
	URL              string    `json:"url"`
	Title            string    `json:"title"`
	CreatedAt        time.Time `json:"created_at"`
	ExpiresAt        time.Time `json:"expires_at"`
}

// SharedLinkCreateRequest is the POST /shared-links body. The sender
// is the authenticated device and is never taken from the payload.
type SharedLinkCreateRequest struct {
	TargetDeviceID string `json:"target_device_id"`
	URL            string `json:"url"`
	Title          string `json:"title,omitempty"`
}

// SharedLinksResponse is the GET /shared-links/pending body: links
// queued for the calling device. Always present (possibly empty).
type SharedLinksResponse struct {
	Links []SharedLink `json:"links"`
}
