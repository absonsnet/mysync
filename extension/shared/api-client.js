// API Client - Shared between extension components and server communication
/* global MySyncPolicy */
(function (globalScope) {
  const policy = globalScope.MySyncPolicy || {};
  const sanitizeFaviconUrl = policy.sanitizeFaviconUrl || (() => '');
  class APIClient {
  constructor() {
    this.serverUrl = null;
    this.deviceToken = null;
    this.requestTimeout = 30000; // 30 seconds
    /**
     * Epoch ms until which the server has told us to back off (429 + Retry-After).
     * Enforced here rather than in each caller because a dozen independent
     * timers (fast loop, debounced tab events, alarms, SSE nudges, retries)
     * all funnel through request() — gating any one of them is not enough.
     */
    this._rateLimitedUntil = 0;
    /** Most recent X-Server-Epoch seen; see SyncManager.handleServerEpoch. */
    this.observedServerEpoch = null;
  }

  /** ms remaining on the current server-imposed backoff, 0 when clear. */
  rateLimitRemainingMs() {
    const left = this._rateLimitedUntil - Date.now();
    return left > 0 ? left : 0;
  }

  setServerUrl(url) {
    // Ensure URL doesn't end with slash; empty/null clears it.
    this.serverUrl = url ? String(url).trim().replace(/\/+$/, '') : null;
  }

  setDeviceToken(token) {
    this.deviceToken = token || null;
  }

  /**
   * Set server URL and token together, from the same stored config, so the
   * client can never hold a token paired with a different server's URL.
   */
  configure(serverUrl, deviceToken) {
    this.setServerUrl(serverUrl || null);
    this.setDeviceToken(deviceToken || null);
  }

  /** A fresh client with no token, for pairing/auth requests. */
  static tokenless(serverUrl) {
    const client = new APIClient();
    client.setServerUrl(serverUrl || null);
    return client;
  }

  // Authentication endpoints
  async requestMagicLink(email, deviceName = '') {
    const response = await this.request('POST', '/auth/magic-link', {
      email,
      device_name: deviceName
    });
    return response;
  }

  async activateDevice(token, deviceName, browser) {
    const response = await this.request('POST', '/auth/activate', {
      token
    }, {
      'X-Device-Name': deviceName,
      'X-Browser': browser
    });
    return response;
  }

  // Pairing codes are minted by an already-paired device for its own
  // account; the server requires the device token and binds the code to
  // that account. The email is sent only as a consistency check.
  async requestPairingCode(email) {
    const response = await this.authenticatedRequest('POST', '/auth/pairing', {
      email
    });
    return response;
  }

  async registerDeviceWithPairing(pairingCode, deviceName, browser) {
    const response = await this.request('POST', '/devices/register', {
      pairing_code: pairingCode,
      device_name: deviceName
    }, {
      'X-Device-Name': deviceName,
      'X-Browser': browser
    });
    return response;
  }

  async activateInvite(token, deviceName, browser) {
    const response = await this.request('POST', '/auth/invite', {
      token,
      device_name: deviceName
    }, {
      'X-Device-Name': deviceName,
      'X-Browser': browser
    });
    return response;
  }

  // Device management
  async getDevices() {
    return await this.authenticatedRequest('GET', '/devices');
  }

  async updateDeviceName(deviceId, deviceName) {
    return await this.authenticatedRequest('PUT', `/devices/${deviceId}`, {
      device_name: deviceName
    });
  }

  async revokeDevice(deviceId) {
    return await this.authenticatedRequest('DELETE', `/devices/${deviceId}`);
  }

  // Send link to device. The device list for the chooser is
  // getDevices() above; these queue, fetch, and ack the links.
  async sendSharedLink(targetDeviceId, url, title = '') {
    const payload = policy.buildSendSharedLinkPayload
      ? policy.buildSendSharedLinkPayload(targetDeviceId, url, title)
      : null;
    if (!payload) {
      throw new Error('Only http/https links can be sent to a device');
    }
    return await this.authenticatedRequest('POST', '/shared-links', payload);
  }

  /** Links queued for this device, oldest first: {links: [...]}. */
  async getPendingSharedLinks() {
    const raw = await this.authenticatedRequest('GET', '/shared-links/pending');
    const links = raw && Array.isArray(raw.links) ? raw.links : [];
    return { links };
  }

  /** Delete a handled link server-side so it is never redelivered. */
  async ackSharedLink(linkId) {
    return await this.authenticatedRequest(
      'POST',
      `/shared-links/${encodeURIComponent(String(linkId || ''))}/ack`,
      {}
    );
  }

  /**
   * Rotate this device's token, or heal it when expired-but-not-revoked
   * (the server accepts that token on this endpoint only). Returns
   * {device_token, device_id, expires_at}; the old token is revoked
   * server-side on rotation, so callers must only replace the stored
   * token after this succeeds.
   */
  async refreshDeviceToken() {
    return await this.authenticatedRequest('POST', '/devices/refresh-token', {});
  }

  // Tab sync endpoints
  async uploadSnapshot(snapshotData) {
    const payload = this.normalizeSnapshot(snapshotData);
    return await this.authenticatedRequest('POST', '/tabs/snapshot', payload);
  }

  async uploadEvents(eventsData) {
    const payload = this.normalizeEvents(eventsData);
    const raw = await this.authenticatedRequest('POST', '/tabs/events', payload);
    const out = this.normalizeEventsResponse(raw);
    if (typeof logger !== 'undefined' && logger.info) {
      logger.info('[MySync:history] POST /tabs/events', {
        sent: (payload && payload.events && payload.events.length) || 0,
        applied: out.appliedCount,
        conflicts: out.conflictsCreated,
        acknowledged: out.acknowledged,
        failed: out.failedCount,
        serverVersion: out.serverVersion
      });
    }
    return out;
  }

  async getCurrentTabs(sinceVersion = 0) {
    const params = sinceVersion > 0 ? `?since=${sinceVersion}` : '';
    return await this.authenticatedRequest('GET', `/tabs/current${params}`, null, {}, 15000);
  }

  // History
  async getHistory(options = {}) {
    const params = new URLSearchParams();
    if (options.deviceId) params.append('device_id', options.deviceId);
    if (options.from) params.append('from', options.from);
    if (options.to) params.append('to', options.to);
    if (options.limit) params.append('limit', options.limit);
    if (options.cursor) params.append('cursor', options.cursor);

    const query = params.toString();
    const url = `/history${query ? '?' + query : ''}`;

    const raw = await this.authenticatedRequest('GET', url, null, {}, 15000);
    if (!raw || typeof raw !== 'object' || Array.isArray(raw)) {
      logger.warn('[MySync:history] GET /history unexpected body', raw);
      return { items: [], nextCursor: null };
    }
    const items = Array.isArray(raw.items) ? raw.items : [];
    if (typeof logger !== 'undefined' && logger.info) {
      logger.info('[MySync:history] GET /history', {
        count: items.length,
        deviceId: options.deviceId || null,
        limit: options.limit
      });
    }
    return { ...raw, items };
  }

  async clearHistory() {
    return await this.authenticatedRequest('POST', '/history/clear');
  }

  /** Remove tab history, live tabs, and bookmarks from the server for this account (devices stay paired). */
  async purgeSyncedData() {
    return await this.authenticatedRequest('POST', '/account/purge-synced-data', {});
  }

  /**
   * Tab sessions across devices (opened, last active, close event, still open).
   * @param {object} [options]
   * @param {string} [options.deviceId]
   * @param {string} [options.status] all | open | closed
   * @param {string} [options.title] LIKE filter (server)
   * @param {string} [options.url] LIKE filter (server)
   * @param {string} [options.openedFrom] [options.openedTo] RFC3339
   * @param {string} [options.closedFrom] [options.closedTo]
   * @param {string} [options.sort] opened_desc | opened_asc | last_active_desc | last_active_asc | closed_desc | closed_asc
   */
  async getHistorySessions(options = {}) {
    const params = new URLSearchParams();
    if (options.deviceId) params.append('device_id', options.deviceId);
    if (options.status && options.status !== 'all') params.append('status', options.status);
    if (options.title) params.append('title', options.title);
    if (options.url) params.append('url', options.url);
    if (options.openedFrom) params.append('opened_from', options.openedFrom);
    if (options.openedTo) params.append('opened_to', options.openedTo);
    if (options.closedFrom) params.append('closed_from', options.closedFrom);
    if (options.closedTo) params.append('closed_to', options.closedTo);
    if (options.sort) params.append('sort', options.sort);
    if (options.limit != null) params.append('limit', String(options.limit));
    if (options.offset != null) params.append('offset', String(options.offset));
    const q = params.toString();
    return await this.authenticatedRequest(
      'GET',
      `/history/sessions${q ? '?' + q : ''}`,
      null,
      {},
      60000
    );
  }

  /**
   * Aggregated visit sessions from tab_history (URL + time merge).
   * @param {object} [options]
   * @param {string} [options.deviceId]
   * @param {string} [options.from] ISO or RFC3339
   * @param {string} [options.to]
   * @param {string} [options.search] substring for URL/title
   * @param {number} [options.limit] max 1000, default 200
   */
  async getHistoryVisits(options = {}) {
    const params = new URLSearchParams();
    if (options.deviceId) params.append('device_id', options.deviceId);
    if (options.from) params.append('from', options.from);
    if (options.to) params.append('to', options.to);
    if (options.search) params.append('search', options.search);
    if (options.limit) params.append('limit', String(options.limit));
    const q = params.toString();
    return await this.authenticatedRequest(
      'GET',
      `/history/visits${q ? '?' + q : ''}`,
      null,
      {},
      20000
    );
  }

  // Bookmarks (full tree; optimistic version on PUT)
  async getBookmarks() {
    return await this.authenticatedRequest('GET', '/bookmarks', null, {}, 20000);
  }

  /**
   * @param {object} body
   * @param {number} [body.baseVersion] if omitted, server may treat as 0
   * @param {Array<{id:string,title:string,position:number,url?:string,parentId?:string}>} body.nodes
   */
  async putBookmarks(body) {
    const payload = { ...(body || {}) };
    const nodes = Array.isArray(payload.nodes) ? payload.nodes : [];
    // An intentionally empty tree still carries the four root anchors, so
    // "empty" means no non-root nodes. Only then may allow_empty be sent;
    // the server rejects an empty upload without it, which protects against
    // an accidental blank payload wiping the account's bookmarks.
    const hasContent = nodes.some(
      (n) => n && !(typeof n.id === 'string' && n.id.startsWith('mysync-root-'))
    );
    if (!hasContent) {
      payload.allow_empty = true;
    } else {
      delete payload.allow_empty;
    }
    return await this.authenticatedRequest('PUT', '/bookmarks', payload, {}, 60000);
  }

  // Quota
  async getQuota() {
    const quota = await this.authenticatedRequest('GET', '/quota');
    return this.normalizeQuota(quota);
  }

  // Real-time endpoints (for future use)
  getWebSocketUrl() {
    if (!this.serverUrl || !this.deviceToken) {
      throw new Error('Server URL and device token required');
    }
    
    const wsUrl = this.serverUrl.replace(/^https?:/, 'wss:').replace(/^http:/, 'ws:');
    return `${wsUrl}/realtime/ws?token=${encodeURIComponent(this.deviceToken)}`;
  }

  getSSEUrl() {
    if (!this.serverUrl || !this.deviceToken) {
      throw new Error('Server URL and device token required');
    }
    
    return `${this.serverUrl}/realtime/sse?token=${encodeURIComponent(this.deviceToken)}`;
  }

  // Health check — short timeout so UI does not sit on "checking" for 30s when the host is down
  async healthCheck() {
    return await this.request('GET', '/healthz', null, {}, 5000);
  }

  // Private methods
  async authenticatedRequest(
    method,
    path,
    body = null,
    additionalHeaders = {},
    timeoutMs = null
  ) {
    if (!this.deviceToken) {
      throw new Error('Device token required for authenticated requests');
    }

    const headers = {
      'Authorization': `Bearer ${this.deviceToken}`,
      ...additionalHeaders
    };

    return await this.request(method, path, body, headers, timeoutMs);
  }

  async request(method, path, body = null, additionalHeaders = {}, timeoutMs = null) {
    if (!this.serverUrl) {
      throw new Error('Server URL not configured');
    }

    // Health checks are unauthenticated and unlimited; everything else waits
    // out the window locally instead of spending another 429 to learn the same.
    const gate = path === '/healthz' ? 0 : this.rateLimitRemainingMs();
    if (gate > 0) {
      const gated = new APIError('Rate limit exceeded', 429);
      gated.rateLimited = true;
      gated.retryAfterMs = gate;
      throw gated;
    }

    const url = `${this.serverUrl}${path}`;
    const headers = {
      'Content-Type': 'application/json',
      ...additionalHeaders
    };

    const t =
      typeof timeoutMs === 'number' && timeoutMs > 0 ? timeoutMs : this.requestTimeout;

    const options = {
      method,
      headers,
      signal: AbortSignal.timeout(t),
      // Never resend bodies (tabs/bookmarks/pairing) to a redirect
      // target; the configured server answers directly.
      redirect: 'error'
    };

    if (body && method !== 'GET') {
      options.body = JSON.stringify(body);
    }

    logger.log(`API Request: ${method} ${url}`);

    try {
      const response = await fetch(url, options);

      // Stamped on every response, so a database reset is visible on the next
      // request rather than the next heartbeat.
      const epoch = response.headers.get('X-Server-Epoch');
      if (epoch) {
        this.observedServerEpoch = epoch;
      }

      if (!response.ok) {
        let errorMessage = `HTTP ${response.status}`;
        let errorBody = null;
        try {
          const contentType = response.headers.get('content-type');
          const tryJson =
            (contentType && contentType.includes('application/json')) ||
            response.status === 401;
          if (tryJson) {
            errorBody = await response.json();
            if (errorBody && errorBody.error) {
              errorMessage = errorBody.error;
            }
          }
        } catch (e) {
          errorMessage = response.statusText || errorMessage;
        }
        const err = new APIError(errorMessage, response.status);
        if (response.status === 429) {
          const ra = parseInt(response.headers.get('Retry-After') || '', 10);
          const waitMs = Number.isFinite(ra) && ra > 0
            ? Math.min(ra * 1000, 15 * 60 * 1000)
            : 60000;
          this._rateLimitedUntil = Date.now() + waitMs;
          err.rateLimited = true;
          err.retryAfterMs = waitMs;
        }
        if (errorBody) {
          err.body = errorBody;
          if (errorBody.code) {
            err.code = errorBody.code;
          }
        }
        if (response.status === 401 && errorBody && errorBody.code) {
          // Distinct server codes: expired heals by refreshing, revoked
          // and invalid require re-pairing. A codeless 401 (legacy
          // server) is left unclassified here; policy.classifyAuthError
          // falls back to the locally known expiry.
          const authStateByCode = {
            device_token_expired: 'expired',
            device_revoked: 'revoked',
            device_token_invalid: 'invalid'
          };
          err.authState = authStateByCode[errorBody.code] || null;
          // Token actually presented, so callers can tell a failure for
          // a superseded token from one for the current pairing instead
          // of re-reading config after a rotation/re-pair landed.
          const presentedHeader = headers.Authorization || headers.authorization || '';
          err.attemptedToken = presentedHeader.startsWith('Bearer ')
            ? presentedHeader.slice('Bearer '.length)
            : null;
          err.deviceRevoked = err.authState === 'revoked';
          err.tokenExpired = err.authState === 'expired';
          // Notify the background so it can heal (expired) or tear down /
          // persist the honest state (revoked/invalid) even when the
          // failing call came from popup/options/bookmarks. The refresh
          // endpoint itself is exempt: its caller owns the outcome, and
          // notifying would loop heal attempts. The fingerprint lets the
          // background ignore notices for a token already replaced.
          if (err.authState && path !== '/devices/refresh-token') {
            try {
              const authHeader = headers.Authorization || headers.authorization || '';
              const presented = authHeader.startsWith('Bearer ')
                ? authHeader.slice('Bearer '.length)
                : this.deviceToken;
              const fingerprint = policy.tokenFingerprint
                ? policy.tokenFingerprint(presented)
                : '';
              const g =
                typeof self !== 'undefined'
                  ? self
                  : typeof globalThis !== 'undefined'
                    ? globalThis
                    : null;
              if (g && typeof g.mySyncNotifyAuthFailure === 'function') {
                void Promise.resolve(
                  g.mySyncNotifyAuthFailure(errorBody.code, errorMessage, fingerprint)
                ).catch(() => {});
              } else if (g && err.deviceRevoked &&
                         typeof g.mySyncNotifyDeviceRevoked === 'function') {
                void Promise.resolve(g.mySyncNotifyDeviceRevoked()).catch(() => {});
              } else {
                const br =
                  typeof browser !== 'undefined' && browser.runtime ? browser : null;
                const cr = typeof chrome !== 'undefined' && chrome.runtime ? chrome : null;
                const rt = br || cr;
                if (rt && rt.runtime && rt.runtime.sendMessage) {
                  void rt.runtime.sendMessage({
                    type: err.deviceRevoked ? 'LOCAL_DEVICE_REVOKED' : 'LOCAL_AUTH_FAILED',
                    reason: 'http_401',
                    code: errorBody.code,
                    tokenFingerprint: fingerprint
                  });
                }
              }
            } catch (_) {
              // not in extension context or messaging unavailable
            }
          }
        }
        throw err;
      }

      // Handle empty responses
      const contentType = response.headers.get('content-type');
      if (contentType && contentType.includes('application/json')) {
        return await response.json();
      } else {
        return await response.text();
      }

    } catch (error) {
      if (error.name === 'AbortError') {
        throw new Error('Request timeout');
      } else if (error instanceof APIError) {
        throw error;
      } else {
        throw new Error(`Network error: ${error.message}`);
      }
    }
  }

  // Utility methods
  isConfigured() {
    return !!(this.serverUrl && this.deviceToken);
  }

  getConfiguration() {
    return {
      serverUrl: this.serverUrl,
      hasToken: !!this.deviceToken
    };
  }

  normalizeSnapshot(snapshotData) {
    const tabs = (snapshotData?.tabs || []).map((tab) => ({
      tab_id: tab.tabId ?? tab.tab_id ?? 0,
      url: tab.url,
      title: tab.title || '',
      favicon_url: sanitizeFaviconUrl(tab.faviconUrl || tab.favicon_url || ''),
      window_id: tab.windowId ?? tab.window_id ?? 0,
      pinned: !!tab.pinned,
      discarded: !!tab.discarded,
      last_active_at: tab.lastActiveAt || tab.last_active_at || new Date().toISOString()
    }));

    const baseVersion = snapshotData?.baseVersion ?? snapshotData?.base_version;

    const payload = {
      version: snapshotData?.version || Date.now(),
      tabs
    };
    if (typeof baseVersion === 'number' && baseVersion > 0) {
      payload.base_version = baseVersion;
    }
    // Only an explicitly intentional empty upload may carry allow_empty;
    // an accidental empty snapshot stays rejectable by the server.
    if (tabs.length === 0 &&
        (snapshotData?.allowEmpty === true || snapshotData?.allow_empty === true)) {
      payload.allow_empty = true;
    }
    return payload;
  }

  normalizeEvents(eventsData) {
    const events = (eventsData?.events || []).map((event) => {
      const cid =
        event.clientTabId ?? event.client_tab_id ?? event.tabId ?? event.tab_id;
      const idNum = cid != null ? Number(cid) : 0;
      const base = {
        event_type: event.eventType || event.event_type,
        url: event.url,
        title: event.title || '',
        favicon_url: sanitizeFaviconUrl(event.faviconUrl || event.favicon_url || ''),
        window_id: event.windowId ?? event.window_id ?? 0,
        tab_correlation_id: event.tabCorrelationId || event.tab_correlation_id || '',
        occurred_at: event.occurredAt || event.occurred_at || new Date().toISOString(),
        update_triggers: event.updateTriggers || event.update_triggers || ''
      };
      if (idNum > 0) {
        base.client_tab_id = idNum;
      }
      return base;
    });

    return { events };
  }

  /**
   * Server JSON uses snake_case; keep camelCase for extension code and logging.
   */
  normalizeEventsResponse(raw) {
    if (!raw || typeof raw !== 'object') {
      return {
        acknowledged: false,
        appliedCount: 0,
        conflictsCreated: 0,
        serverVersion: 0
      };
    }
    const failedEvents = (raw.failed_events ?? raw.failedEvents ?? []).map((f) => ({
      index: f.index,
      eventType: f.event_type ?? f.eventType ?? '',
      tabCorrelationId: f.tab_correlation_id ?? f.tabCorrelationId ?? '',
      error: f.error || '',
      retryable: f.retryable !== false
    }));
    return {
      acknowledged: raw.acknowledged !== false,
      appliedCount: raw.applied_count ?? raw.appliedCount ?? 0,
      conflictsCreated: raw.conflicts_created ?? raw.conflictsCreated ?? 0,
      serverVersion: raw.server_version ?? raw.serverVersion ?? 0,
      failedCount: raw.failed_count ?? raw.failedCount ?? failedEvents.length,
      failedEvents
    };
  }

  normalizeQuota(quota) {
    if (!quota || typeof quota !== 'object') {
      return quota;
    }

    const usageBytes = quota.usageBytes ?? quota.usage_bytes ?? 0;
    const limitMB = quota.limitMB ?? quota.limit_mb ?? 0;
    const usageMB = quota.usageMB ?? quota.usage_mb ?? Math.floor(usageBytes / (1024 * 1024));

    return {
      status: quota.status,
      usageBytes,
      usageMB,
      limitMB,
      tabHistoryCount: quota.tabHistoryCount ?? quota.tab_history_count ?? 0,
      tabHistoryBytesSum: quota.tabHistoryBytesSum ?? quota.tab_history_bytes_sum ?? 0,
      avgEventBytes: quota.avgEventBytes ?? quota.avg_event_bytes ?? 0,
      recentEvents: quota.recentEvents ?? quota.recent_events ?? []
    };
  }
  }

// Custom error class for API errors
  class APIError extends Error {
  constructor(message, statusCode) {
    super(message);
    this.name = 'APIError';
    this.statusCode = statusCode;
    /** @type {object|null} Parsed JSON body when the server returned one */
    this.body = null;
    /** @type {string|null} Server error code when present, e.g. device_revoked */
    this.code = null;
    this.deviceRevoked = false;
    this.tokenExpired = false;
    /** @type {string|null} 'expired' | 'revoked' | 'invalid' for coded 401s */
    this.authState = null;
    /** @type {boolean} Set for HTTP 429 (server or local gate) */
    this.rateLimited = false;
    /** @type {number} Suggested wait before retrying, from Retry-After */
    this.retryAfterMs = 0;
  }
  }

// Browser detection utility — in Firefox, `chrome` is also defined for
// WebExtension compatibility, so we must test `browser` first.
  function detectBrowser() {
  if (typeof navigator !== 'undefined' && navigator.userAgent) {
    const ua = navigator.userAgent.toLowerCase();
    if (ua.includes('firefox')) return 'firefox';
    if (ua.includes('edg/')) return 'edge';
    if (ua.includes('chrome')) return 'chrome';
    if (ua.includes('safari')) return 'safari';
  }
  if (typeof browser !== 'undefined' && browser.runtime) {
    return 'firefox';
  }
  if (typeof chrome !== 'undefined' && chrome.runtime) {
    return 'chrome';
  }
  return 'unknown';
  }

// URL validation utility
  function isValidServerUrl(url) {
  try {
    const parsed = new URL(url);
    return parsed.protocol === 'https:' || parsed.protocol === 'http:';
  } catch (error) {
    return false;
  }
  }

  globalScope.APIClient = APIClient;
  globalScope.APIError = APIError;
  globalScope.detectBrowser = detectBrowser;
  globalScope.isValidServerUrl = isValidServerUrl;
})(typeof self !== 'undefined' ? self : window);
