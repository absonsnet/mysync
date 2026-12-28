// Sync Manager - Handles synchronization with the server
/* global MySyncPolicy */
(function (globalScope) {
  const ext = typeof browser !== 'undefined' ? browser : chrome;
  const policy = globalScope.MySyncPolicy || {};

  class SyncManager {
  constructor(backgroundService) {
    this.backgroundService = backgroundService;
    this.storage = backgroundService.storage;
    this.apiClient = backgroundService.apiClient;
    this.tabManager = backgroundService.tabManager;
    
    this.syncTimeout = null;
    /** Handle for the failure-retry timer; kept so retries can't stack up. */
    this.retryTimeout = null;
    this.isSyncing = false;
    this.lastSyncTime = null;
    this.lastServerVersion = 0;
    this.syncBackoffMs = 1000; // Start with 1 second
    this.maxBackoffMs = 300000; // Max 5 minutes
    // Tab events (onUpdated) can fire many times per second; 300ms caused a full
    // doSync (events+snapshot+remote+history) for each burst. Coalesce to ~1s.
    this.debounceMs = 1000;
    this._lastSnapshotSignature = null;
    this._lastHistoryCacheAt = 0;
    this._lastRemoteTabsAt = 0;
    /** When true, doSync must not skip snapshot/history/remote throttles. */
    this._forceFullSync = false;
    /** When true, doSync must pull remote tabs even inside the throttle. */
    this._forceRemoteSync = false;
    /** Last rate-limit deadline written to storage, to avoid redundant writes. */
    this._persistedRateLimitUntil = 0;
  }

  async initialize() {
    logger.log('Initializing sync manager...');
    
    // Load last sync time
    const syncState = await this.storage.getSyncState();
    if (syncState) {
      this.lastSyncTime = new Date(syncState.lastSyncTime);
      this.lastServerVersion = syncState.lastServerVersion || 0;
      logger.log('Last sync time:', this.lastSyncTime);
    }

    const act = await this.storage.get('lastExtensionActivityAt', 0);
    if (!act) {
      await this.storage.set('lastExtensionActivityAt', Date.now());
    }
  }

  /** Stop pending debounce/retry timers (disconnect/revoke/purge reset). */
  stopTimers() {
    if (this.syncTimeout) {
      clearTimeout(this.syncTimeout);
      this.syncTimeout = null;
    }
    if (this.retryTimeout) {
      clearTimeout(this.retryTimeout);
      this.retryTimeout = null;
    }
  }

  /** Drop in-memory derived state (purge/revoke/disconnect reset). */
  resetInMemory() {
    this.stopTimers();
    this.isSyncing = false;
    this.lastSyncTime = null;
    this.lastServerVersion = 0;
    this.syncBackoffMs = 1000;
    this._lastSnapshotSignature = null;
    this._lastHistoryCacheAt = 0;
    this._lastRemoteTabsAt = 0;
    this._forceFullSync = false;
    this._forceRemoteSync = false;
    this._persistedRateLimitUntil = 0;
    if (this.apiClient) {
      this.apiClient.observedServerEpoch = null;
    }
  }

  /**
   * Forget the unchanged-tabs signature and pull throttles without
   * disturbing an in-flight sync. For storage-only resets (a device
   * learning of a purge via the bookmark pull/409 path), where the
   * full background reset wrapper never runs: without this, automatic
   * syncs keep skipping the snapshot upload because the tabs look
   * unchanged, while the server holds none of them.
   */
  invalidateSnapshot() {
    this._lastSnapshotSignature = null;
    this._lastRemoteTabsAt = 0;
    this._lastHistoryCacheAt = 0;
  }

  async queueSync() {
    // Debounce sync requests to avoid excessive API calls
    if (this.syncTimeout) {
      clearTimeout(this.syncTimeout);
    }

    this.syncTimeout = setTimeout(() => {
      void this.performSync().catch((e) => logger.error('queueSync:', e));
    }, this.debounceMs);
  }

  performSync(options = {}) {
    // Single-flight, claimed synchronously before any await: checking
    // isSyncing here but setting it after config/refresh reads let
    // concurrent alarm/fast-loop/realtime/manual syncs all enter
    // doSync and race uploads, queue removal and version state.
    if (this._syncInFlight) {
      logger.log('Sync already in progress, skipping');
      return Promise.resolve({ skipped: true });
    }
    this.isSyncing = true;
    this._syncInFlight = this._performSync(options).finally(() => {
      this._syncInFlight = null;
      this.isSyncing = false;
    });
    return this._syncInFlight;
  }

  async _performSync(options = {}) {

    const config = await this.storage.getConfig();
    if (!config.serverUrl || !config.deviceToken) {
      logger.log('Server not configured, skipping sync');
      return { error: 'Not configured' };
    }
    // syncEnabled=false stops every AUTOMATIC path (alarms, realtime
    // nudges, tab-event queue, fast loop) centrally here, so no caller can
    // forget the check. An explicit manual sync (options.manual) still
    // runs: the user pressed the button.
    if (config.syncEnabled === false && options.manual !== true) {
      return { skipped: true, disabled: true };
    }

    // Always talk to the stored (serverUrl, token) pair together, even if
    // this context's client was configured before a settings change.
    this.apiClient.configure(config.serverUrl, config.deviceToken);

    // Rotate before expiry, heal after it (throttled; no-op when fresh).
    // A manual sync forces one heal attempt past the throttle.
    if (policy.refreshTokenIfNeeded) {
      try {
        const refreshed = await policy.refreshTokenIfNeeded(this.storage, this.apiClient, {
          forceHeal: options.manual === true
        });
        if (refreshed && this.backgroundService &&
            typeof this.backgroundService.onTokenRefreshed === 'function') {
          this.backgroundService.onTokenRefreshed(refreshed);
        }
      } catch (e) {
        logger.warn('Device token refresh failed; continuing with current token:', e);
      }
    }

    // Server told us to back off. Every caller (fast loop, alarms, SSE nudge,
    // popup) lands here, so refuse cheaply and schedule exactly one wake-up
    // for when the window clears instead of burning the quota further.
    const waitMs = this.apiClient.rateLimitRemainingMs();
    if (waitMs > 0) {
      logger.warn(`Rate limited; skipping sync for ${Math.ceil(waitMs / 1000)}s`);
      // Persist the deadline so the popup can explain the pause even when the
      // service worker is asleep and it has to read state from storage. Every
      // caller lands here once a second during a pause, so only write when the
      // deadline actually moves — otherwise this floods storage.onChanged and
      // re-renders the options page on every tick.
      const until = Date.now() + waitMs;
      if (Math.abs(until - (this._persistedRateLimitUntil || 0)) > 1000) {
        this._persistedRateLimitUntil = until;
        await this.storage.setSyncState({ rateLimitedUntil: until });
      }
      this.scheduleRetry(waitMs + 250);
      return { skipped: true, rateLimited: true, retryAfterMs: waitMs };
    }

    // A persisted auth failure must be re-proven by real authed calls,
    // not cleared by a sync whose snapshot/remote/history steps all
    // throttle-skip. Force the full path while authState is set.
    const priorState = await this.storage.getSyncState();
    this._forceFullSync = options.full === true || !!(priorState && priorState.authState);
    this._forceRemoteSync = options.forceRemote === true;

    logger.log('Starting sync...');

    try {
      const result = await this.doSync();
      // Core upload failures (queued events / snapshot) fail the sync
      // honestly even though the other parts ran and may have landed:
      // route through the failure persistence below with the partial
      // result attached. Remote/history failures are recorded in
      // result.errors but do not fail a good upload.
      if (result._coreError) {
        const coreError = result._coreError;
        delete result._coreError;
        coreError._syncResult = result;
        throw coreError;
      }

      // Reset backoff on successful sync, and drop any retry queued by an
      // earlier failure — it would otherwise fire on top of the normal loop.
      this.syncBackoffMs = 1000;
      if (this.retryTimeout) {
        clearTimeout(this.retryTimeout);
        this.retryTimeout = null;
      }

      // Update last sync time; successful sync implies server is reachable
      this.lastSyncTime = new Date();
      await this.storage.setSyncState({
        lastSyncTime: this.lastSyncTime.toISOString(),
        lastSyncResult: result,
        lastServerVersion: this.lastServerVersion || 0,
        serverReachable: true,
        consecutiveServerFailures: 0,
        firstServerFailureAt: null,
        lastHeartbeatAt: this.lastSyncTime.toISOString(),
        lastServerError: null,
        authState: null,
        lastAuthFailureAt: null,
        rateLimitedUntil: 0
      });
      this._persistedRateLimitUntil = 0;
      // A successful sync is proof of life: clear any stale red badge
      // without waiting for the next heartbeat or a manual test.
      if (this.backgroundService &&
          typeof this.backgroundService.updateIconBadge === 'function') {
        void this.backgroundService.updateIconBadge();
      }
      // Secondary parts (remote pull / history cache) failed or were
      // throttled: the upload landed, but schedule one follow-up so the
      // other devices' tabs actually arrive instead of waiting for the
      // next periodic interval.
      if ((result.errors && (result.errors.remote || result.errors.history)) ||
          result.remotePullDeferred) {
        this.scheduleRetry(31000);
      }

      logger.log('Sync completed successfully:', result);
      return result;

    } catch (error) {
      logger.error('Sync failed:', error);

      // Persist the failure honestly: popup/options/badge read syncState,
      // and a failed sync that leaves serverReachable/lastServerError
      // untouched keeps showing "Connected" over a dead pairing. An HTTP
      // response proves reachability; a network/timeout failure does not.
      // Auth-coded failures set authState (re-pair banner); other
      // failures keep any existing authState until an authed success
      // clears it.
      const freshConfig = await this.storage.getConfig();
      let authState = policy.classifyAuthError
        ? policy.classifyAuthError(error, freshConfig)
        : null;
      // A failure for a token that has since been replaced (rotation or
      // re-pair landed while this sync was in flight) says nothing about
      // the current pairing: do not persist a re-pair banner for it.
      // The retry below re-proves the current token against the server.
      const staleAuthFailure = !!(authState && error && error.attemptedToken &&
        freshConfig.deviceToken && error.attemptedToken !== freshConfig.deviceToken);
      if (staleAuthFailure) {
        authState = null;
      }
      const prior = await this.storage.getSyncState();
      // Partial sync: some core parts landed before/after the failure
      // (doSync isolates events/snapshot/remote/history). An authed
      // upload landing proves the pairing, so it clears authState even
      // though another part failed.
      const partialResult = (error && error._syncResult) || null;
      const authedLanded = !!(partialResult &&
        (partialResult.snapshotSynced || partialResult.eventsSynced > 0));
      if (authedLanded) {
        authState = null;
      }
      const httpAnswered = authedLanded ||
        !!(error && (error.statusCode || error.status || authState));
      const failureState = {
        lastServerError: authState && policy.authStateMessage
          ? policy.authStateMessage(authState)
          : (error && error.message) || 'Sync failed',
        lastHeartbeatAt: new Date().toISOString(),
        authState: staleAuthFailure || authedLanded
          ? null
          : authState || (prior && prior.authState) || null
      };
      if (partialResult) {
        failureState.lastSyncResult = partialResult;
        failureState.lastServerVersion = this.lastServerVersion || 0;
        if (authedLanded) {
          this.lastSyncTime = new Date();
          failureState.lastSyncTime = this.lastSyncTime.toISOString();
        }
      }
      if (httpAnswered) {
        // The server answered: reachable, failure counter reset.
        failureState.serverReachable = true;
        failureState.consecutiveServerFailures = 0;
        failureState.firstServerFailureAt = null;
      } else if (policy.noteServerFailure) {
        // Network-level failure: damped. One transient blip (wake race,
        // DNS, abort on suspend) must not persist unreachable/red badge;
        // noteServerFailure flips the flag only after consecutive
        // failures spanning the window (manual sync: immediately).
        await policy.noteServerFailure(this.storage, failureState.lastServerError, {
          immediate: options.manual === true
        });
      } else {
        failureState.serverReachable = false;
      }
      if (authState) {
        failureState.lastAuthFailureAt = new Date().toISOString();
      }
      if (error && error.rateLimited && error.retryAfterMs) {
        failureState.rateLimitedUntil = Date.now() + error.retryAfterMs;
        this._persistedRateLimitUntil = failureState.rateLimitedUntil;
      }
      await this.storage.setSyncState(failureState);
      if (this.backgroundService &&
          typeof this.backgroundService.updateIconBadge === 'function') {
        void this.backgroundService.updateIconBadge();
      }

      // Implement exponential backoff for failed syncs
      this.syncBackoffMs = Math.min(this.syncBackoffMs * 2, this.maxBackoffMs);

      // A 429 carries the server's own Retry-After; never retry sooner.
      const serverWait = (error && error.retryAfterMs) || 0;
      this.scheduleRetry(Math.max(this.syncBackoffMs, serverWait));

      return {
        ...(partialResult || {}),
        error: failureState.lastServerError,
        code: (error && error.code) || null,
        authState: failureState.authState,
        partial: authedLanded,
        rateLimited: !!(error && error.rateLimited),
        retryAfterMs: serverWait
      };
    } finally {
      this._forceFullSync = false;
      this._forceRemoteSync = false;
    }
  }

  /**
   * Replace (never stack) the pending failure retry. The previous code called
   * setTimeout() without keeping the handle, so every failing path — the fast
   * loop, each alarm, each SSE nudge — left its own live retry chain behind.
   */
  scheduleRetry(delayMs) {
    if (this.retryTimeout) {
      clearTimeout(this.retryTimeout);
    }
    this.retryTimeout = setTimeout(() => {
      this.retryTimeout = null;
      void this.performSync().catch((e) => logger.error('sync retry:', e));
    }, Math.max(1000, delayMs));
  }

  async doSync() {
    // Each part (queued events, snapshot, remote pull, history) is
    // isolated: one part failing must not block the others. Core
    // upload failures (events/snapshot) are recorded in result.errors
    // and surfaced via _coreError so _performSync can persist an
    // honest partial failure; remote/history failures are recorded
    // only. Before this, a queued-events failure aborted the sync
    // before the snapshot step and live tabs never uploaded.
    const result = {
      snapshotSynced: false,
      snapshotCount: 0,
      eventsSynced: 0,
      remoteTabs: 0,
      quotaStatus: null,
      errors: {}
    };
    const recordError = (part, error, core) => {
      result.errors[part] = (error && error.message) || String(error);
      if (core && !result._coreError) {
        result._coreError = error instanceof Error
          ? error
          : new Error(result.errors[part]);
      }
      logger.warn(`[MySync:sync] ${part} failed:`, error);
    };

    // Cheap: the epoch rides on response headers, so this is just a comparison.
    await this.handleServerEpoch(this.apiClient.observedServerEpoch);

    const previousServerVersion = this.lastServerVersion || 0;

    // Step 1: Queued tab events *before* snapshot. If the snapshot runs first,
    // tabs_current gets a fresh server UpdatedAt; each queued create/update
    // has a client occurred_at from slightly earlier, so the server would
    // treat every event as strictly older than the row we just wrote — endless
    // "conflict" history and lost navigation (e.g. Google before Kmart).
    let queuedEvents = [];
    let nQueued = 0;
    /** When true, tab events were POSTed and ack'd this pass — skip chrome.history backfill to avoid duplicate rows. */
    let skipHistoryBackfillThisSync = false;
    try {
      queuedEvents = await this.tabManager.getQueuedEvents();
      nQueued = queuedEvents.length;
      if (nQueued > 0) {
        // Chunked upload: one poison event or an oversized batch must not
        // fail every sync before snapshot/remote/history ever run.
        // Acknowledged chunks are removed as they land; a failing chunk
        // stops the events step with earlier progress kept.
        const CHUNK = 100;
        let totalApplied = 0;
        let totalFailed = 0;
        for (let at = 0; at < queuedEvents.length; at += CHUNK) {
          const chunk = queuedEvents.slice(at, at + CHUNK);
          const eventsResponse = await this.apiClient.uploadEvents({ events: chunk });
          totalApplied += eventsResponse.appliedCount || 0;
          result.eventsSynced = totalApplied;
          this.updateServerVersion(eventsResponse.serverVersion);
          const failedEvents = eventsResponse.failedEvents || [];
          if (failedEvents.length > 0) {
            const keepIndexes = failedEvents.filter((f) => f.retryable).map((f) => f.index);
            await this.tabManager.removeUploadedEvents(chunk, keepIndexes);
            totalFailed += failedEvents.length;
            skipHistoryBackfillThisSync = true;
          } else if (eventsResponse.acknowledged) {
            await this.tabManager.removeUploadedEvents(chunk, []);
            skipHistoryBackfillThisSync = true;
          }
        }
        result.eventsSynced = totalApplied;
        if (totalFailed > 0) {
          result.eventsFailed = totalFailed;
          logger.warn('[MySync:sync] server failed some events; retryable kept in queue', {
            failed: totalFailed
          });
        }
      }

    } catch (error) {
      // Isolated: a queued-events failure (poison batch, network)
      // must not block the snapshot/remote/history steps below.
      recordError('events', error, true);
    }

    const eventsApplied = result.eventsSynced;

    // Step 2: Full tab snapshot. Uses base_version so another device's newer
    // state can reject; on 409 we pull and retry. Must run *after* events so
    // event apply order matches client navigation order.
    let snapshotDidUpload = false;
    try {
      const snapshot = await this.tabManager.captureCurrentSnapshot();
      result.snapshotCount = snapshot.length;
      // An empty snapshot is a real state (all syncable tabs closed, or only
      // incognito/restricted tabs open): upload it explicitly with
      // allow_empty so the server clears this device's live tabs instead of
      // showing stale ones forever.
      const sig = this.computeSnapshotSignature(snapshot);
      // A purge/reset deleted this device's live tabs server-side: the
      // persisted pending flag forces an upload even when the tabs look
      // unchanged and the in-memory signature survived the reset (a
      // device learning of the purge via the bookmark pull/409 path
      // only resets storage). Without it, automatic syncs skipped the
      // snapshot forever and other devices kept showing 0 tabs.
      const syncState = await this.storage.getSyncState();
      const uploadPending = !!(syncState && syncState.snapshotUploadPending);
      const skipSnapshot =
        !this._forceFullSync &&
        !uploadPending &&
        nQueued === 0 &&
        this._lastSnapshotSignature != null &&
        sig === this._lastSnapshotSignature;
      if (skipSnapshot) {
        if (typeof logger !== 'undefined' && logger.info) {
          logger.info('[MySync:sync] doSync: skip POST /tabs/snapshot (tab state unchanged since last upload)');
        }
      } else {
        const snapshotResponse = await this.uploadSnapshotWithConflictRetry(
          snapshot,
          this.lastServerVersion || 0
        );
        if (snapshotResponse) {
          snapshotDidUpload = true;
          result.snapshotSynced = true;
          result.quotaStatus = snapshotResponse.quotaStatus || snapshotResponse.quota_status || null;
          this.updateServerVersion(snapshotResponse?.server_version || snapshotResponse?.serverVersion);
          if (uploadPending) {
            await this.storage.setSyncState({ snapshotUploadPending: false });
          }
          if (typeof logger !== 'undefined' && logger.log) {
            logger.log('Snapshot uploaded:', snapshotResponse);
          }
        }
        this._lastSnapshotSignature = sig;
      }
    } catch (error) {
      // Isolated: snapshot failure (capture or upload) must not block
      // the remote pull or history steps below. The pending flag, if
      // set, stays set so the next sync retries the upload.
      recordError('snapshot', error, true);
    }

    // Step 3: Download remote tabs (incremental when we already have a cache).
    // Throttle idle syncs: other devices rarely need sub‑30s refresh.
    const needRemote =
      this._forceFullSync ||
      this._forceRemoteSync ||
      nQueued > 0 ||
      eventsApplied > 0 ||
      snapshotDidUpload ||
      !this._lastRemoteTabsAt ||
      Date.now() - this._lastRemoteTabsAt > 30000;
    if (needRemote) {
      try {
        const sincePull = await this.getSinceVersionForRemoteTabPull(
          this.lastServerVersion || previousServerVersion
        );
        const remoteTabsResponse = await this.apiClient.getCurrentTabs(sincePull);
        this._lastRemoteTabsAt = Date.now();
        if (remoteTabsResponse && remoteTabsResponse.devices) {
          const incoming = remoteTabsResponse.devices;
          // An empty incremental pull used to be treated as a server reset and
          // reset lastServerVersion to 0. It is indistinguishable from "nothing
          // changed", which is the common case. Real resets are now detected
          // from the server epoch in handleServerEpoch().
          const mergedDevices = await this.mergeRemoteTabs(incoming, sincePull);
          result.remoteTabs = mergedDevices.reduce(
            (total, device) => total + device.tabs.length,
            0
          );

          this.updateServerVersion(
            this.getMaxVersion(incoming, previousServerVersion)
          );

          if (typeof logger !== 'undefined' && logger.log) {
            logger.log('Remote tabs downloaded:', result.remoteTabs);
          }
        }
      } catch (error) {
        // Don't fail entire sync if remote tabs fetch fails, but record
        // it: a silently stale device list is how "mobile tabs never
        // arrive" hides.
        recordError('remote', error, false);
      }
    } else {
      // Throttled pull: _performSync schedules a follow-up so a
      // realtime-triggered sync inside the throttle window does not
      // leave the device list stale until the next periodic interval.
      result.remotePullDeferred = true;
      if (typeof logger !== 'undefined' && logger.info) {
        logger.info('[MySync:sync] doSync: skip GET /tabs/current (throttled, nothing new to pull)');
      }
    }

    // Step 4: Cache recent /history for the options page. Throttle: opening one
    // page should not N× GET /history; refresh when events land or every 2 min.
    // Skip entirely when history sync is disabled.
    const histConfig = await this.storage.getConfig();
    const historySyncEnabled = histConfig.historySyncEnabled !== false;
    if (historySyncEnabled) {
      const needHistory =
        this._forceFullSync ||
        eventsApplied > 0 ||
        !this._lastHistoryCacheAt ||
        Date.now() - this._lastHistoryCacheAt > 120000;
      if (needHistory) {
        try {
          const hist = await this.apiClient.getHistory({ limit: 1000 });
          const n = Array.isArray(hist?.items) ? hist.items.length : 0;
          this._lastHistoryCacheAt = Date.now();
          // Always replace the cache, including with empty: keeping the old
          // cache when the server returns nothing would resurrect history
          // that was cleared/purged on another device.
          await this.storage.setHistoryEventsCache(hist.items || []);
          logger.info('[MySync:history] doSync:cache updated', n, 'row(s) from GET /history');
        } catch (e) {
          recordError('history', e, false);
        }
      } else if (typeof logger !== 'undefined' && logger.info) {
        logger.info('[MySync:sync] doSync: skip GET /history (throttled, no new events this sync)');
      }

      try {
        await this.maybeBackfillBrowserHistory({
          skipBecauseTabQueueFlushed: skipHistoryBackfillThisSync
        });
      } catch (e) {
        recordError('history', e, false);
      }
    } else if (typeof logger !== 'undefined' && logger.info) {
      logger.info('[MySync:sync] doSync: skip history (historySyncEnabled=false)');
    }

    return result;
  }

  async getSyncStatus() {
    const config = await this.storage.getConfig();
    const syncState = await this.storage.getSyncState();
    const queuedEvents = await this.tabManager.getQueuedEvents();
    const tabStats = await this.tabManager.getTabStats();

    return {
      configured: !!(config.serverUrl && config.deviceToken),
      lastSyncTime: this.lastSyncTime?.toISOString() || syncState?.lastSyncTime || null,
      isSyncing: this.isSyncing,
      queuedEvents: queuedEvents.length,
      backoffMs: this.syncBackoffMs,
      tabStats,
      lastSyncResult: syncState?.lastSyncResult || null,
      lastServerVersion: this.lastServerVersion || 0,
      serverUrl: config.serverUrl || null,
      online: typeof navigator !== 'undefined' ? navigator.onLine : true,
      serverReachable: syncState?.serverReachable,
      lastHeartbeatAt: syncState?.lastHeartbeatAt || null,
      lastServerError: syncState?.lastServerError || null,
      authState: syncState?.authState || null,
      lastAuthFailureAt: syncState?.lastAuthFailureAt || null,
      rateLimitedForMs: this.apiClient.rateLimitRemainingMs(),
      serverEpochSupported: syncState?.serverEpochSupported !== false
    };
  }

  /**
   * Server + auth verification. /healthz alone masks a dead token (the
   * server is up, the pairing is not), so when paired this also proves
   * an authed call, healing an expired token once. Persists honest
   * syncState via MySyncPolicy.verifyServerAndAuth.
   */
  async runHeartbeat(options = {}) {
    const config = await this.storage.getConfig();
    if (!config.serverUrl) {
      return { ok: false, skipped: true };
    }
    if (!policy.verifyServerAndAuth) {
      return { ok: false, skipped: true };
    }
    const result = await policy.verifyServerAndAuth(this.storage, this.apiClient, options);
    if (result.health) {
      await this.handleServerEpoch(result.health.server_epoch);
    }
    if (result.healed && result.healedConfig && this.backgroundService &&
        typeof this.backgroundService.onTokenRefreshed === 'function') {
      this.backgroundService.onTokenRefreshed(result.healedConfig);
    }
    if (this.backgroundService &&
        typeof this.backgroundService.updateIconBadge === 'function') {
      void this.backgroundService.updateIconBadge();
    }
    return result;
  }

  /**
   * The server reports a per-database epoch on /healthz. A change means the
   * database was recreated, so our version cursor no longer means anything and
   * must restart at 0. Previously this was *inferred* from an incremental pull
   * returning no devices — which is also exactly what "nothing changed" looks
   * like, so a normal quiet period could be misread as a wipe.
   */
  async handleServerEpoch(epoch) {
    if (!epoch || typeof epoch !== 'string') {
      // A server too old to report an epoch cannot tell us it was reset, and
      // the guesswork that used to stand in for this has been removed. Record
      // it so the UI can ask the user to update the server.
      await this._setEpochSupported(false);
      return false;
    }
    await this._setEpochSupported(true);
    const known = await this.storage.get('serverEpoch', null);
    if (known === epoch) {
      return false;
    }
    await this.storage.set('serverEpoch', epoch);
    if (!known) {
      return false; // First time we've seen any epoch — nothing to reset.
    }
    logger.warn('Server epoch changed; server database was reset. Restarting version cursor.');
    this.lastServerVersion = 0;
    this._lastSnapshotSignature = null;
    await this.storage.setSyncState({ lastServerVersion: 0 });
    return true;
  }

  /** Write only on change: the heartbeat calls this every minute. */
  async _setEpochSupported(supported) {
    const st = await this.storage.getSyncState();
    if (st && st.serverEpochSupported === supported) {
      return;
    }
    await this.storage.setSyncState({ serverEpochSupported: supported });
  }

  // Manual sync triggered by user
  async forceSync() {
    logger.log('Manual sync requested');
    
    // Clear any pending debounced sync
    if (this.syncTimeout) {
      clearTimeout(this.syncTimeout);
      this.syncTimeout = null;
    }

    // Reset backoff for manual sync
    const originalBackoff = this.syncBackoffMs;
    this.syncBackoffMs = 1000;

    try {
      return await this.performSync({ full: true, manual: true });
    } finally {
      // Restore backoff if sync failed
      if (this.syncBackoffMs > 1000) {
        this.syncBackoffMs = originalBackoff;
      }
    }
  }

  // Check if we should perform a full resync
  async shouldResync() {
    const config = await this.storage.getConfig();
    if (!config.serverUrl || !config.deviceToken) {
      return false;
    }

    // Resync if we haven't synced in over an hour
    if (!this.lastSyncTime) {
      return true;
    }

    const hoursSinceSync = (Date.now() - this.lastSyncTime.getTime()) / (1000 * 60 * 60);
    return hoursSinceSync > 1;
  }

  // Get network status info
  getNetworkInfo() {
    return {
      online: navigator.onLine,
      connection: navigator.connection ? {
        effectiveType: navigator.connection.effectiveType,
        rtt: navigator.connection.rtt,
        downlink: navigator.connection.downlink
      } : null
    };
  }

  updateServerVersion(version) {
    if (typeof version !== 'number' || !Number.isFinite(version)) {
      return;
    }
    if (version > this.lastServerVersion) {
      this.lastServerVersion = version;
    }
  }

  /**
   * Cheap fingerprint of open tabs to skip redundant snapshot uploads when
   * the fast sync loop runs while the user is idle.
   */
  computeSnapshotSignature(tabs) {
    if (!tabs || !tabs.length) {
      return '';
    }
    const parts = tabs
      .map((t) => {
        const id = t.tabId != null ? t.tabId : t.tab_id;
        return `${id != null ? id : 0}\t${String(t.url || '').trim()}\t${String(t.title || '').trim()}`;
      })
      .sort();
    return parts.join('\n');
  }

  // uploadSnapshotWithConflictRetry tries a snapshot upload with the
  // supplied base_version; on 409 it refreshes from /tabs/current and
  // retries once with the latest server version. We cap at a single retry
  // to avoid pathological loops when the server is moving faster than we
  // can upload.
  async uploadSnapshotWithConflictRetry(tabs, previousServerVersion) {
    const tryUpload = async (baseVersion) => {
      const payload = {
        version: Date.now(),
        tabs,
        // Intentional empty upload only: the captured snapshot really is empty.
        allowEmpty: tabs.length === 0
      };
      if (baseVersion > 0) {
        payload.baseVersion = baseVersion;
      }
      return await this.apiClient.uploadSnapshot(payload);
    };

    try {
      return await tryUpload(previousServerVersion);
    } catch (error) {
      const is409 = error && (error.statusCode === 409 || error.status === 409);
      if (!is409) {
        throw error;
      }

      logger.warn('Snapshot rejected (version conflict); pulling latest and retrying');
      // The conflict body carries the exact current server version.
      // Guessing it from device versions in an incremental pull fails
      // when the pull returns no devices (stale cursor at/past every
      // device version, e.g. after a purge reset the stored cursor
      // while this in-memory one stayed high): the retry then repeats
      // the same wrong base and 409s forever, so tabs never upload.
      const conflictVersion = Number(
        error.body && (error.body.server_version ?? error.body.serverVersion)
      );
      let retryBase = Number.isFinite(conflictVersion) && conflictVersion > 0
        ? conflictVersion
        : 0;
      try {
        const sincePull = await this.getSinceVersionForRemoteTabPull(previousServerVersion);
        const remote = await this.apiClient.getCurrentTabs(sincePull);
        if (remote?.devices) {
          await this.mergeRemoteTabs(remote.devices, sincePull);
          this.updateServerVersion(this.getMaxVersion(remote.devices, previousServerVersion));
        }
        const pullVersion = Number(remote && (remote.server_version ?? remote.serverVersion));
        if (Number.isFinite(pullVersion) && pullVersion > retryBase) {
          retryBase = pullVersion;
        }
      } catch (pullError) {
        logger.warn('Failed to pull latest after 409:', pullError);
      }
      if (retryBase > 0) {
        // The server version is authoritative even when it is behind
        // our stale cursor; updateServerVersion only moves forward.
        this.lastServerVersion = retryBase;
      }

      return await tryUpload(retryBase || this.lastServerVersion || 0);
    }
  }

  getMaxVersion(devices, fallback) {
    const max = (devices || []).reduce((current, device) => {
      const deviceVersion = typeof device.version === 'number' ? device.version : 0;
      return Math.max(current, deviceVersion);
    }, fallback || 0);
    return max;
  }

  /**
   * Use `since=0` (full) when we have no remote tab snapshot in storage. The
   * server only returns devices with device version **greater** than `since`, so
   * `since=lastVersion` while caught up returns **no devices** — which is
   * correct for incremental updates but wrong for an empty local cache.
   */
  async getSinceVersionForRemoteTabPull(lastVersion) {
    if (this._forceFullSync) {
      return 0;
    }
    const existing = (await this.storage.getRemoteTabs()) || [];
    // A cache of zero-tab devices is still a cache: incremental pull is
    // correct, and forcing full pulls forever would waste quota.
    const hasCached = existing.length > 0;
    if (!hasCached) {
      return 0;
    }
    return typeof lastVersion === 'number' && lastVersion > 0 ? lastVersion : 0;
  }

  async mergeRemoteTabs(incomingDevices, sinceVersion) {
    // Shared merge (MySyncPolicy.mergeRemoteDevices): full pull replaces,
    // incremental pull unions by device id and drops gone/empty devices.
    const existing = await this.storage.getRemoteTabs();
    const merged = policy.mergeRemoteDevices
      ? policy.mergeRemoteDevices(existing, incomingDevices, sinceVersion)
      : incomingDevices;
    await this.storage.setRemoteTabs(merged);
    return merged;
  }

  isRestrictedHistoryUrl(url) {
    // Same allowlist as tabs: only http/https history ever syncs. (The
    // browser history API itself never returns incognito visits.)
    return policy.isRestrictedUrl ? policy.isRestrictedUrl(url) : true;
  }

  async historySearchRange(startMs, endMs) {
    const api = ext.history;
    if (!api || typeof api.search !== 'function') {
      return [];
    }
    const query = { text: '', startTime: startMs, endTime: endMs, maxResults: 400 };
    try {
      const maybe = api.search(query);
      if (maybe && typeof maybe.then === 'function') {
        return (await maybe) || [];
      }
    } catch (e) {
      logger.warn('[MySync:history] history.search (promise) failed:', e);
    }
    return await new Promise((resolve) => {
      try {
        api.search(query, (items) => resolve(items || []));
      } catch (e2) {
        resolve([]);
      }
    });
  }

  /**
   * After an offline/crash gap, upload deduped rows from the browser history API
   * (event_type history on the server). Skips when extension stayed alive recently.
   * @param {object} [opts]
   * @param {boolean} [opts.skipBecauseTabQueueFlushed] When true, tab events were
   * just uploaded in this doSync — avoid mixing chrome.history rows in the same pass
   * (they read as "history" in the UI instead of create/update/focus pipeline).
   */
  async maybeBackfillBrowserHistory(opts = {}) {
    if (opts.skipBecauseTabQueueFlushed === true) {
      if (typeof logger !== 'undefined' && logger.info) {
        logger.info(
          '[MySync:history] skip browser backfill (tab event queue was flushed this sync)'
        );
      }
      return;
    }
    const config = await this.storage.getConfig();
    if (!config.serverUrl || !config.deviceToken || config.historyBackfillEnabled === false) {
      return;
    }
    const dev = await this.storage.getDeviceInfo();
    if (!dev || !dev.id) {
      return;
    }

    const now = Date.now();
    let lastAct = await this.storage.get('lastExtensionActivityAt', 0);
    if (!lastAct) {
      await this.storage.set('lastExtensionActivityAt', now);
      return;
    }
    if (now - lastAct < 90000) {
      return;
    }

    const overlap = 120000;
    const startMs = Math.max(0, lastAct - overlap);
    const rawItems = await this.historySearchRange(startMs, now);
    const items = (rawItems || []).filter(
      (h) => h && h.url && !this.isRestrictedHistoryUrl(String(h.url))
    );
    if (!items.length) {
      await this.storage.set('lastExtensionActivityAt', now);
      return;
    }

    const events = [];
    for (const h of items) {
      const t = h.lastVisitTime;
      const ts = typeof t === 'number' ? t : now;
      const occurred = new Date(ts);
      const visitKey =
        h.id != null && String(h.id) !== ''
          ? String(h.id)
          : `u:${String(h.url).slice(0, 200)}\t${ts}`;
      events.push({
        eventType: 'history',
        url: h.url,
        title: h.title || '',
        windowId: 0,
        tabCorrelationId: `hist:${visitKey}`.slice(0, 200),
        occurredAt: occurred.toISOString(),
        updateTriggers: 'source:browser_history'
      });
    }

    const chunkSize = 80;
    try {
      for (let i = 0; i < events.length; i += chunkSize) {
        const chunk = events.slice(i, i + chunkSize);
        const resp = await this.apiClient.uploadEvents({ events: chunk });
        if (resp && resp.failedCount > 0 && (resp.failedEvents || []).some((f) => f.retryable)) {
          // Leave the watermark where it is so the window is retried.
          throw new Error(`backfill chunk partially failed (${resp.failedCount})`);
        }
        if (typeof logger !== 'undefined' && logger.info) {
          logger.info('[MySync:history] backfill chunk', {
            gapMs: now - lastAct,
            sent: chunk.length,
            applied: resp && resp.appliedCount
          });
        }
      }
      await this.storage.set('lastExtensionActivityAt', now);
    } catch (e) {
      logger.warn('[MySync:history] backfill upload failed:', e);
    }
  }

  /**
   * One-time bulk import of existing browser history into the server.
   * Uses chrome.history.search to pull all history items the browser has,
   * then uploads them in chunks. Guarded by a storage flag so it only
   * runs once per device pairing.
   *
   * @param {object} [opts]
   * @param {boolean} [opts.force] Re-import even if already done.
   * @returns {{ imported: number, skipped: boolean }}
   */
  async importBrowserHistory(opts = {}) {
    const config = await this.storage.getConfig();
    if (!config.serverUrl || !config.deviceToken) {
      return { imported: 0, skipped: true };
    }
    this.apiClient.configure(config.serverUrl, config.deviceToken);
    if (config.historySyncEnabled === false || config.historyBackfillEnabled === false) {
      return { imported: 0, skipped: true };
    }

    // Check if already imported (unless forced)
    if (!opts.force) {
      const alreadyDone = await this.storage.isBrowserHistoryImported(config);
      if (alreadyDone) {
        if (typeof logger !== 'undefined' && logger.info) {
          logger.info('[MySync:history] importBrowserHistory: already imported, skipping');
        }
        return { imported: 0, skipped: true };
      }
    }

    const api = ext.history;
    if (!api || typeof api.search !== 'function') {
      return { imported: 0, skipped: true };
    }

    if (typeof logger !== 'undefined' && logger.info) {
      logger.info('[MySync:history] importBrowserHistory: starting full browser history import');
    }

    // Go back ~10 years to capture as much history as Chrome stores
    const TEN_YEARS_MS = 10 * 365.25 * 24 * 60 * 60 * 1000;
    const now = Date.now();
    const startMs = Math.max(0, now - TEN_YEARS_MS);

    let rawItems = [];
    try {
      const query = { text: '', startTime: startMs, endTime: now, maxResults: 100000 };
      const maybe = api.search(query);
      if (maybe && typeof maybe.then === 'function') {
        rawItems = (await maybe) || [];
      } else {
        rawItems = await new Promise((resolve) => {
          try {
            api.search(query, (items) => resolve(items || []));
          } catch (e2) {
            resolve([]);
          }
        });
      }
    } catch (e) {
      logger.warn('[MySync:history] importBrowserHistory: history.search failed:', e);
      return { imported: 0, skipped: false };
    }

    const items = (rawItems || []).filter(
      (h) => h && h.url && !this.isRestrictedHistoryUrl(String(h.url))
    );

    if (!items.length) {
      await this.storage.markBrowserHistoryImported(config);
      if (typeof logger !== 'undefined' && logger.info) {
        logger.info('[MySync:history] importBrowserHistory: no history items found');
      }
      return { imported: 0, skipped: false };
    }

    if (typeof logger !== 'undefined' && logger.info) {
      logger.info('[MySync:history] importBrowserHistory: found', items.length, 'items to import');
    }

    const events = [];
    for (const h of items) {
      const t = h.lastVisitTime;
      const ts = typeof t === 'number' ? t : now;
      const occurred = new Date(ts);
      const visitKey =
        h.id != null && String(h.id) !== ''
          ? String(h.id)
          : `u:${String(h.url).slice(0, 200)}\t${ts}`;
      events.push({
        eventType: 'history',
        url: h.url,
        title: h.title || '',
        windowId: 0,
        tabCorrelationId: `hist:${visitKey}`.slice(0, 200),
        occurredAt: occurred.toISOString(),
        updateTriggers: 'source:browser_history_import'
      });
    }

    let totalApplied = 0;
    const chunkSize = 80;
    try {
      for (let i = 0; i < events.length; i += chunkSize) {
        const chunk = events.slice(i, i + chunkSize);
        const resp = await this.apiClient.uploadEvents({ events: chunk });
        if (resp && resp.failedCount > 0 && (resp.failedEvents || []).some((f) => f.retryable)) {
          throw new Error(`history import chunk partially failed (${resp.failedCount})`);
        }
        totalApplied += (resp && resp.appliedCount) || 0;
        if (typeof logger !== 'undefined' && logger.info) {
          logger.info('[MySync:history] importBrowserHistory: chunk', {
            offset: i,
            sent: chunk.length,
            applied: resp && resp.appliedCount,
            totalSoFar: totalApplied
          });
        }
      }
      await this.storage.markBrowserHistoryImported(config);
      if (typeof logger !== 'undefined' && logger.info) {
        logger.info('[MySync:history] importBrowserHistory: complete', {
          totalItems: items.length,
          totalApplied
        });
      }
    } catch (e) {
      logger.warn('[MySync:history] importBrowserHistory: upload failed:', e);
      // Don't set the flag — allow retry next time
    }

    // Refresh the history cache so the options page shows the new items
    try {
      const hist = await this.apiClient.getHistory({ limit: 200 });
      if (Array.isArray(hist?.items)) {
        await this.storage.setHistoryEventsCache(hist.items);
      }
    } catch (e) {
      // non-fatal
    }

    return { imported: totalApplied, skipped: false };
  }
  }

  // Kept as an alias: the method shipped misspelled and may be referenced by
  // callers outside this bundle.
  SyncManager.prototype.forcSync = SyncManager.prototype.forceSync;

  globalScope.SyncManager = SyncManager;
})(typeof self !== 'undefined' ? self : window);
