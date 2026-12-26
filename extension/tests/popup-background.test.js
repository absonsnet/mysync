/**
 * @jest-environment jsdom
 */

// Popup vs suspended background (Firefox Android event page): a
// "Receiving end does not exist" sendMessage failure is a local
// wake-up race, never proof the server is unreachable. The popup
// retries, then falls back to a direct server check, and only a real
// direct failure may label the server unreachable.

require('../shared/policy.js');
require('../shared/api-client.js');
require('../shared/storage.js');
require('../src/popup/popup.js');

const { PopupController, sendMessageToBackground, isBackgroundUnavailableError } =
  global.MySyncPopup;

const unavailable = () =>
  new Error('Could not establish connection. Receiving end does not exist.');

async function pairedPopup(apiClient) {
  const storage = new global.StorageManager();
  await storage.setConfig({
    serverUrl: 'https://sync.example.com',
    deviceToken: 'device-token',
    deviceId: 'device-1',
    email: 'user@example.com'
  });
  // Stale verdict from before the background went to sleep.
  await storage.setSyncState({
    serverReachable: false,
    lastServerError: 'stale unreachable',
    authState: null
  });
  const popup = Object.create(PopupController.prototype);
  popup.storage = storage;
  popup.apiClient = apiClient;
  popup._backgroundRetryDelays = [0, 0];
  popup.shouldPingHeartbeat = false;
  popup.errors = [];
  popup.toasts = [];
  popup.statuses = [];
  popup.showLoading = jest.fn();
  popup.hideLoading = jest.fn();
  popup.showError = jest.fn((m) => popup.errors.push(m));
  popup.showSuccessToast = jest.fn((m) => popup.toasts.push(m));
  popup.updateStatusIndicator = jest.fn((s) => popup.statuses.push(s));
  popup.updateAuthBanner = jest.fn();
  return popup;
}

function fakeApi({ healthError = null } = {}) {
  return {
    configure: jest.fn(),
    healthCheck: jest.fn(async () => {
      if (healthError) throw healthError;
      return { status: 'ok' };
    }),
    getDevices: jest.fn(async () => ({ devices: [] })),
    rateLimitRemainingMs: jest.fn(() => 0)
  };
}

beforeEach(() => {
  global.resetMockExtension();
  global.browser.runtime.sendMessage.mockReset();
});

describe('sendMessageToBackground', () => {
  test('retries background-unavailable failures, then succeeds', async () => {
    const send = jest
      .fn()
      .mockRejectedValueOnce(unavailable())
      .mockRejectedValueOnce(unavailable())
      .mockResolvedValue({ success: true });
    const sleep = jest.fn(async () => {});
    const result = await sendMessageToBackground(
      { type: 'PING_HEARTBEAT' },
      { send, delays: [150, 400], sleep }
    );
    expect(result).toEqual({ success: true });
    expect(send).toHaveBeenCalledTimes(3);
    expect(sleep.mock.calls.map((c) => c[0])).toEqual([150, 400]);
  });

  test('does not retry other errors', async () => {
    const send = jest.fn().mockRejectedValue(new Error('boom'));
    await expect(
      sendMessageToBackground({ type: 'X' }, { send, delays: [0, 0], sleep: async () => {} })
    ).rejects.toThrow('boom');
    expect(send).toHaveBeenCalledTimes(1);
  });

  test('recognises the Firefox Android message', () => {
    expect(isBackgroundUnavailableError(unavailable())).toBe(true);
    expect(isBackgroundUnavailableError(new Error('Server unreachable'))).toBe(false);
  });
});

describe('testServerHealth with a suspended background', () => {
  test('wake-up retry success shows reachable, no error', async () => {
    const popup = await pairedPopup(fakeApi());
    global.browser.runtime.sendMessage
      .mockRejectedValueOnce(unavailable())
      .mockResolvedValue({
        success: true,
        status: { configured: true, serverReachable: true, authState: null }
      });
    await popup.testServerHealth();
    expect(global.browser.runtime.sendMessage).toHaveBeenCalledTimes(2);
    expect(popup.errors).toEqual([]);
    expect(popup.toasts).toEqual(['Server is reachable and this device is paired']);
  });

  test('background never wakes: direct check succeeds and clears stale unreachable', async () => {
    const api = fakeApi();
    const popup = await pairedPopup(api);
    global.browser.runtime.sendMessage.mockRejectedValue(unavailable());
    await popup.testServerHealth();
    expect(api.healthCheck).toHaveBeenCalled();
    expect(api.getDevices).toHaveBeenCalled(); // authed proof, not healthz alone
    expect(popup.errors).toEqual([]);
    expect(popup.toasts).toEqual(['Server is reachable and this device is paired']);
    const state = await popup.storage.getSyncState();
    expect(state.serverReachable).toBe(true);
    expect(state.lastServerError).toBeNull();
    expect(popup.statuses.at(-1).serverReachable).toBe(true);
  });

  test('background never wakes and direct check fails: real server error shown', async () => {
    const api = fakeApi({ healthError: new Error('Network request failed') });
    const popup = await pairedPopup(api);
    global.browser.runtime.sendMessage.mockRejectedValue(unavailable());
    await popup.testServerHealth();
    expect(popup.toasts).toEqual([]);
    expect(popup.errors).toEqual(['Network request failed']);
    expect(popup.errors[0]).not.toMatch(/Receiving end/);
    const state = await popup.storage.getSyncState();
    expect(state.serverReachable).toBe(false);
    expect(state.lastServerError).toBe('Network request failed');
  });

  test('direct check impossible: honest background message, state untouched', async () => {
    const popup = await pairedPopup(fakeApi());
    global.browser.runtime.sendMessage.mockRejectedValue(unavailable());
    popup.runLocalServerProbe = jest.fn(async () => {
      throw new Error('storage gone');
    });
    await popup.testServerHealth();
    expect(popup.errors).toEqual([
      'Extension background is restarting — try again in a moment.'
    ]);
    const state = await popup.storage.getSyncState();
    expect(state.lastServerError).toBe('stale unreachable');
  });
});

describe('refreshRemoteTabs with a suspended background', () => {
  test('falls back to direct sync instead of blaming the server', async () => {
    const popup = await pairedPopup(fakeApi());
    popup.elements = { refreshBtn: { style: {} } };
    popup.performDirectSync = jest.fn(async () => {
      await popup.storage.setSyncState({ serverReachable: true, lastServerError: null });
      return { snapshotCount: 3 };
    });
    popup.updateRemoteDevices = jest.fn(async () => {});
    global.browser.runtime.sendMessage.mockRejectedValue(unavailable());
    await popup.refreshRemoteTabs();
    expect(popup.performDirectSync).toHaveBeenCalled();
    expect(popup.errors).toEqual([]);
    expect(popup.toasts).toEqual(['List updated from server']);
    expect(popup.statuses.at(-1).serverReachable).toBe(true);
  });
});

describe('received-links inbox in the popup', () => {
  async function inboxPopup() {
    const popup = await pairedPopup(fakeApi());
    popup.elements = {
      receivedLinksSection: document.createElement('div'),
      receivedLinksList: document.createElement('div')
    };
    await popup.storage.set('receivedSharedLinks', [{
      id: 'link-1',
      url: 'https://example.com/article',
      title: 'An article',
      senderDeviceName: 'Desktop Firefox',
      receivedAt: Date.now()
    }]);
    return popup;
  }

  test('opening the popup fetches queued links and renders the inbox', async () => {
    const popup = await inboxPopup();
    global.browser.runtime.sendMessage.mockResolvedValue({ success: true });
    await popup.refreshReceivedLinks();
    expect(global.browser.runtime.sendMessage).toHaveBeenCalledWith(
      { type: 'FETCH_SHARED_LINKS' });
    expect(popup.elements.receivedLinksSection.style.display).toBe('block');
    expect(popup.elements.receivedLinksList.textContent)
      .toContain('An article');
    expect(popup.elements.receivedLinksList.textContent)
      .toContain('Desktop Firefox');
  });

  test('open creates the tab and clears the inbox entry', async () => {
    const popup = await inboxPopup();
    global.browser.tabs.create.mockClear();
    await popup.openReceivedLink({
      id: 'link-1', url: 'https://example.com/article'
    });
    expect(global.browser.tabs.create).toHaveBeenCalledWith(
      { url: 'https://example.com/article' });
    expect(await popup.storage.get('receivedSharedLinks', [])).toEqual([]);
    expect(popup.elements.receivedLinksSection.style.display).toBe('none');
  });

  test('dismiss clears without opening', async () => {
    const popup = await inboxPopup();
    global.browser.tabs.create.mockClear();
    await popup.dismissReceivedLink({ id: 'link-1' });
    expect(global.browser.tabs.create).not.toHaveBeenCalled();
    expect(await popup.storage.get('receivedSharedLinks', [])).toEqual([]);
  });
});

describe('popup cache-first render under a stale error state', () => {
  test('cached devices paint before the probe resolves, then status recovers', async () => {
    const popup = await pairedPopup(fakeApi());
    await popup.storage.setRemoteTabs([{
      device_id: 'device-2',
      device_name: 'Desktop Firefox',
      browser: 'firefox',
      tabs: [{ url: 'https://example.com/', title: 'Example' }]
    }]);
    const order = [];
    popup.hideSetupSection = jest.fn();
    popup.showSetupSection = jest.fn();
    popup.renderReceivedLinks = jest.fn(async () => {});
    popup.updateSyncInfo = jest.fn(async () => {});
    popup.updateQuotaInfo = jest.fn(async () => {});
    popup.updateRemoteDevices = jest.fn(async (status) => {
      order.push(status && status.serverReachable);
    });
    let releaseProbe;
    popup.fetchSyncStatus = jest.fn(() => new Promise((resolve) => {
      releaseProbe = () => resolve({
        configured: true, serverReachable: true, authState: null
      });
    }));
    const done = popup.updateUI();
    // Let the cache-first paint run while the probe is still pending.
    await new Promise((r) => setTimeout(r, 10));
    expect(order).toEqual([false]);
    releaseProbe();
    await done;
    expect(order).toEqual([false, true]);
    expect(popup.statuses[popup.statuses.length - 1].serverReachable).toBe(true);
  });
});
