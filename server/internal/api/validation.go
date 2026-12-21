package api

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Destructive-write floors and size caps. Every cap is set well above what
// the published v1.2.0 extension can produce in real use, so hitting one
// means a glitched or hostile client, not a heavy user:
//
//   - tabs/snapshot 10000: heavy tab users run into the 2MB default body
//     limit long before this; the cap bounds tabs_current rows per device
//     even if an operator raises MAX_BODY_BYTES.
//   - events/request 2000: v1.2.0 caps its offline queue at 1000 events and
//     chunks history backfill/import at 80 per request.
//   - bookmark nodes 50000: full-tree replace, so this also bounds total
//     stored bookmark rows per user. Real collections are far smaller and
//     the body limit binds first at default settings.
//   - URL 16384 bytes: browsers accept longer, but real http(s) URLs with
//     signed query strings stay well under this.
//   - title 4096 runes (truncated, never a reason to drop a tab),
//     favicon 8192 bytes (dropped when longer or non-http(s): favicons are
//     decoration, and data: favicons can be arbitrarily large).
//   - device name 200 runes (truncated), email 254 bytes (RFC 5321 path
//     limit; longer is not a deliverable address).
const (
	maxTabsPerSnapshot   = 10000
	maxEventsPerRequest  = 2000
	maxBookmarkNodes     = 50000
	maxCurrentTabsPerDev = 10000

	maxURLLength        = 16384
	maxTitleRunes       = 4096
	maxFaviconLength    = 8192
	maxDeviceNameRunes  = 200
	maxEmailLength      = 254
	maxBrowserRunes     = 64
	maxCorrelationIDLen = 512
	maxTriggersRunes    = 1024
	maxBookmarkIDLength = 256
)

// isSyncableURL reports whether a URL may be stored for a tab, bookmark, or
// history entry: http/https with a host, within the length cap, and free of
// whitespace/control characters. Everything else (javascript:, data:,
// file:, view-source:, place:, about:, extension schemes, ...) is refused
// storage. The v1.2.0 extension already filters the common internal
// schemes, but its list does not cover javascript:/data:/view-source:, so
// the server is the floor. Callers skip the offending item rather than
// failing the whole sync.
func isSyncableURL(raw string) bool {
	u := strings.TrimSpace(raw)
	if u == "" || len(u) > maxURLLength {
		return false
	}
	for _, c := range u {
		if c <= ' ' || c == 0x7f {
			return false
		}
	}
	parsed, err := url.Parse(u)
	if err != nil {
		return false
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		return false
	}
	return parsed.Host != ""
}

// sanitizeFaviconURL keeps only short http(s) favicons. Anything else
// (data: URIs, chrome://favicon, over-long URLs) becomes empty rather than
// rejecting the tab that carried it.
func sanitizeFaviconURL(raw string) string {
	u := strings.TrimSpace(raw)
	if u == "" || len(u) > maxFaviconLength {
		return ""
	}
	if !isSyncableURL(u) {
		return ""
	}
	return u
}

// truncateRunes caps a string at n runes without splitting UTF-8.
func truncateRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n])
}

// sanitizeDeviceName bounds a client-supplied device name. Truncation, not
// rejection: a long name typed into the options page must not lock the user
// out of pairing.
func sanitizeDeviceName(s string) string {
	return truncateRunes(strings.TrimSpace(s), maxDeviceNameRunes)
}

func sanitizeBrowser(s string) string {
	return truncateRunes(strings.TrimSpace(s), maxBrowserRunes)
}

// parseLimitParam validates an optional integer query parameter. It returns
// (value, true) when the parameter is absent (default applies) or a valid
// integer inside [min, max]; (0, false) when present but invalid, so the
// handler can answer 400 instead of silently substituting a default. The
// v1.2.0 extension always sends in-range values (history limit 200/500/1000,
// sessions limit 100, offset >= 0), so strictness only surfaces real bugs.
func parseLimitParam(q url.Values, name string, def, min, max int) (int, bool) {
	raw := q.Get(name)
	if raw == "" {
		return def, true
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < min || n > max {
		return 0, false
	}
	return n, true
}

// parseFilterTimeStrict parses the timestamp shapes the extension sends
// (RFC3339 from toISOString, HTML5 date/datetime-local values from filter
// inputs) and reports failure instead of passing garbage through to SQL,
// where it silently filtered to nothing.
func parseFilterTimeStrict(val string) (time.Time, bool) {
	val = strings.TrimSpace(val)
	if val == "" {
		return time.Time{}, false
	}
	layouts := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02T15:04:05",
		"2006-01-02T15:04",
		"2006-01-02",
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, val); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

// escapeLike escapes a user search string for a LIKE ... ESCAPE '\' pattern
// so % and _ match literally instead of acting as wildcards.
func escapeLike(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}

// writeTooLarge answers 413 for count-cap violations.
func writeTooLarge(w http.ResponseWriter, message string) {
	writeError(w, message, http.StatusRequestEntityTooLarge)
}
