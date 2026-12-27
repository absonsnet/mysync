/**
 * @jest-environment jsdom
 */

// Firefox for Android has NO windows API (browser.windows is undefined)
// and suspends the background aggressively. Unguarded windows access used
// to (a) throw in setupEventListeners before the alarm/message listeners
// registered, so periodic sync alarms fired into the void, and (b) throw
// in snapshot capture, so every sync died before uploading current tabs.
// Other devices then showed mobile tabs that were days old.

require('../shared/api-client.js');
require('../shared/storage.js');
require('../src/background/sync-manager.js');
require('../src/background/tab-manager.js');
require('../src/background/bookmark-manager.js');

const policy = global.MySyncPolicy;
const TabManager = global.TabManager;

const androidTabs = [
  { id: 1, url: 'https://example.com/a', title: 'A', windowId: 1 },
  { id: 2, url: 'https://example.com/b', title: 'B', windowId: 1 },
  { id: 3, url: 'https://example.com/private', title: 'P', incognito: true },
  { id: 4, url: 'about:home', title: 'Home' }
];

describe('snapshot capture without the windows API (Firefox Android)', () => {
  test('captureOpenTabSnapshot falls back to tabs.query', async () => {
    const extApi = { tabs: { query: jest.fn(async () => androidTabs) } };
    const snapshot = await policy.captureOpenTabSnapshot(extApi);
    expect(extApi.tabs.query).toHaveBeenCalledWith({});
    expect(snapshot.map((t) => t.url)).toEqual([
      'https://example.com/a',
      'https://example.com/b'
    ]);
  });

  test('desktop path still enumerates windows and honours incognito windows', async () => {
    const extApi = {
      windows: {
        getAll: jest.fn(async () => [
          { incognito: false, tabs: [androidTabs[0]] },
          { incognito: true, tabs: [{ id: 9, url: 'https://example.com/x' }] }
        ])
      },
      tabs: { query: jest.fn(async () => []) }
    };
    const snapshot = await policy.captureOpenTabSnapshot(extApi);
    expect(snapshot.map((t) => t.url)).toEqual(['https://example.com/a']);
    expect(extApi.tabs.query).not.toHaveBeenCalled();
  });

  test('TabManager.captureCurrentSnapshot works with browser.windows undefined', async () => {
    const savedWindows = global.browser.windows;
    delete global.browser.windows;
    global.browser.tabs.query.mockResolvedValue(androidTabs);
    try {
      const storage = {
        setTabSnapshot: jest.fn(async () => {}),
        getQueuedEvents: jest.fn(async () => []),
        get: jest.fn(async () => null),
        set: jest.fn(async () => {})
      };
      const manager = new TabManager({ storage, apiClient: {} });
      const snapshot = await manager.captureCurrentSnapshot();
      expect(snapshot).toHaveLength(2);
      expect(storage.setTabSnapshot).toHaveBeenCalledWith(snapshot);
      const stats = await manager.getTabStats();
      expect(stats.totalTabs).toBe(4);
      expect(stats.syncableTabs).toBe(2);
    } finally {
      global.browser.windows = savedWindows;
    }
  });
});

describe('background listener setup without the windows API', () => {
  test('alarm and message listeners still register on Android', async () => {
    const savedWindows = global.browser.windows;
    delete global.browser.windows;
    try {
      jest.isolateModules(() => {
        require('../src/background/background.js');
      });
      const svc = global.backgroundService || null;
      // background.js keeps its instance module-local; construct via the
      // exported class instead (same code path setupEventListeners runs).
      const { BackgroundService } = require('../src/background/background.js');
      const service = svc || new BackgroundService();
      service.setupEventListeners();
      expect(global.browser.alarms.onAlarm.addListener).toHaveBeenCalled();
      expect(global.browser.runtime.onMessage.addListener).toHaveBeenCalled();
      expect(global.browser.tabs.onCreated.addListener).toHaveBeenCalled();
    } finally {
      global.browser.windows = savedWindows;
    }
  });
});

describe('alarm scheduling survives background restarts', () => {
  const { BackgroundService } = require('../src/background/background.js');

  function makeService() {
    const service = new BackgroundService();
    service.storage = {
      getConfig: jest.fn(async () => ({
        serverUrl: 'https://mysync.example.com',
        deviceToken: 'token',
        syncEnabled: true,
        syncInterval: 300000
      })),
      getSyncState: jest.fn(async () => ({
        lastSyncTime: new Date(Date.now() - 2 * 24 * 3600 * 1000).toISOString()
      }))
    };
    return service;
  }

  test('existing periodicSync alarm is kept, not postponed', async () => {
    const service = makeService();
    global.browser.alarms.get.mockResolvedValue({
      name: 'periodicSync', periodInMinutes: 5, scheduledTime: Date.now() + 60000
    });
    global.browser.alarms.create.mockClear();
    global.browser.alarms.clear.mockClear();
    await service.updateSyncSchedule();
    expect(global.browser.alarms.create).not.toHaveBeenCalled();
    expect(global.browser.alarms.clear).not.toHaveBeenCalled();
  });

  test('missing alarm is created; changed period replaces it', async () => {
    const service = makeService();
    global.browser.alarms.get.mockResolvedValue(undefined);
    global.browser.alarms.create.mockClear();
    await service.updateSyncSchedule();
    expect(global.browser.alarms.create).toHaveBeenCalledWith('periodicSync', {
      delayInMinutes: 5, periodInMinutes: 5
    });

    global.browser.alarms.get.mockResolvedValue({
      name: 'periodicSync', periodInMinutes: 1
    });
    global.browser.alarms.create.mockClear();
    await service.updateSyncSchedule();
    expect(global.browser.alarms.create).toHaveBeenCalledWith('periodicSync', {
      delayInMinutes: 5, periodInMinutes: 5
    });
  });

  test('isSyncDue is true when last successful sync is days old', async () => {
    const service = makeService();
    service.syncManager.lastSyncTime = null;
    await expect(service.isSyncDue({ syncInterval: 300000 })).resolves.toBe(true);
  });
});
