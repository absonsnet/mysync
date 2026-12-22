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
    if (options.attemptedToken) {
      const config = await storage.getConfig();
      if (config.deviceToken && config.deviceToken !== options.attemptedToken) {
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
   * on every sync; options.forceHeal bypasses the throttle and the
   * expiry schedule for explicit user action (manual sync, test
   * connection, first auth-failure notice). One call makes at most one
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
    const run = (async () => {
      const config = await storage.getConfig();
      if (!config.serverUrl || !config.deviceToken) {
        return null;
      }
      const expiryMs = configTokenExpiryMs(config);
      const expired = expiryMs != null && expiryMs <= Date.now();
      if (!forceHeal) {
        if (expiryMs == null) {
          // Opaque token with no recorded expiry: nothing to schedule.
          return null;
        }
        if (!expired && expiryMs - Date.now() > TOKEN_REFRESH_WINDOW_MS) {
          return null;
        }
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

  /** Force one heal/rotation attempt regardless of schedule/throttle. */
  async function healExpiredToken(storage, apiClient) {
    return refreshTokenIfNeeded(storage, apiClient, { forceHeal: true });
  }

  /**
   * Prove both halves of "connected": the server answers /healthz AND,
   * when paired, an authed call succeeds with the stored token. An
   * expired token gets exactly one heal attempt plus one authed retry.
   * Persists honest syncState for every outcome (authState survives a
   * healthz success) and returns a result object; never throws for
   * network/auth failures.
   */
  async function verifyServerAndAuth(storage, apiClient) {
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
      await storage.setSyncState({
        serverReachable: false,
        lastHeartbeatAt: now,
        lastServerError: message
      });
      return { ok: false, reachable: false, authenticated: false, error: message };
    }

    if (!config.deviceToken) {
      const prior = await storage.getSyncState();
      await storage.setSyncState({
        serverReachable: true,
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
              serverReachable: true, lastHeartbeatAt: now, lastServerError: message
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
        lastHeartbeatAt: now,
        lastServerError: message
      });
      return { ok: false, reachable: true, authenticated: false, error: message, health };
    }

    await storage.setSyncState({
      serverReachable: true,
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
    mergeRemoteDevices,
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
