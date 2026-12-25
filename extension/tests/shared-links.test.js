/**
 * @jest-environment jsdom
 */

// Send-link-to-device: pure policy helpers (menu building, send
// payload, receiver dedupe/auto-open decision), the api-client
// methods, and the auto-open setting default.

require('../shared/policy.js');
require('../shared/api-client.js');
require('../shared/storage.js');

const policy = global.MySyncPolicy;

const DEVICES = [
  { id: 'own-1', device_name: 'This Laptop', browser: 'chrome' },
  { id: 'dev-2', device_name: 'Desktop Firefox', browser: 'firefox' },
  { id: 'dev-3', device_name: '', browser: 'chrome' },
  { id: 'dev-2', device_name: 'Duplicate Row', browser: 'firefox' },
  { id: 'dev-4', device_name: 'Revoked Phone', revoked_at: '2026-12-01T00:00:00Z' }
];

describe('sharedLinkTargets / sharedLinkMenuItems', () => {
  test('excludes own device, revoked devices, and duplicates', () => {
    expect(policy.sharedLinkTargets(DEVICES, 'own-1')).toEqual([
      { deviceId: 'dev-2', title: 'Desktop Firefox' },
      { deviceId: 'dev-3', title: 'Device' }
    ]);
  });

  test('menu items encode the target device id', () => {
    const items = policy.sharedLinkMenuItems(DEVICES, 'own-1');
    expect(items[0]).toEqual({
      id: 'mysync-send-link:dev-2',
      deviceId: 'dev-2',
      title: 'Desktop Firefox'
    });
    expect(policy.sharedLinkTargetFromMenuId(items[0].id)).toBe('dev-2');
    expect(policy.sharedLinkTargetFromMenuId('mysync-send-link')).toBe('');
    expect(policy.sharedLinkTargetFromMenuId('something-else')).toBe('');
    expect(policy.sharedLinkTargetFromMenuId(null)).toBe('');
  });

  test('no other devices means an empty menu', () => {
    expect(policy.sharedLinkMenuItems([DEVICES[0]], 'own-1')).toEqual([]);
    expect(policy.sharedLinkMenuItems([], 'own-1')).toEqual([]);
    expect(policy.sharedLinkMenuItems(null, '')).toEqual([]);
  });
});

describe('sharedLinkFromContext', () => {
  test('a clicked link wins and carries no invented title', () => {
    expect(
      policy.sharedLinkFromContext(
        { linkUrl: 'https://example.com/a', pageUrl: 'https://example.com/' },
        { url: 'https://example.com/', title: 'Example' }
      )
    ).toEqual({ url: 'https://example.com/a', title: '' });
  });

  test('page context sends the page URL with the tab title', () => {
    expect(
      policy.sharedLinkFromContext(
        { pageUrl: 'https://example.com/page' },
        { url: 'https://example.com/page', title: 'A Page' }
      )
    ).toEqual({ url: 'https://example.com/page', title: 'A Page' });
  });

  test('non-http(s) link/page is refused', () => {
    expect(
      policy.sharedLinkFromContext({ linkUrl: 'javascript:alert(1)' }, {})
    ).toBeNull();
    expect(
      policy.sharedLinkFromContext(
        { pageUrl: 'chrome://settings/' },
        { url: 'chrome://settings/', title: 'Settings' }
      )
    ).toBeNull();
    expect(policy.sharedLinkFromContext({}, {})).toBeNull();
    expect(policy.sharedLinkFromContext(null, null)).toBeNull();
  });
});

describe('buildSendSharedLinkPayload', () => {
  test('builds the server payload with trimmed fields', () => {
    expect(
      policy.buildSendSharedLinkPayload('dev-2', ' https://example.com/ ', ' Title ')
    ).toEqual({
      target_device_id: 'dev-2',
      url: 'https://example.com/',
      title: 'Title'
    });
  });

  test.each([
    ['', 'https://example.com/'],
    ['dev-2', 'javascript:alert(1)'],
    ['dev-2', 'data:text/html,hi'],
    ['dev-2', ''],
    [null, 'https://example.com/']
  ])('refuses target=%p url=%p', (target, url) => {
    expect(policy.buildSendSharedLinkPayload(target, url, 'x')).toBeNull();
  });
});

describe('decideSharedLinkAction (receiver)', () => {
  const link = {
    id: 'link-1',
    url: 'https://example.com/',
    title: 'Example',
    sender_device_id: 'dev-2',
    sender_device_name: 'Desktop Firefox',
    target_device_id: 'own-1'
  };

  test('default is auto-open; explicit off is notify', () => {
    expect(policy.decideSharedLinkAction(link, { seen: [] })).toBe('open');
    expect(policy.decideSharedLinkAction(link, {})).toBe('open');
    expect(policy.decideSharedLinkAction(link, { autoOpen: false, seen: [] }))
      .toBe('notify');
  });

  test('auto-open setting opens immediately', () => {
    expect(policy.decideSharedLinkAction(link, { autoOpen: true, seen: [] }))
      .toBe('open');
  });

  test('already-handled link is ignored (realtime + fetch dedupe)', () => {
    const seen = [{ id: 'link-1', at: Date.now() }];
    expect(policy.decideSharedLinkAction(link, { autoOpen: true, seen }))
      .toBe('ignore');
    expect(policy.decideSharedLinkAction(link, { autoOpen: false, seen: ['link-1'] }))
      .toBe('ignore');
  });

  test('malformed or non-http(s) links are ignored, never opened', () => {
    expect(policy.decideSharedLinkAction(
      { ...link, url: 'javascript:alert(1)' }, { autoOpen: true, seen: [] }
    )).toBe('ignore');
    expect(policy.decideSharedLinkAction(null, {})).toBe('ignore');
    expect(policy.decideSharedLinkAction({ url: 'https://example.com/' }, {}))
      .toBe('ignore');
  });

  test('notification names the sending device', () => {
    expect(policy.sharedLinkNotification(link)).toEqual({
      title: 'Link from Desktop Firefox',
      message: 'Example\nhttps://example.com/'
    });
    expect(policy.sharedLinkNotification({ ...link, title: '' }).message)
      .toBe('https://example.com/');
  });
});

describe('rememberSharedLink', () => {
  test('records, dedupes, and prunes expired entries', () => {
    const now = 100 * 24 * 60 * 60 * 1000;
    const seen = [
      { id: 'old', at: now - 15 * 24 * 60 * 60 * 1000 },
      { id: 'recent', at: now - 1000 },
      { id: 'link-1', at: now - 500 }
    ];
    const next = policy.rememberSharedLink(seen, 'link-1', now);
    expect(next).toEqual([
      { id: 'recent', at: now - 1000 },
      { id: 'link-1', at: now }
    ]);
    // Input not mutated.
    expect(seen).toHaveLength(3);
  });

  test('caps the remembered list', () => {
    let seen = [];
    for (let i = 0; i < 250; i++) {
      seen = policy.rememberSharedLink(seen, `link-${i}`, 1000 + i);
    }
    expect(seen).toHaveLength(200);
    expect(seen[seen.length - 1].id).toBe('link-249');
  });
});

describe('api-client shared-link methods', () => {
  function mockFetchJson(body, status = 200) {
    global.fetch = jest.fn(async () => ({
      ok: status >= 200 && status < 300,
      status,
      statusText: '',
      headers: {
        get: (name) =>
          name.toLowerCase() === 'content-type' ? 'application/json' : null
      },
      json: async () => body
    }));
  }

  function client() {
    const c = new global.APIClient();
    c.configure('https://sync.example.com', 'device-token');
    return c;
  }

  test('sendSharedLink posts the payload to /shared-links', async () => {
    mockFetchJson({ link: { id: 'link-1' } }, 201);
    await client().sendSharedLink('dev-2', 'https://example.com/', 'Example');
    const [url, options] = global.fetch.mock.calls[0];
    expect(url).toBe('https://sync.example.com/shared-links');
    expect(options.method).toBe('POST');
    expect(JSON.parse(options.body)).toEqual({
      target_device_id: 'dev-2',
      url: 'https://example.com/',
      title: 'Example'
    });
    expect(options.headers.Authorization).toBe('Bearer device-token');
  });

  test('sendSharedLink refuses non-http(s) without a request', async () => {
    mockFetchJson({});
    await expect(
      client().sendSharedLink('dev-2', 'javascript:alert(1)', 'x')
    ).rejects.toThrow(/http\/https/);
    expect(global.fetch).not.toHaveBeenCalled();
  });

  test('getPendingSharedLinks and ackSharedLink hit their endpoints', async () => {
    mockFetchJson({ links: [{ id: 'link-1', url: 'https://example.com/' }] });
    const pending = await client().getPendingSharedLinks();
    expect(pending.links).toHaveLength(1);
    expect(global.fetch.mock.calls[0][0])
      .toBe('https://sync.example.com/shared-links/pending');

    mockFetchJson({ message: 'Link acknowledged' });
    await client().ackSharedLink('link/1');
    const [url, options] = global.fetch.mock.calls[0];
    expect(url).toBe('https://sync.example.com/shared-links/link%2F1/ack');
    expect(options.method).toBe('POST');
  });

  test('pending tolerates a malformed body', async () => {
    mockFetchJson({ nope: true });
    await expect(client().getPendingSharedLinks()).resolves.toEqual({ links: [] });
  });
});

describe('sharedLinkAutoOpen setting', () => {
  beforeEach(() => {
    global.resetMockExtension();
  });

  test('defaults on; explicit off round-trips through config', async () => {
    const storage = new global.StorageManager();
    expect((await storage.getConfig()).sharedLinkAutoOpen).toBe(true);
    await storage.setConfig({ sharedLinkAutoOpen: false });
    expect((await storage.getConfig()).sharedLinkAutoOpen).toBe(false);
  });

  test('survives export/import validation', async () => {
    const storage = new global.StorageManager();
    await storage.setConfig({ sharedLinkAutoOpen: true });
    const exported = await storage.exportData();
    const clean = storage.validateImportData(exported);
    expect(clean.config.sharedLinkAutoOpen).toBe(true);
  });
});

describe('received-links inbox', () => {
  const link = {
    id: 'link-1',
    url: 'https://example.com/',
    title: 'Example',
    sender_device_name: 'Desktop Firefox'
  };

  test('add keeps a findable copy; remove clears it', () => {
    const inbox = policy.addReceivedSharedLink([], link, 1000);
    expect(inbox).toEqual([{
      id: 'link-1',
      url: 'https://example.com/',
      title: 'Example',
      senderDeviceId: '',
      senderDeviceName: 'Desktop Firefox',
      targetDeviceId: '',
      receivedAt: 1000
    }]);
    expect(policy.removeReceivedSharedLink(inbox, 'link-1', 2000)).toEqual([]);
  });

  test('re-adding the same link dedupes instead of stacking', () => {
    const once = policy.addReceivedSharedLink([], link, 1000);
    const twice = policy.addReceivedSharedLink(once, link, 2000);
    expect(twice).toHaveLength(1);
    expect(twice[0].receivedAt).toBe(2000);
  });

  test('prune drops expired and non-http entries', () => {
    const now = 100 * 24 * 60 * 60 * 1000;
    const list = [
      { ...link, id: 'old', receivedAt: now - 8 * 24 * 60 * 60 * 1000 },
      { ...link, id: 'bad', url: 'javascript:alert(1)', receivedAt: now },
      { ...link, id: 'fresh', receivedAt: now }
    ];
    expect(policy.pruneReceivedSharedLinks(list, now).map((l) => l.id))
      .toEqual(['fresh']);
  });
});
