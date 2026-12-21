/**
 * @jest-environment jsdom
 */

// StorageManager against the in-memory storage.local from tests/setup.js:
// config merge + pairing guard, the shared resetDerivedState, and the
// export/import validation that guards a full-storage replacement.
require('../shared/policy.js');
require('../shared/storage.js');

const StorageManager = global.StorageManager;

let storage;

beforeEach(() => {
  resetMockExtension();
  storage = new StorageManager();
});

async function seedAll() {
  await browser.storage.local.set({
    config: {
      serverUrl: 'https://sync.example.com',
      deviceToken: 'secret-token',
      deviceId: 'device-1',
      tokenExpiresAt: '2030-01-01T00:00:00.000Z',
      email: 'user@example.com',
      theme: 'dark',
      syncInterval: 60000
    },
    queuedEvents: [{ eventType: 'update', url: 'https://a.example/' }],
    bookmarkIdMaps: { nativeToUUID: { 10: 'uuid-a' }, uuidToNative: { 'uuid-a': '10' }, slotOverride: {} },
    bookmarkTrash: [{ deletedAt: Date.now(), items: [{ title: 'A', url: 'https://a.example/' }] }],
    bookmarkSyncState: {
      lastServerVersion: 42,
      localDirty: true,
      lastSyncedAt: 123,
      lastError: 'version_conflict',
      lastServerNodes: [{ id: 'uuid-a' }],
      pendingConflict: { server_version: 42, nodes: [] }
    },
    historyEventsCache: { items: [{ url: 'https://a.example/' }], updatedAt: 123 },
    tabSnapshot: [{ url: 'https://a.example/' }],
    tabCache: { 1: { url: 'https://a.example/' } },
    remoteTabs: [{ device_id: 'other', tabs: [{ url: 'https://b.example/' }] }],
    remoteTabsUpdated: 123,
    serverEpoch: 'epoch-1',
    cachedQuotaResponse: { quota: {}, updatedAt: 123 },
    cachedDevicesList: { devices: [], updatedAt: 123 },
    browserHistoryImported: true,
    'browserHistoryImported:https://sync.example.com|user@example.com': true,
    'browserHistoryImported:https://other.example.com|someone@example.com': true,
    preferences: { theme: 'dark' }
  });
}

describe('setConfig merge', () => {
  test('a single-key update preserves every other key', async () => {
    await seedAll();
    const next = await storage.setConfig({ theme: 'light' });
    expect(next).toMatchObject({
      serverUrl: 'https://sync.example.com',
      deviceToken: 'secret-token',
      deviceId: 'device-1',
      email: 'user@example.com',
      theme: 'light',
      syncInterval: 60000
    });
    const stored = await storage.getConfig();
    expect(stored.deviceToken).toBe('secret-token');
    expect(stored.theme).toBe('light');
  });

  test('defaults fill in missing keys, sync interval default is 5 minutes', async () => {
    const config = await storage.getConfig();
    expect(config.syncInterval).toBe(300000);
    expect(config.bookmarkConflictAction).toBe('auto_merge');
    expect(config.syncEnabled).toBe(true);
  });

  test('changing the server without a fresh token clears the pairing', async () => {
    await seedAll();
    const next = await storage.setConfig({ serverUrl: 'https://evil.example.com/' });
    expect(next.serverUrl).toBe('https://evil.example.com');
    expect(next.deviceToken).toBe('');
    expect(next.deviceId).toBe('');
    expect(next.tokenExpiresAt).toBe('');
    // Unrelated settings survive the pairing clear.
    expect(next.email).toBe('user@example.com');
    expect(next.theme).toBe('dark');
  });

  test('changing the email without a fresh token clears the pairing', async () => {
    await seedAll();
    const next = await storage.setConfig({ email: 'other@example.com' });
    expect(next.deviceToken).toBe('');
    expect(next.serverUrl).toBe('https://sync.example.com');
  });

  test('a fresh token in the same write keeps the new pairing', async () => {
    await seedAll();
    const next = await storage.setConfig({
      serverUrl: 'https://new.example.com',
      email: 'new@example.com',
      deviceToken: 'fresh-token',
      deviceId: 'device-2'
    });
    expect(next.deviceToken).toBe('fresh-token');
    expect(next.deviceId).toBe('device-2');
    // The old token's expiry must not stick to the new token.
    expect(next.tokenExpiresAt).toBe('');
  });
});

describe('resetDerivedState', () => {
  test('clears queued events, bookmark maps/trash/state, history and tab caches, import markers', async () => {
    await seedAll();
    await storage.resetDerivedState();
    const all = await browser.storage.local.get();
    for (const key of [
      'queuedEvents',
      'bookmarkIdMaps',
      'bookmarkTrash',
      'historyEventsCache',
      'tabSnapshot',
      'tabCache',
      'remoteTabs',
      'remoteTabsUpdated',
      'serverEpoch',
      'cachedQuotaResponse',
      'cachedDevicesList',
      'browserHistoryImported',
      'browserHistoryImported:https://sync.example.com|user@example.com',
      'browserHistoryImported:https://other.example.com|someone@example.com'
    ]) {
      expect(all).not.toHaveProperty(key);
    }
    const state = await storage.getBookmarkSyncState();
    expect(state).toMatchObject({
      lastServerVersion: 0,
      localDirty: false,
      lastServerNodes: null,
      pendingConflict: null,
      lastError: null
    });
    // Pairing and preferences are untouched by a plain reset.
    const config = await storage.getConfig();
    expect(config.deviceToken).toBe('secret-token');
    expect(config.serverUrl).toBe('https://sync.example.com');
    expect(all.preferences).toEqual({ theme: 'dark' });
  });

  test('clearPairing drops the token but keeps server, email and preferences', async () => {
    await seedAll();
    await storage.resetDerivedState({ clearPairing: true });
    const config = await storage.getConfig();
    expect(config.deviceToken).toBe('');
    expect(config.deviceId).toBe('');
    expect(config.tokenExpiresAt).toBe('');
    expect(config.serverUrl).toBe('https://sync.example.com');
    expect(config.email).toBe('user@example.com');
    expect(config.theme).toBe('dark');
    expect(config.syncInterval).toBe(60000);
    const all = await browser.storage.local.get();
    expect(all.preferences).toEqual({ theme: 'dark' });
    expect(all).not.toHaveProperty('queuedEvents');
  });

  test("bookmarkBaseline 'empty-server' records a synced-empty baseline", async () => {
    await seedAll();
    await storage.resetDerivedState({ bookmarkBaseline: 'empty-server' });
    const state = await storage.getBookmarkSyncState();
    expect(state.lastServerNodes).toEqual([]);
    expect(state.localDirty).toBe(false);
    expect(state.lastServerVersion).toBe(0);
    expect(typeof state.lastSyncedAt).toBe('number');
  });

  test("historyImport 'mark-current' keeps only the current account marked imported", async () => {
    await seedAll();
    await storage.resetDerivedState({ historyImport: 'mark-current' });
    const config = await storage.getConfig();
    expect(await storage.isBrowserHistoryImported(config)).toBe(true);
    const all = await browser.storage.local.get();
    expect(all['browserHistoryImported:https://sync.example.com|user@example.com']).toBe(true);
    expect(all).not.toHaveProperty('browserHistoryImported');
    expect(all).not.toHaveProperty(
      'browserHistoryImported:https://other.example.com|someone@example.com');
  });
});

describe('exportData', () => {
  test('excludes the device token and its expiry by default', async () => {
    await seedAll();
    await browser.storage.local.set({ __mysyncImportTemp: { junk: true } });
    const exported = await storage.exportData();
    expect(exported.version).toBe('1.0');
    expect(exported.includesDeviceToken).toBe(false);
    expect(exported.data.config).not.toHaveProperty('deviceToken');
    expect(exported.data.config).not.toHaveProperty('tokenExpiresAt');
    expect(exported.data.config).not.toHaveProperty('lastTokenRefreshAttemptAt');
    expect(exported.data.config.serverUrl).toBe('https://sync.example.com');
    expect(exported.data).not.toHaveProperty('__mysyncImportTemp');
    // The stored config itself is not mutated by exporting.
    expect((await storage.getConfig()).deviceToken).toBe('secret-token');
  });

  test('includes the token only with explicit opt-in', async () => {
    await seedAll();
    const exported = await storage.exportData({ includeToken: true });
    expect(exported.includesDeviceToken).toBe(true);
    expect(exported.data.config.deviceToken).toBe('secret-token');
  });
});

describe('validateImportData', () => {
  test('accepts a real export and returns a sanitized copy', async () => {
    await seedAll();
    const exported = await storage.exportData();
    const clean = storage.validateImportData(exported);
    expect(clean.config.serverUrl).toBe('https://sync.example.com');
    expect(clean.queuedEvents).toHaveLength(1);
    clean.config.serverUrl = 'https://mutated.example.com';
    expect(exported.data.config.serverUrl).toBe('https://sync.example.com');
  });

  test('normalizes the imported server URL', () => {
    const clean = storage.validateImportData({
      version: '1.0',
      data: { config: { serverUrl: 'https://sync.example.com///' } }
    });
    expect(clean.config.serverUrl).toBe('https://sync.example.com');
  });

  test.each([
    ['not an object', 'junk', /not a JSON object/],
    ['null', null, /not a JSON object/],
    ['wrong version', { version: '2.0', data: {} }, /Unsupported backup version/],
    ['missing version', { data: {} }, /Unsupported backup version/],
    ['missing data', { version: '1.0' }, /no data object/],
    ['data not an object', { version: '1.0', data: [] }, /no data object/],
    ['unknown key', { version: '1.0', data: { evil: {} } }, /unknown key: evil/],
    ['config wrong type', { version: '1.0', data: { config: [] } }, /config must be an object/],
    ['queuedEvents wrong type', { version: '1.0', data: { queuedEvents: {} } }, /queuedEvents must be an array/],
    ['number key wrong type', { version: '1.0', data: { remoteTabsUpdated: 'soon' } }, /remoteTabsUpdated must be a number/],
    ['string key wrong type', { version: '1.0', data: { serverEpoch: 7 } }, /serverEpoch must be a string/],
    ['import marker wrong type',
      { version: '1.0', data: { 'browserHistoryImported:https://x.example|a@b.c': 'yes' } },
      /must be a boolean/],
    ['config unknown key',
      { version: '1.0', data: { config: { backdoor: true } } },
      /config contains unknown key: backdoor/],
    ['config field wrong type',
      { version: '1.0', data: { config: { syncEnabled: 'yes' } } },
      /config\.syncEnabled must be a boolean/],
    ['config token wrong type',
      { version: '1.0', data: { config: { deviceToken: 123 } } },
      /config\.deviceToken must be a string/],
    ['config bad enum',
      { version: '1.0', data: { config: { bookmarkDeletePolicy: 'delete_everything' } } },
      /config\.bookmarkDeletePolicy has an unknown value/],
    ['config negative interval',
      { version: '1.0', data: { config: { syncInterval: -5 } } },
      /config\.syncInterval must be a non-negative number/],
    ['config non-http server',
      { version: '1.0', data: { config: { serverUrl: 'javascript:alert(1)' } } },
      /not an http\(s\) URL/]
  ])('rejects %s', (_name, payload, pattern) => {
    expect(() => storage.validateImportData(payload)).toThrow(pattern);
  });
});

describe('importData', () => {
  test('replaces storage contents, dropping keys absent from the backup', async () => {
    await seedAll();
    await storage.importData({
      version: '1.0',
      data: {
        config: { serverUrl: 'https://restored.example.com', email: 'r@example.com' },
        preferences: { theme: 'light' }
      }
    });
    const all = await browser.storage.local.get();
    expect(Object.keys(all).sort()).toEqual(['config', 'preferences']);
    expect(all.config.serverUrl).toBe('https://restored.example.com');
    expect(all).not.toHaveProperty('__mysyncImportTemp');
  });

  test('a rejected backup leaves existing storage untouched', async () => {
    await seedAll();
    await expect(storage.importData({ version: '1.0', data: { evil: 1 } }))
      .rejects.toThrow(/unknown key/);
    expect((await storage.getConfig()).deviceToken).toBe('secret-token');
    expect(await storage.getQueuedEvents()).toHaveLength(1);
  });
});
