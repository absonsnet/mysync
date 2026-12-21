// Jest setup for MySync extension tests.
// Provides a WebExtension API mock with a real in-memory storage.local
// (object semantics like the browser: get() with no key returns everything,
// get(key)/get([keys])/get({key: default}), set merges top-level keys,
// remove takes a key or key list). Values are deep-copied in and out, as
// the real API serializes them, so tests cannot pass by shared reference.

let storageData = {};

function clone(value) {
  if (value === null || typeof value !== 'object') {
    return value;
  }
  return JSON.parse(JSON.stringify(value));
}

async function storageGet(keys) {
  if (keys === undefined || keys === null) {
    return clone(storageData);
  }
  if (typeof keys === 'string') {
    return keys in storageData ? { [keys]: clone(storageData[keys]) } : {};
  }
  if (Array.isArray(keys)) {
    const out = {};
    for (const key of keys) {
      if (key in storageData) {
        out[key] = clone(storageData[key]);
      }
    }
    return out;
  }
  // Object form: { key: defaultValue }
  const out = {};
  for (const [key, fallback] of Object.entries(keys)) {
    out[key] = key in storageData ? clone(storageData[key]) : clone(fallback);
  }
  return out;
}

async function storageSet(items) {
  for (const [key, value] of Object.entries(items || {})) {
    storageData[key] = clone(value);
  }
}

async function storageRemove(keys) {
  for (const key of Array.isArray(keys) ? keys : [keys]) {
    delete storageData[key];
  }
}

async function storageClear() {
  storageData = {};
}

function listener() {
  return { addListener: jest.fn(), removeListener: jest.fn(), hasListener: jest.fn(() => false) };
}

global.browser = {
  storage: {
    local: {
      get: jest.fn(storageGet),
      set: jest.fn(storageSet),
      remove: jest.fn(storageRemove),
      clear: jest.fn(storageClear),
      getBytesInUse: jest.fn(() => Promise.resolve(JSON.stringify(storageData).length))
    },
    onChanged: listener()
  },
  runtime: {
    id: 'test-extension-id',
    getManifest: jest.fn(() => ({ version: '1.3.0' })),
    getURL: jest.fn((path) => `chrome-extension://test-id/${path}`),
    sendMessage: jest.fn(() => Promise.resolve()),
    onMessage: listener(),
    onStartup: listener(),
    onInstalled: listener()
  },
  tabs: {
    query: jest.fn(() => Promise.resolve([])),
    get: jest.fn(() => Promise.resolve({})),
    create: jest.fn(() => Promise.resolve({ id: 1 })),
    update: jest.fn(() => Promise.resolve({})),
    remove: jest.fn(() => Promise.resolve()),
    onCreated: listener(),
    onUpdated: listener(),
    onRemoved: listener(),
    onActivated: listener()
  },
  windows: {
    getAll: jest.fn(() => Promise.resolve([])),
    onCreated: listener(),
    onRemoved: listener()
  },
  bookmarks: {
    getTree: jest.fn(() =>
      Promise.resolve([
        {
          id: '0',
          title: '',
          children: [
            { id: '1', title: 'Bookmarks bar', children: [] },
            { id: '2', title: 'Other bookmarks', children: [] },
            { id: '3', title: 'Mobile bookmarks', children: [] }
          ]
        }
      ])
    ),
    get: jest.fn(() => Promise.resolve([])),
    getChildren: jest.fn(() => Promise.resolve([])),
    getSubTree: jest.fn(() => Promise.resolve([])),
    create: jest.fn((node) => Promise.resolve({ id: 'created-1', ...node })),
    update: jest.fn(() => Promise.resolve({})),
    move: jest.fn(() => Promise.resolve({})),
    remove: jest.fn(() => Promise.resolve()),
    removeTree: jest.fn(() => Promise.resolve()),
    onCreated: listener(),
    onRemoved: listener(),
    onChanged: listener(),
    onMoved: listener()
  },
  history: {
    search: jest.fn(() => Promise.resolve([])),
    getVisits: jest.fn(() => Promise.resolve([])),
    addUrl: jest.fn(() => Promise.resolve()),
    deleteUrl: jest.fn(() => Promise.resolve()),
    onVisited: listener()
  },
  alarms: {
    create: jest.fn(),
    get: jest.fn(() => Promise.resolve(undefined)),
    getAll: jest.fn(() => Promise.resolve([])),
    clear: jest.fn(() => Promise.resolve(true)),
    clearAll: jest.fn(() => Promise.resolve(true)),
    onAlarm: listener()
  },
  permissions: {
    request: jest.fn(() => Promise.resolve(true)),
    contains: jest.fn(() => Promise.resolve(false)),
    remove: jest.fn(() => Promise.resolve(true)),
    onAdded: listener(),
    onRemoved: listener()
  },
  offscreen: {
    hasDocument: jest.fn(() => Promise.resolve(false)),
    createDocument: jest.fn(() => Promise.resolve()),
    closeDocument: jest.fn(() => Promise.resolve())
  }
};

global.chrome = global.browser;

/**
 * Reset the in-memory storage and restore the real mock implementations
 * (a test may have overridden them with mockImplementation). Call in
 * beforeEach so tests never leak state into each other.
 */
global.resetMockExtension = function resetMockExtension() {
  storageData = {};
  const local = global.browser.storage.local;
  local.get.mockReset().mockImplementation(storageGet);
  local.set.mockReset().mockImplementation(storageSet);
  local.remove.mockReset().mockImplementation(storageRemove);
  local.clear.mockReset().mockImplementation(storageClear);
};

// Real load order in every extension context: policy first, then logger,
// then the modules that capture them at load time.
require('../shared/policy.js');
require('../shared/logger.js');
