# MySync — Browser Extension

Manifest V3 extension that syncs tabs, bookmarks, and browsing history
between Chrome and Firefox via a MySync server you choose. For server setup
and the full picture see the [top-level README](../README.md); this file
covers extension-specific details.

## Requirements

- Chrome / Chromium 116+ or Firefox 140+ (Firefox for Android 142+) —
  these are the manifest minimum versions.
- A reachable MySync server (self-hosted, or an instance you trust). The
  extension has no built-in/default server; you enter the server URL at
  pairing time.
- Node.js 20+ only for packaging and tests. Loading unpacked needs no
  build step and no `npm install`.

## Loading for development (no build step)

The source tree in this folder is a loadable unpacked extension.

### Chrome / Edge / Brave

`manifest.json` in this folder **is the Chrome manifest** (identical to
`manifest.chrome.json`).

1. Open `chrome://extensions` and enable **Developer mode**.
2. **Load unpacked** → select this `extension/` folder.

### Firefox

The Firefox manifest is `manifest.firefox.json` — do not load
`manifest.json` into Firefox; it is the Chrome (service-worker) manifest.

1. Open `about:debugging#/runtime/this-firefox`.
2. **Load Temporary Add-on…** → select `extension/manifest.firefox.json`.

Temporary add-ons disappear on Firefox restart. For daily use, install the
published AMO build or a signed package from `make extension-package`.

Edit any `.js` file and hit **Reload** on the extension card — there is no
watcher or bundler in the dev path. Webpack is used only to produce the
minified store packages.

## Source layout

```
extension/
├── manifest.json             Chrome manifest (service worker + offscreen)
├── manifest.chrome.json      Same Chrome manifest (packaging source)
├── manifest.firefox.json     Firefox manifest (event page, no offscreen)
├── shared/                   Loaded in every context, in this order
│   ├── logger.js             Logging with token/Bearer redaction
│   ├── policy.js             URL allowlists, remote-tab merge, host-permission
│   │                         helpers, token-expiry/rotation policy, defaults
│   ├── api-client.js         HTTP client for the MySync server API
│   ├── storage.js            chrome.storage.local wrapper + full state reset
│   ├── tab-favicon.js        Favicon rendering (no third-party fetch)
│   └── quota-ui.js           Quota display helpers
├── src/
│   ├── background/
│   │   ├── service-worker.js Chrome entry: importScripts in load order
│   │   ├── background.js     Orchestrator: listeners, alarms, realtime
│   │   ├── sync-manager.js   Snapshot/event upload, 409 retry, history sync
│   │   ├── tab-manager.js    Tab events, coalescing queue, snapshots
│   │   └── bookmark-manager.js Full-tree bookmark sync + three-way merge
│   ├── popup/                Toolbar popup (devices' tabs, history, sync)
│   ├── options/              Settings page (setup, sync, bookmarks, tabs,
│   │                         history, advanced/diagnostics)
│   └── offscreen/            Chrome-only document holding the WebSocket
├── scripts/sync-version.js   Version single-source sync/check
├── tests/                    Jest suites (setup mock + *.test.js)
├── package.json              Version source of truth + packaging/test scripts
└── webpack.config.js         Release packaging (minify + manifest swap)
```

## How the scripts load

No modules and no bundler in the source tree; everything is plain scripts
sharing globals, loaded in a fixed order
(`logger → policy → api-client → storage → sync-manager → tab-manager →
bookmark-manager → background`):

- **Chrome:** the MV3 service worker (`src/background/service-worker.js`)
  pulls the rest in with `importScripts`.
- **Firefox:** the MV3 event page lists the same files as ordered
  `background.scripts` in `manifest.firefox.json`.
- **Popup/options:** ordinary `<script>` tags for the shared files.

Realtime differs by browser: Chrome holds a WebSocket in an offscreen
document (the service worker cannot keep a socket open while idle);
Firefox uses Server-Sent Events from the event page. Both fall back to
periodic polling.

## Permissions

| Permission | Why |
|---|---|
| `tabs` | Read open tabs (URL/title/favicon/window) to sync them and to open other devices' tabs. Incognito tabs are excluded in code. |
| `bookmarks` | Read and apply the bookmark tree for bookmark sync. |
| `history` | Read browsing history for history sync; write synced visits back when you ask it to inject them. |
| `storage` | Store configuration, the device token, sync state, queues, and caches in extension-local storage. |
| `alarms` | Periodic sync/heartbeat wake-ups (MV3 workers sleep). |
| `downloads` | Save exports you trigger (history/session JSON, data export) via the browser download flow. |
| `contextMenus` | The "Send to device" right-click submenu (link + page contexts) listing your other paired devices. Only the clicked link/page URL is read, on click. |
| `notifications` | "Link from <device>" notification when another paired device sends you a link and auto-open is off (click opens it; received links also wait in the popup inbox), plus send success/failure notices. By default received links open in a new tab automatically. |
| `offscreen` (Chrome only) | Hold the realtime WebSocket in an offscreen document. No page content is read. |
| Host: `http://localhost/*` | Talk to a locally running MySync server during setup/testing. |
| Optional host: `https://*/*`, `http://*/*` | **Not granted at install.** At pairing/test, the extension requests permission for your server's scheme+host (e.g. `https://sync.example.com/*`; port omitted because Firefox match patterns do not support ports, so the grant covers any port on that host) — never a wildcard host in practice. Declining still lets requests try via the server's CORS policy, which is why Test can say "reachable" while access is not granted; the Connection tab then offers a **Grant server access** recovery button. |

The extension contacts only the server URL you configure (plus opening the
project GitHub page if you click Help). No analytics, ads, trackers, or
third-party favicon service. See [PRIVACY.md](PRIVACY.md).

## Pairing

Setup tab, three methods (details in the top-level README):

1. **Invite token** — minted by the server operator
   (`mysync-server invite --email you@example.com`), pasted in. First
   device, no SMTP needed.
2. **Pairing code** — an already-paired device generates a 6-digit code
   (**Generate code (on this device)**); the new browser registers with it.
   Generation requires the paired device's token; codes expire in
   15 minutes.
3. **Email magic-link** — requires SMTP on the server; the emailed token is
   pasted in. Without SMTP the server fails closed (503). `DEV_MODE=true`
   servers return the token inline for local testing only.

The options page lists paired devices and can rename or revoke them;
revocation disconnects that device in real time. **Disconnect this
device** signs this browser out and clears its local sync state.

## Tests

```bash
npm ci
npm test                 # jest suites in tests/
npm run test:coverage    # jest with coverage over shared/ + src/
npm run version:check    # manifests must match package.json version
```

Suites cover the bookmark three-way merge and orphan-sweep guards, the tab
event queue (coalescing, mutex, upload retention), shared policy (URL
allowlists, remote-device merge, favicon validation, origin patterns),
storage merge/reset/export semantics, and snapshot signatures.

## Release packaging

Only needed for Chrome Web Store / AMO submissions:

```bash
npm ci
npm run build:chrome     # minified Chrome package contents → dist-chrome/
npm run build:firefox    # minified Firefox package contents → dist-firefox/
npm run lint:firefox     # build + addons-linter on dist-firefox/
```

From the repo root, `make extension-package` builds both and writes
versioned, manifest-verified zips to `dist/`; `make extension-source`
writes the AMO source zip. `package.json` is the version source of truth —
bump it there and run `npm run version:sync`. See
[BUILDING.md](BUILDING.md) and the store checklists in this folder.
