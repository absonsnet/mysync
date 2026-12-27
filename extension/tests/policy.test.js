/**
 * @jest-environment jsdom
 */

// policy.js is loaded by tests/setup.js (real load order); requiring it
// again is a no-op but keeps the dependency explicit.
require('../shared/policy.js');

const policy = global.MySyncPolicy;

describe('policy defaults', () => {
  test('default sync interval is 5 minutes', () => {
    expect(policy.DEFAULT_SYNC_INTERVAL_MS).toBe(300000);
  });
});

describe('isSyncableUrl (allowlist: http/https only)', () => {
  test.each([
    'http://example.com/',
    'https://example.com/path?q=1#frag',
    'HTTPS://EXAMPLE.COM/',
    '  https://example.com/  '
  ])('accepts %s', (url) => {
    expect(policy.isSyncableUrl(url)).toBe(true);
    expect(policy.isRestrictedUrl(url)).toBe(false);
  });

  test.each([
    'chrome://settings/',
    'chrome-extension://abcdef/popup.html',
    'moz-extension://abcdef/popup.html',
    'about:blank',
    'about:config',
    'file:///home/user/secret.txt',
    'data:text/html,<script>alert(1)</script>',
    'blob:https://example.com/1234',
    'javascript:alert(1)',
    'view-source:https://example.com/',
    'devtools://devtools/bundled/inspector.html',
    'ftp://example.com/file',
    'ws://example.com/socket',
    'wss://example.com/socket',
    '',
    '   ',
    'not a url',
    'example.com/no-scheme'
  ])('rejects %s', (url) => {
    expect(policy.isSyncableUrl(url)).toBe(false);
    expect(policy.isRestrictedUrl(url)).toBe(true);
  });

  test.each([null, undefined, 42, {}, []])('rejects non-string %p', (url) => {
    expect(policy.isSyncableUrl(url)).toBe(false);
  });
});

describe('isOpenableUrl (http/https plus about:blank only)', () => {
  test.each([
    'http://example.com/',
    'https://example.com/',
    'about:blank',
    // Pathname is still "blank" with a query/fragment, so this is
    // openable by the current check; pinned so a change is deliberate.
    'about:blank?x=1#y'
  ])('accepts %s', (url) => {
    expect(policy.isOpenableUrl(url)).toBe(true);
  });

  test.each([
    'about:config',
    'javascript:alert(1)',
    'data:text/html,hi',
    'file:///etc/passwd',
    'chrome://settings/',
    'chrome-extension://abcdef/page.html',
    '',
    'garbage'
  ])('rejects %s', (url) => {
    expect(policy.isOpenableUrl(url)).toBe(false);
  });

  test.each([null, undefined, 0])('rejects non-string %p', (url) => {
    expect(policy.isOpenableUrl(url)).toBe(false);
  });
});

describe('sanitizeFaviconUrl', () => {
  test('keeps https favicons', () => {
    expect(policy.sanitizeFaviconUrl('https://example.com/favicon.ico'))
      .toBe('https://example.com/favicon.ico');
  });

  test('keeps data:image favicons (any case)', () => {
    const png = 'data:image/png;base64,iVBORw0KGgo=';
    expect(policy.sanitizeFaviconUrl(png)).toBe(png);
    expect(policy.sanitizeFaviconUrl('DATA:IMAGE/SVG+XML,<svg/>'))
      .toBe('DATA:IMAGE/SVG+XML,<svg/>');
  });

  test.each([
    'http://example.com/favicon.ico', // plain http is not acceptable
    'javascript:alert(1)',
    'data:text/html,<script>alert(1)</script>',
    'data:application/octet-stream;base64,AAAA',
    'file:///etc/passwd',
    'chrome://favicon/https://example.com/',
    '',
    'not a url'
  ])('rejects %s', (url) => {
    expect(policy.sanitizeFaviconUrl(url)).toBe('');
  });

  test('rejects oversize values, accepts exactly at the cap', () => {
    const atCap = 'https://example.com/' + 'a'.repeat(policy.FAVICON_MAX_LENGTH - 20);
    expect(atCap.length).toBe(policy.FAVICON_MAX_LENGTH);
    expect(policy.sanitizeFaviconUrl(atCap)).toBe(atCap);
    expect(policy.sanitizeFaviconUrl(atCap + 'a')).toBe('');
    const bigData = 'data:image/png;base64,' + 'A'.repeat(policy.FAVICON_MAX_LENGTH);
    expect(policy.sanitizeFaviconUrl(bigData)).toBe('');
  });

  test.each([null, undefined, 42])('rejects non-string %p', (url) => {
    expect(policy.sanitizeFaviconUrl(url)).toBe('');
  });
});

describe('mergeRemoteDevices', () => {
  const dev = (id, tabs) => ({ device_id: id, tabs });
  const tab = (url) => ({ url });

  test('full pull is authoritative: cached devices absent from it are dropped', () => {
    const existing = [dev('a', [tab('https://a.example/')]), dev('b', [tab('https://b.example/')])];
    const incoming = [dev('b', [tab('https://b2.example/')])];
    const merged = policy.mergeRemoteDevices(existing, incoming, 0);
    expect(merged.map((d) => d.device_id)).toEqual(['b']);
    expect(merged[0].tabs[0].url).toBe('https://b2.example/');
  });

  test('full pull keeps zero-tab devices visible with 0 tabs', () => {
    const incoming = [dev('a', []), dev('b', [tab('https://b.example/')]), dev('c', undefined), dev('d', null)];
    const merged = policy.mergeRemoteDevices([], incoming, 0);
    expect(merged.map((d) => d.device_id)).toEqual(['a', 'b', 'c', 'd']);
    expect(merged.find((d) => d.device_id === 'a').tabs).toEqual([]);
    expect(merged.find((d) => d.device_id === 'c').tabs).toEqual([]);
    expect(merged.find((d) => d.device_id === 'd').tabs).toEqual([]);
  });

  test('full pull with empty response clears the cache', () => {
    const existing = [dev('a', [tab('https://a.example/')])];
    expect(policy.mergeRemoteDevices(existing, [], 0)).toEqual([]);
    expect(policy.mergeRemoteDevices(existing, null, 0)).toEqual([]);
    expect(policy.mergeRemoteDevices(existing, undefined, undefined)).toEqual([]);
  });

  test('incremental pull unions: unmentioned cached devices are kept', () => {
    const existing = [dev('a', [tab('https://a.example/')]), dev('b', [tab('https://b.example/')])];
    const incoming = [dev('b', [tab('https://b-new.example/')]), dev('c', [tab('https://c.example/')])];
    const merged = policy.mergeRemoteDevices(existing, incoming, 7);
    const byId = Object.fromEntries(merged.map((d) => [d.device_id, d]));
    expect(Object.keys(byId).sort()).toEqual(['a', 'b', 'c']);
    expect(byId.a.tabs[0].url).toBe('https://a.example/');
    expect(byId.b.tabs[0].url).toBe('https://b-new.example/');
  });

  test('incremental pull with no overlap keeps the whole cache (not a reset)', () => {
    const existing = [dev('a', [tab('https://a.example/')])];
    const incoming = [dev('z', [tab('https://z.example/')])];
    const merged = policy.mergeRemoteDevices(existing, incoming, 3);
    expect(merged.map((d) => d.device_id).sort()).toEqual(['a', 'z']);
  });

  test('incremental empty response keeps the cache untouched', () => {
    const existing = [dev('a', [tab('https://a.example/')])];
    expect(policy.mergeRemoteDevices(existing, [], 3)).toEqual(existing);
  });

  test('incoming device with no tabs replaces its cached entry with 0 tabs (incremental)', () => {
    const existing = [dev('a', [tab('https://a.example/')]), dev('b', [tab('https://b.example/')])];
    const merged = policy.mergeRemoteDevices(existing, [dev('a', [])], 3);
    expect(merged.map((d) => d.device_id).sort()).toEqual(['a', 'b']);
    expect(merged.find((d) => d.device_id === 'a').tabs).toEqual([]);
  });

  test('devices without an id are ignored; alternate id fields work', () => {
    const incoming = [
      { tabs: [tab('https://no-id.example/')] },
      { deviceId: 'camel', tabs: [tab('https://camel.example/')] },
      { id: 'plain', tabs: [tab('https://plain.example/')] }
    ];
    const merged = policy.mergeRemoteDevices([], incoming, 0);
    expect(merged).toHaveLength(2);
  });

  test('cached zero-tab devices survive an incremental merge', () => {
    const existing = [dev('a', []), dev('b', [tab('https://b.example/')])];
    const merged = policy.mergeRemoteDevices(existing, [], 3);
    expect(merged.map((d) => d.device_id).sort()).toEqual(['a', 'b']);
    expect(merged.find((d) => d.device_id === 'a').tabs).toEqual([]);
  });
});

describe('normalizeServerUrl / serverOriginPattern', () => {
  test('normalize trims and strips trailing slashes', () => {
    expect(policy.normalizeServerUrl('  https://sync.example.com///  '))
      .toBe('https://sync.example.com');
    expect(policy.normalizeServerUrl('https://sync.example.com')).toBe('https://sync.example.com');
    expect(policy.normalizeServerUrl('')).toBe('');
    expect(policy.normalizeServerUrl(null)).toBe('');
    expect(policy.normalizeServerUrl(42)).toBe('');
  });

  test('origin pattern is scheme+host, port omitted, never a wildcard host', () => {
    // Port omitted on purpose: Firefox match patterns do not support
    // ports, so naming one made the permission ungrantable there for
    // any server on a custom port (the default :8787 included). A
    // portless pattern matches any port in Chrome and Firefox alike.
    expect(policy.serverOriginPattern('https://sync.example.com'))
      .toBe('https://sync.example.com/*');
    expect(policy.serverOriginPattern('https://sync.example.com:8443/some/path?x=1'))
      .toBe('https://sync.example.com/*');
    expect(policy.serverOriginPattern('http://localhost:8787'))
      .toBe('http://localhost/*');
    expect(policy.serverOriginPattern('http://192.168.1.10:8787/'))
      .toBe('http://192.168.1.10/*');
    expect(policy.serverOriginPattern('https://sync.example.com/'))
      .toBe('https://sync.example.com/*');
  });

  test.each(['', 'not a url', 'ftp://example.com/', 'javascript:alert(1)', null, undefined])(
    'origin pattern is null for %p',
    (url) => {
      expect(policy.serverOriginPattern(url)).toBeNull();
    }
  );
});

describe('host permission request', () => {
  const origBrowser = global.browser;
  const origChrome = global.chrome;
  const setPerms = (permissions) => {
    global.browser = { permissions };
    global.chrome = global.browser;
  };
  afterEach(() => { global.browser = origBrowser; global.chrome = origChrome; });

  test('request is called directly (no awaited contains spending the gesture) with the portless pattern', async () => {
    const calls = [];
    setPerms({
      contains: jest.fn(async () => { calls.push('contains'); return false; }),
      request: jest.fn(async (arg) => { calls.push(['request', arg]); return true; })
    });
    await expect(policy.requestServerHostPermission('http://192.168.1.10:8787'))
      .resolves.toBe(true);
    expect(calls).toEqual([['request', { origins: ['http://192.168.1.10/*'] }]]);
  });

  test('declined request resolves false, never throws', async () => {
    setPerms({ request: jest.fn(async () => false) });
    await expect(policy.requestServerHostPermission('https://sync.example.com'))
      .resolves.toBe(false);
    setPerms({ request: jest.fn(async () => { throw new Error('gesture'); }) });
    await expect(policy.requestServerHostPermission('https://sync.example.com'))
      .resolves.toBe(false);
  });

  test('hasServerHostPermission checks the portless pattern', async () => {
    const contains = jest.fn(async () => true);
    setPerms({ contains });
    await expect(policy.hasServerHostPermission('http://localhost:8787')).resolves.toBe(true);
    expect(contains).toHaveBeenCalledWith({ origins: ['http://localhost/*'] });
  });
});

describe('token expiry decoding', () => {
  function unsignedJwt(payload) {
    const b64url = (obj) =>
      Buffer.from(JSON.stringify(obj), 'utf8').toString('base64')
        .replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '');
    return `${b64url({ alg: 'none', typ: 'JWT' })}.${b64url(payload)}.signature`;
  }

  test('decodeTokenExpiryMs reads exp as epoch ms', () => {
    const expSeconds = 1893456000; // 2030-01-01T00:00:00Z
    expect(policy.decodeTokenExpiryMs(unsignedJwt({ sub: 'dev-1', exp: expSeconds })))
      .toBe(expSeconds * 1000);
  });

  test.each([
    '',
    'not-a-jwt',
    'only.two',
    'a.b.c.d',
    null,
    undefined,
    42
  ])('decodeTokenExpiryMs is null for %p', (token) => {
    expect(policy.decodeTokenExpiryMs(token)).toBeNull();
  });

  test('decodeTokenExpiryMs is null without a positive numeric exp', () => {
    expect(policy.decodeTokenExpiryMs(unsignedJwt({ sub: 'dev-1' }))).toBeNull();
    expect(policy.decodeTokenExpiryMs(unsignedJwt({ exp: 0 }))).toBeNull();
    expect(policy.decodeTokenExpiryMs(unsignedJwt({ exp: 'soon' }))).toBeNull();
    expect(policy.decodeTokenExpiryMs('aaa.!!!not-base64-json!!!.ccc')).toBeNull();
  });

  test('configTokenExpiryMs prefers the stored expiry, falls back to the JWT', () => {
    const token = unsignedJwt({ exp: 1893456000 });
    expect(policy.configTokenExpiryMs({
      deviceToken: token,
      tokenExpiresAt: '2031-06-15T12:00:00.000Z'
    })).toBe(Date.parse('2031-06-15T12:00:00.000Z'));
    expect(policy.configTokenExpiryMs({ deviceToken: token, tokenExpiresAt: '' }))
      .toBe(1893456000000);
    // Unparseable stored value falls back to the JWT instead of NaN.
    expect(policy.configTokenExpiryMs({ deviceToken: token, tokenExpiresAt: 'junk' }))
      .toBe(1893456000000);
    expect(policy.configTokenExpiryMs({ deviceToken: 'opaque', tokenExpiresAt: '' })).toBeNull();
    expect(policy.configTokenExpiryMs(null)).toBeNull();
    expect(policy.configTokenExpiryMs(undefined)).toBeNull();
  });
});
