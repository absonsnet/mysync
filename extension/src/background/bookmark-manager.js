/* global APIClient, APIError, StorageManager */
// Bookmark full-tree sync (portable UUID ids in the API for Chrome ↔ Firefox).
/* eslint-disable no-undef */
(function (globalScope) {
  const ext = typeof browser !== 'undefined' ? browser : chrome;

  /**
   * The permanent root folders ("Bookmarks bar", "Other bookmarks", …) have
   * different native ids in every browser and cannot be created, renamed, moved
   * or deleted. Giving them well-known slot ids lets Chrome and Firefox agree
   * on where a node belongs, instead of each
   * profile minting a random UUID for its own roots — which made every sync
   * re-create the other browser's roots as ordinary nested folders.
   */
  const ROOT_UUID_PREFIX = 'mysync-root-';

  /** Undo window for sync-initiated deletions. */
  const TRASH_TTL_MS = 30 * 24 * 60 * 60 * 1000;
  const TRASH_MAX_BATCHES = 20;

  /**
   * Empty-folder cleanup grace periods. A folder the user has just created
   * is usually about to be filled, and a folder emptied by a local delete or
   * move may be about to be refilled; automatic cleanup must not race either
   * intention. Manual cleanup ignores grace because the user previewed and
   * confirmed the exact folders.
   */
  const EMPTY_FOLDER_CREATED_GRACE_MS = 10 * 60 * 1000;
  const EMPTY_FOLDER_EMPTIED_GRACE_MS = 60 * 1000;
  const EMPTY_FOLDER_GRACE_KEY = 'bookmarkEmptyFolderGrace';

  /**
   * Native root ids are fixed per browser, so match on those rather than on
   * position under the root: Chrome has three roots and Firefox four, in a
   * different order, and pairing them by index put Chrome's bookmarks bar
   * opposite Firefox's Bookmarks Menu.
   */
  const ROOT_SLOT_BY_NATIVE = {
    // Chrome / Edge
    '1': 'toolbar',
    '2': 'other',
    '3': 'mobile',
    // Firefox
    toolbar_____: 'toolbar',
    unfiled_____: 'other',
    mobile______: 'mobile',
    menu________: 'menu'
  };

  /**
   * Canonical (browser-neutral) titles for root slots. Used when exporting
   * the tree so Chrome and Firefox push identical root titles and the merge
   * never sees a phantom conflict on root nodes.
   */
  const ROOT_CANONICAL_TITLE = {
    toolbar: 'Toolbar',
    other:   'Other',
    mobile:  'Mobile',
    menu:    'Menu'
  };

  /** Titles seen on legacy synced roots, for the one-time migration below. */
  const ROOT_SLOT_BY_TITLE = {
    'bookmarks bar': 'toolbar',
    'bookmarks toolbar': 'toolbar',
    favorites: 'toolbar',
    'favorites bar': 'toolbar',
    'other bookmarks': 'other',
    'bookmarks menu': 'menu',
    'mobile bookmarks': 'mobile',
    // canonical titles used by this version
    toolbar: 'toolbar',
    other: 'other',
    mobile: 'mobile',
    menu: 'menu'
  };

  function rootUUID(slot) {
    return `${ROOT_UUID_PREFIX}${slot}`;
  }

  function isRootUUID(id) {
    return typeof id === 'string' && id.startsWith(ROOT_UUID_PREFIX);
  }

  function rootSlotOf(id) {
    return isRootUUID(id) ? id.slice(ROOT_UUID_PREFIX.length) : null;
  }

  /** Extract `{version}` from the several shapes putBookmarks has returned. */
  function parseVersion(res) {
    if (res == null) {
      return 0;
    }
    if (typeof res === 'object') {
      return Number(res.version) || 0;
    }
    return Number(res) || 0;
  }

  /** Two nodes are "the same" when every synced field matches. */
  function sameNode(a, b) {
    if (!a || !b) {
      return false;
    }
    return (a.parentId || null) === (b.parentId || null) &&
      (a.title || '') === (b.title || '') &&
      (a.url || null) === (b.url || null) &&
      (a.position || 0) === (b.position || 0);
  }

  function indexById(nodes) {
    const m = new Map();
    for (const n of nodes || []) {
      if (n && n.id) {
        m.set(String(n.id), n);
      }
    }
    return m;
  }

  const DEFAULT_PORT_BY_SCHEME = { http: '80', https: '443', ws: '80', wss: '443', ftp: '21' };

  /**
   * Conservative URL normalisation for *matching* only (the stored URL is
   * never rewritten): scheme and host case, a default port, and a root
   * trailing slash are the only differences folded away, so
   * `HTTPS://Example.COM:443` matches `https://example.com/`. Path case,
   * non-root trailing slashes, query and fragment all stay significant —
   * folding any of those could conflate two different bookmarks. Parsed by
   * hand rather than with `new URL()`, whose constructor also resolves dot
   * segments and re-encodes characters, which is more than matching should
   * assume. Non-hierarchical URLs (javascript:, data:, place:, …) and
   * anything unparseable are returned verbatim.
   */
  function normalizeUrlForMatch(url) {
    const raw = String(url == null ? '' : url);
    const m = /^([A-Za-z][A-Za-z0-9+.-]*):\/\/([^/?#]*)([^?#]*)(\?[^#]*)?(#.*)?$/.exec(raw);
    if (!m) {
      return raw;
    }
    const scheme = m[1].toLowerCase();
    if (!Object.prototype.hasOwnProperty.call(DEFAULT_PORT_BY_SCHEME, scheme)) {
      return raw;
    }
    let authority = m[2];
    let userinfo = '';
    const at = authority.lastIndexOf('@');
    if (at >= 0) {
      userinfo = authority.slice(0, at + 1);
      authority = authority.slice(at + 1);
    }
    let host = authority;
    let port = '';
    if (authority.startsWith('[')) {
      const close = authority.indexOf(']');
      if (close >= 0) {
        host = authority.slice(0, close + 1);
        if (authority[close + 1] === ':') {
          port = authority.slice(close + 2);
        }
      }
    } else {
      const colon = authority.lastIndexOf(':');
      if (colon >= 0 && /^\d*$/.test(authority.slice(colon + 1))) {
        host = authority.slice(0, colon);
        port = authority.slice(colon + 1);
      }
    }
    if (port === DEFAULT_PORT_BY_SCHEME[scheme]) {
      port = '';
    }
    const path = m[3] === '/' ? '' : m[3];
    return `${scheme}://${userinfo}${host.toLowerCase()}${port ? `:${port}` : ''}${path}${m[4] || ''}${m[5] || ''}`;
  }

  /** Coerce a tombstone list (array/Set/undefined) to a Set of string ids. */
  function tombstoneSetOf(tombstones) {
    const out = new Set();
    if (!tombstones) {
      return out;
    }
    if (typeof tombstones === 'string') {
      out.add(tombstones);
      return out;
    }
    for (const id of tombstones) {
      if (id != null && String(id) !== '') {
        out.add(String(id));
      }
    }
    return out;
  }

  /**
   * Drop tombstoned nodes — and their descendants in the same list, whose
   * parent is gone — from a node list. A tombstone is the server saying
   * "this UUID was deleted"; keeping the node (or re-rooting its children
   * in the sanitiser) would resurrect it on the next upload.
   */
  function filterTombstoned(nodes, tombstones) {
    const dead = tombstoneSetOf(tombstones);
    const list = Array.isArray(nodes) ? nodes : [];
    if (dead.size === 0) {
      return list;
    }
    const byId = indexById(list);
    const isDead = (n) => {
      const seen = new Set();
      let cur = n;
      while (cur && cur.id != null && !seen.has(String(cur.id))) {
        if (dead.has(String(cur.id))) {
          return true;
        }
        seen.add(String(cur.id));
        cur = cur.parentId != null && cur.parentId !== '' ? byId.get(String(cur.parentId)) : null;
      }
      return false;
    };
    return list.filter((n) => n && !isDead(n));
  }

  /**
   * Enforce a 1:1 native <-> UUID id map, deterministically.
   *
   * The maps are two plain objects written by several paths; a collision
   * (two natives claiming one UUID, or the two directions disagreeing)
   * used to survive until upload, where the sanitiser silently dropped
   * the second native's node — that copy then never synced and nobody
   * could see why. Here every candidate pair from both directions is
   * ranked — a correct root pair first, then a pair both directions agree
   * on, then a one-direction-only pair, ties broken by UUID then native
   * id — and accepted greedily while both ends are unclaimed. A rejected
   * native is left *unmapped*, not deleted: the next tree build mints it
   * a fresh UUID (or content adoption re-links it), so the copy becomes
   * visible to sync instead of being hidden. A rejected UUID is likewise
   * left unmapped for adoption/creation on the next apply.
   *
   * @returns {{nativeToUUID: object, uuidToNative: object, repaired: number}}
   */
  function repairIdMaps(nativeToUUID, uuidToNative) {
    const pairs = new Map(); // "native\0uuid" -> {native, uuid, sources}
    const add = (native, uuid) => {
      if (native == null || uuid == null) {
        return;
      }
      const n = String(native);
      const u = String(uuid);
      if (n === '' || u === '') {
        return;
      }
      const key = `${n}\0${u}`;
      const existing = pairs.get(key);
      if (existing) {
        existing.sources++;
      } else {
        pairs.set(key, { native: n, uuid: u, sources: 1 });
      }
    };
    for (const [native, uuid] of Object.entries(nativeToUUID || {})) {
      add(native, uuid);
    }
    for (const [uuid, native] of Object.entries(uuidToNative || {})) {
      add(native, uuid);
    }
    const rank = (p) => {
      const slot = rootSlotOf(p.uuid);
      if (slot && ROOT_SLOT_BY_NATIVE[p.native] === slot) {
        return 3; // the browser's own root for this slot: untouchable
      }
      if (slot || ROOT_SLOT_BY_NATIVE[p.native]) {
        // A root id paired with the wrong partner ranks last, unless both
        // directions agree (an unknown browser's own root slot, seeded
        // before repair, looks exactly like that).
        return p.sources >= 2 ? 2 : 0;
      }
      return p.sources >= 2 ? 2 : 1;
    };
    const ordered = [...pairs.values()].sort((a, b) =>
      rank(b) - rank(a) ||
      (a.uuid < b.uuid ? -1 : a.uuid > b.uuid ? 1 : 0) ||
      (a.native < b.native ? -1 : a.native > b.native ? 1 : 0));
    const outNative = {};
    const outUUID = {};
    let repaired = 0;
    for (const p of ordered) {
      if (outNative[p.native] || outUUID[p.uuid]) {
        repaired++;
        continue;
      }
      outNative[p.native] = p.uuid;
      outUUID[p.uuid] = p.native;
    }
    if (repaired > 0) {
      logger.warn('Bookmark id-map repair: dropped', repaired, 'colliding mapping(s); affected copies will re-link or mint fresh ids');
    }
    return { nativeToUUID: outNative, uuidToNative: outUUID, repaired };
  }

  /**
   * Three-way merge of two bookmark trees, the way a sync engine is supposed to
   * settle a version conflict: per node, not per tree.
   *
   * `base` is the tree as it stood at the version both sides branched from (the
   * snapshot we keep after every successful push/pull). It is what makes
   * "missing" distinguishable from "deleted": a node absent from one side but
   * present in base was deleted there, while one absent from base was created
   * on the other side. With no base (first sync after an install) nothing is
   * ever treated as a deletion and the merge degrades to a safe union.
   *
   * Only a node edited on *both* sides since base is a genuine conflict, and
   * there the local edit wins — deterministically, and without discarding
   * anything the other device did to any other node.
   *
   * @param {Array|null} base
   * @param {Array} ours local tree
   * @param {Array} theirs server tree
   * @param {Array|Set} [tombstones] UUIDs the server reports as deleted;
   *   dropped from all three sides so a merge can never re-upload one.
   */
  function mergeNodeTrees(base, ours, theirs, tombstones) {
    const hasBase = Array.isArray(base);
    const B = indexById(hasBase ? filterTombstoned(base, tombstones) : []);
    const O = indexById(filterTombstoned(ours, tombstones));
    const T = indexById(filterTombstoned(theirs, tombstones));
    const out = [];
    const stats = { kept: 0, fromLocal: 0, fromRemote: 0, deleted: 0, conflicts: 0 };

    const ids = new Set([...O.keys(), ...T.keys()]);
    for (const id of ids) {
      const o = O.get(id);
      const t = T.get(id);
      const b = hasBase ? B.get(id) : undefined;

      if (o && t) {
        if (sameNode(o, t)) {
          out.push(o);
          stats.kept++;
        } else if (b && sameNode(b, t)) {
          out.push(o); // only we changed it
          stats.fromLocal++;
        } else if (b && sameNode(b, o)) {
          out.push(t); // only the other device changed it
          stats.fromRemote++;
        } else {
          out.push(o); // both changed it — local edit wins
          stats.conflicts++;
        }
        continue;
      }
      if (o && !t) {
        if (b) {
          stats.deleted++; // the other device deleted it
        } else {
          out.push(o); // we created it
          stats.fromLocal++;
        }
        continue;
      }
      if (t && !o) {
        if (b) {
          stats.deleted++; // we deleted it
        } else {
          out.push(t); // the other device created it
          stats.fromRemote++;
        }
      }
    }
    return { nodes: out, stats };
  }

  /**
   * Cap on the merge-base snapshot we keep in extension storage. Beyond this a
   * tree is large enough that persisting a second copy is the bigger problem;
   * the merge falls back to its no-base union behaviour, which never deletes.
   *
   * KNOWN LIMIT: for trees over 20,000 nodes there is no merge base, so a
   * conflict merge cannot distinguish "deleted on the other device" from
   * "created here" and keeps both — deletions can resurrect after a
   * conflict. That is the safe direction (nothing is lost), but very large
   * trees should expect deleted bookmarks to occasionally reappear.
   */
  const SNAPSHOT_MAX_NODES = 20000;

  /** Trim a node list down to just the fields the merge compares. */
  function snapshotNodes(nodes) {
    if (!Array.isArray(nodes) || nodes.length > SNAPSHOT_MAX_NODES) {
      return null;
    }
    return nodes.map((n) => ({
      id: n.id,
      parentId: n.parentId != null && n.parentId !== '' ? n.parentId : null,
      title: n.title || '',
      url: n.url != null && n.url !== '' ? n.url : null,
      position: n.position || 0
    }));
  }

  function newUUID() {
    if (globalScope.crypto && typeof globalScope.crypto.randomUUID === 'function') {
      return globalScope.crypto.randomUUID();
    }
    return `bs-${Date.now()}-${Math.random().toString(16).slice(2)}`;
  }

  class BookmarkManager {
    constructor(service) {
      this.service = service;
      this.api = service.apiClient;
      this.storage = service.storage;
      this.ext = service.ext;
      this._debounce = null;
      this._pushInFlight = null;
      this._listenersAttached = false;
      /**
       * Promise-chain lock serializing push/pull/apply/restore/resolve.
       * Without it a pull-apply could interleave with a push built from the
       * pre-apply tree, and the two would fight over the id maps.
       */
      this._syncChain = Promise.resolve();
      this._applyingTimer = null;
      /**
       * A bookmark event arrived while _applying was set. It may be our own
       * apply echo or a genuine user edit in that window; after the guard
       * expires the local tree is compared with the merge base to tell which
       * (see _checkDirtyAfterApply), so user edits are not eaten.
       */
      this._editDuringApply = false;
      /**
       * True while applyFromServer() is mutating the local tree. Our own
       * create/move/update/remove calls fire the same onCreated/onRemoved/
       * onChanged/onMoved listeners we use to detect *user* edits, so without
       * this flag every pull echoes straight back out as a push.
       */
      this._applying = false;
      /**
       * Bumped on every local bookmark event. _doPush() captures it before it
       * builds the payload and only clears localDirty if it is unchanged when
       * the upload lands, so an edit made *during* a push is not marked synced.
       */
      this._dirtyToken = 0;
      this._emptyFolderCleanupTimer = null;
    }

    _withSyncLock(fn) {
      const run = () => fn();
      const result = this._syncChain.then(run, run);
      this._syncChain = result.then(
        () => {},
        () => {}
      );
      return result;
    }

    /** Stop pending debounce/apply-guard timers (reset paths). */
    stopTimers() {
      if (this._debounce) {
        clearTimeout(this._debounce);
        this._debounce = null;
      }
      if (this._applyingTimer) {
        clearTimeout(this._applyingTimer);
        this._applyingTimer = null;
      }
      if (this._emptyFolderCleanupTimer) {
        clearTimeout(this._emptyFolderCleanupTimer);
        this._emptyFolderCleanupTimer = null;
      }
      this._applying = false;
      this._editDuringApply = false;
    }

    hasBookmarksAPI() {
      return !!(this.ext && this.ext.bookmarks && typeof this.ext.bookmarks.getTree === 'function');
    }

    /**
     * This profile has never completed a bookmark sync: no base snapshot,
     * no server version, never synced. Its local UUIDs (if any were minted
     * by an earlier failed attempt) have never reached the server, so they
     * are provisional and may be replaced by adoption.
     */
    _isFirstSync(st) {
      return !!st && st.lastSyncedAt == null && !st.lastServerNodes &&
        !(Number(st.lastServerVersion) > 0);
    }

    /**
     * Merge server-reported tombstones into the persisted set and return
     * the full set. Persisting matters: a later push runs before the next
     * pull, and without the remembered set it would re-upload a local copy
     * the server already told us was deleted. Capped (most recent kept) so
     * the state cannot grow without bound; the server phase that sends
     * tombstones owns their expiry.
     */
    async _rememberTombstones(tombstones) {
      const st = await this.storage.getBookmarkSyncState();
      const known = Array.isArray(st.bookmarkTombstones) ? st.bookmarkTombstones.map(String) : [];
      const merged = [...known];
      const seen = new Set(known);
      for (const id of tombstoneSetOf(tombstones)) {
        if (!seen.has(id)) {
          seen.add(id);
          merged.push(id);
        }
      }
      const capped = merged.slice(-20000);
      if (capped.length !== known.length) {
        await this.storage.setBookmarkSyncState({ bookmarkTombstones: capped });
      }
      return new Set(capped);
    }

    /**
     * Load the id maps, repair them to 1:1, content-adopt `serverNodes`
     * onto matching local nodes, and persist. Returns how many server
     * nodes were adopted. `protectedUUIDs` are UUIDs already known to the
     * server/base: a local node mapped to one of those is never re-linked
     * to a different server node, while a local node mapped to an unknown
     * (provisional, never-uploaded) UUID may be.
     */
    async _adoptServerNodes(serverNodes, protectedUUIDs) {
      const maps = await this.storage.getBookmarkIdMaps();
      let nativeToUUID = { ...(maps.nativeToUUID || {}) };
      let uuidToNative = { ...(maps.uuidToNative || {}) };
      const slotOverride = { ...(maps.slotOverride || {}) };
      await this._seedRootMappings(nativeToUUID, uuidToNative);
      ({ nativeToUUID, uuidToNative } = repairIdMaps(nativeToUUID, uuidToNative));
      const adopted = await this._adoptByContent(serverNodes, nativeToUUID, uuidToNative, {
        slotOverride,
        protectedUUIDs
      });
      ({ nativeToUUID, uuidToNative } = repairIdMaps(nativeToUUID, uuidToNative));
      await this.storage.setBookmarkIdMaps({ nativeToUUID, uuidToNative, slotOverride });
      return adopted;
    }

    /**
     * Split a server node list into live nodes and tombstoned nodes (the
     * latter including descendants of a tombstoned folder). The dead list
     * is kept for content adoption: a local copy of a deleted bookmark is
     * adopted onto the tombstoned UUID so upload filtering and the orphan
     * sweep can act on it, instead of it minting a fresh UUID and
     * resurrecting the bookmark.
     */
    _splitTombstoned(nodes, tombstones) {
      const list = Array.isArray(nodes) ? nodes : [];
      const live = filterTombstoned(list, tombstones);
      const liveSet = new Set(live);
      return { live, dead: list.filter((n) => n && !liveSet.has(n)) };
    }

    /** UUIDs that must not be re-linked away: the server tree plus the base. */
    _protectedUUIDs(serverNodes, st, tombstones) {
      const dead = tombstoneSetOf(tombstones);
      const out = new Set();
      for (const n of serverNodes || []) {
        if (n && n.id && !dead.has(String(n.id))) out.add(String(n.id));
      }
      for (const n of (st && st.lastServerNodes) || []) {
        if (n && n.id && !dead.has(String(n.id))) out.add(String(n.id));
      }
      return out;
    }

    async initialize() {
      if (!this.hasBookmarksAPI()) {
        return;
      }
      await this._migrateConflictDefault();
      await this.setupAlarm();
      this.attachListeners();
    }

    /**
     * "Ask me" was the old default, and it fired on version bumps no user had
     * caused. Now that conflicts merge, move profiles that never chose anything
     * else onto the merging default — once, so an explicit later choice sticks.
     */
    async _migrateConflictDefault() {
      try {
        if (await this.storage.get('bookmarkConflictMergeMigration', false)) {
          return;
        }
        await this.storage.set('bookmarkConflictMergeMigration', true);
        const c = await this.storage.getConfig();
        if (!c.bookmarkConflictAction || c.bookmarkConflictAction === 'prompt') {
          await this.storage.setConfig({ bookmarkConflictAction: 'auto_merge' });
        }
      } catch (e) {
        logger.warn('BookmarkManager: conflict-default migration', e);
      }
    }

    async setupAlarm() {
      try {
        await this.ext.alarms.clear('bookmarkSync');
        const c = await this.storage.getConfig();
        if (c.bookmarkSyncEnabled === false || !c.serverUrl || !c.deviceToken) {
          return;
        }
        // 15 minutes between polls meant a bookmark added on one device could sit
        // invisible on the others for a quarter of an hour, and gave local edits a
        // long window in which to diverge from the server. Poll soon after start-up
        // and every few minutes after that.
        this.ext.alarms.create('bookmarkSync', { delayInMinutes: 0.5, periodInMinutes: 5 });
      } catch (e) {
        logger.warn('BookmarkManager: could not set alarm', e);
      }
    }

    attachListeners() {
      if (!this.hasBookmarksAPI()) {
        return;
      }
      if (this._listenersAttached) {
        return;
      }
      this._listenersAttached = true;
      const b = this.ext.bookmarks;
      const onChange = () => this.scheduleDebounce();
      b.onCreated.addListener((id, bookmark) => {
        if (!this._applying) {
          void this._noteBookmarkCreated(id, bookmark).catch((e) =>
            logger.warn('Empty-folder grace record failed', e));
        }
        onChange();
      });
      b.onRemoved.addListener((id, removeInfo) => {
        if (!this._applying && removeInfo && removeInfo.parentId != null) {
          void this._setEmptyFolderGrace(
            removeInfo.parentId, EMPTY_FOLDER_EMPTIED_GRACE_MS
          ).catch((e) => logger.warn('Empty-folder grace record failed', e));
        }
        void this.onNativeRemoved(id);
        onChange();
      });
      b.onChanged.addListener(onChange);
      b.onMoved.addListener((id, moveInfo) => {
        if (!this._applying && moveInfo) {
          if (moveInfo.oldParentId != null &&
              String(moveInfo.oldParentId) !== String(moveInfo.parentId)) {
            void this._setEmptyFolderGrace(
              moveInfo.oldParentId, EMPTY_FOLDER_EMPTIED_GRACE_MS
            ).catch((e) => logger.warn('Empty-folder grace record failed', e));
          }
          if (moveInfo.parentId != null) {
            void this._clearEmptyFolderGrace([moveInfo.parentId]).catch((e) =>
              logger.warn('Empty-folder grace clear failed', e));
          }
        }
        onChange();
      });
    }

    async onNativeRemoved(nativeId) {
      // Removals we performed ourselves are already reflected in the in-memory
      // maps applyFromServer is holding; writing storage here would race with
      // its final setBookmarkIdMaps() and resurrect stale entries. But a user
      // removal in the same window must not be eaten either: flag it, and the
      // post-apply dirty check reconciles maps and marks dirty if the tree
      // really diverged from the merge base.
      if (this._applying) {
        this._editDuringApply = true;
        return;
      }
      const s = String(nativeId);
      const maps = await this.storage.getBookmarkIdMaps();
      const nativeToUUID = { ...(maps.nativeToUUID || {}) };
      const uuidToNative = { ...(maps.uuidToNative || {}) };
      const u = nativeToUUID[s];
      if (u) {
        delete nativeToUUID[s];
        // Only clear the reverse entry if it points at the removed native;
        // if a colliding second native claimed the same UUID, repair below
        // lets that surviving copy take the mapping over instead of
        // stranding it.
        if (uuidToNative[u] && String(uuidToNative[u]) === s) {
          delete uuidToNative[u];
        }
        const repaired = repairIdMaps(nativeToUUID, uuidToNative);
        await this.storage.setBookmarkIdMaps({
          nativeToUUID: repaired.nativeToUUID,
          uuidToNative: repaired.uuidToNative,
          slotOverride: maps.slotOverride || {}
        });
      }
    }

    _isFolderNode(node) {
      if (!node || node.url) {
        return false;
      }
      if (node.type) {
        return node.type === 'folder';
      }
      // Chrome folders carry a children array (possibly empty); bookmarks
      // and separators do not. Firefox also exposes type:'folder' above.
      return Array.isArray(node.children);
    }

    async _getEmptyFolderGrace() {
      const raw = await this.storage.get(EMPTY_FOLDER_GRACE_KEY, {});
      const now = Date.now();
      const grace = {};
      if (raw && typeof raw === 'object' && !Array.isArray(raw)) {
        for (const [id, until] of Object.entries(raw)) {
          const expiry = Number(until);
          if (Number.isFinite(expiry) && expiry > now) {
            grace[String(id)] = expiry;
          }
        }
      }
      return grace;
    }

    async _setEmptyFolderGrace(nativeId, durationMs) {
      if (nativeId == null || ROOT_SLOT_BY_NATIVE[String(nativeId)]) {
        return;
      }
      const grace = await this._getEmptyFolderGrace();
      const id = String(nativeId);
      grace[id] = Math.max(grace[id] || 0, Date.now() + durationMs);
      await this.storage.set(EMPTY_FOLDER_GRACE_KEY, grace);
    }

    async _clearEmptyFolderGrace(nativeIds) {
      const grace = await this._getEmptyFolderGrace();
      let changed = false;
      for (const nativeId of nativeIds || []) {
        if (Object.prototype.hasOwnProperty.call(grace, String(nativeId))) {
          delete grace[String(nativeId)];
          changed = true;
        }
      }
      if (changed) {
        await this.storage.set(EMPTY_FOLDER_GRACE_KEY, grace);
      }
    }

    async _noteBookmarkCreated(nativeId, bookmark) {
      if (bookmark && bookmark.parentId != null) {
        await this._clearEmptyFolderGrace([bookmark.parentId]);
      }
      if (this._isFolderNode(bookmark)) {
        await this._setEmptyFolderGrace(nativeId, EMPTY_FOLDER_CREATED_GRACE_MS);
      }
    }

    /**
     * Collect folders with zero descendants. A folder containing only
     * empty subfolders is itself empty, so nested shells cascade in one
     * pass. Permanent roots are never candidates; any descendant at all
     * (bookmark, separator, or other node) preserves its ancestors.
     */
    _collectEmptyFolders(tree, grace, ignoreGrace) {
      const candidates = [];
      const now = Date.now();
      const visit = (node, path, isRootLevel) => {
        if (!node) {
          return false;
        }
        const children = Array.isArray(node.children) ? node.children : [];
        const title = node.title || '';
        const here = path ? `${path} / ${title}` : title;
        let hasContent = false;
        for (const child of children) {
          if (visit(child, here, false)) {
            hasContent = true;
          }
        }
        const nativeId = node.id != null ? String(node.id) : '';
        const graceProtected = !ignoreGrace && grace &&
          Number(grace[nativeId]) > now;
        if (!isRootLevel && nativeId && nativeId !== '0' &&
            !ROOT_SLOT_BY_NATIVE[nativeId] && this._isFolderNode(node) &&
            !hasContent && !graceProtected) {
          candidates.push({
            id: nativeId,
            parentId: node.parentId != null ? String(node.parentId) : null,
            title,
            path: here
          });
        }
        // Content means anything that is not itself an empty folder:
        // bookmarks, separators, and folders holding either. A
        // grace-protected empty folder also counts, so removing an
        // ancestor shell cannot delete it indirectly.
        return hasContent || graceProtected || !this._isFolderNode(node);
      };
      const roots = tree && tree[0] && Array.isArray(tree[0].children)
        ? tree[0].children : [];
      for (const root of roots) {
        visit(root, '', true);
      }
      return candidates;
    }

    /** Preview every empty folder, including grace-protected ones. */
    async previewEmptyFolders() {
      return this._withSyncLock(async () => {
        if (!this.hasBookmarksAPI()) {
          return { count: 0, folders: [] };
        }
        const tree = await this.ext.bookmarks.getTree();
        const folders = this._collectEmptyFolders(tree, {}, true);
        return { count: folders.length, folders };
      });
    }

    _emptyFolderCleanupAllowed(config, manual) {
      if (manual) {
        return true;
      }
      // Download-only is the one mode automatic cleanup must not run
      // in: the next pull would recreate every folder it removed.
      // With sync disabled it still cleans locally and leaves the
      // deletion dirty for whenever sync is re-enabled.
      return config.autoRemoveEmptyBookmarkFolders === true &&
        config.bookmarkSyncDirection !== 'download_only';
    }

    /**
     * Remove empty folders while the sync lock is held. Deletions are
     * recorded by UUID in pendingEmptyFolderDeletions until a push lands:
     * that record is what lets a legitimate folder-only deletion (even
     * most of a tree made of empty shells) past the subset-push guard,
     * while unexplained missing bookmarks still trip it. The full-tree
     * push then propagates the deletion like any other; a folder another
     * device has since filled merges back with its contents.
     */
    async _removeEmptyFoldersLocked(opts) {
      const manual = !!(opts && opts.manual);
      if (!this.hasBookmarksAPI()) {
        return { removed: 0, folders: [] };
      }
      const config = await this.storage.getConfig();
      if (!this._emptyFolderCleanupAllowed(config, manual)) {
        return { removed: 0, folders: [], skipped: true };
      }
      const tree = await this.ext.bookmarks.getTree();
      const grace = manual ? {} : await this._getEmptyFolderGrace();
      let candidates = this._collectEmptyFolders(tree, grace, manual);
      if (opts && Array.isArray(opts.ids)) {
        const wanted = new Set(opts.ids.map(String));
        candidates = candidates.filter((folder) => wanted.has(folder.id));
      }
      if (candidates.length === 0) {
        return { removed: 0, folders: [] };
      }

      const candidateIds = new Set(candidates.map((folder) => folder.id));
      const topmost = candidates.filter(
        (folder) => !candidateIds.has(folder.parentId)
      );
      await this._trashSubtrees(topmost.map((folder) => folder.id));

      const removedIds = new Set();
      const wasApplying = this._applying;
      this._applying = true;
      try {
        for (const folder of topmost) {
          try {
            await this.ext.bookmarks.removeTree(folder.id);
            // Every candidate in this shell went with the topmost folder.
            const stack = [folder.id];
            const childrenByParent = new Map();
            for (const candidate of candidates) {
              if (!childrenByParent.has(candidate.parentId)) {
                childrenByParent.set(candidate.parentId, []);
              }
              childrenByParent.get(candidate.parentId).push(candidate.id);
            }
            while (stack.length > 0) {
              const id = stack.pop();
              removedIds.add(id);
              for (const childId of childrenByParent.get(id) || []) {
                stack.push(childId);
              }
            }
          } catch (e) {
            logger.warn('Empty-folder remove failed', e);
          }
        }
      } finally {
        if (wasApplying) {
          this._applying = true;
        } else if (removedIds.size > 0) {
          // Hold the echo guard briefly past the removals, as apply does:
          // onRemoved events arrive a tick after removeTree resolves and
          // must not be mistaken for a fresh user edit (or record grace
          // for a parent this cleanup just emptied).
          this._applying = true;
          this._editDuringApply = false;
          if (this._applyingTimer) {
            clearTimeout(this._applyingTimer);
          }
          this._applyingTimer = setTimeout(() => {
            this._applyingTimer = null;
            this._applying = false;
            void this._checkDirtyAfterApply().catch((e) =>
              logger.warn('Bookmark post-cleanup dirty check', e));
          }, 3000);
        } else {
          this._applying = false;
        }
      }
      const removed = candidates.filter((folder) => removedIds.has(folder.id));
      if (removed.length === 0) {
        return { removed: 0, folders: [] };
      }

      const maps = await this.storage.getBookmarkIdMaps();
      const nativeToUUID = { ...(maps.nativeToUUID || {}) };
      const uuidToNative = { ...(maps.uuidToNative || {}) };
      const slotOverride = { ...(maps.slotOverride || {}) };
      const removedUUIDs = [];
      for (const folder of removed) {
        const uuid = nativeToUUID[folder.id];
        if (uuid && !isRootUUID(uuid)) {
          removedUUIDs.push(String(uuid));
          if (String(uuidToNative[uuid]) === folder.id) {
            delete uuidToNative[uuid];
          }
          delete slotOverride[uuid];
        }
        delete nativeToUUID[folder.id];
      }
      await this.storage.setBookmarkIdMaps({ nativeToUUID, uuidToNative, slotOverride });
      await this._clearEmptyFolderGrace(removed.map((folder) => folder.id));

      const st = await this.storage.getBookmarkSyncState();
      const pending = new Set(
        (Array.isArray(st.pendingEmptyFolderDeletions)
          ? st.pendingEmptyFolderDeletions : []).map(String)
      );
      for (const uuid of removedUUIDs) {
        pending.add(uuid);
      }
      this._dirtyToken++;
      await this.storage.setBookmarkSyncState({
        pendingEmptyFolderDeletions: [...pending].slice(-20000),
        localDirty: true
      });
      logger.info('Removed', removed.length, 'empty bookmark folder(s)');
      return { removed: removed.length, folders: removed };
    }

    /**
     * Manual cleanup (previewed/confirmed in options) or an automatic
     * pass. Pushes immediately when this browser is allowed to upload;
     * otherwise the deletion stays dirty for the next permitted sync.
     */
    async removeEmptyFolders(opts) {
      return this._withSyncLock(async () => {
        const result = await this._removeEmptyFoldersLocked(opts || {});
        if (result.removed > 0) {
          const config = await this.storage.getConfig();
          if (config.bookmarkSyncEnabled !== false &&
              config.bookmarkSyncDirection !== 'download_only' &&
              config.serverUrl && config.deviceToken) {
            await this._pushLocked();
          }
        }
        return result;
      });
    }

    /**
     * A folder deleted here as empty may have been filled on another
     * device before the deletion pushed. The three-way merge deletes the
     * folder node (absent locally, present in base) but keeps the new
     * child, whose parent would then be missing. Restore any pending
     * empty-folder deletion that merged content still references.
     */
    _restoreFilledEmptyFolders(nodes, referenceNodes, pendingIds) {
      const pending = new Set((pendingIds || []).map(String));
      if (pending.size === 0) {
        return nodes;
      }
      const out = [...(nodes || [])];
      const present = new Set(out.map((n) => String(n.id)));
      const reference = indexById(referenceNodes || []);
      let changed = true;
      while (changed) {
        changed = false;
        for (const node of [...out]) {
          const parentId = node && node.parentId != null ? String(node.parentId) : '';
          if (parentId && pending.has(parentId) && !present.has(parentId) &&
              reference.has(parentId)) {
            out.push(reference.get(parentId));
            present.add(parentId);
            changed = true;
          }
        }
      }
      return out;
    }

    _scheduleEmptyFolderCleanup() {
      if (this._emptyFolderCleanupTimer) {
        clearTimeout(this._emptyFolderCleanupTimer);
      }
      // Wait out the emptied-folder grace period: if the user refills the
      // folder, the pass finds it non-empty and does nothing.
      this._emptyFolderCleanupTimer = setTimeout(() => {
        this._emptyFolderCleanupTimer = null;
        void this.removeEmptyFolders({ manual: false }).catch((e) =>
          logger.warn('Automatic empty-folder cleanup failed', e));
      }, EMPTY_FOLDER_EMPTIED_GRACE_MS + 1000);
    }

    scheduleDebounce() {
      if (this._applying) {
        // Possibly our own apply echo, possibly a user edit landing during
        // the apply. Flag it; _checkDirtyAfterApply decides by comparing
        // the tree with the merge base once the guard expires.
        this._editDuringApply = true;
        return;
      }
      if (this._debounce) {
        clearTimeout(this._debounce);
      }
      this._debounce = setTimeout(() => {
        this._debounce = null;
        void this.markDirtyAndSync();
      }, 1500);
    }

    async markDirtyAndSync() {
      this._dirtyToken++;
      await this.storage.setBookmarkSyncState({ localDirty: true });
      const c = await this.storage.getConfig();
      if (this._emptyFolderCleanupAllowed(c, false)) {
        this._scheduleEmptyFolderCleanup();
      }
      if (c.bookmarkSyncEnabled === false) {
        return;
      }
      if (c.bookmarkSyncDirection === 'upload_only' || c.bookmarkSyncDirection === 'bidirectional') {
        void this.push().catch((e) => logger.warn('Bookmark push', e));
      }
    }

    async runSync() {
      return this._withSyncLock(() => this._runSyncLocked());
    }

    async _runSyncLocked() {
      if (!this.hasBookmarksAPI()) {
        return;
      }
      const c = await this.storage.getConfig();
      if (!c.serverUrl || !c.deviceToken) {
        return;
      }
      this.api.configure(c.serverUrl, c.deviceToken);
      if (c.bookmarkSyncEnabled === false) {
        return;
      }
      // Heal/rotate an expired or expiring token before the first authed
      // call, so bookmark sync recovers in this run instead of failing
      // once and waiting for the next alarm. Failure persists authState
      // via policy; the authed call below then reports honestly.
      const policy = globalScope.MySyncPolicy;
      if (policy && policy.refreshTokenIfNeeded) {
        try {
          const refreshed = await policy.refreshTokenIfNeeded(this.storage, this.api);
          if (refreshed && this.service &&
              typeof this.service.onTokenRefreshed === 'function') {
            this.service.onTokenRefreshed(refreshed);
          }
        } catch (e) {
          logger.warn('Bookmark sync token refresh failed; continuing:', e);
        }
      }
      if (c.bookmarkSyncDirection === 'upload_only' || c.bookmarkSyncDirection === 'bidirectional') {
        const st = await this.storage.getBookmarkSyncState();
        // A device that has never synced has to upload once even though nothing
        // is "dirty", otherwise its bookmarks only reach the server on the next
        // edit. That first push pull-and-adopts before uploading (see
        // _doPush), so shared bookmarks are not duplicated by the merge.
        if (st.localDirty || st.lastSyncedAt == null) {
          await this._pushLocked();
        }
      }
      if (c.bookmarkSyncDirection === 'download_only' || c.bookmarkSyncDirection === 'bidirectional') {
        // Previously a device with unpushed edits skipped the pull entirely, so
        // its lastServerVersion stayed stale and the *next* push was rejected as
        // a conflict. pull() now merges in that case instead of skipping.
        await this._pullLocked();
      }
      // Pre-existing empty folders (including ones a same-version pull
      // never re-applied) clean up once sync settles. Grace-protected
      // folders survive; the deletion push is part of this same run.
      if (this._emptyFolderCleanupAllowed(c, false)) {
        const cleaned = await this._removeEmptyFoldersLocked({ manual: false });
        if (cleaned.removed > 0) {
          await this._pushLocked();
        }
      }
    }

    /**
     * Export flat nodes with stable UUIDs for API and server.
     */
    async buildNodesForServer() {
      const maps = await this.storage.getBookmarkIdMaps();
      const tree = await this.ext.bookmarks.getTree();
      if (!Array.isArray(tree) || tree.length === 0 ||
          !tree.some((n) => n && Array.isArray(n.children))) {
        // Malformed/unreadable local tree must never become a
        // roots-only upload that wipes the account tree.
        throw new Error('Local bookmark tree could not be read; upload aborted');
      }
      const out = [];
      let nativeToUUID = { ...(maps.nativeToUUID || {}) };
      let uuidToNative = { ...(maps.uuidToNative || {}) };
      const slotOverride = { ...(maps.slotOverride || {}) };
      await this._seedRootMappings(nativeToUUID, uuidToNative);
      // 1:1 before minting: a second native claiming an existing UUID is
      // unmapped here and mints its own below, instead of exporting a
      // duplicate id the sanitiser would silently drop.
      ({ nativeToUUID, uuidToNative } = repairIdMaps(nativeToUUID, uuidToNative));

      // Detached pre-purge bookmarks never upload again (see
      // StorageManager.resetDerivedState): editing one must not resurrect
      // the purged tree. A detached folder is exported only as a shell
      // when it contains non-detached (new/imported) content, so that
      // content keeps its place; detached leaves and empty detached
      // folders are skipped entirely. Roots are never detached.
      const detached = new Set(
        typeof this.storage.getDetachedBookmarkNativeIds === 'function'
          ? await this.storage.getDetachedBookmarkNativeIds() : []);
      const exportable = new Set();
      if (detached.size > 0) {
        const judge = (nodes, isRootLevel) => {
          let any = false;
          for (const n of nodes || []) {
            if (!n) continue;
            const childAny = n.children ? judge(n.children, false) : false;
            const keep = isRootLevel || !detached.has(String(n.id)) || childAny;
            if (keep && n.id != null) {
              exportable.add(String(n.id));
              any = true;
            }
          }
          return any;
        };
        judge(tree[0].children, true);
      }

      const visit = (nodes, _depth) => {
        if (!nodes) return;
        for (let i = 0; i < nodes.length; i++) {
          const n = nodes[i];
          if (!n) continue;
          if (n.id === '0' || n.parentId == null) {
            if (n.children) visit(n.children, _depth);
            continue;
          }
          const nid = String(n.id);
          if (detached.size > 0 && !exportable.has(nid)) {
            continue;
          }
          let uuid = nativeToUUID[nid];
          if (!uuid) {
            uuid = newUUID();
            nativeToUUID[nid] = uuid;
            uuidToNative[uuid] = nid;
          }
          let parentUUID = null;
          if (n.parentId != null && n.parentId !== '') {
            const pid = String(n.parentId);
            if (pid === '0') {
              parentUUID = null;
            } else {
              parentUUID = nativeToUUID[pid];
              if (!parentUUID) {
                parentUUID = newUUID();
                nativeToUUID[pid] = parentUUID;
                uuidToNative[parentUUID] = pid;
              }
            }
          }
          // Preserve a foreign root this browser can't show (Firefox's Menu on
          // Chrome). Such an item physically sits under Other Bookmarks, but a
          // stored tag keeps its semantic root so the other browser restores
          // it. Moving it to a real root, or nesting it in a folder, wins and
          // drops the tag.
          if (!isRootUUID(uuid)) {
            const parentSlot = isRootUUID(parentUUID) ? rootSlotOf(parentUUID) : null;
            if (parentSlot === 'other' && slotOverride[uuid] && slotOverride[uuid] !== 'other') {
              parentUUID = rootUUID(slotOverride[uuid]);
            } else if (slotOverride[uuid]) {
              delete slotOverride[uuid];
            }
          }
          // Use canonical titles for root nodes so Chrome's "Bookmarks Bar"
          // and Firefox's "Bookmarks Toolbar" don't diverge in the server
          // payload, eliminating phantom merge conflicts on root titles.
          const slot = isRootUUID(uuid) ? rootSlotOf(uuid) : null;
          const title = (slot && ROOT_CANONICAL_TITLE[slot]) || n.title || '';
          out.push({
            id: uuid,
            parentId: parentUUID,
            title,
            url: n.url != null && n.url !== '' ? n.url : null,
            position: i
          });
          if (n.children && n.children.length) {
            visit(n.children, _depth + 1);
          }
        }
      };

      if (tree && tree[0] && tree[0].children) {
        visit(tree[0].children, 0);
      }

      // Always emit all four canonical root anchors, including ones this
      // browser lacks (Chrome has no Menu). The server rejects a node whose
      // parent is absent from the payload, so an item tagged to
      // mysync-root-menu needs that root present; this also stops a foreign
      // root from vanishing when this browser pushes. An empty anchor is never
      // rendered as a folder — imports skip root nodes.
      const presentRoots = new Set(out.filter((x) => isRootUUID(x.id)).map((x) => x.id));
      let anchorPos = 90;
      for (const slot of ['toolbar', 'other', 'mobile', 'menu']) {
        const uuid = rootUUID(slot);
        if (!presentRoots.has(uuid)) {
          out.push({ id: uuid, parentId: null, title: ROOT_CANONICAL_TITLE[slot], url: null, position: anchorPos++ });
        }
      }

      await this.storage.setBookmarkIdMaps({ nativeToUUID, uuidToNative, slotOverride });
      return { nodes: out, maps: { nativeToUUID, uuidToNative, slotOverride } };
    }

    /**
     * @param {{force?: boolean}} [opts]
     */
    async push(opts) {
      return this._withSyncLock(() => this._pushLocked(opts));
    }

    async _pushLocked(opts) {
      if (!this.hasBookmarksAPI()) {
        return;
      }
      const config = await this.storage.getConfig();
      if (!config.serverUrl || !config.deviceToken) {
        return;
      }
      this.api.configure(config.serverUrl, config.deviceToken);
      const st = await this.storage.getBookmarkSyncState();
      // Uploading an unchanged tree used to be harmless-looking but was the main
      // source of phantom conflicts: every PUT bumped the server version, so a
      // device that merely ran a periodic sync invalidated every other device's
      // base_version. Nothing local changed -> nothing to send.
      if (!st.localDirty && st.lastSyncedAt != null && !(opts && opts.force)) {
        return;
      }
      if (this._pushInFlight) {
        return this._pushInFlight;
      }
      this._pushInFlight = this._doPush();
      try {
        await this._pushInFlight;
      } finally {
        this._pushInFlight = null;
      }
    }

    /**
     * Repair a node list before it goes to the server: drop blank ids and
     * duplicates, re-parent orphans onto the nearest surviving ancestor, and
     * root the shallowest member of any parent cycle. The server rejects all
     * three with a 400, and a browser profile in a strange state would
     * otherwise retry that rejection forever with no way out.
     */
    _sanitizeNodes(nodes) {
      const byId = new Map();
      const clean = [];
      let repaired = 0;

      for (const n of nodes) {
        if (!n || !n.id || String(n.id).trim() === '') {
          repaired++;
          continue;
        }
        const id = String(n.id);
        if (byId.has(id)) {
          repaired++;
          continue;
        }
        const node = { ...n, id };
        byId.set(id, node);
        clean.push(node);
      }

      for (const n of clean) {
        if (n.parentId == null || n.parentId === '') {
          n.parentId = null;
          continue;
        }
        // Walk up; root the node if the chain leaves the set or loops.
        const seen = new Set([n.id]);
        let cur = n.parentId;
        let ok = true;
        while (cur != null && cur !== '') {
          if (seen.has(cur) || !byId.has(cur)) {
            ok = false;
            break;
          }
          seen.add(cur);
          cur = byId.get(cur).parentId;
        }
        if (!ok) {
          n.parentId = null;
          repaired++;
        }
      }

      if (repaired > 0) {
        logger.warn('Bookmark sanitise: repaired', repaired, 'malformed node(s) before upload');
      }
      return clean;
    }

    async _doPush() {
      const token = this._dirtyToken;
      let st = await this.storage.getBookmarkSyncState();
      let body = null;
      let applyLocally = false;

      // Pull-and-adopt before the first push. A profile that has never
      // synced (or whose id maps were lost, leaving no non-root mapping)
      // holds the same bookmarks as the server under no ids — or under
      // provisional ids it minted itself. Pushing first made the 409 merge
      // union two copies of every shared bookmark. Instead: fetch the
      // server tree, adopt its UUIDs for matching local content, then push
      // the merged result at the server's version. If the fetch fails the
      // push is aborted rather than risking that duplication.
      const maps = await this.storage.getBookmarkIdMaps();
      const mappedContent = Object.keys(maps.uuidToNative || {})
        .filter((u) => !isRootUUID(u)).length;
      if (this._isFirstSync(st) || mappedContent === 0) {
        let raw;
        try {
          raw = await this.api.getBookmarks();
        } catch (e) {
          await this.storage.setBookmarkSyncState({
            lastError: (e && e.message) || 'first_sync_pull_failed'
          });
          throw e;
        }
        const serverVersion = raw && raw.version != null ? Number(raw.version) || 0 : 0;
        const purgedVersion = Number(raw && raw.purged_version) || 0;
        if (purgedVersion > 0 && purgedVersion > (st.purgedVersion || 0) &&
            (st.lastServerVersion || 0) < purgedVersion &&
            (st.lastSyncedAt != null || (st.lastServerVersion || 0) > 0)) {
          // This profile synced before the purge and lost its id maps
          // since; its local tree is the pre-purge tree, not a fresh
          // import. Detach it and abort this push. A never-synced
          // profile falls through: importing a backup into a clean
          // profile and pairing it is the fresh-restart path, and its
          // tree must upload.
          await this._learnPurge(purgedVersion);
          return;
        }
        const tombstones = await this._rememberTombstones(raw && raw.tombstones);
        if (serverVersion > 0) {
          const split = this._splitTombstoned(raw.nodes, tombstones);
          const legacy = this._normalizeLegacyRoots(split.live);
          const serverNodes = legacy.nodes;
          const protectedUUIDs = this._protectedUUIDs(
            [...serverNodes, ...split.dead], st, tombstones
          );
          await this._adoptServerNodes(serverNodes, protectedUUIDs);
          if (split.dead.length > 0) {
            await this._adoptServerNodes(split.dead, protectedUUIDs);
          }
          const built = await this.buildNodesForServer();
          const ours = this._sanitizeNodes(filterTombstoned(built.nodes, tombstones));
          let nodes;
          if (serverNodes.length === 0) {
            // Server tree is empty at a nonzero version: upload ours at
            // that version. Ours excludes detached pre-purge bookmarks,
            // so after a purge this uploads only new/imported content.
            // Merging against an empty tree with a base would read every
            // root as remotely deleted.
            nodes = ours;
          } else {
            const merged = mergeNodeTrees(
              st.lastServerNodes || null, ours, serverNodes, tombstones
            );
            logger.info('Bookmark first-sync adopt-then-merge', merged.stats);
            nodes = this._sanitizeNodes(merged.nodes);
            applyLocally = true;
          }
          body = { base_version: serverVersion, nodes };
          st = await this.storage.getBookmarkSyncState();
        }
      }

      if (!body) {
        const built = await this.buildNodesForServer();
        const tombstones = await this._rememberTombstones(null);
        const nodes = this._sanitizeNodes(filterTombstoned(built.nodes, tombstones));
        body = {
          base_version: st.lastServerVersion != null ? st.lastServerVersion : 0,
          nodes
        };
      }
      // Roots-only upload after a previously non-empty base is far
      // more likely a broken local tree than "deleted everything";
      // refuse rather than wipe the account (allow_empty would let
      // it through server-side).
      const bodyHasContent = (body.nodes || []).some(
        (n) => n && !isRootUUID(n.id)
      );
      const baseHasContent = (st.lastServerNodes || []).some(
        (n) => n && !isRootUUID(n.id)
      );
      // Empty-folder cleanup deletions are explicit (toggle or confirmed
      // manual pass) and recorded until this push lands; they are the one
      // legitimate way a tree can shrink to roots-only or by more than
      // half in a single upload.
      const pendingEmptyDeletions = new Set(
        (Array.isArray(st.pendingEmptyFolderDeletions)
          ? st.pendingEmptyFolderDeletions : []).map(String)
      );
      const baseContentNodes = (st.lastServerNodes || []).filter(
        (n) => n && !isRootUUID(n.id)
      );
      const rootsOnlyExplained = baseContentNodes.length > 0 &&
        baseContentNodes.every((n) => pendingEmptyDeletions.has(String(n.id)));
      if (!bodyHasContent && baseHasContent && !rootsOnlyExplained) {
        await this.storage.setBookmarkSyncState({
          lastError: 'roots_only_push_blocked'
        });
        throw new Error(
          'Local bookmark tree looks empty while the server has bookmarks; upload blocked to protect the account tree'
        );
      }
      // Subset-push guard: a full-tree PUT missing most of the merge
      // base deletes those bookmarks server-side. That is the signature
      // of a partial apply / broken local tree, not a user deleting
      // half their bookmarks at once. Block and let the next pull heal
      // instead of uploading the subset. Tombstoned base nodes are
      // expected to be missing and do not count.
      {
        const baseContent = (st.lastServerNodes || []).filter(
          (n) => n && !isRootUUID(n.id)
        );
        if (baseContent.length >= 10) {
          const tomb = tombstoneSetOf(st.bookmarkTombstones);
          const present = new Set((body.nodes || []).map((n) => String(n.id)));
          const missing = baseContent.filter(
            (n) => !present.has(String(n.id)) && !tomb.has(String(n.id)) &&
              !pendingEmptyDeletions.has(String(n.id))
          );
          const judged = baseContent.filter(
            (n) => !tomb.has(String(n.id)) &&
              !pendingEmptyDeletions.has(String(n.id))
          );
          if (judged.length >= 10 && missing.length > judged.length / 2) {
            await this.storage.setBookmarkSyncState({
              lastError: 'subset_push_blocked',
              localDirty: false
            });
            throw new Error(
              'Local bookmark tree is missing most synced bookmarks; upload blocked to protect the account tree'
            );
          }
        }
      }
      let res;
      let stored = body.nodes;
      try {
        res = await this.api.putBookmarks(body);
      } catch (e) {
        if (e && e.name === 'APIError' && e.statusCode === 409 && e.body) {
          const handled = await this._handle409(e.body, body);
          if (handled == null) {
            return;
          }
          res = handled.res;
          stored = handled.nodes;
          applyLocally = !!handled.applyLocally;
        } else {
          await this.storage.setBookmarkSyncState({ lastError: (e && e.message) || 'push_failed' });
          throw e;
        }
      }
      const v = parseVersion(res);
      if (res && res.tombstones) {
        const tombstones = await this._rememberTombstones(res.tombstones);
        stored = filterTombstoned(stored, tombstones);
      }
      if (applyLocally) {
        // The merged tree contains the other device's work too; put it on this
        // profile so both sides really do end up identical. This runs before the
        // state write below because applyFromServer() writes sync state of its
        // own and would otherwise clear the mid-flight dirty flag.
        await this._applyGuarded(v, stored, { deleteOrphans: (await this._deletePolicy()) === 'match_server' });
      }
      const currentState = await this.storage.getBookmarkSyncState();
      const remainingPendingEmpty = (
        Array.isArray(currentState.pendingEmptyFolderDeletions)
          ? currentState.pendingEmptyFolderDeletions : []
      ).filter((id) => !pendingEmptyDeletions.has(String(id)));
      await this.storage.setBookmarkSyncState({
        lastServerVersion: v,
        lastServerNodes: snapshotNodes(stored),
        pendingEmptyFolderDeletions: remainingPendingEmpty,
        // Edits that landed while the upload was in flight are not covered by
        // it; leaving the flag set makes the next sync pick them up instead of
        // silently dropping them until the user touches a bookmark again.
        localDirty: this._dirtyToken !== token,
        lastSyncedAt: Date.now(),
        // Preserve a sweep conflict the local apply just parked.
        ...((await this.storage.getBookmarkSyncState()).pendingConflict
          ? {}
          : { lastError: null, pendingConflict: null })
      });
    }

    /**
     * @returns {Promise<{res: object, nodes: Array, applyLocally?: boolean}|null>}
     *   upload result, or null when the conflict was consumed (server applied,
     *   or parked for the user).
     */
    async _handle409(conflict, body) {
      if (conflict && conflict.error === 'data_purged') {
        // Never merge a pre-purge tree back, whatever the conflict
        // preference says: the purge was an explicit deletion.
        await this._learnPurge(Number(conflict.purged_version) || 0);
        return null;
      }
      const tombstones = await this._rememberTombstones(conflict && conflict.tombstones);
      const cfg = await this.storage.getConfig();
      const act = cfg.bookmarkConflictAction || 'auto_merge';
      const del = (await this._deletePolicy()) === 'match_server';
      if (act === 'use_server' || (act === 'auto_prefer' && cfg.bookmarkAutoResolution === 'server_wins')) {
        const serverNodes = filterTombstoned(conflict.nodes || [], tombstones);
        await this._applyGuarded(
          conflict.server_version,
          conflict.nodes || [],
          { deleteOrphans: del, tombstones }
        );
        await this.storage.setBookmarkSyncState({
          localDirty: false,
          lastError: null,
          pendingConflict: null,
          lastServerNodes: snapshotNodes(serverNodes),
          lastServerVersion: conflict.server_version
        });
        return null;
      }
      // "local wins" is not a preference, it is a destructive overwrite: it
      // discards whatever the other device pushed, unseen. An explicit
      // use_local came from the conflict prompt, so it is already consented to.
      // The automatic path needs a one-time acknowledgement first.
      const autoLocal = act === 'auto_prefer' && cfg.bookmarkAutoResolution === 'local_wins';
      if (act === 'use_local' || (autoLocal && cfg.bookmarkLocalWinsAcknowledged === true)) {
        // Even a consented local-wins overwrite must not re-upload a UUID
        // the server has tombstoned.
        const nodes = this._sanitizeNodes(filterTombstoned(body.nodes, tombstones));
        const next = { ...body, base_version: conflict.server_version, nodes };
        return { res: await this.api.putBookmarks(next), nodes };
      }
      if (act !== 'prompt' && act !== 'auto_prefer') {
        // Default path: settle it the way Chrome does — merge the two trees
        // node by node and upload the result. Only a node both devices edited
        // is a real conflict, and it does not need the user's attention.
        const merged = await this._mergeAndUpload(conflict, body.nodes);
        if (merged) {
          return merged;
        }
      }
      await this.storage.setBookmarkSyncState({
        pendingConflict: { ...conflict, overwritesServer: autoLocal },
        lastError: autoLocal ? 'local_wins_needs_ack' : 'version_conflict'
      });
      return null;
    }

    /**
     * Merge the server tree from a 409 with our local tree and upload the
     * result at the server's version. Returns null if even the merged upload is
     * rejected (another device pushed again in between) so the caller can fall
     * back to parking the conflict.
     */
    async _mergeAndUpload(conflict, ourNodes) {
      const st = await this.storage.getBookmarkSyncState();
      const tombstones = await this._rememberTombstones(conflict && conflict.tombstones);
      const split = this._splitTombstoned(conflict.nodes, tombstones);
      const serverNodes = split.live;
      // Adopt before merging: a bookmark both devices created independently
      // sits under two UUIDs, and a UUID-only merge unions both copies.
      // Rebuilding our side after adoption exports the adopted UUIDs.
      // Tombstoned nodes are adopted second (live copies win a shared
      // local match) so a local copy of a deleted bookmark carries the
      // tombstoned UUID and is filtered out of the merge.
      const protectedUUIDs = this._protectedUUIDs([...serverNodes, ...split.dead], st, tombstones);
      let adopted = await this._adoptServerNodes(serverNodes, protectedUUIDs);
      if (split.dead.length > 0) {
        adopted += await this._adoptServerNodes(split.dead, protectedUUIDs);
      }
      let ours = ourNodes;
      if (adopted > 0) {
        const built = await this.buildNodesForServer();
        ours = this._sanitizeNodes(built.nodes);
      }
      const { nodes: raw, stats } = mergeNodeTrees(
        st.lastServerNodes || null, ours, serverNodes, tombstones
      );
      const merged = this._sanitizeNodes(this._restoreFilledEmptyFolders(
        raw, serverNodes, st.pendingEmptyFolderDeletions
      ));
      logger.info('Bookmark conflict merged automatically', stats);
      try {
        const res = await this.api.putBookmarks({
          base_version: conflict.server_version,
          nodes: merged
        });
        return { res, nodes: merged, applyLocally: true };
      } catch (e) {
        logger.warn('Bookmark merge upload rejected', e && e.message);
        return null;
      }
    }

    /**
     * The server moved on while we still hold unpushed local edits. Merge the
     * two and upload, rather than skipping the pull (which left our recorded
     * version stale and guaranteed a conflict on the next push).
     */
    async _mergeAndPush(serverVersion, serverNodes, tombstones, deadNodes) {
      const st = await this.storage.getBookmarkSyncState();
      const dead = await this._rememberTombstones(tombstones);
      const liveServerNodes = filterTombstoned(serverNodes || [], dead);
      // Same adopt-before-merge as the 409 path: shared content under two
      // UUIDs must collapse to the server UUID, not union into duplicates.
      const protectedUUIDs = this._protectedUUIDs(
        [...liveServerNodes, ...(deadNodes || [])], st, dead
      );
      await this._adoptServerNodes(liveServerNodes, protectedUUIDs);
      if (deadNodes && deadNodes.length > 0) {
        await this._adoptServerNodes(deadNodes, protectedUUIDs);
      }
      const built = await this.buildNodesForServer();
      const ours = this._sanitizeNodes(filterTombstoned(built.nodes, dead));
      const token = this._dirtyToken;
      const { nodes: raw, stats } = mergeNodeTrees(
        st.lastServerNodes || null, ours, liveServerNodes, dead
      );
      const merged = this._sanitizeNodes(this._restoreFilledEmptyFolders(
        raw, liveServerNodes, st.pendingEmptyFolderDeletions
      ));
      logger.info('Bookmark pull merged with local edits', stats);
      const body = { base_version: serverVersion, nodes: merged };
      let res;
      let stored = merged;
      try {
        res = await this.api.putBookmarks(body);
      } catch (e) {
        // A third device can push between our GET and our PUT. Re-run the same
        // conflict path rather than throwing; the next merge just has a newer
        // server tree to fold in.
        if (e && e.name === 'APIError' && e.statusCode === 409 && e.body) {
          const handled = await this._handle409(e.body, body);
          if (handled == null) {
            return;
          }
          res = handled.res;
          stored = handled.nodes;
        } else {
          await this.storage.setBookmarkSyncState({ lastError: (e && e.message) || 'merge_push_failed' });
          throw e;
        }
      }
      const v = parseVersion(res);
      if (res && res.tombstones) {
        stored = filterTombstoned(stored, await this._rememberTombstones(res.tombstones));
      }
      await this._applyGuarded(v, stored, { deleteOrphans: (await this._deletePolicy()) === 'match_server' });
      const pendingAtStart = new Set(
        (Array.isArray(st.pendingEmptyFolderDeletions)
          ? st.pendingEmptyFolderDeletions : []).map(String)
      );
      const currentState = await this.storage.getBookmarkSyncState();
      await this.storage.setBookmarkSyncState({
        lastServerVersion: v,
        lastServerNodes: snapshotNodes(stored),
        pendingEmptyFolderDeletions: (
          Array.isArray(currentState.pendingEmptyFolderDeletions)
            ? currentState.pendingEmptyFolderDeletions : []
        ).filter((id) => !pendingAtStart.has(String(id))),
        localDirty: this._dirtyToken !== token,
        lastSyncedAt: Date.now(),
        ...(currentState.pendingConflict
          ? {}
          : { lastError: null, pendingConflict: null })
      });
    }

    /**
     * @param {string} [policy] match_server | keep_local
     */
    async _deletePolicy(policy) {
      const c = await this.storage.getConfig();
      return policy || c.bookmarkDeletePolicy || 'match_server';
    }

    /**
     * This profile just learned the account was purged at purgedVersion
     * (via GET, a 409, or first-sync adopt) while still holding the
     * pre-purge tree. Detach that tree and reset to the empty baseline
     * at the purge version instead of merging/pushing it back to life
     * or parking a bulk-delete conflict. Local bookmarks stay in the
     * browser; only post-purge creations/imports sync from here.
     */
    async _learnPurge(purgedVersion) {
      logger.info('Bookmark purge learned at version', purgedVersion,
        '; detaching pre-purge local tree');
      await this.storage.resetDerivedState({
        clearPairing: false,
        bookmarkBaseline: 'empty-server',
        bookmarkVersion: purgedVersion,
        purgedVersion,
        historyImport: 'mark-current'
      });
      // This reset bypasses the background reset wrapper, so clear the
      // in-memory tab state it would have cleared: a surviving
      // unchanged-tabs signature made automatic syncs skip the snapshot
      // upload while the server held none of this device's tabs, and a
      // stale tab cache could queue close events for purged tabs. The
      // persisted snapshotUploadPending flag covers contexts where
      // these managers are not reachable.
      const service = this.service || {};
      if (service.syncManager &&
          typeof service.syncManager.invalidateSnapshot === 'function') {
        service.syncManager.invalidateSnapshot();
      }
      if (service.tabManager &&
          typeof service.tabManager.resetInMemory === 'function') {
        service.tabManager.resetInMemory();
      }
    }

    async pull() {
      return this._withSyncLock(() => this._pullLocked());
    }

    async _pullLocked() {
      if (!this.hasBookmarksAPI()) {
        return;
      }
      const config = await this.storage.getConfig();
      if (!config.serverUrl || !config.deviceToken) {
        return;
      }
      this.api.configure(config.serverUrl, config.deviceToken);
      const raw = await this.api.getBookmarks();
      const version = raw.version != null ? raw.version : 0;
      const tombstones = await this._rememberTombstones(raw && raw.tombstones);
      const split = this._splitTombstoned(raw.nodes, tombstones);
      const nodes = split.live;
      const st = await this.storage.getBookmarkSyncState();
      const purgedVersion = Number(raw && raw.purged_version) || 0;
      if (purgedVersion > 0 && purgedVersion > (st.purgedVersion || 0) &&
          (st.lastServerVersion || 0) < purgedVersion &&
          (st.lastSyncedAt != null || (st.lastServerVersion || 0) > 0)) {
        // Offline for the purge: our base predates it, so the local tree
        // is the deleted tree. Detach it; then, if another device has
        // already built a post-purge tree, apply that (without sweeping
        // the detached local copies).
        await this._learnPurge(purgedVersion);
        if (version > purgedVersion && nodes.length > 0) {
          await this._applyGuarded(version, raw.nodes || [], {
            deleteOrphans: false,
            tombstones
          });
        }
        return;
      }
      const parkedSweep =
        st.pendingConflict &&
        (st.lastError === 'bulk_delete_blocked' || st.lastError === 'id_space_diverged');
      if (version === st.lastServerVersion && !parkedSweep) {
        // Same version we already hold: remember the tree so the next merge has
        // a base to compare against even if we have never pushed. A base
        // recorded before tombstones were sent is scrubbed of them here.
        if (!st.lastServerNodes) {
          await this.storage.setBookmarkSyncState({ lastServerNodes: snapshotNodes(nodes) });
        } else if (tombstones.size > 0) {
          const scrubbed = filterTombstoned(st.lastServerNodes, tombstones);
          if (scrubbed.length !== st.lastServerNodes.length) {
            await this.storage.setBookmarkSyncState({ lastServerNodes: snapshotNodes(scrubbed) });
          }
        }
        return;
      }
      if (st.localDirty) {
        await this._mergeAndPush(version, nodes, tombstones, split.dead);
        return;
      }
      await this._applyGuarded(version, raw.nodes || [], {
        deleteOrphans: (await this._deletePolicy()) === 'match_server',
        tombstones
      });
    }

    /**
     * Apply server list (UUID parent ids) to the local profile.
     */
    async applyFromServer(version, nodes, opts) {
      return this._withSyncLock(() => this._applyGuarded(version, nodes, opts));
    }

    /** Apply with the echo guard; caller must already hold the sync lock. */
    async _applyGuarded(version, nodes, opts) {
      this._applying = true;
      this._editDuringApply = false;
      try {
        return await this._applyFromServer(version, nodes, opts);
      } finally {
        if (this._debounce) {
          clearTimeout(this._debounce);
          this._debounce = null;
        }
        // Bookmark events are delivered a tick or two after the API call
        // resolves, so hold the guard briefly past the last write. Events in
        // this window set _editDuringApply; when the guard expires, check
        // whether the tree actually diverged (a user edit) or the events
        // were only our own echo.
        if (this._applyingTimer) {
          clearTimeout(this._applyingTimer);
        }
        this._applyingTimer = setTimeout(() => {
          this._applyingTimer = null;
          this._applying = false;
          void this._checkDirtyAfterApply().catch((e) =>
            logger.warn('Bookmark post-apply dirty check', e)
          );
        }, 3000);
      }
    }

    /**
     * After an apply, decide whether events seen under the guard were a
     * genuine user edit. The local tree is rebuilt and compared with the
     * merge base (the server tree just applied): identical means echo only;
     * any difference is queued as dirty so the edit syncs instead of being
     * swallowed. Positions of collapsed foreign-root items are ignored —
     * they physically sit in Other Bookmarks, so their local index cannot
     * match their semantic-root position.
     */
    async _checkDirtyAfterApply() {
      if (!this._editDuringApply) {
        return;
      }
      this._editDuringApply = false;
      const st = await this.storage.getBookmarkSyncState();
      if (typeof st.lastError === 'string' &&
          st.lastError.startsWith('bookmark_apply_partial')) {
        // Divergence here is our own incomplete apply, not a user edit.
        // Marking dirty would push the subset and delete survivors
        // server-side; the next pull retries the apply instead.
        return;
      }
      const base = Array.isArray(st.lastServerNodes) ? st.lastServerNodes : null;
      if (!base) {
        await this.markDirtyAndSync();
        return;
      }
      const built = await this.buildNodesForServer();
      const maps = built.maps || {};
      const slotOverride = maps.slotOverride || {};
      // A local copy of a tombstoned UUID is not a divergence to push: it
      // must never be re-uploaded, so it does not count against the base.
      const tombstones = tombstoneSetOf(st.bookmarkTombstones);
      const localById = indexById(
        filterTombstoned(built.nodes, tombstones).filter((n) => !isRootUUID(n.id))
      );
      const baseById = indexById(
        filterTombstoned(base, tombstones).filter((n) => !isRootUUID(n.id))
      );
      let diverged = localById.size !== baseById.size;
      if (!diverged) {
        for (const [id, local] of localById) {
          const remote = baseById.get(id);
          if (!remote) {
            diverged = true;
            break;
          }
          const ignorePosition = !!slotOverride[id];
          if ((local.parentId || null) !== (remote.parentId || null) ||
              (local.title || '') !== (remote.title || '') ||
              (local.url || null) !== (remote.url || null) ||
              (!ignorePosition && (local.position || 0) !== (remote.position || 0))) {
            diverged = true;
            break;
          }
        }
      }
      if (diverged) {
        logger.info('Bookmark edit during apply detected; marking dirty');
        await this.markDirtyAndSync();
      }
    }

    /**
     * Bind this profile's root folders to the well-known root ids, overwriting
     * any random UUID a previous version assigned them. Mutates the maps in
     * place and returns the protected native id set.
     */
    async _seedRootMappings(nativeToUUID, uuidToNative) {
      const protectedIds = new Set(['0']);
      let root = null;
      try {
        const t = await this.ext.bookmarks.getTree();
        root = t && t[0];
      } catch (e) {
        logger.warn('BookmarkManager: could not read root ids', e);
        return protectedIds;
      }
      if (!root) {
        return protectedIds;
      }
      protectedIds.add(String(root.id));
      const children = root.children || [];
      for (let i = 0; i < children.length; i++) {
        const nid = String(children[i].id);
        protectedIds.add(nid);
        // Unknown browsers fall back to position, which is at least stable
        // within that profile.
        const slot = ROOT_SLOT_BY_NATIVE[nid] || `pos${i}`;
        const uuid = rootUUID(slot);
        const stale = nativeToUUID[nid];
        if (stale && stale !== uuid) {
          delete uuidToNative[stale];
        }
        nativeToUUID[nid] = uuid;
        uuidToNative[uuid] = nid;
      }
      return protectedIds;
    }

    /**
     * The set of root slots this browser has natively (Chrome: toolbar/other/
     * mobile; Firefox: those plus menu). Used to decide when a node's semantic
     * root must be preserved as a tag because it can't be represented here.
     */
    async _availableSlots() {
      const slots = new Set();
      try {
        const t = await this.ext.bookmarks.getTree();
        const root = t && t[0];
        for (const c of (root && root.children) || []) {
          const slot = ROOT_SLOT_BY_NATIVE[String(c.id)];
          if (slot) {
            slots.add(slot);
          }
        }
      } catch (e) {
        // Fall back to "everything available" so we never spuriously tag.
        return new Set(['toolbar', 'other', 'mobile', 'menu']);
      }
      return slots;
    }

    /**
     * Resolve a server root id to a local folder. Firefox's Bookmarks Menu has
     * no Chrome equivalent, so an unrepresented slot lands in "Other bookmarks"
     * rather than being scattered into the toolbar.
     */
    _resolveRootParent(rootId, uuidToNative, topParentId) {
      const direct = uuidToNative[rootId];
      if (direct) {
        return String(direct);
      }
      const other = uuidToNative[rootUUID('other')];
      return other ? String(other) : topParentId;
    }

    /**
     * One-time migration. Before roots had well-known ids each profile minted a
     * random UUID for its own roots and pushed them as ordinary nodes, so the
     * server still holds a top-level folder titled "Bookmarks bar" whose
     * children point at it. Rewrite those children onto the real root and drop
     * the placeholder, so the tree lands where it belongs instead of nesting a
     * second bookmarks bar inside the first.
     *
     * @returns {{nodes: Array, changed: boolean}}
     */
    _normalizeLegacyRoots(nodes) {
      const remap = new Map();
      // Root-level only: a legacy placeholder root sits at the top of the
      // tree (no parent, or parented to a real root slot). A folder with a
      // root-like title nested inside a user folder is the user's own folder
      // and must never be hoisted/dropped by title alone.
      for (const n of nodes) {
        if (!n || !n.id || isRootUUID(n.id)) {
          continue;
        }
        const rootLevel =
          n.parentId == null || n.parentId === '' || isRootUUID(n.parentId);
        if (!rootLevel) {
          continue;
        }
        const isFolder = !n.url;
        if (!isFolder) {
          continue;
        }
        const slot = ROOT_SLOT_BY_TITLE[String(n.title || '').trim().toLowerCase()];
        if (slot) {
          // Only remap if a real root UUID exists for this slot AND the node
          // isn't itself already parented to that root (which would make it a
          // legitimate user-created folder with a matching name).
          const realRoot = rootUUID(slot);
          if (n.parentId !== realRoot) {
            remap.set(n.id, realRoot);
          }
        }
      }
      if (remap.size === 0) {
        return { nodes, changed: false };
      }
      const out = [];
      for (const n of nodes) {
        if (!n || remap.has(n.id)) {
          continue; // placeholder root: the local one already exists
        }
        const target = n.parentId != null ? remap.get(n.parentId) : null;
        out.push(target ? { ...n, parentId: target } : n);
      }
      logger.info('Bookmark migration: rewrote', remap.size, 'legacy root folder(s)');
      return { nodes: out, changed: true };
    }

    /**
     * Re-link server nodes to local ones by where they sit and what they are,
     * for the case where the two sides hold the same bookmarks under different
     * ids: a reinstall (id maps live in extension storage and are lost), a
     * cleared server, or a second device syncing for the first time. Without
     * this every node looks new, so the tree is duplicated and the old copy
     * swept as orphans.
     *
     * Matching is on the path from the root plus the normalised URL
     * (bookmarks) or title (folders), with an occurrence counter so duplicate
     * siblings stay distinct. Two refinements over a plain key match:
     *
     * - Collapsed roots: this browser may have no Bookmarks Menu root
     *   (Chrome), so menu items physically sit in Other Bookmarks. When —
     *   and only when — there is no local menu root, a server `@menu/…` path
     *   also matches the local `@other/…` path, in a second pass after every
     *   exact-root match has claimed its node, so a genuine Other Bookmarks
     *   copy is never stolen by a menu copy. A root-level item adopted this
     *   way is tagged in slotOverride so it re-exports to the menu root.
     *   On Firefox both roots exist and stay distinct.
     * - Provisional ids: a local node mapped to a UUID that is in neither
     *   the server tree nor the merge base (`opts.protectedUUIDs`) was
     *   minted locally and never uploaded, so adoption may replace that
     *   mapping. A local node mapped to a protected UUID is never re-linked.
     *
     * @param {object} [opts] {slotOverride, protectedUUIDs}
     * @returns {Promise<number>} nodes adopted
     */
    async _adoptByContent(nodes, nativeToUUID, uuidToNative, opts) {
      const slotOverride = (opts && opts.slotOverride) || null;
      const protectedUUIDs = (opts && opts.protectedUUIDs) || null;
      const candidates = (nodes || []).filter(
        (n) => n && n.id && !isRootUUID(n.id) && !uuidToNative[n.id]
      );
      if (candidates.length === 0) {
        return 0;
      }

      const nodeKey = (title, url) =>
        (url ? `u:${normalizeUrlForMatch(url)}` : `f:${String(title || '')}`);

      // --- local side: path key -> native id (ambiguous keys are dropped) ---
      const localByKey = new Map();
      const ambiguous = new Set();
      // Alternate (collapsed-root) index: exact key and occurrence-stripped
      // base key -> native ids in tree order. Only built when this browser
      // has no menu root for menu items to live in.
      const altByKey = new Map();
      const altByBase = new Map();
      let root = null;
      try {
        const t = await this.ext.bookmarks.getTree();
        root = t && t[0];
      } catch (e) {
        return 0;
      }
      const localSlots = new Set(
        ((root && root.children) || [])
          .map((r) => ROOT_SLOT_BY_NATIVE[String(r.id)])
          .filter(Boolean)
      );
      const menuCollapsed = !localSlots.has('menu') && localSlots.has('other');
      const walkLocal = (children, prefix) => {
        const seen = new Map();
        for (const c of children || []) {
          const base = `${prefix}/${nodeKey(c.title, c.url)}`;
          const n = (seen.get(base) || 0) + 1;
          seen.set(base, n);
          const key = `${base}#${n}`;
          if (localByKey.has(key)) {
            ambiguous.add(key);
          } else {
            localByKey.set(key, String(c.id));
          }
          if (menuCollapsed && prefix.startsWith('@other')) {
            const altBase = `@menu${base.slice('@other'.length)}`;
            const altKey = `@menu${key.slice('@other'.length)}`;
            if (!altByKey.has(altKey)) altByKey.set(altKey, []);
            altByKey.get(altKey).push(String(c.id));
            if (!altByBase.has(altBase)) altByBase.set(altBase, []);
            altByBase.get(altBase).push(String(c.id));
          }
          if (c.children) {
            walkLocal(c.children, key);
          }
        }
      };
      for (const r of (root && root.children) || []) {
        const slot = ROOT_SLOT_BY_NATIVE[String(r.id)];
        if (slot) {
          walkLocal(r.children, `@${slot}`);
        }
      }

      // --- server side: same keys, computed top-down ---
      const childrenOf = new Map();
      for (const n of nodes) {
        if (!n || !n.id) continue;
        const pid = n.parentId == null ? '' : n.parentId;
        if (!childrenOf.has(pid)) childrenOf.set(pid, []);
        childrenOf.get(pid).push(n);
      }
      for (const list of childrenOf.values()) {
        list.sort((a, b) => (a.position || 0) - (b.position || 0));
      }

      const entries = []; // {node, base, key} in tree order
      const visited = new Set();
      const walkServer = (parentId, prefix) => {
        const seen = new Map();
        for (const n of childrenOf.get(parentId) || []) {
          if (visited.has(n.id)) {
            continue;
          }
          visited.add(n.id);
          const base = `${prefix}/${nodeKey(n.title, n.url)}`;
          const c = (seen.get(base) || 0) + 1;
          seen.set(base, c);
          const key = `${base}#${c}`;
          entries.push({ node: n, base, key });
          walkServer(n.id, key);
        }
      };
      let sawRoot = false;
      for (const n of nodes) {
        const slot = rootSlotOf(n && n.id);
        if (slot) {
          sawRoot = true;
          visited.add(n.id);
          walkServer(n.id, `@${slot}`);
        }
      }
      // A partial list (e.g. only the tombstoned nodes) may carry children
      // of a root without the root node itself; walk those roots too.
      for (const parentId of childrenOf.keys()) {
        const slot = rootSlotOf(parentId);
        if (slot) {
          sawRoot = true;
          walkServer(parentId, `@${slot}`);
        }
      }
      if (!sawRoot) {
        // Payload from a server that predates root slots: treat top level as
        // "other" rather than leaving every node unmatched.
        walkServer('', '@other');
      }
      // Anything still unvisited hangs off a parent absent from the list;
      // match it as top-level "other" rather than not at all.
      const knownIds = new Set(nodes.filter((n) => n && n.id).map((n) => n.id));
      for (const n of nodes) {
        if (n && n.id && !visited.has(n.id) && !isRootUUID(n.id) &&
            n.parentId != null && n.parentId !== '' && !knownIds.has(n.parentId)) {
          walkServer(n.parentId, '@other');
        }
      }

      const claimedNatives = new Set();
      const canClaim = (nativeId, serverNode) => {
        if (claimedNatives.has(nativeId)) {
          return false;
        }
        const current = nativeToUUID[nativeId];
        if (!current || current === serverNode.id) {
          return true;
        }
        // Provisional, never-uploaded id: safe to replace. A protected id
        // (present on the server or in the base) belongs to a real synced
        // node and is never re-linked to a different server node. Without
        // a protected set the caller has not proven any id provisional, so
        // mapped nodes are refused outright (the pre-existing behaviour).
        return !!protectedUUIDs && !protectedUUIDs.has(String(current));
      };
      let adopted = 0;
      const claim = (nativeId, serverNode, collapsed) => {
        const previousNative = uuidToNative[serverNode.id];
        if (previousNative && String(previousNative) !== nativeId &&
            nativeToUUID[String(previousNative)] === serverNode.id) {
          delete nativeToUUID[String(previousNative)];
        }
        const previousUUID = nativeToUUID[nativeId];
        if (previousUUID && previousUUID !== serverNode.id &&
            uuidToNative[previousUUID] &&
            String(uuidToNative[previousUUID]) === nativeId) {
          delete uuidToNative[previousUUID];
        }
        uuidToNative[serverNode.id] = nativeId;
        nativeToUUID[nativeId] = serverNode.id;
        claimedNatives.add(nativeId);
        if (slotOverride) {
          if (collapsed && serverNode.parentId === rootUUID('menu')) {
            slotOverride[serverNode.id] = 'menu';
          } else if (slotOverride[serverNode.id]) {
            delete slotOverride[serverNode.id];
          }
        }
        adopted++;
      };

      // Pass 1: exact-root matches only.
      for (const { node, key } of entries) {
        if (uuidToNative[node.id] || ambiguous.has(key)) {
          continue;
        }
        const nid = localByKey.get(key);
        if (nid && canClaim(nid, node)) {
          claim(nid, node, false);
        }
      }
      // Pass 2: collapsed menu items sitting in Other Bookmarks. Exact
      // occurrence first, then any still-unclaimed identical sibling —
      // occurrence numbering across two roots collapsed into one cannot
      // line up, and identical copies are interchangeable.
      if (menuCollapsed) {
        for (const { node, base, key } of entries) {
          if (uuidToNative[node.id] || !key.startsWith('@menu')) {
            continue;
          }
          const pool = [
            ...(altByKey.get(key) || []),
            ...(altByBase.get(base) || [])
          ];
          const nid = pool.find((id) => canClaim(id, node));
          if (nid) {
            claim(nid, node, true);
          }
        }
      }

      if (adopted > 0) {
        logger.info('Bookmark adoption: re-linked', adopted, 'existing node(s) by content');
      }
      return adopted;
    }

    async _applyFromServer(version, nodes, opts) {
      const deleteOrphans = opts && opts.deleteOrphans;
      // User explicitly chose the server copy at the conflict prompt:
      // sweep guards must not re-park that choice (trash capture in
      // _removeDoomed still applies).
      const forceSweep = !!(opts && opts.forceSweep);
      // Tombstoned UUIDs are dropped before anything is created, adopted
      // or snapshotted as the merge base; a mapped local copy then falls
      // to the orphan sweep below (subject to its guards) instead of
      // being re-uploaded.
      const tombstones = await this._rememberTombstones(opts && opts.tombstones);
      const split = this._splitTombstoned(nodes, tombstones);
      nodes = split.live;
      const byId = new Map();
      for (const n of nodes) {
        if (n && n.id) {
          byId.set(n.id, n);
        }
      }
      if (nodes.length === 0) {
        const cleaned = await this._removeEmptyFoldersLocked({ manual: false });
        await this.storage.setBookmarkSyncState({
          lastServerVersion: version,
          lastServerNodes: [],
          lastSyncedAt: Date.now(),
          localDirty: cleaned.removed > 0
        });
        if (cleaned.removed > 0) {
          void this.push().catch((e) =>
            logger.warn('Bookmark empty-folder cleanup push', e));
        }
        return;
      }

      const maps = await this.storage.getBookmarkIdMaps();
      let uuidToNative = { ...(maps.uuidToNative || {}) };
      let nativeToUUID = { ...(maps.nativeToUUID || {}) };
      const slotOverride = { ...(maps.slotOverride || {}) };
      const availableSlots = await this._availableSlots();

      const protectedIds = await this._seedRootMappings(nativeToUUID, uuidToNative);
      ({ nativeToUUID, uuidToNative } = repairIdMaps(nativeToUUID, uuidToNative));
      const topParentId = await this.getDefaultParentId();

      const legacy = this._normalizeLegacyRoots(nodes);
      if (legacy.changed) {
        nodes = legacy.nodes;
        byId.clear();
        for (const n of nodes) {
          if (n && n.id) byId.set(n.id, n);
        }
      }

      // Claim nodes we already hold under different ids *before* anything is
      // created or swept, so a reinstall re-links instead of duplicating.
      const applyState = await this.storage.getBookmarkSyncState();
      const protectedUUIDs = this._protectedUUIDs([...nodes, ...split.dead], applyState, tombstones);
      await this._adoptByContent(nodes, nativeToUUID, uuidToNative, {
        slotOverride,
        protectedUUIDs
      });
      if (split.dead.length > 0) {
        // Link local copies of deleted bookmarks to their tombstoned UUIDs
        // (live adoption above already claimed any shared match), so the
        // orphan sweep below removes them instead of a later push
        // re-uploading them under a fresh UUID.
        await this._adoptByContent(split.dead, nativeToUUID, uuidToNative, {
          slotOverride,
          protectedUUIDs
        });
      }
      // The id space as it stood before this apply creates anything. The
      // orphan sweep below must judge overlap/doomed on this snapshot:
      // judged on the live map, the server nodes just created (and mapped)
      // by the loop below count as "overlap", so the zero-overlap guard
      // could never fire — and with a large server tree the bulk-delete
      // guard would not fire either, sweeping every pre-existing local.
      const preApplyMapped = Object.keys(uuidToNative).filter((u) => !isRootUUID(u));
      const depthMemo = new Map();
      // `visiting` breaks parent cycles. The server rejects them now, but a
      // pre-fix database can still hold one and this recursion would not
      // terminate — depthMemo is only written *after* the recursive call.
      const visiting = new Set();
      const depth = (id) => {
        if (depthMemo.has(id)) {
          return depthMemo.get(id);
        }
        const n = byId.get(id);
        if (!n) {
          depthMemo.set(id, 999);
          return 999;
        }
        const p = n.parentId;
        if (p == null || p === '') {
          depthMemo.set(id, 0);
          return 0;
        }
        if (visiting.has(id)) {
          logger.warn('Bookmark parent cycle detected at', id);
          depthMemo.set(id, 999);
          return 999;
        }
        visiting.add(id);
        const d = 1 + depth(p);
        visiting.delete(id);
        depthMemo.set(id, d);
        return d;
      };

      const ordered = [...nodes].sort((a, b) => {
        const da = depth(a.id);
        const db = depth(b.id);
        if (da !== db) {
          return da - db;
        }
        return (a.position || 0) - (b.position || 0);
      });

      let applyFailures = 0;
      for (const n of ordered) {
        if (!n || !n.id) {
          continue;
        }
        const local = uuidToNative[n.id] ? String(uuidToNative[n.id]) : null;
        // A root node from the other browser is already represented by this
        // profile's own root at the same slot; there is nothing to create,
        // rename or move, and attempting it throws.
        if (isRootUUID(n.id) || (local && protectedIds.has(local))) {
          continue;
        }
        // If this node's semantic root doesn't exist on this browser (Firefox's
        // Menu on Chrome), it will be placed under Other Bookmarks below — tag
        // it so this device re-exports it to its real root. Clear the tag once
        // it's no longer a collapsed root-level item.
        if (isRootUUID(n.parentId)) {
          const semSlot = rootSlotOf(n.parentId);
          if (semSlot && !availableSlots.has(semSlot)) {
            slotOverride[n.id] = semSlot;
          } else if (slotOverride[n.id]) {
            delete slotOverride[n.id];
          }
        } else if (slotOverride[n.id]) {
          delete slotOverride[n.id];
        }
        const parentIdForCreate = isRootUUID(n.parentId)
          ? this._resolveRootParent(n.parentId, uuidToNative, topParentId)
          : n.parentId && uuidToNative[n.parentId]
            ? String(uuidToNative[n.parentId])
            : topParentId;

        if (local) {
          try {
            const cur = (await this.ext.bookmarks.get(local))[0];
            if (cur) {
              const isFolder = !n.url || n.url === '';
              const updates = { title: n.title || '' };
              if (!isFolder) {
                updates.url = n.url;
              }
              const collapsedRootItem = !!slotOverride[n.id];
              if (String(cur.parentId) !== String(parentIdForCreate)) {
                try {
                  await this.ext.bookmarks.move(local, { parentId: parentIdForCreate, index: n.position || 0 });
                } catch (e) {
                  // Sparse server positions can exceed the local child
                  // count; retry appending rather than failing the apply
                  // (a failed move out of a doomed folder is fatal below).
                  try {
                    await this.ext.bookmarks.move(local, { parentId: parentIdForCreate });
                  } catch (e2) {
                    applyFailures++;
                    logger.warn('Bookmark move', e2);
                  }
                }
              } else if (!collapsedRootItem &&
                         typeof cur.index === 'number' &&
                         cur.index !== (n.position || 0)) {
                // Same parent, different slot: a reorder on another device.
                // Previously only cross-parent moves were applied, so pure
                // reorders never propagated. Collapsed foreign-root items
                // are exempt: their position is within their semantic root,
                // not within Other Bookmarks where they physically sit.
                try {
                  await this.ext.bookmarks.move(local, {
                    parentId: parentIdForCreate,
                    index: n.position || 0
                  });
                } catch (e) {
                  applyFailures++;
                  logger.warn('Bookmark reorder', e);
                }
              }
              try {
                await this.ext.bookmarks.update(local, updates);
              } catch (e) {
                applyFailures++;
                logger.warn('Bookmark update', e);
              }
            } else {
              try {
                await this._create(n, parentIdForCreate, n.position || 0, uuidToNative, nativeToUUID);
              } catch (e) {
                // One poison node must not abort the whole apply before
                // maps/state persist (retry would duplicate/re-wedge).
                applyFailures++;
                logger.warn('Bookmark create', e);
              }
            }
          } catch {
            try {
              await this._create(n, parentIdForCreate, n.position || 0, uuidToNative, nativeToUUID);
            } catch (e) {
              applyFailures++;
              logger.warn('Bookmark create', e);
            }
          }
        } else {
          try {
            await this._create(n, parentIdForCreate, n.position || 0, uuidToNative, nativeToUUID);
          } catch (e) {
            applyFailures++;
            logger.warn('Bookmark create', e);
          }
        }
      }

      // Set when a sweep guard parks a conflict; the final state write
      // below must carry it through instead of clearing lastError, or the
      // options UI cannot tell a diverged id space from a plain conflict.
      let sweepError = null;
      if (deleteOrphans && applyFailures === 0) {
        const serverSet = new Set(nodes.map((x) => x && x.id).filter(Boolean));
        // Roots are always mapped and always present; they'd mask a genuine
        // divergence, so judge overlap on real content only — and on the
        // pre-apply snapshot, not the map this apply just extended.
        const mapped = preApplyMapped;
        const overlap = mapped.filter((u) => serverSet.has(u)).length;
        const doomed = mapped.filter((u) => !serverSet.has(u));
        // Tombstoned UUIDs are explicitly authorised deletions (e.g. the
        // server-side dedupe the user confirmed): their local copies are
        // always removed, and they never count toward the guards below.
        // A dedupe that removes 8351 of 8664 nodes is not an accident to
        // block — the user already confirmed it on the server page.
        const tombstonedDoomed = doomed.filter((u) => tombstones.has(u));
        const otherDoomed = doomed.filter((u) => !tombstones.has(u));
        // Guard denominator excludes tombstoned copies: judge only the
        // unexplained orphans against the tree that would remain.
        const judgedMapped = mapped.length - tombstonedDoomed.length;

        // The sweep assumes "mapped locally but absent from the server" means
        // "deleted on another device". That only holds while both sides share
        // an id space. After a reinstall, an account purge, or a first sync
        // against a tree another device built from its *own* fresh UUIDs, every
        // local id looks orphaned and the sweep deletes the entire profile.
        // Zero overlap is never a legitimate delete — surface it instead.
        // (Tombstoned copies are still removed: that deletion is explicit.)
        if (!forceSweep && mapped.length > 0 && overlap === 0 && otherDoomed.length > 0) {
          logger.warn(
            'Bookmark orphan sweep aborted: server tree shares no ids with the local map',
            { local: mapped.length, server: serverSet.size }
          );
          sweepError = 'id_space_diverged';
          await this.storage.setBookmarkSyncState({
            lastError: sweepError,
            pendingConflict: { server_version: version, nodes, tombstones: [...tombstones] }
          });
          await this._removeDoomed(tombstonedDoomed, uuidToNative, nativeToUUID, protectedIds);
        } else if (!forceSweep && judgedMapped >= 10 && otherDoomed.length > judgedMapped / 2) {
          // The zero-overlap check above catches total divergence, but not a
          // bug that would take most of a tree with it. Anything past half
          // (of the non-tombstoned tree) is not a sync, it is an accident —
          // park it for a human instead. Tombstoned copies still go.
          logger.warn(
            'Bookmark orphan sweep aborted: would remove',
            otherDoomed.length, 'of', judgedMapped, 'non-tombstoned'
          );
          sweepError = 'bulk_delete_blocked';
          await this.storage.setBookmarkSyncState({
            lastError: sweepError,
            pendingConflict: { server_version: version, nodes, tombstones: [...tombstones] }
          });
          await this._removeDoomed(tombstonedDoomed, uuidToNative, nativeToUUID, protectedIds);
        } else {
          await this._removeDoomed(doomed, uuidToNative, nativeToUUID, protectedIds);
        }
      }

      // Final 1:1 enforcement before persisting. This replaces a blind
      // backfill of nativeToUUID from uuidToNative, which turned any
      // collision into a silent overwrite of the other copy's mapping.
      ({ nativeToUUID, uuidToNative } = repairIdMaps(nativeToUUID, uuidToNative));

      // Drop tags for nodes no longer in the tree so the map can't grow forever.
      for (const u of Object.keys(slotOverride)) {
        if (!byId.has(u)) {
          delete slotOverride[u];
        }
      }

      await this.storage.setBookmarkIdMaps({ nativeToUUID, uuidToNative, slotOverride });
      if (applyFailures > 0) {
        // Partial apply must never advance the version/base or mark the
        // profile dirty: dirty makes the next runSync push first, and
        // pushing this incomplete local tree would delete the very
        // survivors that failed to apply from the server. Keep the old
        // version so the next pull retries the same server tree.
        await this.storage.setBookmarkSyncState({
          lastError: sweepError || `bookmark_apply_partial:${applyFailures}`,
          localDirty: false
        });
        return;
      }
      // Automatic empty-folder cleanup runs only on a clean apply: a
      // guard-parked sweep means the tree needs a human, not another
      // deletion pass. The merge base below stays the server tree as
      // applied (empty folders included); the cleanup deletion is the
      // local change the follow-up push propagates.
      const cleaned = sweepError
        ? { removed: 0 }
        : await this._removeEmptyFoldersLocked({ manual: false });
      await this.storage.setBookmarkSyncState({
        lastServerVersion: version,
        // The merge base for the next conflict: what the server held at this
        // version. Without it a merge cannot tell a deletion from an addition.
        lastServerNodes: snapshotNodes(nodes),
        lastSyncedAt: Date.now(),
        lastError: sweepError || null,
        // A completed sweep resolves any conflict an earlier blocked
        // sweep parked; a still-blocked sweep keeps its parked conflict.
        ...(sweepError ? {} : { pendingConflict: null }),
        localDirty: legacy.changed || cleaned.removed > 0
      });
      if (legacy.changed || cleaned.removed > 0) {
        // The server still holds the placeholder roots / empty folders;
        // upload the corrected tree once so other devices converge.
        void this.push().catch((e) => logger.warn('Bookmark post-apply push', e));
      }
    }

    /**
     * Remove doomed mapped copies. Only topmost natives are trashed and
     * removeTree'd — a tombstoned folder's descendants are doomed too, and
     * capturing/removing every one of thousands individually is quadratic
     * storage churn. Id maps are cleaned for every doomed UUID.
     */
    async _removeDoomed(doomed, uuidToNative, nativeToUUID, protectedIds) {
      const nativeByUUID = new Map();
      for (const u of doomed) {
        const nid = uuidToNative[u];
        if (nid && !protectedIds.has(String(nid))) {
          nativeByUUID.set(u, String(nid));
        }
      }
      const doomedNatives = new Set(nativeByUUID.values());
      let topmost = [...doomedNatives];
      try {
        const tree = await this.ext.bookmarks.getTree();
        const parentOf = new Map();
        const walk = (node) => {
          for (const c of (node && node.children) || []) {
            parentOf.set(String(c.id), String(node.id));
            walk(c);
          }
        };
        walk(tree && tree[0]);
        topmost = topmost.filter((nid) => {
          let cur = parentOf.get(nid);
          while (cur != null) {
            if (doomedNatives.has(cur)) return false;
            cur = parentOf.get(cur);
          }
          return true;
        });
      } catch (e) {
        logger.warn('Bookmark sweep tree walk failed; removing individually', e);
      }
      // Rescue collateral: removeTree on a doomed folder would also delete
      // children that are not doomed — live mapped survivors physically
      // inside it, and unmapped local bookmarks never synced. Move every
      // non-doomed node whose parent is doomed to its nearest non-doomed
      // ancestor before removing anything.
      try {
        const tree = await this.ext.bookmarks.getTree();
        const parentOf = new Map();
        const all = [];
        const walk = (node) => {
          for (const c of (node && node.children) || []) {
            parentOf.set(String(c.id), String(node.id));
            all.push(c);
            walk(c);
          }
        };
        walk(tree && tree[0]);
        for (const c of all) {
          const nid = String(c.id);
          if (doomedNatives.has(nid) || protectedIds.has(nid)) {
            continue;
          }
          let cur = parentOf.get(nid);
          if (!cur || !doomedNatives.has(cur)) {
            continue;
          }
          while (cur != null && doomedNatives.has(cur)) {
            cur = parentOf.get(cur);
          }
          if (cur != null) {
            try {
              await this.ext.bookmarks.move(nid, { parentId: cur });
            } catch (e) {
              logger.warn('Bookmark sweep rescue move', e);
            }
          }
        }
      } catch (e) {
        logger.warn('Bookmark sweep rescue failed', e);
      }
      await this._trashSubtrees(topmost);
      for (const nid of topmost) {
        try {
          // remove() rejects on non-empty folders; removeTree() covers both.
          await this.ext.bookmarks.removeTree(nid);
        } catch (e) {
          logger.warn('Bookmark orphan remove', e);
        }
      }
      for (const u of doomed) {
        const nid = uuidToNative[u];
        delete uuidToNative[u];
        if (nid && nativeToUUID[nid] === u) {
          delete nativeToUUID[nid];
        }
      }
    }

    /**
     * Record subtrees before deleting them, so a sync that removes the wrong
     * thing is an annoyance rather than a loss. One trash batch and one
     * storage write for the whole sweep. Capped and time-limited; this is
     * an undo window, not a second copy of the user's bookmarks.
     */
    async _trashSubtrees(nativeIds) {
      try {
        const items = [];
        const flatten = (node, path) => {
          if (!node) return;
          const here = path ? `${path}/${node.title || ''}` : node.title || '';
          if (node.url) {
            items.push({ title: node.title || '', url: node.url, path });
          } else if (this._isFolderNode(node) &&
                     !ROOT_SLOT_BY_NATIVE[String(node.id)]) {
            // Folder structure is part of the undo record: an empty
            // folder removed by cleanup must be restorable as a folder,
            // not vanish because it held no URLs.
            items.push({ title: node.title || '', url: null, path, kind: 'folder' });
          }
          for (const c of node.children || []) {
            flatten(c, here);
          }
        };
        for (const nativeId of nativeIds) {
          const sub = await this.ext.bookmarks.getSubTree(nativeId);
          for (const node of sub || []) {
            flatten(node, '');
          }
        }
        if (items.length === 0) {
          return;
        }
        const trash = await this.storage.get('bookmarkTrash', []);
        const cutoff = Date.now() - TRASH_TTL_MS;
        const kept = (Array.isArray(trash) ? trash : []).filter((e) => e && e.deletedAt > cutoff);
        kept.push({ deletedAt: Date.now(), items });
        await this.storage.set('bookmarkTrash', kept.slice(-TRASH_MAX_BATCHES));
      } catch (e) {
        logger.warn('Bookmark trash capture failed', e);
      }
    }

    async _trashSubtree(nativeId) {
      return this._trashSubtrees([nativeId]);
    }

    /** Recreate everything still inside the undo window, into "Other bookmarks". */
    async restoreTrash() {
      return this._withSyncLock(() => this._restoreTrashLocked());
    }

    async _restoreTrashLocked() {
      const trash = await this.storage.get('bookmarkTrash', []);
      const cutoff = Date.now() - TRASH_TTL_MS;
      const batches = (Array.isArray(trash) ? trash : []).filter((e) => e && e.deletedAt > cutoff);
      if (batches.length === 0) {
        return { ok: true, restored: 0 };
      }
      const maps = await this.storage.getBookmarkIdMaps();
      const uuidToNative = { ...(maps.uuidToNative || {}) };
      const nativeToUUID = { ...(maps.nativeToUUID || {}) };
      await this._seedRootMappings(nativeToUUID, uuidToNative);
      const parentId = this._resolveRootParent(
        rootUUID('other'),
        uuidToNative,
        await this.getDefaultParentId()
      );

      let restored = 0;
      let restoreFailed = 0;
      const totalItems = batches.reduce((n, b) => n + ((b.items && b.items.length) || 0), 0);
      this._applying = true;
      this._editDuringApply = false;
      try {
        const folder = await this.ext.bookmarks.create({
          parentId,
          title: `Restored bookmarks ${new Date().toLocaleDateString()}`
        });
        // Recreate the captured folder structure under the restore
        // folder. Folder items carry their parent path; URL items carry
        // the folder chain they sat in. Paths are title chains joined
        // with '/', as captured.
        const folderByPath = new Map([['', String(folder.id)]]);
        const ensurePath = async (path) => {
          const key = path || '';
          if (folderByPath.has(key)) {
            return folderByPath.get(key);
          }
          const cut = key.lastIndexOf('/');
          const parentPath = cut >= 0 ? key.slice(0, cut) : '';
          const title = cut >= 0 ? key.slice(cut + 1) : key;
          const parentId = await ensurePath(parentPath);
          const created = await this.ext.bookmarks.create({ parentId, title });
          folderByPath.set(key, String(created.id));
          return String(created.id);
        };
        for (const batch of batches) {
          for (const it of batch.items || []) {
            try {
              if (it.kind === 'folder' || !it.url) {
                const parentId = await ensurePath(it.path || '');
                const created = await this.ext.bookmarks.create({
                  parentId,
                  title: it.title || ''
                });
                const ownPath = it.path ? `${it.path}/${it.title || ''}` : (it.title || '');
                folderByPath.set(ownPath, String(created.id));
              } else {
                const parentId = await ensurePath(it.path || '');
                await this.ext.bookmarks.create({
                  parentId,
                  title: it.title,
                  url: it.url
                });
              }
              restored++;
            } catch (e) {
              restoreFailed++;
              logger.warn('Bookmark restore item failed', e);
            }
          }
        }
      } finally {
        if (this._applyingTimer) {
          clearTimeout(this._applyingTimer);
        }
        this._applyingTimer = setTimeout(() => {
          this._applyingTimer = null;
          this._applying = false;
          void this._checkDirtyAfterApply().catch((e) =>
            logger.warn('Bookmark post-restore dirty check', e)
          );
        }, 3000);
      }
      // Keep the trash unless every item restored: clearing it after a
      // partial restore permanently loses the remainder.
      if (restoreFailed === 0 && restored >= totalItems) {
        await this.storage.set('bookmarkTrash', []);
      }
      if (restored > 0) {
        // Restored bookmarks are a local change like any other: mark dirty
        // immediately (the _applying guard suppresses the listener path) and
        // queue a push so they reach the server instead of sitting local
        // until the next unrelated edit. The push queues behind this lock.
        this._dirtyToken++;
        await this.storage.setBookmarkSyncState({ localDirty: true });
        const config = await this.storage.getConfig();
        if (config.bookmarkSyncEnabled !== false &&
            config.bookmarkSyncDirection !== 'download_only') {
          void this.push().catch((e) => logger.warn('Bookmark push after trash restore', e));
        }
      }
      return { ok: restoreFailed === 0, restored, failed: restoreFailed };
    }

    async trashSummary() {
      const trash = await this.storage.get('bookmarkTrash', []);
      const cutoff = Date.now() - TRASH_TTL_MS;
      const batches = (Array.isArray(trash) ? trash : []).filter((e) => e && e.deletedAt > cutoff);
      return {
        batches: batches.length,
        items: batches.reduce((n, b) => n + ((b.items && b.items.length) || 0), 0),
        newestAt: batches.length ? Math.max(...batches.map((b) => b.deletedAt)) : null
      };
    }

    async _create(n, parentId, index, uuidToNative, nativeToUUID) {
      const isFolder = !n.url || n.url === '';

      // Create-path guard: before creating, adopt an unmapped local
      // sibling that is already the same bookmark (same parent, same
      // normalised URL) or the same folder (same parent, same title).
      // _adoptByContent re-links by full path first, but it can miss —
      // a parent folder adopted/created under a different path, an
      // ambiguous key, a node that appeared after adoption ran — and
      // creating anyway is exactly how duplicate copies were born.
      // Only an *unmapped* sibling (or one already mapped to this UUID)
      // may be claimed, in sibling order, so mapped distinct copies —
      // including legitimately identical siblings — are never conflated,
      // and repeated incoming copies claim successive local copies.
      try {
        const siblings = await this.ext.bookmarks.getChildren(parentId);
        const wantedUrl = isFolder ? null : normalizeUrlForMatch(n.url);
        const existing = (siblings || []).find((sib) => {
          if (!sib || sib.id == null || ROOT_SLOT_BY_NATIVE[String(sib.id)]) {
            return false; // never claim a permanent root folder
          }
          const owner = nativeToUUID[String(sib.id)];
          if (owner && owner !== n.id) {
            return false;
          }
          return isFolder
            ? !sib.url && (sib.title || '') === (n.title || '')
            : !!sib.url && normalizeUrlForMatch(sib.url) === wantedUrl;
        });
        if (existing) {
          const eid = String(existing.id);
          this._linkIdMaps(n.id, eid, uuidToNative, nativeToUUID);
          // Converge on the server copy, as the mapped-node apply path
          // does, so the adopted title/URL do not bounce back as an edit.
          try {
            await this.ext.bookmarks.update(eid, {
              title: n.title || '',
              ...(isFolder ? {} : { url: n.url })
            });
          } catch (e) {
            logger.warn('Bookmark adopt-on-create update', e);
          }
          return;
        }
      } catch (e) {
        // getChildren can fail on invalid parentId; fall through to create.
      }

      // Server positions can be sparse (dedupe removed siblings), so the
      // requested index may exceed the local child count; Firefox throws
      // "Index out of bounds" instead of appending. Clamp to append.
      let safeIndex = index;
      try {
        const siblings = await this.ext.bookmarks.getChildren(parentId);
        if (Array.isArray(siblings)) {
          safeIndex = Math.min(Math.max(0, index || 0), siblings.length);
        }
      } catch (e) { /* fall through with requested index */ }
      const created = await this.ext.bookmarks.create({
        parentId,
        index: safeIndex,
        title: n.title || '',
        url: isFolder ? undefined : n.url
      });
      this._linkIdMaps(n.id, String(created.id), uuidToNative, nativeToUUID);
    }

    /**
     * Link uuid <-> native in both maps, clearing any stale half-links so
     * the pair stays 1:1 (a recreated node must not leave its old native
     * still claiming the UUID, or vice versa).
     */
    _linkIdMaps(uuid, nativeId, uuidToNative, nativeToUUID) {
      const previousNative = uuidToNative[uuid];
      if (previousNative && String(previousNative) !== nativeId &&
          nativeToUUID[String(previousNative)] === uuid) {
        delete nativeToUUID[String(previousNative)];
      }
      const previousUUID = nativeToUUID[nativeId];
      if (previousUUID && previousUUID !== uuid &&
          uuidToNative[previousUUID] &&
          String(uuidToNative[previousUUID]) === nativeId) {
        delete uuidToNative[previousUUID];
      }
      uuidToNative[uuid] = nativeId;
      nativeToUUID[nativeId] = uuid;
    }

    async getDefaultParentId() {
      const t = await this.ext.bookmarks.getTree();
      const root = t && t[0];
      const ch = (root && root.children) || [];
      if (ch[0]) {
        return String(ch[0].id);
      }
      return '1';
    }

    async resolveConflict(choice) {
      return this._withSyncLock(() => this._resolveConflictLocked(choice));
    }

    async _resolveConflictLocked(choice) {
      const config = await this.storage.getConfig();
      if (config.serverUrl && config.deviceToken) {
        this.api.configure(config.serverUrl, config.deviceToken);
      }
      const st = await this.storage.getBookmarkSyncState();
      const p = st.pendingConflict;
      if (!p) {
        return { ok: false, error: 'no_conflict' };
      }
      if (choice === 'use_server' || choice === 'server') {
        const tombstones = await this._rememberTombstones(p.tombstones);
        const nodes = filterTombstoned(p.nodes || [], tombstones);
        const sv = p.serverVersion != null ? p.serverVersion : p.server_version;
        await this._applyGuarded(sv, p.nodes || [], {
          deleteOrphans: true,
          forceSweep: true,
          tombstones
        });
        const after = await this.storage.getBookmarkSyncState();
        await this.storage.setBookmarkSyncState({
          // Apply clears the conflict on success; if the sweep re-parked
          // it, keep it visible instead of pretending it resolved.
          ...(after.pendingConflict
            ? {}
            : { pendingConflict: null, lastError: null }),
          lastServerNodes: snapshotNodes(nodes)
        });
        const finalState = await this.storage.getBookmarkSyncState();
        return finalState.pendingConflict
          ? { ok: false, error: finalState.lastError || 'conflict_still_parked' }
          : { ok: true };
      }
      if (choice === 'use_local' || choice === 'local') {
        // Choosing this at the prompt is the acknowledgement that unblocks the
        // automatic local_wins path for later conflicts.
        await this.storage.setConfig({ bookmarkLocalWinsAcknowledged: true });
        const built = await this.buildNodesForServer();
        const tombstones = await this._rememberTombstones(p.tombstones);
        const nodes = this._sanitizeNodes(filterTombstoned(built.nodes, tombstones));
        const sv = p.serverVersion != null ? p.serverVersion : p.server_version;
        const body = { base_version: sv, nodes };
        const res = await this.api.putBookmarks(body);
        const v = parseVersion(res);
        await this.storage.setBookmarkSyncState({
          lastServerVersion: v,
          lastServerNodes: snapshotNodes(nodes),
          localDirty: false,
          pendingConflict: null,
          lastError: null
        });
        return { ok: true, version: v };
      }
      return { ok: false, error: 'unknown_choice' };
    }
  }

  globalScope.BookmarkManager = BookmarkManager;
  // Exported for tests: the merge is the part worth pinning down.
  globalScope.mergeBookmarkTrees = mergeNodeTrees;
  globalScope.normalizeBookmarkUrlForMatch = normalizeUrlForMatch;
  globalScope.repairBookmarkIdMaps = repairIdMaps;
  globalScope.filterTombstonedBookmarks = filterTombstoned;
})(typeof self !== 'undefined' ? self : window);
