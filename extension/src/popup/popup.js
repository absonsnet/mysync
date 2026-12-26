// Popup JavaScript - Main UI controller
/* global APIClient, StorageManager, formatQuotaSizeLabel, quotaBarPercent, bindTabFaviconImg, MySyncPolicy, MySyncTabSearch */

const ext = typeof browser !== 'undefined' ? browser : chrome;

function isBackgroundUnavailableError(err) {
  const m = (err && err.message) || String(err);
  return /Receiving end does not exist|Could not establish connection|the message port closed before a response|no tab with id|Extension context invalidated/i.test(
    m
  );
}

// Firefox (especially Android) suspends the background event page, so the
// first sendMessage after the popup opens can fail with "Receiving end
// does not exist" even though the server is perfectly reachable. That is
// a local wake-up race, never evidence about the server: retry a few
// times with short backoff (each attempt also nudges the event page
// awake) and only then fall back to a direct server check.
const BACKGROUND_RETRY_DELAYS_MS = [150, 400];

function backgroundRetrySleep(ms) {
  return new Promise((resolve) => setTimeout(resolve, ms));
}

async function sendMessageToBackground(message, { send, delays, sleep } = {}) {
  const sendFn = send || ((msg) => ext.runtime.sendMessage(msg));
  const waits = delays || BACKGROUND_RETRY_DELAYS_MS;
  const sleepFn = sleep || backgroundRetrySleep;
  let lastError = null;
  for (let attempt = 0; attempt <= waits.length; attempt++) {
    try {
      return await sendFn(message);
    } catch (error) {
      lastError = error;
      if (!isBackgroundUnavailableError(error) || attempt >= waits.length) {
        throw error;
      }
      await sleepFn(waits[attempt]);
    }
  }
  throw lastError;
}

const OPTIONS_TAB_KEY = 'optionsOpenTab';

function isOnlyHeartbeatSyncStateChange(storageChange) {
  const c = storageChange;
  if (!c || c.newValue == null || typeof c.newValue !== 'object') {
    return false;
  }
  if (c.oldValue == null || typeof c.oldValue !== 'object') {
    return false;
  }
  const probe = new Set(['serverReachable', 'lastHeartbeatAt', 'lastServerError']);
  const keys = new Set([...Object.keys(c.oldValue), ...Object.keys(c.newValue)]);
  for (const k of keys) {
    if (c.oldValue[k] === c.newValue[k]) {
      continue;
    }
    if (!probe.has(k)) {
      return false;
    }
  }
  return true;
}

class PopupController {
  constructor() {
    this.apiClient = new APIClient();
    this._quotaInFlight = null;
    this._lastQuotaData = null;
    this._lastQuotaFetchedAt = 0;
    this._heartbeatProbePromise = null;
    this.storage = new StorageManager();
    this.refreshInterval = null;
    this.messageTimeout = null;
    this.toastTimeout = null;
    this.shouldPingHeartbeat = true;
    
    this.elements = {
      statusIndicator: document.getElementById('statusIndicator'),
      statusText: document.getElementById('statusText'),
      setupSection: document.getElementById('setupSection'),
      actionsSection: document.getElementById('actionsSection'),
      devicesSection: document.getElementById('devicesSection'),
      quotaSection: document.getElementById('quotaSection'),
      errorSection: document.getElementById('errorSection'),
      loadingOverlay: document.getElementById('loadingOverlay'),
      openOptionsBtn: document.getElementById('openOptionsBtn'),
      manualSyncBtn: document.getElementById('manualSyncBtn'),
      settingsBtn: document.getElementById('settingsBtn'),
      refreshBtn: document.getElementById('refreshBtn'),
      lastSyncTime: document.getElementById('lastSyncTime'),
      localTabCount: document.getElementById('localTabCount'),
      queuedEvents: document.getElementById('queuedEvents'),
      devicesList: document.getElementById('devicesList'),
      devicesLoading: document.getElementById('devicesLoading'),
      devicesEmpty: document.getElementById('devicesEmpty'),
      deviceSearch: document.getElementById('deviceSearch'),
      deviceSearchCount: document.getElementById('deviceSearchCount'),
      quotaFill: document.getElementById('quotaFill'),
      quotaUsage: document.getElementById('quotaUsage'),
      quotaLimit: document.getElementById('quotaLimit'),
      quotaStatus: document.getElementById('quotaStatus'),
      errorMessage: document.getElementById('errorMessage'),
      loadingText: document.getElementById('loadingText'),
      homeLink: document.getElementById('homeLink'),
      historyLink: document.getElementById('historyLink'),
      testServerLink: document.getElementById('testServerLink'),
      helpLink: document.getElementById('helpLink'),
      toastSuccess: document.getElementById('toastSuccess'),
      toastSuccessText: document.getElementById('toastSuccessText'),
      devicesCacheNotice: document.getElementById('devicesCacheNotice'),
      authBanner: document.getElementById('authBanner'),
      authBannerText: document.getElementById('authBannerText'),
      authBannerBtn: document.getElementById('authBannerBtn'),
      homeView: document.getElementById('homeView'),
      historyView: document.getElementById('historyView'),
      historyTimeline: document.getElementById('historyTimeline'),
      historySearch: document.getElementById('historySearch'),
      injectHistoryBtn: document.getElementById('injectHistoryBtn'),
      sendLinkSection: document.getElementById('sendLinkSection'),
      sendLinkBtn: document.getElementById('sendLinkBtn'),
      sendLinkChooser: document.getElementById('sendLinkChooser'),
      sendLinkHint: document.getElementById('sendLinkHint'),
      sendLinkDevices: document.getElementById('sendLinkDevices'),
      receivedLinksSection: document.getElementById('receivedLinksSection'),
      receivedLinksList: document.getElementById('receivedLinksList')
    };
    this._historyItems = [];
    // Devices the user expanded in the non-search view. Searching
    // auto-expands matches without touching this set, so clearing the
    // search restores exactly the expansion state from before it.
    this._expandedDeviceKeys = new Set();
    this._devicesRenderSeq = 0;
  }

  async initialize() {
    logger.log('Initializing popup...');

    try {
      await this.applyStoredTheme();
      this.setupEventListeners();
      await this.loadConfiguration();
      this.shouldPingHeartbeat = true;
      await this.updateUI();
      // Opening the popup is "show me what arrived": pull any links
      // queued for this device (background may have been asleep when
      // realtime fired), then render the inbox.
      void this.refreshReceivedLinks().catch((e) =>
        logger.warn('Received links refresh failed:', e));
      this.startPeriodicRefresh();
    } catch (error) {
      logger.error('Failed to initialize popup:', error);
      this.showError('Failed to initialize: ' + error.message);
    }
  }

  async applyStoredTheme() {
    try {
      const config = await this.storage.getConfig();
      const mode = config.theme || 'auto';
      if (mode === 'light' || mode === 'dark') {
        document.documentElement.setAttribute('data-theme', mode);
      } else {
        document.documentElement.removeAttribute('data-theme');
      }
      const prefs = await this.storage.getPreferences();
      document.body.classList.toggle('compact', !!prefs.compactView);
    } catch (_) {
      // non-fatal
    }
  }

  setupEventListeners() {
    this.elements.openOptionsBtn.addEventListener('click', () => this.openOptions());
    this.elements.authBannerBtn?.addEventListener('click', () => this.openOptions());
    this.elements.settingsBtn.addEventListener('click', () => this.openOptions());
    this.elements.manualSyncBtn.addEventListener('click', () => this.performManualSync());
    this.elements.refreshBtn.addEventListener('click', () => this.refreshRemoteTabs());
    this.elements.sendLinkBtn?.addEventListener('click', () => this.toggleSendLinkChooser());
    this.elements.deviceSearch?.addEventListener('input', () => this.updateRemoteDevices());
    // The native clear button / Esc on a search input fires 'search'.
    this.elements.deviceSearch?.addEventListener('search', () => this.updateRemoteDevices());
    this.elements.deviceSearch?.addEventListener('keydown', (e) => {
      // Esc clears an active search and restores the grouped view,
      // keeping focus in the box; with nothing typed it keeps its
      // default job (closing the popup).
      if (e.key === 'Escape' && this.elements.deviceSearch.value) {
        e.preventDefault();
        e.stopPropagation();
        this.elements.deviceSearch.value = '';
        this.updateRemoteDevices();
        this.elements.deviceSearch.focus();
      }
    });
    
    this.elements.homeLink?.addEventListener('click', (e) => {
      e.preventDefault();
      this.showHomeView();
    });
    this.elements.historyLink.addEventListener('click', (e) => {
      e.preventDefault();
      this.showHistoryView();
    });
    this.elements.testServerLink?.addEventListener('click', (e) => {
      e.preventDefault();
      this.testServerHealth();
    });
    this.elements.helpLink.addEventListener('click', (e) => {
      e.preventDefault();
      this.openHelp();
    });
    this.elements.historySearch?.addEventListener('input', () => this.filterHistoryTimeline());
    this.elements.injectHistoryBtn?.addEventListener('click', () => this.injectIntoBrowserHistory());

    document.addEventListener('visibilitychange', () => {
      if (!document.hidden) {
        this.shouldPingHeartbeat = true;
        this.updateUI();
      }
    });

    if (ext.storage && ext.storage.onChanged) {
      ext.storage.onChanged.addListener((changes, area) => {
        if (area !== 'local' || !changes.syncState) {
          return;
        }
        if (isOnlyHeartbeatSyncStateChange(changes.syncState)) {
          // Reachability flipped (heartbeat/probe verdict): repaint the
          // status pill/banner without a full re-render, so a recovered
          // server never leaves a stale "unreachable" on screen.
          const oldV = changes.syncState.oldValue || {};
          const newV = changes.syncState.newValue || {};
          if (oldV.serverReachable !== newV.serverReachable ||
              oldV.authState !== newV.authState) {
            this.localSyncStatus().then((status) => {
              this.updateStatusIndicator(status);
              this.updateAuthBanner(status);
            }).catch(() => {});
          }
          return;
        }
        this.updateUI().catch((e) => logger.warn('Popup updateUI (storage):', e));
      });
    }
  }

  async loadConfiguration() {
    const config = await this.storage.getConfig();
    // Both halves together, clearing any stale token: never pair a token
    // with a different server's URL.
    this.apiClient.configure(config.serverUrl, config.deviceToken);
  }

  /**
   * When the service worker is asleep or the message port fails, background
   * heartbeat never runs — verify from the popup and persist the result.
   * Verification proves an authed call too (healing an expired token
   * once); /healthz alone would mask a dead pairing as "Connected".
   */
  async runLocalServerProbe() {
    const config = await this.storage.getConfig();
    if (!config?.serverUrl) {
      return { ok: false, skipped: true, reachable: false, authenticated: false };
    }
    return MySyncPolicy.verifyServerAndAuth(this.storage, this.apiClient);
  }

  /** Popup-to-background message with wake-up retries (see above). */
  async sendToBackground(message) {
    return sendMessageToBackground(message, {
      delays: this._backgroundRetryDelays || BACKGROUND_RETRY_DELAYS_MS
    });
  }

  async fetchSyncStatus() {
    const config = await this.storage.getConfig();
    const configured = !!(config.serverUrl && config.deviceToken);
    // Fresh health check on popup show / visibility — direct /healthz from the
    // popup updates syncState; relying only on the background message could leave
    // a stale "unreachable" until the next sync.
    if (configured && this.shouldPingHeartbeat) {
      this.shouldPingHeartbeat = false;
      if (!this._heartbeatProbePromise) {
        this._heartbeatProbePromise = this.runLocalServerProbe().finally(() => {
          this._heartbeatProbePromise = null;
        });
      }
    }
    if (this._heartbeatProbePromise) {
      await this._heartbeatProbePromise;
    }
    let status = await this.getSyncStatus();
    if (configured && status.serverReachable == null) {
      if (!this._heartbeatProbePromise) {
        this._heartbeatProbePromise = this.runLocalServerProbe().finally(() => {
          this._heartbeatProbePromise = null;
        });
      }
      await this._heartbeatProbePromise;
      status = await this.getSyncStatus();
    }
    return status;
  }

  async updateUI() {
    try {
      // Paint cached devices/status immediately; the probe below then
      // revalidates in the background and repaints. Waiting on the
      // probe first left an empty list whenever it was slow/failing,
      // even with a perfectly good cache on disk.
      const cachedStatus = await this.localSyncStatus();
      if (cachedStatus.configured) {
        this.updateStatusIndicator(cachedStatus);
        this.updateAuthBanner(cachedStatus);
        this.hideSetupSection();
        await this.updateRemoteDevices(cachedStatus);
      }
      const status = await this.fetchSyncStatus();
      this.updateStatusIndicator(status);
      this.updateAuthBanner(status);
      if (!status.configured) {
        this.showSetupSection();
      } else {
        this.hideSetupSection();
        await this.renderReceivedLinks();
        await this.updateSyncInfo(status);
        await this.updateRemoteDevices(status);
        await this.updateQuotaInfo();
      }
    } catch (error) {
      logger.error('Failed to update UI:', error);
      this.showError('Failed to load data: ' + error.message);
    }
  }

  updateStatusIndicator(status) {
    const { statusIndicator, statusText } = this.elements;
    statusIndicator.className = 'status-indicator';
    statusText.textContent = '';
    statusText.removeAttribute('title');

    if (status.authState) {
      // Authed calls are failing: never "Connected", whatever healthz says.
      statusIndicator.classList.add('error');
      statusText.textContent = status.authState === 'expired'
        ? 'Session expired'
        : 'Re-pair required';
      statusText.setAttribute('title', MySyncPolicy.authStateMessage(status.authState));
      return;
    }
    if (!status.configured) {
      statusIndicator.classList.add('error');
      statusText.textContent = 'Not configured';
      return;
    }
    if (status.isSyncing) {
      statusIndicator.classList.add('syncing');
      statusText.textContent = 'Syncing...';
      return;
    }
    if (status.online === false) {
      statusIndicator.classList.add('offline');
      statusText.textContent = 'Browser offline';
      return;
    }
    if (status.rateLimitedForMs > 0) {
      // The server is up and answering — it is telling us to slow down. Saying
      // nothing here makes a working extension look broken.
      statusIndicator.classList.add('pending');
      statusText.textContent = `Paused — retrying in ${Math.ceil(status.rateLimitedForMs / 1000)}s`;
      statusText.setAttribute('title', 'The server is rate limiting this device. Syncing resumes automatically.');
      return;
    }
    if (status.serverEpochSupported === false) {
      statusIndicator.classList.add('pending');
      statusText.textContent = 'Server needs updating';
      statusText.setAttribute(
        'title',
        'This server is older than the extension and cannot report database resets. Update the MySync server.'
      );
      return;
    }
    if (status.serverReachable === false) {
      statusIndicator.classList.add('server-down');
      statusText.textContent = 'Server unreachable';
      if (status.lastServerError) {
        statusText.setAttribute('title', status.lastServerError);
      }
      return;
    }
    if (status.serverReachable == null) {
      statusIndicator.classList.add('pending');
      statusText.textContent = 'Server status unknown';
      return;
    }
    if (status.lastSyncTime) {
      statusIndicator.classList.add('connected');
      statusText.textContent = 'Connected';
    } else {
      statusIndicator.classList.add('connected');
      statusText.textContent = 'Connected (not synced yet)';
    }
  }

  /** Re-pair banner driven by persisted authState; hidden when healthy. */
  updateAuthBanner(status) {
    const banner = this.elements.authBanner;
    if (!banner) {
      return;
    }
    if (status && status.authState) {
      this.elements.authBannerText.textContent =
        MySyncPolicy.authStateMessage(status.authState);
      banner.style.display = 'flex';
    } else {
      banner.style.display = 'none';
      this.elements.authBannerText.textContent = '';
    }
  }

  showSetupSection() {
    this.elements.setupSection.style.display = 'block';
    this.elements.actionsSection.style.display = 'none';
    this.elements.devicesSection.style.display = 'none';
    if (this.elements.sendLinkSection) {
      this.elements.sendLinkSection.style.display = 'none';
    }
  }

  hideSetupSection() {
    this.elements.setupSection.style.display = 'none';
    this.elements.actionsSection.style.display = 'block';
    this.elements.devicesSection.style.display = 'block';
    if (this.elements.sendLinkSection) {
      this.elements.sendLinkSection.style.display = 'block';
    }
  }

  /**
   * Send-this-tab chooser: list the other paired devices (GET /devices,
   * cached list as offline fallback), then queue the active tab's
   * URL/title for the chosen one. The background context menu offers
   * the same send for any link/page; this is the popup surface.
   */
  async toggleSendLinkChooser() {
    const chooser = this.elements.sendLinkChooser;
    if (!chooser) {
      return;
    }
    const opening = chooser.style.display === 'none';
    chooser.style.display = opening ? 'block' : 'none';
    this.elements.sendLinkBtn?.setAttribute('aria-expanded', String(opening));
    if (!opening) {
      return;
    }
    const list = this.elements.sendLinkDevices;
    const hint = this.elements.sendLinkHint;
    list.textContent = '';
    hint.textContent = 'Loading devices…';
    try {
      const config = await this.storage.getConfig();
      if (!config.serverUrl || !config.deviceToken) {
        hint.textContent = 'Pair this browser first.';
        return;
      }
      this.apiClient.configure(config.serverUrl, config.deviceToken);
      let devices = null;
      try {
        const response = await this.apiClient.getDevices();
        devices = response && Array.isArray(response.devices) ? response.devices : [];
        await this.storage.setCachedDevicesList(devices);
        // Keep the background context menu in step with this list.
        try {
          const sent = ext.runtime.sendMessage({ type: 'REFRESH_SHARED_LINK_MENU' });
          if (sent && typeof sent.catch === 'function') {
            sent.catch(() => {});
          }
        } catch (e) {
          // Background asleep; its next startup refresh covers this.
        }
      } catch (e) {
        const cached = await this.storage.getCachedDevicesList();
        devices = cached && Array.isArray(cached.devices) ? cached.devices : null;
        if (!devices) {
          throw e;
        }
      }
      const ownId = config.deviceId ||
        (await this.storage.getDeviceInfo())?.id || '';
      const targets = MySyncPolicy.sharedLinkTargets(devices, ownId);
      if (targets.length === 0) {
        hint.textContent = 'No other paired devices. Pair another browser to send links to it.';
        return;
      }
      hint.textContent = 'Choose a device:';
      for (const target of targets) {
        const btn = document.createElement('button');
        btn.type = 'button';
        btn.className = 'send-link-device-btn';
        btn.textContent = target.title;
        btn.addEventListener('click', () => this.sendCurrentTabToDevice(target, btn));
        list.appendChild(btn);
      }
    } catch (error) {
      logger.warn('Send-link chooser failed:', error);
      hint.textContent = 'Could not load devices: ' + ((error && error.message) || 'network error');
    }
  }

  async sendCurrentTabToDevice(target, btn) {
    try {
      const tabs = await ext.tabs.query({ active: true, currentWindow: true });
      const tab = tabs && tabs[0];
      if (tab && tab.incognito) {
        this.showError('Links from incognito/private windows are never sent.');
        return;
      }
      if (!tab || !MySyncPolicy.isSyncableUrl(tab.url || '')) {
        this.showError('Only http/https tabs can be sent to a device.');
        return;
      }
      const config = await this.storage.getConfig();
      this.apiClient.configure(config.serverUrl, config.deviceToken);
      if (btn) {
        btn.disabled = true;
      }
      await this.apiClient.sendSharedLink(target.deviceId, tab.url, tab.title || '');
      this.elements.sendLinkChooser.style.display = 'none';
      this.elements.sendLinkBtn?.setAttribute('aria-expanded', 'false');
      this.showSuccessToast(`Link sent to ${target.title}.`);
    } catch (error) {
      logger.warn('Send current tab failed:', error);
      this.showError(
        `Could not send link to ${target.title}: ${(error && error.message) || 'network error'}`);
    } finally {
      if (btn) {
        btn.disabled = false;
      }
    }
  }

  /** Ask the background to fetch queued links, then render the inbox. */
  async refreshReceivedLinks() {
    try {
      await this.sendToBackground({ type: 'FETCH_SHARED_LINKS' });
    } catch (e) {
      // Background asleep: whatever is already in the inbox still shows.
      logger.warn('Fetch shared links via background failed:', e);
    }
    await this.renderReceivedLinks();
  }

  async renderReceivedLinks() {
    const section = this.elements.receivedLinksSection;
    const list = this.elements.receivedLinksList;
    if (!section || !list) {
      return;
    }
    const inbox = MySyncPolicy.pruneReceivedSharedLinks(
      await this.storage.get('receivedSharedLinks', []));
    list.textContent = '';
    section.style.display = inbox.length ? 'block' : 'none';
    // Newest first in the popup; storage keeps oldest-first order.
    for (const link of [...inbox].reverse()) {
      const row = document.createElement('div');
      row.className = 'received-link';
      const main = document.createElement('button');
      main.type = 'button';
      main.className = 'received-link-main';
      main.title = link.url;
      const title = document.createElement('span');
      title.className = 'received-link-title';
      title.textContent = link.title || link.url;
      const sub = document.createElement('span');
      sub.className = 'received-link-sub';
      sub.textContent = `From ${link.senderDeviceName} · ${link.url}`;
      main.append(title, sub);
      main.addEventListener('click', () => this.openReceivedLink(link));
      const dismiss = document.createElement('button');
      dismiss.type = 'button';
      dismiss.className = 'received-link-dismiss';
      dismiss.textContent = '×';
      dismiss.title = 'Dismiss';
      dismiss.setAttribute('aria-label', 'Dismiss received link');
      dismiss.addEventListener('click', () => this.dismissReceivedLink(link));
      row.append(main, dismiss);
      list.appendChild(row);
    }
  }

  async removeReceivedLink(link) {
    await this.storage.set('receivedSharedLinks',
      MySyncPolicy.removeReceivedSharedLink(
        await this.storage.get('receivedSharedLinks', []), link.id));
    try {
      const sent = ext.runtime.sendMessage({ type: 'UPDATE_ICON_BADGE' });
      if (sent && typeof sent.catch === 'function') {
        sent.catch(() => {});
      }
    } catch (e) {
      // Badge refreshes on the next background wake.
    }
    await this.renderReceivedLinks();
  }

  async openReceivedLink(link) {
    if (!MySyncPolicy.isSyncableUrl(link.url)) {
      await this.removeReceivedLink(link);
      return;
    }
    await ext.tabs.create({ url: link.url });
    await this.removeReceivedLink(link);
  }

  async dismissReceivedLink(link) {
    await this.removeReceivedLink(link);
  }

  async updateSyncInfo(status) {
    const lastSync = status.lastSyncTime ? new Date(status.lastSyncTime) : null;
    this.elements.lastSyncTime.textContent = lastSync ? this.formatRelativeTime(lastSync) : 'Never';
    this.elements.localTabCount.textContent = status.tabStats?.syncableTabs || 0;
    this.elements.queuedEvents.textContent = status.queuedEvents || 0;
    if (status.online === false && status.queuedEvents > 0) {
      this.showSuccessToast(`Offline: ${status.queuedEvents} changes queued`, 5000);
    }
    const syncBtn = this.elements.manualSyncBtn;
    if (status.isSyncing) {
      syncBtn.classList.add('syncing');
      syncBtn.disabled = true;
    } else {
      syncBtn.classList.remove('syncing');
      syncBtn.disabled = false;
    }
  }

  planDeviceTabLayout(tabs, maxPerDevice, searchTerm) {
    return MySyncTabSearch.planDeviceTabLayout(tabs, maxPerDevice, searchTerm);
  }

  /** Local tabs for the search-only "This device" group. */
  async fetchLocalTabsForSearch() {
    try {
      const tabs = await ext.tabs.query({});
      return (tabs || []).filter((tab) => !tab.incognito);
    } catch (e) {
      logger.warn('Could not list local tabs for search:', e);
      return [];
    }
  }

  updateSearchCount(searching, matchedCount) {
    const el = this.elements.deviceSearchCount;
    if (!el) {
      return;
    }
    if (!searching) {
      el.style.display = 'none';
      el.textContent = '';
      return;
    }
    el.textContent = matchedCount === 1
      ? '1 matching tab'
      : `${matchedCount} matching tabs`;
    el.style.display = 'block';
  }

  async updateRemoteDevices(syncStatus) {
    const devicesList = this.elements.devicesList;
    const devicesLoading = this.elements.devicesLoading;
    const devicesEmpty = this.elements.devicesEmpty;
    const notice = this.elements.devicesCacheNotice;

    if (!syncStatus || Object.keys(syncStatus).length === 0) {
      try {
        syncStatus = await this.getSyncStatus();
      } catch (_) {
        syncStatus = {};
      }
    }

    const hideCacheNotice = () => {
      if (notice) {
        notice.style.display = 'none';
        notice.textContent = '';
      }
    };

    const renderSeq = ++this._devicesRenderSeq;
    try {
      devicesLoading.style.display = 'block';
      devicesEmpty.style.display = 'none';
      hideCacheNotice();
      devicesList.querySelectorAll('.device-item').forEach((item) => item.remove());

      const remoteTabs = await this.storage.getRemoteTabs();
      const prefs = await this.storage.getPreferences();
      const maxTabs = Math.max(10, Math.min(100, prefs.maxTabsPerDevice || 50));
      const showFavicons = prefs.showFavicons !== false;

      devicesLoading.style.display = 'none';

      const deviceInfo = await this.storage.getDeviceInfo();
      const otherDevices = (remoteTabs || []).filter(
        (device) => device.device_id !== deviceInfo.id
      );
      const searchTerm = this.elements.deviceSearch?.value.trim() || '';
      const searching = MySyncTabSearch.searchWords(searchTerm).length > 0;

      // Local tabs join the results only while searching, as a
      // "This device" group ahead of the other devices; the
      // non-search view is unchanged. Local search also works when
      // no other device is paired yet.
      const groups = [];
      if (searching) {
        groups.push({
          key: '__local__',
          label: 'This device',
          browser: deviceInfo.browser,
          isLocal: true,
          tabs: await this.fetchLocalTabsForSearch()
        });
      }
      for (const device of otherDevices) {
        groups.push({
          key: device.device_id || device.device_name || 'unknown-device',
          label: device.device_name ||
            (device.device_id ? device.device_id.slice(-8) : 'Unknown Device'),
          browser: device.browser,
          isLocal: false,
          tabs: device.tabs || []
        });
      }
      const planned = MySyncTabSearch.planTabSearchGroups(groups, maxTabs, searchTerm);
      if (renderSeq !== this._devicesRenderSeq) {
        return; // A newer keystroke/render superseded this one.
      }
      this.updateSearchCount(planned.searching, planned.matchedCount);

      // Clear right before appending to prevent async race conditions
      devicesList.querySelectorAll('.device-item').forEach((item) => item.remove());

      let renderedDevices = 0;
      let renderedRemote = 0;
      for (const group of planned.groups) {
        const el = this.createDeviceElement(group, { searchTerm, showFavicons });
        if (el) {
          devicesList.appendChild(el);
          renderedDevices++;
          if (!group.isLocal) {
            renderedRemote++;
          }
        }
      }

      if (renderedDevices === 0) {
        devicesEmpty.style.display = 'block';
        devicesEmpty.textContent = searching
          ? 'No tabs match your search.'
          : 'No other devices found. Install the extension on other browsers to see their tabs here.';
        return;
      }

      const useCacheUi =
        renderedRemote > 0 &&
        (syncStatus.serverReachable === false ||
          (typeof navigator !== 'undefined' && navigator.onLine === false));
      if (notice && useCacheUi) {
        const ts = await this.storage.getRemoteTabsUpdatedAt();
        const t =
          ts > 0
            ? new Date(ts).toLocaleString(undefined, { dateStyle: 'short', timeStyle: 'short' })
            : 'an earlier time';
        notice.textContent = `Showing saved data from this device (server unreachable). Last tab snapshot: ${t}.`;
        notice.style.display = 'block';
      } else {
        hideCacheNotice();
      }
    } catch (error) {
      logger.error('Failed to update remote devices:', error);
      devicesLoading.style.display = 'none';
      devicesEmpty.style.display = 'block';
      devicesEmpty.textContent = 'Failed to load devices';
      this.updateSearchCount(false, 0);
      hideCacheNotice();
    }
  }

  createDeviceElement(group, { searchTerm, showFavicons }) {
    const plan = group.plan;
    // No search term: a zero-tab device still renders, with 0 tabs, so
    // "device paired but idle" is distinguishable from "device gone".
    // While searching, planTabSearchGroups already dropped groups with
    // no matches and planned the rest expanded; outside a search the
    // user's own expansion choices are restored.
    const expanded = MySyncTabSearch.resolveGroupExpanded(
      plan, group.key, this._expandedDeviceKeys);

    const deviceDiv = document.createElement('div');
    deviceDiv.className = expanded ? 'device-item expanded' : 'device-item';
    deviceDiv.dataset.deviceKey = group.key;
    if (group.isLocal) {
      deviceDiv.classList.add('device-item-local');
    }

    const headerDiv = document.createElement('div');
    headerDiv.className = 'device-header';
    headerDiv.setAttribute('role', 'button');
    headerDiv.setAttribute('tabindex', '0');
    headerDiv.setAttribute('aria-expanded', String(expanded));

    const browserIcon = document.createElement('div');
    browserIcon.className = 'browser-icon';
    browserIcon.setAttribute('aria-hidden', 'true');
    browserIcon.style.background = this.getBrowserColor(group.browser);
    browserIcon.textContent = (group.browser || '?').charAt(0).toUpperCase();
    headerDiv.appendChild(browserIcon);

    const nameDiv = document.createElement('div');
    nameDiv.className = 'device-name';
    const labelDiv = document.createElement('div');
    labelDiv.className = 'device-label';
    labelDiv.textContent = group.label;
    nameDiv.appendChild(labelDiv);
    const subDiv = document.createElement('div');
    subDiv.className = 'device-sub';
    subDiv.textContent = group.isLocal
      ? 'This browser'
      : (group.browser
        ? group.browser.charAt(0).toUpperCase() + group.browser.slice(1)
        : 'Paired device');
    nameDiv.appendChild(subDiv);

    const chevron = document.createElement('span');
    chevron.className = 'device-chevron';
    chevron.setAttribute('aria-hidden', 'true');
    chevron.textContent = '▸';

    const tabCount = document.createElement('span');
    tabCount.className = 'tab-count';
    if (plan.searching) {
      tabCount.textContent = `${plan.matchedCount} / ${plan.totalCount}`;
      tabCount.title = 'Matching / total tabs on device';
    } else {
      tabCount.textContent = `${plan.matchedCount} tab${plan.matchedCount === 1 ? '' : 's'}`;
    }

    headerDiv.appendChild(nameDiv);
    headerDiv.appendChild(tabCount);
    headerDiv.appendChild(chevron);

    const tabsList = document.createElement('div');
    tabsList.className = 'tabs-list';
    if (!expanded) {
      tabsList.setAttribute('hidden', '');
    }

    const keysWithVisible = plan.windowKeys.filter((wk) => (plan.visibleGrouped[wk] || []).length > 0);
    for (const windowId of keysWithVisible) {
      const ord = plan.ordinalMap.get(windowId) || 0;
      const visibleTabs = plan.visibleGrouped[windowId] || [];
      const allInWin = plan.allInWindows[windowId] || [];
      const nAll = allInWin.length;
      if (visibleTabs.length === 0) continue;

      const winBar = document.createElement('div');
      winBar.className = 'window-toolbar';

      const winTitle = document.createElement('div');
      winTitle.className = 'window-title';
      winTitle.textContent = `Window ${ord} · ${nAll} tab${nAll === 1 ? '' : 's'}`;

      winBar.appendChild(winTitle);
      if (!group.isLocal) {
        const openAllBtn = document.createElement('button');
        openAllBtn.type = 'button';
        openAllBtn.className = 'open-window-btn';
        openAllBtn.textContent = nAll > 1 ? 'Open all' : 'Open';
        openAllBtn.title = 'Open these URLs in a new window';
        openAllBtn.addEventListener('click', (e) => {
          e.stopPropagation();
          const urls = allInWin.map((t) => t.url).filter(Boolean);
          this.openWindowTabs(urls);
        });
        winBar.appendChild(openAllBtn);
      }
      tabsList.appendChild(winBar);

      for (const tab of visibleTabs) {
        tabsList.appendChild(this.createTabElement(tab, {
          showWindowPill: false,
          showFavicon: showFavicons,
          searchTerm,
          isLocal: !!group.isLocal
        }));
      }
    }

    if (plan.totalHidden > 0) {
      const hint = document.createElement('div');
      hint.className = 'tab-overflow-hint';
      hint.textContent = `${plan.totalHidden} more tab${plan.totalHidden === 1 ? '' : 's'} not shown. Raise “Max tabs per device” in Settings → Advanced.`;
      tabsList.appendChild(hint);
    }
    if (plan.totalCount === 0) {
      const empty = document.createElement('div');
      empty.className = 'device-empty-tabs';
      empty.textContent = 'No open tabs on this device.';
      tabsList.appendChild(empty);
    }

    const toggle = () => {
      const isOpen = !tabsList.hasAttribute('hidden');
      if (isOpen) {
        tabsList.setAttribute('hidden', '');
        headerDiv.setAttribute('aria-expanded', 'false');
        deviceDiv.classList.remove('expanded');
      } else {
        tabsList.removeAttribute('hidden');
        headerDiv.setAttribute('aria-expanded', 'true');
        deviceDiv.classList.add('expanded');
      }
      // Only non-search toggles are remembered: collapsing a device
      // mid-search must not change what clearing the search restores.
      if (!plan.searching) {
        if (isOpen) {
          this._expandedDeviceKeys.delete(group.key);
        } else {
          this._expandedDeviceKeys.add(group.key);
        }
      }
    };
    headerDiv.addEventListener('click', toggle);
    headerDiv.addEventListener('keydown', (e) => {
      if (e.key === 'Enter' || e.key === ' ') {
        e.preventDefault();
        toggle();
      }
    });

    deviceDiv.appendChild(headerDiv);
    deviceDiv.appendChild(tabsList);
    return deviceDiv;
  }

  createTabElement(tab, { showWindowPill, showFavicon, searchTerm, isLocal } = {}) {
    const normalized = this.normalizeTab(tab);
    const tabDiv = document.createElement('div');
    tabDiv.className = 'tab-item';

    if (showFavicon !== false) {
      const favicon = document.createElement('img');
      favicon.className = 'tab-favicon';
      favicon.alt = '';
      if (typeof bindTabFaviconImg === 'function') {
        bindTabFaviconImg(favicon, normalized.faviconUrl, normalized.url);
      } else {
        favicon.src = MySyncPolicy.sanitizeFaviconUrl(normalized.faviconUrl || '');
      }
      tabDiv.appendChild(favicon);
    } else {
      const ph = document.createElement('div');
      ph.className = 'tab-favicon tab-favicon-placeholder';
      ph.setAttribute('aria-hidden', 'true');
      tabDiv.appendChild(ph);
    }

    const infoDiv = document.createElement('div');
    infoDiv.className = 'tab-info';
    const title = document.createElement('div');
    title.className = 'tab-title';
    this.appendHighlightedText(title, normalized.title || 'Untitled', searchTerm);
    title.title = normalized.title;
    const url = document.createElement('div');
    url.className = 'tab-url';
    this.appendHighlightedText(url, this.formatURL(normalized.url), searchTerm);
    url.title = normalized.url;
    infoDiv.appendChild(title);
    infoDiv.appendChild(url);
    tabDiv.appendChild(infoDiv);

    if (showWindowPill) {
      const windowDiv = document.createElement('div');
      windowDiv.className = 'tab-window';
      windowDiv.textContent = `W${normalized.windowId}`;
      tabDiv.appendChild(windowDiv);
    }

    if (isLocal) {
      tabDiv.title = 'Switch to this tab';
      tabDiv.addEventListener('click', () => this.focusLocalTab(normalized));
    } else {
      tabDiv.addEventListener('click', () => this.openTab(normalized.url));
    }
    return tabDiv;
  }

  /**
   * Append `text` to `el`, wrapping search matches in <mark>. Built
   * from text nodes only — tab titles/URLs are untrusted and never go
   * through innerHTML.
   */
  appendHighlightedText(el, text, searchTerm) {
    for (const segment of MySyncTabSearch.highlightSegments(text, searchTerm)) {
      if (segment.matched) {
        const mark = document.createElement('mark');
        mark.className = 'tab-search-match';
        mark.textContent = segment.text;
        el.appendChild(mark);
      } else {
        el.appendChild(document.createTextNode(segment.text));
      }
    }
  }

  /** Switch to an already-open local tab and focus its window. */
  async focusLocalTab(tab) {
    try {
      if (tab.id == null) {
        throw new Error('tab is no longer open');
      }
      await ext.tabs.update(tab.id, { active: true });
      if (tab.windowId && ext.windows && ext.windows.update) {
        await ext.windows.update(tab.windowId, { focused: true });
      }
      window.close();
    } catch (error) {
      logger.warn('Failed to switch to local tab:', error);
      this.showError('Could not switch to that tab — it may have been closed.');
      this.updateRemoteDevices();
    }
  }

  normalizeTab(tab) {
    return MySyncTabSearch.normalizeTab(tab);
  }

  groupTabsByWindow(tabs) {
    return MySyncTabSearch.groupTabsByWindow(tabs);
  }

  async openWindowTabs(urls) {
    // Synced URLs are untrusted: only http/https (and about:blank) may open.
    const clean = (urls || []).filter((u) => MySyncPolicy.isOpenableUrl(u));
    if (clean.length === 0) {
      this.showError('No openable (http/https) tabs in this window.');
      return;
    }
    if (clean.length === 1) {
      await this.openTab(clean[0]);
      return;
    }
    try {
      if (ext.windows && ext.windows.create) {
        await ext.windows.create({ url: clean, focused: true });
        window.close();
        return;
      }
    } catch (error) {
      logger.warn('windows.create failed, falling back to tabs:', error);
    }
    try {
      for (let i = 0; i < clean.length; i++) {
        await ext.tabs.create({ url: clean[i], active: i === 0 });
      }
      window.close();
    } catch (error) {
      logger.error('Failed to open tabs:', error);
      this.showError('Failed to open tabs: ' + error.message);
    }
  }

  _applyPopupQuota(quota) {
    if (!quota) return;
    this.elements.quotaSection.style.display = 'block';
    const usageBytes = quota.usageBytes ?? quota.usage_bytes ?? 0;
    const limitMB = quota.limitMB ?? quota.limit_mb ?? 0;
    const limitBytes = limitMB * 1024 * 1024;
    const percentage = quotaBarPercent(usageBytes, limitBytes);
    this.elements.quotaFill.style.width = `${Math.min(percentage, 100)}%`;
    this.elements.quotaUsage.textContent = formatQuotaSizeLabel(usageBytes);
    this.elements.quotaLimit.textContent = formatQuotaSizeLabel(limitBytes);
    const statusEl = this.elements.quotaStatus;
    if (statusEl) {
      statusEl.className = 'quota-status';
      if (quota.status === 'warn') {
        statusEl.classList.add('warn');
        statusEl.textContent = 'Near quota limit';
      } else if (quota.status === 'prune') {
        statusEl.classList.add('prune');
        statusEl.textContent = 'Over limit (pruning)';
      } else {
        statusEl.textContent = '';
      }
    }
  }

  async updateQuotaInfo({ force = false } = {}) {
    const ttlMs = 2000;
    try {
      if (!this.apiClient.isConfigured()) {
        this.elements.quotaSection.style.display = 'none';
        return;
      }
      if (!force && this._lastQuotaData && Date.now() - this._lastQuotaFetchedAt < ttlMs) {
        this._applyPopupQuota(this._lastQuotaData);
        return;
      }
      if (!this._quotaInFlight) {
        this._quotaInFlight = (async () => {
          const q = await this.apiClient.getQuota();
          const nq = this.apiClient.normalizeQuota(q);
          this._lastQuotaData = nq;
          this._lastQuotaFetchedAt = Date.now();
          await this.storage.setCachedQuota(nq);
          return nq;
        })().finally(() => {
          this._quotaInFlight = null;
        });
      }
      const quota = await this._quotaInFlight;
      if (quota) {
        this._applyPopupQuota(quota);
      } else {
        this.elements.quotaSection.style.display = 'none';
      }
    } catch (error) {
      this._quotaInFlight = null;
      logger.warn('Failed to update quota info:', error);
      const config = await this.storage.getConfig();
      const authState = MySyncPolicy.classifyAuthError(error, config);
      if (authState && error.attemptedToken && config.deviceToken &&
          error.attemptedToken !== config.deviceToken && !this._quotaStaleRetried) {
        // Token rotated/re-paired since this popup configured its
        // client: adopt the stored pairing and retry once instead of
        // showing a revoked banner over a healthy pairing.
        this._quotaStaleRetried = true;
        this.apiClient.configure(config.serverUrl, config.deviceToken);
        this._lastQuotaData = null;
        return this.updateQuotaInfo({ force: true });
      }
      if (authState) {
        await MySyncPolicy.persistAuthFailure(this.storage, authState, {
          attemptedToken: error.attemptedToken || config.deviceToken
        });
        const status = await this.getSyncStatus();
        this.updateStatusIndicator(status);
        this.updateAuthBanner(status);
      }
      const cached = await this.storage.getCachedQuota();
      if (cached && cached.quota) {
        this._applyPopupQuota(cached.quota);
      } else {
        this.elements.quotaSection.style.display = 'none';
      }
    }
  }

  async getSyncStatus() {
    try {
      const response = await this.sendToBackground({ type: 'GET_SYNC_STATUS' });
      return response.success ? response.status : {};
    } catch (error) {
      if (!isBackgroundUnavailableError(error)) {
        logger.warn('Failed to get sync status from background, falling back to local storage:', error);
      }
      return this.localSyncStatus();
    }
  }

  /** Sync status from storage alone, for when the background is asleep. */
  async localSyncStatus() {
    const config = await this.storage.getConfig();
    const syncState = await this.storage.getSyncState();
    const queuedEvents = await this.storage.getQueuedEvents();
    const snapshot = await this.storage.getTabSnapshot();
    return {
      configured: !!(config.serverUrl && config.deviceToken),
      lastSyncTime: syncState?.lastSyncTime || null,
      isSyncing: false,
      queuedEvents: queuedEvents?.length || 0,
      backoffMs: null,
      tabStats: { syncableTabs: snapshot?.length || 0 },
      lastSyncResult: syncState?.lastSyncResult || null,
      serverUrl: config.serverUrl || null,
      online: typeof navigator !== 'undefined' ? navigator.onLine : true,
      serverReachable: syncState?.serverReachable,
      lastHeartbeatAt: syncState?.lastHeartbeatAt || null,
      lastServerError: syncState?.lastServerError || null,
      authState: syncState?.authState || null,
      lastAuthFailureAt: syncState?.lastAuthFailureAt || null,
      rateLimitedForMs: Math.max(0, (syncState?.rateLimitedUntil || 0) - Date.now()),
      serverEpochSupported: syncState?.serverEpochSupported !== false
    };
  }

  async performManualSync() {
    const config = await this.storage.getConfig();
    // Manual sync runs even when automatic sync is disabled.
    const parts = ['tabs'];
    if (config.bookmarkSyncEnabled !== false) parts.push('bookmarks');
    if (config.historySyncEnabled !== false) parts.push('history');
    const label = parts.length > 0 ? `Syncing ${parts.join(', ')}...` : 'Syncing...';
    this.showLoading(label);
    try {
      const response = await this.sendToBackground({ type: 'MANUAL_SYNC' });
      if (response.success) {
        await this.updateUI();
        this.hideLoading();
        const r = response.result || {};
        if (r.rateLimited) {
          const secs = Math.ceil((r.retryAfterMs || 0) / 1000);
          this.showError(`Server is rate limiting this device. Sync resumes automatically in ${secs}s.`);
          return;
        }
        if (r.error) {
          this.showError('Sync failed: ' + r.error);
          return;
        }
        if (r.skipped) {
          this.showError(r.disabled
            ? 'Sync is disabled in Settings.'
            : 'Sync already in progress; try again in a moment.');
          return;
        }
        if (r.bookmarksSynced === false) {
          this.showError('Tabs synced, but bookmark sync failed. See Settings for details.');
          return;
        }
        this.showSuccessToast('Sync complete');
        return;
      }
      this.hideLoading();
      this.showError('Sync failed: ' + (response.error || 'Unknown error'));
    } catch (error) {
      if (!isBackgroundUnavailableError(error)) {
        logger.warn('Background sync failed, attempting direct sync:', error);
      }
      try {
        const result = await this.performDirectSync();
        this.shouldPingHeartbeat = true;
        await this.updateUI();
        this.hideLoading();
        this.showSuccessToast(`Sync complete: ${result.snapshotCount} tabs`);
      } catch (directError) {
        this.hideLoading();
        const cfg = await this.storage.getConfig();
        let authState = MySyncPolicy.classifyAuthError(directError, cfg);
        if (authState && directError.attemptedToken && cfg.deviceToken &&
            directError.attemptedToken !== cfg.deviceToken) {
          authState = null;
          directError.message =
            'Pairing changed during sync; press Sync again.';
        }
        if (authState) {
          await MySyncPolicy.persistAuthFailure(this.storage, authState, {
            attemptedToken: directError.attemptedToken || cfg.deviceToken
          });
        } else {
          if (directError.statusCode || directError.status) {
            await MySyncPolicy.noteServerSuccess(this.storage);
            await this.storage.setSyncState({ lastServerError: directError.message });
          } else {
            await MySyncPolicy.noteServerFailure(
              this.storage, directError.message, { immediate: true });
          }
        }
        await this.updateUI();
        this.showError('Sync failed: ' + (authState
          ? MySyncPolicy.authStateMessage(authState)
          : directError.message));
      }
    }
  }

  async performDirectSync() {
    const config = await this.storage.getConfig();
    if (!config.serverUrl || !config.deviceToken) {
      throw new Error('Not configured');
    }
    this.apiClient.configure(config.serverUrl, config.deviceToken);
    try {
      // Manual sync: force one heal attempt for an expired token.
      await MySyncPolicy.refreshTokenIfNeeded(this.storage, this.apiClient, {
        forceHeal: true
      });
    } catch (e) {
      logger.warn('Device token refresh failed; continuing with current token:', e);
    }
    const syncState = await this.storage.getSyncState();
    let lastServerVersion = syncState?.lastServerVersion || 0;
    const tabs = await this.captureLocalSnapshot();
    await this.storage.setTabSnapshot(tabs);
    // Upload even when empty (explicit allow_empty): closing every syncable
    // tab must clear this device's live tabs on the server.
    const snapshotResponse = await this.apiClient.uploadSnapshot({
      version: Date.now(),
      tabs,
      allowEmpty: tabs.length === 0
    });
    const snapshotVersion = snapshotResponse?.server_version || snapshotResponse?.serverVersion;
    if (typeof snapshotVersion === 'number' && snapshotVersion > lastServerVersion) {
      lastServerVersion = snapshotVersion;
    }
    const existingRemote = (await this.storage.getRemoteTabs()) || [];
    const hasRemoteCache = existingRemote.length > 0;
    const sincePull = hasRemoteCache && lastServerVersion > 0 ? lastServerVersion : 0;
    const remoteTabsResponse = await this.apiClient.getCurrentTabs(sincePull);
    if (remoteTabsResponse?.devices) {
      await this.mergeRemoteTabs(remoteTabsResponse.devices, sincePull);
      const maxVersion = this.getMaxVersion(remoteTabsResponse.devices, lastServerVersion);
      if (maxVersion > lastServerVersion) {
        lastServerVersion = maxVersion;
      }
    }
    await this.storage.setSyncState({
      lastSyncTime: new Date().toISOString(),
      lastSyncResult: {
        snapshotSynced: true,
        snapshotCount: tabs.length,
        quotaStatus: snapshotResponse?.quotaStatus || null
      },
      lastServerVersion,
      serverReachable: true,
      consecutiveServerFailures: 0,
      firstServerFailureAt: null,
      lastHeartbeatAt: new Date().toISOString(),
      lastServerError: null,
      authState: null,
      lastAuthFailureAt: null
    });
    return { snapshotCount: tabs.length };
  }

  async captureLocalSnapshot() {
    const windows = await ext.windows.getAll({ populate: true });
    const tabs = [];
    for (const window of windows) {
      if (window.incognito) continue;
      for (const tab of window.tabs) {
        if (!tab.incognito && !this.isRestrictedUrl(tab.url)) {
          tabs.push({
            tabId: tab.id,
            url: tab.url,
            title: tab.title || '',
            faviconUrl: MySyncPolicy.sanitizeFaviconUrl(tab.favIconUrl || ''),
            windowId: tab.windowId,
            pinned: tab.pinned,
            discarded: tab.discarded,
            lastActiveAt: new Date().toISOString()
          });
        }
      }
    }
    return tabs;
  }

  isRestrictedUrl(url) {
    // Shared allowlist (http/https only); see shared/policy.js.
    return MySyncPolicy.isRestrictedUrl(url);
  }

  async testServerHealth() {
    const config = await this.storage.getConfig();
    if (!config.serverUrl) {
      this.showError('Server URL not configured');
      return;
    }
    this.showLoading('Testing server...');
    try {
      this.shouldPingHeartbeat = true;
      const r = await this.sendToBackground({ type: 'PING_HEARTBEAT' });
      this.hideLoading();
      if (r?.success && r.status) {
        this.presentHealthStatus(r.status, r.health || null);
      } else {
        this.showError('Health check did not return status');
      }
    } catch (error) {
      if (!isBackgroundUnavailableError(error)) {
        this.hideLoading();
        this.showError('Health check failed: ' + error.message);
        return;
      }
      // Background event page stayed asleep through the retries. That
      // says nothing about the server — check it directly from here
      // (healthz + authed call, healing an expired token once) and let
      // that verdict replace any stale "unreachable" state.
      let direct = null;
      try {
        direct = await this.runLocalServerProbe();
      } catch (probeError) {
        logger.warn('Direct health check failed:', probeError);
      }
      this.hideLoading();
      if (!direct || direct.skipped) {
        this.showError('Extension background is restarting — try again in a moment.');
        return;
      }
      const status = await this.localSyncStatus();
      this.presentHealthStatus(status, direct);
    }
  }

  presentHealthStatus(status, direct = null) {
    this.updateStatusIndicator(status);
    this.updateAuthBanner(status);
    const authState = status.authState || direct?.authState;
    if (authState) {
      this.showError(MySyncPolicy.authStateMessage(authState));
    } else if (status.serverReachable === false || direct?.reachable === false) {
      this.showError(direct?.error || status.lastServerError || 'Server unreachable');
    } else if (direct && !direct.ok && direct.error) {
      this.showError(direct.error);
    } else {
      this.showSuccessToast('Server is reachable and this device is paired');
    }
  }

  async refreshRemoteTabs() {
    this.elements.refreshBtn.style.animation = 'spin 1s linear infinite';
    this.showLoading('Pulling latest…');
    try {
      const response = await this.sendToBackground({ type: 'REFRESH_FROM_SERVER' });
      this.shouldPingHeartbeat = true;
      if (response?.success && !response.result?.error && !response.result?.skipped) {
        await this.updateRemoteDevices();
        this.showSuccessToast('List updated from server');
      } else if (response?.success) {
        this.showError(response.result?.error
          ? 'Refresh failed: ' + response.result.error
          : 'Sync already in progress; list may be stale.');
      } else {
        this.showError(response?.error || 'Refresh failed');
      }
    } catch (e) {
      if (!isBackgroundUnavailableError(e)) {
        this.showError('Refresh failed: ' + (e?.message || String(e)));
      } else {
        // Background stayed asleep: pull directly instead of blaming
        // the server for a local wake-up failure.
        try {
          await this.performDirectSync();
          this.shouldPingHeartbeat = true;
          await this.updateRemoteDevices();
          const status = await this.localSyncStatus();
          this.updateStatusIndicator(status);
          this.updateAuthBanner(status);
          this.showSuccessToast('List updated from server');
        } catch (directError) {
          const cfg = await this.storage.getConfig();
          const authState = MySyncPolicy.classifyAuthError(directError, cfg);
          if (authState) {
            await MySyncPolicy.persistAuthFailure(this.storage, authState, {
              attemptedToken: directError.attemptedToken || cfg.deviceToken
            });
            const status = await this.localSyncStatus();
            this.updateStatusIndicator(status);
            this.updateAuthBanner(status);
            this.showError(MySyncPolicy.authStateMessage(authState));
          } else {
            if (directError.statusCode || directError.status) {
              await MySyncPolicy.noteServerSuccess(this.storage);
              await this.storage.setSyncState({ lastServerError: directError.message });
            } else {
              await MySyncPolicy.noteServerFailure(
                this.storage, directError.message, { immediate: true });
            }
            const status = await this.localSyncStatus();
            this.updateStatusIndicator(status);
            this.showError('Refresh failed: ' + directError.message);
          }
        }
      }
    } finally {
      this.hideLoading();
      this.elements.refreshBtn.style.animation = '';
    }
  }

  async openTab(url) {
    if (!MySyncPolicy.isOpenableUrl(url)) {
      // javascript:/data:/file:/extension URLs from synced data stay inert.
      this.showError('This link type cannot be opened from MySync.');
      return;
    }
    try {
      await ext.tabs.create({ url, active: true });
      window.close();
    } catch (error) {
      logger.error('Failed to open tab:', error);
      this.showError('Failed to open tab: ' + error.message);
    }
  }

  openOptions() {
    ext.runtime.openOptionsPage();
    window.close();
  }

  showHomeView() {
    this.elements.homeView.style.display = 'block';
    this.elements.historyView.style.display = 'none';
    this.elements.homeLink?.classList.add('active');
    this.elements.historyLink.classList.remove('active');
  }

  async showHistoryView() {
    this.elements.homeView.style.display = 'none';
    this.elements.historyView.style.display = 'block';
    this.elements.homeLink?.classList.remove('active');
    this.elements.historyLink.classList.add('active');
    await this.loadHistoryTimeline();
  }

  async loadHistoryTimeline() {
    const timeline = this.elements.historyTimeline;
    timeline.innerHTML = '<div class="loading-message">Loading history…</div>';

    try {
      const response = await this.sendToBackground({ type: 'GET_UNIFIED_HISTORY' });
      if (response?.success && response.items?.length > 0) {
        this._historyItems = response.items;
        this.renderHistoryTimeline(response.items, timeline);
        return;
      }
    } catch (e) {
      logger.warn('GET_UNIFIED_HISTORY failed, falling back to storage:', e);
    }

    // Fallback: read from storage directly
    const items = await this.storage.getUnifiedHistory();
    this._historyItems = items;
    if (!items?.length) {
      timeline.innerHTML = '<div class="empty-message">No history yet. Browse some pages and sync to see your unified timeline.</div>';
      return;
    }
    this.renderHistoryTimeline(items, timeline);
  }

  renderHistoryTimeline(items, container) {
    container.innerHTML = '';
    const searchTerm = this.elements.historySearch?.value.trim().toLowerCase() || '';
    const filtered = searchTerm
      ? items.filter((item) => {
          const haystack = `${item.title || ''} ${item.url || ''}`.toLowerCase();
          return haystack.includes(searchTerm);
        })
      : items;

    if (filtered.length === 0) {
      container.innerHTML = '<div class="empty-message">No matching history items.</div>';
      return;
    }

    // Group by date
    const groups = new Map();
    for (const item of filtered) {
      const ts = item.occurred_at || item.occurredAt;
      const date = ts ? new Date(ts) : new Date();
      const dayKey = date.toLocaleDateString(undefined, { weekday: 'long', year: 'numeric', month: 'short', day: 'numeric' });
      if (!groups.has(dayKey)) groups.set(dayKey, []);
      groups.get(dayKey).push({ ...item, _date: date });
    }

    for (const [dayLabel, dayItems] of groups) {
      const header = document.createElement('div');
      header.className = 'history-date-header';
      header.textContent = dayLabel;
      container.appendChild(header);

      for (const item of dayItems) {
        container.appendChild(this.createHistoryItem(item));
      }
    }
  }

  createHistoryItem(item) {
    const div = document.createElement('div');
    div.className = 'history-item';

    const favicon = document.createElement('img');
    favicon.className = 'tab-favicon';
    favicon.alt = '';
    if (typeof bindTabFaviconImg === 'function') {
      bindTabFaviconImg(favicon, item.favicon_url || item.faviconUrl, item.url);
    } else {
      favicon.src = MySyncPolicy.sanitizeFaviconUrl(item.favicon_url || item.faviconUrl || '');
    }
    div.appendChild(favicon);

    const info = document.createElement('div');
    info.className = 'history-item-info';

    const title = document.createElement('div');
    title.className = 'history-item-title';
    title.textContent = item.title || item.url || 'Untitled';
    title.title = item.title || '';

    const meta = document.createElement('div');
    meta.className = 'history-item-meta';

    const urlSpan = document.createElement('span');
    urlSpan.className = 'history-item-url';
    urlSpan.textContent = this.formatURL(item.url || '');
    urlSpan.title = item.url || '';
    meta.appendChild(urlSpan);

    const time = document.createElement('span');
    time.className = 'history-item-time';
    time.textContent = item._date
      ? item._date.toLocaleTimeString(undefined, { hour: '2-digit', minute: '2-digit' })
      : '';
    meta.appendChild(time);

    if (item.device_id || item.deviceId) {
      const badge = document.createElement('span');
      badge.className = 'history-device-badge';
      const did = item.device_id || item.deviceId || '';
      badge.textContent = did.length > 8 ? did.slice(-8) : did;
      badge.title = 'Originating device';
      meta.appendChild(badge);
    }

    info.appendChild(title);
    info.appendChild(meta);
    div.appendChild(info);

    div.addEventListener('click', () => this.openTab(item.url));
    return div;
  }

  filterHistoryTimeline() {
    if (!this._historyItems?.length) return;
    this.renderHistoryTimeline(this._historyItems, this.elements.historyTimeline);
  }

  async injectIntoBrowserHistory() {
    const items = this._historyItems || await this.storage.getUnifiedHistory();
    if (!items?.length) {
      this.showError('No history items to inject.');
      return;
    }

    const confirmed = confirm(
      'Warning: Due to browser limitations, injected history will appear in your ' +
      'native browser history with today\'s date. This is useful for URL autocomplete. ' +
      'Do you want to proceed?'
    );
    if (!confirmed) return;

    this.showLoading('Injecting history…');
    let injected = 0;
    const seen = new Set();
    for (const item of items) {
      const url = item.url;
      if (!url || this.isRestrictedUrl(url) || seen.has(url)) continue;
      seen.add(url);
      try {
        await ext.history.addUrl({ url });
        injected++;
      } catch (e) {
        // skip failures (e.g. invalid URLs)
      }
    }
    this.hideLoading();
    this.showSuccessToast(`Injected ${injected} unique URLs into browser history`);
  }

  openHelp() {
    ext.tabs.create({ url: 'https://github.com/absonsnet/mysync', active: true });
    window.close();
  }

  showLoading(text = 'Loading...') {
    this.elements.loadingText.textContent = text;
    this.elements.loadingOverlay.style.display = 'flex';
  }

  hideLoading() {
    this.elements.loadingOverlay.style.display = 'none';
  }

  showError(message) {
    this.elements.errorMessage.textContent = message;
    this.elements.errorSection.style.display = 'block';
    this.elements.errorMessage.className = 'error-message';
    this.elements.toastSuccess.style.display = 'none';
    if (this.messageTimeout) {
      clearTimeout(this.messageTimeout);
    }
    this.messageTimeout = setTimeout(() => {
      this.elements.errorSection.style.display = 'none';
    }, 5000);
  }

  showSuccessToast(message, ms = 4000) {
    if (!this.elements.toastSuccess || !this.elements.toastSuccessText) {
      return;
    }
    this.elements.toastSuccessText.textContent = message;
    this.elements.toastSuccess.style.display = 'flex';
    if (this.elements.errorSection) {
      this.elements.errorSection.style.display = 'none';
    }
    if (this.toastTimeout) {
      clearTimeout(this.toastTimeout);
    }
    this.toastTimeout = setTimeout(() => {
      this.elements.toastSuccess.style.display = 'none';
    }, ms);
  }

  showNotification(message) {
    this.showSuccessToast(message, 4000);
  }

  startPeriodicRefresh() {
    this.refreshInterval = setInterval(() => {
      if (!document.hidden) {
        this.updateUI();
      }
    }, 30000);
  }

  stopPeriodicRefresh() {
    if (this.refreshInterval) {
      clearInterval(this.refreshInterval);
      this.refreshInterval = null;
    }
  }

  formatRelativeTime(date) {
    const now = Date.now();
    const diff = now - date.getTime();
    const minutes = Math.floor(diff / 60000);
    const hours = Math.floor(diff / 3600000);
    const days = Math.floor(diff / 86400000);
    if (days > 0) return `${days}d ago`;
    if (hours > 0) return `${hours}h ago`;
    if (minutes > 0) return `${minutes}m ago`;
    return 'Just now';
  }

  formatURL(url) {
    try {
      const parsed = new URL(url);
      return parsed.hostname + parsed.pathname;
    } catch (error) {
      return url;
    }
  }

  getBrowserColor(browser) {
    const colors = { chrome: '#4285f4', firefox: '#ff7139', edge: '#0078d4', safari: '#006cff' };
    return colors[browser] || '#666666';
  }

  getMaxVersion(devices, fallback) {
    return (devices || []).reduce((current, device) => {
      const version = typeof device.version === 'number' ? device.version : 0;
      return Math.max(current, version);
    }, fallback || 0);
  }

  async mergeRemoteTabs(incomingDevices, sinceVersion) {
    const existing = await this.storage.getRemoteTabs();
    const merged = MySyncPolicy.mergeRemoteDevices(
      existing,
      incomingDevices,
      sinceVersion
    );
    await this.storage.setRemoteTabs(merged);
  }

  cleanup() {
    this.stopPeriodicRefresh();
  }
}

document.addEventListener('DOMContentLoaded', async () => {
  const popup = new PopupController();
  await popup.initialize();
  window.addEventListener('beforeunload', () => {
    popup.cleanup();
  });
});

window.addEventListener('unload', () => {
  logger.log('Popup closed');
});

// Exposed for unit tests (popup wake-up retries / direct fallback).
if (typeof globalThis !== 'undefined') {
  globalThis.MySyncPopup = {
    PopupController,
    isBackgroundUnavailableError,
    sendMessageToBackground,
    BACKGROUND_RETRY_DELAYS_MS
  };
}
