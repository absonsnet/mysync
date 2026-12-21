/**
 * @jest-environment jsdom
 */

// Snapshot signature: the fingerprint that lets the fast sync loop skip
// redundant snapshot uploads while the user is idle. It must be stable
// for the same tab set (any order) and change when anything visible does.
require('../shared/policy.js');
require('../src/background/sync-manager.js');

const SyncManager = global.SyncManager;

function signature(tabs) {
  const manager = new SyncManager({ storage: {}, apiClient: {}, tabManager: {} });
  return manager.computeSnapshotSignature(tabs);
}

const tab = (tabId, url, title) => ({ tabId, url, title });

describe('computeSnapshotSignature', () => {
  test('empty / missing tab list signs as empty string', () => {
    expect(signature([])).toBe('');
    expect(signature(null)).toBe('');
    expect(signature(undefined)).toBe('');
  });

  test('is order-insensitive', () => {
    const a = tab(1, 'https://a.example/', 'A');
    const b = tab(2, 'https://b.example/', 'B');
    const c = tab(3, 'https://c.example/', 'C');
    expect(signature([a, b, c])).toBe(signature([c, a, b]));
    expect(signature([a, b, c])).not.toBe('');
  });

  test('changes when a title changes', () => {
    const before = [tab(1, 'https://a.example/', 'Loading…')];
    const after = [tab(1, 'https://a.example/', 'Loaded')];
    expect(signature(before)).not.toBe(signature(after));
  });

  test('changes when a URL changes (navigation)', () => {
    const before = [tab(1, 'https://a.example/', 'A')];
    const after = [tab(1, 'https://a.example/other', 'A')];
    expect(signature(before)).not.toBe(signature(after));
  });

  test('changes when the tab id changes (close + reopen same page)', () => {
    const before = [tab(1, 'https://a.example/', 'A')];
    const after = [tab(2, 'https://a.example/', 'A')];
    expect(signature(before)).not.toBe(signature(after));
  });

  test('changes when a tab is added or removed', () => {
    const one = [tab(1, 'https://a.example/', 'A')];
    const two = [tab(1, 'https://a.example/', 'A'), tab(2, 'https://b.example/', 'B')];
    expect(signature(one)).not.toBe(signature(two));
  });

  test('surrounding whitespace in url/title does not change the signature', () => {
    expect(signature([tab(1, ' https://a.example/ ', ' A ')]))
      .toBe(signature([tab(1, 'https://a.example/', 'A')]));
  });

  test('tab_id (server shape) and tabId (local shape) sign the same', () => {
    expect(signature([{ tab_id: 7, url: 'https://a.example/', title: 'A' }]))
      .toBe(signature([tab(7, 'https://a.example/', 'A')]));
  });
});
