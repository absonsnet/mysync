// Cross-Browser Tab Sync - Background script
// Loaded after dependencies: Chrome via src/background/service-worker.js (importScripts);
// Firefox via manifest.firefox.json ordered background.scripts.
/* global APIClient, StorageManager, SyncManager, TabManager, BookmarkManager, MySyncPolicy */

logger.log('Background service worker loading...');

class BackgroundService {
  constructor() {
    this.ext = typeof browser !== 'undefined' ? browser : chrome;
    this.isInitialized = false;
    this.serverUrl = '';
    this.deviceToken = null;
    this.storage = new StorageManager();
    this.apiClient = new APIClient();
    this.tabManager = new TabManager(this);
    this.syncManager = new SyncManager(this);
    this.bookmarkManager = new BookmarkManager(this);
    this.fastSyncIntervalId = null;
    this._initInFlight = null;
    this.realtimeSource = null;
    this.realtimeRetryMs = 5000;
    this.realtimeMode = null;
    this.realtimeKey = null;
    this._sseCreatedAt = 0;
    this._pairingClearedForRevoke = false;
    /** Prevent duplicate tab/alarm/message listeners if initialize() retries after a partial failure. */
    this._eventListenersBound = false;
    /** Coalesce reconnect attempts when many tab updates fire at once (ms). */
    this._realtimeNudgeMinGapMs = 4000;
    /** Coalescing state for bookmark syncs triggered by alarm/realtime. */
    this._bookmarkSyncTimer = null;
    this._bookmarkSyncInFlight = null;
    this._bookmarkSyncPending = false;
    this._lastRealtimeNudgeStartedAt = 0;
    const svc = this;
    if (typeof self !== 'undefined') {
      self.mySyncNotifyDeviceRevoked = () => svc.clearPairingAfterServerRevoke('http_401');
      // Coded 401s from any authed call in this context: heal expired,
      // tear down revoked, persist invalid. See handleAuthFailure.
      self.mySyncNotifyAuthFailure = (code, message, fingerprint) =>
        svc.handleAuthFailure(code, message, fingerprint);
    }
    /** Coalesces concurrent auth-failure notices into one handling. */
    this._authFailureInFlight = null;
    /** Fingerprint + time of the last notice-driven heal attempt. */
    this._lastHealNotice = null;
    /** Signature of the context menu as last built (ids + titles). */
    this._sharedLinkMenuSignature = null;
    /** Coalesces concurrent pending-shared-link fetches. */
    this._sharedLinkFetchInFlight = null;
    /** Serializes received-link handling so realtime + fetch cannot race. */
    this._sharedLinkChain = Promise.resolve();
    /** Serializes context-menu rebuilds (removeAll + create must not interleave). */
    this._sharedLinkMenuChain = Promise.resolve();
  }

  async initialize() {
    logger.log('Initializing background service...');

    try {
      // Register before any await: MV3 wake events (tabs.*) can fire while later awaits
      // (tabManager.initialize snapshots all windows) run; late registration drops them.
      this.setupEventListeners();

      await this.loadConfiguration();

      await this.tabManager.initialize();
      await this.syncManager.initialize();
      await this.bookmarkManager.initialize();

      await this.maybeRefreshToken();
      await this.updateSyncSchedule();
      await this.updateHeartbeatSchedule();
      await this.startFastSyncLoop();
      this.startRealtimeListener();
      // Send-to-device: build the context menu from the paired device
      // list and deliver anything queued while this browser was closed.
      // Neither blocks init; both no-op when unpaired.
      void this.refreshSharedLinkMenu({ force: true }).catch((e) =>
        logger.warn('Shared-link menu refresh failed:', e));
      void this.fetchPendingSharedLinks('init').catch((e) =>
        logger.warn('Pending shared links fetch failed:', e));

      try {
        await this.syncManager.runHeartbeat();
      } catch (e) {
        logger.warn('Initial heartbeat failed:', e);
      }
      await this.updateIconBadge();

      this.isInitialized = true;
      logger.log('Background service initialized successfully');

      // Do not block init on first sync — failures here used to leave isInitialized false
      // and caused initialize() to re-run, stacking duplicate listeners.
      void (async () => {
        try {
          // Wake-up catch-up: a background that was suspended/killed
          // (Firefox for Android does this aggressively) may hold queued
          // tab events that never uploaded, and the periodic alarm may
          // not fire again for a while. Sync now when events are queued,
          // the chosen interval has elapsed, or it has been over an hour.
          const cfg = await this.storage.getConfig();
          const queued = await this.tabManager.getQueuedEvents();
          const due = cfg.serverUrl && cfg.deviceToken &&
            cfg.syncEnabled !== false &&
            (queued.length > 0 ||
              await this.isSyncDue(cfg) ||
              await this.syncManager.shouldResync());
          if (due) {
            logger.log('Wake-up sync: queued events', queued.length);
            await this.syncManager.performSync({ full: true });
          }
        } catch (e) {
          logger.warn('Initial resync failed:', e);
        }
        // After first sync succeeds, import existing browser history if not yet done
        try {
          await this.syncManager.importBrowserHistory();
        } catch (e) {
          logger.warn('Initial browser history import failed:', e);
        }
        // First bookmark sync on startup/pairing: runSync uploads only when
        // dirty or never synced, and a never-synced push against a populated
        // server goes through the 409 three-way merge, so a fresh install
        // cannot clobber the existing tree.
        this.queueBookmarkSync('init');
      })();
    } catch (error) {
      logger.error('Failed to initialize background service:', error);
    }
  }

  async loadConfiguration() {
    const config = await this.storage.getConfig();
    // Set (or explicitly clear) both halves together: a leftover token from
    // a previous pairing must never ride along to a different server URL.
    this.serverUrl = config.serverUrl || '';
    this.deviceToken = config.deviceToken || null;
    this.apiClient.configure(config.serverUrl, config.deviceToken);
    if (config.deviceToken) {
      this._pairingClearedForRevoke = false;
    }

    await this.updateIconBadge();
  }

  /** True when this device is paired (server + token from the same config). */
  async isPaired() {
    const config = await this.storage.getConfig();
    return !!(config.serverUrl && config.deviceToken);
  }

  /**
   * Token rotation landed (see MySyncPolicy.refreshTokenIfNeeded): adopt the
   * new token in memory and restart realtime, whose URL embeds the token.
   */
  onTokenRefreshed(config) {
    if (!config || !config.deviceToken) {
      return;
    }
    this.serverUrl = config.serverUrl || this.serverUrl;
    this.deviceToken = config.deviceToken;
    this.apiClient.configure(this.serverUrl, this.deviceToken);
    this.startRealtimeListener({ force: true });
  }

  /** Throttled token-expiry check, run on init (sync runs its own). */
  async maybeRefreshToken() {
    if (!MySyncPolicy.refreshTokenIfNeeded) {
      return;
    }
    try {
      const refreshed = await MySyncPolicy.refreshTokenIfNeeded(
        this.storage,
        this.apiClient
      );
      if (refreshed) {
        this.onTokenRefreshed(refreshed);
      }
    } catch (e) {
      logger.warn('Device token refresh check failed:', e);
    }
  }

  async updateIconBadge() {
    try {
      const config = await this.storage.getConfig();
      const syncState = await this.storage.getSyncState();
      const configured = !!(config.serverUrl && config.deviceToken);
      const reachable = syncState && syncState.serverReachable;
      // A persisted auth failure is not "connected" even when the server
      // answers healthz: the pairing needs healing or re-pairing.
      const connected = configured && reachable !== false &&
        !(syncState && syncState.authState);

      if (!this.ext.action || !this.ext.action.setBadgeText) {
        return;
      }

      if (!connected) {
        await this.ext.action.setBadgeText({ text: '!' });
        await this.ext.action.setBadgeBackgroundColor({ color: '#e74c3c' });
        return;
      }

      // States that are working but need a decision from the user: a bookmark
      // conflict parked for review, or the one-time "local wins" confirmation.
      const bmState = await this.storage.getBookmarkSyncState();
      const needsAttention =
        !!(bmState && bmState.pendingConflict) ||
        (await this.storage.get('bookmarkLocalWinsMigrationNotice', false));
      if (needsAttention) {
        await this.ext.action.setBadgeText({ text: '?' });
        await this.ext.action.setBadgeBackgroundColor({ color: '#f39c12' });
        return;
      }
      // Received links waiting in the popup inbox: the notification
      // alone is transient, so the badge carries the count until the
      // user opens or dismisses them.
      const inbox = MySyncPolicy.pruneReceivedSharedLinks
        ? MySyncPolicy.pruneReceivedSharedLinks(
            await this.storage.get('receivedSharedLinks', []))
        : [];
      if (inbox.length > 0) {
        await this.ext.action.setBadgeText({ text: String(inbox.length) });
        await this.ext.action.setBadgeBackgroundColor({ color: '#2273e8' });
      } else {
        await this.ext.action.setBadgeText({ text: '' });
      }
    } catch (e) {
      logger.warn('Failed to update icon badge:', e);
    }
  }

  setupEventListeners() {
    if (this._eventListenersBound) {
      return;
    }
    this._eventListenersBound = true;
    this.ext.tabs.onCreated.addListener((tab) => this.handleTabEvent('created', tab));
    this.ext.tabs.onUpdated.addListener((tabId, changeInfo, tab) => {
      if (changeInfo.status === 'complete' || changeInfo.url || changeInfo.title) {
        // Firefox often gives a partial `tab` (url/title) without `id`. `resolveTabForEvent`
        // would return early and we'd hash url+window for correlation — navigation then
        // looks like different "tabs" in history. The id from this callback is the source
        // of truth (same for the tab’s whole lifetime in this session).
        const merged = { ...(tab || {}), id: tabId };
        void this.handleTabEvent('updated', merged, changeInfo);
      }
    });
    this.ext.tabs.onRemoved.addListener((tabId, removeInfo) => 
      this.handleTabEvent('removed', { id: tabId, ...removeInfo }));
    this.ext.tabs.onActivated.addListener((activeInfo) => 
      this.handleTabActivated(activeInfo));

    // Window events. Firefox for Android has NO windows API
    // (browser.windows is undefined): unguarded access here threw during
    // setup, and because _eventListenersBound was already set, the alarm,
    // message and storage listeners below were never registered on
    // Android — periodic sync alarms fired into the void. Guard every
    // optional API so one missing surface cannot kill the rest.
    if (this.ext.windows && this.ext.windows.onCreated) {
      this.ext.windows.onCreated.addListener(() => this.handleWindowEvent('created'));
    }
    if (this.ext.windows && this.ext.windows.onRemoved) {
      this.ext.windows.onRemoved.addListener(() => this.handleWindowEvent('removed'));
    }

    // Extension lifecycle
    this.ext.runtime.onStartup.addListener(() => this.handleStartup());
    this.ext.runtime.onInstalled.addListener((details) => this.handleInstalled(details));

    // Alarm events (for periodic sync)
    this.ext.alarms.onAlarm.addListener((alarm) => this.handleAlarm(alarm));

    // Send-to-device: context menu clicks and received-link
    // notification clicks. Guarded: older browsers / missing
    // permissions must not break the rest of the background.
    const menus = this.menusApi();
    if (menus && menus.onClicked) {
      menus.onClicked.addListener((info, tab) => {
        void this.handleSharedLinkMenuClick(info, tab).catch((e) =>
          logger.warn('Shared-link menu click failed:', e));
      });
    }
    if (this.ext.notifications && this.ext.notifications.onClicked) {
      this.ext.notifications.onClicked.addListener((notificationId) => {
        void this.handleSharedLinkNotificationClick(notificationId).catch((e) =>
          logger.warn('Shared-link notification click failed:', e));
      });
    }
    // Deliberately no notifications.onClosed handler: it fires on
    // system auto-dismiss too, and forgetting the click target then
    // broke opening the link from the notification centre afterwards.
    // The popup inbox is the persistent copy; entries prune by age.
    // The options page refreshes cachedDevicesList when it loads,
    // renames, or revokes devices; rebuild the menu from that cache so
    // the submenu follows the device list without another fetch.
    if (this.ext.storage && this.ext.storage.onChanged) {
      this.ext.storage.onChanged.addListener((changes, area) => {
        if (area !== 'local') {
          return;
        }
        if (changes.syncState) {
          // Any context proving/clearing server state (popup probe,
          // options test, sync success) must move the toolbar badge
          // at once, not at the next heartbeat.
          void this.updateIconBadge();
        }
        if (!changes.cachedDevicesList) {
          return;
        }
        const devices = changes.cachedDevicesList.newValue &&
          changes.cachedDevicesList.newValue.devices;
        if (Array.isArray(devices)) {
          void this.applySharedLinkMenu(devices).catch((e) =>
            logger.warn('Shared-link menu rebuild from cache failed:', e));
        }
      });
    }

    // Message handling (return true: async sendResponse)
    this.ext.runtime.onMessage.addListener((message, sender, sendResponse) => {
      this.handleMessage(message, sender, sendResponse);
      return true;
    });
  }

  /**
   * Chrome/Firefox alarms are minute-based (min ~1 for repeating in practice).
   * This is a *backup* to wake a sleeping MV3 service worker. Sub-minute
   * "Background sync" intervals (e.g. 5s) are implemented via setInterval in
   * startFastSyncLoop, which only runs after initIfNeeded() and while the
   * worker is alive.
   */
  getPeriodicSyncAlarmMinutes(syncIntervalMs) {
    const ms = typeof syncIntervalMs === 'number' && syncIntervalMs > 0
      ? syncIntervalMs
      : MySyncPolicy.DEFAULT_SYNC_INTERVAL_MS;
    const rounded = Math.round(ms / 60000);
    return Math.max(1, Math.min(24 * 60, rounded < 1 ? 1 : rounded));
  }

  /**
   * Create a repeating alarm only when it is missing or its period
   * changed. initialize() runs on every background cold start — on
   * Firefox for Android that is often — and clear+recreate with a fresh
   * delay each time perpetually postponed the first firing, so periodic
   * sync could starve for days while the browser was used in short
   * bursts. An existing alarm keeps its original schedule.
   */
  async ensureRepeatingAlarm(name, periodMinutes) {
    let existing = null;
    try {
      existing = this.ext.alarms.get
        ? await this.ext.alarms.get(name)
        : null;
    } catch (e) {
      existing = null;
    }
    if (existing && existing.periodInMinutes === periodMinutes) {
      return;
    }
    await this.ext.alarms.clear(name);
    this.ext.alarms.create(name, {
      delayInMinutes: periodMinutes,
      periodInMinutes: periodMinutes
    });
  }

  async updateSyncSchedule() {
    const config = await this.storage.getConfig();
    if (config.syncEnabled === false || !config.serverUrl || !config.deviceToken) {
      await this.ext.alarms.clear('periodicSync');
      return;
    }
    const periodMinutes = this.getPeriodicSyncAlarmMinutes(config.syncInterval);
    await this.ensureRepeatingAlarm('periodicSync', periodMinutes);
  }

  async updateHeartbeatSchedule() {
    const config = await this.storage.getConfig();
    if (!config.serverUrl || !config.deviceToken) {
      await this.ext.alarms.clear('serverHeartbeat');
      return;
    }
    await this.ensureRepeatingAlarm('serverHeartbeat', 1);
  }

  async startFastSyncLoop() {
    // Best-effort fast sync while service worker is alive.
    // Note: Firefox MV3 service workers may suspend, so this is not guaranteed.
    if (this.fastSyncIntervalId) {
      clearInterval(this.fastSyncIntervalId);
      this.fastSyncIntervalId = null;
    }
    const config = await this.storage.getConfig();
    if (config.syncEnabled === false || !config.serverUrl || !config.deviceToken) {
      return;
    }
    const intervalMs = await this.getFastSyncIntervalMs();
    this.fastSyncIntervalId = setInterval(() => {
      void (async () => {
        const config = await this.storage.getConfig();
        if (config.syncEnabled !== false && config.serverUrl && config.deviceToken) {
          await this.syncManager.performSync();
        }
      })().catch((e) => logger.error('fastSync loop:', e));
    }, intervalMs);
  }

  async getFastSyncIntervalMs() {
    const config = await this.storage.getConfig();
    const configured = typeof config.syncInterval === 'number' && config.syncInterval > 0
      ? config.syncInterval
      : MySyncPolicy.DEFAULT_SYNC_INTERVAL_MS;
    // Respect the chosen interval (1s – 1h). Previously capped at 5s, which
    // made “every 5s” the max and broke 1–30 minute choices.
    return Math.max(1000, Math.min(60 * 60 * 1000, configured));
  }

  /**
   * MV3 workers often restart without firing `activate` again. Without this,
   * listeners and setInterval for sync never reattach after sleep.
   */
  async initIfNeeded() {
    if (this.isInitialized) {
      return;
    }
    if (this._initInFlight) {
      await this._initInFlight;
      return;
    }
    this._initInFlight = (async () => {
      try {
        await this.initialize();
      } finally {
        this._initInFlight = null;
      }
    })();
    await this._initInFlight;
  }

  /**
   * tabs.onUpdated often passes a partial `tab` (Firefox/Chrome) without `url` and/or
   * without `id`. isRestrictedUrl('') is true, so we must resolve a full tab when url
   * is missing. The `onUpdated` listener should merge the first-argument `tabId` into
   * the tab so correlation ids stay stable.
   */
  async resolveTabForEvent(eventType, tab) {
    if (eventType === 'removed' || !tab || tab.id == null) {
      return tab;
    }
    const hasUrl = typeof tab.url === 'string' && tab.url.length > 0;
    if (hasUrl) {
      return tab;
    }
    try {
      return await this.ext.tabs.get(tab.id);
    } catch (e) {
      logger.warn('Could not read tab; URL may be unavailable yet:', tab.id, e);
      return tab;
    }
  }

  async handleTabEvent(eventType, tab, changeInfo) {
    await this.initIfNeeded();
    const t = await this.resolveTabForEvent(eventType, tab);
    // Incognito never syncs. Unpaired or sync-disabled browsers record
    // nothing either: queued events collected while disconnected would
    // otherwise upload to whatever account pairs next.
    if (t && t.incognito) {
      return;
    }
    const config = await this.storage.getConfig();
    if (!config.serverUrl || !config.deviceToken || config.syncEnabled === false) {
      return;
    }
    if (eventType !== 'removed' && this.isRestrictedUrl(t && t.url)) {
      return;
    }

    logger.log('Tab event:', eventType, t && t.id, t && t.url);
    
    try {
      await this.tabManager.handleTabEvent(eventType, t, changeInfo);
      this.syncManager.queueSync();
      const nudgeOnUserNavigation =
        eventType === 'created' ||
        (eventType === 'updated' &&
          changeInfo &&
          (changeInfo.url != null || changeInfo.status === 'complete'));
      if (nudgeOnUserNavigation) {
        void this.nudgeRealtimeIfStale();
      }
    } catch (error) {
      logger.error('Error handling tab event:', error);
    }
  }

  async handleTabActivated(activeInfo) {
    await this.initIfNeeded();

    try {
      const config = await this.storage.getConfig();
      if (!config.serverUrl || !config.deviceToken || config.syncEnabled === false) {
        return;
      }
      const tab = await this.ext.tabs.get(activeInfo.tabId);
      if (!tab.incognito && !this.isRestrictedUrl(tab.url)) {
        await this.tabManager.handleTabActivated(tab);
        this.syncManager.queueSync();
        void this.nudgeRealtimeIfStale();
      }
    } catch (error) {
      logger.error('Error handling tab activation:', error);
    }
  }

  async handleWindowEvent(eventType) {
    await this.initIfNeeded();
    const config = await this.storage.getConfig();
    if (!config.serverUrl || !config.deviceToken || config.syncEnabled === false) {
      return;
    }
    logger.log('Window event:', eventType);
    this.syncManager.queueSync();
  }

  async handleStartup() {
    logger.log('Extension startup');
    await this.initIfNeeded();
  }

  async handleInstalled(details) {
    logger.log('Extension installed:', details.reason);
    
    if (details.reason === 'install') {
      // First installation - open options page
      await this.ext.runtime.openOptionsPage();
    } else if (details.reason === 'update') {
      await this.initIfNeeded();
      await this.migrateLocalWinsSetting();
    }
  }

  /**
   * Automatic "local wins" used to overwrite the server without asking; it now
   * requires a one-time acknowledgement. Users who deliberately chose that
   * setting would otherwise just find bookmark sync quietly stopped, so raise
   * a notice in options and badge the icon rather than failing silently.
   */
  async migrateLocalWinsSetting() {
    try {
      const c = await this.storage.getConfig();
      const affected =
        c.bookmarkConflictAction === 'auto_prefer' &&
        c.bookmarkAutoResolution === 'local_wins' &&
        c.bookmarkLocalWinsAcknowledged !== true;
      if (!affected) {
        return;
      }
      if (await this.storage.get('bookmarkLocalWinsMigrationNotice', false)) {
        return;
      }
      await this.storage.set('bookmarkLocalWinsMigrationNotice', true);
      await this.updateIconBadge();
      logger.warn('Bookmark conflict setting "local wins" now needs a one-time confirmation');
    } catch (e) {
      logger.warn('migrateLocalWinsSetting:', e);
    }
  }

  async handleAlarm(alarm) {
    await this.initIfNeeded();
    if (alarm.name === 'periodicSync') {
      logger.log('Periodic sync triggered (alarm backup)');
      const config = await this.storage.getConfig();
      if (config.syncEnabled === false || !config.serverUrl || !config.deviceToken) {
        await this.ext.alarms.clear('periodicSync');
        return;
      }
      this.dropStaleEventSourceIfNeeded();
      await this.syncManager.performSync();
      await this.startFastSyncLoop();
      this.startRealtimeListener();
      void this.refreshSharedLinkMenu().catch((e) =>
        logger.warn('Shared-link menu refresh failed:', e));
      void this.fetchPendingSharedLinks('periodicSync').catch((e) =>
        logger.warn('Pending shared links fetch failed:', e));
      return;
    }
    if (alarm.name === 'bookmarkSync') {
      // Created by BookmarkManager.setupAlarm every 5 minutes; previously
      // handled nowhere, so remote bookmark changes only arrived on manual
      // sync. runSync honours bookmarkSyncEnabled and direction settings.
      this.queueBookmarkSync('alarm');
      return;
    }
    if (alarm.name === 'serverHeartbeat') {
      const pairedConfig = await this.storage.getConfig();
      if (!pairedConfig.serverUrl || !pairedConfig.deviceToken) {
        await this.ext.alarms.clear('serverHeartbeat');
        this.stopRealtimeListener();
        return;
      }
      await this.syncManager.runHeartbeat();
      this.dropStaleEventSourceIfNeeded();
      this.startRealtimeListener();
      const cfg = await this.storage.getConfig();
      // Heartbeat is a health/realtime check, not a sync trigger: only run
      // a full sync when the user's chosen interval has actually elapsed
      // (or never synced). Realtime notifications sync immediately; the
      // periodicSync alarm and fast loop cover the interval itself.
      if (cfg.syncEnabled !== false && cfg.deviceToken && await this.isSyncDue(cfg)) {
        await this.syncManager.performSync({ full: true });
      }
      // A queued link should arrive promptly even when realtime is down
      // and the sync interval is long; the heartbeat already wakes us
      // every minute, and the pending fetch is one small request.
      void this.fetchPendingSharedLinks('heartbeat').catch((e) =>
        logger.warn('Pending shared links fetch failed:', e));
      await this.updateIconBadge();
    }
  }

  async handleMessage(message, sender, sendResponse) {
    logger.log('Background message received:', message.type);
    try {
      await this.initIfNeeded();
    } catch (e) {
      logger.error('initIfNeeded in message failed:', e);
      sendResponse({ success: false, error: (e && e.message) || 'Init failed' });
      return;
    }
    try {
      switch (message.type) {
        case 'MANUAL_SYNC': {
          const config = await this.storage.getConfig();
          const result = {};
          // Explicit manual sync runs even when automatic sync is disabled.
          const tabResult = await this.syncManager.performSync({ full: true, manual: true });
          Object.assign(result, tabResult);
          // Sync bookmarks if enabled and paired, even when the tab
          // sync failed: the data types are isolated, so a tab failure
          // must not block bookmarks (or vice versa). Result carries
          // error/skipped/bookmarksSynced so the UI toast can report
          // partial or skipped syncs honestly.
          if (!tabResult.skipped &&
              config.serverUrl && config.deviceToken &&
              config.bookmarkSyncEnabled !== false && this.bookmarkManager && this.bookmarkManager.hasBookmarksAPI()) {
            try {
              // runSync() pulls first-or-second as configured and only pushes
              // when there is something to push. The unconditional push() that
              // used to run here re-uploaded an unchanged tree on every sync,
              // bumping the server version and making other devices' next push
              // look like a conflict.
              await this.bookmarkManager.runSync();
              result.bookmarksSynced = true;
            } catch (e) {
              logger.warn('Bookmark sync during manual sync:', e);
              result.bookmarksSynced = false;
              result.bookmarkError = (e && e.message) || 'Bookmark sync failed';
              result.authState = MySyncPolicy.classifyAuthError
                ? MySyncPolicy.classifyAuthError(e, config)
                : null;
              if (result.authState && e.attemptedToken) {
                const nowConfig = await this.storage.getConfig();
                if (nowConfig.deviceToken &&
                    e.attemptedToken !== nowConfig.deviceToken) {
                  result.authState = null;
                }
              }
            }
          }
          // A manual sync is also "check for links sent to me".
          await this.fetchPendingSharedLinks('manualSync').catch((e) =>
            logger.warn('Pending shared links fetch failed:', e));
          sendResponse({ success: true, result });
          break;
        }

        case 'GET_SYNC_STATUS': {
          const status = await this.syncManager.getSyncStatus();
          this.startRealtimeListener();
          sendResponse({ success: true, status });
          break;
        }

        case 'PING_HEARTBEAT': {
          if (!(await this.isPaired())) {
            sendResponse({ success: false, error: 'Not paired' });
            break;
          }
          const health = await this.syncManager.runHeartbeat({ immediate: true });
          const status = await this.syncManager.getSyncStatus();
          sendResponse({ success: true, status, health });
          break;
        }

        case 'REFRESH_FROM_SERVER': {
          const result = await this.syncManager.performSync({ full: true, manual: true });
          await this.fetchPendingSharedLinks('refresh').catch((e) =>
            logger.warn('Pending shared links fetch failed:', e));
          sendResponse({ success: true, result });
          break;
        }

        case 'UPDATE_ICON_BADGE': {
          await this.updateIconBadge();
          sendResponse({ success: true });
          break;
        }

        case 'BOOKMARK_SYNC_NOW': {
          if (!(await this.isPaired())) {
            sendResponse({ success: false, error: 'Not paired. Pair this browser first.' });
            break;
          }
          const bmConfig = await this.storage.getConfig();
          if (bmConfig.bookmarkSyncEnabled === false) {
            sendResponse({ success: false, error: 'Bookmark sync is disabled in Settings.' });
            break;
          }
          if (!this.bookmarkManager || !this.bookmarkManager.hasBookmarksAPI()) {
            sendResponse({ success: false, error: 'Bookmarks API is not available in this browser.' });
            break;
          }
          try {
            await this.bookmarkManager.runSync();
          } catch (e) {
            // Report the real failure (auth-coded or otherwise) instead
            // of a success the options toast would repeat.
            const authState = MySyncPolicy.classifyAuthError
              ? MySyncPolicy.classifyAuthError(e, bmConfig)
              : null;
            if (authState && MySyncPolicy.persistAuthFailure) {
              await MySyncPolicy.persistAuthFailure(this.storage, authState, {
                attemptedToken: e.attemptedToken || bmConfig.deviceToken
              });
              await this.updateIconBadge();
            }
            sendResponse({
              success: false,
              error: authState && MySyncPolicy.authStateMessage
                ? MySyncPolicy.authStateMessage(authState)
                : (e && e.message) || 'Bookmark sync failed',
              code: (e && e.code) || null,
              authState
            });
            break;
          }
          const bmState = await this.storage.getBookmarkSyncState();
          sendResponse({
            success: true,
            result: {
              lastError: bmState.lastError || null,
              pendingConflict: !!bmState.pendingConflict,
              lastSyncedAt: bmState.lastSyncedAt || null,
              localDirty: !!bmState.localDirty
            }
          });
          break;
        }

        case 'BOOKMARK_EMPTY_FOLDERS_PREVIEW': {
          if (!this.bookmarkManager || !this.bookmarkManager.hasBookmarksAPI()) {
            sendResponse({ success: false, error: 'Bookmarks API is not available in this browser.' });
            break;
          }
          const preview = await this.bookmarkManager.previewEmptyFolders();
          sendResponse({ success: true, ...preview });
          break;
        }

        case 'BOOKMARK_REMOVE_EMPTY_FOLDERS': {
          if (!this.bookmarkManager || !this.bookmarkManager.hasBookmarksAPI()) {
            sendResponse({ success: false, error: 'Bookmarks API is not available in this browser.' });
            break;
          }
          try {
            const result = await this.bookmarkManager.removeEmptyFolders({
              manual: true,
              ids: Array.isArray(message.ids) ? message.ids : undefined
            });
            sendResponse({ success: true, removed: result.removed, folders: result.folders });
          } catch (e) {
            sendResponse({ success: false, error: (e && e.message) || 'Empty-folder cleanup failed' });
          }
          break;
        }

        case 'BOOKMARK_TRASH_SUMMARY': {
          const summary = this.bookmarkManager
            ? await this.bookmarkManager.trashSummary()
            : { batches: 0, items: 0, newestAt: null };
          sendResponse({ success: true, summary });
          break;
        }

        case 'BOOKMARK_RESTORE_TRASH': {
          if (!this.bookmarkManager) {
            sendResponse({ success: false, error: 'not_available' });
            break;
          }
          const r = await this.bookmarkManager.restoreTrash();
          sendResponse({ success: !!r.ok, restored: r.restored });
          break;
        }

        case 'BOOKMARK_RESOLVE_CONFLICT': {
          if (!(await this.isPaired())) {
            sendResponse({ success: false, error: 'Not paired' });
            break;
          }
          if (!this.bookmarkManager || !message.choice) {
            sendResponse({ success: false, error: 'not_available' });
            break;
          }
          const r = await this.bookmarkManager.resolveConflict(message.choice);
          sendResponse({ success: r.ok, ok: r.ok, error: r.error, version: r.version });
          break;
        }
          
        case 'UPDATE_CONFIG': {
          await this.updateConfiguration(message.config, message.previousConfig);
          sendResponse({ success: true });
          break;
        }

        case 'RESET_DERIVED_STATE': {
          // Purge (keep pairing) or an explicit local reset from options.
          await this.resetDerivedState({
            clearPairing: message.clearPairing === true,
            bookmarkBaseline: message.bookmarkBaseline,
            bookmarkVersion: message.bookmarkVersion,
            purgedVersion: message.purgedVersion,
            historyImport: message.historyImport,
            lastServerError: message.lastServerError || null,
            restartSchedules: message.clearPairing !== true
          });
          sendResponse({ success: true });
          break;
        }

        case 'LOCAL_DEVICE_REVOKED': {
          await this.clearPairingAfterServerRevoke(
            message.reason || 'message', message.tokenFingerprint);
          sendResponse({ success: true });
          break;
        }

        case 'LOCAL_AUTH_FAILED': {
          await this.handleAuthFailure(
            message.code, message.error, message.tokenFingerprint);
          sendResponse({ success: true });
          break;
        }
          
        case 'GET_REMOTE_TABS': {
          const config = await this.storage.getConfig();
          if (!config.serverUrl || !config.deviceToken) {
            sendResponse({ success: false, error: 'Not paired' });
            break;
          }
          this.apiClient.configure(config.serverUrl, config.deviceToken);
          const remoteTabs = await this.apiClient.getCurrentTabs();
          sendResponse({ success: true, data: remoteTabs });
          break;
        }

        case 'REFRESH_SHARED_LINK_MENU': {
          await this.refreshSharedLinkMenu();
          sendResponse({ success: true });
          break;
        }

        case 'FETCH_SHARED_LINKS': {
          await this.fetchPendingSharedLinks('message');
          sendResponse({ success: true });
          break;
        }

        case 'REALTIME_NOTIFY': {
          await this.dispatchRealtimePayload(message.payload);
          sendResponse({ success: true });
          break;
        }

        case 'START_WEBSOCKET':
        case 'STOP_WEBSOCKET': {
          // Handled by offscreen document; ignore if received here.
          sendResponse({ success: true });
          break;
        }
          
        case 'IMPORT_BROWSER_HISTORY': {
          const result = await this.syncManager.importBrowserHistory({
            force: message.force === true
          });
          sendResponse({ success: true, result });
          break;
        }

        case 'GET_UNIFIED_HISTORY': {
          const config = await this.storage.getConfig();
          if (!config.serverUrl || !config.deviceToken) {
            sendResponse({ success: false, error: 'Not paired', items: [] });
            break;
          }
          // Force refresh if cache is stale (>60s)
          const cache = await this.storage.getHistoryEventsCache();
          const age = cache ? Date.now() - (cache.updatedAt || 0) : Infinity;
          if (age > 60000) {
            try {
              this.apiClient.configure(config.serverUrl, config.deviceToken);
              const hist = await this.apiClient.getHistory({ limit: 1000 });
              if (Array.isArray(hist?.items)) {
                await this.storage.setHistoryEventsCache(hist.items);
              }
            } catch (e) {
              logger.warn('GET_UNIFIED_HISTORY refresh failed:', e);
            }
          }
          const items = await this.storage.getUnifiedHistory();
          sendResponse({ success: true, items });
          break;
        }

        default:
          logger.warn('Unknown message type:', message.type);
          sendResponse({ success: false, error: 'Unknown message type' });
      }
    } catch (error) {
      logger.error('Error handling message:', error);
      sendResponse({ success: false, error: error.message });
    }
    
    // Return true to keep message port open for async response
    return true;
  }

  async updateConfiguration(config, previousHint) {
    // The options page saves to storage before notifying, so it passes the
    // pre-save config; without it pairing-cleared/account-changed
    // transitions would be invisible here (storage already holds `next`).
    const stored = await this.storage.getConfig();
    const previous =
      previousHint && typeof previousHint === 'object'
        ? {
            serverUrl: previousHint.serverUrl || '',
            email: previousHint.email || '',
            deviceToken: previousHint.deviceToken || ''
          }
        : stored;
    // setConfig enforces the pairing guard: a server/email change without a
    // fresh token clears the old token instead of leaking it to the new
    // server. Always work from the resulting config, never the raw message.
    const next = await this.storage.setConfig(config || {});
    const normalize = MySyncPolicy.normalizeServerUrl;
    const serverChanged = normalize(previous.serverUrl) !== normalize(next.serverUrl);
    const emailChanged =
      String(previous.email || '').trim().toLowerCase() !==
      String(next.email || '').trim().toLowerCase();
    const pairingCleared = !!previous.deviceToken && !next.deviceToken;
    const accountChanged = serverChanged || emailChanged;

    if (pairingCleared) {
      // Disconnect / re-pair-required: full derived-state reset and stop
      // realtime, timers and alarms. Settings are kept.
      await this.resetDerivedState({ clearPairing: true });
    } else if (accountChanged && next.deviceToken) {
      // Paired to a different server/account in one write: derived state
      // from the old account must not carry over (queued events, bookmark
      // maps/base, caches), but the new pairing stays.
      await this.resetDerivedState({
        clearPairing: false,
        restartSchedules: false
      });
    }

    this.serverUrl = next.serverUrl || '';
    this.deviceToken = next.deviceToken || null;
    this.apiClient.configure(next.serverUrl, next.deviceToken);
    if (next.deviceToken) {
      this._pairingClearedForRevoke = false;
      if (next.deviceToken !== previous.deviceToken && MySyncPolicy.clearAuthFailure) {
        // Fresh pairing/rotation supersedes the old failure banner; the
        // sync below re-proves it and re-persists if it still fails.
        await MySyncPolicy.clearAuthFailure(this.storage);
      }
    }

    if (!this.isInitialized) {
      await this.initIfNeeded();
      return;
    }

    await this.updateSyncSchedule();
    await this.updateHeartbeatSchedule();
    await this.startFastSyncLoop();
    this.startRealtimeListener();
    if (this.bookmarkManager) {
      await this.bookmarkManager.setupAlarm();
    }

    // Pairing changed (or settings saved): the send-to-device menu
    // follows the new device list, and links queued for a freshly
    // paired device are delivered. refreshSharedLinkMenu no-ops to a
    // disabled item when unpaired.
    void this.refreshSharedLinkMenu({ force: true }).catch((e) =>
      logger.warn('Shared-link menu refresh failed:', e));
    if (next.serverUrl && next.deviceToken) {
      void this.fetchPendingSharedLinks('config').catch((e) =>
        logger.warn('Pending shared links fetch failed:', e));
      await this.syncManager.performSync({ full: true });
      this.queueBookmarkSync('config');
      // Import existing browser history after first pairing (non-blocking)
      void this.syncManager.importBrowserHistory().catch((e) =>
        logger.warn('Browser history import after config update failed:', e)
      );
    } else if (next.serverUrl && !pairingCleared) {
      // Unpaired health probe only; healthCheck sends no token. After an
      // explicit disconnect nothing runs until the next pairing.
      await this.syncManager.runHeartbeat();
    }

    await this.updateIconBadge();
  }

  /**
   * Full derived-state reset (storage + in-memory + realtime/timers/alarms),
   * shared by purge, revoke and disconnect. Storage clearing lives in
   * StorageManager.resetDerivedState; this wrapper stops everything that
   * could write derived state back or keep syncing with stale credentials.
   */
  async resetDerivedState(options = {}) {
    const clearPairing = options.clearPairing === true;
    this.stopRealtimeListener();
    if (this.fastSyncIntervalId) {
      clearInterval(this.fastSyncIntervalId);
      this.fastSyncIntervalId = null;
    }
    if (this._bookmarkSyncTimer) {
      clearTimeout(this._bookmarkSyncTimer);
      this._bookmarkSyncTimer = null;
    }
    this._bookmarkSyncPending = false;
    if (this.syncManager) {
      this.syncManager.stopTimers();
    }
    if (this.bookmarkManager) {
      this.bookmarkManager.stopTimers();
    }
    // Let in-flight work finish before clearing, or it could write derived
    // state (queue, bookmark maps, sync state) back after the reset.
    // Revocation during a sync reaches here via a fire-and-forget notify,
    // so waiting cannot deadlock the sync it waits for.
    if (this.syncManager) {
      const deadline = Date.now() + 35000;
      while (this.syncManager.isSyncing && Date.now() < deadline) {
        await new Promise((resolve) => setTimeout(resolve, 100));
      }
    }
    if (this.bookmarkManager) {
      await this.bookmarkManager._withSyncLock(async () => {});
    }
    if (this.tabManager) {
      await this.tabManager._withQueueLock(async () => {});
    }
    if (this.syncManager) {
      this.syncManager.resetInMemory();
    }
    if (this.tabManager) {
      this.tabManager.resetInMemory();
    }
    try {
      await this.ext.alarms.clear('periodicSync');
      await this.ext.alarms.clear('serverHeartbeat');
      await this.ext.alarms.clear('bookmarkSync');
    } catch (e) {
      logger.warn('Failed to clear alarms during reset:', e);
    }

    await this.storage.resetDerivedState(options);

    const config = await this.storage.getConfig();
    this.serverUrl = config.serverUrl || '';
    this.deviceToken = clearPairing ? null : config.deviceToken || null;
    this.apiClient.configure(config.serverUrl, this.deviceToken);
    if (clearPairing) {
      this.apiClient.setDeviceToken(null);
    }

    if (options.restartSchedules && config.serverUrl && config.deviceToken) {
      await this.updateSyncSchedule();
      await this.updateHeartbeatSchedule();
      await this.startFastSyncLoop();
      this.startRealtimeListener();
      if (this.bookmarkManager) {
        await this.bookmarkManager.setupAlarm();
      }
    }
    // Revoke/disconnect/purge: no stale device names in the menu.
    void this.refreshSharedLinkMenu({ force: true }).catch((e) =>
      logger.warn('Shared-link menu refresh failed:', e));
    await this.updateIconBadge();
  }

  /**
   * True when the user's background-sync interval has elapsed since the
   * last successful sync (or there has never been one).
   */
  async isSyncDue(config) {
    const intervalMs =
      typeof config.syncInterval === 'number' && config.syncInterval > 0
        ? config.syncInterval
        : MySyncPolicy.DEFAULT_SYNC_INTERVAL_MS;
    let last = this.syncManager.lastSyncTime
      ? this.syncManager.lastSyncTime.getTime()
      : 0;
    if (!last) {
      const st = await this.storage.getSyncState();
      last = st && st.lastSyncTime ? new Date(st.lastSyncTime).getTime() : 0;
    }
    if (!last || Number.isNaN(last)) {
      return true;
    }
    return Date.now() - last >= intervalMs;
  }

  /**
   * Coalesced bookmark sync for alarm/realtime/config triggers: bursts
   * collapse into one runSync, and a trigger arriving mid-sync schedules
   * exactly one follow-up instead of being dropped or stacking.
   */
  queueBookmarkSync(reason) {
    if (this._bookmarkSyncTimer) {
      clearTimeout(this._bookmarkSyncTimer);
    }
    this._bookmarkSyncTimer = setTimeout(() => {
      this._bookmarkSyncTimer = null;
      void this.runBookmarkSyncCoalesced(reason);
    }, 300);
  }

  async runBookmarkSyncCoalesced(reason) {
    if (this._bookmarkSyncInFlight) {
      this._bookmarkSyncPending = true;
      return this._bookmarkSyncInFlight;
    }
    const run = (async () => {
      try {
        if (this.bookmarkManager && this.bookmarkManager.hasBookmarksAPI()) {
          await this.bookmarkManager.runSync();
        }
      } catch (e) {
        logger.warn('Bookmark sync (' + (reason || 'trigger') + ') failed:', e);
      }
    })();
    this._bookmarkSyncInFlight = run;
    try {
      await run;
    } finally {
      this._bookmarkSyncInFlight = null;
      if (this._bookmarkSyncPending) {
        this._bookmarkSyncPending = false;
        this.queueBookmarkSync('pending');
      }
    }
  }

  // ------------------------------------------------------------------
  // Send link to device. Sender: "Send to device" context-menu submenu
  // (link + page contexts) and the popup chooser. Receiver: realtime
  // shared_link events plus pending fetches on startup/periodic sync;
  // auto-open in a new tab by default (Chrome behaviour), notification
  // + popup inbox only when the user turned sharedLinkAutoOpen off.
  // Every handled link is remembered locally
  // (dedupe) and acked server-side (deleted), so it is delivered once.
  // ------------------------------------------------------------------

  menusApi() {
    // Chrome: contextMenus. Firefox accepts the contextMenus permission
    // and namespace as an alias of menus; prefer it, fall back to menus.
    return this.ext.contextMenus || this.ext.menus || null;
  }

  async ownDeviceId(config) {
    const cfg = config || (await this.storage.getConfig());
    if (cfg.deviceId) {
      return cfg.deviceId;
    }
    const info = await this.storage.getDeviceInfo();
    return (info && info.id) || '';
  }

  /**
   * Rebuild the context menu from a device list. The signature check
   * keeps cache-change/heartbeat refreshes from churning the menu when
   * nothing changed; force rebuilds anyway (startup, pairing change —
   * menus do not survive a browser restart).
   */
  applySharedLinkMenu(devices, options = {}) {
    const run = this._sharedLinkMenuChain.then(() =>
      this._applySharedLinkMenu(devices, options));
    this._sharedLinkMenuChain = run.catch(() => {});
    return run;
  }

  async _applySharedLinkMenu(devices, options = {}) {
    const menus = this.menusApi();
    if (!menus || typeof menus.create !== 'function') {
      return;
    }
    const config = await this.storage.getConfig();
    const paired = !!(config.serverUrl && config.deviceToken);
    const items = paired
      ? MySyncPolicy.sharedLinkMenuItems(devices, await this.ownDeviceId(config))
      : [];
    const emptyTitle = paired
      ? 'No other paired devices'
      : 'Pair this browser first';
    const signature = JSON.stringify({
      paired,
      items: items.map((i) => [i.id, i.title]),
      emptyTitle: items.length ? '' : emptyTitle
    });
    if (!options.force && signature === this._sharedLinkMenuSignature) {
      return;
    }

    if (typeof menus.removeAll === 'function') {
      await menus.removeAll();
    }
    const contexts = ['link', 'page'];
    await menus.create({
      id: 'mysync-send-link',
      title: 'Send to device',
      contexts
    });
    if (items.length === 0) {
      await menus.create({
        id: 'mysync-send-link-empty',
        parentId: 'mysync-send-link',
        title: emptyTitle,
        contexts,
        enabled: false
      });
      this._sharedLinkMenuSignature = signature;
      return;
    }
    for (const item of items) {
      await menus.create({
        id: item.id,
        parentId: 'mysync-send-link',
        title: item.title,
        contexts
      });
    }
    // Only now: a failed rebuild must be retried by the next refresh,
    // not remembered as done.
    this._sharedLinkMenuSignature = signature;
  }

  /**
   * Fetch the paired device list (GET /devices) and rebuild the menu.
   * Offline/unpaired is graceful: unpaired shows the disabled item,
   * a failed fetch falls back to the cached list, and with no cache
   * the existing menu is left alone rather than wiped.
   */
  async refreshSharedLinkMenu(options = {}) {
    const menus = this.menusApi();
    if (!menus) {
      return;
    }
    const config = await this.storage.getConfig();
    if (!config.serverUrl || !config.deviceToken) {
      await this.applySharedLinkMenu([], options);
      return;
    }
    this.apiClient.configure(config.serverUrl, config.deviceToken);
    try {
      const response = await this.apiClient.getDevices();
      const devices = response && Array.isArray(response.devices)
        ? response.devices
        : [];
      await this.storage.setCachedDevicesList(devices);
      await this.applySharedLinkMenu(devices, options);
    } catch (e) {
      logger.warn('Could not refresh device list for send menu:', e);
      const cached = await this.storage.getCachedDevicesList();
      if (cached && Array.isArray(cached.devices)) {
        await this.applySharedLinkMenu(cached.devices, options);
      }
    }
  }

  /** Best-effort user notification; never throws into callers. */
  async showSharedLinkNotification(notificationId, title, message, options = {}) {
    if (!this.ext.notifications || typeof this.ext.notifications.create !== 'function') {
      return false;
    }
    const base = {
      type: 'basic',
      iconUrl: this.ext.runtime.getURL('icons/icon-128.png'),
      title,
      message
    };
    try {
      // Received links stay until acted on where the platform allows
      // it (Chrome); a platform that rejects the flag gets the plain
      // notification instead of none.
      await this.ext.notifications.create(notificationId,
        options.requireInteraction ? { ...base, requireInteraction: true } : base);
      return true;
    } catch (e) {
      if (options.requireInteraction) {
        try {
          await this.ext.notifications.create(notificationId, base);
          return true;
        } catch (e2) {
          logger.warn('Could not show notification:', e2);
          return false;
        }
      }
      logger.warn('Could not show notification:', e);
      return false;
    }
  }

  async handleSharedLinkMenuClick(info, tab) {
    await this.initIfNeeded();
    const targetDeviceId = MySyncPolicy.sharedLinkTargetFromMenuId(info && info.menuItemId);
    if (!targetDeviceId) {
      return;
    }
    if (tab && tab.incognito) {
      await this.showSharedLinkNotification(
        `mysync-send-link-failed:${Date.now()}`,
        'MySync',
        'Links from incognito/private windows are never sent.'
      );
      return;
    }
    const link = MySyncPolicy.sharedLinkFromContext(info, tab);
    if (!link) {
      await this.showSharedLinkNotification(
        `mysync-send-link-failed:${Date.now()}`,
        'MySync',
        'Only http/https links can be sent to a device.'
      );
      return;
    }
    await this.sendSharedLinkToDevice(targetDeviceId, link.url, link.title);
  }

  /**
   * Queue a link for another paired device. Reports the outcome with a
   * notification (a context-menu click has no other feedback surface)
   * and returns {success, error} for message callers.
   */
  async sendSharedLinkToDevice(targetDeviceId, url, title) {
    const config = await this.storage.getConfig();
    if (!config.serverUrl || !config.deviceToken) {
      const error = 'Pair this browser first, then send the link again.';
      await this.showSharedLinkNotification(
        `mysync-send-link-failed:${Date.now()}`, 'MySync', error);
      return { success: false, error };
    }
    // Name for the confirmation, from the cached list when available.
    let targetName = 'device';
    try {
      const cached = await this.storage.getCachedDevicesList();
      const target = MySyncPolicy.sharedLinkTargets(
        cached && cached.devices, await this.ownDeviceId(config)
      ).find((t) => t.deviceId === targetDeviceId);
      if (target) {
        targetName = target.title;
      }
    } catch (e) {
      // Name is decoration; the send below is what matters.
    }
    this.apiClient.configure(config.serverUrl, config.deviceToken);
    try {
      await this.apiClient.sendSharedLink(targetDeviceId, url, title || '');
    } catch (e) {
      logger.warn('Send link to device failed:', e);
      const error = `Could not send link to ${targetName}: ${(e && e.message) || 'network error'}`;
      await this.showSharedLinkNotification(
        `mysync-send-link-failed:${Date.now()}`, 'MySync', error);
      return { success: false, error };
    }
    await this.showSharedLinkNotification(
      `mysync-send-link-sent:${Date.now()}`,
      'MySync',
      `Link sent to ${targetName}.`
    );
    return { success: true };
  }

  /** Fetch links queued for this device and handle each, oldest first. */
  async fetchPendingSharedLinks(reason) {
    if (this._sharedLinkFetchInFlight) {
      return this._sharedLinkFetchInFlight;
    }
    const run = (async () => {
      const config = await this.storage.getConfig();
      if (!config.serverUrl || !config.deviceToken) {
        return;
      }
      this.apiClient.configure(config.serverUrl, config.deviceToken);
      let links;
      try {
        const response = await this.apiClient.getPendingSharedLinks();
        links = response.links;
      } catch (e) {
        // Offline, or an older server without the endpoint (404):
        // links stay queued server-side and the next fetch retries.
        logger.warn(
          'Pending shared links fetch failed (' + (reason || 'fetch') + '):',
          (e && e.message) || e);
        return;
      }
      for (const link of links) {
        await this.handleSharedLinkQueued(link);
      }
    })();
    this._sharedLinkFetchInFlight = run;
    try {
      await run;
    } finally {
      this._sharedLinkFetchInFlight = null;
    }
  }

  /** Serialize received-link handling; realtime and fetch must not race. */
  handleSharedLinkQueued(rawLink) {
    const run = this._sharedLinkChain.then(() => this.handleSharedLink(rawLink));
    // Keep the chain alive after a failure; the caller still sees it.
    this._sharedLinkChain = run.catch(() => {});
    return run;
  }


  /** Open or notify for one received link; 'ignore' does nothing. */
  async performSharedLinkAction(action, link) {
    if (action === 'open') {
      await this.ext.tabs.create({ url: link.url });
      return;
    }
    if (action !== 'notify') {
      return;
    }
    const notificationId = `mysync-shared-link:${link.id}`;
    // Persist the click target and the popup inbox entry first: the
    // service worker may restart before the user clicks, the OS may
    // suppress or auto-dismiss the notification, and the link is
    // acked once shown — the inbox is what guarantees it is findable.
    const urls = await this.storage.get('sharedLinkNotificationUrls', {});
    urls[notificationId] = link.url;
    await this.storage.set('sharedLinkNotificationUrls', urls);
    await this.storage.set('receivedSharedLinks',
      MySyncPolicy.addReceivedSharedLink(
        await this.storage.get('receivedSharedLinks', []), link));
    const note = MySyncPolicy.sharedLinkNotification(link);
    const shown = await this.showSharedLinkNotification(
      notificationId, note.title, note.message, { requireInteraction: true });
    await this.updateIconBadge();
    if (!shown) {
      // Notifications unavailable: open the tab rather than lose a
      // link someone deliberately sent to this device. It stays in
      // the inbox too, so the popup still shows what arrived.
      logger.warn('Notification unavailable; opening received link instead');
      await this.ext.tabs.create({ url: link.url });
    }
  }

  async handleSharedLink(rawLink) {
    const link = MySyncPolicy.normalizeSharedLink(rawLink);
    if (!link) {
      return;
    }
    const config = await this.storage.getConfig();
    if (!config.serverUrl || !config.deviceToken) {
      return;
    }
    const seen = await this.storage.get('handledSharedLinkIds', []);
    const action = MySyncPolicy.decideSharedLinkAction(link, {
      autoOpen: config.sharedLinkAutoOpen !== false,
      seen
    });

    try {
      await this.performSharedLinkAction(action, link);
    } catch (e) {
      // Not handled: leave the row queued (no seen record, no ack) so
      // the next fetch retries, and let the rest of the batch proceed.
      logger.warn('Could not handle received link; will retry:', e);
      return;
    }
    // 'ignore' (duplicate, malformed, non-http): fall through to the
    // ack so the row is cleared and never redelivered.


    // Remember before acking: if the ack fails or the worker dies, the
    // redelivery is deduped locally and acked then, never re-notified.
    await this.storage.set(
      'handledSharedLinkIds',
      MySyncPolicy.rememberSharedLink(seen, link.id)
    );
    this.apiClient.configure(config.serverUrl, config.deviceToken);
    try {
      await this.apiClient.ackSharedLink(link.id);
    } catch (e) {
      if (e && e.statusCode === 404) {
        // Already acked (realtime/fetch race): the desired end state.
        return;
      }
      logger.warn('Shared link ack failed; will retry on next fetch:', e);
    }
  }

  async handleSharedLinkNotificationClick(notificationId) {
    const urls = await this.storage.get('sharedLinkNotificationUrls', {});
    const url = urls && urls[notificationId];
    if (!url) {
      return;
    }
    await this.forgetSharedLinkNotification(notificationId);
    if (String(notificationId).startsWith('mysync-shared-link:')) {
      await this.storage.set('receivedSharedLinks',
        MySyncPolicy.removeReceivedSharedLink(
          await this.storage.get('receivedSharedLinks', []),
          String(notificationId).slice('mysync-shared-link:'.length)));
      await this.updateIconBadge();
    }
    if (this.ext.notifications && typeof this.ext.notifications.clear === 'function') {
      try {
        await this.ext.notifications.clear(notificationId);
      } catch (e) {
        // Already gone; opening the link is what matters.
      }
    }
    if (MySyncPolicy.isSyncableUrl(url)) {
      await this.ext.tabs.create({ url });
    }
  }

  async forgetSharedLinkNotification(notificationId) {
    const urls = await this.storage.get('sharedLinkNotificationUrls', {});
    if (urls && Object.prototype.hasOwnProperty.call(urls, notificationId)) {
      delete urls[notificationId];
      await this.storage.set('sharedLinkNotificationUrls', urls);
    }
  }

  /**
   * Route one realtime payload: revocation tears down pairing, bookmark
   * changes pull bookmarks, purge/history-clear refresh everything, tab
   * changes sync tabs. Automatic-sync settings are honoured by the
   * performSync gate and by BookmarkManager.runSync itself.
   */
  async dispatchRealtimePayload(rawPayload) {
    if (!(await this.isPaired())) {
      return;
    }
    const handled = await this.handleRealtimePayload(rawPayload);
    if (handled) {
      return;
    }
    let type = '';
    try {
      const evt = typeof rawPayload === 'string' ? JSON.parse(rawPayload) : rawPayload;
      type = (evt && evt.type) || '';
    } catch (e) {
      type = '';
    }
    if (type === 'shared_link') {
      // Addressed to this device by the server (targeted realtime);
      // the stored row + ack are authoritative, this is the fast path.
      let evt = null;
      try {
        evt = typeof rawPayload === 'string' ? JSON.parse(rawPayload) : rawPayload;
      } catch (e) {
        evt = null;
      }
      if (evt && evt.link) {
        const config = await this.storage.getConfig();
        const ownId = config.deviceId || (await this.storage.getDeviceInfo())?.id;
        if (!evt.target_device_id || !ownId || evt.target_device_id === ownId) {
          await this.handleSharedLinkQueued(evt.link);
        } else {
          // Target id disagrees with our stored id (stale after a
          // re-pair): the server addressed this stream, so trust the
          // stored queue instead of dropping the link — pending is
          // keyed by the token's device, which cannot be stale.
          await this.fetchPendingSharedLinks('realtime-target-mismatch');
        }
      }
      return;
    }
    if (type === 'bookmark_change') {
      this.queueBookmarkSync('realtime');
      return;
    }
    if (type === 'data_purged') {
      // Another device purged the account. Reset derived state with an
      // empty-server baseline instead of syncing: an immediate sync/bookmark
      // push would resurrect the purged history and bookmark tree. The
      // reset also detaches the local pre-purge bookmarks so a later edit
      // cannot re-upload them; they stay in this browser, unsynced.
      let bookmarkVersion = 0;
      try {
        const evt = typeof rawPayload === 'string' ? JSON.parse(rawPayload) : rawPayload;
        bookmarkVersion = Number(evt && evt.bookmark_version) || 0;
      } catch (e) { /* older server: pull/409 paths still guard */ }
      await this.resetDerivedState({
        clearPairing: false,
        bookmarkBaseline: 'empty-server',
        bookmarkVersion,
        purgedVersion: bookmarkVersion,
        historyImport: 'mark-current',
        restartSchedules: true
      });
      return;
    }
    if (type === 'tab_change') {
      // Another device's tabs changed: pull remote tabs even inside
      // the 30s throttle, or the device list stays stale until the
      // next periodic interval.
      await this.syncManager.performSync({ forceRemote: true });
      return;
    }
    if (type === 'history_cleared') {
      // Drop the local history cache and any not-yet-uploaded events, which
      // would otherwise recreate the cleared history on the next sync.
      await this.tabManager.clearEventQueue();
      await this.storage.remove('historyEventsCache');
      this.syncManager._lastHistoryCacheAt = 0;
      await this.storage.set('lastExtensionActivityAt', Date.now());
      return;
    }
    if (type === 'connected' || rawPayload === 'pong') return;
    // tab_change, unknown: tab/history sync.
    await this.syncManager.performSync();
  }

  // handleRealtimePayload parses a server push payload and handles
  // special event types (device_revoked) that shouldn't just trigger a
  // normal sync. Returns true when the message was fully handled so
  // callers know to skip their default "performSync on any message"
  // behaviour.
  async handleRealtimePayload(rawPayload) {
    if (!rawPayload) return false;
    let evt = null;
    try {
      evt = typeof rawPayload === 'string' ? JSON.parse(rawPayload) : rawPayload;
    } catch (error) {
      return false;
    }
    if (!evt || typeof evt !== 'object' || !evt.type) {
      return false;
    }

    if (evt.type !== 'device_revoked') {
      return false;
    }

    // Only react if the revocation targets *this* device; other devices'
    // revocations are irrelevant to our local credentials but are fine to
    // surface in UI (the options page refreshes on its own).
    const deviceInfo = await this.storage.getDeviceInfo();
    const localId = deviceInfo?.id;
    if (!localId || evt.device_id !== localId) {
      // Another device left the account; drop it from the send menu.
      void this.refreshSharedLinkMenu().catch((e) =>
        logger.warn('Shared-link menu refresh failed:', e));
      return true;
    }

    await this.clearPairingAfterServerRevoke('sse_push');
    return true;
  }

  /**
   * EventSource can sit CLOSED or wedged in CONNECTING after timeouts/sleep
   * while we still hold a reference. Clear so startRealtimeListener can reopen.
   */
  dropStaleEventSourceIfNeeded() {
    if (!this.realtimeSource || this.realtimeMode === 'ws') {
      return;
    }
    const rs = this.realtimeSource.readyState;
    if (rs === EventSource.CLOSED) {
      logger.warn('SSE EventSource closed; clearing for reconnect');
      this.stopRealtimeListener();
      return;
    }
    if (rs === EventSource.CONNECTING) {
      const age = Date.now() - (this._sseCreatedAt || 0);
      if (age > 25000) {
        logger.warn('SSE stuck CONNECTING; clearing for reconnect');
        this.stopRealtimeListener();
      }
    }
  }

  /**
   * Coded 401 notice from an authed call (this context via
   * mySyncNotifyAuthFailure, popup/options via LOCAL_AUTH_FAILED /
   * LOCAL_DEVICE_REVOKED). Expired gets one heal attempt per token per
   * few minutes; revoked tears the pairing down; invalid persists the
   * honest re-pair state. Notices for a token that has since been
   * replaced are stale and ignored — a slow call made with the old
   * token must not clear the new pairing.
   */
  async handleAuthFailure(code, message, fingerprint) {
    if (this._authFailureInFlight) {
      return this._authFailureInFlight;
    }
    const run = (async () => {
      const config = await this.storage.getConfig();
      if (!config.deviceToken) {
        return;
      }
      if (fingerprint && MySyncPolicy.tokenFingerprint &&
          fingerprint !== MySyncPolicy.tokenFingerprint(config.deviceToken)) {
        logger.warn('Ignoring stale auth-failure notice for a replaced token', code);
        return;
      }
      const authState = MySyncPolicy.classifyAuthError
        ? MySyncPolicy.classifyAuthError({ code, statusCode: 401 }, config)
        : null;
      if (authState === 'revoked') {
        await this.clearPairingAfterServerRevoke('http_401', fingerprint);
        return;
      }
      if (authState === 'expired') {
        const fp = MySyncPolicy.tokenFingerprint
          ? MySyncPolicy.tokenFingerprint(config.deviceToken)
          : '';
        const last = this._lastHealNotice;
        if (last && last.fingerprint === fp &&
            Date.now() - last.at < (MySyncPolicy.TOKEN_HEAL_MIN_GAP_MS || 300000)) {
          // Already attempted for this token recently; the persisted
          // state from that attempt stands until manual action or the
          // next spaced retry.
          if (MySyncPolicy.persistAuthFailure) {
            await MySyncPolicy.persistAuthFailure(this.storage, 'expired', {
              attemptedToken: config.deviceToken
            });
          }
          await this.updateIconBadge();
          return;
        }
        this._lastHealNotice = { fingerprint: fp, at: Date.now() };
        try {
          const healed = MySyncPolicy.healExpiredToken
            ? await MySyncPolicy.healExpiredToken(this.storage, this.apiClient)
            : null;
          if (healed) {
            this.onTokenRefreshed(healed);
            void this.syncManager.performSync({ full: true });
          }
        } catch (e) {
          // persistAuthFailure already ran inside the refresh; the
          // banner/badge below carry the honest state. A revoked verdict
          // from heal means the device itself is gone: tear down like
          // any other revocation notice.
          logger.warn('Expired-token heal failed:', e);
          const healState = MySyncPolicy.classifyAuthError
            ? MySyncPolicy.classifyAuthError(e, config)
            : null;
          if (healState === 'revoked') {
            await this.clearPairingAfterServerRevoke('heal_revoked', fp);
            return;
          }
        }
        await this.updateIconBadge();
        return;
      }
      if (authState === 'invalid' && MySyncPolicy.persistAuthFailure) {
        await MySyncPolicy.persistAuthFailure(this.storage, 'invalid', {
          attemptedToken: config.deviceToken
        });
        await this.updateIconBadge();
      }
    })();
    this._authFailureInFlight = run;
    try {
      await run;
    } finally {
      this._authFailureInFlight = null;
    }
  }

  /**
   * Server revoked this device (or its token). Idempotent so SSE + HTTP can race.
   * A fingerprint, when given, must match the current token: a revocation
   * notice for a superseded token does not clear the new pairing.
   */
  async clearPairingAfterServerRevoke(source, fingerprint) {
    if (this._pairingClearedForRevoke) {
      return;
    }
    if (fingerprint && MySyncPolicy.tokenFingerprint) {
      const config = await this.storage.getConfig();
      if (config.deviceToken &&
          fingerprint !== MySyncPolicy.tokenFingerprint(config.deviceToken)) {
        logger.warn('Ignoring stale revocation notice for a replaced token');
        return;
      }
    }
    this._pairingClearedForRevoke = true;
    logger.warn('Device access revoked on server; clearing local pairing and cached data', source || '');
    try {
      await this.resetDerivedState({
        clearPairing: true,
        authState: 'revoked',
        lastServerError: 'This device was unpaired on the server. Open Settings to pair again.'
      });
    } catch (error) {
      logger.warn('Failed to clear credentials after revocation:', error);
    }
  }

  /**
   * Cheap wake when user opens a tab: if SSE isn't OPEN, reconnect. MV3 workers
   * often miss onerror timers; user activity makes catch-up feel instant.
   */
  async nudgeRealtimeIfStale() {
    try {
      const now = Date.now();
      const config = await this.storage.getConfig();
      if (config.enableRealtime === false || !config.serverUrl || !config.deviceToken) {
        return;
      }
      if (this.realtimeMode === 'ws' && this.ext.offscreen?.createDocument) {
        let wsOpen = false;
        try {
          const st = await this.ext.runtime.sendMessage({ type: 'WS_STATUS' });
          wsOpen = !!(st && st.open);
        } catch (e) {
          wsOpen = false;
        }
        if (wsOpen) {
          return;
        }
        logger.info('[MySync:realtime] nudge: WebSocket not open; forcing reconnect');
        this.startRealtimeListener({ force: true });
        return;
      }
      if (this.realtimeMode === 'ws') {
        this.startRealtimeListener({ force: true });
        return;
      }
      if (
        this.realtimeSource &&
        this.realtimeSource.readyState === EventSource.OPEN
      ) {
        return;
      }
      // CONNECTING with a fresh EventSource — don't spam startRealtimeListener.
      if (
        this.realtimeSource &&
        this.realtimeSource.readyState === EventSource.CONNECTING &&
        now - (this._sseCreatedAt || 0) < 20000
      ) {
        return;
      }
      // Bursty onUpdated('complete'|'url'): coalesce reconnect attempts.
      if (
        now - this._lastRealtimeNudgeStartedAt < this._realtimeNudgeMinGapMs &&
        this.realtimeSource &&
        this.realtimeSource.readyState === EventSource.CONNECTING
      ) {
        return;
      }
      this._lastRealtimeNudgeStartedAt = now;
      this.dropStaleEventSourceIfNeeded();
      logger.info('[MySync:realtime] nudge: reconnecting SSE', {
        hadSource: !!this.realtimeSource,
        readyState: this.realtimeSource && this.realtimeSource.readyState
      });
      this.startRealtimeListener({ force: true });
    } catch (e) {
      logger.warn('nudgeRealtimeIfStale:', e);
    }
  }

  startRealtimeListener(options) {
    const force = options && options.force === true;
    const useRealtime = async () => {
      const config = await this.storage.getConfig();
      if (config.enableRealtime === false) {
        this.stopRealtimeListener();
        return;
      }
      if (!config.serverUrl || !config.deviceToken) {
        // Explicitly tear down any live WS/SSE: returning silently here left
        // a disconnected device's realtime channel (and token) connected.
        this.stopRealtimeListener();
        return;
      }

      this.dropStaleEventSourceIfNeeded();

      const useWebSocket = !!this.ext.offscreen?.createDocument;
      const realtimeKey = `${config.serverUrl}|${config.deviceToken}|${useWebSocket ? 'ws' : 'sse'}`;
      // Same URL/token/mode but EventSource may be CLOSED (network blip, server
      // idle timeout, MV3 worker recycling) while we still hold realtimeKey —
      // reconnect instead of believing the channel is healthy.
      if (!force && this.realtimeKey === realtimeKey) {
        if (useWebSocket && this.realtimeMode === 'ws') {
          return;
        }
        if (!useWebSocket && this.realtimeSource) {
          const rs = this.realtimeSource.readyState;
          if (rs === EventSource.OPEN) {
            return;
          }
          if (rs === EventSource.CONNECTING) {
            const age = Date.now() - (this._sseCreatedAt || 0);
            if (age < 20000) {
              return;
            }
          }
        }
      }

      this.stopRealtimeListener();
      this.realtimeKey = realtimeKey;

      if (useWebSocket) {
        await this.createOffscreenDocument();
        try {
          await this.ext.runtime.sendMessage({
            type: 'START_WEBSOCKET',
            serverUrl: config.serverUrl,
            deviceToken: config.deviceToken
          });
          this.realtimeMode = 'ws';
          return;
        } catch (error) {
          logger.warn('Failed to start WebSocket listener, falling back to SSE:', error);
        }
      }

      const sseUrl = `${config.serverUrl.replace(/\/$/, '')}/realtime/sse?token=${encodeURIComponent(config.deviceToken)}`;
      try {
        const source = new EventSource(sseUrl);
        this._sseCreatedAt = Date.now();
        this.realtimeSource = source;
        this.realtimeRetryMs = 5000;
        this.realtimeMode = 'sse';

        source.onopen = () => {
          this.realtimeRetryMs = 5000;
          void this.syncManager.performSync().catch((e) => logger.warn('SSE open sync:', e));
        };

        source.onmessage = async (event) => {
          if (!event?.data) return;
          if (event.data.includes('"ping"')) return;
          try {
            await this.dispatchRealtimePayload(event.data);
          } catch (error) {
            logger.warn('Realtime sync failed:', error);
          }
        };

        source.onerror = () => {
          this.stopRealtimeListener();
          setTimeout(() => this.startRealtimeListener({ force: true }), this.realtimeRetryMs);
          this.realtimeRetryMs = Math.min(this.realtimeRetryMs * 2, 60000);
        };
      } catch (error) {
        logger.warn('Failed to start realtime listener:', error);
      }
    };

    useRealtime();
  }

  stopRealtimeListener() {
    if (this.realtimeSource) {
      this.realtimeSource.close();
      this.realtimeSource = null;
    }
    // Always tell the offscreen document to stop, even when this worker
    // instance never started it (MV3 restart): it may still hold a socket
    // with the old token. Harmless when no offscreen document exists.
    try {
      const sent = this.ext.runtime.sendMessage({ type: 'STOP_WEBSOCKET' });
      if (sent && typeof sent.catch === 'function') {
        sent.catch(() => {});
      }
    } catch (e) {
      // No receiver; nothing to stop.
    }
    this.realtimeMode = null;
    this.realtimeKey = null;
    this._sseCreatedAt = 0;
  }

  async createOffscreenDocument() {
    // Chrome-specific: Create offscreen document for WebSocket connections
    try {
      if (await this.hasOffscreenDocument()) {
        return;
      }
      
      await this.ext.offscreen.createDocument({
        url: this.ext.runtime.getURL('src/offscreen/offscreen.html'),
        // Chrome's offscreen reason enum has no WebSocket/keepalive value;
        // DOM_SCRAPING is the closest permitted reason for a document whose
        // only job is holding a network connection open. The justification
        // states the real use plainly for store review.
        reasons: ['DOM_SCRAPING'],
        justification: 'Hold a persistent WebSocket connection to the user-configured MySync server so tab, bookmark and history changes sync in real time; the MV3 service worker cannot keep a socket open while idle. No page content is read.'
      });
      
      logger.log('Offscreen document created');
    } catch (error) {
      logger.error('Failed to create offscreen document:', error);
    }
  }

  async hasOffscreenDocument() {
    if (!this.ext.offscreen) {
      return false;
    }
    
    try {
      const documents = await this.ext.offscreen.hasDocument();
      return documents;
    } catch (error) {
      return false;
    }
  }

  isRestrictedUrl(url) {
    // Shared allowlist (http/https only); see shared/policy.js.
    return MySyncPolicy.isRestrictedUrl(url);
  }
}

// Initialize background service
const backgroundService = new BackgroundService();

// Service worker: activate and cold-start (MV3 may not re-fire activate after sleep)
self.addEventListener('activate', (event) => {
  logger.log('Service worker activated');
  event.waitUntil(backgroundService.initIfNeeded());
});
backgroundService.initIfNeeded().catch((e) => logger.error('Background init:', e));

// Handle service worker installation
self.addEventListener('install', () => {
  logger.log('Service worker installed');
  // Skip waiting to activate immediately
  self.skipWaiting();
});

// Export for testing
if (typeof module !== 'undefined') {
  module.exports = { BackgroundService };
}
