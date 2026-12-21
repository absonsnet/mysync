/**
 * @jest-environment jsdom
 */

// Tab event queue: coalescing, cap, upload acknowledgement removal, and
// the mutex that serializes read-modify-write cycles. Load order matters:
// tab-manager captures MySyncPolicy at load time.
require('../shared/policy.js');
require('../src/background/tab-manager.js');

const TabManager = global.TabManager;

function fakeStorage() {
  let queued = [];
  const kv = {};
  // A tick of latency on reads: without the queue mutex, concurrent
  // storeTabEvent calls would read the same snapshot and lose events.
  const tick = () => new Promise((resolve) => setTimeout(resolve, 1));
  return {
    async getQueuedEvents() {
      await tick();
      return JSON.parse(JSON.stringify(queued));
    },
    async setQueuedEvents(events) {
      queued = JSON.parse(JSON.stringify(events));
    },
    async clearQueuedEvents() {
      queued = [];
    },
    async set(key, value) {
      kv[key] = value;
    },
    async get(key, fallback) {
      return key in kv ? kv[key] : fallback;
    },
    async getConfig() {
      return { serverUrl: '', deviceToken: '' };
    },
    seed(events) {
      queued = JSON.parse(JSON.stringify(events));
    },
    peek() {
      return JSON.parse(JSON.stringify(queued));
    }
  };
}

function makeManager() {
  const storage = fakeStorage();
  const manager = new TabManager({ storage, apiClient: {} });
  return { storage, manager };
}

const ev = (cid, url, title, eventType = 'update', occurredAt = '2026-12-21T00:00:00.000Z') => ({
  eventType,
  url,
  title,
  faviconUrl: '',
  windowId: 1,
  tabCorrelationId: cid,
  clientTabId: 1,
  occurredAt
});

describe('TabManager queue coalescing', () => {
  test('same tab + URL + type coalesces, keeping the latest title', async () => {
    const { storage, manager } = makeManager();
    await manager.storeTabEvent(ev('tab-1', 'https://example.com/', 'Loading…', 'update', '2026-12-21T00:00:01.000Z'));
    await manager.storeTabEvent(ev('tab-1', 'https://example.com/', 'Example Domain', 'update', '2026-12-21T00:00:02.000Z'));
    const queued = storage.peek();
    expect(queued).toHaveLength(1);
    expect(queued[0].title).toBe('Example Domain');
    expect(queued[0].occurredAt).toBe('2026-12-21T00:00:02.000Z');
  });

  test('navigation to a different URL appends instead of coalescing', async () => {
    const { storage, manager } = makeManager();
    await manager.storeTabEvent(ev('tab-1', 'https://example.com/', 'Example'));
    await manager.storeTabEvent(ev('tab-1', 'https://example.org/', 'Example Org'));
    expect(storage.peek().map((e) => e.url)).toEqual([
      'https://example.com/',
      'https://example.org/'
    ]);
  });

  test('a different event type for the same tab + URL appends', async () => {
    const { storage, manager } = makeManager();
    await manager.storeTabEvent(ev('tab-1', 'https://example.com/', 'Example', 'update'));
    await manager.storeTabEvent(ev('tab-1', 'https://example.com/', 'Example', 'close'));
    expect(storage.peek().map((e) => e.eventType)).toEqual(['update', 'close']);
  });

  test('a different tab with the same URL appends', async () => {
    const { storage, manager } = makeManager();
    await manager.storeTabEvent(ev('tab-1', 'https://example.com/', 'One'));
    await manager.storeTabEvent(ev('tab-2', 'https://example.com/', 'Two'));
    expect(storage.peek()).toHaveLength(2);
  });

  test('coalescing only matches the tab\u2019s latest event (A, B, A appends)', async () => {
    const { storage, manager } = makeManager();
    await manager.storeTabEvent(ev('tab-1', 'https://a.example/', 'A'));
    await manager.storeTabEvent(ev('tab-1', 'https://b.example/', 'B'));
    await manager.storeTabEvent(ev('tab-1', 'https://a.example/', 'A again'));
    expect(storage.peek().map((e) => e.title)).toEqual(['A', 'B', 'A again']);
  });
});

describe('TabManager queue cap', () => {
  test('queue is capped at 1000, dropping the oldest events', async () => {
    const { storage, manager } = makeManager();
    const seed = Array.from({ length: 1000 }, (_, i) =>
      ev(`tab-${i}`, `https://example.com/${i}`, `T${i}`));
    storage.seed(seed);
    await manager.storeTabEvent(ev('tab-new', 'https://example.com/new', 'New'));
    const queued = storage.peek();
    expect(queued).toHaveLength(1000);
    expect(queued[0].title).toBe('T1'); // T0 dropped
    expect(queued[queued.length - 1].title).toBe('New');
  });
});

describe('TabManager removeUploadedEvents', () => {
  test('removes acknowledged events, keeps keepIndexes and events queued during upload', async () => {
    const { storage, manager } = makeManager();
    const e1 = ev('tab-1', 'https://a.example/', 'A');
    const e2 = ev('tab-2', 'https://b.example/', 'B');
    const e3 = ev('tab-3', 'https://c.example/', 'C');
    const duringUpload = ev('tab-4', 'https://d.example/', 'D');
    storage.seed([e1, e2, e3, duringUpload]);

    // Server acknowledged e1 and e3; e2 (index 1) failed retryably.
    const remainingCount = await manager.removeUploadedEvents([e1, e2, e3], [1]);
    expect(remainingCount).toBe(2);
    expect(storage.peek().map((e) => e.title)).toEqual(['B', 'D']);
  });

  test('a coalesced replacement (newer title) is not mistaken for the uploaded copy', async () => {
    const { storage, manager } = makeManager();
    const uploaded = ev('tab-1', 'https://a.example/', 'Old title', 'update', '2026-12-21T00:00:01.000Z');
    const replacement = ev('tab-1', 'https://a.example/', 'New title', 'update', '2026-12-21T00:00:02.000Z');
    storage.seed([replacement]);

    const remainingCount = await manager.removeUploadedEvents([uploaded], []);
    expect(remainingCount).toBe(1);
    expect(storage.peek()[0].title).toBe('New title');
  });

  test('exact-JSON matching removes only one of two identical events', async () => {
    const { storage, manager } = makeManager();
    const e1 = ev('tab-1', 'https://a.example/', 'A');
    storage.seed([e1, { ...e1 }]);
    const remainingCount = await manager.removeUploadedEvents([e1], []);
    expect(remainingCount).toBe(1);
    expect(storage.peek()).toHaveLength(1);
  });

  test('removing events that are no longer queued is a no-op', async () => {
    const { storage, manager } = makeManager();
    const kept = ev('tab-9', 'https://z.example/', 'Z');
    storage.seed([kept]);
    const remainingCount = await manager.removeUploadedEvents(
      [ev('tab-1', 'https://a.example/', 'A')], []);
    expect(remainingCount).toBe(1);
    expect(storage.peek()[0].title).toBe('Z');
  });
});

describe('TabManager queue mutex', () => {
  test('concurrent storeTabEvent calls lose nothing', async () => {
    const { storage, manager } = makeManager();
    const count = 50;
    await Promise.all(
      Array.from({ length: count }, (_, i) =>
        manager.storeTabEvent(ev(`tab-${i}`, `https://example.com/${i}`, `T${i}`)))
    );
    const queued = storage.peek();
    expect(queued).toHaveLength(count);
    expect(new Set(queued.map((e) => e.title)).size).toBe(count);
  });

  test('concurrent same-tab updates coalesce to one event, last writer wins', async () => {
    const { storage, manager } = makeManager();
    await Promise.all(
      Array.from({ length: 20 }, (_, i) =>
        manager.storeTabEvent(
          ev('tab-1', 'https://example.com/', `Title ${i}`, 'update',
            `2026-12-21T00:00:${String(i).padStart(2, '0')}.000Z`)))
    );
    const queued = storage.peek();
    expect(queued).toHaveLength(1);
    expect(queued[0].title).toBe('Title 19');
  });

  test('a store racing an upload-removal keeps the new event', async () => {
    const { storage, manager } = makeManager();
    const e1 = ev('tab-1', 'https://a.example/', 'A');
    storage.seed([e1]);
    const e2 = ev('tab-2', 'https://b.example/', 'B');
    await Promise.all([
      manager.removeUploadedEvents([e1], []),
      manager.storeTabEvent(e2)
    ]);
    expect(storage.peek().map((e) => e.title)).toEqual(['B']);
  });
});

describe('TabManager clearEventQueue / getQueuedEvents', () => {
  test('clearEventQueue empties persisted and in-memory queue', async () => {
    const { storage, manager } = makeManager();
    await manager.storeTabEvent(ev('tab-1', 'https://a.example/', 'A'));
    expect(await manager.getQueuedEvents()).toHaveLength(1);
    await manager.clearEventQueue();
    expect(storage.peek()).toEqual([]);
    expect(manager.eventQueue).toEqual([]);
    expect(await manager.getQueuedEvents()).toEqual([]);
  });
});
