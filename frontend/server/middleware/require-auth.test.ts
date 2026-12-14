// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

import { vi, describe, it, expect, beforeEach } from 'vitest';

// h3 is mocked before the module under test is imported so that
// defineEventHandler becomes an identity function and the other helpers are
// controllable stubs.
vi.mock('h3', async (importOriginal) => {
  const actual = await importOriginal<typeof import('h3')>();
  return {
    ...actual,
    // Return the handler function directly so we can call it in tests.
    defineEventHandler: (fn: unknown) => fn,
    getCookie: vi.fn(),
    getRequestURL: vi.fn(),
    createError: vi.fn().mockImplementation((input: unknown) => {
      const opts = input as { statusCode: number; statusMessage?: string };
      return Object.assign(new Error(opts.statusMessage ?? 'error'), {
        statusCode: opts.statusCode,
      });
    }),
  };
});

// Decryption is covered in auth-cookies.test.ts; here the cookie value is already plaintext.
vi.mock('../utils/auth-cookies', () => ({ getAuthCookie: vi.fn() }));
vi.mock('../utils/auth-refresh', () => ({ refreshSession: vi.fn() }));

import * as h3 from 'h3';
import { getAuthCookie } from '../utils/auth-cookies';
import { refreshSession } from '../utils/auth-refresh';
import requireAuth from './require-auth';

const mockGetRequestURL = vi.mocked(h3.getRequestURL);
const mockGetCookie = vi.mocked(getAuthCookie);
const mockCreateError = vi.mocked(h3.createError);

// Helper: set up the URL + method for a mock event.
const makeEvent = (method: string, path: string, token?: string) => {
  mockGetRequestURL.mockReturnValue(new URL(`http://localhost${path}`));
  mockGetCookie.mockReturnValue(token);
  return { method } as unknown as h3.H3Event;
};

describe('require-auth middleware', () => {
  beforeEach(() => {
    vi.clearAllMocks();
    // vi.clearAllMocks() resets call history but not mock implementations.
    // Re-apply the createError implementation so each test gets the throwing stub.
    mockCreateError.mockImplementation((input: unknown) => {
      const opts = input as { statusCode: number; statusMessage?: string };
      return Object.assign(new Error(opts.statusMessage ?? 'error'), {
        statusCode: opts.statusCode,
      }) as never;
    });
  });

  describe('PATCH /api/me', () => {
    it('throws 401 when no auth token is present', () => {
      const event = makeEvent('PATCH', '/api/me');
      expect(() => (requireAuth as (e: unknown) => void)(event)).toThrow();
      expect(mockCreateError).toHaveBeenCalledWith({
        statusCode: 401,
        statusMessage: 'Authentication required',
      });
    });

    it('passes through when a valid auth token is present', () => {
      const event = makeEvent('PATCH', '/api/me', 'eyJtoken');
      expect(() => (requireAuth as (e: unknown) => void)(event)).not.toThrow();
      expect(mockCreateError).not.toHaveBeenCalled();
    });

    it('passes through for GET — wrong method is not protected', () => {
      const event = makeEvent('GET', '/api/me');
      expect(() => (requireAuth as (e: unknown) => void)(event)).not.toThrow();
      expect(mockCreateError).not.toHaveBeenCalled();
    });
  });

  describe('existing protected routes (regression)', () => {
    it('blocks /api/payment/* without token', () => {
      const event = makeEvent('GET', '/api/payment/account');
      expect(() => (requireAuth as (e: unknown) => void)(event)).toThrow();
      expect(mockCreateError).toHaveBeenCalledWith({
        statusCode: 401,
        statusMessage: 'Authentication required',
      });
    });

    it('passes /api/payment/* with token', () => {
      const event = makeEvent('GET', '/api/payment/account', 'bearer-token');
      expect(() => (requireAuth as (e: unknown) => void)(event)).not.toThrow();
    });

    it('passes public routes without token', () => {
      const event = makeEvent('GET', '/api/statistics/platform');
      expect(() => (requireAuth as (e: unknown) => void)(event)).not.toThrow();
      expect(mockCreateError).not.toHaveBeenCalled();
    });
  });

  describe('POST /api/presigned-url', () => {
    it('throws 401 when no token is present', () => {
      const event = makeEvent('POST', '/api/presigned-url');
      expect(() => (requireAuth as (e: unknown) => void)(event)).toThrow();
      expect(mockCreateError).toHaveBeenCalledWith({
        statusCode: 401,
        statusMessage: 'Authentication required',
      });
    });

    it('passes through when a valid token is present', () => {
      const event = makeEvent('POST', '/api/presigned-url', 'eyJtoken');
      expect(() => (requireAuth as (e: unknown) => void)(event)).not.toThrow();
    });

    it('passes through for GET — wrong method is not protected', () => {
      const event = makeEvent('GET', '/api/presigned-url');
      expect(() => (requireAuth as (e: unknown) => void)(event)).not.toThrow();
      expect(mockCreateError).not.toHaveBeenCalled();
    });
  });

  describe('POST /api/fundraise', () => {
    it('throws 401 when no token is present', () => {
      const event = makeEvent('POST', '/api/fundraise');
      expect(() => (requireAuth as (e: unknown) => void)(event)).toThrow();
      expect(mockCreateError).toHaveBeenCalledWith({
        statusCode: 401,
        statusMessage: 'Authentication required',
      });
    });

    it('passes through when a valid token is present', () => {
      const event = makeEvent('POST', '/api/fundraise', 'eyJtoken');
      expect(() => (requireAuth as (e: unknown) => void)(event)).not.toThrow();
    });

    it('passes through for GET — wrong method is not protected', () => {
      const event = makeEvent('GET', '/api/fundraise');
      expect(() => (requireAuth as (e: unknown) => void)(event)).not.toThrow();
      expect(mockCreateError).not.toHaveBeenCalled();
    });
  });

  describe('GET /api/orgs/suggest', () => {
    it('throws 401 when no token is present', () => {
      const event = makeEvent('GET', '/api/orgs/suggest');
      expect(() => (requireAuth as (e: unknown) => void)(event)).toThrow();
    });

    it('passes through when a valid token is present', () => {
      const event = makeEvent('GET', '/api/orgs/suggest', 'eyJtoken');
      expect(() => (requireAuth as (e: unknown) => void)(event)).not.toThrow();
    });
  });

  describe('POST /api/expense-email/:action/:reportId', () => {
    it('throws 401 when no token is present', () => {
      const event = makeEvent('POST', '/api/expense-email/approve/R-001');
      expect(() => (requireAuth as (e: unknown) => void)(event)).toThrow();
      expect(mockCreateError).toHaveBeenCalledWith({
        statusCode: 401,
        statusMessage: 'Authentication required',
      });
    });

    it('passes through when a valid token is present', () => {
      const event = makeEvent('POST', '/api/expense-email/approve/R-001', 'eyJtoken');
      expect(() => (requireAuth as (e: unknown) => void)(event)).not.toThrow();
    });

    it('passes through for reject action with token', () => {
      const event = makeEvent('POST', '/api/expense-email/reject/R-002', 'eyJtoken');
      expect(() => (requireAuth as (e: unknown) => void)(event)).not.toThrow();
    });

    it('passes through for GET — wrong method is not protected', () => {
      const event = makeEvent('GET', '/api/expense-email/approve/R-001');
      expect(() => (requireAuth as (e: unknown) => void)(event)).not.toThrow();
      expect(mockCreateError).not.toHaveBeenCalled();
    });
  });

  describe.each(['/api/initiatives/abc/donations', '/api/initiatives/abc/subscriptions'])(
    'POST %s',
    (path) => {
      it('throws 401 when no token is present', () => {
        expect(() => requireAuth(makeEvent('POST', path))).toThrow(
          expect.objectContaining({ statusCode: 401 }),
        );
      });

      it('passes through when a valid token is present', () => {
        expect(() => requireAuth(makeEvent('POST', path, 'valid.jwt.token'))).not.toThrow();
      });
    },
  );

  // The submits a long-open page makes: start a fundraiser, upload its logo, donate.
  describe.each([
    '/api/fundraise',
    '/api/presigned-url',
    '/api/initiatives/abc/donations',
    '/api/initiatives/abc/subscriptions',
  ])('POST %s with an expired access token and a live refresh token', (path) => {
    const run = requireAuth as (e: unknown) => Promise<void>;
    const makeStaleEvent = () => {
      mockGetRequestURL.mockReturnValue(new URL(`http://localhost${path}`));
      mockGetCookie.mockImplementation((_e, name) =>
        name === 'auth_refresh_token' ? 'rt' : undefined,
      );
      return { method: 'POST' } as unknown as h3.H3Event;
    };

    it('refreshes the session and lets the request through', async () => {
      vi.mocked(refreshSession).mockResolvedValue({ sub: 'auth0|1' });
      const event = makeStaleEvent();
      await expect(run(event)).resolves.toBeUndefined();
      expect(refreshSession).toHaveBeenCalledWith(event);
    });

    it('throws 401 when the refresh fails', async () => {
      vi.mocked(refreshSession).mockResolvedValue(null);
      await expect(run(makeStaleEvent())).rejects.toMatchObject({ statusCode: 401 });
    });
  });
});
