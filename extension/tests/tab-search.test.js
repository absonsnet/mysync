/**
 * @jest-environment jsdom
 */

// Popup tab search (grouped by device): pure helpers in
// shared/tab-search.js — multi-word matching, highlight segmentation,
// cap bypass + auto-expand while searching, and the local
// "This device" group joining only during a search.

require('../shared/tab-search.js');

const search = global.MySyncTabSearch;

function tabs(n, prefix = 'Tab') {
  return Array.from({ length: n }, (_, i) => ({
    title: `${prefix} ${i}`,
    url: `https://example.com/${prefix.toLowerCase()}-${i}`,
    windowId: 1
  }));
}

describe('searchWords / tabMatchesSearch', () => {
  test('splits and lower-cases words, blank query has none', () => {
    expect(search.searchWords('  GitHub   MySync ')).toEqual(['github', 'mysync']);
    expect(search.searchWords('')).toEqual([]);
    expect(search.searchWords('   ')).toEqual([]);
    expect(search.searchWords(null)).toEqual([]);
  });

  test('multi-word: every word must match across title and URL', () => {
    const tab = { title: 'MySync releases', url: 'https://github.com/absonsnet/mysync' };
    expect(search.tabMatchesSearch(tab, 'github mysync')).toBe(true);
    expect(search.tabMatchesSearch(tab, 'releases github')).toBe(true);
    expect(search.tabMatchesSearch(tab, 'github gitlab')).toBe(false);
    expect(search.tabMatchesSearch(tab, 'mysync missing')).toBe(false);
  });

  test('matching is case-insensitive and blank matches everything', () => {
    const tab = { title: 'Hello World', url: 'https://Example.COM/Path' };
    expect(search.tabMatchesSearch(tab, 'HELLO example.com/path')).toBe(true);
    expect(search.tabMatchesSearch(tab, '')).toBe(true);
    expect(search.tabMatchesSearch({}, '')).toBe(true);
    expect(search.tabMatchesSearch({}, 'x')).toBe(false);
  });
});

describe('highlightSegments', () => {
  test('marks every word occurrence, preserving original casing', () => {
    expect(search.highlightSegments('GitHub MySync github', 'github mysync')).toEqual([
      { text: 'GitHub', matched: true },
      { text: ' ', matched: false },
      { text: 'MySync', matched: true },
      { text: ' ', matched: false },
      { text: 'github', matched: true }
    ]);
  });

  test('overlapping and adjacent matches merge into one segment', () => {
    expect(search.highlightSegments('mysync', 'mys ysync')).toEqual([
      { text: 'mysync', matched: true }
    ]);
    expect(search.highlightSegments('abcd', 'ab cd')).toEqual([
      { text: 'abcd', matched: true }
    ]);
  });

  test('no match / blank query returns the text unmarked; empty text none', () => {
    expect(search.highlightSegments('hello', 'xyz')).toEqual([
      { text: 'hello', matched: false }
    ]);
    expect(search.highlightSegments('hello', '')).toEqual([
      { text: 'hello', matched: false }
    ]);
    expect(search.highlightSegments('', 'x')).toEqual([]);
    expect(search.highlightSegments(null, 'x')).toEqual([]);
  });

  test('segments always reassemble into the original text (XSS-safe text)', () => {
    const text = '<script>alert(1)</script> mysync';
    const segments = search.highlightSegments(text, 'script mysync');
    expect(segments.map((s) => s.text).join('')).toBe(text);
    expect(segments.filter((s) => s.matched).map((s) => s.text))
      .toEqual(['script', 'script', 'mysync']);
  });
});

describe('planDeviceTabLayout', () => {
  test('non-search: cap trims, overflow counted, starts collapsed', () => {
    const plan = search.planDeviceTabLayout(tabs(60), 50, '');
    expect(plan.searching).toBe(false);
    expect(plan.expanded).toBe(false);
    expect(plan.matchedCount).toBe(60);
    expect(plan.totalCount).toBe(60);
    expect(plan.visibleCount).toBe(50);
    expect(plan.totalHidden).toBe(10);
  });

  test('searching: cap is bypassed so no match is hidden', () => {
    const many = tabs(80, 'Needle');
    const plan = search.planDeviceTabLayout(many, 10, 'needle');
    expect(plan.searching).toBe(true);
    expect(plan.matchedCount).toBe(80);
    expect(plan.visibleCount).toBe(80);
    expect(plan.totalHidden).toBe(0);
    const visible = Object.values(plan.visibleGrouped).flat();
    expect(visible).toHaveLength(80);
  });

  test('searching: device with matches is planned expanded, without is not', () => {
    const hit = search.planDeviceTabLayout(tabs(3, 'Alpha'), 50, 'alpha');
    expect(hit.expanded).toBe(true);
    const miss = search.planDeviceTabLayout(tabs(3, 'Alpha'), 50, 'beta');
    expect(miss.matchedCount).toBe(0);
    expect(miss.expanded).toBe(false);
  });

  test('multi-word filter keeps only tabs matching every word', () => {
    const list = [
      { title: 'GitHub MySync', url: 'https://github.com/x', windowId: 1 },
      { title: 'GitHub other', url: 'https://github.com/y', windowId: 1 },
      { title: 'MySync docs', url: 'https://example.com/mysync', windowId: 2 }
    ];
    const plan = search.planDeviceTabLayout(list, 50, 'github mysync');
    expect(plan.matchedCount).toBe(1);
    expect(plan.totalCount).toBe(3);
    expect(Object.values(plan.visibleGrouped).flat()[0].title).toBe('GitHub MySync');
  });
});

describe('planTabSearchGroups', () => {
  const groups = () => ([
    {
      key: '__local__',
      label: 'This device',
      isLocal: true,
      tabs: [
        { id: 11, title: 'Local GitHub', url: 'https://github.com/local', windowId: 5 },
        { id: 12, title: 'Local news', url: 'https://news.example/', windowId: 5 }
      ]
    },
    {
      key: 'dev-2',
      label: 'Desktop',
      isLocal: false,
      tabs: [
        { title: 'Remote GitHub', url: 'https://github.com/remote', windowId: 1 },
        { title: 'Remote mail', url: 'https://mail.example/', windowId: 1 }
      ]
    },
    {
      key: 'dev-3',
      label: 'Idle laptop',
      isLocal: false,
      tabs: []
    }
  ]);

  test('non-search: local group excluded, idle remote device kept, none expanded', () => {
    const planned = search.planTabSearchGroups(groups(), 50, '');
    expect(planned.searching).toBe(false);
    expect(planned.groups.map((g) => g.key)).toEqual(['dev-2', 'dev-3']);
    expect(planned.groups.every((g) => !g.expanded)).toBe(true);
  });

  test('searching: local group included first, matches expanded, empty groups dropped', () => {
    const planned = search.planTabSearchGroups(groups(), 50, 'github');
    expect(planned.searching).toBe(true);
    expect(planned.groups.map((g) => g.key)).toEqual(['__local__', 'dev-2']);
    expect(planned.groups.every((g) => g.expanded)).toBe(true);
    // Overall result count across devices, local included.
    expect(planned.matchedCount).toBe(2);
    expect(planned.totalCount).toBe(4);
    // Per-device matched/total for the count pill.
    expect(planned.groups[0].plan.matchedCount).toBe(1);
    expect(planned.groups[0].plan.totalCount).toBe(2);
    // Local tab identity survives normalisation for click-to-focus.
    const localVisible = Object.values(planned.groups[0].plan.visibleGrouped).flat();
    expect(localVisible[0].id).toBe(11);
    expect(localVisible[0].windowId).toBe(5);
  });

  test('searching with no matches anywhere yields no groups and a zero count', () => {
    const planned = search.planTabSearchGroups(groups(), 50, 'zzzz');
    expect(planned.groups).toEqual([]);
    expect(planned.matchedCount).toBe(0);
  });

  test('expanded state: search auto-expands, clearing restores prior toggles', () => {
    const userExpanded = new Set(['dev-3']);
    const searching = search.planTabSearchGroups(groups(), 50, 'github');
    for (const group of searching.groups) {
      expect(search.resolveGroupExpanded(group.plan, group.key, userExpanded)).toBe(true);
    }
    // The search render must not mutate the remembered state.
    expect([...userExpanded]).toEqual(['dev-3']);
    const cleared = search.planTabSearchGroups(groups(), 50, '');
    const byKey = Object.fromEntries(cleared.groups.map((g) => [g.key, g]));
    expect(search.resolveGroupExpanded(byKey['dev-2'].plan, 'dev-2', userExpanded)).toBe(false);
    expect(search.resolveGroupExpanded(byKey['dev-3'].plan, 'dev-3', userExpanded)).toBe(true);
  });

  test('clearing the search restores the non-search plan', () => {
    const during = search.planTabSearchGroups(groups(), 50, 'github');
    expect(during.groups.map((g) => g.key)).toContain('__local__');
    const cleared = search.planTabSearchGroups(groups(), 50, '');
    expect(cleared.searching).toBe(false);
    expect(cleared.groups.map((g) => g.key)).toEqual(['dev-2', 'dev-3']);
    expect(cleared.groups.every((g) => !g.expanded)).toBe(true);
  });
});
