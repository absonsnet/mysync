/**
 * @jest-environment jsdom
 */

// Token longevity client handling: distinct auth codes, expired-token
// heal, honest persisted authState, and performSync failure persistence.

require('../shared/policy.js');
require('../shared/api-client.js');
require('../shared/storage.js');
require('../src/background/sync-manager.js');

const policy = global.MySyncPolicy;

function authError(code, message) {
  const err = new Error(message || code);
  err.name = 'APIError';
  err.statusCode = 401;
  err.code = code;
  err.body = { code, error: err.message };
  return err;
}

async function pairedStorage({ expired = false } = {}) {
  const storage = new global.StorageManager();
  await storage.setConfig({
    serverUrl: 'https://sync.example.com',
    deviceToken: 'old-token',
    deviceId: 'device-1',
    email: 'user@example.com',
    tokenExpiresAt: new Date(
      Date.now() + (expired ? -10 * 24 * 3600 * 1000 : 10 * 365 * 24 * 3600 * 1000)
    ).toISOString(),
    lastTokenRefreshAttemptAt: 0,
    historySyncEnabled: false
  });
  return storage;
}

beforeEach(() => {
  global.resetMockExtension();
  jest.clearAllMocks();
  global.resetMockExtension();
  delete global.mySyncNotifyAuthFailure;
  delete global.mySyncNotifyDeviceRevoked;
});

describe('classifyAuthError', () => {
  test.each([
    ['device_token_expired', 'expired'],
    ['device_revoked', 'revoked'],
    ['device_token_invalid', 'invalid']
  ])('code %s -> %s', (code, state) => {
    expect(policy.classifyAuthError(authError(code))).toBe(state);
  });

  test('codeless 401 falls back to locally known expiry (legacy server)', () => {
    const err = new Error('Invalid or expired token');
    err.statusCode = 401;
    expect(policy.classifyAuthError(err, {
      deviceToken: 'x',
      tokenExpiresAt: new Date(Date.now() - 1000).toISOString()
    })).toBe('expired');
    expect(policy.classifyAuthError(err, {
      deviceToken: 'x',
      tokenExpiresAt: new Date(Date.now() + 100000).toISOString()
    })).toBe('invalid');
  });

  test('non-401 and missing errors are not auth states', () => {
    const err = new Error('boom');
    err.statusCode = 500;
    expect(policy.classifyAuthError(err)).toBeNull();
    expect(policy.classifyAuthError(new Error('Network error: down'))).toBeNull();
    expect(policy.classifyAuthError(null)).toBeNull();
  });

  test('authStateMessage tells the user to re-pair', () => {
    for (const state of ['expired', 'revoked', 'invalid']) {
      expect(policy.authStateMessage(state)).toMatch(/pair/i);
    }
    expect(policy.authStateMessage(null)).toBe('');
  });
});

describe('refreshTokenIfNeeded heal', () => {
  test('expired token heals: new token stored, authState cleared', async () => {
    const storage = await pairedStorage({ expired: true });
    await storage.setSyncState({
      authState: 'expired',
      lastServerError: 'stale',
      serverReachable: true
    });
    const apiClient = {
      configure: jest.fn(),
      refreshDeviceToken: jest.fn(async () => ({
        device_token: 'new-token',
        device_id: 'device-1',
        expires_at: new Date(Date.now() + 10 * 365 * 24 * 3600 * 1000).toISOString()
      }))
    };
    const next = await policy.refreshTokenIfNeeded(storage, apiClient);
    expect(apiClient.refreshDeviceToken).toHaveBeenCalledTimes(1);
    expect(next.deviceToken).toBe('new-token');
    expect((await storage.getConfig()).deviceToken).toBe('new-token');
    const state = await storage.getSyncState();
    expect(state.authState).toBeNull();
    expect(state.lastServerError).toBeNull();
    expect(state.serverReachable).toBe(true);
  });

  test('automatic heal attempts are spaced; forceHeal bypasses the gap', async () => {
    const storage = await pairedStorage({ expired: true });
    await storage.setConfig({ lastTokenRefreshAttemptAt: Date.now() });
    const apiClient = {
      configure: jest.fn(),
      refreshDeviceToken: jest.fn(async () => ({
        device_token: 'new-token',
        device_id: 'device-1',
        expires_at: new Date(Date.now() + 100000).toISOString()
      }))
    };
    expect(await policy.refreshTokenIfNeeded(storage, apiClient)).toBeNull();
    expect(apiClient.refreshDeviceToken).not.toHaveBeenCalled();
    const next = await policy.healExpiredToken(storage, apiClient);
    expect(next.deviceToken).toBe('new-token');
    expect(apiClient.refreshDeviceToken).toHaveBeenCalledTimes(1);
  });

  test('revoked heal failure persists honest authState', async () => {
    const storage = await pairedStorage({ expired: true });
    const apiClient = {
      configure: jest.fn(),
      refreshDeviceToken: jest.fn(async () => {
        throw authError('device_revoked', 'This device was unpaired');
      })
    };
    await expect(policy.healExpiredToken(storage, apiClient)).rejects.toThrow(/unpaired/);
    const state = await storage.getSyncState();
    expect(state.authState).toBe('revoked');
    expect(state.serverReachable).toBe(true);
    expect(state.lastServerError).toMatch(/pair/i);
    expect(state.lastAuthFailureAt).toBeTruthy();
    // Token untouched: banner/re-pair flow still has the pairing context.
    expect((await storage.getConfig()).deviceToken).toBe('old-token');
  });

  test('losing a cross-context rotation race adopts the stored token', async () => {
    const storage = await pairedStorage({ expired: true });
    await storage.setSyncState({ authState: 'expired', lastServerError: 'stale' });
    const apiClient = {
      configure: jest.fn(),
      refreshDeviceToken: jest.fn(async () => {
        // Another context healed first and stored its replacement.
        await storage.setConfig({
          deviceToken: 'winner-token',
          tokenExpiresAt: new Date(Date.now() + 100000).toISOString()
        });
        throw authError('device_revoked', 'token has been revoked');
      })
    };
    const next = await policy.healExpiredToken(storage, apiClient);
    expect(next.deviceToken).toBe('winner-token');
    expect((await storage.getSyncState()).authState).toBeNull();
  });

  test('manual-sync forceHeal does not rotate a fresh token', async () => {
    // Regression: forceHeal used to rotate on every manual sync,
    // revoking the old token under popup/options/realtime; their
    // in-flight calls then failed device_revoked and looped a
    // re-pair error over a healthy (re-paired) pairing.
    const storage = await pairedStorage();
    const apiClient = { configure: jest.fn(), refreshDeviceToken: jest.fn() };
    expect(await policy.refreshTokenIfNeeded(storage, apiClient, {
      forceHeal: true
    })).toBeNull();
    expect(apiClient.refreshDeviceToken).not.toHaveBeenCalled();
    expect((await storage.getConfig()).deviceToken).toBe('old-token');
  });

  test('server expired verdict heals even if local expiry looks fresh', async () => {
    const storage = await pairedStorage();
    const apiClient = {
      configure: jest.fn(),
      refreshDeviceToken: jest.fn(async () => ({
        device_token: 'new-token',
        device_id: 'device-1',
        expires_at: new Date(Date.now() + 100000).toISOString()
      }))
    };
    const next = await policy.healExpiredToken(storage, apiClient);
    expect(next.deviceToken).toBe('new-token');
  });

  test('persistAuthFailure ignores a superseded-token failure', async () => {
    const storage = await pairedStorage();
    await storage.setConfig({ deviceToken: 'new-token' });
    const err = authError('device_revoked', 'revoked');
    err.attemptedToken = 'old-token';
    expect(await policy.persistAuthFailure(storage, 'revoked', {
      error: err
    })).toBeNull();
    expect((await storage.getSyncState()).authState).toBeFalsy();
  });

  test('fresh token is a no-op', async () => {
    const storage = await pairedStorage();
    const apiClient = { configure: jest.fn(), refreshDeviceToken: jest.fn() };
    expect(await policy.refreshTokenIfNeeded(storage, apiClient)).toBeNull();
    expect(apiClient.refreshDeviceToken).not.toHaveBeenCalled();
  });
});

describe('verifyServerAndAuth', () => {
  test('healthz ok + expired authed call heals and retries once', async () => {
    const storage = await pairedStorage({ expired: true });
    let deviceCalls = 0;
    const apiClient = {
      configure: jest.fn(),
      healthCheck: jest.fn(async () => ({ status: 'ok', server_epoch: 'e1' })),
      getDevices: jest.fn(async () => {
        deviceCalls++;
        if (deviceCalls === 1) {
          throw authError('device_token_expired', 'expired');
        }
        return { devices: [] };
      }),
      refreshDeviceToken: jest.fn(async () => ({
        device_token: 'new-token',
        device_id: 'device-1',
        expires_at: new Date(Date.now() + 100000).toISOString()
      }))
    };
    const result = await policy.verifyServerAndAuth(storage, apiClient);
    expect(result).toMatchObject({ ok: true, reachable: true, authenticated: true, healed: true });
    expect(apiClient.refreshDeviceToken).toHaveBeenCalledTimes(1);
    expect(deviceCalls).toBe(2);
    expect((await storage.getSyncState()).authState).toBeNull();
  });

  test('healthz ok + revoked token is NOT ok and persists authState', async () => {
    const storage = await pairedStorage();
    const apiClient = {
      configure: jest.fn(),
      healthCheck: jest.fn(async () => ({ status: 'ok' })),
      getDevices: jest.fn(async () => {
        throw authError('device_revoked', 'revoked');
      }),
      refreshDeviceToken: jest.fn()
    };
    const result = await policy.verifyServerAndAuth(storage, apiClient);
    expect(result).toMatchObject({ ok: false, reachable: true, authenticated: false, authState: 'revoked' });
    expect(apiClient.refreshDeviceToken).not.toHaveBeenCalled();
    const state = await storage.getSyncState();
    expect(state.authState).toBe('revoked');
    expect(state.serverReachable).toBe(true);
    expect(state.lastServerError).toMatch(/pair/i);
  });

  test('healthz failure preserves an existing authState', async () => {
    const storage = await pairedStorage();
    await storage.setSyncState({
      authState: 'invalid',
      lastServerError: policy.authStateMessage('invalid'),
      serverReachable: true
    });
    const apiClient = {
      configure: jest.fn(),
      healthCheck: jest.fn(async () => {
        throw new Error('Network error: down');
      }),
      getDevices: jest.fn()
    };
    const result = await policy.verifyServerAndAuth(storage, apiClient);
    expect(result).toMatchObject({ ok: false, reachable: false });
    const state = await storage.getSyncState();
    expect(state.authState).toBe('invalid');
    // One transient healthz blip is damped: the persisted reachable
    // flag (and red badge) must not flip on a single failure.
    expect(state.serverReachable).toBe(true);
    expect(state.consecutiveServerFailures).toBe(1);
  });

  test('expired heal failure reports expired, one refresh attempt only', async () => {
    const storage = await pairedStorage({ expired: true });
    const apiClient = {
      configure: jest.fn(),
      healthCheck: jest.fn(async () => ({ status: 'ok' })),
      getDevices: jest.fn(async () => {
        throw authError('device_token_expired', 'expired');
      }),
      refreshDeviceToken: jest.fn(async () => {
        throw authError('device_token_expired', 'expired');
      })
    };
    const result = await policy.verifyServerAndAuth(storage, apiClient);
    expect(result).toMatchObject({ ok: false, authState: 'expired' });
    expect(apiClient.refreshDeviceToken).toHaveBeenCalledTimes(1);
    expect((await storage.getSyncState()).authState).toBe('expired');
  });
});

describe('api-client coded 401 handling', () => {
  function mockFetch401(code) {
    global.fetch = jest.fn(async () => ({
      ok: false,
      status: 401,
      statusText: 'Unauthorized',
      headers: {
        get: (name) => (name.toLowerCase() === 'content-type' ? 'application/json' : null)
      },
      json: async () => ({ error: `server says ${code}`, code })
    }));
  }

  test('expired 401 flags the error and notifies background with fingerprint', async () => {
    mockFetch401('device_token_expired');
    const client = new global.APIClient();
    client.configure('https://sync.example.com', 'secret-token-value');
    await expect(client.getDevices()).rejects.toMatchObject({
      statusCode: 401,
      code: 'device_token_expired',
      authState: 'expired',
      tokenExpired: true,
      deviceRevoked: false
    });
    expect(global.browser.runtime.sendMessage).toHaveBeenCalledWith(
      expect.objectContaining({
        type: 'LOCAL_AUTH_FAILED',
        code: 'device_token_expired',
        tokenFingerprint: policy.tokenFingerprint('secret-token-value')
      })
    );
    // The token itself never rides in the notice.
    const sent = global.browser.runtime.sendMessage.mock.calls[0][0];
    expect(JSON.stringify(sent)).not.toContain('secret-token-value');
  });

  test('revoked 401 notifies LOCAL_DEVICE_REVOKED', async () => {
    mockFetch401('device_revoked');
    const client = new global.APIClient();
    client.configure('https://sync.example.com', 'tok');
    await expect(client.getDevices()).rejects.toMatchObject({
      authState: 'revoked',
      deviceRevoked: true
    });
    expect(global.browser.runtime.sendMessage).toHaveBeenCalledWith(
      expect.objectContaining({ type: 'LOCAL_DEVICE_REVOKED', code: 'device_revoked' })
    );
  });

  test('refresh endpoint 401 does not notify (caller owns heal outcome)', async () => {
    mockFetch401('device_revoked');
    const client = new global.APIClient();
    client.configure('https://sync.example.com', 'tok');
    await expect(client.refreshDeviceToken()).rejects.toMatchObject({ authState: 'revoked' });
    expect(global.browser.runtime.sendMessage).not.toHaveBeenCalled();
  });
});

describe('performSync honest persistence', () => {
  function makeSyncManager(storage, apiClient) {
    const tabManager = {
      getQueuedEvents: jest.fn(async () => []),
      captureCurrentSnapshot: jest.fn(async () => [
        { tabId: 1, url: 'https://example.com/', title: 'x', windowId: 1 }
      ]),
      removeUploadedEvents: jest.fn(async () => 0)
    };
    const backgroundService = {
      storage,
      apiClient,
      tabManager,
      updateIconBadge: jest.fn(async () => {}),
      onTokenRefreshed: jest.fn()
    };
    return new global.SyncManager(backgroundService);
  }

  test('auth failure persists authState + lastServerError, returns both', async () => {
    const storage = await pairedStorage();
    await storage.setSyncState({ serverReachable: true, lastServerError: null, authState: null });
    const apiClient = {
      configure: jest.fn(),
      rateLimitRemainingMs: () => 0,
      observedServerEpoch: 'epoch-1',
      uploadSnapshot: jest.fn(async () => {
        throw authError('device_revoked', 'revoked');
      })
    };
    const manager = makeSyncManager(storage, apiClient);
    const result = await manager.performSync();
    expect(result.authState).toBe('revoked');
    expect(result.code).toBe('device_revoked');
    const state = await storage.getSyncState();
    expect(state.authState).toBe('revoked');
    expect(state.serverReachable).toBe(true);
    expect(state.lastServerError).toMatch(/pair/i);
    expect(state.lastAuthFailureAt).toBeTruthy();
  });

  test('single network failure is damped, not persisted unreachable', async () => {
    const storage = await pairedStorage();
    await storage.setSyncState({ serverReachable: true, lastServerError: null });
    const apiClient = {
      configure: jest.fn(),
      rateLimitRemainingMs: () => 0,
      observedServerEpoch: 'epoch-1',
      uploadSnapshot: jest.fn(async () => {
        throw new Error('Network error: down');
      })
    };
    const manager = makeSyncManager(storage, apiClient);
    const result = await manager.performSync();
    expect(result.error).toMatch(/Network error/);
    const state = await storage.getSyncState();
    expect(state.serverReachable).toBe(true);
    expect(state.consecutiveServerFailures).toBe(1);
    expect(state.lastServerError).toMatch(/Network error/);
    expect(state.authState).toBeNull();
  });

  test('revoke -> re-pair -> sync succeeds with no revoked loop', async () => {
    const storage = await pairedStorage();
    await storage.resetDerivedState({
      clearPairing: true,
      authState: 'revoked',
      lastServerError: 'unpaired'
    });
    // Magic-link re-pair saves a fresh token and clears the banner.
    await storage.setConfig({
      serverUrl: 'https://sync.example.com',
      deviceToken: 'repaired-token',
      deviceId: 'device-2',
      tokenExpiresAt: new Date(Date.now() + 10 * 365 * 24 * 3600 * 1000).toISOString()
    });
    await policy.clearAuthFailure(storage);
    const apiClient = {
      configure: jest.fn(),
      rateLimitRemainingMs: () => 0,
      observedServerEpoch: 'epoch-1',
      refreshDeviceToken: jest.fn(),
      uploadSnapshot: jest.fn(async () => ({ server_version: 7 })),
      getCurrentTabs: jest.fn(async () => ({ devices: [] }))
    };
    const manager = makeSyncManager(storage, apiClient);
    const result = await manager.performSync({ full: true, manual: true });
    expect(result.error).toBeUndefined();
    expect(result.authState).toBeUndefined();
    // Manual sync must not rotate the fresh re-paired token.
    expect(apiClient.refreshDeviceToken).not.toHaveBeenCalled();
    const state = await storage.getSyncState();
    expect(state.authState).toBeNull();
    expect(state.lastServerError).toBeNull();
  });

  test('stale-token sync failure does not persist revoked state', async () => {
    const storage = await pairedStorage();
    await storage.setConfig({ deviceToken: 'new-token' });
    await storage.setSyncState({ authState: 'revoked', lastServerError: 'stale' });
    const err = authError('device_revoked', 'revoked');
    err.attemptedToken = 'old-token';
    const apiClient = {
      configure: jest.fn(),
      rateLimitRemainingMs: () => 0,
      observedServerEpoch: 'epoch-1',
      uploadSnapshot: jest.fn(async () => { throw err; })
    };
    const manager = makeSyncManager(storage, apiClient);
    const result = await manager.performSync({ manual: true });
    expect(result.authState).toBeNull();
    expect((await storage.getSyncState()).authState).toBeNull();
  });

  test('successful sync clears a persisted auth failure', async () => {
    const storage = await pairedStorage();
    await storage.setSyncState({
      authState: 'expired',
      lastServerError: 'stale',
      serverReachable: true
    });
    const apiClient = {
      configure: jest.fn(),
      rateLimitRemainingMs: () => 0,
      observedServerEpoch: 'epoch-1',
      uploadSnapshot: jest.fn(async () => ({ server_version: 5 })),
      getCurrentTabs: jest.fn(async () => ({ devices: [] }))
    };
    const manager = makeSyncManager(storage, apiClient);
    const result = await manager.performSync();
    expect(result.error).toBeUndefined();
    const state = await storage.getSyncState();
    expect(state.authState).toBeNull();
    expect(state.lastServerError).toBeNull();
    expect(state.serverReachable).toBe(true);
  });
});

describe('storage reset authState', () => {
  test('revoke reset keeps revoked explanation; plain reset clears it', async () => {
    const storage = await pairedStorage();
    await storage.resetDerivedState({
      clearPairing: true,
      authState: 'revoked',
      lastServerError: 'unpaired'
    });
    let state = await storage.getSyncState();
    expect(state.authState).toBe('revoked');
    expect(state.lastServerError).toBe('unpaired');
    expect((await storage.getConfig()).deviceToken).toBe('');

    await storage.resetDerivedState({ clearPairing: true });
    state = await storage.getSyncState();
    expect(state.authState).toBeNull();
    expect(state.lastServerError).toBeNull();
  });

  test('persistAuthFailure skips a superseded token', async () => {
    const storage = await pairedStorage();
    const result = await policy.persistAuthFailure(storage, 'revoked', {
      attemptedToken: 'some-older-token'
    });
    expect(result).toBeNull();
    expect((await storage.getSyncState()).authState).toBeNull();
  });
});

describe('transient server-failure damping', () => {
  test('consecutive failures spanning the window confirm unreachable', async () => {
    const storage = await pairedStorage();
    await storage.setSyncState({ serverReachable: true, lastServerError: null });
    const t0 = Date.now();
    await policy.noteServerFailure(storage, 'blip', { nowMs: t0 });
    await policy.noteServerFailure(storage, 'blip', { nowMs: t0 + 30000 });
    let state = await storage.getSyncState();
    expect(state.serverReachable).toBe(true);
    await policy.noteServerFailure(storage, 'down', { nowMs: t0 + 61000 });
    state = await storage.getSyncState();
    expect(state.serverReachable).toBe(false);
    expect(state.consecutiveServerFailures).toBe(3);
  });

  test('rapid-fire failures inside the window stay damped', async () => {
    const storage = await pairedStorage();
    await storage.setSyncState({ serverReachable: true });
    const t0 = Date.now();
    for (let i = 0; i < 5; i++) {
      await policy.noteServerFailure(storage, 'blip', { nowMs: t0 + i * 1000 });
    }
    expect((await storage.getSyncState()).serverReachable).toBe(true);
  });

  test('manual immediate failure records unreachable at once', async () => {
    const storage = await pairedStorage();
    await storage.setSyncState({ serverReachable: true });
    await policy.noteServerFailure(storage, 'down', { immediate: true });
    expect((await storage.getSyncState()).serverReachable).toBe(false);
  });

  test('transient failure then success clears counter and error', async () => {
    const storage = await pairedStorage();
    await storage.setSyncState({ serverReachable: false, lastServerError: 'down' });
    const apiClient = {
      configure: jest.fn(),
      healthCheck: jest.fn(async () => ({ status: 'ok' })),
      getDevices: jest.fn(async () => ({ devices: [] })),
      refreshDeviceToken: jest.fn()
    };
    const result = await policy.verifyServerAndAuth(storage, apiClient);
    expect(result.ok).toBe(true);
    const state = await storage.getSyncState();
    expect(state.serverReachable).toBe(true);
    expect(state.consecutiveServerFailures).toBe(0);
    expect(state.firstServerFailureAt).toBeNull();
    expect(state.lastServerError).toBeNull();
  });

  test('health-only success keeps a real authState standing', async () => {
    const storage = await pairedStorage();
    await storage.setSyncState({
      serverReachable: false,
      authState: 'revoked',
      lastServerError: policy.authStateMessage('revoked')
    });
    await policy.noteServerSuccess(storage);
    const state = await storage.getSyncState();
    expect(state.serverReachable).toBe(true);
    expect(state.authState).toBe('revoked');
    expect(state.lastServerError).toMatch(/pair/i);
  });

  test('sync success clears stale unreachable and updates badge', async () => {
    const storage = await pairedStorage();
    await storage.setSyncState({
      serverReachable: false,
      consecutiveServerFailures: 4,
      lastServerError: 'Network error: down',
      authState: null
    });
    const tabManager = {
      getQueuedEvents: jest.fn(async () => []),
      captureCurrentSnapshot: jest.fn(async () => [
        { tabId: 1, url: 'https://example.com/', title: 'x', windowId: 1 }
      ]),
      removeUploadedEvents: jest.fn(async () => 0)
    };
    const backgroundService = {
      storage,
      tabManager,
      updateIconBadge: jest.fn(async () => {}),
      onTokenRefreshed: jest.fn()
    };
    const apiClient = {
      configure: jest.fn(),
      rateLimitRemainingMs: () => 0,
      observedServerEpoch: 'epoch-1',
      uploadSnapshot: jest.fn(async () => ({ server_version: 1 })),
      getCurrentTabs: jest.fn(async () => ({ devices: [] }))
    };
    backgroundService.apiClient = apiClient;
    const manager = new global.SyncManager(backgroundService);
    const result = await manager.performSync();
    expect(result.error).toBeUndefined();
    const state = await storage.getSyncState();
    expect(state.serverReachable).toBe(true);
    expect(state.consecutiveServerFailures).toBe(0);
    expect(state.lastServerError).toBeNull();
    expect(backgroundService.updateIconBadge).toHaveBeenCalled();
  });
});
