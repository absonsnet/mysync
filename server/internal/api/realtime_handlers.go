package api

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// originAllowed returns true when `origin` may open a realtime stream.
// Browser-extension origins are always allowed (the extension is the only
// browser client, matching the CORS policy in router.go); anything else
// must be listed in ALLOWED_ORIGINS. A literal "*" is honoured only in dev
// mode — in production it is ignored, exactly as in the CORS middleware,
// so a leftover "*" in the environment cannot silently open the socket to
// every website.
func (r *Router) originAllowed(origin string) bool {
	if origin == "" {
		// Non-browser callers (curl, extension background with no Origin set)
		// are permitted — they still have to present a valid bearer token.
		return true
	}
	if strings.HasPrefix(origin, "chrome-extension://") ||
		strings.HasPrefix(origin, "moz-extension://") {
		return true
	}
	for _, allowed := range r.config.AllowedOrigins {
		if allowed == "*" {
			if r.config.DevMode {
				return true
			}
			continue
		}
		if allowed == origin {
			return true
		}
	}
	return false
}

func (r *Router) newWebSocketUpgrader() websocket.Upgrader {
	return websocket.Upgrader{
		CheckOrigin: func(req *http.Request) bool {
			return r.originAllowed(req.Header.Get("Origin"))
		},
	}
}

// isRevocationFor returns true when `payload` is a device_revoked JSON event
// naming `deviceID`. We parse rather than substring-match so adversarial
// data in another field (e.g. a URL containing the literal string) can't
// trigger a false positive close.
func isRevocationFor(payload, deviceID string) bool {
	if !strings.Contains(payload, `"device_revoked"`) || deviceID == "" {
		return false
	}
	var evt struct {
		Type     string `json:"type"`
		DeviceID string `json:"device_id"`
	}
	if err := json.Unmarshal([]byte(payload), &evt); err != nil {
		return false
	}
	return evt.Type == "device_revoked" && evt.DeviceID == deviceID
}

// Realtime connection caps. A device normally holds exactly one stream
// (WS on Chrome, SSE on Firefox); the per-device cap leaves room for a
// reconnect racing its predecessor, and the per-user cap bounds a runaway
// or abusive account without bothering real multi-device users.
const (
	maxRealtimePerDevice = 4
	maxRealtimePerUser   = 32
	// realtimeRevalidateInterval is how often a live stream re-checks that
	// its device token is still valid. Revocation normally closes the
	// stream immediately via notifyUser; this is the backstop for a missed
	// notification and for token expiry mid-stream.
	realtimeRevalidateInterval = time.Minute
)

// realtimeClient is one live WS or SSE stream. send is never closed —
// notifyUser snapshots clients under the hub lock and then sends without
// holding it, so closing send would race with a concurrent notify and
// panic. Teardown is signalled on done instead, closed exactly once by
// the owning handler after unregistering.
type realtimeClient struct {
	userID   string
	deviceID string
	send     chan string
	done     chan struct{}
	doneOnce sync.Once
}

func (c *realtimeClient) closeDone() {
	// Check-then-close raced: revocation notify vs handler teardown
	// could double-close and panic the request goroutine.
	c.doneOnce.Do(func() { close(c.done) })
}

// realtimeHub tracks live streams per user. It lives on the Router (not in
// package globals) so separate routers — tests, mainly — never share
// clients, and so notify paths are explicit method calls.
type realtimeHub struct {
	mu      sync.Mutex
	clients map[string]map[*realtimeClient]struct{} // userID -> clients
}

func newRealtimeHub() *realtimeHub {
	return &realtimeHub{clients: map[string]map[*realtimeClient]struct{}{}}
}

// register adds a client unless a cap is hit, in which case it returns
// false and the caller rejects the connection.
func (h *realtimeHub) register(c *realtimeClient) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	set := h.clients[c.userID]
	if len(set) >= maxRealtimePerUser {
		return false
	}
	perDevice := 0
	for other := range set {
		if other.deviceID == c.deviceID {
			perDevice++
		}
	}
	if perDevice >= maxRealtimePerDevice {
		return false
	}
	if set == nil {
		set = map[*realtimeClient]struct{}{}
		h.clients[c.userID] = set
	}
	set[c] = struct{}{}
	return true
}

func (h *realtimeHub) unregister(c *realtimeClient) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if set, ok := h.clients[c.userID]; ok {
		delete(set, c)
		if len(set) == 0 {
			delete(h.clients, c.userID)
		}
	}
}

// notify delivers payload to every stream of the user. The client list is
// snapshotted under the lock; sends happen after unlocking and never block
// (a slow consumer drops the nudge and catches up on its next poll — except
// a revocation aimed at that client, which closes the stream outright so a
// revoked device cannot linger behind a full buffer).
func (h *realtimeHub) notify(userID, payload string) {
	h.mu.Lock()
	set := h.clients[userID]
	clients := make([]*realtimeClient, 0, len(set))
	for c := range set {
		clients = append(clients, c)
	}
	h.mu.Unlock()

	for _, c := range clients {
		select {
		case c.send <- payload:
		default:
			if isRevocationFor(payload, c.deviceID) {
				c.closeDone()
			}
		}
	}
}

// notifyUser is the Router-level entry point used by the sync handlers.
func (r *Router) notifyUser(userID, payload string) {
	if r.realtime != nil {
		r.realtime.notify(userID, payload)
	}
}

// notifyDevice delivers payload only to the streams of one device of
// the user — a shared link is addressed to a single device, and the
// account's other devices have no business receiving its URL. Same
// snapshot-then-send, never-block discipline as notify.
func (h *realtimeHub) notifyDevice(userID, deviceID, payload string) {
	h.mu.Lock()
	set := h.clients[userID]
	clients := make([]*realtimeClient, 0, len(set))
	for c := range set {
		if c.deviceID == deviceID {
			clients = append(clients, c)
		}
	}
	h.mu.Unlock()

	for _, c := range clients {
		select {
		case c.send <- payload:
		default:
			// Slow consumer drops the nudge; the stored link is
			// fetched on its next startup/periodic check.
		}
	}
}

// notifyDevice is the Router-level entry point for device-addressed
// events (shared links).
func (r *Router) notifyDevice(userID, deviceID, payload string) {
	if r.realtime != nil {
		r.realtime.notifyDevice(userID, deviceID, payload)
	}
}

// handleWebSocket handles GET /realtime/ws
func (r *Router) handleWebSocket(w http.ResponseWriter, req *http.Request) {
	userID := getUserID(req.Context())
	deviceID := getDeviceID(req.Context())
	token := getDeviceToken(req.Context())

	client := &realtimeClient{
		userID:   userID,
		deviceID: deviceID,
		send:     make(chan string, 20),
		done:     make(chan struct{}),
	}
	if !r.realtime.register(client) {
		writeError(w, "Too many realtime connections", http.StatusTooManyRequests)
		return
	}
	// Unregister before signalling done: after this point notifyUser will
	// not snapshot the client again. (send itself is never closed; see
	// realtimeClient.)
	defer func() {
		r.realtime.unregister(client)
		client.closeDone()
	}()

	upgrader := r.newWebSocketUpgrader()
	conn, err := upgrader.Upgrade(w, req, nil)
	if err != nil {
		log.Printf("Failed to upgrade WebSocket connection: %v", err)
		return
	}
	defer conn.Close()

	log.Printf("WebSocket connected")
	defer log.Printf("WebSocket disconnected")

	// Single writer goroutine: notifications, pings, pongs and the
	// revocation close all funnel through here. Gorilla permits exactly
	// one concurrent writer, so the read loop below must never write to
	// conn directly — it enqueues "pong" on client.send instead.
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		pingTicker := time.NewTicker(30 * time.Second)
		defer pingTicker.Stop()
		revalidateTicker := time.NewTicker(realtimeRevalidateInterval)
		defer revalidateTicker.Stop()

		write := func(msgType int, payload []byte) bool {
			conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
			return conn.WriteMessage(msgType, payload) == nil
		}

		for {
			select {
			case <-client.done:
				return
			case msg := <-client.send:
				if !write(websocket.TextMessage, []byte(msg)) {
					conn.Close()
					return
				}
				if isRevocationFor(msg, deviceID) {
					closeMsg := websocket.FormatCloseMessage(
						websocket.ClosePolicyViolation, "device revoked",
					)
					conn.SetWriteDeadline(time.Now().Add(1 * time.Second))
					_ = conn.WriteMessage(websocket.CloseMessage, closeMsg)
					conn.Close()
					return
				}
			case <-pingTicker.C:
				if !write(websocket.PingMessage, nil) {
					conn.Close()
					return
				}
			case <-revalidateTicker.C:
				if token != "" {
					if _, err := r.authService.ValidateDeviceToken(token); err != nil {
						log.Printf("WebSocket revalidation failed, closing")
						conn.Close()
						return
					}
				}
			}
		}
	}()

	conn.SetReadLimit(4096)
	conn.SetReadDeadline(time.Now().Add(60 * time.Second))
	conn.SetPongHandler(func(string) error {
		conn.SetReadDeadline(time.Now().Add(60 * time.Second))
		return nil
	})

	for {
		messageType, message, err := conn.ReadMessage()
		if err != nil {
			if websocket.IsUnexpectedCloseError(err, websocket.CloseGoingAway, websocket.CloseAbnormalClosure) {
				log.Printf("WebSocket error: %v", err)
			}
			break
		}

		if messageType == websocket.TextMessage &&
			strings.TrimSpace(string(message)) == "ping" {
			// Route through the writer goroutine (single-writer rule).
			select {
			case client.send <- "pong":
			default:
			}
		}
	}

	// Closing conn unblocks a writer stuck in WriteMessage; done (closed by
	// the deferred unregister) stops it selecting on send. Wait briefly so
	// the goroutine does not outlive the handler.
	conn.Close()
	client.closeDone()
	select {
	case <-writerDone:
	case <-time.After(2 * time.Second):
	}
}

// handleSSE handles GET /realtime/sse
func (r *Router) handleSSE(w http.ResponseWriter, req *http.Request) {
	userID := getUserID(req.Context())
	deviceID := getDeviceID(req.Context())
	token := getDeviceToken(req.Context())

	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, "Streaming unsupported", http.StatusInternalServerError)
		return
	}

	client := &realtimeClient{
		userID:   userID,
		deviceID: deviceID,
		send:     make(chan string, 10),
		done:     make(chan struct{}),
	}
	if !r.realtime.register(client) {
		writeError(w, "Too many realtime connections", http.StatusTooManyRequests)
		return
	}
	defer func() {
		r.realtime.unregister(client)
		client.closeDone()
	}()

	// Set SSE headers. No CORS header here: the router CORS middleware owns
	// origin policy. X-Accel-Buffering tells nginx not to buffer the stream
	// even if the proxy config forgets proxy_buffering off.
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	log.Printf("SSE connected")
	defer log.Printf("SSE disconnected")

	// Send initial connection confirmation and flush it immediately — the
	// client (and any proxy) must see headers + first event right away,
	// not whenever the buffer happens to fill.
	if _, err := w.Write([]byte("data: {\"type\":\"connected\"}\n\n")); err != nil {
		log.Printf("Failed to write SSE message: %v", err)
		return
	}
	flusher.Flush()

	// Keep connection alive with periodic pings (some proxies drop idle streams ~60–120s)
	ticker := time.NewTicker(12 * time.Second)
	defer ticker.Stop()
	revalidateTicker := time.NewTicker(realtimeRevalidateInterval)
	defer revalidateTicker.Stop()

	for {
		select {
		case <-req.Context().Done():
			return
		case <-client.done:
			return
		case msg := <-client.send:
			if _, err := fmt.Fprintf(w, "data: %s\n\n", msg); err != nil {
				log.Printf("Failed to write SSE message: %v", err)
				return
			}
			flusher.Flush()
			if isRevocationFor(msg, deviceID) {
				// The client has the event; close so it stops treating the
				// stream (and its revoked token) as live.
				return
			}
		case <-ticker.C:
			// Comment line keeps some intermediaries from treating the stream as idle.
			if _, err := fmt.Fprintf(w, ": keepalive\n\ndata: {\"type\":\"ping\"}\n\n"); err != nil {
				log.Printf("Failed to write SSE ping: %v", err)
				return
			}
			flusher.Flush()
		case <-revalidateTicker.C:
			if token != "" {
				if _, err := r.authService.ValidateDeviceToken(token); err != nil {
					log.Printf("SSE revalidation failed, closing")
					return
				}
			}
		}
	}
}
