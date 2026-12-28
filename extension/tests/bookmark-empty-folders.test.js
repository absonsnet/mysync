/**
 * @jest-environment jsdom
 */

// Empty-folder cleanup: cascading removal of folders with zero
// descendants, root/non-empty preservation, opt-in automatic mode with
// grace periods, trash capture/restore of folder structure, and sync
// propagation of folder-only deletions.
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
    { id: '3', parentId: '0', title: 'Mobile bookmarks', index: 2 },
    { id: 'menu________', parentId: '0', title: 'Bookmarks menu', index: 3 }
  ];
  for (const root of roots) nodes.set(root.id, { ...root });
  let seq = 5000;
  const childrenOf = (parentId) => [...nodes.values()]
    .filter((n) => n.parentId === String(parentId))
    .sort((a, b) => (a.index || 0) - (b.index || 0));
  const toTree = (node) => ({
    ...node,
    children: node.url || node.type === 'separator'
      ? undefined
      : childrenOf(node.id).map(toTree)
  });
  return {
    nodes,
    getTree: jest.fn(async () => [
      { id: '0', title: '', children: roots.map((r) => toTree(nodes.get(r.id))) }
    ]),
    get: jest.fn(async (id) => {
      const node = nodes.get(String(id));
      if (!node) throw new Error(`No bookmark with id ${id}`);
      return [{ ...node }];
    }),
    getChildren: jest.fn(async (parentId) =>
      childrenOf(parentId).map((n) => ({ ...n }))),
    getSubTree: jest.fn(async (id) => {
      const node = nodes.get(String(id));
      return node ? [toTree(node)] : [];
    }),
    create: jest.fn(async ({ parentId, index, title, url }) => {
      const id = String(++seq);
      const node = {
        id, parentId: String(parentId), title: title || '', url, index: index || 0
      };
      nodes.set(id, node);
      return { ...node };
    }),
    update: jest.fn(async (id, updates) => {
      const node = nodes.get(String(id));
      if (node) Object.assign(node, updates);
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

async function setup(config) {
  resetMockExtension();
  const storage = new StorageManager();
  const bookmarks = fakeBookmarks();
  const apiClient = {
    configure: jest.fn(),
    getBookmarks: jest.fn(async () => ({ version: 1, nodes: [] })),
    putBookmarks: jest.fn(async (body) => ({ version: body.base_version + 1 }))
  };
  if (config) await storage.setConfig(config);
  const manager = new BookmarkManager({
    apiClient,
    storage,
    ext: { bookmarks, alarms: browser.alarms }
  });
  return { storage, bookmarks, manager, apiClient };
}

function add(bookmarks, id, parentId, title, extra) {
  bookmarks.nodes.set(String(id), {
    id: String(id), parentId: String(parentId), title, index: 0, ...(extra || {})
  });
}

let warnSpy;
beforeEach(() => {
  warnSpy = jest.spyOn(console, 'warn').mockImplementation(() => {});
});
afterEach(() => warnSpy.mockRestore());

describe('empty bookmark folder cleanup', () => {
  test('manual preview/removal cascades, protects roots and non-empty folders, trashes structure', async () => {
    const { storage, bookmarks, manager } = await setup();
    add(bookmarks, '10', '1', 'A');
    add(bookmarks, '11', '10', 'B');
    add(bookmarks, '12', '11', 'C');
    add(bookmarks, '20', '1', 'Keep');
    add(bookmarks, '21', '20', 'Example', { url: 'https://example.com/' });
    add(bookmarks, '30', '2', 'Separator only');
    add(bookmarks, '31', '30', '', { type: 'separator' });

    const preview = await manager.previewEmptyFolders();
    expect(preview.count).toBe(3);
    expect(preview.folders.map((f) => f.id).sort()).toEqual(['10', '11', '12']);

    const result = await manager.removeEmptyFolders({
      manual: true,
      ids: preview.folders.map((f) => f.id)
    });
    manager.stopTimers();
    expect(result.removed).toBe(3);
    expect(bookmarks.nodes.has('10')).toBe(false);
    expect(bookmarks.nodes.has('20')).toBe(true);
    expect(bookmarks.nodes.has('21')).toBe(true);
    expect(bookmarks.nodes.has('30')).toBe(true);
    for (const root of ['1', '2', '3', 'menu________']) {
      expect(bookmarks.nodes.has(root)).toBe(true);
    }
    const trash = await storage.get('bookmarkTrash', []);
    expect(trash).toHaveLength(1);
    expect(trash[0].items).toEqual([
      expect.objectContaining({ title: 'A', kind: 'folder', path: '' }),
      expect.objectContaining({ title: 'B', kind: 'folder', path: 'A' }),
      expect.objectContaining({ title: 'C', kind: 'folder', path: 'A/B' })
    ]);

    const restored = await manager.restoreTrash();
    manager.stopTimers();
    expect(restored).toMatchObject({ ok: true, restored: 3 });
    const titles = [...bookmarks.nodes.values()].map((n) => n.title);
    expect(titles).toEqual(expect.arrayContaining(['A', 'B', 'C']));
  });

  test('automatic cleanup is off by default and download-only never auto-deletes', async () => {
    const { storage, bookmarks, manager } = await setup();
    add(bookmarks, '10', '1', 'Empty');
    expect((await manager.removeEmptyFolders({ manual: false })).removed).toBe(0);
    expect(bookmarks.nodes.has('10')).toBe(true);

    await storage.setConfig({
      autoRemoveEmptyBookmarkFolders: true,
      bookmarkSyncDirection: 'download_only'
    });
    expect((await manager.removeEmptyFolders({ manual: false })).removed).toBe(0);
    expect(bookmarks.nodes.has('10')).toBe(true);
    manager.stopTimers();
  });

  test('grace protects newly created/emptied folders from automatic cleanup only', async () => {
    const { storage, bookmarks, manager } = await setup({
      autoRemoveEmptyBookmarkFolders: true
    });
    add(bookmarks, '10', '1', 'Just created');
    await storage.set('bookmarkEmptyFolderGrace', {
      10: Date.now() + 10 * 60 * 1000
    });
    expect((await manager.removeEmptyFolders({ manual: false })).removed).toBe(0);
    expect(bookmarks.nodes.has('10')).toBe(true);

    // Manual cleanup is previewed/confirmed, so it ignores grace.
    expect((await manager.removeEmptyFolders({ manual: true })).removed).toBe(1);
    expect(bookmarks.nodes.has('10')).toBe(false);
    manager.stopTimers();
  });

  test('folder-only deletion syncs even when it is most of the tree', async () => {
    const { storage, bookmarks, manager, apiClient } = await setup({
      serverUrl: 'https://sync.example',
      deviceToken: 'token',
      autoRemoveEmptyBookmarkFolders: true
    });
    const nativeToUUID = {};
    const uuidToNative = {};
    const base = [{
      id: 'mysync-root-toolbar', parentId: null, title: 'Toolbar', url: null, position: 0
    }];
    for (let i = 0; i < 12; i++) {
      const nativeId = String(100 + i);
      add(bookmarks, nativeId, '1', `Empty ${i}`);
      nativeToUUID[nativeId] = `uuid-empty-${i}`;
      uuidToNative[`uuid-empty-${i}`] = nativeId;
      base.push({
        id: `uuid-empty-${i}`,
        parentId: 'mysync-root-toolbar',
        title: `Empty ${i}`,
        url: null,
        position: i
      });
    }
    add(bookmarks, '200', '1', 'Keep', { url: 'https://keep.example/' });
    nativeToUUID['200'] = 'uuid-keep';
    uuidToNative['uuid-keep'] = '200';
    base.push({
      id: 'uuid-keep',
      parentId: 'mysync-root-toolbar',
      title: 'Keep',
      url: 'https://keep.example/',
      position: 12
    });
    await storage.setBookmarkIdMaps({ nativeToUUID, uuidToNative, slotOverride: {} });
    await storage.setBookmarkSyncState({
      lastServerVersion: 7,
      lastServerNodes: base,
      lastSyncedAt: Date.now(),
      localDirty: false
    });

    const result = await manager.removeEmptyFolders({ manual: false });
    manager.stopTimers();
    expect(result.removed).toBe(12);
    expect(apiClient.putBookmarks).toHaveBeenCalledTimes(1);
    const payload = apiClient.putBookmarks.mock.calls[0][0];
    expect(payload.base_version).toBe(7);
    expect(payload.nodes.some((n) => n.id.startsWith('uuid-empty-'))).toBe(false);
    expect(payload.nodes.some((n) => n.id === 'uuid-keep')).toBe(true);
    const state = await storage.getBookmarkSyncState();
    expect(state.pendingEmptyFolderDeletions).toEqual([]);
    expect(state.localDirty).toBe(false);
  });

  test('successful server apply cleans empty folders and pushes the deletion', async () => {
    const { bookmarks, manager, apiClient } = await setup({
      serverUrl: 'https://sync.example',
      deviceToken: 'token',
      autoRemoveEmptyBookmarkFolders: true
    });
    await manager.applyFromServer(3, [
      {
        id: 'mysync-root-toolbar', parentId: null, title: 'Toolbar', url: null, position: 0
      },
      {
        id: 'uuid-empty', parentId: 'mysync-root-toolbar', title: 'Empty', url: null, position: 0
      },
      {
        id: 'uuid-keep',
        parentId: 'mysync-root-toolbar',
        title: 'Keep',
        url: 'https://keep.example/',
        position: 1
      }
    ], { deleteOrphans: true });
    // The post-apply push queues behind the apply lock.
    await new Promise((resolve) => setTimeout(resolve, 0));
    await manager._withSyncLock(async () => {});
    manager.stopTimers();

    expect([...bookmarks.nodes.values()].some((n) => n.title === 'Empty')).toBe(false);
    expect([...bookmarks.nodes.values()].some((n) => n.title === 'Keep')).toBe(true);
    expect(apiClient.putBookmarks).toHaveBeenCalled();
    const payload = apiClient.putBookmarks.mock.calls.at(-1)[0];
    expect(payload.nodes.some((n) => n.id === 'uuid-empty')).toBe(false);
    expect(payload.nodes.some((n) => n.id === 'uuid-keep')).toBe(true);
  });

  test('a folder filled on another device survives the merge', async () => {
    const { manager } = await setup();
    const merged = [
      {
        id: 'uuid-new-child',
        parentId: 'uuid-folder',
        title: 'New',
        url: 'https://new.example/',
        position: 0
      }
    ];
    const server = [
      {
        id: 'uuid-folder', parentId: 'mysync-root-toolbar', title: 'Folder', url: null, position: 0
      },
      ...merged
    ];
    const restored = manager._restoreFilledEmptyFolders(
      merged, server, ['uuid-folder']
    );
    expect(restored.map((n) => n.id).sort()).toEqual(['uuid-folder', 'uuid-new-child']);
    manager.stopTimers();
  });
});
