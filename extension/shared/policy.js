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

  function deviceIdOf(device) {
    if (!device || typeof device !== 'object') {
      return '';
    }
    return String(device.device_id || device.deviceId || device.id || '');
  }

  function deviceHasTabs(device) {
    return !!device && Array.isArray(device.tabs) && device.tabs.length > 0;
  }

  /**
   * Merge a /tabs/current response into the cached remote-device list.
   *
   * A full pull (sinceVersion 0) is authoritative: devices the server no
   * longer returns, and devices with no tabs, are gone. An incremental pull
   * unions by device id — incoming devices replace their cached entry, an
   * incoming device with no tabs removes its entry, and cached devices the
   * response does not mention are kept. In particular an incremental
   * response sharing no ids with the cache is NOT treated as a server reset:
   * it usually just means a different device changed. (A real database reset
   * is detected from the server epoch, and the next full pull prunes.)
   */
  function mergeRemoteDevices(existing, incoming, sinceVersion) {
    const cleanIncoming = (Array.isArray(incoming) ? incoming : []).filter(
      (d) => deviceIdOf(d) !== ''
    );
    if (!sinceVersion || sinceVersion <= 0) {
      return cleanIncoming.filter(deviceHasTabs);
    }
    const byId = new Map();
    for (const device of Array.isArray(existing) ? existing : []) {
      const id = deviceIdOf(device);
      if (id && deviceHasTabs(device)) {
        byId.set(id, device);
      }
    }
    for (const device of cleanIncoming) {
      const id = deviceIdOf(device);
      if (deviceHasTabs(device)) {
        byId.set(id, device);
      } else {
        byId.delete(id);
      }
    }
    return Array.from(byId.values());
  }

  /** Normalize a server URL for comparison/storage: trim, no trailing slash. */
  function normalizeServerUrl(url) {
    return typeof url === 'string' ? url.trim().replace(/\/+$/, '') : '';
  }

  /**
   * Exact-origin match pattern for an optional host-permission request,
   * e.g. https://sync.example.com:8443/* — never a wildcard host.
   */
  function serverOriginPattern(serverUrl) {
    const parsed = parseUrl(serverUrl);
    if (!parsed || (parsed.protocol !== 'http:' && parsed.protocol !== 'https:')) {
      return null;
    }
    const port = parsed.port ? `:${parsed.port}` : '';
    return `${parsed.protocol}//${parsed.hostname}${port}/*`;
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
      if (typeof perms.contains === 'function' &&
          (await perms.contains({ origins: [pattern] }))) {
        return true;
      }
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

  /**
   * Rotate the device token via POST /devices/refresh-token when it expires
   * within the refresh window. The stored token is replaced only after the
   * server returns a new one (rotation revokes the old token server-side, so
   * a failed request leaves the current token untouched and still valid).
   * Attempts are throttled via config.lastTokenRefreshAttemptAt so a failing
   * server is not hammered on every sync. Returns the new config, or null
   * when no refresh was needed/performed.
   */
  async function refreshTokenIfNeeded(storage, apiClient) {
    if (!storage || !apiClient) {
      return null;
    }
    if (apiClient._tokenRefreshInFlight) {
      return apiClient._tokenRefreshInFlight;
    }
    const run = (async () => {
      const config = await storage.getConfig();
      if (!config.serverUrl || !config.deviceToken) {
        return null;
      }
      const expiryMs = configTokenExpiryMs(config);
      if (expiryMs == null) {
        // Opaque token with no recorded expiry: nothing to schedule against.
        return null;
      }
      if (expiryMs - Date.now() > TOKEN_REFRESH_WINDOW_MS) {
        return null;
      }
      const lastAttempt = Number(config.lastTokenRefreshAttemptAt) || 0;
      if (Date.now() - lastAttempt < TOKEN_REFRESH_MIN_GAP_MS) {
        return null;
      }
      await storage.setConfig({ lastTokenRefreshAttemptAt: Date.now() });
      apiClient.configure(config.serverUrl, config.deviceToken);
      const response = await apiClient.refreshDeviceToken();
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
      return next || { ...config, ...updates };
    })();
    apiClient._tokenRefreshInFlight = run;
    try {
      return await run;
    } finally {
      apiClient._tokenRefreshInFlight = null;
    }
  }

  const policy = {
    DEFAULT_SYNC_INTERVAL_MS,
    TOKEN_REFRESH_WINDOW_MS,
    FAVICON_MAX_LENGTH,
    isSyncableUrl,
    isRestrictedUrl,
    isOpenableUrl,
    sanitizeFaviconUrl,
    mergeRemoteDevices,
    normalizeServerUrl,
    serverOriginPattern,
    hasServerHostPermission,
    requestServerHostPermission,
    decodeTokenExpiryMs,
    configTokenExpiryMs,
    refreshTokenIfNeeded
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
