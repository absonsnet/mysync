/**
 * @jest-environment jsdom
 */

// After "Delete all synced data on server" every device shows 0 tabs
// (expected), but the next sync from a device must re-upload its live
// tabs. Two loose chains broke that:
//  1. A device that learned of the purge via the bookmark pull/409 path
//     only reset STORAGE (BookmarkManager._learnPurge); the sync
//     manager's in-memory snapshot signature survived, so automatic
//     syncs with unchanged tabs skipped the snapshot upload forever.
//  2. doSync was all-or-nothing: a queued-events failure aborted the
//     sync before the snapshot step, so tabs never uploaded.

require('../shared/policy.js');
require('../shared/api-client.js');
require('../shared/storage.js');
require('../src/background/sync-manager.js');

const MOBILE_TABS = [
  { tabId: 1, url: 'https://example.com/a', title: 'A', windowId: 1 },
  { tabId: 2, url: 'https://example.com/b', title: 'B', windowId: 1 }
];

async function pairedStorage() {
  const storage = new global.StorageManager();
  await storage.setConfig({
    serverUrl: 'https://sync.example.com',
    deviceToken: 'tok',
    deviceId: 'mobile-1',
    email: 'user@example.com',
    tokenExpiresAt: new Date(Date.now() + 10 * 365 * 24 * 3600 * 1000).toISOString(),
    historySyncEnabled: true
  });
  await storage.set('serverEpoch', 'epoch-1');
  return storage;
}

function makeManager(storage, apiClient, tabManagerOverrides = {}) {
  const tabManager = {
    getQueuedEvents: jest.fn(async () => []),
    captureCurrentSnapshot: jest.fn(async () => MOBILE_TABS.map((t) => ({ ...t }))),
    removeUploadedEvents: jest.fn(async () => 0),
    ...tabManagerOverrides
  };
  const manager = new global.SyncManager({
    storage,
    apiClient,
    tabManager,
    updateIconBadge: jest.fn(async () => {}),
    onTokenRefreshed: jest.fn()
  });
  return { manager, tabManager };
}

function okApi(overrides = {}) {
  return {
    configure: jest.fn(),
    rateLimitRemainingMs: () => 0,
    observedServerEpoch: 'epoch-1',
    uploadEvents: jest.fn(async () => ({ acknowledged: true, appliedCount: 1, serverVersion: 11 })),
    uploadSnapshot: jest.fn(async () => ({ server_version: 12 })),
    getCurrentTabs: jest.fn(async () => ({ devices: [], server_version: 12 })),
    getHistory: jest.fn(async () => ({ items: [] })),
    ...overrides
  };
}

beforeEach(() => {
  global.resetMockExtension();
  jest.clearAllMocks();
  global.resetMockExtension();
});

describe('tab snapshot upload after purge/reset', () => {
  test('purge reset records a pending snapshot upload', async () => {
    const storage = await pairedStorage();
    await storage.resetDerivedState({
      clearPairing: false,
      bookmarkBaseline: 'empty-server',
      bookmarkVersion: 8,
      purgedVersion: 8,
      historyImport: 'mark-current'
    });
    const state = await storage.getSyncState();
    expect(state.snapshotUploadPending).toBe(true);
    expect(state.lastServerVersion).toBe(0);
  });

  test('automatic sync after storage-only purge reset uploads despite unchanged signature', async () => {
    const storage = await pairedStorage();
    const api = okApi();
    const { manager } = makeManager(storage, api);
    // Tabs uploaded before the purge; signature remembered in memory.
    manager._lastSnapshotSignature = manager.computeSnapshotSignature(MOBILE_TABS);
    manager.lastServerVersion = 10;

    // Device learns of the purge through the bookmark path: storage-only
    // reset, in-memory sync state untouched.
    await storage.resetDerivedState({
      clearPairing: false,
      bookmarkBaseline: 'empty-server',
      bookmarkVersion: 8,
      purgedVersion: 8,
      historyImport: 'mark-current'
    });

    const result = await manager.performSync();
    expect(api.uploadSnapshot).toHaveBeenCalledTimes(1);
    expect(api.uploadSnapshot.mock.calls[0][0].tabs).toHaveLength(2);
    expect(result.snapshotSynced).toBe(true);
    expect(result.snapshotCount).toBe(2);
    expect(result.error).toBeUndefined();
    // Pending flag cleared only after the upload landed.
    expect((await storage.getSyncState()).snapshotUploadPending).toBe(false);
    manager.stopTimers();
  });

  test('failed snapshot upload keeps the pending flag for the next sync', async () => {
    const storage = await pairedStorage();
    await storage.resetDerivedState({
      clearPairing: false,
      bookmarkBaseline: 'empty-server',
      bookmarkVersion: 8,
      purgedVersion: 8,
      historyImport: 'mark-current'
    });
    const api = okApi({
      uploadSnapshot: jest.fn(async () => { throw new Error('Network error: down'); })
    });
    const { manager } = makeManager(storage, api);
    const result = await manager.performSync();
    expect(result.snapshotSynced).toBe(false);
    expect(result.error).toMatch(/Network error/);
    expect((await storage.getSyncState()).snapshotUploadPending).toBe(true);
    manager.stopTimers();
  });

  test('snapshot 409 retry uses the server version from the conflict body', async () => {
    const storage = await pairedStorage();
    await storage.setSyncState({ snapshotUploadPending: true, lastServerVersion: 99 });
    const conflict = new Error('version_conflict');
    conflict.statusCode = 409;
    conflict.body = { error: 'version_conflict', server_version: 12, base_version: 99 };
    const api = okApi({
      uploadSnapshot: jest.fn()
        .mockRejectedValueOnce(conflict)
        .mockResolvedValueOnce({ server_version: 13 }),
      // Incremental pull from the stale cursor returns nothing; the
      // retry must not guess the base from device versions.
      getCurrentTabs: jest.fn(async () => ({ devices: [], server_version: 12 }))
    });
    const { manager } = makeManager(storage, api);
    manager.lastServerVersion = 99;
    const result = await manager.performSync();
    expect(api.uploadSnapshot).toHaveBeenCalledTimes(2);
    expect(api.uploadSnapshot.mock.calls[1][0].baseVersion).toBe(12);
    expect(result.snapshotSynced).toBe(true);
    manager.stopTimers();
  });
});

describe('sync partial-failure isolation', () => {
  test('queued-events failure does not block snapshot, remote or history', async () => {
    const storage = await pairedStorage();
    const api = okApi({
      uploadEvents: jest.fn(async () => { throw new Error('events boom'); })
    });
    const { manager } = makeManager(storage, api, {
      getQueuedEvents: jest.fn(async () => [
        { eventType: 'update', url: 'https://example.com/a', tabCorrelationId: 'x' }
      ])
    });
    const result = await manager.performSync({ full: true, manual: true });
    expect(api.uploadSnapshot).toHaveBeenCalledTimes(1);
    expect(api.getCurrentTabs).toHaveBeenCalled();
    expect(api.getHistory).toHaveBeenCalled();
    expect(result.snapshotSynced).toBe(true);
    expect(result.snapshotCount).toBe(2);
    expect(result.partial).toBe(true);
    expect(result.errors.events).toMatch(/events boom/);
    expect(result.error).toMatch(/events boom/);
    const state = await storage.getSyncState();
    expect(state.lastSyncResult.snapshotSynced).toBe(true);
    expect(state.lastServerError).toMatch(/events boom/);
    manager.stopTimers();
  });

  test('snapshot failure does not block remote tabs or history', async () => {
    const storage = await pairedStorage();
    const api = okApi({
      uploadSnapshot: jest.fn(async () => { throw new Error('snapshot boom'); })
    });
    const { manager } = makeManager(storage, api);
    const result = await manager.performSync({ full: true, manual: true });
    expect(api.getCurrentTabs).toHaveBeenCalled();
    expect(api.getHistory).toHaveBeenCalled();
    expect(result.snapshotSynced).toBe(false);
    expect(result.errors.snapshot).toMatch(/snapshot boom/);
    expect(result.error).toMatch(/snapshot boom/);
    manager.stopTimers();
  });

  test('remote/history failures are recorded but do not fail a good upload', async () => {
    const storage = await pairedStorage();
    const api = okApi({
      getCurrentTabs: jest.fn(async () => { throw new Error('remote boom'); }),
      getHistory: jest.fn(async () => { throw new Error('history boom'); })
    });
    const { manager } = makeManager(storage, api);
    const result = await manager.performSync({ full: true, manual: true });
    expect(result.snapshotSynced).toBe(true);
    expect(result.error).toBeUndefined();
    expect(result.errors.remote).toMatch(/remote boom/);
    expect(result.errors.history).toMatch(/history boom/);
    const state = await storage.getSyncState();
    expect(state.lastSyncResult.errors.remote).toMatch(/remote boom/);
    expect(state.authState).toBeNull();
    manager.stopTimers();
  });

  test('realtime-forced sync bypasses the remote-pull throttle', async () => {
    const storage = await pairedStorage();
    const api = okApi();
    const { manager } = makeManager(storage, api);
    manager._lastSnapshotSignature = manager.computeSnapshotSignature(MOBILE_TABS);
    manager._lastRemoteTabsAt = Date.now();
    const result = await manager.performSync({ forceRemote: true });
    expect(api.getCurrentTabs).toHaveBeenCalled();
    expect(result.error).toBeUndefined();
    manager.stopTimers();
  });
});
