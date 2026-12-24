# MySync

> Sync tabs, bookmarks, and browsing history across Chrome and Firefox with a
> server you control.

[![License: AGPL v3](https://img.shields.io/badge/License-AGPL_v3-blue.svg)](https://www.gnu.org/licenses/agpl-3.0)
[![Go Version](https://img.shields.io/badge/Go-1.25+-blue.svg)](https://golang.org)
[![Node Version](https://img.shields.io/badge/Node-20+-green.svg)](https://nodejs.org)
[![Docker](https://img.shields.io/badge/Docker-Ready-blue.svg)](https://www.docker.com/)

MySync is a **Manifest V3** browser extension (Chrome + Firefox) and a small
**Go server** with an embedded SQLite database. The extension is published on
the Chrome Web Store and Firefox Add-ons (AMO); the server is self-hosted —
you run it on your own machine/VPS, or use an instance someone you trust
operates. There is no MySync cloud account and no third-party sync service:
the extension only ever talks to the server URL you configure.

**Status:** in daily use and published in both stores. Current extension
version is 1.3.0 (see [docs/CHANGELOG.md](docs/CHANGELOG.md)); server and extension
share unified `vX.Y.Z` release tags. Data formats are stable within a major
version; the server migrates its SQLite schema additively on startup.

| Component | Supported |
|---|---|
| Chrome / Chromium | 116+ (manifest minimum) |
| Firefox | 140+ (manifest minimum; Firefox for Android 142+) |
| Server | Go 1.25+ build, or the Docker image (no CGO/gcc needed) |
| Node.js | 20+, only for extension packaging/tests — not needed to run the server or load the extension unpacked |

## Table of Contents

- [Features](#features)
- [Quick Start](#quick-start)
- [Pairing Methods](#pairing-methods)
- [Configuration Reference](#configuration-reference)
- [Production Deployment](#production-deployment)
- [Backup, Restore, and Upgrade](#backup-restore-and-upgrade)
- [Security Model](#security-model)
- [Running the Tests](#running-the-tests)
- [Packaging for Release](#packaging-for-release)
- [Troubleshooting](#troubleshooting)
- [Credits](#credits)
- [License](#license)

## Features

- **Tabs, bookmarks, and history sync** across Chrome and Firefox devices on
  the same account.
- **Real-time updates** — WebSocket (Chrome, via an offscreen document) or
  Server-Sent Events (Firefox), with periodic polling as a fallback. Changes
  on one device nudge the others to sync within seconds.
- **Bookmark three-way merge** — conflicts settle per node against the last
  synced tree (add/add, delete-vs-edit, move, rename), with bulk-delete
  guards and a 30-day trash for sync-initiated deletions. Firefox's Bookmarks
  Menu round-trips through Chrome via slot tagging.
- **Device management** — list, rename, and revoke devices from the options
  page; revocation disconnects the device in real time.
- **Send link to device** — right-click a link/page ("Send to device") or
  use the popup to queue it for one of your other paired devices. It is
  stored on your server for that device only until delivered (7-day
  expiry), arrives in real time when connected, and shows as a
  notification to click — or opens automatically if you enable that in
  options (off by default).
- **Pairing without email** — CLI invite token for the first device, then
  6-digit pairing codes generated from an already-paired device. Email
  magic-link is available when the server has SMTP configured.
- **Token rotation** — device tokens (~10-year default, `TOKEN_TTL`)
  refresh automatically before expiry; rotation revokes the old token,
  and an expired-but-not-revoked token heals on next use instead of
  silently unpairing an idle browser.
- **Privacy guards** — incognito/private tabs never sync; only http/https
  pages sync; favicons are never fetched from a third-party service; the
  extension requests host permission for exactly your server's origin at
  pairing time, not for all websites.
- **Quotas and rate limiting** — per-user storage cap and per-device /
  per-IP request limits to keep a public instance from being abused.

## Quick Start

Local testing in a few minutes. You need Go 1.25+ (server) and Chrome 116+
or Firefox 140+ (extension). Node is not required for this path.

### 1. Configure and run the server

```bash
git clone https://github.com/absonsnet/mysync.git
cd mysync
cp .env.example .env
```

Edit `.env` for local testing — set a real secret and turn on dev mode so
magic-link pairing works without SMTP:

```ini
JWT_SECRET=replace-with-at-least-32-random-characters
DEV_MODE=true
```

`DEV_MODE=true` is **local development only**: it makes
`/auth/magic-link` pair a device for any email with no verification. Never
enable it on a server other people can reach.

Build and run:

```bash
cd server
CGO_ENABLED=0 go build -o mysync-server ./cmd
./mysync-server serve
```

On first boot (empty database) the server prints a one-time **bootstrap
invite token** in its startup banner. Copy it — it pairs your first browser
without email. (If devices already exist, no token is printed; mint one any
time with `./mysync-server invite --email you@example.com --ttl 24h`.)

Verify the server is up:

```bash
curl http://localhost:8787/healthz
# {"server_epoch":"...","status":"ok","version":"..."}
```

On Windows, `.\run-server.ps1` from the repo root is an alternative launcher.

### 2. Load the extension

The `extension/` folder is a loadable unpacked extension — no build step.

**Chrome / Edge / Brave:** `extension/manifest.json` is the Chrome manifest.
Open `chrome://extensions`, enable **Developer mode**, choose **Load
unpacked**, and select the `extension/` folder.

**Firefox:** the Firefox manifest is `extension/manifest.firefox.json`. For a
temporary install, open `about:debugging#/runtime/this-firefox`, choose
**Load Temporary Add-on…**, and select `extension/manifest.firefox.json`.
(Temporary add-ons are removed when Firefox restarts; for daily use install
the published AMO build or a signed package.)

### 3. Pair the browser

Extension icon → **Open Settings** → **Setup** tab. Enter your server URL
(`http://localhost:8787` for the local server above), then use one of:

- **Invite token** — paste the bootstrap token from the server banner.
- **Pair by email** — with `DEV_MODE=true`, any email pairs instantly
  (local testing only).
- **Pairing code** — for additional browsers once one is paired (below).

When you pair, the browser asks for permission to access exactly that
server's origin. Grant it; without it the extension may still work if the
server's CORS policy allows the extension origin, but the grant is the
reliable path.

## Pairing Methods

| Method | Best for | How it works |
|---|---|---|
| **Invite token (CLI)** | First device; no SMTP needed | Server operator runs `mysync-server invite --email you@example.com [--ttl 24h]`; the single-use token is pasted into the extension. The first-boot banner prints one automatically for `BOOTSTRAP_EMAIL`. |
| **Pairing code** | Adding a browser when one is already paired | On the paired device: Setup → **Generate code (on this device)**. On the new browser: enter the 6-digit code and **Register with code**. Codes expire in 15 minutes, generating a new one revokes the previous, and redemption attempts are rate-limited. Codes can only be generated by an authenticated, already-paired device for its own account. |
| **Email magic-link** | Hosted/public instances with SMTP | Enter your email; the server mails a single-use token (15-minute expiry) to paste into the extension. Opening the emailed link shows the token — it does not consume it. If SMTP is unset or still holds the `.env.example` placeholder values, the endpoint fails closed with `503` and returns no token; use an invite or pairing code instead. |
| **Dev-mode magic-link** | Local testing only | `DEV_MODE=true` returns the token inline. Never on a public server. |

## Configuration Reference

All settings are environment variables; the server reads `.env` (then
`../.env`) at startup. See [`.env.example`](.env.example) for the annotated
template.

| Variable | Default | Purpose |
|---|---|---|
| `SERVER_ADDRESS` | `:8787` | Listen address. Bind `127.0.0.1:8787` when a reverse proxy fronts it. |
| `DATABASE_URL` | `./data/mysync.db` | SQLite database file path (SQLite only; no PostgreSQL support). |
| `JWT_SECRET` | *(required)* | Signs device tokens. 32+ characters recommended; under 32 logs a startup warning, under 16 refuses to start. Rotating it unpairs every device. |
| `DOMAIN` | *(empty)* | Public hostname used in emailed sign-in links, e.g. `mysync.example.com`. **Required when SMTP is enabled** — without it credential email fails closed (`503`) rather than trusting the request `Host` header. |
| `BOOTSTRAP_EMAIL` | `admin@localhost` | Identity attached to the first-boot bootstrap invite. |
| `ALLOWED_ORIGINS` | *(empty)* | Extra CORS origins (comma-separated). Browser-extension origins (`chrome-extension://`, `moz-extension://`) are always allowed, so the extension needs nothing listed. Empty does **not** mean allow-all; a literal `*` is ignored outside dev mode with a startup warning. |
| `DEV_MODE` | `false` | **Local only.** Magic-link pairs any email instantly. Never enable publicly. |
| `TRUST_PROXY` | `false` | Set `true` only behind a reverse proxy that appends `X-Forwarded-For` (see [docs/self-hosting.md](docs/self-hosting.md)) and where the server port is not directly reachable. Used for rate-limit client IPs and the localhost-only `/metrics` gate. |
| `QUOTA_LIMIT_MB` | `100` | Per-user storage cap for synced history data. |
| `TOKEN_TTL` | `87600h` (~10 years) | Device token lifetime (Go duration). The extension rotates before expiry and heals an expired-but-not-revoked token; shorten only if you accept idle browsers needing that heal path. |
| `MAX_BODY_BYTES` | `2097152` (2 MiB) | Largest accepted request body; larger uploads get `413`. Keep nginx `client_max_body_size` aligned. |
| `RATE_LIMIT_PER_MINUTE` | `120` | Per-device cap on authenticated endpoints. Unauthenticated auth endpoints have their own fixed per-IP/per-email limits. |
| `SMTP_HOST` / `SMTP_PORT` / `SMTP_USERNAME` / `SMTP_PASSWORD` / `SMTP_FROM` | port `587`, from `noreply@localhost` | Only needed for email magic-link. Placeholder values from `.env.example` are detected and treated as "not configured" (magic-link fails closed with `503`). |

## Production Deployment

The server speaks plain HTTP and expects TLS to be terminated in front of
it. Do not expose the plaintext port publicly: synced tabs/bookmarks/history
and device tokens would cross the network readable.

**Docker Compose** (binds `127.0.0.1:8787` only, data in the `mysync-data`
volume):

```bash
cp .env.example .env   # set a real JWT_SECRET, DOMAIN, SMTP if wanted,
                       # TRUST_PROXY=true behind nginx, DEV_MODE unset/false
docker compose up -d --build
curl http://127.0.0.1:8787/healthz
```

**Reverse proxy:** [docs/self-hosting.md](docs/self-hosting.md) has a
complete nginx sample — TLS, `X-Forwarded-For` append, WebSocket/SSE
upgrade headers with buffering off on `/realtime/`, and `/metrics` never
proxied.
Adjust `server_name` and certificate paths, set `TRUST_PROXY=true` and
`DOMAIN=` in the server env, and keep the server bound to localhost.

**Bare binary:** `make server` (or `make server-all` for release platforms)
produces a static `CGO_ENABLED=0` binary; run it under systemd/your process
manager with the env above and `SERVER_ADDRESS=127.0.0.1:8787`.

Checklist before opening it to other people:

- `DEV_MODE` unset/false, `JWT_SECRET` 32+ random characters.
- `ALLOWED_ORIGINS` empty (or exact origins only) — remove any legacy `*`.
- SMTP really configured if you offer email pairing; otherwise users pair
  by invite/pairing code.
- Backups scheduled (next section) and the database volume/directory
  included in them.

## Backup, Restore, and Upgrade

The whole state is one SQLite database (plus its `-wal`/`-shm` files while
running). Use the built-in backup, which uses SQLite `VACUUM INTO` and is
safe against a running server:

```bash
./mysync-server backup                  # mysync-backup-<timestamp>.db in cwd
./mysync-server backup --out /path/to/backup.db
```

In Docker, run it inside the container or snapshot the `mysync-data`
volume; do not copy just `mysync.db` from a live server — recent writes may
live only in `mysync.db-wal`.

**Restore:** stop the server, replace the database file with the backup,
delete any `mysync.db-wal` / `mysync.db-shm` beside it, start the server.

**Upgrade:** take a backup first, then pull/rebuild/restart
(`docker compose up -d --build`, or replace the binary). Schema migrations
are additive and idempotent and run on startup; `mysync-server migrate up`
applies them explicitly and `migrate status` reports the database path.
Server upgrades are backward-compatible with the published extension —
deploy the server first, then update extensions (see
[docs/release-checklist.md](docs/release-checklist.md)).

## Security Model

Read this before trusting an instance with your browsing data.

- **The server stores synced data in plaintext.** Tab URLs/titles/favicons,
  bookmark trees, and history visits live readable in the SQLite database.
  Whoever operates the server — you, if self-hosted; the instance operator
  otherwise — can read them. There is no end-to-end encryption. Only pair
  with a server whose operator you trust with your browsing history, and
  protect the database file/backups accordingly. See
  [docs/PRIVACY.md](docs/PRIVACY.md).
- **Transport:** TLS is required in production and is terminated at your
  reverse proxy; the server itself is HTTP-only and must stay bound to
  localhost/private interfaces.
- **Accounts and pairing:** an account is identified by email. First-device
  pairing needs an invite token (operator-minted), a magic-link token sent
  to that email (SMTP required; fails closed otherwise), or — for later
  devices — a short-lived pairing code generated by an already-paired
  device. All single-use tokens are stored hashed, expire, and are consumed
  atomically; minting a new one revokes the previous.
- **Device tokens** are JWTs (~10-year default) whose hashes are stored
  server-side, so revocation takes effect immediately. A device token can
  read and write that account's synced tabs/bookmarks/history and manage
  its devices — treat a paired browser profile as a credential. Tokens
  rotate automatically before expiry; the extension stores the token in
  extension-local storage and only sends it to your configured server.
- **Abuse controls:** per-IP/per-email rate limits on unauthenticated auth
  endpoints, pairing-code redemption caps, per-device rate limits, request
  size caps, per-user quota, CORS limited to extension origins plus any
  exact origins you list, and `/metrics` restricted to localhost.
- **What never syncs:** incognito/private-window tabs, and any non-http(s)
  page (browser-internal pages, `file:`, `data:`, extension pages, …).

## Running the Tests

```bash
make test        # Go tests + extension jest (npm ci first run)
make lint        # go vet + gofmt check + version check + addons-linter
cd server && go test ./... -count=1
cd extension && npm ci && npm test
cd extension && npm run test:coverage
```

## Packaging for Release

```bash
make extension-package   # dist/mysync-chrome-<version>.zip + mysync-firefox-<version>.zip
make extension-source    # dist/mysync-source-<version>.zip (AMO source submission)
make release             # tests + zips + server binaries + SHA256SUMS in dist/
```

`extension/package.json` is the single version source of truth;
`npm run version:sync` writes it into all manifests and the lockfile, and CI
fails on drift. Chrome and Firefox build into separate
`extension/dist-chrome/` and `extension/dist-firefox/` directories, and the
packaging target verifies each zip contains the right browser's manifest at
the right version. See [docs/BUILDING.md](docs/BUILDING.md), [docs/RELEASING.md](docs/RELEASING.md),
and the store checklists in [docs/](docs/).

## Troubleshooting

- **Pairing code generation returns 401.** Generating a code requires an
  already-paired device. Extension 1.2.0 did not send its device token for
  this request, so against a current server it cannot generate codes —
  update the extension to 1.3.0+, or pair the new browser with an invite
  token / magic link. Redeeming a code works on old versions.
- **Magic link returns 503.** SMTP is unset or still holds `.env.example`
  placeholder values, and the server fails closed rather than returning the
  token. Configure real SMTP, or pair by invite/pairing code. (Locally,
  `DEV_MODE=true` bypasses email — never on a public server.)
- **Sync works but is not real-time.** Polling is carrying it; the
  WebSocket/SSE path is blocked. Behind nginx, `/realtime/` needs the
  upgrade headers and `proxy_buffering off` from
  the nginx example in [docs/self-hosting.md](docs/self-hosting.md). Check the extension options page status and
  the server log for realtime connection entries.
- **CORS errors in the extension console.** Leave `ALLOWED_ORIGINS` empty —
  extension origins are always allowed. A legacy `*` is ignored in
  production (startup warning in the log). Also grant the exact-origin host
  permission when the browser prompts at pairing.
- **Everyone shares one rate-limit bucket / `/metrics` reachable or
  unreachable unexpectedly.** `TRUST_PROXY` mismatch: set it `true` only
  when nginx appends `X-Forwarded-For` and the server port is not directly
  reachable; otherwise leave it `false`.
- **Tabs from one device look frozen.** Check that device's clock — large
  clock skew makes its events look stale. The server tolerates modest skew;
  fix the system time and sync again.
- **413 on upload.** Raise `MAX_BODY_BYTES` and nginx
  `client_max_body_size` together.
- **Lost all devices / locked out.** On the server:
  `mysync-server unpair-all` (asks first) revokes every device; restart and
  the banner prints a fresh bootstrap invite. Synced data is kept.

## Credits

MySync was originally forked from
[keepsync](https://github.com/lachlanallison/keepsync) by
[Lachlan Allison](https://github.com/lachlanallison) and has since been
heavily modified, rebranded, and extended. Thanks to Lachlan for the
starting point. Third-party license notices are in
[THIRD-PARTY-LICENSES.txt](THIRD-PARTY-LICENSES.txt).

## License

AGPL-3.0 — see [LICENSE](LICENSE). Privacy policy: [docs/PRIVACY.md](docs/PRIVACY.md).

**Questions?** Open an issue at
<https://github.com/absonsnet/mysync/issues> or write to
absons.net@gmail.com.
