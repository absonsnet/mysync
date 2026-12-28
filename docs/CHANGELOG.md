# Changelog

All notable changes to MySync. Extension and server versions are managed
separately (plain semver each; `ext-vX.Y.Z` / `server-vX.Y.Z` tags — see
[RELEASING.md](RELEASING.md)). Format loosely follows Keep a
Changelog.

## [Unreleased]

## [Extension 1.5.8] — 2026-12-28

- Live tabs upload again after a purge/reset. A device that
  learned of the purge through the bookmark pull/409 path only reset
  storage, so the in-memory unchanged-tabs signature survived and
  automatic syncs skipped the snapshot upload while the server held
  none of its tabs (other devices kept showing 0 tabs). Resets now
  persist a pending-snapshot flag that forces the next sync to upload
  regardless of signature, cleared only after the upload lands; the
  bookmark purge path also clears in-memory tab state. Sync parts
  (queued events, snapshot, remote pull, history, bookmarks) are now
  failure-isolated with honest partial status, the snapshot 409 retry
  uses the conflict body's server version instead of guessing from an
  incremental pull, realtime tab changes bypass the remote-pull
  throttle, and manual sync reports the uploaded tab count.

## [Extension 1.5.7] — 2026-12-28

- Empty bookmark folder cleanup: Settings → Bookmarks gains
  "Automatically remove empty bookmark folders" (off by default) and a
  "Remove empty folders now" button with a count/path preview and
  confirmation. Automatic cleanup runs after a clean bookmark sync
  apply and shortly after a local delete/move empties a folder,
  cascading upward; root folders are never removed, folders created in
  the last 10 minutes (or emptied in the last minute) are left alone,
  and removed folder structure is captured into the 30-day bookmark
  trash. Deletions sync like any other bookmark change, including
  folder-only deletions larger than the subset-push guard would
  otherwise allow; a folder another device has since filled keeps its
  new contents. This matches the server dedupe page, which already
  removes folders its own removals empty.

## [Extension 1.5.6] — 2026-12-28

- Purge ("Delete all synced data on server") now gives a real clean
  slate. Before, local bookmarks remained (by design) but the dialog
  never said so, and any later bookmark edit — or an offline device's
  next push — re-uploaded the whole pre-purge tree, silently undoing
  the deletion. Now clients detach their pre-purge local bookmarks
  (they stay in the browser, unsynced; only bookmarks created or
  imported after the purge sync), offline devices learn the purge on
  their next pull instead of merging or parking a conflict, and the
  dialog states exactly what is deleted — including dedupe backups —
  with an explicit opt-in checkbox to also delete this browser's
  local bookmarks, captured into the 30-day bookmark trash first.

## [Server 1.5.6] — 2026-12-28

- Purge records the purge version; pushes based before the purge are
  refused with `409 data_purged` instead of being merged, and
  `GET /bookmarks` carries `purged_version` so offline devices learn
  the purge on pull. A purged tree can no longer be resurrected by a
  stale device.

## [Extension 1.5.5] — 2026-12-27

- Fixed a dedupe over-deletion loop: a partially-applied bookmark pull
  (e.g. a create failing on a sparse server position) marked the
  profile dirty, so the next sync pushed the incomplete local tree
  first and deleted the survivors server-side; repeated dedupe runs
  then kept finding "more duplicates" as devices reintroduced copies
  under new ids. Partial applies no longer advance the version or
  mark dirty (the next pull retries), a push missing most of the
  merge base is blocked, sweep removal rescues live/unmapped children
  of doomed folders, create/move indexes are clamped, and the server
  strips exact duplicates reintroduced under new ids while an
  identical copy already exists. Cross-folder dedupe now defaults to
  "keep all copies" (applying without choosing removes nothing) and
  gains a keep-first-for-ALL-groups action so the 100-group preview
  cap never forces repeated runs. Dedupe backups are restorable from
  the account page: per-run Restore, Restore ALL backups, or upload a
  downloaded backup JSON.

- Fixed Firefox for Android sync staleness (mobile tabs showing 1–2 days
  old on other devices; manual sync failing with `can't access property
  "getAll", e.windows is undefined`): Firefox for Android has no
  `windows` API, and unguarded access threw both in snapshot capture
  (every sync died before uploading current tabs) and in background
  listener setup (the alarm/message listeners after it never registered,
  so periodic sync alarms fired into the void). Snapshot capture now
  falls back to `tabs.query({})` via one shared helper (background,
  popup, options), window listeners are feature-detected, repeating
  alarms are kept across background restarts instead of being postponed
  by clear+recreate on every cold start, and a waking background syncs
  immediately when tab events are queued or the interval has elapsed.

## [Server 1.5.5] — 2026-12-27

- Server: new `SMTP_TLS` setting (`auto` default, `starttls`,
  `implicit`, `none`). `implicit` speaks TLS from the first byte
  (port-465 style) for mail providers that offer no STARTTLS, which
  previously made email pairing unusable with them; `starttls`
  requires the upgrade and fails if it is not advertised; `none` is
  an explicit plaintext opt-in for trusted local networks (startup
  warning). Certificates are verified against `SMTP_HOST`, and SMTP
  conversations now have dial/total timeouts.
- Dedupe backups are restorable from the account page (per-run
  Restore, Restore ALL backups, upload a downloaded backup JSON),
  cross-folder dedupe defaults to keep-all with a keep-first-for-ALL
  action, and exact duplicates reintroduced under new ids are
  stripped on upload while an identical copy already exists.

## [Extension 1.5.4] — 2026-12-27

- Fixed "server reachable but host permission not granted" for
  self-hosted servers on a custom port (default `:8787` included),
  worst on Firefox: the requested host-permission pattern named the
  port, which Firefox match patterns do not support, so the grant
  could never match — while the server's CORS policy let Test
  connection succeed anyway, masking it. The pattern is now
  scheme+host (any port), the request is made directly in the click
  handler with no awaited pre-check spending the user gesture, Test
  connection no longer reports plain success while access is missing,
  and the Connection tab gains a **Grant server access** recovery
  button. README/self-hosting docs now cover every install method
  (public server, Docker, release binary, from source) and a
  troubleshooting entry for this exact message.

## [Extension 1.5.3] — 2026-12-27

- Fixed the stale red toolbar badge / "Server unreachable" with an
  empty device list while the server was fine: a single transient
  network failure (background wake race, DNS blip, fetch abort on
  suspend) persisted unreachable immediately and only a manual test
  cleared it. Network failures are now damped — the persisted flag
  flips only after consecutive failures spanning a minute (manual
  tests still record their verdict at once, real auth failures are
  never damped) — any successful sync/heartbeat clears the state and
  badge immediately, the badge follows sync-state changes from any
  context, and the popup paints cached devices immediately while it
  revalidates in the background instead of waiting on the probe.
- Popup and options headers no longer put the MySync logo on a blue
  tile; the folder icon (transparent outside the folder shape) now
  sits directly on the neutral header surface.

## [Extension 1.5.2] — 2026-12-25

- Send-to-device now follows Chrome's behaviour: a received link
  opens in a new tab automatically as soon as the target browser is
  online, or when it is next opened if it was offline (queued links
  are fetched on startup, heartbeat, manual sync, refresh, and popup
  open). The Settings toggle now defaults on; turning it off switches
  to a click-to-open notification. Previously the notification was
  the only surface, so a suppressed or auto-dismissed notification
  meant the link was acked and effectively lost — received links now
  also wait in a "Received links" inbox in the popup with a badge
  count until opened or dismissed, the notification stays until acted
  on where the platform allows, and its click target is no longer
  forgotten on system auto-dismiss. A realtime event whose target id
  disagrees with the stored device id now falls back to the pending
  fetch instead of dropping the link.
- Popup result messages (share/sync success and errors) now overlay
  the bottom of the popup as a pill instead of sitting in flow below
  the device list, where seeing them needed a scroll.

## [Extension 1.5.1] — 2026-12-25

- Fixed the options success toast stretching into a full-height dark
  box: two conflicting `.notification` rules (top/right from the base
  stylesheet, bottom/centred from the UI-rebuild layer) applied at
  once. Consolidated into a single bottom-centre pill rule
  (`fit-content` width, capped at `min(90vw, 420px)`), with the
  slide-in animation preserving the centring transform and the JS
  showing it as `flex` to match. Popup toast display made consistent.
- Fixed the popup showing "Server unreachable" / "Health check failed:
  Could not establish connection. Receiving end does not exist." on
  Firefox Android while Settings' test connection passed. That error
  means the suspended background event page did not answer the popup —
  a local wake-up race, not a server verdict. Popup messages to the
  background (health, sync, refresh, status, history) now retry with
  short backoff; if the background still does not wake, the health
  check and refresh fall back to a direct server check from the popup
  (healthz plus an authed call, healing an expired token once), which
  clears any stale unreachable state. Only a real direct failure is
  reported as a server error.

## [MySync 1.5.0] — 2026-12-24

- Extension UI rebuilt to the approved design: blue accent from the
  icon on neutral surfaces, rounded cards, system font, status colours
  only for status. Popup: status pill, primary Sync button with
  last-synced line, always-visible search, device cards with browser
  glyphs and tab-count pills, footer device/queue counts, amber
  re-pair banner. Options: sidebar navigation (Connection, Sync,
  Devices, Bookmarks, Tabs, History, Appearance, Advanced, About)
  with active pill, section cards, switch toggles, key/value rows,
  separated destructive actions. Dark mode mirrors via
  `prefers-color-scheme` (explicit theme choice still honoured).
  All settings, flows and behaviours preserved; store screenshots
  predate this design and will be refreshed in a follow-up.

- Credential email now fails closed when SMTP is enabled but `DOMAIN`
  is unset: device magic links and web sign-in links are refused
  (`503`, no token minted) instead of building the emailed link from
  the request `Host` header, which an attacker can poison. The server
  still starts and sync/pairing/invite paths keep working; set
  `DOMAIN` to the public hostname to enable email sign-in. `DEV_MODE`
  is unaffected (it signs in directly and never emails).
- Fixed a revoked-token error loop: manual sync no longer rotates a
  fresh device token (rotation revoked the old token under the popup/
  options/realtime, whose in-flight calls then failed "revoked" and
  were misattributed to the new pairing). Failures for a superseded
  token are now ignored everywhere; re-pairing then syncing is clean.
- Server audit fixes: optional invite-only registration
  (`REGISTRATION_MODE=invite`, silent for unknown emails), per-account
  device cap (`MAX_DEVICES_PER_USER`, default 50), pairing codes are
  unique across accounts (no cross-account redemption), placeholder
  `JWT_SECRET` refuses to start, startup warning when SMTP is on but
  `DOMAIN` is unset (credential email now fails closed, see above),
  bookmark-tree depth cap with linear-time validation (deep-chain
  freeze), snapshot timestamps clamped like events, shared-link
  pending cap + expired sweep, owner-only DB file permissions,
  realtime double-close race, one-off release-repair workflow removed.
- UX polish: popup status pill/stat tiles/card devices/loading and
  empty states, clearer re-pair guidance in popup and options,
  focus rings and reduced-motion support, server-page card/alert/
  choice styling with responsive stacking.

- Popup tab search now shows its results: while searching, devices
  with matches expand automatically (grouping by device is kept),
  devices without matches are hidden, and every match is shown — the
  "Max tabs per device" cap applies only outside a search. This
  browser's own tabs join the results as a "This device" group
  (clicking one switches to it), matching is multi-word across title
  and URL, matched text is highlighted, an overall matching-tab count
  is shown next to the per-device matched/total counts, and Esc
  clears the search and restores the previous expanded/collapsed
  state.

- Send link to device: right-click a link or page and choose
  "Send to device" → one of your other paired devices, or use
  "Send this tab to device" in the popup. The link is queued on your
  server for that device only (same account, http/https only, expires
  after 7 days if undelivered) and pushed in real time when the device
  is connected. The receiving browser shows a "Link from <device>"
  notification you click to open it; an options toggle (off by
  default) opens received links automatically instead. Handled links
  are deleted from the server. New extension permissions:
  `contextMenus` (the Send to device menu) and `notifications`
  (received-link and send-result notifications).

- Server account dedupe: same-URL copies in different folders or under
  different titles are now actionable instead of report-only. Each URL
  lists its copies with full folder path and title; pick the copy to
  keep per group (first copy by default, or keep all), with a bulk
  "keep first copy of every group" control. Applying removes the
  non-kept copies plus folders left empty (root folders never), through
  the same downloadable backup JSON, tombstones, and >50%-of-tree
  checkbox + typed REMOVE confirmation as exact-duplicate dedupe. The
  two sections apply separately, and keep choices are validated
  server-side against the current tree, so stale or forged choices
  remove nothing.

## [Extension 1.4.1] — 2026-12-23

- Tombstoned bookmark copies are now always removed locally: they are
  explicitly authorised deletions (e.g. server-side dedupe), so they no
  longer count toward the orphan-sweep bulk-delete guard, and they are
  removed even when unexplained orphans are parked for review. A sweep
  conflict parked by an older build retries on the next pull instead of
  staying stuck, and a completed sweep clears the parked conflict.
  Large sweeps trash/remove topmost folders only, in one batch.

## [Server 1.4.1] — 2026-12-23

- Dedupe no longer refuses trees where exact duplicates are more than
  half the nodes — that is exactly what repeated past duplication looks
  like. The preview now shows before/after node counts and sample
  groups, and removal above 50% requires explicit confirmation
  (checkbox + typed REMOVE), enforced server-side. Backup JSON and
  tombstones unchanged; counting verified exact on synthetic
  massively-duplicated trees (no nested double-count).

## [1.4.0] — 2026-12-22

Joint extension + server release (one combined GitHub Release).

- Extension settings gain "Remove duplicate bookmarks" and "Open server
  account page" buttons (Sync section), opening the server account page
  — the duplicates entry lands on the Duplicate bookmarks section and
  survives the email sign-in round trip (`/login?next=`, whitelisted).
- Server pages show the real MySync icon (blue folder, sync arrows)
  instead of a placeholder lock; `extension/icons/icon.svg` redrawn to
  match the shipped PNGs.
- Store screenshots (extension popup/options, server landing/account)
  in `store-assets/`; Firefox AMO previews sync automatically from
  them on extension release or `store-assets/**` changes.

## [Server 1.3.2 / Extension 1.3.1] — 2026-12-22

- Server account page: sign in from the landing page with an emailed
  link (separate credential from device pairing — it cannot pair a
  browser, and device tokens cannot open it) to see paired devices,
  revoke them, and check bookmark counts. Duplicate-bookmark cleanup
  runs server-side from the account page: exact duplicates (same
  folder, normalised URL and title; identical folders merged
  recursively) are previewed, then removed on confirm with a
  downloadable JSON backup; same-URL copies in other folders or under
  other titles are only reported. Removals are tombstoned — `GET
  /bookmarks` carries an additive `tombstones` array and stale pushes
  have tombstoned nodes stripped — so browsers drop their copies
  instead of resurrecting duplicates. Requires SMTP for sign-in
  (DEV_MODE signs in directly); a plan removing over half the tree
  refuses to run.

- Device tokens now live ~10 years by default (`TOKEN_TTL` still
  overrides). An expired-but-not-revoked token heals via
  `POST /devices/refresh-token` instead of silently unpairing an idle
  browser; auth failures carry distinct `device_token_expired` /
  `device_revoked` / `device_token_invalid` codes, and the extension
  shows an honest re-pair state instead of "Connected" when authed calls
  fail. Popup device list scrolls correctly and shows zero-tab devices.
- Bookmark duplication fixes: first sync pulls and adopts server UUIDs
  before pushing (no union-merge duplicates for shared bookmarks),
  adoption matches collapsed Firefox Menu items and normalised URLs,
  create path adopts an existing unmapped sibling instead of copying,
  and id maps are repaired to strict 1:1. Extension filters and
  remembers server tombstones so deduped bookmarks stay removed.

## [Server 1.3.1] — 2026-12-22

- Human front door: branded landing page at `/` (status, store links,
  self-hosting/privacy links) instead of a bare 404; redesigned
  magic-link sign-in page with copy button; branded 404 for browsers
  while API clients keep JSON. Inline CSS only, dark-mode aware, CSP on
  HTML responses, no external assets.
- Fixed auth-token cleanup misjudging expiry on non-UTC hosts (mixed
  timezone-offset timestamps compared lexically in SQL); cleanup now
  evaluates rows in Go.

## [1.3.0] — 2026-12-22

Extension 1.3.0 and server 1.3.0 (independent numbers that coincide this
once). Server deployed to production first (see
[release-checklist.md](release-checklist.md)).
Extension 1.2.0 keeps syncing against the new server; one exception —
1.2.0 cannot *generate* pairing codes against it (see Security) and should
be updated.

### Security

- Pairing codes can now only be generated by an already-paired device for
  its own account. Previously the generation endpoint accepted a bare
  email address, which let anyone who knew an account's email pair a new
  device into it. **Update the extension**: 1.2.0 does not authenticate
  this request, so code generation from 1.2.0 fails with 401 until updated
  (redeeming codes, invite tokens, and email pairing still work).
- Email magic-link no longer returns the sign-in token in the API response
  when SMTP is unset or holds placeholder values; it fails closed with
  503. Tokens are only ever delivered by email (or inline in explicit
  local `DEV_MODE`).
- Rate limits and attempt caps on all unauthenticated auth endpoints
  (per-IP, plus per-email for magic-link; pairing-code redemption capped).
- CORS no longer defaults to allow-all: browser-extension origins plus
  explicitly configured exact origins only; a legacy `ALLOWED_ORIGINS=*`
  is ignored in production with a startup warning instead of crash-looping.
- Single-use tokens (invite/magic/pairing) are consumed atomically;
  minting a new one revokes the previous.
- Removed the self-service quota endpoint (`POST /admin/quota`); quota is
  operator-controlled. `?token=` is accepted only on realtime endpoints.
  `/metrics` is localhost-only. `/healthz` checks the database.
- Extension: changing the server URL no longer sends the existing device
  token to the new server; disconnect now fully stops background sync and
  realtime; export excludes the device token unless explicitly opted in,
  and import validates the backup before replacing anything.

### Added

- Real-time sync actually works: WebSocket (Chrome) / SSE (Firefox) push
  was broken end-to-end by a middleware bug and polling silently carried
  sync. Bookmark, purge, and history-clear changes now propagate to other
  devices, and the 5-minute bookmark pull runs as intended (previously
  bookmark changes from another device arrived only on manual sync).
- Device token rotation: tokens refresh automatically before expiry.
- Server `backup` subcommand (SQLite `VACUUM INTO`, safe while running),
  sample nginx config (now in `docs/self-hosting.md`), GitHub Actions CI and
  tag-driven release workflow.
- Documentation: privacy policy, security model, backup/restore/upgrade
  runbook, store listing/checklists; README and extension README corrected
  (including which manifest is Chrome's).

### Changed

- Firefox no longer requires all-websites host access at install; both
  browsers request permission for exactly the configured server origin at
  pairing time.
- "Clear local history" honesty: the local-cache clear and the
  server-history delete are separate, correctly labelled actions, and the
  server delete asks for confirmation. Purge/revoke/disconnect now reset
  all derived state so deleted data does not resurrect on the next sync.
- Incognito/private tabs are explicitly excluded from every sync path.
- Empty tab snapshot (all syncable tabs closed) now uploads, so other
  devices stop showing stale tabs.
- History backfill no longer drops visits older than the latest same-URL
  row; sync interval defaults are consistent (5 minutes); the sync on/off
  setting and chosen interval are honoured by every trigger.
- Release engineering: Chrome/Firefox build into separate directories
  (the packaging target previously put the Firefox build in the Chrome
  zip), versioned zip names with manifest verification, single version
  source of truth, Go 1.25 + refreshed dependencies, CGO-free pinned
  Docker image, compose bound to 127.0.0.1 with the full env set,
  `make clean` can no longer delete the database.
- Extension metadata points at the real project (homepage, description
  mentions bookmarks/history, minimum browser versions declared).

### Fixed

- Bookmark orphan-sweep zero-overlap guard actually fires now (it judged
  overlap after mapping the incoming server nodes, so it could never
  trigger), and its warning state reaches the options page.
- Server migration order: databases predating device revocation upgrade
  cleanly instead of failing on a missing column.
- Event-queue races that could lose or resurrect tab events; incremental
  tab merge dropping other devices; theme setting not persisting; several
  settings that were saved but not honoured; favicon fallback that
  disclosed synced hostnames to a third-party service (removed).

## Earlier versions (reconstructed)

Entries below are reconstructed from git history and tags; versions before
1.3.0 did not keep a changelog, and server/extension numbering was not
unified (extension manifests reached 1.2.0 while server tags reached
1.2.5).

### [1.2.5] — 2026-08-25 (tag)

- Extension 1.2.0: history view in the popup with browser-history
  injection; full history sync fixes; Firefox Bookmarks Menu preserved
  across Chrome round-trips via slot tagging; server version reporting
  fixed across build paths.

### [1.2.3] — 2026-08-24 (tag)

- Three-way per-node bookmark merging; root-title standardisation and
  folder de-duplication against sync proliferation; sync interval tuning.

### 1.0.x–1.1.x — 2026-08-12 to 2026-08-20

- Bookmark sync with UUID-based cross-browser mapping; background sync
  orchestrator, tab/bookmark managers, options page; device revocation
  with local wipe; server DB-reset (epoch) detection; quota UI; granular
  bookmark/history sync toggles; rebrand from the upstream keepsync fork
  to MySync; AGPL licensing with upstream MIT notices preserved.

### Initial — 2026-05-08

- Initial commit (fork of keepsync by Lachlan Allison).
