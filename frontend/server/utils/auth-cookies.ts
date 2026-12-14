// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

import { createCipheriv, createDecipheriv, hkdfSync, randomBytes } from 'node:crypto';
import type { H3Event } from 'h3';
import { getCookie, setCookie } from 'h3';

const VERSION = 'v1.';
const IV_LEN = 12;
const TAG_LEN = 16;

export const AUTH_COOKIE_NAMES = [
  'auth_oidc_token',
  'auth_user_profile',
  'auth_refresh_token',
  'auth_pkce',
  'auth_redirect_to',
] as const;

export const GITHUB_COOKIE_NAMES = [
  'github_oauth_state',
  'github_redirect_to',
  'github_oauth_token',
] as const;

const isLocal = () => !process.env.NUXT_PUBLIC_APP_ENV;

// Deployed hosts share a parent domain with other LF hosts, and any of those can set a cookie
// of the same name with Domain=<parent>. Browsers refuse that for __Host- names. The prefix
// needs Secure, so local http keeps the bare names.
export function cookieName(name: string): string {
  return isLocal() ? name : `__Host-${name}`;
}

let cachedKey: Buffer | undefined;

// Key is derived from the Auth0 client secret (already required in production) so no new
// secret has to be provisioned. Rotating the client secret logs everyone out.
function getKey(): Buffer {
  if (cachedKey) return cachedKey;
  // ponytail: fixed dev key only when no client secret is configured locally / in e2e
  const secret =
    useRuntimeConfig().auth0ClientSecret || (isLocal() ? 'local-dev-auth-cookie-secret' : '');
  if (!secret) throw new Error('NUXT_AUTH0_CLIENT_SECRET is required to protect auth cookies');
  cachedKey = Buffer.from(hkdfSync('sha256', secret, '', 'crowdfunding-auth-cookie-v1', 32));
  return cachedKey;
}

// `name` is authenticated with the value, so a value only decrypts in the cookie it was issued for.
export function encryptValue(plain: string, name: string): string {
  const iv = randomBytes(IV_LEN);
  const cipher = createCipheriv('aes-256-gcm', getKey(), iv);
  cipher.setAAD(Buffer.from(name));
  const enc = Buffer.concat([cipher.update(plain, 'utf8'), cipher.final()]);
  return VERSION + Buffer.concat([iv, enc, cipher.getAuthTag()]).toString('base64url');
}

// Returns undefined for anything not produced by encryptValue for this cookie name (missing,
// plaintext, tampered, or issued for another cookie).
export function decryptValue(value: string | undefined, name: string): string | undefined {
  if (!value?.startsWith(VERSION)) return undefined;
  try {
    const raw = Buffer.from(value.slice(VERSION.length), 'base64url');
    if (raw.length < IV_LEN + TAG_LEN) return undefined;
    const decipher = createDecipheriv('aes-256-gcm', getKey(), raw.subarray(0, IV_LEN));
    decipher.setAAD(Buffer.from(name));
    decipher.setAuthTag(raw.subarray(raw.length - TAG_LEN));
    return Buffer.concat([
      decipher.update(raw.subarray(IV_LEN, raw.length - TAG_LEN)),
      decipher.final(),
    ]).toString('utf8');
  } catch {
    return undefined;
  }
}

// Host-only on purpose: no Domain attribute, so the browser never sends these cookies to
// sibling hosts under a shared parent domain.
export function authCookieOptions(maxAge: number) {
  return {
    httpOnly: true,
    secure: !isLocal(),
    sameSite: 'lax' as const,
    path: '/',
    maxAge,
  };
}

// Values set or cleared during this request. The request's Cookie header still holds the old
// values, so without this a read after a mid-request refresh would see the expired token.
function freshCookies(event: H3Event): Record<string, string> {
  event.context ??= {};
  return (event.context.authCookies ??= {});
}

export function setAuthCookie(event: H3Event, name: string, value: string, maxAge: number) {
  const cookie = cookieName(name);
  setCookie(event, cookie, encryptValue(value, cookie), authCookieOptions(maxAge));
  freshCookies(event)[name] = value;
}

export function getAuthCookie(event: H3Event, name: string): string | undefined {
  const fresh = event.context?.authCookies?.[name];
  if (fresh !== undefined) return fresh || undefined; // '' = cleared this request
  const cookie = cookieName(name);
  return decryptValue(getCookie(event, cookie), cookie);
}

export function clearAuthCookie(event: H3Event, name: string) {
  setCookie(event, cookieName(name), '', authCookieOptions(0));
  freshCookies(event)[name] = '';
}

export function clearAuthCookies(event: H3Event) {
  for (const name of AUTH_COOKIE_NAMES) clearAuthCookie(event, name);
}
