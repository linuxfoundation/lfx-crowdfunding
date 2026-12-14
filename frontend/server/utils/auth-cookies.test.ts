// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

import { describe, it, expect, vi, beforeEach } from 'vitest';

vi.mock('h3', async (importOriginal) => ({
  ...(await importOriginal<typeof import('h3')>()),
  getCookie: vi.fn(),
  setCookie: vi.fn(),
}));

const runtimeConfig: { auth0ClientSecret: string } = {
  auth0ClientSecret: 'test-secret',
};
vi.stubGlobal('useRuntimeConfig', () => runtimeConfig);

import * as h3 from 'h3';
import type { H3Event } from 'h3';
import {
  AUTH_COOKIE_NAMES,
  authCookieOptions,
  clearAuthCookie,
  clearAuthCookies,
  cookieName,
  decryptValue,
  encryptValue,
  getAuthCookie,
  setAuthCookie,
} from './auth-cookies';

const mockSetCookie = vi.mocked(h3.setCookie);
const mockGetCookie = vi.mocked(h3.getCookie);
const event = {} as H3Event;

beforeEach(() => {
  vi.clearAllMocks();
  vi.unstubAllEnvs();
});

describe('auth cookies', () => {
  it('round-trips and does not expose the plaintext', () => {
    const enc = encryptValue('raw-access-token', 'auth_oidc_token');
    expect(enc).not.toContain('raw-access-token');
    expect(decryptValue(enc, 'auth_oidc_token')).toBe('raw-access-token');
  });

  it('rejects tampered, legacy plaintext and missing values', () => {
    const enc = encryptValue('t', 'auth_oidc_token');
    const tampered = enc.slice(0, -2) + (enc.endsWith('AA') ? 'BB' : 'AA');
    expect(decryptValue(tampered, 'auth_oidc_token')).toBeUndefined();
    expect(decryptValue('eyJhbGciOi.legacy.jwt', 'auth_oidc_token')).toBeUndefined();
    expect(decryptValue(undefined, 'auth_oidc_token')).toBeUndefined();
  });

  it('rejects a value issued for a different cookie', () => {
    const enc = encryptValue('t', 'auth_oidc_token');
    expect(decryptValue(enc, 'auth_pkce')).toBeUndefined();
  });

  it('uses bare names locally and __Host- names in deployed envs', () => {
    expect(cookieName('auth_pkce')).toBe('auth_pkce');
    vi.stubEnv('NUXT_PUBLIC_APP_ENV', 'production');
    expect(cookieName('auth_pkce')).toBe('__Host-auth_pkce');
  });

  it('sets, reads and clears the __Host- cookie in deployed envs', () => {
    vi.stubEnv('NUXT_PUBLIC_APP_ENV', 'production');
    setAuthCookie(event, 'auth_pkce', 'state', 60);
    const [, name, stored, opts] = mockSetCookie.mock.calls[0]!;
    expect(name).toBe('__Host-auth_pkce');
    // What browsers require before they accept a __Host- cookie.
    expect(opts).toMatchObject({ secure: true, path: '/' });
    expect(opts).not.toHaveProperty('domain');

    // A same-named cookie planted without the prefix is never read.
    mockGetCookie.mockImplementation((_e, n) => (n === 'auth_pkce' ? stored : undefined));
    expect(getAuthCookie({} as H3Event, 'auth_pkce')).toBeUndefined();
    mockGetCookie.mockImplementation((_e, n) => (n === '__Host-auth_pkce' ? stored : undefined));
    expect(getAuthCookie({} as H3Event, 'auth_pkce')).toBe('state');

    clearAuthCookie(event, 'auth_pkce');
    expect(mockSetCookie).toHaveBeenLastCalledWith(
      event,
      '__Host-auth_pkce',
      '',
      expect.objectContaining({ maxAge: 0, secure: true, path: '/' }),
    );
  });

  it('is host-only', () => {
    expect(authCookieOptions(60)).not.toHaveProperty('domain');
  });

  it('setAuthCookie stores an encrypted value that getAuthCookie reads back', () => {
    setAuthCookie(event, 'auth_oidc_token', 'secret-token', 60);
    const [, name, stored, opts] = mockSetCookie.mock.calls[0]!;
    expect(name).toBe('auth_oidc_token');
    expect(stored).not.toContain('secret-token');
    expect(opts).toMatchObject({ httpOnly: true, maxAge: 60 });
    expect(opts).not.toHaveProperty('domain');

    mockGetCookie.mockReturnValue(stored);
    // A fresh event so the read goes through the request cookie, not this request's overlay.
    expect(getAuthCookie({} as H3Event, 'auth_oidc_token')).toBe('secret-token');
  });

  it('getAuthCookie sees values set or cleared earlier in the same request', () => {
    const req = {} as H3Event;
    mockGetCookie.mockReturnValue(encryptValue('stale', 'auth_oidc_token'));
    setAuthCookie(req, 'auth_oidc_token', 'fresh', 60);
    expect(getAuthCookie(req, 'auth_oidc_token')).toBe('fresh');
    clearAuthCookies(req);
    expect(getAuthCookie(req, 'auth_oidc_token')).toBeUndefined();
  });

  it('clearAuthCookies expires host-only cookies only when no legacy domain is set', () => {
    clearAuthCookies(event);
    expect(mockSetCookie).toHaveBeenCalledTimes(AUTH_COOKIE_NAMES.length);
    for (const call of mockSetCookie.mock.calls) {
      expect(call[3]).toMatchObject({ maxAge: 0 });
      expect(call[3]).not.toHaveProperty('domain');
    }
  });
});
