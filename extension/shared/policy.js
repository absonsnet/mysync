// Shared sync policy: URL rules, remote-tab merge, defaults, token expiry,
// and host-permission helpers. Loaded before api-client.js/storage.js in
// every context (background, popup, options) so the rules cannot diverge.
(function (globalScope) {
  /**
   * One default background-sync interval everywhere (storage default, options
   * UI, background fallbacks): 5 minutes. Tab changes already sync promptly
   * via the debounced tab-event queue and realtime push; the periodic timer
   * is only a catch-up backup, so a 5-second default just burned server quota
   * and rate-limit budget. Users who explicitly picked another interval keep
   * it — this is only the fallback when nothing was ever chosen.
   */
  const DEFAULT_SYNC_INTERVAL_MS = 300000;

  /** Refresh the device token when less than this much validity remains. */
  const TOKEN_REFRESH_WINDOW_MS = 7 * 24 * 60 * 60 * 1000;
  /** Do not re-attempt a token refresh more often than this. */
  const TOKEN_REFRESH_MIN_GAP_MS = 6 * 60 * 60 * 1000;
  /**
   * Automatic heal attempts for an already-expired token are spaced by
   * this much (manual sync / test-connection / first auth-failure notice
   * force an attempt). Without a gap, every tab event would re-present a
   * token the server keeps refusing.
   */
  const TOKEN_HEAL_MIN_GAP_MS = 5 * 60 * 1000;

  const FAVICON_MAX_LENGTH = 16384;

  function parseUrl(url) {
    if (!url || typeof url !== 'string') {
      return null;
    }
    try {
      return new URL(url.trim());
    } catch (e) {
      return null;
    }
  }

  /**
   * Only http/https pages ever sync. Everything else — chrome://, about:,
   * file://, data:, blob:, javascript:, extension pages, view-source:,
   * devtools:, ftp:, ws: and any future scheme — is restricted by default
   * because the check is an allowlist, not a denylist of known schemes.
   */
  function isSyncableUrl(url) {
    const parsed = parseUrl(url);
    return !!parsed && (parsed.protocol === 'http:' || parsed.protocol === 'https:');
  }

  function isRestrictedUrl(url) {
    return !isSyncableUrl(url);
  }

  /**
   * URLs the extension may open in a tab on the user's behalf: http/https
   * plus about:blank. Synced data comes from other devices (and ultimately
   * the server), so anything else — javascript:, data:, file:, extension
   * pages — must stay inert instead of being handed to tabs.create.
   */
  function isOpenableUrl(url) {
    const parsed = parseUrl(url);
    if (!parsed) {
      return false;
    }
    if (parsed.protocol === 'http:' || parsed.protocol === 'https:') {
      return true;
    }
    return parsed.protocol === 'about:' && parsed.pathname === 'blank';
  }

  /**
   * Stored favicon URLs are rendered as <img src> and synced to other
   * devices. Only https: and data:image/ are acceptable, with a length cap
   * so a hostile or broken value cannot bloat storage or the payload.
   * Returns '' when the value is not acceptable.
   */
  function sanitizeFaviconUrl(url) {
    if (!url || typeof url !== 'string') {
      return '';
    }
    const trimmed = url.trim();
    if (!trimmed || trimmed.length > FAVICON_MAX_LENGTH) {
      return '';
    }
    if (/^data:image\//i.test(trimmed)) {
      return trimmed;
    }
    const parsed = parseUrl(trimmed);
    return parsed && parsed.protocol === 'https:' ? trimmed : '';
  }

  /**
   * Every open tab, on every platform. Desktop enumerates windows with
   * populated tabs; Firefox for Android has NO windows API at all
   * (browser.windows is undefined there), so snapshot capture must fall
   * back to tabs.query({}), which Android does support. Unguarded
   * windows.getAll threw on Android and every sync died at the snapshot
   * step, leaving other devices with days-old mobile tabs. Tabs from
   * incognito windows carry tab.incognito, so filtering stays correct
   * on the query path too.
   */
  async function listOpenTabs(extApi) {
    if (extApi && extApi.windows && typeof extApi.windows.getAll === 'function') {
      const windows = await extApi.windows.getAll({ populate: true });
      const tabs = [];
      for (const win of windows || []) {
        for (const tab of (win && win.tabs) || []) {
          tabs.push(win && win.incognito ? { ...tab, incognito: true } : tab);
        }
      }
      return tabs;
    }
    if (extApi && extApi.tabs && typeof extApi.tabs.query === 'function') {
      return (await extApi.tabs.query({})) || [];
    }
    throw new Error('No tabs API available to capture open tabs');
  }

  /**
   * The syncable snapshot entries for the currently open tabs (http/https,
   * never incognito), in the shape POST /tabs/snapshot expects. Shared by
   * background, popup and options so the Android fallback cannot diverge.
   * onTab, when given, observes each included raw tab (cache warming).
   */
  async function captureOpenTabSnapshot(extApi, onTab) {
    const openTabs = await listOpenTabs(extApi);
    const tabs = [];
    for (const tab of openTabs) {
      if (!tab || tab.incognito || isRestrictedUrl(tab.url)) {
        continue;
      }
      if (typeof onTab === 'function') {
        onTab(tab);
      }
      tabs.push({
        tabId: tab.id,
        url: tab.url,
        title: tab.title || '',
        faviconUrl: sanitizeFaviconUrl(tab.favIconUrl || ''),
        windowId: tab.windowId,
        pinned: tab.pinned,
        discarded: tab.discarded,
        lastActiveAt: new Date().toISOString()
      });
    }
    return tabs;
  }

  function deviceIdOf(device) {
    if (!device || typeof device !== 'object') {
      return '';
    }
    return String(device.device_id || device.deviceId || device.id || '');
  }

  function normalizeRemoteDevice(device) {
    // Server sends tabs:null for a device with no open tabs; every
    // consumer expects an array. Zero-tab devices are real devices and
    // stay visible (with 0 tabs) instead of vanishing from the list.
    return { ...device, tabs: Array.isArray(device.tabs) ? device.tabs : [] };
  }

  /**
   * Merge a /tabs/current response into the cached remote-device list.
   *
   * A full pull (sinceVersion 0) is authoritative: devices the server no
   * longer returns are gone; devices it returns with no tabs stay, shown
   * with 0 tabs. An incremental pull unions by device id — incoming
   * devices replace their cached entry (including an incoming zero-tab
   * entry, which is how "closed every tab" becomes visible), and cached
   * devices the response does not mention are kept. In particular an
   * incremental response sharing no ids with the cache is NOT treated as
   * a server reset: it usually just means a different device changed.
   * (A real database reset is detected from the server epoch, and the
   * next full pull prunes.)
   */
  function mergeRemoteDevices(existing, incoming, sinceVersion) {
    const cleanIncoming = (Array.isArray(incoming) ? incoming : [])
      .filter((d) => deviceIdOf(d) !== '')
      .map(normalizeRemoteDevice);
    if (!sinceVersion || sinceVersion <= 0) {
      return cleanIncoming;
    }
    const byId = new Map();
    for (const device of Array.isArray(existing) ? existing : []) {
      const id = deviceIdOf(device);
      if (id) {
        byId.set(id, normalizeRemoteDevice(device));
      }
    }
    for (const device of cleanIncoming) {
      byId.set(deviceIdOf(device), device);
    }
    return Array.from(byId.values());
  }


  // ------------------------------------------------------------------
  // Send link to device ("shared links"). Pure helpers shared by the
  // background (context menu + receiver), the popup chooser, and tests,
  // so the menu, the send payload, and the receive decision can never
  // diverge between contexts.
  // ------------------------------------------------------------------

  /** Context-menu id prefix; the target device id follows it. */
  const SHARED_LINK_MENU_PREFIX = 'mysync-send-link:';
  /** How long a handled link id is remembered for dedupe (server TTL is 7d). */
  const SHARED_LINK_SEEN_TTL_MS = 14 * 24 * 60 * 60 * 1000;
  const SHARED_LINK_SEEN_MAX = 200;

  function sharedLinkDeviceName(device) {
    if (!device || typeof device !== 'object') {
      return 'Device';
    }
    const name = device.device_name || device.deviceName || device.name || '';
    return String(name).trim() || 'Device';
  }

  /**
   * Other paired devices a link can be sent to: the GET /devices list
   * minus this device and minus revoked entries (the server already
   * filters revoked devices out; the filter here keeps a stale cache
   * honest). Returns [{deviceId, title}] in list order.
   */
  function sharedLinkTargets(devices, ownDeviceId) {
    const own = String(ownDeviceId || '');
    const seen = new Set();
    const targets = [];
    for (const device of Array.isArray(devices) ? devices : []) {
      const id = deviceIdOf(device);
      if (!id || id === own || seen.has(id)) {
        continue;
      }
      if (device.revoked_at || device.revokedAt) {
        continue;
      }
      seen.add(id);
      targets.push({ deviceId: id, title: sharedLinkDeviceName(device) });
    }
    return targets;
  }

  /** Context-menu child items for the "Send to device" submenu. */
  function sharedLinkMenuItems(devices, ownDeviceId) {
    return sharedLinkTargets(devices, ownDeviceId).map((target) => ({
      id: SHARED_LINK_MENU_PREFIX + target.deviceId,
      deviceId: target.deviceId,
      title: target.title
    }));
  }

  /** Target device id encoded in a context-menu item id, or ''. */
  function sharedLinkTargetFromMenuId(menuItemId) {
    const id = String(menuItemId || '');
    return id.startsWith(SHARED_LINK_MENU_PREFIX)
      ? id.slice(SHARED_LINK_MENU_PREFIX.length)
      : '';
  }

  /**
   * The link a context-menu click refers to: the clicked link when
   * there is one (its title is unknown, so none is invented), else the
   * page itself with the tab's title. Null when neither is a sendable
   * http/https URL.
   */
  function sharedLinkFromContext(info, tab) {
    const linkUrl = info && typeof info.linkUrl === 'string' ? info.linkUrl.trim() : '';
    if (linkUrl) {
      return isSyncableUrl(linkUrl) ? { url: linkUrl, title: '' } : null;
    }
    const pageUrl =
      (info && typeof info.pageUrl === 'string' && info.pageUrl.trim()) ||
      (tab && typeof tab.url === 'string' && tab.url.trim()) ||
      '';
    if (!isSyncableUrl(pageUrl)) {
      return null;
    }
    return { url: pageUrl, title: String((tab && tab.title) || '').trim() };
  }

  /**
   * POST /shared-links body, or null when the send must not happen
   * (no target, or a non-http/https URL the server would refuse).
   */
  function buildSendSharedLinkPayload(targetDeviceId, url, title) {
    const target = String(targetDeviceId || '').trim();
    const cleanUrl = typeof url === 'string' ? url.trim() : '';
    if (!target || !isSyncableUrl(cleanUrl)) {
      return null;
    }
    return {
      target_device_id: target,
      url: cleanUrl,
      title: String(title || '').trim()
    };
  }

  /** Normalize a shared link from the server (snake_case) or realtime. */
  function normalizeSharedLink(raw) {
    if (!raw || typeof raw !== 'object') {
      return null;
    }
    const id = String(raw.id || '');
    const url = typeof raw.url === 'string' ? raw.url.trim() : '';
    if (!id || !url) {
      return null;
    }
    return {
      id,
      url,
      title: String(raw.title || '').trim(),
      senderDeviceId: String(raw.sender_device_id || raw.senderDeviceId || ''),
      senderDeviceName:
        String(raw.sender_device_name || raw.senderDeviceName || '').trim() || 'another device',
      targetDeviceId: String(raw.target_device_id || raw.targetDeviceId || '')
    };
  }

  /** Handled-link records are [{id, at}]; tolerate a bare id list too. */
  function sharedLinkSeenIds(seen) {
    const ids = new Set();
    for (const entry of Array.isArray(seen) ? seen : []) {
      const id = typeof entry === 'string' ? entry : entry && entry.id;
      if (id) {
        ids.add(String(id));
      }
    }
    return ids;
  }

  /**
   * Record a handled link id, pruning entries older than the dedupe
   * TTL and capping the list. Returns a new array; the input (which
   * may be the stored value) is not mutated.
   */
  function rememberSharedLink(seen, linkId, nowMs) {
    const now = typeof nowMs === 'number' ? nowMs : Date.now();
    const kept = [];
    for (const entry of Array.isArray(seen) ? seen : []) {
      const id = typeof entry === 'string' ? entry : entry && entry.id;
      const at = entry && typeof entry.at === 'number' ? entry.at : now;
      if (!id || String(id) === String(linkId)) {
        continue;
      }
      if (now - at > SHARED_LINK_SEEN_TTL_MS) {
        continue;
      }
      kept.push({ id: String(id), at });
    }
    kept.push({ id: String(linkId), at: now });
    return kept.slice(-SHARED_LINK_SEEN_MAX);
  }

  /**
   * What the receiver does with one delivered link:
   * - 'ignore': already handled (realtime + fetch delivered it twice),
   *   malformed, or not an http/https URL — ack it away, never open or
   *   notify. A poison link must not wedge the queue.
   * - 'open': default (Chrome send-to-device behaviour) — the link
   *   opens in a new tab as soon as this device receives it, or on
   *   next startup/fetch when it was offline.
   * - 'notify': only when the user explicitly turned auto-open off.
   */
  function decideSharedLinkAction(link, options) {
    const opts = options || {};
    const normalized = normalizeSharedLink(link);
    if (!normalized || !isSyncableUrl(normalized.url)) {
      return 'ignore';
    }
    if (sharedLinkSeenIds(opts.seen).has(normalized.id)) {
      return 'ignore';
    }
    return opts.autoOpen === false ? 'notify' : 'open';
  }

  /** Notification title/message for a received link. */
  function sharedLinkNotification(link) {
    const normalized = normalizeSharedLink(link) || { url: '', title: '', senderDeviceName: 'another device' };
    return {
      title: `Link from ${normalized.senderDeviceName}`,
      message: normalized.title
        ? `${normalized.title}\n${normalized.url}`
        : normalized.url
    };
  }

  // Received-links inbox: a notification is transient (OS may suppress
  // or auto-dismiss it, and the link is acked once shown), so every
  // notified link is also kept locally until the user opens or
  // dismisses it in the popup. Entries: {id,url,title,senderDeviceName,
  // receivedAt}; pruned after the server TTL, capped.
  const RECEIVED_LINK_TTL_MS = 7 * 24 * 60 * 60 * 1000;
  const RECEIVED_LINK_MAX = 50;

  function pruneReceivedSharedLinks(list, nowMs) {
    const now = typeof nowMs === 'number' ? nowMs : Date.now();
    const kept = [];
    const seen = new Set();
    for (const entry of Array.isArray(list) ? list : []) {
      const normalized = normalizeSharedLink(entry);
      if (!normalized || !isSyncableUrl(normalized.url) || seen.has(normalized.id)) {
        continue;
      }
      const receivedAt = entry && typeof entry.receivedAt === 'number'
        ? entry.receivedAt
        : now;
      if (now - receivedAt > RECEIVED_LINK_TTL_MS) {
        continue;
      }
      seen.add(normalized.id);
      kept.push({ ...normalized, receivedAt });
    }
    return kept.slice(-RECEIVED_LINK_MAX);
  }

  /** Add one received link to the inbox (newest last); input untouched. */
  function addReceivedSharedLink(list, link, nowMs) {
    const normalized = normalizeSharedLink(link);
    if (!normalized || !isSyncableUrl(normalized.url)) {
      return pruneReceivedSharedLinks(list, nowMs);
    }
    const now = typeof nowMs === 'number' ? nowMs : Date.now();
    const without = (Array.isArray(list) ? list : [])
      .filter((entry) => !entry || String(entry.id || '') !== normalized.id);
    return pruneReceivedSharedLinks(
      [...without, { ...normalized, receivedAt: now }], now);
  }

  /** Remove one inbox entry by link id; input untouched. */
  function removeReceivedSharedLink(list, linkId, nowMs) {
    const without = (Array.isArray(list) ? list : [])
      .filter((entry) => !entry || String(entry.id || '') !== String(linkId || ''));
    return pruneReceivedSharedLinks(without, nowMs);
  }

  /** Normalize a server URL for comparison/storage: trim, no trailing slash. */
  function normalizeServerUrl(url) {
    return typeof url === 'string' ? url.trim().replace(/\/+$/, '') : '';
  }

  /**
   * Host match pattern for an optional host-permission request, e.g.
   * https://sync.example.com/* — never a wildcard host. The port is
   * deliberately omitted: Firefox match patterns do not support ports,
   * so a pattern naming one (https://host:8787/*) never matches there
   * and the permission can never be granted — the exact failure a
   * self-hosted user on the default :8787 port hit ("server reachable
   * but host permission not granted" forever, because the server's CORS
   * policy let the test succeed without the grant). A portless pattern
   * matches any port on that scheme+host in both Chrome and Firefox.
   */
  function serverOriginPattern(serverUrl) {
    const parsed = parseUrl(serverUrl);
    if (!parsed || (parsed.protocol !== 'http:' && parsed.protocol !== 'https:')) {
      return null;
    }
    return `${parsed.protocol}//${parsed.hostname}/*`;
  }

  function permissionsApi() {
    const ext =
      typeof browser !== 'undefined' && browser.permissions
        ? browser
        : typeof chrome !== 'undefined' && chrome.permissions
          ? chrome
          : null;
    return ext ? ext.permissions : null;
  }

  /** True when the extension may already talk to this server origin. */
  async function hasServerHostPermission(serverUrl) {
    const pattern = serverOriginPattern(serverUrl);
    const perms = permissionsApi();
    if (!pattern || !perms || typeof perms.contains !== 'function') {
      return false;
    }
    try {
      return !!(await perms.contains({ origins: [pattern] }));
    } catch (e) {
      return false;
    }
  }

  /**
   * Ask for host permission for exactly this server origin. Must be called
   * from a user gesture (pairing / test-connection click). Resolves true when
   * granted (or already held, e.g. localhost), false when declined or the
   * API is unavailable — callers degrade gracefully and still attempt the
   * request, since a CORS-enabled server may answer without the grant.
   */
  async function requestServerHostPermission(serverUrl) {
    const pattern = serverOriginPattern(serverUrl);
    const perms = permissionsApi();
    if (!pattern || !perms || typeof perms.request !== 'function') {
      return false;
    }
    try {
      // Call request() directly, with no awaited contains() first:
      // permissions.request must run inside the user-gesture handler,
      // and an await before it can spend the transient activation so
      // the browser rejects without ever showing the prompt. When the
      // permission is already held, request() resolves true with no
      // prompt shown.
      return !!(await perms.request({ origins: [pattern] }));
    } catch (e) {
      return false;
    }
  }

  /** Decode the exp claim of a JWT device token. Returns epoch ms or null. */
  function decodeTokenExpiryMs(token) {
    if (!token || typeof token !== 'string') {
      return null;
    }
    const parts = token.split('.');
    if (parts.length !== 3) {
      return null;
    }
    try {
      const payload = parts[1].replace(/-/g, '+').replace(/_/g, '/');
      const padded = payload + '='.repeat((4 - (payload.length % 4)) % 4);
      const json = JSON.parse(atob(padded));
      const exp = Number(json && json.exp);
      return Number.isFinite(exp) && exp > 0 ? exp * 1000 : null;
    } catch (e) {
      return null;
    }
  }

  /** Expiry (epoch ms) for a config: stored value first, JWT exp fallback. */
  function configTokenExpiryMs(config) {
    if (!config) {
      return null;
    }
    if (config.tokenExpiresAt) {
      const parsed = Date.parse(config.tokenExpiresAt);
      if (Number.isFinite(parsed)) {
        return parsed;
      }
    }
    return decodeTokenExpiryMs(config.deviceToken);
  }

  // ------------------------------------------------------------------
  // Auth failure classification + honest persisted state.
  //
  // The server distinguishes device_token_expired (heal by refreshing),
  // device_revoked and device_token_invalid (re-pair). syncState carries
  // authState ('expired' | 'revoked' | 'invalid' | null) alongside
  // serverReachable/lastServerError so popup/options/badge never show
  // "Connected" while authed calls fail, and a healthz success cannot
  // mask a dead token by clearing the error.
  // ------------------------------------------------------------------

  const AUTH_CODE_TO_STATE = {
    device_token_expired: 'expired',
    device_revoked: 'revoked',
    device_token_invalid: 'invalid'
  };

  /**
   * Classify an API error as 'expired' | 'revoked' | 'invalid' | null.
   * A legacy server returns a codeless 401: fall back to the locally
   * known expiry (config) so an expired token still heals against it
   * once the server is updated, and anything else reads as invalid.
   */
  function classifyAuthError(error, config) {
    if (!error) {
      return null;
    }
    const code = error.code || (error.body && error.body.code) || null;
    if (code && AUTH_CODE_TO_STATE[code]) {
      return AUTH_CODE_TO_STATE[code];
    }
    if (error.deviceRevoked) {
      return 'revoked';
    }
    if (error.tokenExpired) {
      return 'expired';
    }
    const status = error.statusCode || error.status || 0;
    if (status !== 401) {
      return null;
    }
    const expiryMs = config ? configTokenExpiryMs(config) : null;
    return expiryMs != null && expiryMs <= Date.now() ? 'expired' : 'invalid';
  }

  function authStateMessage(authState) {
    switch (authState) {
      case 'expired':
        return "This device's session expired and could not be renewed automatically. " +
          'Open Settings to pair this browser again.';
      case 'revoked':
        return 'This device was unpaired or its access was revoked on the server. ' +
          'Open Settings to pair this browser again.';
      case 'invalid':
        return 'The server no longer accepts this device token. ' +
          'Open Settings to pair this browser again.';
      default:
        return '';
    }
  }

  /**
   * Non-cryptographic fingerprint so auth-failure notices can be matched
   * to the token that actually failed without sending the token itself
   * between contexts. A notice for a token that has since been rotated
   * or replaced must not clear the new pairing.
   */
  function tokenFingerprint(token) {
    if (!token || typeof token !== 'string') {
      return '';
    }
    let hash = 5381;
    for (let i = 0; i < token.length; i++) {
      hash = ((hash << 5) + hash + token.charCodeAt(i)) >>> 0;
    }
    return `${token.length}:${hash.toString(16)}`;
  }

  /**
   * Persist an auth failure into syncState. When attemptedToken is given
   * and storage now holds a different token, the failure belongs to a
   * superseded credential: skip persisting and return null.
   */
  async function persistAuthFailure(storage, authState, options = {}) {
    if (!storage || !authState) {
      return null;
    }
    const attemptedToken = options.attemptedToken ||
      (options.error && options.error.attemptedToken) || null;
    if (attemptedToken) {
      const config = await storage.getConfig();
      if (config.deviceToken && config.deviceToken !== attemptedToken) {
        // Failure was for a superseded token (rotation/re-pair landed
        // meanwhile); it says nothing about the current pairing.
        return null;
      }
    }
    const message = options.message || authStateMessage(authState);
    await storage.setSyncState({
      authState,
      lastServerError: message,
      // The server answered; it is the credential that failed. Keeping
      // reachable=true lets the UI say "re-pair" instead of the
      // misleading "server unreachable".
      serverReachable: true,
      lastAuthFailureAt: new Date().toISOString()
    });
    return authState;
  }

  /** Clear persisted auth failure after a proven authed success. */
  async function clearAuthFailure(storage) {
    if (!storage) {
      return;
    }
    const state = await storage.getSyncState();
    if (state && (state.authState || state.lastServerError)) {
      await storage.setSyncState({
        authState: null,
        lastServerError: null,
        lastAuthFailureAt: null
      });
    }
  }

  /**
   * Rotate the device token via POST /devices/refresh-token when it expires
   * within the refresh window, and heal it when it has already expired
   * (the server accepts an expired-but-not-revoked token there). The
   * stored token is replaced only after the server returns a new one
   * (rotation revokes the old token server-side, so a failed request
   * leaves the current token untouched). Attempts are throttled via
   * config.lastTokenRefreshAttemptAt so a failing server is not hammered
   * on every sync; options.forceHeal bypasses only the throttle (manual
   * sync must not rotate a fresh token: rotation revokes the old token
   * server-side, so every in-flight call from another context then fails
   * device_revoked and the UI loops a re-pair error over a healthy
   * pairing). options.serverExpired (the server itself said expired)
   * also bypasses the local expiry schedule, for clock skew. One call
   * makes at most one
   * refresh request. Returns the new config, or null when no refresh was
   * needed/performed. Auth-coded failures persist authState before
   * rethrowing, unless another context already rotated the token — then
   * the stored config is adopted and returned as success.
   */
  async function refreshTokenIfNeeded(storage, apiClient, options = {}) {
    if (!storage || !apiClient) {
      return null;
    }
    if (apiClient._tokenRefreshInFlight) {
      return apiClient._tokenRefreshInFlight;
    }
    const forceHeal = options.forceHeal === true;
    const serverExpired = options.serverExpired === true;
    const run = (async () => {
      const config = await storage.getConfig();
      if (!config.serverUrl || !config.deviceToken) {
        return null;
      }
      const expiryMs = configTokenExpiryMs(config);
      const expired = expiryMs != null && expiryMs <= Date.now();
      if (!serverExpired) {
        if (expiryMs == null) {
          // Opaque token with no recorded expiry: nothing to schedule,
          // and rotating it on every manual sync revokes it under the
          // other contexts. A server expired verdict still heals above.
          return null;
        }
        if (!expired && expiryMs - Date.now() > TOKEN_REFRESH_WINDOW_MS) {
          // Fresh token: never rotate, even on manual sync.
          return null;
        }
      }
      if (!forceHeal && !serverExpired) {
        const lastAttempt = Number(config.lastTokenRefreshAttemptAt) || 0;
        const minGap = expired ? TOKEN_HEAL_MIN_GAP_MS : TOKEN_REFRESH_MIN_GAP_MS;
        if (Date.now() - lastAttempt < minGap) {
          return null;
        }
      }
      await storage.setConfig({ lastTokenRefreshAttemptAt: Date.now() });
      apiClient.configure(config.serverUrl, config.deviceToken);
      let response;
      try {
        response = await apiClient.refreshDeviceToken();
      } catch (error) {
        // Another context may have healed/rotated first: our presented
        // token is then revoked, but storage holds its replacement.
        // Adopt it instead of reporting a dead pairing.
        const current = await storage.getConfig();
        if (current.deviceToken && current.deviceToken !== config.deviceToken) {
          apiClient.configure(current.serverUrl, current.deviceToken);
          await clearAuthFailure(storage);
          return current;
        }
        const authState = classifyAuthError(error, config);
        if (authState) {
          await persistAuthFailure(storage, authState, {
            attemptedToken: config.deviceToken
          });
        }
        throw error;
      }
      const deviceToken = response && (response.device_token || response.deviceToken);
      if (!deviceToken) {
        throw new Error('Token refresh returned no device token');
      }
      const updates = {
        deviceToken,
        deviceId: (response.device_id || response.deviceId || config.deviceId || ''),
        tokenExpiresAt: response.expires_at || response.expiresAt || ''
      };
      let next = null;
      try {
        next = await storage.setConfig(updates);
      } finally {
        // The old token is already revoked server-side; even if persisting
        // failed, this session must switch to the new token immediately.
        apiClient.configure(config.serverUrl, deviceToken);
      }
      await storage.setSyncState({
        authState: null,
        lastServerError: null,
        lastAuthFailureAt: null,
        serverReachable: true
      });
      return next || { ...config, ...updates };
    })();
    apiClient._tokenRefreshInFlight = run;
    try {
      return await run;
    } finally {
      apiClient._tokenRefreshInFlight = null;
    }
  }

  // ------------------------------------------------------------------
  // Transient-failure damping for the persisted reachable flag.
  //
  // A single network blip (background wake race, DNS hiccup, fetch
  // abort while the worker is being suspended) used to persist
  // serverReachable=false immediately, painting the red toolbar badge
  // and "Server unreachable" until a manual test happened to clear
  // it — even though the server was never down. Now a network failure
  // only flips the persisted flag after consecutive failures spanning
  // a real window; any success resets the counter. An explicit manual
  // test (options.immediate) still records its verdict at once, and a
  // real auth failure (revoked/expired/invalid) is never damped.
  // ------------------------------------------------------------------

  const SERVER_FAILURE_THRESHOLD = 3;
  const SERVER_FAILURE_WINDOW_MS = 60000;

  /**
   * Record a network-level failure (no HTTP response). Returns the
   * syncState fields written. serverReachable only becomes false once
   * the threshold is met (or immediately for a manual test, or when
   * it was already false); before that the previous reachable value
   * stands and only the counter/error move.
   */
  async function noteServerFailure(storage, message, options = {}) {
    const prior = (await storage.getSyncState()) || {};
    const nowMs = typeof options.nowMs === 'number' ? options.nowMs : Date.now();
    const count = (Number(prior.consecutiveServerFailures) || 0) + 1;
    const firstAt = count > 1 && prior.firstServerFailureAt
      ? prior.firstServerFailureAt
      : nowMs;
    const confirmed = options.immediate === true ||
      prior.serverReachable === false ||
      (count >= SERVER_FAILURE_THRESHOLD &&
        nowMs - firstAt >= SERVER_FAILURE_WINDOW_MS);
    const fields = {
      consecutiveServerFailures: count,
      firstServerFailureAt: firstAt,
      lastServerError: message || 'Server unreachable',
      lastHeartbeatAt: new Date(nowMs).toISOString()
    };
    if (confirmed) {
      fields.serverReachable = false;
    }
    await storage.setSyncState(fields);
    return { ...fields, confirmed };
  }

  /**
   * Record a proven server success: reachable, counter reset. An
   * authed success (options.authenticated) also clears any persisted
   * auth failure; a health-only success leaves authState standing so
   * a dead token is never masked by /healthz answering.
   */
  async function noteServerSuccess(storage, options = {}) {
    const prior = (await storage.getSyncState()) || {};
    const fields = {
      serverReachable: true,
      consecutiveServerFailures: 0,
      firstServerFailureAt: null,
      lastHeartbeatAt: new Date().toISOString()
    };
    if (options.authenticated || !prior.authState) {
      fields.lastServerError = null;
    }
    if (options.authenticated) {
      fields.authState = null;
      fields.lastAuthFailureAt = null;
    }
    await storage.setSyncState(fields);
    return fields;
  }

  /** Force one heal/rotation attempt regardless of schedule/throttle. */
  async function healExpiredToken(storage, apiClient) {
    // Only called after a server expired verdict (or an expired-token
    // notice), so bypass the local schedule as well as the throttle.
    return refreshTokenIfNeeded(storage, apiClient, {
      forceHeal: true,
      serverExpired: true
    });
  }

  /**
   * Prove both halves of "connected": the server answers /healthz AND,
   * when paired, an authed call succeeds with the stored token. An
   * expired token gets exactly one heal attempt plus one authed retry.
   * Persists honest syncState for every outcome (authState survives a
   * healthz success) and returns a result object; never throws for
   * network/auth failures.
   */
  async function verifyServerAndAuth(storage, apiClient, options = {}) {
    const config = await storage.getConfig();
    if (!config.serverUrl) {
      return { ok: false, skipped: true, reachable: false, authenticated: false };
    }
    apiClient.configure(config.serverUrl, config.deviceToken);
    const now = new Date().toISOString();
    let health;
    try {
      health = await apiClient.healthCheck();
    } catch (error) {
      const message = (error && error.message) || 'Server unreachable';
      // Damped: one transient blip must not persist unreachable/badge.
      // A manual test (options.immediate) records its verdict at once.
      const noted = await noteServerFailure(storage, message, {
        immediate: options.immediate === true
      });
      return {
        ok: false, reachable: false, authenticated: false, error: message,
        transient: !noted.confirmed
      };
    }

    if (!config.deviceToken) {
      const prior = await storage.getSyncState();
      await storage.setSyncState({
        serverReachable: true,
        consecutiveServerFailures: 0,
        firstServerFailureAt: null,
        lastHeartbeatAt: now,
        // A revoked pairing stays explained until the user re-pairs.
        lastServerError: prior && prior.authState ? prior.lastServerError : null
      });
      return { ok: true, reachable: true, authenticated: false, health };
    }

    // Server-imposed backoff: do not spend an authed call (or overwrite
    // the honest state) while rate limited. Prior authState stands.
    const rateLimitedForMs = apiClient.rateLimitRemainingMs
      ? apiClient.rateLimitRemainingMs()
      : 0;
    if (rateLimitedForMs > 0) {
      const prior = await storage.getSyncState();
      await storage.setSyncState({
        serverReachable: true,
        lastHeartbeatAt: now
      });
      return {
        ok: !(prior && prior.authState),
        reachable: true,
        authenticated: !(prior && prior.authState),
        authState: (prior && prior.authState) || null,
        rateLimited: true,
        retryAfterMs: rateLimitedForMs,
        health
      };
    }

    const attemptAuthed = async () => {
      await apiClient.getDevices();
    };
    try {
      await attemptAuthed();
    } catch (error) {
      const authState = classifyAuthError(error, config);
      if (authState === 'expired') {
        let healedConfig = null;
        try {
          healedConfig = await healExpiredToken(storage, apiClient);
        } catch (_) {
          healedConfig = null; // authState already persisted by refresh
        }
        if (healedConfig) {
          try {
            await attemptAuthed();
            await storage.setSyncState({
              serverReachable: true,
              consecutiveServerFailures: 0,
              firstServerFailureAt: null,
              lastHeartbeatAt: now,
              lastServerError: null,
              authState: null,
              lastAuthFailureAt: null
            });
            return {
              ok: true, reachable: true, authenticated: true,
              healed: true, healedConfig, health
            };
          } catch (retryError) {
            const retryState = classifyAuthError(retryError, healedConfig);
            if (retryState) {
              await persistAuthFailure(storage, retryState, {
                attemptedToken: healedConfig.deviceToken
              });
              return {
                ok: false, reachable: true, authenticated: false,
                authState: retryState, error: authStateMessage(retryState), health
              };
            }
            const message = (retryError && retryError.message) || 'Server error';
            await storage.setSyncState({
              serverReachable: true, consecutiveServerFailures: 0, firstServerFailureAt: null, lastHeartbeatAt: now, lastServerError: message
            });
            return { ok: false, reachable: true, authenticated: false, error: message, health };
          }
        }
        const state = await storage.getSyncState();
        const finalState = (state && state.authState) || 'expired';
        return {
          ok: false, reachable: true, authenticated: false,
          authState: finalState, error: authStateMessage(finalState), health
        };
      }
      if (authState) {
        await persistAuthFailure(storage, authState, {
          attemptedToken: config.deviceToken
        });
        return {
          ok: false, reachable: true, authenticated: false,
          authState, error: authStateMessage(authState), health
        };
      }
      const message = (error && error.message) || 'Server error';
      await storage.setSyncState({
        serverReachable: true,
        consecutiveServerFailures: 0,
        firstServerFailureAt: null,
        lastHeartbeatAt: now,
        lastServerError: message
      });
      return { ok: false, reachable: true, authenticated: false, error: message, health };
    }

    await storage.setSyncState({
      serverReachable: true,
      consecutiveServerFailures: 0,
      firstServerFailureAt: null,
      lastHeartbeatAt: now,
      lastServerError: null,
      authState: null,
      lastAuthFailureAt: null
    });
    return { ok: true, reachable: true, authenticated: true, health };
  }

  const policy = {
    DEFAULT_SYNC_INTERVAL_MS,
    TOKEN_REFRESH_WINDOW_MS,
    TOKEN_HEAL_MIN_GAP_MS,
    FAVICON_MAX_LENGTH,
    isSyncableUrl,
    isRestrictedUrl,
    isOpenableUrl,
    sanitizeFaviconUrl,
    listOpenTabs,
    captureOpenTabSnapshot,
    mergeRemoteDevices,
    SHARED_LINK_MENU_PREFIX,
    sharedLinkTargets,
    sharedLinkMenuItems,
    sharedLinkTargetFromMenuId,
    sharedLinkFromContext,
    buildSendSharedLinkPayload,
    normalizeSharedLink,
    rememberSharedLink,
    decideSharedLinkAction,
    sharedLinkNotification,
    pruneReceivedSharedLinks,
    addReceivedSharedLink,
    removeReceivedSharedLink,
    normalizeServerUrl,
    serverOriginPattern,
    hasServerHostPermission,
    requestServerHostPermission,
    decodeTokenExpiryMs,
    configTokenExpiryMs,
    classifyAuthError,
    authStateMessage,
    tokenFingerprint,
    persistAuthFailure,
    clearAuthFailure,
    refreshTokenIfNeeded,
    healExpiredToken,
    noteServerFailure,
    noteServerSuccess,
    SERVER_FAILURE_THRESHOLD,
    SERVER_FAILURE_WINDOW_MS,
    verifyServerAndAuth
  };

  globalScope.MySyncPolicy = policy;
  globalScope.isSyncableUrl = isSyncableUrl;
  globalScope.isRestrictedUrl = isRestrictedUrl;
  globalScope.isOpenableUrl = isOpenableUrl;
  globalScope.sanitizeFaviconUrl = sanitizeFaviconUrl;
  globalScope.mergeRemoteDevices = mergeRemoteDevices;
  globalScope.normalizeServerUrl = normalizeServerUrl;
  globalScope.requestServerHostPermission = requestServerHostPermission;
  globalScope.hasServerHostPermission = hasServerHostPermission;
})(typeof self !== 'undefined' ? self : window);
