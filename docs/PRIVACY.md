# MySync Privacy Policy

Last updated: 2026-12-21. Applies to the MySync browser extension
(Chrome/Firefox) and the MySync server software in this repository.

## The short version

MySync syncs your tabs, bookmarks, and browsing history between your
browsers **through a server you choose**. The extension has no built-in
server and sends nothing anywhere until you configure a server URL and pair
a device. There are no analytics, ads, trackers, or third-party services
in the extension. Whoever operates the server you pair with can read the
synced data stored on it — read "Where your data goes" before pairing.

## What data syncs

When paired and sync is enabled, the extension sends the following to your
configured server, so your other paired browsers can receive it:

- **Tabs:** URL, page title, favicon URL, window grouping, pinned/discarded
  state, and activity timestamps for open http/https tabs, plus tab events
  (opened, updated, focused, closed).
- **Bookmarks:** your bookmark tree — folder structure, titles, URLs, and
  ordering.
- **History:** browsing-history visits (URL, title, visit time) for
  http/https pages, including a one-time import of existing browser history
  when history sync first runs for an account.
- **Device/account data:** the email address identifying your account,
  device names you set, browser type, and last-seen times.
- **Links you send to a device:** when you use "Send to device", the
  link URL and title (http/https only) are stored on your server,
  addressed to the one paired device you chose, until that device
  receives it or 7 days pass — then it is deleted.

What never syncs:

- Incognito/private-window tabs or visits.
- Non-http(s) pages: browser-internal pages, extension pages, `file:`,
  `data:`, `javascript:`, and similar are excluded by an allowlist.
- Passwords, form data, cookies, page content, or keystrokes. MySync syncs
  tab/bookmark/history metadata only; it does not read page contents.

You can turn bookmark sync and history sync off independently in the
extension options, and pause sync entirely.

## Where your data goes

- **Only to the server URL you configure.** The extension makes network
  requests solely to that server (plus opening the project GitHub page if
  you click Help). Favicons are rendered from synced URLs or generated
  locally — they are never fetched from a third-party favicon service, so
  your hostnames are not disclosed to one.
- **The server stores synced data in plaintext** in its SQLite database.
  There is no end-to-end encryption. If you self-host, that database is on
  your machine and under your control. If you use a public instance —
  including one operated by ABSONS Technologies — **the operator of that
  instance can technically read the synced tabs, bookmarks, and history in
  its database**, and is responsible for securing it (TLS, access control,
  backups). Pair only with an operator you trust with your browsing
  history.
- **Email:** if the server has SMTP configured and you use email pairing,
  your email address is used to send you a sign-in token through the
  operator's mail provider. No marketing mail.
- **No sale or sharing:** ABSONS Technologies does not sell synced data or
  share it with advertisers or data brokers. Data on a public instance is
  used only to provide the sync service to your paired devices.

## Credentials and local storage

- Each paired browser holds a **device token** (a signed credential,
  ~10-year default lifetime, automatically rotated before expiry and
  healed if it lapses while the browser is idle) in
  extension-local storage. It is sent only to your configured server.
  Anyone with access to your browser profile could extract it and access
  your synced data until the device is revoked — revoke lost devices from
  another paired browser's options page.
- The extension caches synced tabs/bookmarks/history and sync state in
  extension-local storage so the popup works offline.
- **Export:** "Export all data" writes your extension data to a file you
  choose. By default the device token is **excluded**; if you explicitly
  opt to include it, treat that file as a password — anyone holding it can
  pair as your device until revoked.

## Retention and deletion

- Synced data stays on the server until you delete it or the operator does.
  History is pruned oldest-first when your account exceeds its storage
  quota (100 MB by default).
- **Delete synced history:** options → "Delete synced history on server…"
  removes server-stored history for your account (all devices).
- **Delete all synced data:** options → Advanced → "Delete all synced
  data on server…" (purge) removes everything stored on the server for
  your account: bookmark tree, tab snapshots, synced history, queued
  sent links, bookmark tombstones, and dedupe backups (download those
  first if you may need them). Your account and paired devices remain.
  Bookmarks/history in your browsers are not deleted; existing local
  bookmarks are detached from sync so they cannot re-upload and undo
  the purge, and only bookmarks created or imported afterwards sync.
  The purge dialog also offers an explicit opt-in to delete this
  browser's local bookmarks too (captured into the 30-day bookmark
  trash first).
- **Revoke a device:** options → device list → Revoke. The device is
  disconnected immediately and its token stops working.
- **Disconnect:** signs this browser out and clears its local sync state.
- **Account deletion:** there is currently no self-service "delete my
  account" endpoint. Purge (above) removes all synced payload data. To
  delete the account record itself (email, device list) on a public
  instance, contact the operator — for ABSONS-operated instances,
  absons.net@gmail.com — from the account's email address. Self-hosters
  control the database directly.
- Server backups made by the operator may retain deleted data until those
  backups rotate; ask your operator about their backup retention.

## Permissions

The extension requests only the permissions it uses: `tabs`, `bookmarks`,
`history`, `storage`, `alarms`, `downloads` (for exports you trigger),
`contextMenus` (the "Send to device" right-click menu; it reads only the
link/page URL you clicked on), `notifications` (to tell you a link arrived
from another of your devices, and whether a send succeeded),
`offscreen` on Chrome (to hold the realtime connection; no page content is
read), host access to `http://localhost/*` (local server setup), and
*optional* host access that is requested at pairing time for exactly your
server's origin — not for all websites. Details:
[extension.md](extension.md#permissions).

## Children

MySync is a general-purpose browser tool, not directed at children, and
does not knowingly collect data from children beyond what a paired browser
syncs at the account holder's direction.

## Changes

Material changes to this policy will be committed to this file in the
public repository (history visible in git) and reflected in store listing
updates. The version in the repository at the tag matching your installed
extension is the one that applies to it.

## Contact

ABSONS Technologies — absons.net@gmail.com —
<https://github.com/absonsnet/mysync>
