// Storage Manager - Handles extension data persistence
/* global MySyncPolicy */
(function (globalScope) {
  const ext = typeof browser !== 'undefined' ? browser : chrome;
  const policy = globalScope.MySyncPolicy || {};
  const DEFAULT_SYNC_INTERVAL_MS = policy.DEFAULT_SYNC_INTERVAL_MS || 300000;
  const normalizeServerUrl =
    policy.normalizeServerUrl ||
    ((url) => (typeof url === 'string' ? url.trim().replace(/\/+$/, '') : ''));

  /** Deep copy for JSON-shaped storage values (structuredClone where present). */
  function cloneValue(value) {
    if (value === null || typeof value !== 'object') {
      return value;
    }
    if (typeof structuredClone === 'function') {
      return structuredClone(value);
    }
    return JSON.parse(JSON.stringify(value));
  }

  function isPlainObject(value) {
    return !!value && typeof value === 'object' && !Array.isArray(value);
  }

  class StorageManager {
  constructor() {
    this.cache = new Map();
    this.cacheExpiry = 60000; // 1 minute cache
  }

  configDefaults() {
    return {
      serverUrl: '',
      deviceToken: '',
      deviceId: '',
      /** RFC3339 expiry of deviceToken, when the server reported one. */
      tokenExpiresAt: '',
      /** Epoch ms of the last token-refresh attempt (throttle). */
      lastTokenRefreshAttemptAt: 0,
      deviceName: '',
      email: '',
      syncEnabled: true,
      // One default everywhere; see MySyncPolicy.DEFAULT_SYNC_INTERVAL_MS.
      syncInterval: DEFAULT_SYNC_INTERVAL_MS,
      enableRealtime: true,
      bookmarkSyncEnabled: true,
      /** bidirectional | upload_only | download_only */
      bookmarkSyncDirection: 'bidirectional',
      /**
       * auto_merge | use_server | use_local | prompt | auto_prefer
       *
       * auto_merge is the default and the only one that behaves like a real
       * sync engine: the two trees are merged node by node. The others resolve
       * a conflict by throwing away one whole side, which is why "prompt" used
       * to interrupt the user for edits nothing was actually fighting over.
       */
      bookmarkConflictAction: 'auto_merge',
      /** server_wins | local_wins — used when bookmarkConflictAction is auto_prefer */
      bookmarkAutoResolution: 'server_wins',
      /**
       * Automatic local_wins silently discards the other device's tree, so it
       * stays inert until the user confirms once (set by the conflict prompt).
       */
      bookmarkLocalWinsAcknowledged: false,
      /** match_server (remove locals missing from server) | keep_local */
      bookmarkDeletePolicy: 'match_server',
      /**
       * Remove folders left with no bookmarks after sync/local edits.
       * Default off: intentionally empty folders are legitimate.
       */
      autoRemoveEmptyBookmarkFolders: false,
      /** When true (default), after sync recover gaps using browser history API. */
      historyBackfillEnabled: true,
      /** Whether to sync history (GET /history cache + browser history backfill). */
      historySyncEnabled: true,
      /**
       * Send-link-to-device: open received links in a tab immediately
       * (Chrome send-to-device behaviour, the default). Turning it off
       * switches to a click-to-open notification + popup inbox. An
       * explicitly stored false is honoured; only the unset default
       * changed.
       */
      sharedLinkAutoOpen: true,
      /** auto | light | dark (options/popup theme). */
      theme: 'auto'
    };
  }

  async getConfig() {
    const stored = await this.get('config', {});
    // Merge defaults under the stored value so a config written by an older
    // version (missing newer keys) still yields a complete config instead of
    // each caller inventing its own fallback.
    return { ...this.configDefaults(), ...(isPlainObject(stored) ? stored : {}) };
  }

  /**
   * Merge into the stored config rather than replacing it. Several callers pass
   * a single key (e.g. `{ bookmarkConflictAction: 'prompt' }`); with a straight
   * replace those calls silently erased serverUrl, deviceToken and the rest,
   * unpairing the device as a side effect of changing one bookmark setting.
   *
   * Pairing guard, enforced here so EVERY settings-save path is covered: a
   * device token belongs to one (serverUrl, email) account. If either changes
   * without a fresh token arriving in the same write, the old token/device id
   * are cleared — otherwise a pairing flow that saves the new server before
   * authenticating would leave the background syncing the old token (and the
   * user's tabs) to the new server. A write that carries the old token
   * unchanged alongside a new server/email (a stale full-config copy) is
   * treated the same way. Returns the resulting config.
   */
  async setConfig(config) {
    const updates = isPlainObject(config) ? { ...config } : {};
    for (const key of Object.keys(updates)) {
      if (updates[key] === undefined) {
        delete updates[key];
      }
    }
    const current = await this.getConfig();
    if (typeof updates.serverUrl === 'string') {
      updates.serverUrl = normalizeServerUrl(updates.serverUrl);
    }
    const serverChanged =
      typeof updates.serverUrl === 'string' &&
      normalizeServerUrl(updates.serverUrl) !== normalizeServerUrl(current.serverUrl);
    const emailChanged =
      typeof updates.email === 'string' &&
      updates.email.trim().toLowerCase() !== String(current.email || '').trim().toLowerCase();
    const freshToken =
      typeof updates.deviceToken === 'string' &&
      updates.deviceToken !== '' &&
      updates.deviceToken !== current.deviceToken;
    let pairingCleared = false;
    if ((serverChanged || emailChanged) && current.deviceToken && !freshToken) {
      updates.deviceToken = '';
      updates.deviceId = '';
      updates.tokenExpiresAt = '';
      pairingCleared = true;
    }
    if (updates.deviceToken === '') {
      if (updates.deviceId === undefined) updates.deviceId = '';
      if (updates.tokenExpiresAt === undefined) updates.tokenExpiresAt = '';
      pairingCleared = pairingCleared || !!current.deviceToken;
    }
    if (freshToken && updates.tokenExpiresAt === undefined) {
      // A new token's expiry is unknown until recorded/decoded; never keep
      // the previous token's expiry attached to it.
      updates.tokenExpiresAt = '';
    }
    const next = { ...current, ...updates };
    await this.set('config', next);
    if (pairingCleared) {
      await this.setDeviceInfo({ id: null, registeredAt: null });
    }
    return next;
  }

  // Tab data management
  async getTabSnapshot() {
    return await this.get('tabSnapshot', []);
  }

  async setTabSnapshot(tabs) {
    await this.set('tabSnapshot', tabs);
  }

  // Per-tab id → { url, title, faviconUrl, windowId } for close correlation (survives restarts)
  async getTabCache() {
    return await this.get('tabCache', {});
  }

  async setTabCache(cache) {
    await this.set('tabCache', cache);
  }

  async getQueuedEvents() {
    return await this.get('queuedEvents', []);
  }

  async setQueuedEvents(events) {
    await this.set('queuedEvents', events);
  }

  async clearQueuedEvents() {
    await this.remove('queuedEvents');
  }

  // Remote tabs from other devices
  async getRemoteTabs() {
    return await this.get('remoteTabs', []);
  }

  async setRemoteTabs(devices) {
    await this.set('remoteTabs', devices);
    await this.set('remoteTabsUpdated', Date.now());
  }

  async getRemoteTabsAge() {
    const updated = await this.get('remoteTabsUpdated', 0);
    return Date.now() - updated;
  }

  /** Timestamp (ms) when remote tab snapshot was last written */
  async getRemoteTabsUpdatedAt() {
    return await this.get('remoteTabsUpdated', 0);
  }

  // Last good history list from API — used when offline
  async getBookmarkIdMaps() {
    return await this.get('bookmarkIdMaps', { nativeToUUID: {}, uuidToNative: {}, slotOverride: {} });
  }

  /**
   * @param {{ nativeToUUID?: object, uuidToNative?: object, slotOverride?: object }} p
   * slotOverride maps a node UUID -> the root slot it semantically belongs to
   * (e.g. 'menu') when this browser has no native root for that slot and the
   * node was collapsed into Other Bookmarks. It keeps the item tagged so the
   * other browser restores it to its real root.
   */
  async setBookmarkIdMaps(p) {
    const cur = await this.getBookmarkIdMaps();
    await this.set('bookmarkIdMaps', {
      nativeToUUID: p.nativeToUUID != null ? p.nativeToUUID : cur.nativeToUUID,
      uuidToNative: p.uuidToNative != null ? p.uuidToNative : cur.uuidToNative,
      slotOverride: p.slotOverride != null ? p.slotOverride : (cur.slotOverride || {})
    });
  }

  async getBookmarkSyncState() {
    return await this.get('bookmarkSyncState', {
      lastServerVersion: 0,
      localDirty: false,
      lastSyncedAt: null,
      lastError: null,
      /**
       * The server tree as of lastServerVersion. Merge base for three-way
       * conflict resolution; null means "no base", and the merge then treats
       * every difference as an addition rather than a deletion.
       */
      lastServerNodes: null,
      /** UUIDs the server has reported deleted; never re-uploaded. */
      bookmarkTombstones: [],
      /** Bookmark version at which the account was last purged, as last
       *  seen by this profile (0 = never / not yet learned). */
      purgedVersion: 0,
      /** Raw 409 body when action is prompt */
      pendingConflict: null
    });
  }

  async setBookmarkSyncState(updates) {
    const s = await this.getBookmarkSyncState();
    await this.set('bookmarkSyncState', { ...s, ...updates });
  }

  async getHistoryEventsCache() {
    return await this.get('historyEventsCache', null);
  }

  async setHistoryEventsCache(items) {
    await this.set('historyEventsCache', {
      items: items || [],
      updatedAt: Date.now()
    });
  }

  /** Unified account-wide history timeline (sorted newest-first by server). */
  async getUnifiedHistory() {
    const cache = await this.getHistoryEventsCache();
    if (!cache || !Array.isArray(cache.items)) return [];
    return cache.items;
  }

  // Sync state management
  async getSyncState() {
    return await this.get('syncState', {
      lastSyncTime: null,
      lastSyncResult: null,
      syncEnabled: true,
      lastServerVersion: 0,
      serverReachable: null,
      consecutiveServerFailures: 0,
      firstServerFailureAt: null,
      lastHeartbeatAt: null,
      lastServerError: null,
      /** 'expired' | 'revoked' | 'invalid' | null — see MySyncPolicy. */
      authState: null,
      lastAuthFailureAt: null,
      /**
       * A purge/reset deleted this device's live tabs server-side, so the
       * next sync must upload a tab snapshot even if the tabs look
       * unchanged locally. Persisted (not just in-memory) because a
       * device can learn of the purge through a storage-only reset
       * (bookmark pull/409) or while its background is suspended.
       */
      snapshotUploadPending: false
    });
  }

  async setSyncState(state) {
    const currentState = await this.getSyncState();
    await this.set('syncState', { ...currentState, ...state });
  }

  // Device information
  async getDeviceInfo() {
    return await this.get('deviceInfo', {
      id: null,
      name: '',
      browser: this.detectBrowser(),
      version: ext.runtime.getManifest().version,
      registeredAt: null
    });
  }

  async setDeviceInfo(info) {
    const currentInfo = await this.getDeviceInfo();
    await this.set('deviceInfo', { ...currentInfo, ...info });
  }

  // User preferences
  async getPreferences() {
    return await this.get('preferences', {
      theme: 'auto', // auto, light, dark
      showFavicons: true,
      groupByWindow: true,
      compactView: false,
      maxTabsPerDevice: 50,
      historyViewMode: 'timeline', // timeline | byTab | tree
      historyDedupeDisplay: true
    });
  }

  async setPreferences(prefs) {
    const currentPrefs = await this.getPreferences();
    await this.set('preferences', { ...currentPrefs, ...prefs });
  }

  // Statistics and analytics
  async getStats() {
    return await this.get('stats', {
      totalSyncs: 0,
      totalTabEvents: 0,
      lastActiveDate: null,
      installDate: Date.now()
    });
  }

  async updateStats(updates) {
    const currentStats = await this.getStats();
    await this.set('stats', { ...currentStats, ...updates });
  }

  async incrementSyncCount() {
    const stats = await this.getStats();
    await this.updateStats({
      totalSyncs: stats.totalSyncs + 1,
      lastActiveDate: Date.now()
    });
  }

  async incrementTabEventCount() {
    const stats = await this.getStats();
    await this.updateStats({
      totalTabEvents: stats.totalTabEvents + 1,
      lastActiveDate: Date.now()
    });
  }

  // Error logging
  async getErrorLog() {
    return await this.get('errorLog', []);
  }

  async addError(error) {
    const errorLog = await this.getErrorLog();
    const errorEntry = {
      timestamp: Date.now(),
      message: error.message,
      stack: error.stack,
      type: error.name || 'Error'
    };

    errorLog.push(errorEntry);
    
    // Keep only last 100 errors
    if (errorLog.length > 100) {
      errorLog.splice(0, errorLog.length - 100);
    }

    await this.set('errorLog', errorLog);
  }

  async clearErrorLog() {
    await this.remove('errorLog');
  }

  /** Last successful GET /quota (for offline UI). */
  async getCachedQuota() {
    return await this.get('cachedQuotaResponse', null);
  }

  async setCachedQuota(quota) {
    await this.set('cachedQuotaResponse', {
      quota,
      updatedAt: Date.now()
    });
  }

  /** Last successful GET /devices list. */
  async getCachedDevicesList() {
    return await this.get('cachedDevicesList', null);
  }

  async setCachedDevicesList(devices) {
    await this.set('cachedDevicesList', {
      devices: devices || [],
      updatedAt: Date.now()
    });
  }

  // Cache management. Values are copied in and out: handing callers the
  // cached object itself meant a caller mutating a returned array/object
  // (pushing a queued event, editing a config) silently mutated the cache
  // for every later reader in this context.
  getCached(key) {
    const cached = this.cache.get(key);
    if (cached && Date.now() - cached.timestamp < this.cacheExpiry) {
      return cloneValue(cached.value);
    }
    return null;
  }

  setCached(key, value) {
    this.cache.set(key, {
      value: cloneValue(value),
      timestamp: Date.now()
    });
  }

  /**
   * Keys written from more than one context (background/popup/options) or
   * whose staleness could resurrect cleared state. A per-context 60s cache
   * for these would let one context overwrite another's newer value (e.g.
   * options saving a stale config over a just-rotated token), so they are
   * always read from storage.
   */
  isNoCacheKey(key) {
    const noCache = new Set([
      'config',
      'syncState',
      'deviceInfo',
      'queuedEvents',
      'tabSnapshot',
      'tabCache',
      'remoteTabs',
      'remoteTabsUpdated',
      'bookmarkIdMaps',
      'bookmarkSyncState',
      'bookmarkTrash',
      'historyEventsCache',
      'cachedQuotaResponse',
      'cachedDevicesList',
      'handledSharedLinkIds',
      'receivedSharedLinks',
      'sharedLinkNotificationUrls',
      'serverEpoch',
      'detachedBookmarkNativeIds',
      'lastExtensionActivityAt',
      'browserHistoryImported'
    ]);
    return noCache.has(key) || String(key).startsWith('browserHistoryImported:');
  }

  // Low-level storage operations
  async get(key, defaultValue = null) {
    const noCache = this.isNoCacheKey(key);
    if (!noCache) {
      const cached = this.getCached(key);
      if (cached !== null) {
        return cached;
      }
    }

    try {
      const result = await ext.storage.local.get(key);
      const value = result[key] !== undefined ? result[key] : cloneValue(defaultValue);

      if (!noCache) {
        this.setCached(key, value);
      }

      return cloneValue(value);
    } catch (error) {
      logger.error(`Failed to get storage key ${key}:`, error);
      return cloneValue(defaultValue);
    }
  }

  async set(key, value) {
    try {
      await ext.storage.local.set({ [key]: cloneValue(value) });

      if (this.isNoCacheKey(key)) {
        this.cache.delete(key);
      } else {
        this.setCached(key, value);
      }

    } catch (error) {
      logger.error(`Failed to set storage key ${key}:`, error);
      throw error;
    }
  }

  async remove(key) {
    try {
      await ext.storage.local.remove(key);
      
      // Remove from cache
      this.cache.delete(key);
      
    } catch (error) {
      logger.error(`Failed to remove storage key ${key}:`, error);
      throw error;
    }
  }

  async clear() {
    try {
      await ext.storage.local.clear();
      this.cache.clear();
    } catch (error) {
      logger.error('Failed to clear storage:', error);
      throw error;
    }
  }

  // Utility methods
  async getStorageUsage() {
    if (ext.storage.local.getBytesInUse) {
      try {
        return await ext.storage.local.getBytesInUse();
      } catch (error) {
        logger.warn('Failed to get storage usage:', error);
      }
    }
    return null;
  }

  /** Storage key recording that browser history was imported for an account. */
  browserHistoryImportedKey(config) {
    const server = normalizeServerUrl(config && config.serverUrl);
    const email = String((config && config.email) || '').trim().toLowerCase();
    return `browserHistoryImported:${server}|${email}`;
  }

  async isBrowserHistoryImported(config) {
    const perAccount = await this.get(this.browserHistoryImportedKey(config), false);
    if (perAccount) {
      return true;
    }
    // Legacy single flag from before per-account keys: it meant "imported for
    // whatever account was paired then". Honour it for the current account
    // (and record it per-account) instead of re-importing everything once.
    const legacy = await this.get('browserHistoryImported', false);
    if (legacy) {
      await this.set(this.browserHistoryImportedKey(config), true);
      await this.remove('browserHistoryImported');
      return true;
    }
    return false;
  }

  async markBrowserHistoryImported(config) {
    await this.set(this.browserHistoryImportedKey(config), true);
    await this.remove('browserHistoryImported');
  }

  /**
   * Native ids of every non-root local bookmark right now. Used at purge
   * time to detach the pre-purge tree from sync (see resetDerivedState).
   * Returns [] when the bookmarks API is unavailable (e.g. a context
   * without the permission): detachment then simply has nothing to record,
   * and the server purge guard still blocks pre-purge pushes.
   */
  async snapshotLocalBookmarkNativeIds() {
    try {
      if (!ext.bookmarks || typeof ext.bookmarks.getTree !== 'function') {
        return [];
      }
      const tree = await ext.bookmarks.getTree();
      const ids = [];
      const walk = (nodes, depth) => {
        for (const n of nodes || []) {
          if (!n) continue;
          // depth 0 = browser root, depth 1 = root folders (toolbar etc.);
          // neither is detachable content.
          if (depth > 1 && n.id != null) ids.push(String(n.id));
          if (n.children) walk(n.children, depth + 1);
        }
      };
      walk(tree, 0);
      return ids;
    } catch (e) {
      return [];
    }
  }

  /** Native ids detached by a purge; excluded from uploads. */
  async getDetachedBookmarkNativeIds() {
    const ids = await this.get('detachedBookmarkNativeIds', []);
    return Array.isArray(ids) ? ids.map(String) : [];
  }

  /**
   * THE full reset of server-derived state, shared by purge, revoke and
   * disconnect so the three can never drift apart. Clears everything that
   * was learned from (or queued for) a server account: queued events,
   * bookmark dirty flag/version/id maps/merge base/trash, tab cache and
   * snapshot, remote tabs, history caches, quota/device caches, sync state,
   * server epoch and the history-import markers. It never touches the
   * user's actual browser bookmarks or history.
   *
   * Options:
   * - clearPairing: also drop deviceToken/deviceId/expiry and device info
   *   (revoke/disconnect). Settings (server, email, preferences) are kept.
   * - bookmarkBaseline 'empty-server' (purge): the server tree was just
   *   deleted while this device stays paired, so record a synced-empty
   *   baseline at options.bookmarkVersion (the purge version) and DETACH
   *   the local tree: every native bookmark present now is recorded in
   *   detachedBookmarkNativeIds and excluded from future uploads, so
   *   editing a pre-purge bookmark cannot resurrect the purged tree.
   *   Bookmarks created or imported after the purge have new native ids
   *   and sync normally — that is the fresh-restart path. The local
   *   bookmarks themselves are never deleted by a purge. Default
   *   'never-synced' (revoke/disconnect): the next pairing uploads afresh
   *   and any detached set is cleared.
   * - historyImport 'mark-current' (purge): keep the current account marked
   *   as imported so the one-time browser-history import does not resurrect
   *   purged history on the next start. Default clears every marker.
   */
  async resetDerivedState(options = {}) {
    const clearPairing = options.clearPairing === true;
    const config = await this.getConfig();
    const now = Date.now();

    if (clearPairing) {
      // Clear credentials first: tab-event/sync guards read config on every
      // event, so nothing new gets recorded while the rest is cleared.
      await this.set('config', {
        ...config,
        deviceToken: '',
        deviceId: '',
        tokenExpiresAt: '',
        lastTokenRefreshAttemptAt: 0
      });
      this.cache.delete('config');
      await this.setDeviceInfo({ id: null, name: '', registeredAt: null });
    }

    // Detach snapshot must be taken before anything is cleared, while the
    // local tree is still exactly the pre-purge tree.
    let detachedNativeIds = null;
    if (options.bookmarkBaseline === 'empty-server') {
      detachedNativeIds = await this.snapshotLocalBookmarkNativeIds();
    }

    const removeKeys = [
      'tabSnapshot',
      'tabCache',
      'queuedEvents',
      'remoteTabs',
      'remoteTabsUpdated',
      'bookmarkIdMaps',
      'bookmarkTrash',
      'historyEventsCache',
      'cachedQuotaResponse',
      'cachedDevicesList',
      'handledSharedLinkIds',
      'receivedSharedLinks',
      'sharedLinkNotificationUrls',
      'serverEpoch',
      'detachedBookmarkNativeIds',
      'bookmarkLocalWinsMigrationNotice',
      'diagnosticsSnapshot',
      'errorLog'
    ];
    // History-import markers are per-account keys; sweep them all, then
    // re-mark the current account when the caller asked to keep it imported.
    try {
      const all = await ext.storage.local.get();
      for (const key of Object.keys(all || {})) {
        if (key === 'browserHistoryImported' ||
            key.startsWith('browserHistoryImported:')) {
          removeKeys.push(key);
        }
      }
    } catch (e) {
      removeKeys.push('browserHistoryImported');
    }
    await ext.storage.local.remove([...new Set(removeKeys)]);
    for (const key of removeKeys) {
      this.cache.delete(key);
    }

    const purgeBaseline = options.bookmarkBaseline === 'empty-server';
    const purgeVersion = purgeBaseline && Number(options.bookmarkVersion) > 0
      ? Number(options.bookmarkVersion) : 0;
    const recordedPurgedVersion = purgeBaseline && Number(options.purgedVersion) > 0
      ? Number(options.purgedVersion) : purgeVersion;
    await this.set('bookmarkSyncState', {
      // Record the purge version, not 0: a base of 0 predates the purge,
      // so the server would (rightly) refuse the next push as pre-purge.
      lastServerVersion: purgeVersion,
      localDirty: false,
      lastSyncedAt: purgeBaseline ? now : null,
      lastError: null,
      lastServerNodes: purgeBaseline ? [] : null,
      bookmarkTombstones: [],
      purgedVersion: recordedPurgedVersion,
      pendingConflict: null
    });
    if (detachedNativeIds) {
      await this.set('detachedBookmarkNativeIds', detachedNativeIds);
    }
    await this.set('syncState', {
      lastSyncTime: null,
      lastSyncResult: null,
      syncEnabled: config.syncEnabled !== false,
      lastServerVersion: 0,
      serverReachable: null,
      lastHeartbeatAt: null,
      lastServerError: options.lastServerError || null,
      // A revoke reset keeps its explanation (authState 'revoked') so the
      // popup/options banner can say why re-pairing is required; every
      // other reset clears it.
      authState: options.authState || null,
      lastAuthFailureAt: options.authState ? new Date(now).toISOString() : null,
      rateLimitedUntil: 0,
      // The reset means the server no longer holds this device's live
      // tabs (purge) or this pairing is new (revoke/disconnect): the
      // next sync must upload a snapshot regardless of the in-memory
      // unchanged-tabs signature, which a storage-only reset cannot
      // clear. Cleared by SyncManager only after an upload lands.
      snapshotUploadPending: true
    });
    // Backfill watermark: without this, the offline-gap backfill would
    // re-upload browser history from before the reset.
    await this.set('lastExtensionActivityAt', now);

    if (options.historyImport === 'mark-current') {
      await this.markBrowserHistoryImported(config);
    }

    this.cache.clear();
  }

  /**
   * Export extension data. The device token is a live credential for the
   * account, so it is excluded unless the caller explicitly opts in.
   */
  async exportData(options = {}) {
    const includeToken = options.includeToken === true;
    const allData = cloneValue(await ext.storage.local.get());
    delete allData.__mysyncImportTemp;
    if (!includeToken && isPlainObject(allData.config)) {
      delete allData.config.deviceToken;
      delete allData.config.tokenExpiresAt;
      delete allData.config.lastTokenRefreshAttemptAt;
    }
    return {
      version: '1.0',
      timestamp: Date.now(),
      includesDeviceToken: includeToken,
      data: allData
    };
  }

  /**
   * Validate an export payload's schema: known keys only, with the right
   * types. Returns a sanitized deep copy, or throws with the reason. Import
   * replaces all extension storage, so nothing unvalidated may reach it.
   */
  validateImportData(exportData) {
    if (!isPlainObject(exportData)) {
      throw new Error('Backup is not a JSON object');
    }
    if (exportData.version !== '1.0') {
      throw new Error(`Unsupported backup version: ${String(exportData.version)}`);
    }
    if (!isPlainObject(exportData.data)) {
      throw new Error('Backup has no data object');
    }
    const data = exportData.data;
    const objectKeys = new Set([
      'config', 'deviceInfo', 'preferences', 'syncState', 'stats',
      'tabCache', 'bookmarkIdMaps', 'bookmarkSyncState',
      'historyEventsCache', 'cachedQuotaResponse', 'cachedDevicesList',
      'sharedLinkNotificationUrls', 'diagnosticsSnapshot'
    ]);
    const arrayKeys = new Set([
      'tabSnapshot', 'queuedEvents', 'remoteTabs', 'errorLog', 'bookmarkTrash',
      'handledSharedLinkIds', 'receivedSharedLinks'
    ]);
    const numberKeys = new Set([
      'remoteTabsUpdated', 'lastExtensionActivityAt'
    ]);
    const stringKeys = new Set(['serverEpoch', 'dataVersion', 'optionsOpenTab']);
    const booleanKeys = new Set([
      'browserHistoryImported', 'bookmarkConflictMergeMigration',
      'bookmarkLocalWinsMigrationNotice'
    ]);
    const clean = {};
    for (const [key, value] of Object.entries(data)) {
      if (key.startsWith('browserHistoryImported:')) {
        if (typeof value !== 'boolean') {
          throw new Error(`Backup key ${key} must be a boolean`);
        }
        clean[key] = value;
      } else if (objectKeys.has(key)) {
        if (!isPlainObject(value)) {
          throw new Error(`Backup key ${key} must be an object`);
        }
        clean[key] = cloneValue(value);
      } else if (arrayKeys.has(key)) {
        if (!Array.isArray(value)) {
          throw new Error(`Backup key ${key} must be an array`);
        }
        clean[key] = cloneValue(value);
      } else if (numberKeys.has(key)) {
        if (typeof value !== 'number' || !Number.isFinite(value)) {
          throw new Error(`Backup key ${key} must be a number`);
        }
        clean[key] = value;
      } else if (stringKeys.has(key)) {
        if (typeof value !== 'string') {
          throw new Error(`Backup key ${key} must be a string`);
        }
        clean[key] = value;
      } else if (booleanKeys.has(key)) {
        if (typeof value !== 'boolean') {
          throw new Error(`Backup key ${key} must be a boolean`);
        }
        clean[key] = value;
      } else {
        throw new Error(`Backup contains unknown key: ${key}`);
      }
    }
    if (clean.config !== undefined) {
      clean.config = this.validateImportConfig(clean.config);
    }
    return clean;
  }

  validateImportConfig(config) {
    const stringFields = new Set([
      'serverUrl', 'deviceToken', 'deviceId', 'tokenExpiresAt',
      'deviceName', 'email', 'theme'
    ]);
    const booleanFields = new Set([
      'syncEnabled', 'enableRealtime', 'bookmarkSyncEnabled',
      'bookmarkLocalWinsAcknowledged', 'autoRemoveEmptyBookmarkFolders',
      'historyBackfillEnabled',
      'historySyncEnabled', 'enableNotifications', 'sharedLinkAutoOpen'
    ]);
    const numberFields = new Set(['syncInterval', 'lastTokenRefreshAttemptAt']);
    const enumFields = {
      bookmarkSyncDirection: ['bidirectional', 'upload_only', 'download_only'],
      bookmarkConflictAction: ['auto_merge', 'use_server', 'use_local', 'prompt', 'auto_prefer'],
      bookmarkAutoResolution: ['server_wins', 'local_wins'],
      bookmarkDeletePolicy: ['match_server', 'keep_local']
    };
    const clean = {};
    for (const [key, value] of Object.entries(config)) {
      if (stringFields.has(key)) {
        if (typeof value !== 'string') {
          throw new Error(`Backup config.${key} must be a string`);
        }
        clean[key] = key === 'serverUrl' ? normalizeServerUrl(value) : value;
      } else if (booleanFields.has(key)) {
        if (typeof value !== 'boolean') {
          throw new Error(`Backup config.${key} must be a boolean`);
        }
        clean[key] = value;
      } else if (numberFields.has(key)) {
        if (typeof value !== 'number' || !Number.isFinite(value) || value < 0) {
          throw new Error(`Backup config.${key} must be a non-negative number`);
        }
        clean[key] = value;
      } else if (enumFields[key]) {
        if (!enumFields[key].includes(value)) {
          throw new Error(`Backup config.${key} has an unknown value`);
        }
        clean[key] = value;
      } else {
        throw new Error(`Backup config contains unknown key: ${key}`);
      }
    }
    if (clean.serverUrl &&
        !/^https?:\/\/[^/\s]+/i.test(clean.serverUrl)) {
      throw new Error('Backup config.serverUrl is not an http(s) URL');
    }
    return clean;
  }

  /**
   * Import a validated backup: write it to a temp key and read it back
   * first, then swap it in. Any failure restores the previous contents, so
   * a bad backup cannot leave the extension half-wiped.
   */
  async importData(exportData) {
    const clean = this.validateImportData(exportData);
    const backup = await ext.storage.local.get();
    delete backup.__mysyncImportTemp;
    try {
      await ext.storage.local.set({ __mysyncImportTemp: clean });
      const staged = await ext.storage.local.get('__mysyncImportTemp');
      if (JSON.stringify(staged.__mysyncImportTemp) !== JSON.stringify(clean)) {
        throw new Error('Staged backup did not read back intact');
      }
      const existingKeys = Object.keys(backup).filter((k) => !(k in clean));
      if (existingKeys.length > 0) {
        await ext.storage.local.remove(existingKeys);
      }
      await ext.storage.local.set(clean);
      await ext.storage.local.remove('__mysyncImportTemp');
      this.cache.clear();
      logger.log('Data imported successfully');
      return clean;
    } catch (error) {
      logger.error('Import failed; restoring previous data:', error);
      try {
        const current = await ext.storage.local.get();
        const extraKeys = Object.keys(current).filter((k) => !(k in backup));
        if (extraKeys.length > 0) {
          await ext.storage.local.remove(extraKeys);
        }
        await ext.storage.local.set(backup);
        await ext.storage.local.remove('__mysyncImportTemp');
      } catch (restoreError) {
        logger.error('Import rollback also failed:', restoreError);
      }
      this.cache.clear();
      throw error;
    }
  }

  detectBrowser() {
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

  // Migration utilities (for future use)
  async migrate() {
    const currentVersion = ext.runtime.getManifest().version;
    const storedVersion = await this.get('dataVersion', '1.0.0');

    if (currentVersion !== storedVersion) {
      logger.log(`Migrating data from ${storedVersion} to ${currentVersion}`);
      
      // Future migration logic would go here
      
      await this.set('dataVersion', currentVersion);
    }
  }
  }

  globalScope.StorageManager = StorageManager;
})(typeof self !== 'undefined' ? self : window);
