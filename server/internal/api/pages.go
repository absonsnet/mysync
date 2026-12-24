package api

import (
	_ "embed"
	"encoding/base64"
	"fmt"
	"html"
	"net/http"
	"strings"
)

// Human-facing pages. The server is an API first; these exist so a person
// who opens the server URL in a browser (a new user verifying the address,
// a store reviewer, the operator) lands somewhere branded and explanatory
// instead of a bare 404. Everything is inline — no external assets, no CDN,
// no trackers — matching the project's privacy stance. The only scripts are
// the copy button on the sign-in page and the dedupe page's bulk
// keep-first button, and both pages work without them.

// The real MySync icon (blue folder, white sync arrows), embedded from
// the same PNG the extension ships — keep server/internal/api/icon-128.png
// in sync with extension/icons/icon-128.png.
//
//go:embed icon-128.png
var iconPNG []byte

var iconDataURI = "data:image/png;base64," + base64.StdEncoding.EncodeToString(iconPNG)

var logoSVG = `<img src="` + iconDataURI + `" width="56" height="56" alt="MySync icon">`

var faviconDataURI = iconDataURI

const pageCSS = `
:root{--bg:#f4f6f9;--card:#fff;--text:#1a2332;--muted:#5b6b7f;--accent:#4a90d9;--accent-dark:#3573b8;--border:#dde4ec;--ok:#1f9d63;--danger:#c0392b;--warn-bg:#fdf3e3;--warn-text:#7a5410}
@media (prefers-color-scheme:dark){:root{--bg:#0f141c;--card:#182030;--text:#e8eef6;--muted:#9db0c6;--accent:#5ea3e4;--accent-dark:#4a90d9;--border:#2a3850;--ok:#2fbf82;--danger:#e0655a;--warn-bg:#3a2f16;--warn-text:#f0cd8a}}
*{box-sizing:border-box}
body{margin:0;min-height:100vh;display:flex;align-items:center;justify-content:center;background:var(--bg);color:var(--text);font-family:system-ui,-apple-system,"Segoe UI",Roboto,sans-serif;padding:1.25rem;line-height:1.55}
.card{background:var(--card);border:1px solid var(--border);border-radius:16px;box-shadow:0 10px 34px rgba(16,32,56,.10);max-width:30rem;width:100%;padding:2.25rem 2rem;text-align:center}
.logo{display:flex;justify-content:center;margin-bottom:1rem}
h1{font-size:1.55rem;margin:0 0 .4rem;letter-spacing:-.01em}
.tagline{color:var(--muted);margin:0 0 1.4rem}
.status{display:inline-flex;align-items:center;gap:.45rem;background:var(--bg);border:1px solid var(--border);border-radius:999px;padding:.32rem .85rem;font-size:.86rem;color:var(--muted);margin-bottom:1.5rem}
.dot{width:.55rem;height:.55rem;border-radius:50%;background:var(--ok);flex:none}
.actions{display:flex;flex-direction:column;gap:.65rem;margin-bottom:1.4rem}
.btn{display:block;padding:.72rem 1rem;border-radius:10px;background:var(--accent);color:#fff;text-decoration:none;font-weight:600;border:0;font-size:1rem;cursor:pointer;width:100%}
.btn:hover{background:var(--accent-dark)}
.btn.secondary{background:transparent;color:var(--accent);border:1px solid var(--border)}
.btn.secondary:hover{border-color:var(--accent)}
.links{font-size:.9rem;color:var(--muted)}
.links a{color:var(--accent);text-decoration:none}
.links a:hover{text-decoration:underline}
.tokenrow{display:flex;gap:.5rem;margin:1.1rem 0 .6rem}
.tokenrow input{flex:1;min-width:0;padding:.68rem .75rem;border:1px solid var(--border);border-radius:10px;background:var(--bg);color:var(--text);font-family:ui-monospace,SFMono-Regular,Menlo,Consolas,monospace;font-size:.92rem}
.tokenrow button{flex:none;width:auto;padding:.68rem 1.05rem}
.note{color:var(--muted);font-size:.9rem;margin:.35rem 0 0}
.footer{margin-top:1.6rem;padding-top:1.1rem;border-top:1px solid var(--border);font-size:.83rem;color:var(--muted)}
.footer a{color:var(--muted)}
.card.wide{max-width:44rem;text-align:left}
.card.wide h1{text-align:center}
.card.wide .tagline{text-align:center}
h2{font-size:1.08rem;margin:1.6rem 0 .55rem}
.row{display:flex;align-items:center;justify-content:space-between;gap:1rem;padding:.65rem 0;border-bottom:1px solid var(--border)}
.row:last-of-type{border-bottom:0}
.btn.small{width:auto;padding:.45rem .9rem;font-size:.92rem;flex:none}
.btn.danger{background:transparent;color:var(--danger);border:1px solid var(--border)}
.btn.danger:hover{border-color:var(--danger);background:transparent}
.field{display:block;text-align:left;font-weight:600;font-size:.92rem}
.field input{display:block;width:100%;margin-top:.35rem;padding:.68rem .75rem;border:1px solid var(--border);border-radius:10px;background:var(--bg);color:var(--text);font-size:1rem;font-weight:400}
.alert{background:var(--warn-bg);color:var(--warn-text);border:1px solid var(--border);border-radius:10px;padding:.8rem 1rem;margin:0 0 1.2rem;font-size:.94rem}
.alert.ok{background:var(--bg);color:var(--text)}
.mono{font-family:ui-monospace,SFMono-Regular,Menlo,Consolas,monospace;font-size:.86rem;word-break:break-all}
.signout{margin-top:1.8rem}
.choice{display:block;padding:.3rem 0 .3rem 1.5rem;text-indent:-1.5rem;cursor:pointer}
.choice input{margin:0 .45rem 0 .1rem}
body{background:linear-gradient(180deg,var(--bg),var(--card) 140%)}
.card{box-shadow:0 18px 44px rgba(16,32,56,.14)}
.btn{transition:background .15s,border-color .15s,transform .05s}
.btn:active{transform:translateY(1px)}
.btn:focus-visible,a:focus-visible,input:focus-visible{outline:2px solid var(--accent);outline-offset:2px}
.alert{border-left:4px solid var(--warn-text)}
.alert.ok{border-left-color:var(--ok)}
h2{padding-bottom:.35rem;border-bottom:1px solid var(--border)}
.row:hover{background:var(--bg)}
.choice{border:1px solid var(--border);border-radius:10px;padding:.55rem .8rem .55rem 2.2rem;margin:.4rem 0;background:var(--bg)}
.choice:hover{border-color:var(--accent)}
@media (max-width:34rem){body{padding:.75rem}.card{padding:1.5rem 1.1rem}.row{flex-direction:column;align-items:flex-start;gap:.45rem}.tokenrow{flex-direction:column}.tokenrow button{width:100%}}
@media (prefers-reduced-motion:reduce){*{transition:none!important}}
`

func writePage(w http.ResponseWriter, status int, title, body string) {
	writePageCard(w, status, title, body, "card")
}

// writeWidePage is writePage with the wider, left-aligned card the
// account and dedupe pages need for device/duplicate lists.
func writeWidePage(w http.ResponseWriter, status int, title, body string) {
	writePageCard(w, status, title, body, "card wide")
}

func writePageCard(w http.ResponseWriter, status int, title, body, cardClass string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; img-src data:; base-uri 'none'; form-action 'self'")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.WriteHeader(status)
	fmt.Fprintf(w, `<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>%s</title>
<link rel="icon" href="%s">
<style>%s</style>
</head>
<body>
<main class="%s">
<div class="logo">%s</div>
%s
</main>
</body>
</html>`, html.EscapeString(title), faviconDataURI, pageCSS, cardClass, logoSVG, body)
}

func displayVersion() string {
	v := Version
	if len(v) > 0 && v[0] >= '0' && v[0] <= '9' {
		v = "v" + v
	}
	return v
}

// landingPage handles GET / — the human front door of a sync server.
func (r *Router) landingPage(w http.ResponseWriter, req *http.Request) {
	accountAction := `<a class="btn secondary" href="/login">Sign in to your account</a>`
	if r.webSessionUser(req) != "" {
		accountAction = `<a class="btn secondary" href="/account">Your account</a>`
	}
	body := fmt.Sprintf(`
<h1>MySync</h1>
<p class="tagline">Cross-browser sync for tabs, bookmarks and history.<br>
This address is a sync server — the extension does the syncing.</p>
<div><span class="status"><span class="dot"></span>Server online · %s</span></div>
<div class="actions">
<a class="btn" href="https://chromewebstore.google.com/detail/mysync/madkfoojcgjaiblgnleeepodmoaofldh">Get the Chrome extension</a>
<a class="btn secondary" href="https://addons.mozilla.org/en-US/firefox/addon/mysync/">Get the Firefox add-on</a>
%s
</div>
<p class="links">Already installed? Open the extension, set the server URL to
<strong>%s</strong> and pair this browser.</p>
<div class="footer">Open source (AGPL) · <a href="https://github.com/absonsnet/mysync">GitHub</a> ·
<a href="https://github.com/absonsnet/mysync/blob/main/docs/self-hosting.md">Self-host your own</a> ·
<a href="https://github.com/absonsnet/mysync/blob/main/docs/PRIVACY.md">Privacy</a><br>
by ABSONS Technologies</div>`,
		html.EscapeString(displayVersion()), accountAction,
		html.EscapeString(serverOrigin(req)))
	writePage(w, http.StatusOK, "MySync — sync server", body)
}

// serverOrigin reconstructs the public origin the visitor used, so the
// landing page can show the exact URL to paste into the extension. Only
// scheme + host are reflected, both escaped by the caller.
func serverOrigin(req *http.Request) string {
	scheme := "https"
	if req.TLS == nil && !strings.EqualFold(req.Header.Get("X-Forwarded-Proto"), "https") {
		scheme = "http"
	}
	host := req.Host
	if host == "" {
		host = "this server"
	}
	return scheme + "://" + host
}

// notFoundPage serves browsers a branded 404 while API clients keep JSON.
func (r *Router) notFoundPage(w http.ResponseWriter, req *http.Request) {
	if !strings.Contains(req.Header.Get("Accept"), "text/html") {
		writeError(w, "Not found", http.StatusNotFound)
		return
	}
	body := `
<h1>Page not found</h1>
<p class="tagline">This is a MySync sync server. The address you opened
doesn't exist here — syncing happens through the extension.</p>
<div class="actions"><a class="btn" href="/">Go to the MySync server page</a></div>
<div class="footer">by ABSONS Technologies</div>`
	writePage(w, http.StatusNotFound, "MySync — page not found", body)
}
