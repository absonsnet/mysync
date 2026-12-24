// Pure popup tab-search helpers: multi-word matching, highlight
// segmentation, and the per-device / grouped layout plan. No DOM and no
// extension APIs here, so the popup rendering and the Jest tests share
// exactly the same rules. Loaded by the popup before popup.js.
(function (globalScope) {
  /** Split a raw search query into lower-case words (empty when blank). */
  function searchWords(query) {
    return String(query || '')
      .toLowerCase()
      .split(/\s+/)
      .filter(Boolean);
  }

  function normalizeTab(tab) {
    const t = tab || {};
    return {
      id: t.id != null ? t.id : (t.tabId != null ? t.tabId : null),
      url: t.url || '',
      title: t.title || '',
      faviconUrl: t.faviconUrl || t.favicon_url || t.favIconUrl || '',
      windowId: t.windowId != null ? t.windowId : (t.window_id != null ? t.window_id : 0)
    };
  }

  /**
   * A tab matches when every search word appears somewhere across its
   * title and URL (case-insensitive), so "github mysync" matches a tab
   * whose title has one word and whose URL has the other. A blank query
   * matches everything.
   */
  function tabMatchesSearch(tab, query) {
    const words = Array.isArray(query) ? query : searchWords(query);
    if (words.length === 0) {
      return true;
    }
    const n = normalizeTab(tab);
    const haystack = `${n.title} ${n.url}`.toLowerCase();
    return words.every((word) => haystack.includes(word));
  }

  /**
   * Split `text` into [{ text, matched }] segments for highlighting:
   * every case-insensitive occurrence of every search word is a matched
   * segment, overlapping/adjacent matches merge, and the original casing
   * is preserved. Joining the segment texts always yields `text`, so the
   * caller can build text nodes / <mark> elements without innerHTML.
   */
  function highlightSegments(text, query) {
    const value = String(text == null ? '' : text);
    const words = Array.isArray(query) ? query : searchWords(query);
    if (!value) {
      return [];
    }
    if (words.length === 0) {
      return [{ text: value, matched: false }];
    }
    const lower = value.toLowerCase();
    const ranges = [];
    for (const word of words) {
      if (!word) continue;
      let from = 0;
      for (;;) {
        const at = lower.indexOf(word, from);
        if (at === -1) break;
        ranges.push([at, at + word.length]);
        from = at + 1;
      }
    }
    if (ranges.length === 0) {
      return [{ text: value, matched: false }];
    }
    ranges.sort((a, b) => a[0] - b[0] || a[1] - b[1]);
    const merged = [ranges[0].slice()];
    for (const range of ranges.slice(1)) {
      const last = merged[merged.length - 1];
      if (range[0] <= last[1]) {
        last[1] = Math.max(last[1], range[1]);
      } else {
        merged.push(range.slice());
      }
    }
    const segments = [];
    let pos = 0;
    for (const [start, end] of merged) {
      if (start > pos) {
        segments.push({ text: value.slice(pos, start), matched: false });
      }
      segments.push({ text: value.slice(start, end), matched: true });
      pos = end;
    }
    if (pos < value.length) {
      segments.push({ text: value.slice(pos), matched: false });
    }
    return segments;
  }

  function groupTabsByWindow(tabs) {
    return (tabs || []).reduce((acc, tab) => {
      const key = String(normalizeTab(tab).windowId || 0);
      if (!acc[key]) {
        acc[key] = [];
      }
      acc[key].push(tab);
      return acc;
    }, {});
  }

  /**
   * Layout plan for one device's tabs. While searching, every match is
   * visible (the max-tabs cap applies only to the non-search view, so a
   * match can never be hidden by it) and a device with matches is
   * planned expanded. Without a search the cap trims the list and the
   * device starts collapsed (the popup may still restore a device the
   * user expanded earlier).
   */
  function planDeviceTabLayout(tabs, maxPerDevice, searchTerm) {
    const words = searchWords(searchTerm);
    const searching = words.length > 0;
    const all = tabs || [];
    const totalCount = all.length;
    const tabsFiltered = searching
      ? all.filter((tab) => tabMatchesSearch(tab, words))
      : all;
    const grouped = groupTabsByWindow(tabsFiltered);
    const windowKeys = Object.keys(grouped).sort((a, b) => {
      const na = Number(a);
      const nb = Number(b);
      if (Number.isFinite(na) && Number.isFinite(nb)) return na - nb;
      return String(a).localeCompare(String(b));
    });
    const ordinalMap = new Map();
    windowKeys.forEach((k, i) => ordinalMap.set(k, i + 1));

    const allInWindows = {};
    for (const wk of windowKeys) {
      allInWindows[wk] = (grouped[wk] || []).map((t) => normalizeTab(t));
    }

    // Cap bypass while searching: budget is effectively unlimited.
    let budget = searching ? Infinity : maxPerDevice;
    const visibleGrouped = {};
    let totalHidden = 0;
    let visibleCount = 0;
    for (const wk of windowKeys) {
      const list = grouped[wk] || [];
      if (budget <= 0) {
        totalHidden += list.length;
        continue;
      }
      const take = budget === Infinity ? list : list.slice(0, budget);
      visibleGrouped[wk] = take.map((t) => normalizeTab(t));
      visibleCount += take.length;
      totalHidden += list.length - take.length;
      budget -= take.length;
    }
    return {
      visibleGrouped,
      ordinalMap,
      allInWindows,
      totalHidden,
      visibleCount,
      searchTerm: searching ? words.join(' ') : '',
      words,
      searching,
      expanded: searching && tabsFiltered.length > 0,
      matchedCount: tabsFiltered.length,
      totalCount,
      windowKeys
    };
  }

  /**
   * Plan the popup's device groups for one render. `groups` is
   * [{ key, label, browser, isLocal, tabs }]. The local group ("This
   * device") joins only while searching; remote groups always show in
   * the non-search view (even with zero tabs, so an idle paired device
   * is distinguishable from a missing one). While searching, only
   * groups with matches survive and each is planned expanded. Returns
   * the surviving groups (each with its plan) plus overall counts.
   */
  function planTabSearchGroups(groups, maxPerDevice, searchTerm) {
    const words = searchWords(searchTerm);
    const searching = words.length > 0;
    const planned = [];
    let matchedCount = 0;
    let totalCount = 0;
    for (const group of groups || []) {
      if (group.isLocal && !searching) {
        continue;
      }
      const plan = planDeviceTabLayout(group.tabs || [], maxPerDevice, searchTerm);
      totalCount += plan.totalCount;
      if (searching && plan.matchedCount === 0) {
        continue;
      }
      matchedCount += plan.matchedCount;
      planned.push({ ...group, plan, expanded: plan.expanded });
    }
    return {
      searching,
      words,
      groups: planned,
      matchedCount,
      totalCount
    };
  }

  /**
   * Whether a group renders expanded: always while searching (matches
   * are visible without a click); otherwise only if the user expanded
   * it in the non-search view. Search-time toggles never write to
   * `expandedKeys`, so clearing a search restores the prior state.
   */
  function resolveGroupExpanded(plan, key, expandedKeys) {
    if (plan && plan.expanded) {
      return true;
    }
    if (!plan || plan.searching || !expandedKeys) {
      return false;
    }
    return typeof expandedKeys.has === 'function'
      ? expandedKeys.has(key)
      : expandedKeys.includes(key);
  }

  const tabSearch = {
    searchWords,
    normalizeTab,
    tabMatchesSearch,
    highlightSegments,
    groupTabsByWindow,
    planDeviceTabLayout,
    planTabSearchGroups,
    resolveGroupExpanded
  };

  globalScope.MySyncTabSearch = tabSearch;
})(typeof self !== 'undefined' ? self : window);
