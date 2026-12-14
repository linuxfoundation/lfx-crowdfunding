// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

import { vi, describe, it, expect, beforeEach } from 'vitest';

vi.mock('h3', async (importOriginal) => ({
  ...(await importOriginal<typeof import('h3')>()),
  defineEventHandler: (fn: unknown) => fn,
  parseCookies: vi.fn(),
  setCookie: vi.fn(),
}));

import * as h3 from 'h3';
import type { H3Event } from 'h3';
import { AUTH_COOKIE_NAMES, GITHUB_COOKIE_NAMES } from '../utils/auth-cookies';
import clearLegacyAuthCookies from './clear-legacy-auth-cookies';

const handler = clearLegacyAuthCookies as unknown as (event: H3Event) => void;
const mockParseCookies = vi.mocked(h3.parseCookies);
const mockSetCookie = vi.mocked(h3.setCookie);
const event = {} as H3Event;
const ALL = [...AUTH_COOKIE_NAMES, ...GITHUB_COOKIE_NAMES];

// Simulates the browser sending the given cookie names.
const sendCookies = (...names: string[]) =>
  mockParseCookies.mockReturnValue(Object.fromEntries(names.map((n) => [n, 'x'])));

beforeEach(() => {
  vi.clearAllMocks();
  vi.unstubAllEnvs();
  vi.stubEnv('NUXT_PUBLIC_APP_ENV', 'production');
});

describe('clear-legacy-auth-cookies middleware', () => {
  it('expires every bare-named auth and GitHub cookie the browser sent', () => {
    sendCookies(...ALL);
    handler(event);
    expect(mockSetCookie.mock.calls.map((c) => c[1])).toEqual(ALL);
    for (const call of mockSetCookie.mock.calls) {
      expect(call[2]).toBe('');
      expect(call[3]).toMatchObject({ maxAge: 0, path: '/' });
      expect(call[3]).not.toHaveProperty('domain');
    }
  });

  it('leaves the __Host- cookies and unrelated cookies alone', () => {
    sendCookies('__Host-auth_oidc_token', '__Host-github_oauth_token', 'other');
    handler(event);
    expect(mockSetCookie).not.toHaveBeenCalled();
  });

  it('is a no-op locally, where the bare names are the live cookies', () => {
    vi.unstubAllEnvs();
    sendCookies(...ALL);
    handler(event);
    expect(mockSetCookie).not.toHaveBeenCalled();
  });
});
