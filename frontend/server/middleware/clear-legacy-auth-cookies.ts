// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

import { defineEventHandler, parseCookies, setCookie } from 'h3';
import {
  AUTH_COOKIE_NAMES,
  GITHUB_COOKIE_NAMES,
  authCookieOptions,
  cookieName,
} from '../utils/auth-cookies';

// These cookies had bare names before the __Host- rename. Browsers keep those copies (the
// refresh token for up to 30 days) although nothing reads them any more, so expire them.
// ponytail: remove 30 days after the rename ships (max refresh-token life)
export default defineEventHandler((event) => {
  const sent = parseCookies(event);
  for (const name of [...AUTH_COOKIE_NAMES, ...GITHUB_COOKIE_NAMES]) {
    // Local dev has no prefix, so the bare name is the live cookie there.
    if (cookieName(name) === name || sent[name] === undefined) continue;
    setCookie(event, name, '', authCookieOptions(0));
  }
});
