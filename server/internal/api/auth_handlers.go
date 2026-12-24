package api

import (
	"encoding/json"
	"errors"
	"html"
	"log"
	"net/http"
	"net/mail"
	"strings"

	"mysync-server/internal/auth"
	"mysync-server/internal/models"
)

// validateEmail checks that a string parses as a valid RFC 5322 address.
// We return the canonical address (trimmed, lower-cased) when valid.
func validateEmail(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > maxEmailLength {
		return "", false
	}
	addr, err := mail.ParseAddress(raw)
	if err != nil {
		return "", false
	}
	return strings.ToLower(addr.Address), true
}

// createMagicLink handles POST /auth/magic-link
func (r *Router) createMagicLink(w http.ResponseWriter, req *http.Request) {
	var request models.MagicLinkRequest
	if err := json.NewDecoder(req.Body).Decode(&request); err != nil {
		writeError(w, "Invalid JSON payload", http.StatusBadRequest)
		return
	}

	if request.Email == "" {
		writeError(w, "Email is required", http.StatusBadRequest)
		return
	}

	email, ok := validateEmail(request.Email)
	if !ok {
		writeError(w, "Invalid email address", http.StatusBadRequest)
		return
	}

	// Dev mode shortcut: return a device token directly
	if r.config.DevMode {
		browser := sanitizeBrowser(req.Header.Get("X-Browser"))
		if browser == "" {
			browser = "unknown"
		}

		deviceName := sanitizeDeviceName(request.DeviceName)
		if deviceName == "" {
			deviceName = "Dev Device"
		}

		response, err := r.authService.DevLogin(email, deviceName, browser)
		if err != nil {
			log.Printf("Failed to create dev device: %v", err)
			writeError(w, "Failed to create dev device", http.StatusInternalServerError)
			return
		}

		writeJSON(w, response)
		return
	}

	// Per-email cap: stops inbox flooding and token churn for one victim
	// address even from many IPs.
	if allowed, retryAfter := r.magicLinkEmailLimiter.allow(email); !allowed {
		writeTooManyRequests(w, retryAfter)
		return
	}

	// Fail closed when email cannot be sent. Returning the raw token to an
	// unauthenticated caller who merely supplied an email address is an
	// account takeover; the SMTP-free paths are invite tokens (admin CLI)
	// and pairing codes from an already-paired device. DEV_MODE above is
	// the only mode that returns credentials inline.
	if !r.config.IsSMTPEnabled() {
		writeError(w, "Email sign-in is not configured on this server. "+
			"Use an invite token, or generate a pairing code from an already-paired device.",
			http.StatusServiceUnavailable)
		return
	}
	// Fail closed without DOMAIN too: the emailed link is built from
	// DOMAIN, and falling back to the request Host header would let an
	// attacker poison it. Checked before minting so no orphan token is
	// left behind.
	if !r.config.CredentialEmailConfigured() {
		log.Printf("magic-link refused: SMTP enabled but DOMAIN unset")
		writeError(w, "Email sign-in is not configured on this server. "+
			"Use an invite token, or generate a pairing code from an already-paired device.",
			http.StatusServiceUnavailable)
		return
	}

	token, err := r.authService.GenerateMagicLink(email, request.DeviceName)
	if errors.Is(err, auth.ErrRegistrationClosed) {
		// Invite-only server, unknown email: answer exactly as if a
		// link was sent, so account existence is not leaked.
		writeJSON(w, map[string]string{
			"message": "Magic link sent to your email",
		})
		return
	}
	if err != nil {
		log.Printf("Failed to generate magic link: %v", err)
		writeError(w, "Failed to generate magic link", http.StatusInternalServerError)
		return
	}

	// Build an HTTPS URL that the extension or user can open to complete
	// activation. The activation endpoint itself still takes the token in the
	// POST body; the link is a convenience so end users can copy/paste or
	// click through a web form that then calls the API.
	link := r.buildMagicLinkURL(req, token)
	if link == "" {
		// Backstop: buildURL refuses without DOMAIN outside DEV_MODE.
		// The pre-mint check above should make this unreachable.
		log.Printf("magic-link refused: no DOMAIN to build emailed link from")
		writeError(w, "Email sign-in is not configured on this server. "+
			"Use an invite token, or generate a pairing code from an already-paired device.",
			http.StatusServiceUnavailable)
		return
	}

	if err := r.mailer.SendMagicLink(email, link, token); err != nil {
		// No recipient address in logs.
		log.Printf("Failed to send magic link email: %v", err)
		writeError(w, "Failed to send magic link email", http.StatusBadGateway)
		return
	}
	writeJSON(w, map[string]string{
		"message": "Magic link sent to your email",
	})
}

// activateLandingPage handles GET /auth/activate?token=... — the link in
// the magic-link email. It deliberately does NOT consume the token (mail
// scanners prefetch links); it shows the token so the user can paste it
// into the extension, which redeems it via POST.
func (r *Router) activateLandingPage(w http.ResponseWriter, req *http.Request) {
	token := html.EscapeString(strings.TrimSpace(req.URL.Query().Get("token")))
	body := `
<h1>Finish signing in</h1>
<p class="tagline">Copy this token and paste it into the MySync extension
to pair this browser.</p>
<div class="tokenrow">
<input id="token" readonly value="` + token + `" onclick="this.select()" aria-label="Sign-in token">
<button class="btn" id="copy" type="button">Copy</button>
</div>
<p class="note">Expires in 15 minutes · can be used once.<br>
Opening this page did not use the token. If you did not request this
email, you can ignore it.</p>
<div class="footer">MySync by ABSONS Technologies</div>
<script>
document.getElementById('copy').addEventListener('click',function(){
  var input=document.getElementById('token');input.select();
  var done=function(){var b=document.getElementById('copy');b.textContent='Copied';setTimeout(function(){b.textContent='Copy'},2000)};
  if(navigator.clipboard&&navigator.clipboard.writeText){navigator.clipboard.writeText(input.value).then(done,function(){document.execCommand('copy');done()})}
  else{document.execCommand('copy');done()}
});
</script>`
	writePage(w, http.StatusOK, "MySync sign-in", body)
}

// activateDevice handles POST /auth/activate
func (r *Router) activateDevice(w http.ResponseWriter, req *http.Request) {
	var request models.ActivateRequest
	if err := json.NewDecoder(req.Body).Decode(&request); err != nil {
		writeError(w, "Invalid JSON payload", http.StatusBadRequest)
		return
	}

	// Validate token
	if request.Token == "" {
		writeError(w, "Token is required", http.StatusBadRequest)
		return
	}

	// Extract device info from request headers
	browser := sanitizeBrowser(req.Header.Get("X-Browser"))
	if browser == "" {
		browser = "unknown"
	}

	deviceName := sanitizeDeviceName(req.Header.Get("X-Device-Name"))
	if deviceName == "" {
		deviceName = "Unnamed Device"
	}

	// Activate device
	response, err := r.authService.ActivateDevice(request.Token, deviceName, browser)
	if err != nil {
		log.Printf("Failed to activate device: %v", err)
		writeError(w, "Invalid or expired token", http.StatusUnauthorized)
		return
	}

	writeJSON(w, response)
}

// createPairingCode handles POST /auth/pairing
//
// Generates a short-lived numeric code bound to the AUTHENTICATED user's
// account, which a new device can redeem via POST /devices/register.
// Authentication is required (see router): minting a code for a bare email
// address let anyone who knew an email pair a device into that account.
func (r *Router) createPairingCode(w http.ResponseWriter, req *http.Request) {
	userID := getUserID(req.Context())
	if userID == "" {
		writeSimpleUnauthorized(w, "Authorization header required")
		return
	}

	// The email field is optional now (the account comes from the token).
	// Older clients send it; if present it must match the authenticated
	// account so a code can never be minted for someone else.
	var payload struct {
		Email string `json:"email"`
	}
	if req.Body != nil {
		_ = json.NewDecoder(req.Body).Decode(&payload)
	}
	if strings.TrimSpace(payload.Email) != "" {
		email, ok := validateEmail(payload.Email)
		if !ok {
			writeError(w, "Invalid email address", http.StatusBadRequest)
			return
		}
		accountEmail, err := r.authService.UserEmail(userID)
		if err != nil {
			log.Printf("Failed to look up account email: %v", err)
			writeError(w, "Failed to generate pairing code", http.StatusInternalServerError)
			return
		}
		if email != strings.ToLower(accountEmail) {
			writeError(w, "Pairing codes can only be generated for your own account", http.StatusForbidden)
			return
		}
	}

	code, err := r.authService.GeneratePairingCode(userID)
	if err != nil {
		log.Printf("Failed to generate pairing code: %v", err)
		writeError(w, "Failed to generate pairing code", http.StatusInternalServerError)
		return
	}

	writeJSON(w, map[string]string{
		"message":      "Pairing code generated",
		"pairing_code": code,
	})
}

// activateInvite handles POST /auth/invite
//
// Activates a device using an invite token generated by the server admin
// via `mysync-server invite --email <addr>`. This path is the
// SMTP-free bootstrap: the admin delivers the token out-of-band (password
// manager, SSH, messaging app) and the user pastes it into the extension.
func (r *Router) activateInvite(w http.ResponseWriter, req *http.Request) {
	var payload struct {
		Token      string `json:"token"`
		DeviceName string `json:"device_name"`
	}
	if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
		writeError(w, "Invalid JSON payload", http.StatusBadRequest)
		return
	}

	token := strings.TrimSpace(payload.Token)
	if token == "" {
		writeError(w, "Invite token is required", http.StatusBadRequest)
		return
	}

	browser := sanitizeBrowser(req.Header.Get("X-Browser"))
	if browser == "" {
		browser = "unknown"
	}

	deviceName := sanitizeDeviceName(payload.DeviceName)
	if deviceName == "" {
		deviceName = sanitizeDeviceName(req.Header.Get("X-Device-Name"))
	}
	if deviceName == "" {
		deviceName = "Unnamed Device"
	}

	response, err := r.authService.ActivateWithInvite(token, deviceName, browser)
	if err != nil {
		log.Printf("Failed to activate invite: %v", err)
		writeError(w, "Invalid or expired invite token", http.StatusUnauthorized)
		return
	}

	writeJSON(w, response)
}

// registerDevice handles POST /devices/register (for pairing flow)
//
// The caller supplies a `pairing_code` from /auth/pairing plus a device name
// and the server issues a device JWT equivalent to the magic-link flow.
func (r *Router) registerDevice(w http.ResponseWriter, req *http.Request) {
	var payload models.PairingRequest
	if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
		writeError(w, "Invalid JSON payload", http.StatusBadRequest)
		return
	}

	code := strings.TrimSpace(payload.PairingCode)
	if code == "" {
		writeError(w, "Pairing code is required", http.StatusBadRequest)
		return
	}

	browser := sanitizeBrowser(req.Header.Get("X-Browser"))
	if browser == "" {
		browser = "unknown"
	}

	deviceName := sanitizeDeviceName(payload.DeviceName)
	if deviceName == "" {
		deviceName = sanitizeDeviceName(req.Header.Get("X-Device-Name"))
	}
	if deviceName == "" {
		deviceName = "Unnamed Device"
	}

	response, err := r.authService.RegisterDeviceWithPairing(code, deviceName, browser)
	if err != nil {
		log.Printf("Failed to register device via pairing: %v", err)
		writeError(w, "Invalid or expired pairing code", http.StatusUnauthorized)
		return
	}

	writeJSON(w, response)
}

// buildMagicLinkURL constructs the device magic-link URL.
func (r *Router) buildMagicLinkURL(req *http.Request, token string) string {
	return r.buildURL(req, "/auth/activate", token)
}

// buildURL constructs an emailed-link URL for a path, carrying the token
// in the query. When `DOMAIN` is configured we assume TLS is terminated
// at a reverse proxy and use https://. Without DOMAIN it returns "" —
// credential email fails closed rather than trusting the request Host
// header, which an attacker can poison — except in DEV_MODE, where the
// request host keeps local development over plain HTTP clickable (dev
// mode signs in directly and never actually emails these links).
func (r *Router) buildURL(req *http.Request, path, token string) string {
	if strings.TrimSpace(r.config.Domain) != "" {
		return "https://" + strings.TrimSpace(r.config.Domain) + path + "?token=" + token
	}
	if !r.config.DevMode {
		return ""
	}
	scheme := "http"
	if req.TLS != nil {
		scheme = "https"
	}
	return scheme + "://" + req.Host + path + "?token=" + token
}
