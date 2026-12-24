// Tab Manager - Handles tab events and state management
/* global MySyncPolicy */
(function (globalScope) {
  const ext = typeof browser !== 'undefined' ? browser : chrome;
  const policy = globalScope.MySyncPolicy || {};
  const isRestrictedUrl = policy.isRestrictedUrl || (() => true);
  const sanitizeFaviconUrl = policy.sanitizeFaviconUrl || (() => '');

  class TabManager {
  constructor(backgroundService) {
    this.backgroundService = backgroundService;
    this.storage = backgroundService.storage;
    this.apiClient = backgroundService.apiClient;
    this.eventQueue = [];
    this.isProcessing = false;
    this.tabCache = new Map();
    this.tabCacheSaveTimeout = null;
    /**
     * Promise-chain mutex serializing every queued-events mutation.
     * storeTabEvent/removeUploadedEvents/clearEventQueue each do a
     * read-modify-write of the same storage key; without serialization a
     * tab event landing during an upload's removal pass could be lost, or
     * an uploaded event could reappear.
     */
    this._queueChain = Promise.resolve();
  }

  _withQueueLock(fn) {
    const run = () => fn();
    const result = this._queueChain.then(run, run);
    this._queueChain = result.then(
      () => {},
      () => {}
    );
    return result;
  }

  /** Drop all in-memory derived state (purge/revoke/disconnect reset). */
  resetInMemory() {
    this.eventQueue = [];
    this.tabCache.clear();
    if (this.tabCacheSaveTimeout) {
      clearTimeout(this.tabCacheSaveTimeout);
      this.tabCacheSaveTimeout = null;
    }
  }

  async initialize() {
    logger.log('Initializing tab manager...');
    
    // Load existing tab state from storage
    await this.loadTabState();
    await this.loadTabCache();

    // Initial snapshot only when paired: an unpaired/disconnected browser
    // must not accumulate tab state that a later pairing would inherit.
    const config = await this.storage.getConfig();
    if (config.serverUrl && config.deviceToken) {
      try {
        await this.captureCurrentSnapshot();
      } catch (e) {
        logger.warn('Initial snapshot capture failed:', e);
      }
    }
  }

  buildUpdateTriggers(changeInfo) {
    if (!changeInfo || typeof changeInfo !== 'object') {
      return '';
    }
    return Object.keys(changeInfo)
      .filter((k) => changeInfo[k] != null && changeInfo[k] !== undefined)
      .map((k) => {
        if (k === 'status' && typeof changeInfo[k] === 'string') {
          return `status:${changeInfo[k]}`;
        }
        return k;
      })
      .join(',');
  }

  async handleTabEvent(eventType, tab, changeInfo) {
    // Incognito tabs never sync, in any form.
    if (tab && tab.incognito) {
      return;
    }
    if (eventType === 'removed') {
      await this.handleTabRemoved(tab);
      return;
    }
    if (isRestrictedUrl(tab && tab.url)) {
      return;
    }

    this.updateTabCache(tab);
    const correlationId = await this.generateCorrelationId(tab);
    const updateTriggers =
      eventType === 'updated' ? this.buildUpdateTriggers(changeInfo) : '';
    const tabIdNum = tab && tab.id != null && Number(tab.id) > 0 ? Number(tab.id) : 0;
    const tabEvent = {
      eventType: this.mapEventType(eventType),
      url: tab.url,
      title: tab.title || '',
      faviconUrl: sanitizeFaviconUrl(tab.favIconUrl || ''),
      windowId: tab.windowId,
      tabCorrelationId: correlationId,
      clientTabId: tabIdNum,
      updateTriggers,
      occurredAt: new Date().toISOString()
    };

    // Store locally for offline support
    await this.storeTabEvent(tabEvent);
    
    logger.log('Tab event queued:', tabEvent);
  }

  async handleTabActivated(tab) {
    if (!tab || tab.incognito || isRestrictedUrl(tab.url)) {
      return;
    }
    this.updateTabCache(tab);
    const correlationId = await this.generateCorrelationId(tab);
    // Focus-only: updates tabs_current / last_active_at on the server without a tab_history row.
    const tabIdNum = tab && tab.id != null && Number(tab.id) > 0 ? Number(tab.id) : 0;
    const tabEvent = {
      eventType: 'focus',
      url: tab.url,
      title: tab.title || '',
      faviconUrl: sanitizeFaviconUrl(tab.favIconUrl || ''),
      windowId: tab.windowId,
      tabCorrelationId: correlationId,
      clientTabId: tabIdNum,
      occurredAt: new Date().toISOString()
    };

    await this.storeTabEvent(tabEvent);
  }

  async handleTabRemoved(tabInfo) {
    const tabId = tabInfo?.id;
    const cached = tabId ? this.tabCache.get(tabId) : null;
    // Incognito tabs are never cached, so a removal with no cache entry (or
    // a restricted URL) produces no event.
    if (!cached || !cached.url || cached.incognito || isRestrictedUrl(cached.url)) {
      return;
    }

    const correlationId = await this.generateCorrelationId({ id: tabId, ...cached });
    const tabIdNum = tabId != null && Number(tabId) > 0 ? Number(tabId) : 0;
    const tabEvent = {
      eventType: 'close',
      url: cached.url,
      title: cached.title || '',
      faviconUrl: cached.faviconUrl || '',
      windowId: cached.windowId,
      tabCorrelationId: correlationId,
      clientTabId: tabIdNum,
      occurredAt: new Date().toISOString()
    };

    await this.storeTabEvent(tabEvent);
    this.tabCache.delete(tabId);
    this.queueTabCacheSave();
  }

  async captureCurrentSnapshot() {
    try {
      const windows = await ext.windows.getAll({ populate: true });
      const tabs = [];

      for (const window of windows) {
        if (window.incognito) {
          continue;
        }
        for (const tab of window.tabs) {
          if (!tab.incognito && !isRestrictedUrl(tab.url)) {
            this.updateTabCache(tab);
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
        }
      }

      // Store snapshot locally
      await this.storage.setTabSnapshot(tabs);
      
      logger.log(`Captured snapshot of ${tabs.length} tabs`);
      return tabs;
    } catch (error) {
      // Failure is NOT an empty snapshot: returning [] made sync upload
      // allow_empty and clear this device's live tabs on the server.
      logger.error('Failed to capture tab snapshot:', error);
      throw error;
    }
  }

  async getQueuedEvents() {
    // Serialized with mutations so a reader never observes a half-applied
    // read-modify-write from a concurrent store/remove.
    return this._withQueueLock(async () => {
      return (await this.storage.getQueuedEvents()) || [];
    });
  }

  async clearEventQueue() {
    return this._withQueueLock(async () => {
      this.eventQueue = [];
      await this.storage.clearQueuedEvents();
    });
  }

  /**
   * Remove the uploaded events the server acknowledged, keeping the ones
   * it reported as retryable failures (by index into `uploaded`) plus
   * anything queued or coalesced while the upload was in flight. Matching
   * is by exact JSON so a coalesced replacement (same tab, newer title)
   * is not mistaken for the uploaded copy and dropped.
   */
  async removeUploadedEvents(uploaded, keepIndexes) {
    return this._withQueueLock(() => this._removeUploadedEventsLocked(uploaded, keepIndexes));
  }

  async _removeUploadedEventsLocked(uploaded, keepIndexes) {
    const keep = new Set(keepIndexes || []);
    const remaining = [...(await this.storage.getQueuedEvents() || [])];
    (uploaded || []).forEach((event, index) => {
      if (keep.has(index)) {
        return;
      }
      const fingerprint = JSON.stringify(event);
      const at = remaining.findIndex((e) => JSON.stringify(e) === fingerprint);
      if (at >= 0) {
        remaining.splice(at, 1);
      }
    });
    this.eventQueue = remaining;
    await this.storage.setQueuedEvents(remaining);
    return remaining.length;
  }

  async storeTabEvent(event) {
    return this._withQueueLock(() => this._storeTabEventLocked(event));
  }

  async _storeTabEventLocked(event) {
    try {
      const storedEvents = await this.storage.getQueuedEvents() || [];
      const cid = event.tabCorrelationId || '';
      const url = event.url || '';
      const title = event.title || '';
      const et = event.eventType || '';

      // Coalesce same-tab, same-URL updates into one (latest title, occurredAt):
      // navigation changes URL; title-only follow-ups from onUpdated should not
      // multiply rows or create stale/conflict pairs with the server.
      const urlTrim = (s) => (typeof s === 'string' ? s.trim() : '');
      const nUrl = urlTrim(url);
      let lastForTab = -1;
      for (let i = storedEvents.length - 1; i >= 0; i--) {
        if ((storedEvents[i].tabCorrelationId || '') === cid) {
          lastForTab = i;
          break;
        }
      }
      if (lastForTab >= 0) {
        const p = storedEvents[lastForTab];
        if ((p.eventType || '') === et && nUrl !== '' && urlTrim(p.url) === nUrl) {
          storedEvents[lastForTab] = { ...event, occurredAt: event.occurredAt };
          await this.storage.setQueuedEvents(storedEvents);
          if (typeof logger !== 'undefined' && logger.info) {
            logger.info(
              '[MySync:history] coalesced same-URL update (latest title); queue size',
              storedEvents.length
            );
          }
          await this.storage.set('lastExtensionActivityAt', Date.now());
          return;
        }
      }

      storedEvents.push(event);
      if (typeof logger !== 'undefined' && logger.info) {
        logger.info('[MySync:history] queued tab event; queue size', storedEvents.length, {
          type: et,
          url: (url || '').slice(0, 80)
        });
      }

      // Cap field sizes so one poison event cannot make every upload
      // fail server validation and wedge the whole queue.
      const last = storedEvents[storedEvents.length - 1];
      if (last) {
        if (typeof last.title === 'string') last.title = last.title.slice(0, 512);
        if (typeof last.url === 'string') last.url = last.url.slice(0, 8192);
        if (typeof last.faviconUrl === 'string') last.faviconUrl = last.faviconUrl.slice(0, 2048);
      }
      // Limit queue size to prevent unbounded growth
      if (storedEvents.length > 1000) {
        const dropped = storedEvents.length - 1000;
        storedEvents.splice(0, dropped);
        logger.warn('[MySync:sync] tab-event queue full; dropped oldest', dropped, 'events');
      }

      await this.storage.setQueuedEvents(storedEvents);
      await this.storage.set('lastExtensionActivityAt', Date.now());
    } catch (error) {
      logger.error('Failed to store tab event:', error);
    }
  }

  async loadTabState() {
    try {
      const snapshot = await this.storage.getTabSnapshot();
      if (snapshot) {
        logger.log(`Loaded tab state: ${snapshot.length} tabs`);
      }
    } catch (error) {
      logger.error('Failed to load tab state:', error);
    }
  }

  updateTabCache(tab) {
    if (!tab || tab.id == null || !tab.url || tab.incognito || isRestrictedUrl(tab.url)) {
      return;
    }
    this.tabCache.set(tab.id, {
      url: tab.url,
      title: tab.title || '',
      faviconUrl: sanitizeFaviconUrl(tab.favIconUrl || ''),
      windowId: tab.windowId
    });
    this.queueTabCacheSave();
  }

  async loadTabCache() {
    try {
      const cached = await this.storage.getTabCache();
      if (cached && typeof cached === 'object') {
        Object.entries(cached).forEach(([id, value]) => {
          if (value && value.url && !value.incognito && !isRestrictedUrl(value.url)) {
            this.tabCache.set(Number(id), {
              ...value,
              faviconUrl: sanitizeFaviconUrl(value.faviconUrl || '')
            });
          }
        });
      }
    } catch (error) {
      logger.warn('Failed to load tab cache:', error);
    }
  }

  queueTabCacheSave() {
    if (this.tabCacheSaveTimeout) {
      clearTimeout(this.tabCacheSaveTimeout);
    }
    this.tabCacheSaveTimeout = setTimeout(() => {
      this.persistTabCache().catch((error) => {
        logger.warn('Failed to persist tab cache:', error);
      });
    }, 500);
  }

  async persistTabCache() {
    const cacheObj = {};
    let count = 0;
    for (const [id, value] of this.tabCache.entries()) {
      if (count >= 3000) break;
      cacheObj[id] = value;
      count++;
    }
    await this.storage.setTabCache(cacheObj);
  }

  async generateCorrelationId(tab) {
    // Match server tabIDHashForSnapshot: stable for the life of a browser tab (navigations
    // keep the same id). URL is *not* part of the id — that way history can group
    // Google → Speedtest in the same "tab" and the current-tabs row updates in place.
    const data =
      tab && tab.id != null && Number(tab.id) !== 0
        ? `id:${Number(tab.id)}`
        : `${tab?.url || ''}:${tab?.windowId ?? 0}`;
    if (crypto?.subtle && typeof TextEncoder !== 'undefined') {
      const bytes = new TextEncoder().encode(data);
      const hashBuffer = await crypto.subtle.digest('SHA-256', bytes);
      const hashBytes = Array.from(new Uint8Array(hashBuffer)).slice(0, 8);
      return hashBytes.map((b) => b.toString(16).padStart(2, '0')).join('');
    }

    // Fallback to simple hash if SubtleCrypto is unavailable
    return this.simpleHash(data);
  }

  simpleHash(str) {
    let hash = 0;
    if (str.length === 0) return hash.toString();
    
    for (let i = 0; i < str.length; i++) {
      const char = str.charCodeAt(i);
      hash = ((hash << 5) - hash) + char;
      hash = hash & hash; // Convert to 32bit integer
    }
    
    return Math.abs(hash).toString(16);
  }

  mapEventType(eventType) {
    switch (eventType) {
      case 'created':
        return 'create';
      case 'updated':
        return 'update';
      case 'removed':
        return 'close';
      default:
        return eventType;
    }
  }

  // Get current tab statistics
  async getTabStats() {
    try {
      const windows = await ext.windows.getAll({ populate: true });
      let totalTabs = 0;
      let restrictedTabs = 0;

      for (const window of windows) {
        totalTabs += window.tabs.length;
        restrictedTabs += window.tabs.filter(tab =>
          window.incognito || tab.incognito || isRestrictedUrl(tab.url)
        ).length;
      }

      const queuedEvents = await this.getQueuedEvents();

      return {
        totalTabs,
        syncableTabs: totalTabs - restrictedTabs,
        restrictedTabs,
        queuedEvents: queuedEvents.length,
        windows: windows.length
      };
    } catch (error) {
      logger.error('Failed to get tab stats:', error);
      return {
        totalTabs: 0,
        syncableTabs: 0,
        restrictedTabs: 0,
        queuedEvents: 0,
        windows: 0
      };
    }
  }
  }

  globalScope.TabManager = TabManager;
})(typeof self !== 'undefined' ? self : window);
