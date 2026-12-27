package api

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"html"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gorilla/mux"

	"mysync-server/internal/auth"
)

// Account web UI: magic-link sign-in, a server-side session cookie, and
// the account page (devices, bookmark stats, dedupe). The credential
// families are kept apart in the auth package — a web session cannot
// sync, a device token cannot open this page, and the emailed web-login
// token cannot pair a device.
//
// CSRF: pre-session forms (sign-in request, sign-in confirm) use a
// double-submit cookie; session forms use a token derived by HMAC from
// the session cookie value, which a cross-site attacker cannot read
// (httpOnly) or compute. SameSite=Lax on both cookies is defence in
// depth, not the only barrier.

const (
	webSessionCookie = "mysync_session"
	csrfCookie       = "mysync_csrf"
)

// requestIsHTTPS reports whether the visitor reached us over HTTPS,
// directly or via a trusted proxy / configured domain (which implies
// TLS termination in front, same assumption as buildMagicLinkURL).
func (r *Router) requestIsHTTPS(req *http.Request) bool {
	if req.TLS != nil || r.config.Domain != "" {
		return true
	}
	return r.config.TrustProxy &&
		strings.EqualFold(req.Header.Get("X-Forwarded-Proto"), "https")
}

func (r *Router) setWebSessionCookie(w http.ResponseWriter, req *http.Request, token string, expires time.Time) {
	http.SetCookie(w, &http.Cookie{
		Name:     webSessionCookie,
		Value:    token,
		Path:     "/",
		Expires:  expires,
		MaxAge:   int(auth.WebSessionTTL.Seconds()),
		HttpOnly: true,
		Secure:   r.requestIsHTTPS(req),
		SameSite: http.SameSiteLaxMode,
	})
}

func (r *Router) clearWebSessionCookie(w http.ResponseWriter, req *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     webSessionCookie,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   r.requestIsHTTPS(req),
		SameSite: http.SameSiteLaxMode,
	})
}

// ensureCSRFCookie returns the double-submit CSRF token for pre-session
// forms, minting and setting the cookie when absent.
func (r *Router) ensureCSRFCookie(w http.ResponseWriter, req *http.Request) string {
	if c, err := req.Cookie(csrfCookie); err == nil && len(c.Value) >= 32 {
		return c.Value
	}
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return ""
	}
	token := hex.EncodeToString(buf)
	http.SetCookie(w, &http.Cookie{
		Name:     csrfCookie,
		Value:    token,
		Path:     "/",
		MaxAge:   int(time.Hour.Seconds()),
		HttpOnly: true,
		Secure:   r.requestIsHTTPS(req),
		SameSite: http.SameSiteLaxMode,
	})
	return token
}

func checkDoubleSubmitCSRF(req *http.Request) bool {
	c, err := req.Cookie(csrfCookie)
	if err != nil || c.Value == "" {
		return false
	}
	form := req.FormValue("csrf")
	return form != "" &&
		subtle.ConstantTimeCompare([]byte(form), []byte(c.Value)) == 1
}

// sessionCSRFToken derives the CSRF token for session forms from the
// session cookie value. Nothing extra is stored server-side.
func sessionCSRFToken(sessionToken string) string {
	mac := hmac.New(sha256.New, []byte(sessionToken))
	mac.Write([]byte("mysync-csrf-v1"))
	return hex.EncodeToString(mac.Sum(nil))
}

func checkSessionCSRF(req *http.Request, sessionToken string) bool {
	form := req.FormValue("csrf")
	return form != "" &&
		subtle.ConstantTimeCompare([]byte(form), []byte(sessionCSRFToken(sessionToken))) == 1
}

// requireWebSession resolves the session cookie or redirects to the
// sign-in page. Returns the user id and the raw session token (for CSRF
// derivation).
func (r *Router) requireWebSession(w http.ResponseWriter, req *http.Request) (string, string, bool) {
	token := ""
	if c, err := req.Cookie(webSessionCookie); err == nil {
		token = c.Value
	}
	userID, err := r.authService.ValidateWebSession(token)
	if err != nil {
		if token != "" {
			r.clearWebSessionCookie(w, req)
		}
		http.Redirect(w, req, "/login", http.StatusSeeOther)
		return "", "", false
	}
	return userID, token, true
}

// webSessionUser is requireWebSession without the redirect, for pages
// that render either way (the landing page).
func (r *Router) webSessionUser(req *http.Request) string {
	c, err := req.Cookie(webSessionCookie)
	if err != nil {
		return ""
	}
	userID, err := r.authService.ValidateWebSession(c.Value)
	if err != nil {
		return ""
	}
	return userID
}

func errorBody(message string) string {
	return `<h1>Something's not right</h1><p class="tagline">` +
		html.EscapeString(message) + `</p>` +
		`<div class="actions"><a class="btn" href="/account">Go to your account</a>` +
		`<a class="btn secondary" href="/">Go to the MySync server page</a></div>` +
		`<div class="footer">MySync by ABSONS Technologies</div>`
}

// noticeHTML renders a whitelisted ?msg= notice. Unknown values render
// nothing, so the parameter can never inject page content.
func noticeHTML(msg string) string {
	texts := map[string]string{
		"dedupe-done":          "Duplicates removed. Your browsers will drop their copies on the next sync, and a backup of what was removed is listed below.",
		"dedupe-none":          "No exact duplicates to remove.",
		"cross-dedupe-done":    "Copies you did not keep were removed. Your browsers will drop their copies on the next sync, and a backup of what was removed is listed below.",
		"dedupe-restored":      "Backup restored. Your browsers will pick the restored bookmarks up on their next sync.",
		"cross-dedupe-none":    "Nothing was removed: every group was set to keep all copies, or no choice matched the current bookmarks.",
		"changed":              "Your bookmarks changed since that preview, so nothing was removed. Review the updated list below.",
		"confirm-needed":       "Nothing was removed: removing more than half the tree needs the checkbox and typed confirmation in the exact-duplicates section.",
		"cross-confirm-needed": "Nothing was removed: removing more than half the tree needs the checkbox and typed confirmation at the end of the same-URL section. Your choices are still selected below.",
		"device-revoked":       "Device revoked. It can no longer sync and would need to pair again.",
		"signed-out":           "You have been signed out.",
	}
	text, ok := texts[msg]
	if !ok {
		return ""
	}
	return `<div class="alert ok">` + html.EscapeString(text) + `</div>`
}

// --- Sign-in ---

// safeNext whitelists post-sign-in landing paths. Only the account page
// (optionally at the duplicates section) is allowed, so the parameter can
// never become an open redirect.
func safeNext(next string) string {
	switch next {
	case "/account", "/account#duplicates":
		return next
	default:
		return "/account"
	}
}

// loginPage handles GET /login.
func (r *Router) loginPage(w http.ResponseWriter, req *http.Request) {
	next := safeNext(req.URL.Query().Get("next"))
	if r.webSessionUser(req) != "" {
		http.Redirect(w, req, next, http.StatusSeeOther)
		return
	}
	csrf := r.ensureCSRFCookie(w, req)
	body := noticeHTML(req.URL.Query().Get("msg")) + `
<h1>Sign in to your account</h1>
<p class="tagline">See your paired devices, check your bookmark counts,
and remove duplicate bookmarks. We'll email you a sign-in link — no
password, and the link can't pair a browser.</p>`
	if !r.config.DevMode && !r.config.CredentialEmailConfigured() {
		body += `<div class="alert">Email sign-in is not configured on this server,
so the account page can't be opened. Ask the server operator to finish the
email setup (SMTP and DOMAIN).</div>`
	} else {
		body += fmt.Sprintf(`
<form method="post" action="/login" class="actions">
<input type="hidden" name="csrf" value="%s">
<input type="hidden" name="next" value="%s">
<label class="field">Email address
<input type="email" name="email" required autocomplete="email" placeholder="you@example.com">
</label>
<button class="btn" type="submit">Email me a sign-in link</button>
</form>`, html.EscapeString(csrf), html.EscapeString(next))
	}
	body += `<div class="footer"><a href="/">Back to the MySync server page</a> · MySync by ABSONS Technologies</div>`
	writePage(w, http.StatusOK, "MySync — sign in", body)
}

// loginRequest handles POST /login: mint a web-login token and email it.
// Rate-limited per IP in the router and per email here, reusing the
// magic-link limiters (same inbox-flooding risk).
func (r *Router) loginRequest(w http.ResponseWriter, req *http.Request) {
	if !checkDoubleSubmitCSRF(req) {
		writePage(w, http.StatusForbidden, "MySync — forbidden",
			errorBody("Your sign-in form expired. Go back and try again."))
		return
	}
	email, ok := validateEmail(req.FormValue("email"))
	if !ok {
		writePage(w, http.StatusBadRequest, "MySync — sign in",
			errorBody("That doesn't look like a valid email address."))
		return
	}

	// Dev mode mirrors the device magic-link shortcut: sign straight in.
	// DEV_MODE already hands device tokens to anyone who asks, so this
	// adds no new exposure, and it makes the account page testable
	// without SMTP.
	if r.config.DevMode {
		token, expires, err := r.authService.DevWebLogin(email)
		if err != nil {
			log.Printf("dev web login: %v", err)
			writePage(w, http.StatusInternalServerError, "MySync — error", errorBody("Sign-in failed."))
			return
		}
		r.setWebSessionCookie(w, req, token, expires)
		http.Redirect(w, req, safeNext(req.FormValue("next")), http.StatusSeeOther)
		return
	}

	if allowed, retryAfter := r.magicLinkEmailLimiter.allow(email); !allowed {
		w.Header().Set("Retry-After", fmt.Sprintf("%d", int(retryAfter.Seconds())+1))
		writePage(w, http.StatusTooManyRequests, "MySync — sign in",
			errorBody("Too many sign-in links requested for that address. Wait a while and try again."))
		return
	}
	// Fail closed without SMTP, exactly like device magic links: never
	// return a token to whoever typed an email address. DOMAIN is
	// required for the same reason — the emailed link is built from it,
	// never from the request Host header. Checked before minting so no
	// orphan token is left behind.
	if !r.config.CredentialEmailConfigured() {
		if r.config.IsSMTPEnabled() {
			log.Printf("web login refused: SMTP enabled but DOMAIN unset")
		}
		writePage(w, http.StatusServiceUnavailable, "MySync — sign in",
			errorBody("Email sign-in is not configured on this server. Ask the server operator to finish the email setup (SMTP and DOMAIN)."))
		return
	}
	token, err := r.authService.GenerateWebLoginToken(email)
	if errors.Is(err, auth.ErrRegistrationClosed) {
		body := `
<h1>Check your email</h1>
<p class="tagline">If that address has a MySync account on this server,
a sign-in link is on its way. It expires in 15 minutes and can be used
once.</p>
<div class="footer">MySync by ABSONS Technologies</div>`
		writePage(w, http.StatusOK, "MySync — check your email", body)
		return
	}
	if err != nil {
		log.Printf("generate web login token: %v", err)
		writePage(w, http.StatusInternalServerError, "MySync — error", errorBody("Sign-in failed. Try again."))
		return
	}
	link := r.buildURL(req, "/login/verify", token)
	if link == "" {
		// Backstop: buildURL refuses without DOMAIN outside DEV_MODE.
		// The pre-mint check above should make this unreachable.
		log.Printf("web login refused: no DOMAIN to build emailed link from")
		writePage(w, http.StatusServiceUnavailable, "MySync — sign in",
			errorBody("Email sign-in is not configured on this server. Ask the server operator to finish the email setup (SMTP and DOMAIN)."))
		return
	}
	link += "&next=" + url.QueryEscape(safeNext(req.FormValue("next")))
	if err := r.mailer.SendWebLoginLink(email, link); err != nil {
		// No recipient address in logs.
		log.Printf("send web login email: %v", err)
		writePage(w, http.StatusBadGateway, "MySync — sign in",
			errorBody("The sign-in email could not be sent. Try again shortly."))
		return
	}
	body := `
<h1>Check your email</h1>
<p class="tagline">If that address has a MySync account on this server,
a sign-in link is on its way. It expires in 15 minutes and can be used
once.</p>
<div class="footer">MySync by ABSONS Technologies</div>`
	writePage(w, http.StatusOK, "MySync — check your email", body)
}

// loginVerifyPage handles GET /login/verify?token=... — the emailed
// link. It deliberately does NOT consume the token (mail scanners
// prefetch links); the user confirms with the POST form.
func (r *Router) loginVerifyPage(w http.ResponseWriter, req *http.Request) {
	token := strings.TrimSpace(req.URL.Query().Get("token"))
	csrf := r.ensureCSRFCookie(w, req)
	body := fmt.Sprintf(`
<h1>Finish signing in</h1>
<p class="tagline">You're signing in to your MySync account page on
<strong>%s</strong>. This opens a web session only — it does not pair
a browser.</p>
<form method="post" action="/login/verify" class="actions">
<input type="hidden" name="csrf" value="%s">
<input type="hidden" name="token" value="%s">
<input type="hidden" name="next" value="%s">
<button class="btn" type="submit">Sign in</button>
</form>
<p class="note">Opening this page did not use the link. If you did not
request this email, you can ignore it.</p>
<div class="footer">MySync by ABSONS Technologies</div>`,
		html.EscapeString(serverOrigin(req)),
		html.EscapeString(csrf), html.EscapeString(token), html.EscapeString(safeNext(req.URL.Query().Get("next"))))
	writePage(w, http.StatusOK, "MySync — finish signing in", body)
}

// loginVerify handles POST /login/verify: consume the token, start the
// session. Only "web_login" tokens are accepted (see auth package), so
// device/magic/invite/pairing credentials all fail here.
func (r *Router) loginVerify(w http.ResponseWriter, req *http.Request) {
	if !checkDoubleSubmitCSRF(req) {
		writePage(w, http.StatusForbidden, "MySync — forbidden",
			errorBody("Your sign-in form expired. Open the link from your email again."))
		return
	}
	userID, err := r.authService.ConsumeWebLoginToken(strings.TrimSpace(req.FormValue("token")))
	if err != nil {
		writePage(w, http.StatusUnauthorized, "MySync — sign in",
			errorBody("That sign-in link is invalid, expired, or already used. Request a new one from the sign-in page."))
		return
	}
	token, expires, err := r.authService.CreateWebSession(userID)
	if err != nil {
		log.Printf("create web session: %v", err)
		writePage(w, http.StatusInternalServerError, "MySync — error", errorBody("Sign-in failed. Try again."))
		return
	}
	r.setWebSessionCookie(w, req, token, expires)
	http.Redirect(w, req, safeNext(req.FormValue("next")), http.StatusSeeOther)
}

// logout handles POST /account/logout.
func (r *Router) logout(w http.ResponseWriter, req *http.Request) {
	_, sessionToken, ok := r.requireWebSession(w, req)
	if !ok {
		return
	}
	if !checkSessionCSRF(req, sessionToken) {
		writePage(w, http.StatusForbidden, "MySync — forbidden", errorBody("Your session form expired. Go back and try again."))
		return
	}
	if err := r.authService.RevokeWebSession(sessionToken); err != nil {
		log.Printf("revoke web session: %v", err)
	}
	r.clearWebSessionCookie(w, req)
	http.Redirect(w, req, "/login?msg=signed-out", http.StatusSeeOther)
}

// --- Account page ---

// accountPage handles GET /account.
func (r *Router) accountPage(w http.ResponseWriter, req *http.Request) {
	userID, sessionToken, ok := r.requireWebSession(w, req)
	if !ok {
		return
	}
	email, err := r.authService.UserEmail(userID)
	if err != nil {
		log.Printf("account page email: %v", err)
		writePage(w, http.StatusInternalServerError, "MySync — error", errorBody("Something went wrong loading your account."))
		return
	}
	devices, err := r.getDevicesForUser(userID)
	if err != nil {
		log.Printf("account page devices: %v", err)
		writePage(w, http.StatusInternalServerError, "MySync — error", errorBody("Something went wrong loading your devices."))
		return
	}
	_, nodes, err := r.loadBookmarkTree(userID)
	if err != nil {
		log.Printf("account page bookmarks: %v", err)
		writePage(w, http.StatusInternalServerError, "MySync — error", errorBody("Something went wrong loading your bookmarks."))
		return
	}
	runs, err := r.listDedupeRuns(userID)
	if err != nil {
		log.Printf("account page dedupe runs: %v", err)
		runs = nil // the rest of the page still works
	}
	plan := planDedupe(nodes)
	csrf := sessionCSRFToken(sessionToken)

	folders, bookmarks := 0, 0
	for _, n := range nodes {
		if nodeURL(n) != "" {
			bookmarks++
		} else {
			folders++
		}
	}

	var b strings.Builder
	b.WriteString(`<h1>Your account</h1>`)
	b.WriteString(noticeHTML(req.URL.Query().Get("msg")))
	fmt.Fprintf(&b, `<p class="tagline">Signed in as <strong>%s</strong></p>`, html.EscapeString(email))

	b.WriteString(`<h2>Devices</h2>`)
	if len(devices) == 0 {
		b.WriteString(`<p class="note">No paired devices. Pair a browser from the MySync extension.</p>`)
	}
	for _, d := range devices {
		fmt.Fprintf(&b, `<div class="row"><div><strong>%s</strong><br>`+
			`<span class="note">%s · last seen %s</span></div>`+
			`<form method="post" action="/account/devices/%s/revoke">`+
			`<input type="hidden" name="csrf" value="%s">`+
			`<button class="btn danger small" type="submit">Revoke</button></form></div>`,
			html.EscapeString(d.DeviceName),
			html.EscapeString(d.Browser),
			html.EscapeString(d.LastSeenAt.UTC().Format("2 Jan 2006, 15:04 UTC")),
			html.EscapeString(d.ID), html.EscapeString(csrf))
	}

	b.WriteString(`<h2>Bookmarks</h2>`)
	fmt.Fprintf(&b, `<p class="note">%d nodes · %d folders · %d bookmarks</p>`,
		len(nodes), folders, bookmarks)

	b.WriteString(`<h2 id="duplicates">Duplicate bookmarks</h2>`)
	switch {
	case plan.NeedsExtraConfirm:
		fmt.Fprintf(&b, `<p class="note"><strong>%d exact duplicates</strong> — more than `+
			`half of your tree (%d nodes, leaving %d). That is what repeated `+
			`duplication over time looks like. Review the groups and confirm `+
			`explicitly to clean up.</p>`+
			`<div class="actions"><a class="btn" href="/account/dedupe">Review duplicates</a></div>`,
			len(plan.RemovedNodes), plan.TotalNodes,
			plan.TotalNodes-len(plan.RemovedNodes))
	case len(plan.RemovedNodes) > 0:
		fmt.Fprintf(&b, `<p class="note"><strong>%d exact duplicates</strong> can be removed `+
			`safely, and %d URLs appear in different folders or under different `+
			`titles, where you choose which copy to keep.</p>`+
			`<div class="actions"><a class="btn" href="/account/dedupe">Review duplicates</a></div>`,
			len(plan.RemovedNodes), len(plan.TierB))
	case len(plan.TierB) > 0:
		fmt.Fprintf(&b, `<p class="note">No exact duplicates. %d URLs appear more than once `+
			`in different folders or under different titles — `+
			`<a href="/account/dedupe">choose which copies to keep</a>.</p>`, len(plan.TierB))
	default:
		b.WriteString(`<p class="note">No duplicates found.</p>`)
	}

	if len(runs) > 0 {
		b.WriteString(`<h2>Dedupe backups</h2>`)
		b.WriteString(`<p class="note">Everything a dedupe run removed, as JSON. ` +
			`Restore puts a run's nodes back exactly as they were. ` +
			`If repeated dedupe runs removed too much, restore all backups ` +
			`to bring everything back, then review duplicates once.</p>` +
			`<form method="post" action="/account/dedupe/restore-all" class="actions">` +
			`<input type="hidden" name="csrf" value="` + html.EscapeString(csrf) + `">` +
			`<button class="btn" type="submit">Restore ALL dedupe backups</button></form>` +
			`<form method="post" action="/account/dedupe/restore-upload" enctype="multipart/form-data" class="actions">` +
			`<input type="hidden" name="csrf" value="` + html.EscapeString(csrf) + `">` +
			`<input type="file" name="backup" accept="application/json,.json" required>` +
			`<button class="btn secondary" type="submit">Restore from backup file</button></form>`)
		for _, run := range runs {
			fmt.Fprintf(&b, `<div class="row"><div><strong>%s</strong><br>`+
				`<span class="note">%d nodes removed</span></div>`+
				`<a class="btn secondary small" href="/account/dedupe/runs/%s/download">Download JSON</a>`+
				`<form method="post" action="/account/dedupe/runs/%s/restore">`+
				`<input type="hidden" name="csrf" value="%s">`+
				`<button class="btn small" type="submit">Restore</button></form></div>`,
				html.EscapeString(run.CreatedAt.UTC().Format("2 Jan 2006, 15:04 UTC")),
				run.RemovedCount, html.EscapeString(run.ID), html.EscapeString(run.ID), html.EscapeString(csrf))
		}
	}

	fmt.Fprintf(&b, `<form method="post" action="/account/logout" class="actions signout">`+
		`<input type="hidden" name="csrf" value="%s">`+
		`<button class="btn secondary" type="submit">Sign out</button></form>`+
		`<div class="footer">MySync by ABSONS Technologies</div>`, html.EscapeString(csrf))
	writeWidePage(w, http.StatusOK, "MySync — your account", b.String())
}

// accountRevokeDevice handles POST /account/devices/{id}/revoke.
func (r *Router) accountRevokeDevice(w http.ResponseWriter, req *http.Request) {
	userID, sessionToken, ok := r.requireWebSession(w, req)
	if !ok {
		return
	}
	if !checkSessionCSRF(req, sessionToken) {
		writePage(w, http.StatusForbidden, "MySync — forbidden", errorBody("Your session form expired. Go back and try again."))
		return
	}
	targetID := mux.Vars(req)["id"]
	if err := r.authService.RevokeDevice(targetID, userID); err != nil {
		if err == sql.ErrNoRows {
			writePage(w, http.StatusNotFound, "MySync — not found", errorBody("That device does not exist on your account."))
			return
		}
		log.Printf("account revoke device: %v", err)
		writePage(w, http.StatusInternalServerError, "MySync — error", errorBody("Something went wrong revoking that device."))
		return
	}
	// Same realtime signal as DELETE /devices/{id}: the revoked browser
	// drops its stream and returns to the setup screen immediately.
	r.notifyUser(userID, fmt.Sprintf(`{"type":"device_revoked","device_id":%q}`, targetID))
	http.Redirect(w, req, "/account?msg=device-revoked", http.StatusSeeOther)
}
