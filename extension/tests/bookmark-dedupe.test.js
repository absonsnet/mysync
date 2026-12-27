/**
 * @jest-environment jsdom
 */

// Bookmark duplication fixes: first-sync pull-and-adopt, collapsed
// menu/other adoption, conservative URL normalisation, the create-path
// guard, 1:1 id-map repair, and tombstone filtering.
require('../shared/policy.js');
require('../shared/storage.js');
require('../src/background/bookmark-manager.js');

const BookmarkManager = global.BookmarkManager;
const StorageManager = global.StorageManager;
const merge = global.mergeBookmarkTrees;
const normalize = global.normalizeBookmarkUrlForMatch;
const repair = global.repairBookmarkIdMaps;

const CHROME_ROOTS = [
  { id: '1', parentId: '0', title: 'Bookmarks bar', index: 0 },
  { id: '2', parentId: '0', title: 'Other bookmarks', index: 1 },
  { id: '3', parentId: '0', title: 'Mobile bookmarks', index: 2 }
];
const FIREFOX_ROOTS = [
  { id: 'toolbar_____', parentId: '0', title: 'Bookmarks Toolbar', index: 0 },
  { id: 'menu________', parentId: '0', title: 'Bookmarks Menu', index: 1 },
  { id: 'unfiled_____', parentId: '0', title: 'Other Bookmarks', index: 2 },
  { id: 'mobile______', parentId: '0', title: 'Mobile Bookmarks', index: 3 }
];

function fakeBookmarks(roots) {
  const nodes = new Map();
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
  return {
    nodes,
    add(id, parentId, title, url, index = 0) {
      nodes.set(String(id), { id: String(id), parentId: String(parentId), title, url, index });
    },
    urls() {
      return [...nodes.values()].filter((n) => n.url).map((n) => n.url).sort();
    },
    getTree: jest.fn(async () => [
      { id: '0', title: '', children: roots.map((r) => toTree(nodes.get(r.id))) }
    ]),
    get: jest.fn(async (id) => {
      const node = nodes.get(String(id));
      if (!node) throw new Error(`No bookmark with id ${id}`);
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

const rootNodes = () => [
  { id: 'mysync-root-toolbar', parentId: null, title: 'Toolbar', url: null, position: 0 },
  { id: 'mysync-root-other', parentId: null, title: 'Other', url: null, position: 1 },
  { id: 'mysync-root-mobile', parentId: null, title: 'Mobile', url: null, position: 2 },
  { id: 'mysync-root-menu', parentId: null, title: 'Menu', url: null, position: 3 }
];

/** Stateful fake server: GET returns current state, PUT replaces it. */
function fakeServer(version, nodes, tombstones) {
  const state = { version, nodes, tombstones };
  const api = {
    configure: jest.fn(),
    state,
    getBookmarks: jest.fn(async () => ({
      version: state.version,
      nodes: state.nodes.map((n) => ({ ...n })),
      ...(state.tombstones ? { tombstones: [...state.tombstones] } : {})
    })),
    putBookmarks: jest.fn(async (body) => {
      state.version = body.base_version + 1;
      state.nodes = body.nodes.map((n) => ({ ...n }));
      return { version: state.version };
    })
  };
  return api;
}

async function setup({ roots = CHROME_ROOTS, server } = {}) {
  resetMockExtension();
  const storage = new StorageManager();
  await storage.setConfig({
    serverUrl: 'https://sync.example',
    deviceToken: 'opaque-token',
    bookmarkSyncDirection: 'bidirectional'
  });
  const bookmarks = fakeBookmarks(roots);
  const api = server || fakeServer(0, []);
  const manager = new BookmarkManager({
    apiClient: api,
    storage,
    ext: { bookmarks, alarms: browser.alarms }
  });
  return { storage, bookmarks, api, manager };
}

let warnSpy;
beforeEach(() => {
  warnSpy = jest.spyOn(console, 'warn').mockImplementation(() => {});
});
afterEach(() => {
  warnSpy.mockRestore();
});

describe('first sync pull-and-adopt', () => {
  test('shared bookmarks are adopted, not duplicated, and merged result is pushed', async () => {
    const serverNodes = [
      ...rootNodes(),
      { id: 'srv-folder', parentId: 'mysync-root-toolbar', title: 'Folder', url: null, position: 0 },
      { id: 'srv-a', parentId: 'srv-folder', title: 'A', url: 'https://a.example/', position: 0 },
      { id: 'srv-b', parentId: 'mysync-root-toolbar', title: 'B', url: 'https://b.example/', position: 1 },
      { id: 'srv-only', parentId: 'mysync-root-other', title: 'D', url: 'https://d.example/', position: 0 }
    ];
    const { storage, bookmarks, api, manager } = await setup({
      server: fakeServer(5, serverNodes)
    });
    bookmarks.add('100', '1', 'Folder', undefined, 0);
    bookmarks.add('101', '100', 'A', 'https://a.example/', 0);
    bookmarks.add('102', '1', 'B', 'https://b.example/', 1);
    bookmarks.add('103', '2', 'C', 'https://c.example/', 0);

    await manager.runSync();
    manager.stopTimers();

    expect(api.putBookmarks).toHaveBeenCalledTimes(1);
    const body = api.putBookmarks.mock.calls[0][0];
    expect(body.base_version).toBe(5);
    const uploadedUrls = body.nodes.filter((n) => n.url).map((n) => n.url).sort();
    expect(uploadedUrls).toEqual([
      'https://a.example/', 'https://b.example/', 'https://c.example/', 'https://d.example/'
    ]);
    const uploadedIds = body.nodes.map((n) => n.id);
    expect(uploadedIds).toContain('srv-folder');
    expect(uploadedIds).toContain('srv-a');
    expect(uploadedIds).toContain('srv-b');
    expect(uploadedIds).toContain('srv-only');
    // Local profile: shared copies kept in place, server-only D created once.
    expect(bookmarks.urls()).toEqual(uploadedUrls);
    const maps = await storage.getBookmarkIdMaps();
    expect(maps.uuidToNative['srv-a']).toBe('101');
    expect(maps.uuidToNative['srv-folder']).toBe('100');
    const state = await storage.getBookmarkSyncState();
    expect(state.lastServerVersion).toBe(6);
    expect(state.localDirty).toBe(false);
  });

  test('first sync against an empty server (version 0) pushes normally', async () => {
    const { bookmarks, api, manager } = await setup({ server: fakeServer(0, []) });
    bookmarks.add('100', '1', 'A', 'https://a.example/', 0);
    await manager.runSync();
    manager.stopTimers();
    expect(api.putBookmarks).toHaveBeenCalledTimes(1);
    const body = api.putBookmarks.mock.calls[0][0];
    expect(body.base_version).toBe(0);
    expect(body.nodes.filter((n) => n.url)).toHaveLength(1);
  });

  test('collapsed menu item in Other Bookmarks adopts the menu UUID and re-exports to menu', async () => {
    const serverNodes = [
      ...rootNodes(),
      { id: 'srv-x', parentId: 'mysync-root-menu', title: 'X', url: 'https://x.example/', position: 0 }
    ];
    const { storage, bookmarks, api, manager } = await setup({
      server: fakeServer(3, serverNodes)
    });
    // Chrome has no menu root; the menu bookmark physically sits in Other.
    bookmarks.add('100', '2', 'X', 'https://x.example/', 0);

    await manager.runSync();
    manager.stopTimers();

    const body = api.putBookmarks.mock.calls[0][0];
    const xs = body.nodes.filter((n) => n.url === 'https://x.example/');
    expect(xs).toHaveLength(1);
    expect(xs[0].id).toBe('srv-x');
    expect(xs[0].parentId).toBe('mysync-root-menu');
    expect(bookmarks.create).not.toHaveBeenCalled();
    const maps = await storage.getBookmarkIdMaps();
    expect(maps.uuidToNative['srv-x']).toBe('100');
    expect(maps.slotOverride['srv-x']).toBe('menu');
  });

  test('on Firefox, menu and other stay distinct (no cross-root adoption)', async () => {
    const { storage, bookmarks, manager } = await setup({ roots: FIREFOX_ROOTS });
    bookmarks.add('100', 'menu________', 'X', 'https://x.example/', 0);
    const serverNodes = [
      ...rootNodes(),
      { id: 'srv-x', parentId: 'mysync-root-other', title: 'X', url: 'https://x.example/', position: 0 }
    ];
    await manager.applyFromServer(4, serverNodes, { deleteOrphans: false });
    manager.stopTimers();
    // The other-root copy is a distinct bookmark: created under Other,
    // the menu copy is not claimed.
    expect(bookmarks.create).toHaveBeenCalledTimes(1);
    const maps = await storage.getBookmarkIdMaps();
    expect(maps.uuidToNative['srv-x']).not.toBe('100');
    expect(bookmarks.nodes.get(maps.uuidToNative['srv-x']).parentId).toBe('unfiled_____');
    expect(bookmarks.nodes.get('100').parentId).toBe('menu________');
  });
});

describe('URL normalisation for matching', () => {
  test('folds scheme/host case, default port and root trailing slash only', () => {
    expect(normalize('HTTPS://Example.COM:443')).toBe('https://example.com');
    expect(normalize('https://example.com/')).toBe('https://example.com');
    expect(normalize('http://EXAMPLE.com:80/')).toBe('http://example.com');
    expect(normalize('https://example.com:8443/')).toBe('https://example.com:8443');
    // Everything else stays significant.
    expect(normalize('https://example.com/Path/')).toBe('https://example.com/Path/');
    expect(normalize('https://example.com/path')).not.toBe(normalize('https://example.com/path/'));
    expect(normalize('https://example.com/?q=1')).not.toBe(normalize('https://example.com/?q=2'));
    expect(normalize('https://www.example.com/')).not.toBe(normalize('https://example.com/'));
    expect(normalize('javascript:alert(1)')).toBe('javascript:alert(1)');
  });

  test('adoption matches URLs that differ only by the folded parts', async () => {
    const serverNodes = [
      ...rootNodes(),
      { id: 'srv-a', parentId: 'mysync-root-toolbar', title: 'A', url: 'HTTPS://Example.COM:443/', position: 0 }
    ];
    const { storage, bookmarks, manager } = await setup();
    bookmarks.add('100', '1', 'A', 'https://example.com', 0);
    await manager.applyFromServer(2, serverNodes, { deleteOrphans: false });
    manager.stopTimers();
    expect(bookmarks.create).not.toHaveBeenCalled();
    const maps = await storage.getBookmarkIdMaps();
    expect(maps.uuidToNative['srv-a']).toBe('100');
  });
});

describe('create-path guard', () => {
  test('adopts an unmapped sibling with the same normalised URL instead of creating', async () => {
    const { bookmarks, manager } = await setup();
    bookmarks.add('100', '1', 'Old title', 'https://example.com', 0);
    const uuidToNative = {};
    const nativeToUUID = {};
    await manager._create(
      { id: 'srv-a', title: 'New title', url: 'HTTPS://Example.COM:443/' },
      '1', 0, uuidToNative, nativeToUUID
    );
    expect(bookmarks.create).not.toHaveBeenCalled();
    expect(uuidToNative).toEqual({ 'srv-a': '100' });
    expect(nativeToUUID).toEqual({ 100: 'srv-a' });
    expect(bookmarks.nodes.get('100').title).toBe('New title');
  });

  test('adopts an unmapped sibling folder with the same title; mapped siblings are skipped', async () => {
    const { bookmarks, manager } = await setup();
    bookmarks.add('100', '1', 'Folder', undefined, 0);
    bookmarks.add('101', '1', 'Folder', undefined, 1);
    const uuidToNative = { 'other-uuid': '100' };
    const nativeToUUID = { 100: 'other-uuid' };
    await manager._create(
      { id: 'srv-f', title: 'Folder', url: null }, '1', 0, uuidToNative, nativeToUUID
    );
    expect(bookmarks.create).not.toHaveBeenCalled();
    expect(uuidToNative['srv-f']).toBe('101');
    expect(uuidToNative['other-uuid']).toBe('100');
  });

  test('apply: guard claims a local child when the folder path key missed', async () => {
    const { storage, bookmarks, manager } = await setup();
    bookmarks.add('100', '1', 'Local folder name', undefined, 0);
    bookmarks.add('101', '100', 'A', 'https://example.com', 0);
    await storage.setBookmarkIdMaps({
      nativeToUUID: { 100: 'srv-f' },
      uuidToNative: { 'srv-f': '100' },
      slotOverride: {}
    });
    const serverNodes = [
      ...rootNodes(),
      { id: 'srv-f', parentId: 'mysync-root-toolbar', title: 'Server folder name', url: null, position: 0 },
      { id: 'srv-a', parentId: 'srv-f', title: 'A', url: 'HTTPS://Example.COM:443/', position: 0 }
    ];
    await manager.applyFromServer(2, serverNodes, { deleteOrphans: false });
    manager.stopTimers();
    expect(bookmarks.create).not.toHaveBeenCalled();
    const maps = await storage.getBookmarkIdMaps();
    expect(maps.uuidToNative['srv-a']).toBe('101');
  });
});

describe('id-map integrity', () => {
  test('repair is deterministic: agreed pair wins, loser is unmapped not hidden', () => {
    const a = repair(
      { 100: 'uuid-a', 101: 'uuid-a', 102: 'uuid-b' },
      { 'uuid-a': '101', 'uuid-b': '102' }
    );
    expect(a.uuidToNative).toEqual({ 'uuid-a': '101', 'uuid-b': '102' });
    expect(a.nativeToUUID).toEqual({ 101: 'uuid-a', 102: 'uuid-b' });
    expect(a.repaired).toBe(1);
    // Insertion order does not change the outcome.
    const b = repair(
      { 102: 'uuid-b', 101: 'uuid-a', 100: 'uuid-a' },
      { 'uuid-b': '102', 'uuid-a': '101' }
    );
    expect(b).toEqual(a);
    // One-direction-only collision: smallest native id wins, deterministically.
    const c = repair({ 101: 'uuid-a', 100: 'uuid-a' }, {});
    expect(c.uuidToNative).toEqual({ 'uuid-a': '100' });
    expect(c.nativeToUUID).toEqual({ 100: 'uuid-a' });
  });

  test('build exports both copies when two natives claim one UUID', async () => {
    const { storage, bookmarks, manager } = await setup();
    bookmarks.add('100', '1', 'One', 'https://one.example/', 0);
    bookmarks.add('101', '1', 'Two', 'https://two.example/', 1);
    await storage.setBookmarkIdMaps({
      nativeToUUID: { 100: 'uuid-a', 101: 'uuid-a' },
      uuidToNative: { 'uuid-a': '100' },
      slotOverride: {}
    });
    const built = await manager.buildNodesForServer();
    const content = built.nodes.filter((n) => n.url);
    expect(content).toHaveLength(2);
    expect(new Set(content.map((n) => n.id)).size).toBe(2);
    expect(content.map((n) => n.id)).toContain('uuid-a');
    // Persisted maps are 1:1.
    const maps = await storage.getBookmarkIdMaps();
    const natives = Object.values(maps.uuidToNative);
    expect(new Set(natives).size).toBe(natives.length);
    for (const [uuid, native] of Object.entries(maps.uuidToNative)) {
      expect(maps.nativeToUUID[native]).toBe(uuid);
    }
  });
});

describe('tombstones', () => {
  const node = (id, overrides = {}) => ({
    id, parentId: 'mysync-root-toolbar', title: id, url: `https://${id}.example/`, position: 0,
    ...overrides
  });

  test('merge drops tombstoned nodes and their descendants from every side', () => {
    const deadFolder = node('dead-folder', { url: null });
    const deadChild = node('dead-child', { parentId: 'dead-folder' });
    const base = [node('alive'), deadFolder, deadChild];
    const ours = [node('alive'), deadFolder, deadChild, node('local-new')];
    const theirs = [node('alive'), deadFolder, deadChild];
    const result = merge(base, ours, theirs, ['dead-folder']);
    expect(result.nodes.map((n) => n.id).sort()).toEqual(['alive', 'local-new']);
  });

  test('pull apply drops a tombstoned node, sweeps the local copy, remembers the tombstone', async () => {
    const alive = node('alive');
    const dead = node('dead');
    const serverNodes = [...rootNodes(), alive, dead];
    const { storage, bookmarks, manager } = await setup({
      server: fakeServer(6, serverNodes, ['dead'])
    });
    bookmarks.add('100', '1', 'alive', 'https://alive.example/', 0);
    bookmarks.add('101', '1', 'dead', 'https://dead.example/', 1);
    await storage.setBookmarkIdMaps({
      nativeToUUID: { 100: 'alive', 101: 'dead' },
      uuidToNative: { alive: '100', dead: '101' },
      slotOverride: {}
    });
    await storage.setBookmarkSyncState({
      lastServerVersion: 5,
      lastServerNodes: [...rootNodes(), alive, dead],
      lastSyncedAt: Date.now(),
      localDirty: false
    });

    await manager.pull();
    manager.stopTimers();

    expect(bookmarks.nodes.has('101')).toBe(false);
    expect(bookmarks.nodes.has('100')).toBe(true);
    const state = await storage.getBookmarkSyncState();
    expect(state.bookmarkTombstones).toContain('dead');
    expect(state.lastServerNodes.map((n) => n.id)).not.toContain('dead');
  });

  test('a remembered tombstone is never re-uploaded on a later push', async () => {
    const { storage, bookmarks, api, manager } = await setup({
      server: fakeServer(6, [])
    });
    bookmarks.add('100', '1', 'alive', 'https://alive.example/', 0);
    bookmarks.add('101', '1', 'dead', 'https://dead.example/', 1);
    await storage.setBookmarkIdMaps({
      nativeToUUID: { 100: 'alive', 101: 'dead' },
      uuidToNative: { alive: '100', dead: '101' },
      slotOverride: {}
    });
    await storage.setBookmarkSyncState({
      lastServerVersion: 6,
      lastServerNodes: [...rootNodes(), node('alive')],
      lastSyncedAt: Date.now(),
      localDirty: true,
      bookmarkTombstones: ['dead']
    });

    await manager.push();
    manager.stopTimers();

    expect(api.putBookmarks).toHaveBeenCalledTimes(1);
    const ids = api.putBookmarks.mock.calls[0][0].nodes.map((n) => n.id);
    expect(ids).toContain('alive');
    expect(ids).not.toContain('dead');
  });

  test('first sync: local copy of a tombstoned bookmark is not re-uploaded', async () => {
    const serverNodes = [
      ...rootNodes(),
      node('alive'),
      node('dead', { position: 1 })
    ];
    const { bookmarks, api, manager } = await setup({
      server: fakeServer(7, serverNodes, ['dead'])
    });
    bookmarks.add('100', '1', 'alive', 'https://alive.example/', 0);
    bookmarks.add('101', '1', 'dead', 'https://dead.example/', 1);

    await manager.runSync();
    manager.stopTimers();

    const body = api.putBookmarks.mock.calls[0][0];
    expect(body.nodes.map((n) => n.id)).not.toContain('dead');
    expect(body.nodes.filter((n) => n.url === 'https://dead.example/')).toHaveLength(0);
    expect(body.nodes.filter((n) => n.url === 'https://alive.example/')).toHaveLength(1);
    // The deletion propagates to this profile too.
    expect(bookmarks.nodes.has('101')).toBe(false);
    expect(bookmarks.nodes.has('100')).toBe(true);
  });
});

describe('dedupe over-deletion loop guards', () => {
  test('partial apply does not advance version or mark dirty (no subset push)', async () => {
    const serverNodes = [
      ...rootNodes(),
      { id: 'A', parentId: 'mysync-root-toolbar', title: 'X', url: 'https://x.example/', position: 0 },
      { id: 'K', parentId: 'mysync-root-toolbar', title: 'Keep', url: 'https://keep.example/', position: 1 }
    ];
    const { storage, bookmarks, api, manager } = await setup({
      server: fakeServer(6, serverNodes, ['B'])
    });
    bookmarks.add('100', '1', 'X', 'https://x.example/', 0);
    bookmarks.add('101', '1', 'Keep', 'https://keep.example/', 1);
    await storage.setBookmarkIdMaps({
      nativeToUUID: { 100: 'B', 101: 'K' },
      uuidToNative: { B: '100', K: '101' },
      slotOverride: {}
    });
    await storage.setBookmarkSyncState({
      lastServerVersion: 5, lastSyncedAt: Date.now(), localDirty: false,
      lastServerNodes: [...rootNodes(),
        { id: 'A', parentId: 'mysync-root-toolbar', title: 'X', url: 'https://x.example/', position: 0 },
        { id: 'B', parentId: 'mysync-root-toolbar', title: 'X', url: 'https://x.example/', position: 1 },
        { id: 'K', parentId: 'mysync-root-toolbar', title: 'Keep', url: 'https://keep.example/', position: 2 }]
    });
    const origCreate = bookmarks.create.getMockImplementation();
    bookmarks.create.mockImplementation(async (a) => {
      if (a.url === 'https://x.example/') throw new Error('Index out of bounds');
      return origCreate(a);
    });
    await manager.pull();
    manager.stopTimers();
    const state = await storage.getBookmarkSyncState();
    expect(state.lastError).toMatch(/^bookmark_apply_partial/);
    expect(state.localDirty).toBe(false);
    expect(state.lastServerVersion).toBe(5);
    // Next sync must pull/retry, never push the subset over the server.
    bookmarks.create.mockImplementation(origCreate);
    await manager.runSync();
    manager.stopTimers();
    const serverUrls = api.state.nodes.filter((n) => n.url).map((n) => n.url).sort();
    expect(serverUrls).toEqual(['https://keep.example/', 'https://x.example/']);
    expect(bookmarks.urls()).toEqual(serverUrls);
  });

  test('subset push is blocked when most of the base is missing locally', async () => {
    const base = [...rootNodes(), ...Array.from({ length: 10 }, (_, i) => ({
      id: 'N' + i, parentId: 'mysync-root-toolbar', title: 'N' + i,
      url: `https://n${i}.example/`, position: i
    }))];
    const { storage, bookmarks, api, manager } = await setup({
      server: fakeServer(6, base)
    });
    bookmarks.add('100', '1', 'N0', 'https://n0.example/', 0);
    await storage.setBookmarkIdMaps({
      nativeToUUID: { 100: 'N0' }, uuidToNative: { N0: '100' }, slotOverride: {}
    });
    await storage.setBookmarkSyncState({
      lastServerVersion: 6, lastSyncedAt: Date.now(), localDirty: true,
      lastServerNodes: base
    });
    await expect(manager.push()).rejects.toThrow(/missing most/);
    manager.stopTimers();
    expect(api.putBookmarks).not.toHaveBeenCalled();
    expect(api.state.nodes.filter((n) => n.url)).toHaveLength(10);
  });

  test('sweep rescues unmapped children of a doomed folder', async () => {
    const serverNodes = [
      ...rootNodes(),
      { id: 'F1', parentId: 'mysync-root-toolbar', title: 'F', url: null, position: 0 },
      { id: 'A', parentId: 'F1', title: 'X', url: 'https://x.example/', position: 0 }
    ];
    const { storage, bookmarks, manager } = await setup({
      server: fakeServer(6, serverNodes, ['F2', 'B'])
    });
    bookmarks.add('100', '1', 'F', undefined, 0);
    bookmarks.add('101', '100', 'X', 'https://x.example/', 0);
    bookmarks.add('102', '100', 'Unique', 'https://unique.example/', 1);
    await storage.setBookmarkIdMaps({
      nativeToUUID: { 100: 'F2', 101: 'B' },
      uuidToNative: { F2: '100', B: '101' },
      slotOverride: {}
    });
    await storage.setBookmarkSyncState({
      lastServerVersion: 5, lastSyncedAt: Date.now(), localDirty: false,
      lastServerNodes: [...rootNodes(),
        { id: 'F1', parentId: 'mysync-root-toolbar', title: 'F', url: null, position: 0 },
        { id: 'A', parentId: 'F1', title: 'X', url: 'https://x.example/', position: 0 },
        { id: 'F2', parentId: 'mysync-root-toolbar', title: 'F', url: null, position: 1 },
        { id: 'B', parentId: 'F2', title: 'X', url: 'https://x.example/', position: 0 }]
    });
    await manager.pull();
    manager.stopTimers();
    expect(bookmarks.urls()).toContain('https://unique.example/');
    expect(bookmarks.urls()).toContain('https://x.example/');
  });

  test('create index is clamped to the local child count', async () => {
    const { bookmarks, manager } = await setup();
    const uuidToNative = {};
    const nativeToUUID = {};
    await manager._create(
      { id: 'srv-a', title: 'A', url: 'https://a.example/' },
      '1', 99, uuidToNative, nativeToUUID
    );
    expect(bookmarks.create).toHaveBeenCalledWith(
      expect.objectContaining({ parentId: '1', index: 0 })
    );
  });
});
