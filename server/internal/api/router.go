package api

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/mux"
	"github.com/rs/cors"

	"mysync-server/internal/auth"
	"mysync-server/internal/config"
	"mysync-server/internal/mailer"
	"mysync-server/internal/storage"
)

// Router represents the API router
type Router struct {
	*mux.Router
	db          *storage.DB
	config      *config.Config
	authService *auth.Service
	mailer      *mailer.Mailer
	rateLimiter *rateLimiter
	realtime    *realtimeHub
	// sharedLinkLimiter caps "send link to device" per sender device:
	// stored rows + notifications on another device, not just requests.
	sharedLinkLimiter *rateLimiter

	// Limiters for unauthenticated auth endpoints. These are the brute-force
	// / email-bombing defence; the per-device limiter above only covers
	// requests that already hold a device token. In-memory is fine for the
	// single-instance deployment model, and the limiter prunes idle keys.
	magicLinkIPLimiter    *rateLimiter // magic-link requests per IP
	magicLinkEmailLimiter *rateLimiter // magic-link requests per email
	authAttemptIPLimiter  *rateLimiter // activate + invite attempts per IP
	pairingIPLimiter      *rateLimiter // pairing-code generation per IP
	registerIPLimiter     *rateLimiter // pairing-code redemption attempts per IP
	registerGlobalLimiter *rateLimiter // pairing-code redemption attempts, all IPs
	refreshIPLimiter      *rateLimiter // token rotation/heal attempts per IP
	// serverEpoch identifies this database instance; see storage.EnsureServerEpoch.
	serverEpoch string
}

var (
	metricsMu          sync.Mutex
	requestCount       int64
	errorCount         int64
	requestDurationSum int64

	// Version is injected at build time via -ldflags "-X mysync-server/internal/api.Version=..."
	Version = "development"
	// Commit is the short git SHA, injected at build time.
	Commit = "unknown"
)

// NewRouter creates a new API router
func NewRouter(db *storage.DB, cfg *config.Config) http.Handler {
	r := &Router{
		Router:            mux.NewRouter(),
		db:                db,
		config:            cfg,
		authService:       auth.NewService(db, cfg),
		mailer:            mailer.New(cfg),
		rateLimiter:       newRateLimiter(cfg.RateLimitPerMinute, time.Minute),
		realtime:          newRealtimeHub(),
		sharedLinkLimiter: newRateLimiter(60, time.Hour),

		// Magic link: generous per IP (shared NATs), tight per email so a
		// victim's inbox can't be flooded and tokens can't be churned.
		magicLinkIPLimiter:    newRateLimiter(20, time.Hour),
		magicLinkEmailLimiter: newRateLimiter(5, time.Hour),
		// Activate/invite tokens are long random strings; this caps online
		// guessing and request flooding without bothering real users.
		authAttemptIPLimiter: newRateLimiter(30, 15*time.Minute),
		pairingIPLimiter:     newRateLimiter(20, time.Hour),
		// Pairing codes are only 6 digits with a 15-minute life: 10 guesses
		// per IP per window makes brute force hopeless, and the global cap
		// blunts distributed guessing (pairing is rare; sync is unaffected
		// if this ever trips).
		registerIPLimiter:     newRateLimiter(10, 15*time.Minute),
		registerGlobalLimiter: newRateLimiter(100, 15*time.Minute),
		// Rotation/heal presents a full device token (not guessable), so
		// this only caps flooding/churn from one IP.
		refreshIPLimiter: newRateLimiter(60, 15*time.Minute),
	}

	// Best effort: an unreadable epoch just means clients skip the reset check
	// rather than the server failing to boot.
	if epoch, err := storage.EnsureServerEpoch(db); err != nil {
		log.Printf("NewRouter: server epoch unavailable: %v", err)
	} else {
		r.serverEpoch = epoch
	}

	r.setupRoutes()
	// Middleware order runs from outermost (first) to innermost (last). We
	// want request logging + security headers + body size limits wrapped
	// around everything before handler-specific middleware.
	r.Use(r.serverEpochHeader)
	r.Use(r.requestLogger)
	r.Use(r.securityHeaders)
	r.Use(r.bodySizeLimit)

	// CORS: an empty ALLOWED_ORIGINS must NOT mean allow-all (rs/cors treats
	// an empty list that way, which silently voided the production wildcard
	// ban). The extension is the only browser client, so extension origins
	// are always allowed; anything else must be listed explicitly. A literal
	// "*" is honoured only in dev mode (Validate rejects it in production,
	// and this check keeps direct-constructed configs safe too).
	// AllowCredentials stays false: auth is a bearer token, not cookies.
	c := cors.New(cors.Options{
		AllowOriginFunc: func(origin string) bool {
			if strings.HasPrefix(origin, "chrome-extension://") ||
				strings.HasPrefix(origin, "moz-extension://") {
				return true
			}
			for _, o := range cfg.AllowedOrigins {
				if o == "*" {
					if cfg.DevMode {
						return true
					}
					continue
				}
				if o == origin {
					return true
				}
			}
			return false
		},
		AllowedMethods:   []string{"GET", "POST", "PUT", "DELETE", "OPTIONS"},
		AllowedHeaders:   []string{"Authorization", "Content-Type", "X-Browser", "X-Device-Name"},
		ExposedHeaders:   []string{"Retry-After", "X-Server-Epoch"},
		AllowCredentials: false,
	})

	return c.Handler(r)
}

func (r *Router) setupRoutes() {
	// Human front door + branded 404 for browsers (API clients keep JSON).
	r.HandleFunc("/", r.landingPage).Methods("GET")
	r.NotFoundHandler = http.HandlerFunc(r.notFoundPage)

	// Health check
	r.HandleFunc("/healthz", r.healthCheck).Methods("GET")
	r.HandleFunc("/metrics", r.metrics).Methods("GET")

	// Authentication routes. Every unauthenticated endpoint is rate-limited
	// per client IP (plus per email for magic-link, in the handler).
	auth := r.PathPrefix("/auth").Subrouter()
	auth.Handle("/magic-link", r.ipRateLimitUnlessDev(r.magicLinkIPLimiter, http.HandlerFunc(r.createMagicLink))).Methods("POST")
	// GET is the emailed-link landing page; it never consumes the token.
	auth.HandleFunc("/activate", r.activateLandingPage).Methods("GET")
	auth.Handle("/activate", r.ipRateLimit(r.authAttemptIPLimiter, http.HandlerFunc(r.activateDevice))).Methods("POST")
	// Pairing codes are minted only by an already-paired device: generating
	// one for a bare email address was an unauthenticated account takeover.
	auth.Handle("/pairing", r.ipRateLimit(r.pairingIPLimiter,
		r.authMiddleware(r.rateLimitMiddleware(http.HandlerFunc(r.createPairingCode))))).Methods("POST")
	// Invite tokens are the SMTP-free bootstrap path.  Minted by the
	// `mysync-server invite` CLI and redeemed here.
	auth.Handle("/invite", r.ipRateLimit(r.authAttemptIPLimiter, http.HandlerFunc(r.activateInvite))).Methods("POST")

	// /devices/register is intentionally NOT under the auth-required subrouter:
	// the pairing flow registers a *new* device, so there is no token yet.
	// Redemption attempts are capped per IP and globally because pairing
	// codes are short.
	r.Handle("/devices/register", r.ipRateLimit(r.registerIPLimiter,
		r.globalRateLimit(r.registerGlobalLimiter, http.HandlerFunc(r.registerDevice)))).Methods("POST")

	// Token rotation/heal is intentionally NOT under the auth-required
	// subrouter: an expired-but-not-revoked token must reach the handler
	// to be healed, and the handler itself verifies the presented token
	// (signature, device state, revocation) before minting a replacement.
	r.Handle("/devices/refresh-token", r.ipRateLimit(r.refreshIPLimiter,
		http.HandlerFunc(r.refreshDeviceToken))).Methods("POST")

	// Device routes (require authentication)
	devices := r.PathPrefix("/devices").Subrouter()
	devices.Use(r.authMiddleware)
	devices.Use(r.rateLimitMiddleware)
	devices.HandleFunc("", r.listDevices).Methods("GET")
	devices.HandleFunc("/{id}", r.updateDevice).Methods("PUT")
	devices.HandleFunc("/{id}", r.revokeDevice).Methods("DELETE")

	// Tab sync routes (require authentication)
	tabs := r.PathPrefix("/tabs").Subrouter()
	tabs.Use(r.authMiddleware)
	tabs.Use(r.rateLimitMiddleware)
	tabs.HandleFunc("/snapshot", r.uploadSnapshot).Methods("POST")
	tabs.HandleFunc("/events", r.uploadEvents).Methods("POST")
	tabs.HandleFunc("/current", r.getCurrentTabs).Methods("GET")

	// Bookmarks (full-tree sync, require authentication)
	bookmarks := r.PathPrefix("/bookmarks").Subrouter()
	bookmarks.Use(r.authMiddleware)
	bookmarks.Use(r.rateLimitMiddleware)
	bookmarks.HandleFunc("", r.getBookmarks).Methods("GET")
	bookmarks.HandleFunc("", r.putBookmarks).Methods("PUT")

	// History routes (require authentication)
	history := r.PathPrefix("/history").Subrouter()
	history.Use(r.authMiddleware)
	history.Use(r.rateLimitMiddleware)
	// More specific paths must register before /history "".
	history.HandleFunc("/sessions", r.getHistorySessions).Methods("GET")
	history.HandleFunc("/visits", r.getHistoryVisits).Methods("GET")
	history.HandleFunc("/clear", r.clearHistory).Methods("POST")
	history.HandleFunc("", r.getHistory).Methods("GET")

	// Send-link-to-device routes (require authentication). The paired
	// device list the extension needs for its chooser is GET /devices
	// above; these three queue, fetch, and ack the links themselves.
	sharedLinks := r.PathPrefix("/shared-links").Subrouter()
	sharedLinks.Use(r.authMiddleware)
	sharedLinks.Use(r.rateLimitMiddleware)
	sharedLinks.Handle("", r.sharedLinkRateLimit(http.HandlerFunc(r.createSharedLink))).Methods("POST")
	sharedLinks.HandleFunc("/pending", r.listPendingSharedLinks).Methods("GET")
	sharedLinks.HandleFunc("/{id}/ack", r.ackSharedLink).Methods("POST")

	// Quota routes (require authentication)
	quota := r.PathPrefix("/quota").Subrouter()
	quota.Use(r.authMiddleware)
	quota.Use(r.rateLimitMiddleware)
	quota.HandleFunc("", r.getQuota).Methods("GET")

	// Account web UI (browser session cookie, not a device token).
	// Registered before the /account API subrouter below so the exact
	// page paths win; sign-in endpoints reuse the magic-link limiters
	// (same inbox-flooding / token-guessing risks).
	r.HandleFunc("/login", r.loginPage).Methods("GET")
	r.Handle("/login", r.ipRateLimitUnlessDev(r.magicLinkIPLimiter, http.HandlerFunc(r.loginRequest))).Methods("POST")
	r.HandleFunc("/login/verify", r.loginVerifyPage).Methods("GET")
	r.Handle("/login/verify", r.ipRateLimit(r.authAttemptIPLimiter, http.HandlerFunc(r.loginVerify))).Methods("POST")
	r.HandleFunc("/account", r.accountPage).Methods("GET")
	r.HandleFunc("/account/logout", r.logout).Methods("POST")
	r.HandleFunc("/account/devices/{id}/revoke", r.accountRevokeDevice).Methods("POST")
	r.HandleFunc("/account/dedupe", r.dedupePreviewPage).Methods("GET")
	r.HandleFunc("/account/dedupe/apply", r.dedupeApply).Methods("POST")
	r.HandleFunc("/account/dedupe/cross-folder/apply", r.crossFolderDedupeApply).Methods("POST")
	r.HandleFunc("/account/dedupe/runs/{id}/download", r.dedupeRunDownload).Methods("GET")
	r.HandleFunc("/account/dedupe/runs/{id}/restore", r.dedupeRestoreRun).Methods("POST")
	r.HandleFunc("/account/dedupe/restore-all", r.dedupeRestoreAll).Methods("POST")
	r.HandleFunc("/account/dedupe/restore-upload", r.dedupeRestoreUpload).Methods("POST")

	// Account (authenticated)
	acct := r.PathPrefix("/account").Subrouter()
	acct.Use(r.authMiddleware)
	acct.Use(r.rateLimitMiddleware)
	acct.HandleFunc("/purge-synced-data", r.purgeSyncedData).Methods("POST")

	// No /admin routes: POST /admin/quota let any authenticated user raise
	// their own quota (the extension never called it), so it was removed.
	// Quota is operator-controlled via QUOTA_LIMIT_MB.

	// Real-time routes (require authentication).  We don't apply the per-
	// request rate limiter here because the long-lived connection would be
	// penalised unfairly.
	realtime := r.PathPrefix("/realtime").Subrouter()
	// EventSource/WebSocket cannot set an Authorization header, so realtime
	// is the one place ?token= is accepted.
	realtime.Use(r.realtimeAuthMiddleware)
	realtime.HandleFunc("/ws", r.handleWebSocket).Methods("GET")
	realtime.HandleFunc("/sse", r.handleSSE).Methods("GET")
}

// Middleware for authentication. Bearer header only: a token in the query
// string ends up in proxy and server logs, so ?token= is accepted solely
// by realtimeAuthMiddleware below.
func (r *Router) authMiddleware(next http.Handler) http.Handler {
	return r.authenticate(next, false)
}

// realtimeAuthMiddleware additionally accepts ?token= because EventSource
// and browser WebSocket cannot set an Authorization header.
func (r *Router) realtimeAuthMiddleware(next http.Handler) http.Handler {
	return r.authenticate(next, true)
}

func (r *Router) authenticate(next http.Handler, allowQueryToken bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		token := ""
		authHeader := req.Header.Get("Authorization")
		if authHeader != "" {
			parts := strings.SplitN(authHeader, " ", 2)
			if len(parts) != 2 || parts[0] != "Bearer" {
				writeCodedUnauthorized(w, "device_token_invalid", "Invalid authorization header format")
				return
			}
			token = parts[1]
		} else if allowQueryToken {
			token = req.URL.Query().Get("token")
		}

		if token == "" {
			writeCodedUnauthorized(w, "device_token_invalid", "Authorization header required")
			return
		}

		claims, err := r.authService.ValidateDeviceToken(token)
		if err != nil {
			writeDeviceAuthFailure(w, err)
			return
		}

		if err := r.authService.UpdateDeviceLastSeen(claims.DeviceID); err != nil {
			log.Printf("Failed to update device last seen: %v", err)
		}

		ctx := req.Context()
		ctx = setUserID(ctx, claims.UserID)
		ctx = setDeviceID(ctx, claims.DeviceID)
		ctx = setDeviceToken(ctx, token)
		next.ServeHTTP(w, req.WithContext(ctx))
	})
}

// clientIP derives the client IP for rate limiting and the /metrics gate.
// RemoteAddr by default; X-Forwarded-For is honoured only with
// TRUST_PROXY=true, and then the LAST entry is used — that is the address
// the nearest proxy actually saw, so a client-supplied first entry cannot
// spoof it when the proxy appends (nginx proxy_add_x_forwarded_for).
func (r *Router) clientIP(req *http.Request) string {
	if r.config.TrustProxy {
		if xff := req.Header.Get("X-Forwarded-For"); xff != "" {
			parts := strings.Split(xff, ",")
			if ip := strings.TrimSpace(parts[len(parts)-1]); ip != "" {
				return ip
			}
		}
	}
	host, _, err := net.SplitHostPort(req.RemoteAddr)
	if err != nil || host == "" {
		return req.RemoteAddr
	}
	return host
}

// ipRateLimit caps requests per client IP using the given limiter.
func (r *Router) ipRateLimit(limiter *rateLimiter, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if allowed, retryAfter := limiter.allow(r.clientIP(req)); !allowed {
			writeTooManyRequests(w, retryAfter)
			return
		}
		next.ServeHTTP(w, req)
	})
}

// ipRateLimitUnlessDev is ipRateLimit skipped in DEV_MODE, where the
// magic-link endpoint is the local login shortcut and throttling it only
// gets in the way of development.
func (r *Router) ipRateLimitUnlessDev(limiter *rateLimiter, next http.Handler) http.Handler {
	limited := r.ipRateLimit(limiter, next)
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if r.config.DevMode {
			next.ServeHTTP(w, req)
			return
		}
		limited.ServeHTTP(w, req)
	})
}

// globalRateLimit caps requests across all clients (single bucket).
func (r *Router) globalRateLimit(limiter *rateLimiter, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if allowed, retryAfter := limiter.allow("global"); !allowed {
			writeTooManyRequests(w, retryAfter)
			return
		}
		next.ServeHTTP(w, req)
	})
}

func writeTooManyRequests(w http.ResponseWriter, retryAfter time.Duration) {
	seconds := int(retryAfter.Seconds())
	if seconds < 1 {
		seconds = 1
	}
	w.Header().Set("Retry-After", fmt.Sprintf("%d", seconds))
	writeError(w, "Rate limit exceeded", http.StatusTooManyRequests)
}

// Health check endpoint
func (r *Router) healthCheck(w http.ResponseWriter, req *http.Request) {
	v := Version
	// Normalize to the vX.X.X form regardless of whether the git tag carried a
	// leading "v" (tags in this repo are stored without it). Only numeric-looking
	// versions get the prefix; sentinels like "development" are left untouched.
	if len(v) > 0 && v[0] >= '0' && v[0] <= '9' {
		v = "v" + v
	}
	if Commit != "" && Commit != "unknown" {
		v = fmt.Sprintf("%s (%s)", v, Commit)
	}
	// Actually check the database: a health endpoint that reports ok while
	// every sync fails is worse than none. Version/epoch stay in the body
	// either way — the extension displays the server version.
	status := "ok"
	statusCode := http.StatusOK
	ctx, cancel := context.WithTimeout(req.Context(), 2*time.Second)
	defer cancel()
	if err := r.db.PingContext(ctx); err != nil {
		log.Printf("healthz: database ping failed: %v", err)
		status = "error"
		statusCode = http.StatusServiceUnavailable
	}
	writeJSONStatus(w, statusCode, map[string]string{
		"status":       status,
		"version":      v,
		"server_epoch": r.serverEpoch,
	})
}

// Basic metrics endpoint. Localhost only: request/error counters are
// operator data, not public. Behind a reverse proxy every request appears
// to come from localhost, so forwarded requests are denied unless
// TRUST_PROXY=true lets us see the real client IP (see clientIP). Do not
// proxy /metrics publicly.
func (r *Router) metrics(w http.ResponseWriter, req *http.Request) {
	if req.Header.Get("X-Forwarded-For") != "" && !r.config.TrustProxy {
		writeError(w, "Forbidden", http.StatusForbidden)
		return
	}
	if ip := net.ParseIP(r.clientIP(req)); ip == nil || !ip.IsLoopback() {
		writeError(w, "Forbidden", http.StatusForbidden)
		return
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	w.WriteHeader(http.StatusOK)
	metricsMu.Lock()
	defer metricsMu.Unlock()
	avg := int64(0)
	if requestCount > 0 {
		avg = requestDurationSum / requestCount
	}
	w.Write([]byte("# TYPE mysync_requests_total counter\n"))
	w.Write([]byte(fmt.Sprintf("mysync_requests_total %d\n", requestCount)))
	w.Write([]byte("# TYPE mysync_request_errors_total counter\n"))
	w.Write([]byte(fmt.Sprintf("mysync_request_errors_total %d\n", errorCount)))
	w.Write([]byte("# TYPE mysync_request_duration_ms_sum counter\n"))
	w.Write([]byte(fmt.Sprintf("mysync_request_duration_ms_sum %d\n", requestDurationSum)))
	w.Write([]byte("# TYPE mysync_request_duration_ms_avg gauge\n"))
	w.Write([]byte(fmt.Sprintf("mysync_request_duration_ms_avg %d\n", avg)))
}

// requestLogger logs method/path/status for incoming requests.
func (r *Router) requestLogger(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, req)
		duration := time.Since(start).Milliseconds()
		metricsMu.Lock()
		requestCount++
		requestDurationSum += duration
		if rec.status >= 500 {
			errorCount++
		}
		metricsMu.Unlock()
		log.Printf("%s %s %d %dms", req.Method, redactPathIDs(req.URL.Path), rec.status, duration)
	})
}

// redactPathIDs replaces UUID-shaped path segments (device ids in
// /devices/{id}) so request logs do not accumulate identifiers.
func redactPathIDs(path string) string {
	parts := strings.Split(path, "/")
	for i, part := range parts {
		if len(part) == 36 && strings.Count(part, "-") == 4 {
			parts[i] = ":id"
		}
	}
	return strings.Join(parts, "/")
}

// statusRecorder captures the status code for request logging. It must
// transparently pass through the optional ResponseWriter interfaces the
// realtime handlers depend on — http.Flusher (SSE) and http.Hijacker
// (WebSocket upgrade) — plus Unwrap for http.ResponseController. Embedding
// the interface alone does not promote those methods in a usable way for
// type assertions against the recorder, which is exactly how realtime
// silently broke: WS upgrades returned 500 and SSE never flushed.
type statusRecorder struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
}

func (s *statusRecorder) WriteHeader(code int) {
	if !s.wroteHeader {
		s.status = code
		s.wroteHeader = true
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Write(b []byte) (int, error) {
	if !s.wroteHeader {
		s.WriteHeader(http.StatusOK)
	}
	return s.ResponseWriter.Write(b)
}

// Flush implements http.Flusher for SSE.
func (s *statusRecorder) Flush() {
	if !s.wroteHeader {
		s.WriteHeader(http.StatusOK)
	}
	if f, ok := s.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Hijack implements http.Hijacker for WebSocket upgrades.
func (s *statusRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	h, ok := s.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, fmt.Errorf("underlying ResponseWriter does not support hijacking")
	}
	if !s.wroteHeader {
		// The upgrade response is written by the websocket library on the
		// hijacked connection; record it as the 101 it will send.
		s.status = http.StatusSwitchingProtocols
		s.wroteHeader = true
	}
	return h.Hijack()
}

// Push implements http.Pusher when the underlying writer supports it.
func (s *statusRecorder) Push(target string, opts *http.PushOptions) error {
	if p, ok := s.ResponseWriter.(http.Pusher); ok {
		return p.Push(target, opts)
	}
	return http.ErrNotSupported
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (s *statusRecorder) Unwrap() http.ResponseWriter {
	return s.ResponseWriter
}

// securityHeaders applies a conservative set of security headers to every
// response. HSTS is only emitted when the request is served over TLS because
// sending it over plain HTTP is ignored by browsers and confusing during
// local development.
func (r *Router) securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		h := w.Header()
		// API responses carry browsing history, bookmarks, and tokens;
		// none of it may sit in a browser or proxy cache.
		h.Set("Cache-Control", "no-store")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		if req.TLS != nil {
			h.Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
		}
		next.ServeHTTP(w, req)
	})
}

// bodySizeLimit caps request body size per config. WebSocket upgrades and GET
// requests are passed through unchanged.
func (r *Router) bodySizeLimit(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodGet && req.Body != nil && r.config.MaxBodyBytes > 0 {
			req.Body = http.MaxBytesReader(w, req.Body, r.config.MaxBodyBytes)
		}
		next.ServeHTTP(w, req)
	})
}

// serverEpochHeader stamps every response with this database's epoch. Clients
// compare it to the last one they saw and restart their version cursor when it
// changes. Doing it here rather than only on /healthz means a reset is noticed
// on the next request instead of the next heartbeat, at no extra round trip.
func (r *Router) serverEpochHeader(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if r.serverEpoch != "" {
			w.Header().Set("X-Server-Epoch", r.serverEpoch)
		}
		next.ServeHTTP(w, req)
	})
}

// rateLimitMiddleware enforces a per-device request cap for authenticated
// routes. The underlying limiter is a fixed-window counter keyed by device ID.
func (r *Router) rateLimitMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		deviceID := getDeviceID(req.Context())
		if deviceID == "" {
			// Fall back to remote addr if auth middleware didn't populate a
			// device ID for some reason; still gives us *some* isolation.
			// RemoteAddr is "ip:port" and the port is ephemeral per connection,
			// so keying on it whole hands every request its own fresh bucket —
			// i.e. no limit at all. Key on the host only.
			deviceID = r.clientIP(req)
		}
		allowed, retryAfter := r.rateLimiter.allow(deviceID)
		if !allowed {
			writeTooManyRequests(w, retryAfter)
			return
		}
		next.ServeHTTP(w, req)
	})
}

// Helper functions for JSON responses
func writeJSON(w http.ResponseWriter, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(data)
}

// writeJSONStatus is writeJSON's cousin for non-200 responses. Useful for
// 409 Conflict payloads that still need a structured body.
func writeJSONStatus(w http.ResponseWriter, statusCode int, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)
	json.NewEncoder(w).Encode(data)
}

// deviceAuthFailureDetail maps device-token failures to a stable client
// code so the extension can heal an expired token, demand re-pairing for
// a revoked one, and not confuse either with a generic failure. ok=false
// means the failure is not an auth verdict at all (e.g. a database error)
// and must surface as a server error, not a fake 401 that sends the user
// to re-pair over a transient fault.
func deviceAuthFailureDetail(err error) (code string, message string, ok bool) {
	switch {
	case errors.Is(err, auth.ErrTokenExpired):
		return "device_token_expired", "This device's token has expired.", true
	case errors.Is(err, auth.ErrTokenRevoked):
		return "device_revoked", "This device was unpaired or its access was revoked.", true
	case errors.Is(err, auth.ErrTokenInvalid):
		return "device_token_invalid", "Invalid device token.", true
	default:
		return "", "", false
	}
}

func writeDeviceAuthFailure(w http.ResponseWriter, err error) {
	code, message, ok := deviceAuthFailureDetail(err)
	if !ok {
		log.Printf("device auth check failed: %v", err)
		writeError(w, "Database error", http.StatusInternalServerError)
		return
	}
	writeCodedUnauthorized(w, code, message)
}

func writeCodedUnauthorized(w http.ResponseWriter, code, message string) {
	writeJSONStatus(w, http.StatusUnauthorized, map[string]string{
		"error": message,
		"code":  code,
	})
}

func writeSimpleUnauthorized(w http.ResponseWriter, message string) {
	writeJSONStatus(w, http.StatusUnauthorized, map[string]string{"error": message})
}

func writeError(w http.ResponseWriter, message string, statusCode int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)
	json.NewEncoder(w).Encode(map[string]string{"error": message})
}
