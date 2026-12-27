# Store listing copy — MySync

Copy-paste source for the Chrome Web Store and Firefox AMO listings.
Privacy policy URL for both stores: link to `docs/PRIVACY.md` in the public
repo (`https://github.com/absonsnet/mysync/blob/main/docs/PRIVACY.md`) or host
the same text on absons.net and link that. Homepage:
`https://github.com/absonsnet/mysync`. Support email: absons.net@gmail.com.

## Name

MySync

## Short description (≤132 chars for Chrome Web Store)

Chrome Sync, but cross-browser: tabs, bookmarks, history and send-to-device between Chrome and Firefox. No cloud account.

(121 characters.)

## Long description (both stores)

MySync keeps your browsers in step: open tabs, bookmarks, and browsing
history sync between Chrome and Firefox — across devices — through a small
server that you run yourself (or an instance run by someone you trust).
There is no MySync cloud and no third-party sync service: the extension
only ever talks to the server URL you configure.

WHAT SYNCS

• Open tabs — see and open tabs from your other browsers, grouped by
  device and window, with search.
• Bookmarks — full-tree sync with a three-way merge that settles conflicts
  per bookmark instead of overwriting a whole tree; deletions have a
  30-day undo trash, and Firefox's Bookmarks Menu survives round-trips
  through Chrome.
• History — visits sync across browsers, with a searchable timeline and
  the option to inject synced visits into the local browser history.
• Real-time updates over WebSocket/SSE with polling fallback; changes on
  one device appear on the others within seconds.
• Send a link to another of your devices from the right-click menu or
  the popup; it opens in a new tab there as soon as that browser is
  online (or when it is next opened). Prefer a click-to-open
  notification instead? Turn auto-open off in Settings.

PRIVACY BY DESIGN

• Your data goes only to your server. Self-host it and the database never
  leaves your machine.
• No analytics, ads, trackers, or third-party favicon lookups.
• Incognito/private tabs never sync; only http/https pages sync.
• The extension asks for access to exactly your server's address when you
  pair — not to all websites.
• Honest limit: the server stores synced data readable in its database
  (no end-to-end encryption), so only pair with a server whose operator
  you trust. Full policy: docs/PRIVACY.md in the project repository.

PAIRING

First device: an invite token from the server operator, or an email
sign-in link if the server has mail configured. Additional browsers: a
6-digit pairing code generated from an already-paired device. Devices can
be renamed and revoked at any time; revocation disconnects immediately.

REQUIREMENTS

A reachable MySync server (free, open source, AGPL — one Go binary or
Docker; see the project README for the 5-minute setup) and Chrome 116+ or
Firefox 140+.

## Category / tags

- Chrome Web Store category: Productivity (alternatively Privacy &
  Security — pick one; Productivity matches how users search).
- AMO category: Tabs / Bookmarks (pick the closest offered).
- Tags/keywords: tab sync, bookmark sync, history sync, cross-browser,
  self-hosted, firefox, chrome.

## Permission justifications (Chrome Web Store review form)

Single purpose: synchronise the user's tabs, bookmarks, and history
between their browsers via a user-configured server.

- `tabs` — Read open tabs (URL, title, favicon, window) so they can sync
  to the user's other browsers, and open tabs received from those
  browsers. Incognito tabs are excluded in code.
- `bookmarks` — Read the bookmark tree to sync it and apply changes
  received from the user's other browsers.
- `history` — Read browsing history to sync visits; write synced visits
  into local history only when the user explicitly asks.
- `storage` — Store configuration, the device credential, sync state, and
  caches locally in the extension.
- `alarms` — Periodic sync and heartbeat wake-ups; MV3 service workers
  sleep and cannot hold timers.
- `downloads` — Save files the user explicitly exports (history/session
  JSON, extension data export) through the browser's download flow.
- `contextMenus` — Add the "Send to device" submenu to the right-click
  menu on links and pages, listing the user's other paired devices.
  Only the clicked link/page URL is read, and only on click.
- `notifications` — Tell the user a link arrived from another of their
  paired devices when auto-open is off (click opens it), and whether
  sending a link to a device succeeded.
- `offscreen` — Hold a persistent WebSocket to the user's configured
  server in an offscreen document so changes sync in real time; the MV3
  service worker cannot keep a socket open while idle. The document reads
  no page content. (Reason declared in code: `DOM_SCRAPING` is the closest
  permitted reason for a document whose only job is holding a network
  connection; the justification string in the code says exactly this.)
- Host permission `http://localhost/*` — Connect to a MySync server running
  on the user's own machine during setup/testing.
- Optional host permissions `https://*/*`, `http://*/*` — Never granted
  at install. At pairing time the extension requests permission for
  exactly the origin of the server URL the user entered (for example
  `https://sync.example.com/*`), because the server address is
  user-configured and cannot be known in advance. No wildcard grant is
  ever requested in practice.

## AMO notes

- Data collection declaration (already in the Firefox manifest):
  `bookmarksInfo` and `browsingActivity` are required — that is the data
  being synced, sent only to the user-configured server. No other data
  collection.
- Source code submission: the shipped JS is webpack-minified; upload
  `dist/mysync-source-<version>.zip` (`make extension-source`) with the
  submission. `docs/BUILDING.md` inside it reproduces the exact package:
  Node 20+, `npm ci`, `npm run build:firefox`.
- Reviewer test account: reviewers need a server to pair against. Provide
  in the submission notes either (a) a throwaway account/invite on the
  public instance, or (b) local instructions: run the server from the
  source zip with `DEV_MODE=true` and pair against
  `http://localhost:8787` with any email. Option (b) needs Go 1.25+;
  option (a) is kinder — decide at submission time, and revoke the
  reviewer device afterwards.

## Data-use disclosures (Chrome Web Store privacy tab)

- Data types collected: **Web history** (synced visits + open-tab URLs/
  titles), **User activity** only insofar as tab/bookmark/history state
  above, **Authentication information** (the device token; the account
  email used for pairing), **Website content** only as page titles/URLs/
  favicon URLs — no page body content is read.
- Purpose: app functionality only (sync between the user's browsers).
- Sold to third parties: **No.** Used for purposes unrelated to the
  item's single purpose: **No.** Used to determine creditworthiness:
  **No.**
- Data is transmitted only to the server the user configures; the
  developer does not receive it unless the user pairs with a
  developer-operated instance, in which case it is stored readable in that
  instance's database as described in docs/PRIVACY.md.
