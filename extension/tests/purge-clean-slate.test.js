/**
 * @jest-environment jsdom
 */

// Purge clean-slate semantics: after "Delete all synced data on server"
// the local tree stays in the browser but is DETACHED — manual sync,
// editing a pre-purge bookmark, or an offline device learning of the
// purge late must never re-upload it. Only bookmarks created/imported
// after the purge sync.
require('../shared/policy.js');
require('../shared/storage.js');
require('../src/background/bookmark-manager.js');

const BookmarkManager = global.BookmarkManager;
const StorageManager = global.StorageManager;

function fakeBookmarks() {
  const nodes = new Map();
  const roots = [
    { id: '1', parentId: '0', title: 'Bookmarks bar', index: 0 },
    { id: '2', parentId: '0', title: 'Other bookmarks', index: 1 },
    { id: '3', parentId: '0', title: 'Mobile bookmarks', index: 2 }
  ];
  for (const root of roots) nodes.set(root.id, { ...root });
  let seq = 1000;
  const childrenOf = (parentId) =>
    [...nodes.values()].filter((n) => n.parentId === parentId)
      .sort((a, b) => (a.index || 0) - (b.index || 0));
  const toTree = (node) => ({
    ...node,
    children: node.url ? undefined : childrenOf(node.id).map(toTree)
  });
  return {
    nodes,
    getTree: jest.fn(async () => [
      { id: '0', title: '', children: roots.map((r) => toTree(nodes.get(r.id))) }
    ]),
    get: jest.fn(async (id) => [{ ...nodes.get(String(id)) }]),
    getChildren: jest.fn(async (parentId) =>
      childrenOf(String(parentId)).map((n) => ({ ...n }))),
    getSubTree: jest.fn(async (id) => {
      const node = nodes.get(String(id));
      return node ? [toTree(node)] : [];
    }),
    create: jest.fn(async ({ parentId, index, title, url }) => {
      const id = String(++seq);
      const node = { id, parentId: String(parentId), title: title || '', url, index: index || 0 };
      nodes.set(id, node);
      return { ...node };
    }),
    update: jest.fn(async (id, updates) => {
      Object.assign(nodes.get(String(id)), updates);
      return { ...nodes.get(String(id)) };
    }),
    move: jest.fn(async (id, { parentId, index }) => {
      Object.assign(nodes.get(String(id)), { parentId: String(parentId), index: index || 0 });
      return { ...nodes.get(String(id)) };
    }),
    remove: jest.fn(async (id) => { nodes.delete(String(id)); }),
    removeTree: jest.fn(async (id) => {
      const drop = (nativeId) => {
        for (const child of childrenOf(nativeId)) drop(child.id);
        nodes.delete(nativeId);
      };
      drop(String(id));
    }),
    onCreated: { addListener: jest.fn() },
    onRemoved: { addListener: jest.fn() },
    onChanged: { addListener: jest.fn() },
    onMoved: { addListener: jest.fn() }
  };
}

async function setup() {
  resetMockExtension();
  const storage = new StorageManager();
  const bookmarks = fakeBookmarks();
  // Pre-purge local tree: folder 10 with bookmark 11, bookmark 12 at root.
  bookmarks.nodes.set('10', { id: '10', parentId: '1', title: 'Old folder', index: 0 });
  bookmarks.nodes.set('11', {
    id: '11', parentId: '10', title: 'Old in folder',
    url: 'https://old-folder.example/', index: 0
  });
  bookmarks.nodes.set('12', {
    id: '12', parentId: '1', title: 'Old root',
    url: 'https://old-root.example/', index: 1
  });
  browser.bookmarks = bookmarks;
  await storage.setConfig({
    serverUrl: 'https://sync.example.com', deviceToken: 'tok',
    email: 'user@example.com', bookmarkSyncEnabled: true,
    bookmarkSyncDirection: 'bidirectional'
  });
  const api = {
    configure: jest.fn(),
    getBookmarks: jest.fn(),
    putBookmarks: jest.fn(async (body) => ({ version: (body.base_version || 0) + 1 }))
  };
  const manager = new BookmarkManager({
    apiClient: api, storage, ext: { bookmarks, alarms: browser.alarms }
  });
  return { storage, bookmarks, api, manager };
}

const contentUrls = (nodes) =>
  nodes.filter((n) => n.url).map((n) => n.url).sort();

describe('purge clean slate', () => {
  test('purge reset detaches local tree; edit + push uploads only new content', async () => {
    const { storage, bookmarks, api, manager } = await setup();
    await storage.setBookmarkSyncState({
      lastServerVersion: 7, lastSyncedAt: Date.now() - 1000, localDirty: false
    });

    // Purging device: server purge landed at bookmark version 8.
    await storage.resetDerivedState({
      clearPairing: false, bookmarkBaseline: 'empty-server',
      bookmarkVersion: 8, purgedVersion: 8, historyImport: 'mark-current'
    });
    const state = await storage.getBookmarkSyncState();
    expect(state.lastServerVersion).toBe(8);
    expect(state.purgedVersion).toBe(8);
    expect(state.lastServerNodes).toEqual([]);
    expect((await storage.getDetachedBookmarkNativeIds()).sort())
      .toEqual(['10', '11', '12']);
    // Local bookmarks themselves remain.
    expect(bookmarks.nodes.has('11')).toBe(true);

    // Manual sync right after purge: nothing dirty, pull sees the empty
    // tree at the purge version — no upload at all.
    api.getBookmarks.mockResolvedValue({
      version: 8, nodes: [], tombstones: [], purged_version: 8
    });
    await manager.runSync();
    expect(api.putBookmarks).not.toHaveBeenCalled();

    // Editing a pre-purge bookmark marks dirty but must not resurrect it.
    bookmarks.nodes.get('12').title = 'Old root renamed';
    await storage.setBookmarkSyncState({ localDirty: true });
    api.getBookmarks.mockResolvedValue({
      version: 8, nodes: [], tombstones: [], purged_version: 8
    });
    await manager.push();
    const uploaded = api.putBookmarks.mock.calls.at(-1)[0];
    expect(contentUrls(uploaded.nodes)).toEqual([]);

    // A bookmark created after the purge (new native id) syncs, inside
    // the detached folder shell.
    bookmarks.nodes.set('20', {
      id: '20', parentId: '10', title: 'Fresh',
      url: 'https://fresh.example/', index: 1
    });
    await storage.setBookmarkSyncState({ localDirty: true });
    await manager.push();
    const uploaded2 = api.putBookmarks.mock.calls.at(-1)[0];
    expect(contentUrls(uploaded2.nodes)).toEqual(['https://fresh.example/']);
    expect(uploaded2.nodes.some((n) => n.title === 'Old folder')).toBe(true);
    manager.stopTimers();
  });

  test('offline device learns purge on pull: detaches, no sweep, no park', async () => {
    const { storage, bookmarks, api, manager } = await setup();
    await storage.setBookmarkSyncState({
      lastServerVersion: 7, lastSyncedAt: Date.now() - 86400000,
      localDirty: false,
      lastServerNodes: [{ id: 'uuid-old', parentId: null, title: 'Old', url: null, position: 0 }]
    });
    api.getBookmarks.mockResolvedValue({
      version: 8, nodes: [], tombstones: [], purged_version: 8
    });
    await manager.pull();
    manager.stopTimers();

    expect(bookmarks.removeTree).not.toHaveBeenCalled();
    expect(bookmarks.nodes.has('11')).toBe(true);
    const state = await storage.getBookmarkSyncState();
    expect(state.purgedVersion).toBe(8);
    expect(state.lastServerVersion).toBe(8);
    expect(state.pendingConflict).toBeNull();
    expect(state.lastError).toBeNull();
    expect((await storage.getDetachedBookmarkNativeIds()).sort())
      .toEqual(['10', '11', '12']);
    expect(api.putBookmarks).not.toHaveBeenCalled();
  });

  test('offline device with queued edits gets data_purged 409 and detaches', async () => {
    const { storage, api, manager } = await setup();
    await storage.setBookmarkSyncState({
      lastServerVersion: 7, lastSyncedAt: Date.now() - 86400000, localDirty: true
    });
    await storage.setBookmarkIdMaps({
      nativeToUUID: { 11: 'uuid-11', 12: 'uuid-12' },
      uuidToNative: { 'uuid-11': '11', 'uuid-12': '12' },
      slotOverride: {}
    });
    const conflict = new Error('conflict');
    conflict.name = 'APIError';
    conflict.statusCode = 409;
    conflict.body = {
      error: 'data_purged', server_version: 8, base_version: 7,
      nodes: [], tombstones: [], purged_version: 8
    };
    api.putBookmarks.mockRejectedValueOnce(conflict);
    await manager.push();
    manager.stopTimers();

    const state = await storage.getBookmarkSyncState();
    expect(state.purgedVersion).toBe(8);
    expect(state.localDirty).toBe(false);
    expect(state.pendingConflict).toBeNull();
    expect((await storage.getDetachedBookmarkNativeIds()).sort())
      .toEqual(['10', '11', '12']);
  });

  test('never-synced profile importing after a purge still uploads', async () => {
    const { storage, api, manager } = await setup();
    await storage.setBookmarkSyncState({
      lastServerVersion: 0, lastSyncedAt: null, localDirty: false
    });
    api.getBookmarks.mockResolvedValue({
      version: 8, nodes: [], tombstones: [], purged_version: 8
    });
    await manager.runSync();
    manager.stopTimers();
    // Fresh-restart import path: the imported tree is the new tree.
    expect(api.putBookmarks).toHaveBeenCalled();
    const uploaded = api.putBookmarks.mock.calls.at(-1)[0];
    expect(contentUrls(uploaded.nodes)).toEqual([
      'https://old-folder.example/', 'https://old-root.example/'
    ]);
    expect(await storage.getDetachedBookmarkNativeIds()).toEqual([]);
  });
});
