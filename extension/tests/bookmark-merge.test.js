/**
 * @jest-environment jsdom
 */

// Three-way bookmark merge: the data-loss-critical core of bookmark sync.
// mergeBookmarkTrees(base, ours, theirs) -> { nodes, stats } where base is
// the tree at the version both sides branched from (null on first sync).

require('../src/background/bookmark-manager.js');

const merge = global.mergeBookmarkTrees;

const node = (id, overrides = {}) => ({
  id,
  parentId: 'mysync-root-toolbar',
  title: `Title ${id}`,
  url: `https://${id}.example/`,
  position: 0,
  ...overrides
});

const ids = (result) => result.nodes.map((n) => n.id).sort();
const byId = (result, id) => result.nodes.find((n) => n.id === id);

describe('mergeBookmarkTrees', () => {
  test('add/add: nodes created on both sides are both kept', () => {
    const base = [node('shared')];
    const ours = [node('shared'), node('local-new')];
    const theirs = [node('shared'), node('remote-new')];
    const result = merge(base, ours, theirs);
    expect(ids(result)).toEqual(['local-new', 'remote-new', 'shared']);
    expect(result.stats).toMatchObject({ kept: 1, fromLocal: 1, fromRemote: 1, deleted: 0, conflicts: 0 });
  });

  test('delete-vs-edit: deleted locally, edited remotely -> deletion wins', () => {
    // Verified semantics of mergeNodeTrees: a node in base but absent from
    // one side counts as deleted there, even if the other side edited it.
    const base = [node('a'), node('b')];
    const ours = [node('b')]; // we deleted a
    const theirs = [node('a', { title: 'Renamed remotely' }), node('b')];
    const result = merge(base, ours, theirs);
    expect(ids(result)).toEqual(['b']);
    expect(result.stats.deleted).toBe(1);
  });

  test('edit-vs-delete mirror: edited locally, deleted remotely -> deletion wins', () => {
    const base = [node('a'), node('b')];
    const ours = [node('a', { title: 'Renamed locally' }), node('b')];
    const theirs = [node('b')]; // other device deleted a
    const result = merge(base, ours, theirs);
    expect(ids(result)).toEqual(['b']);
    expect(result.stats.deleted).toBe(1);
  });

  test('deleted on both sides stays deleted; untouched nodes survive', () => {
    const base = [node('a'), node('b')];
    const result = merge(base, [node('b')], [node('b')]);
    expect(ids(result)).toEqual(['b']);
    // Absent from both sides: not iterated, so not counted as a deletion.
    expect(result.stats).toMatchObject({ kept: 1, deleted: 0 });
  });

  test('move on one side only (parentId change) is taken from that side', () => {
    const base = [node('a'), node('folder', { url: null, title: 'Folder' })];
    const ours = [node('a', { parentId: 'folder' }), node('folder', { url: null, title: 'Folder' })];
    const theirs = [node('a'), node('folder', { url: null, title: 'Folder' })];
    const result = merge(base, ours, theirs);
    expect(byId(result, 'a').parentId).toBe('folder');
    expect(result.stats.fromLocal).toBe(1);
    expect(result.stats.conflicts).toBe(0);
  });

  test('move on the remote side only is taken from the remote', () => {
    const base = [node('a')];
    const ours = [node('a')];
    const theirs = [node('a', { parentId: 'mysync-root-other', position: 3 })];
    const result = merge(base, ours, theirs);
    expect(byId(result, 'a')).toMatchObject({ parentId: 'mysync-root-other', position: 3 });
    expect(result.stats.fromRemote).toBe(1);
  });

  test('rename conflict on both sides: local edit wins, counted as conflict', () => {
    const base = [node('a', { title: 'Original' })];
    const ours = [node('a', { title: 'Local name' })];
    const theirs = [node('a', { title: 'Remote name' })];
    const result = merge(base, ours, theirs);
    expect(byId(result, 'a').title).toBe('Local name');
    expect(result.stats.conflicts).toBe(1);
  });

  test('one-side-only rename is taken from the side that changed it', () => {
    const base = [node('a', { title: 'Original' }), node('b', { title: 'Original B' })];
    const ours = [node('a', { title: 'Local rename' }), node('b', { title: 'Original B' })];
    const theirs = [node('a', { title: 'Original' }), node('b', { title: 'Remote rename' })];
    const result = merge(base, ours, theirs);
    expect(byId(result, 'a').title).toBe('Local rename');
    expect(byId(result, 'b').title).toBe('Remote rename');
    expect(result.stats).toMatchObject({ fromLocal: 1, fromRemote: 1, conflicts: 0 });
  });

  test('both sides making the identical change is kept, not a conflict', () => {
    const base = [node('a', { title: 'Original' })];
    const changed = node('a', { title: 'Same new name' });
    const result = merge(base, [changed], [{ ...changed }]);
    expect(byId(result, 'a').title).toBe('Same new name');
    expect(result.stats).toMatchObject({ kept: 1, conflicts: 0 });
  });

  test('no base (first sync): union, nothing is ever deleted', () => {
    const ours = [node('a'), node('only-local')];
    const theirs = [node('a'), node('only-remote')];
    for (const base of [null, undefined]) {
      const result = merge(base, ours, theirs);
      expect(ids(result)).toEqual(['a', 'only-local', 'only-remote']);
      expect(result.stats.deleted).toBe(0);
    }
  });

  test('no base with differing copies of one node: local wins as conflict', () => {
    const result = merge(null, [node('a', { title: 'Local' })], [node('a', { title: 'Remote' })]);
    expect(byId(result, 'a').title).toBe('Local');
    expect(result.stats.conflicts).toBe(1);
  });

  test('empty base array is a real base: absence means deleted', () => {
    // [] (synced-empty baseline after a purge) differs from null: a node
    // only on the server was created there; a node only local likewise.
    // Neither is in base, so both survive — but a node in a non-empty
    // base missing from one side is a deletion (covered above).
    const result = merge([], [node('local')], [node('remote')]);
    expect(ids(result)).toEqual(['local', 'remote']);
    expect(result.stats.deleted).toBe(0);
  });

  test('root slot nodes are preserved through the merge with their children', () => {
    const roots = [
      { id: 'mysync-root-toolbar', parentId: null, title: 'Toolbar', url: null, position: 0 },
      { id: 'mysync-root-other', parentId: null, title: 'Other', url: null, position: 1 },
      { id: 'mysync-root-menu', parentId: null, title: 'Menu', url: null, position: 2 }
    ];
    const base = [...roots, node('a')];
    const ours = [...roots, node('a'), node('local-new')];
    const theirs = [...roots, node('a', { title: 'Remote rename' })];
    const result = merge(base, ours, theirs);
    expect(ids(result)).toEqual([
      'a',
      'local-new',
      'mysync-root-menu',
      'mysync-root-other',
      'mysync-root-toolbar'
    ]);
    expect(byId(result, 'a').title).toBe('Remote rename');
    expect(byId(result, 'local-new').parentId).toBe('mysync-root-toolbar');
  });

  test('identical trees are kept whole', () => {
    const tree = [node('a'), node('b', { position: 1 }), node('c', { url: null, title: 'Folder' })];
    const result = merge(tree, tree.map((n) => ({ ...n })), tree.map((n) => ({ ...n })));
    expect(ids(result)).toEqual(['a', 'b', 'c']);
    expect(result.stats).toMatchObject({ kept: 3, deleted: 0, conflicts: 0 });
  });

  test('empty inputs merge to empty', () => {
    expect(merge(null, [], []).nodes).toEqual([]);
    expect(merge([], [], []).nodes).toEqual([]);
    expect(merge([node('a')], [], []).nodes).toEqual([]);
  });

  test('nodes without ids are ignored rather than crashing the merge', () => {
    const result = merge(null, [{ title: 'no id' }, node('a')], [null, node('b')]);
    expect(ids(result)).toEqual(['a', 'b']);
  });

  test('position-only reorder on one side is taken from that side', () => {
    const base = [node('a', { position: 0 }), node('b', { position: 1 })];
    const ours = [node('a', { position: 1 }), node('b', { position: 0 })];
    const theirs = [node('a', { position: 0 }), node('b', { position: 1 })];
    const result = merge(base, ours, theirs);
    expect(byId(result, 'a').position).toBe(1);
    expect(byId(result, 'b').position).toBe(0);
    expect(result.stats.conflicts).toBe(0);
  });
});
