/**
 * @jest-environment jsdom
 */

// Orphan-sweep guards in BookmarkManager.applyFromServer: when the server
// tree shares no ids with the local map (reinstall / purge / first sync
// against another device's fresh UUIDs) or the sweep would delete most of
// the tree, nothing may be removed and the conflict is parked for a human
// (pendingConflict + lastError) instead of deleting the profile.
//
// Uses the real StorageManager over the in-memory storage.local, and a
// small fake bookmarks API holding a native tree.
require('../shared/policy.js');
require('../shared/storage.js');
require('../src/background/bookmark-manager.js');

const BookmarkManager = global.BookmarkManager;
const StorageManager = global.StorageManager;

function fakeBookmarks() {
  const nodes = new Map(); // nativeId -> {id,parentId,title,url,index}
  const roots = [
    { id: '1', parentId: '0', title: 'Bookmarks bar', index: 0 },
    { id: '2', parentId: '0', title: 'Other bookmarks', index: 1 },
    { id: '3', parentId: '0', title: 'Mobile bookmarks', index: 2 }
  ];
  for (const root of roots) {
    nodes.set(root.id, { ...root });
  }
  let seq = 1000;

  const childrenOf = (parentId) =>
    [...nodes.values()]
      .filter((n) => n.parentId === parentId)
      .sort((a, b) => (a.index || 0) - (b.index || 0));
  const toTree = (node) => ({
    ...node,
    children: node.url ? undefined : childrenOf(node.id).map(toTree)
  });

  const api = {
    nodes,
    getTree: jest.fn(async () => [
      { id: '0', title: '', children: roots.map((r) => toTree(nodes.get(r.id))) }
    ]),
    get: jest.fn(async (id) => {
      const node = nodes.get(String(id));
      if (!node) {
        throw new Error(`No bookmark with id ${id}`);
      }
      return [{ ...node }];
    }),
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
      const node = nodes.get(String(id));
      if (node) {
        Object.assign(node, updates);
      }
      return node ? { ...node } : {};
    }),
    move: jest.fn(async (id, { parentId, index }) => {
      const node = nodes.get(String(id));
      if (node) {
        node.parentId = String(parentId);
        node.index = index || 0;
      }
      return node ? { ...node } : {};
    }),
    remove: jest.fn(async (id) => {
      nodes.delete(String(id));
    }),
    removeTree: jest.fn(async (id) => {
      const drop = (nativeId) => {
        for (const child of childrenOf(nativeId)) {
          drop(child.id);
        }
        nodes.delete(nativeId);
      };
      drop(String(id));
    }),
    onCreated: { addListener: jest.fn() },
    onRemoved: { addListener: jest.fn() },
    onChanged: { addListener: jest.fn() },
    onMoved: { addListener: jest.fn() }
  };
  return api;
}

/**
 * Build a manager whose local profile holds `localCount` mapped bookmarks
 * (uuid-i -> native 100+i under the toolbar root), then apply a server
 * tree built by `serverNodes`.
 */
async function setup(localCount) {
  resetMockExtension();
  const storage = new StorageManager();
  const bookmarks = fakeBookmarks();
  const uuidToNative = {};
  const nativeToUUID = {};
  for (let i = 0; i < localCount; i++) {
    const nativeId = String(100 + i);
    bookmarks.nodes.set(nativeId, {
      id: nativeId,
      parentId: '1',
      title: `Local ${i}`,
      url: `https://local-${i}.example/`,
      index: i
    });
    uuidToNative[`uuid-${i}`] = nativeId;
    nativeToUUID[nativeId] = `uuid-${i}`;
  }
  await storage.setBookmarkIdMaps({ nativeToUUID, uuidToNative, slotOverride: {} });
  const manager = new BookmarkManager({
    apiClient: {},
    storage,
    ext: { bookmarks, alarms: browser.alarms }
  });
  return { storage, bookmarks, manager };
}

const serverNode = (i) => ({
  id: `uuid-${i}`,
  parentId: 'mysync-root-toolbar',
  title: `Local ${i}`,
  url: `https://local-${i}.example/`,
  position: i
});

let warnSpy;
let errorSpy;
beforeEach(() => {
  warnSpy = jest.spyOn(console, 'warn').mockImplementation(() => {});
  errorSpy = jest.spyOn(console, 'error').mockImplementation(() => {});
});
afterEach(() => {
  warnSpy.mockRestore();
  errorSpy.mockRestore();
});

describe('applyFromServer orphan-sweep guards', () => {
  test('zero id overlap aborts the sweep: nothing removed, conflict parked', async () => {
    const { storage, bookmarks, manager } = await setup(12);
    // Server tree from a completely different id space, different content
    // (so content adoption cannot re-link it either).
    const serverNodes = Array.from({ length: 5 }, (_, i) => ({
      id: `server-uuid-${i}`,
      parentId: 'mysync-root-toolbar',
      title: `Server ${i}`,
      url: `https://server-${i}.example/`,
      position: i
    }));
    await manager.applyFromServer(9, serverNodes, { deleteOrphans: true });
    manager.stopTimers();

    expect(bookmarks.removeTree).not.toHaveBeenCalled();
    expect(bookmarks.remove).not.toHaveBeenCalled();
    for (let i = 0; i < 12; i++) {
      expect(bookmarks.nodes.has(String(100 + i))).toBe(true);
    }
    const state = await storage.getBookmarkSyncState();
    expect(state.lastError).toBe('id_space_diverged');
    expect(state.pendingConflict).toMatchObject({ server_version: 9 });
    expect(state.pendingConflict.nodes).toHaveLength(5);
  });

  test('zero overlap with a large server tree still aborts (no bulk-guard escape)', async () => {
    const { storage, bookmarks, manager } = await setup(12);
    // 20 brand-new server nodes: if overlap/doomed were judged on the map
    // after those nodes were created and mapped, the 12 locals would be a
    // minority and the sweep would delete every one of them.
    const serverNodes = Array.from({ length: 20 }, (_, i) => ({
      id: `server-uuid-${i}`,
      parentId: 'mysync-root-toolbar',
      title: `Server ${i}`,
      url: `https://server-${i}.example/`,
      position: i
    }));
    await manager.applyFromServer(9, serverNodes, { deleteOrphans: true });
    manager.stopTimers();

    expect(bookmarks.removeTree).not.toHaveBeenCalled();
    for (let i = 0; i < 12; i++) {
      expect(bookmarks.nodes.has(String(100 + i))).toBe(true);
    }
    const state = await storage.getBookmarkSyncState();
    expect(state.lastError).toBe('id_space_diverged');
    expect(state.pendingConflict).toMatchObject({ server_version: 9 });
  });

  test('sweep that would delete over half of a >=10 tree is blocked', async () => {
    const { storage, bookmarks, manager } = await setup(12);
    // Server still knows 4 of the 12; the other 8 look orphaned.
    const serverNodes = [0, 1, 2, 3].map(serverNode);
    await manager.applyFromServer(10, serverNodes, { deleteOrphans: true });
    manager.stopTimers();

    expect(bookmarks.removeTree).not.toHaveBeenCalled();
    for (let i = 0; i < 12; i++) {
      expect(bookmarks.nodes.has(String(100 + i))).toBe(true);
    }
    const state = await storage.getBookmarkSyncState();
    expect(state.lastError).toBe('bulk_delete_blocked');
    expect(state.pendingConflict).toMatchObject({ server_version: 10 });
    // The local id map still knows all 12, so a later resolution can act.
    const maps = await storage.getBookmarkIdMaps();
    expect(Object.keys(maps.uuidToNative).filter((u) => u.startsWith('uuid-')))
      .toHaveLength(12);
  });

  test('a small legitimate orphan sweep proceeds (and trashes first)', async () => {
    const { storage, bookmarks, manager } = await setup(12);
    // Server knows 11 of 12: uuid-11 was deleted on another device.
    const serverNodes = Array.from({ length: 11 }, (_, i) => serverNode(i));
    await manager.applyFromServer(11, serverNodes, { deleteOrphans: true });
    manager.stopTimers();

    expect(bookmarks.removeTree).toHaveBeenCalledTimes(1);
    expect(bookmarks.removeTree).toHaveBeenCalledWith('111');
    expect(bookmarks.nodes.has('111')).toBe(false);
    const state = await storage.getBookmarkSyncState();
    expect(state.lastError).toBeNull();
    expect(state.pendingConflict).toBeNull();
    expect(state.lastServerVersion).toBe(11);
    const maps = await storage.getBookmarkIdMaps();
    expect(maps.uuidToNative).not.toHaveProperty('uuid-11');
    // Undo window: the deleted bookmark was captured to trash first.
    const trash = await storage.get('bookmarkTrash', []);
    expect(trash).toHaveLength(1);
    expect(trash[0].items).toEqual([
      expect.objectContaining({ title: 'Local 11', url: 'https://local-11.example/' })
    ]);
  });

  test('the >50% guard does not apply below 10 mapped nodes', async () => {
    const { bookmarks, manager } = await setup(4);
    await manager.applyFromServer(12, [serverNode(0)], { deleteOrphans: true });
    manager.stopTimers();
    // 3 of 4 orphaned, but the tree is small: sweep proceeds.
    expect(bookmarks.removeTree).toHaveBeenCalledTimes(3);
    expect(bookmarks.nodes.has('100')).toBe(true);
  });

  test('deleteOrphans off: zero overlap deletes nothing and parks no conflict', async () => {
    const { storage, bookmarks, manager } = await setup(12);
    const serverNodes = [{
      id: 'server-uuid-0',
      parentId: 'mysync-root-toolbar',
      title: 'Server 0',
      url: 'https://server-0.example/',
      position: 0
    }];
    await manager.applyFromServer(13, serverNodes, { deleteOrphans: false });
    manager.stopTimers();

    expect(bookmarks.removeTree).not.toHaveBeenCalled();
    const state = await storage.getBookmarkSyncState();
    expect(state.lastError).toBeNull();
    expect(state.pendingConflict).toBeNull();
  });

  test('empty server tree never sweeps local bookmarks', async () => {
    const { storage, bookmarks, manager } = await setup(12);
    await manager.applyFromServer(14, [], { deleteOrphans: true });
    manager.stopTimers();

    expect(bookmarks.removeTree).not.toHaveBeenCalled();
    for (let i = 0; i < 12; i++) {
      expect(bookmarks.nodes.has(String(100 + i))).toBe(true);
    }
    const state = await storage.getBookmarkSyncState();
    expect(state.lastServerNodes).toEqual([]);
    expect(state.lastServerVersion).toBe(14);
  });

  test('massive tombstoned dedupe sweep is not bulk-blocked', async () => {
    // 100 mapped, 10 survivors on the server, 90 tombstoned duplicates:
    // the user already confirmed this deletion on the server page.
    const { storage, bookmarks, manager } = await setup(100);
    const serverNodes = Array.from({ length: 10 }, (_, i) => serverNode(i));
    const tombstones = Array.from({ length: 90 }, (_, i) => `uuid-${i + 10}`);
    await manager.applyFromServer(20, serverNodes, { deleteOrphans: true, tombstones });
    manager.stopTimers();

    for (let i = 0; i < 10; i++) {
      expect(bookmarks.nodes.has(String(100 + i))).toBe(true);
    }
    for (let i = 10; i < 100; i++) {
      expect(bookmarks.nodes.has(String(100 + i))).toBe(false);
    }
    const state = await storage.getBookmarkSyncState();
    expect(state.lastError).toBeNull();
    expect(state.pendingConflict).toBeNull();
    const maps = await storage.getBookmarkIdMaps();
    expect(Object.keys(maps.uuidToNative).filter((u) => u.startsWith('uuid-')))
      .toHaveLength(10);
    // One trash batch for the whole sweep, all 90 captured.
    const trash = await storage.get('bookmarkTrash', []);
    expect(trash).toHaveLength(1);
    expect(trash[0].items).toHaveLength(90);
  });

  test('non-tombstoned bulk still blocks, but tombstoned copies are removed', async () => {
    // 20 mapped: 4 survivors, 6 tombstoned, 10 unexplained orphans.
    // Judged tree is 14, unexplained 10 > half: park those, remove tombstoned.
    const { storage, bookmarks, manager } = await setup(20);
    const serverNodes = [0, 1, 2, 3].map(serverNode);
    const tombstones = [4, 5, 6, 7, 8, 9].map((i) => `uuid-${i}`);
    await manager.applyFromServer(21, serverNodes, { deleteOrphans: true, tombstones });
    manager.stopTimers();

    for (let i = 4; i < 10; i++) {
      expect(bookmarks.nodes.has(String(100 + i))).toBe(false);
    }
    for (let i = 10; i < 20; i++) {
      expect(bookmarks.nodes.has(String(100 + i))).toBe(true);
    }
    const state = await storage.getBookmarkSyncState();
    expect(state.lastError).toBe('bulk_delete_blocked');
    expect(state.pendingConflict).toMatchObject({ server_version: 21 });
  });

  test('parked bulk conflict retries on next pull at same version and clears', async () => {
    // Simulates a device where an older build parked bulk_delete_blocked
    // and already recorded lastServerVersion: pull must not early-return.
    const { storage, bookmarks, manager } = await setup(100);
    const serverNodes = Array.from({ length: 10 }, (_, i) => serverNode(i));
    const tombstones = Array.from({ length: 90 }, (_, i) => `uuid-${i + 10}`);
    await storage.setConfig({
      serverUrl: 'https://sync.example',
      deviceToken: 'opaque-token',
      bookmarkSyncDirection: 'bidirectional'
    });
    await storage.setBookmarkSyncState({
      lastServerVersion: 20,
      lastServerNodes: serverNodes,
      lastSyncedAt: Date.now(),
      localDirty: false,
      lastError: 'bulk_delete_blocked',
      pendingConflict: { server_version: 20, nodes: serverNodes, tombstones }
    });
    manager.api = {
      configure: jest.fn(),
      getBookmarks: jest.fn(async () => ({ version: 20, nodes: serverNodes, tombstones }))
    };
    await manager.pull();
    manager.stopTimers();

    expect(manager.api.getBookmarks).toHaveBeenCalled();
    for (let i = 10; i < 100; i++) {
      expect(bookmarks.nodes.has(String(100 + i))).toBe(false);
    }
    const state = await storage.getBookmarkSyncState();
    expect(state.lastError).toBeNull();
    expect(state.pendingConflict).toBeNull();
  });
});
