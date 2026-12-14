// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

import http from 'node:http';
import type { AddressInfo } from 'node:net';
import { describe, it, expect, beforeAll, afterAll, beforeEach } from 'vitest';
import { createApp, defineEventHandler, readBody, toNodeListener } from 'h3';
import bodyLimit, { MAX_BODY_BYTES } from './body-limit';

// A real server and real requests: the middleware works on the Node stream and hands a chunked
// body to h3's readBody, so a mocked event would not prove either.
let server: http.Server;
let port: number;
let handlerCalls = 0;

beforeAll(async () => {
  const app = createApp();
  app.use(bodyLimit);
  app.use(
    defineEventHandler(async (event) => {
      handlerCalls++;
      if (event.method === 'GET') return { ok: true };
      const body = await readBody<{ name?: string }>(event);
      return { length: body?.name?.length ?? null };
    }),
  );
  server = http.createServer(toNodeListener(app));
  await new Promise<void>((resolve) => server.listen(0, '127.0.0.1', resolve));
  port = (server.address() as AddressInfo).port;
});

afterAll(() => new Promise<void>((resolve) => void server.close(() => resolve())));

beforeEach(() => {
  handlerCalls = 0;
});

interface Sent {
  status: number;
  json: { length?: number | null; ok?: boolean };
  connection?: string;
}

// `declaredLength` sends Content-Length; without it Node sends the body chunked. `holdOpen`
// leaves the request unfinished, so the reply cannot depend on the server reading all of it.
const send = (
  method: string,
  body: string | undefined,
  opts: { declaredLength?: number; holdOpen?: boolean } = {},
): Promise<Sent> =>
  new Promise((resolve, reject) => {
    const headers: Record<string, string | number> = { 'content-type': 'application/json' };
    if (opts.declaredLength !== undefined) headers['content-length'] = opts.declaredLength;
    const req = http.request(
      { host: '127.0.0.1', port, method, path: '/api/x', headers },
      (res) => {
        let text = '';
        res.setEncoding('utf8');
        res.on('data', (c: string) => (text += c));
        res.on('end', () => {
          req.destroy();
          resolve({
            status: res.statusCode ?? 0,
            json: JSON.parse(text || '{}'),
            connection: res.headers.connection,
          });
        });
      },
    );
    req.on('error', reject);
    if (opts.declaredLength !== undefined && opts.holdOpen) {
      req.flushHeaders();
      return;
    }
    if (body !== undefined) req.write(body);
    if (!opts.holdOpen) req.end();
  });

const payload = (bytes: number) => {
  const empty = JSON.stringify({ name: '' });
  return JSON.stringify({ name: 'a'.repeat(bytes - empty.length) });
};

describe('body-limit middleware', () => {
  it('passes a body with a declared length at the limit', async () => {
    const body = payload(MAX_BODY_BYTES);
    const res = await send('POST', body, { declaredLength: body.length });
    expect(res.status).toBe(200);
    expect(res.json.length).toBe(MAX_BODY_BYTES - 11);
  });

  it('rejects a declared length over the limit before the route runs', async () => {
    const res = await send('POST', undefined, {
      declaredLength: MAX_BODY_BYTES + 1,
      holdOpen: true,
    });
    expect(res.status).toBe(413);
    expect(res.connection).toBe('close');
    expect(handlerCalls).toBe(0);
  });

  it('passes a chunked body at the limit and the route can still read it', async () => {
    const res = await send('POST', payload(MAX_BODY_BYTES));
    expect(res.status).toBe(200);
    expect(res.json.length).toBe(MAX_BODY_BYTES - 11);
  });

  it('rejects a chunked body over the limit before the route runs', async () => {
    const res = await send('POST', payload(MAX_BODY_BYTES + 1), { holdOpen: true });
    expect(res.status).toBe(413);
    expect(res.connection).toBe('close');
    expect(handlerCalls).toBe(0);
  });

  it('passes an empty chunked body', async () => {
    const res = await send('POST', undefined);
    expect(res.status).toBe(200);
    expect(res.json.length).toBeNull();
  });

  it.each(['PUT', 'PATCH', 'DELETE'])('caps %s as well', async (method) => {
    const res = await send(method, undefined, {
      declaredLength: MAX_BODY_BYTES + 1,
      holdOpen: true,
    });
    expect(res.status).toBe(413);
  });

  it('leaves GET alone', async () => {
    const res = await send('GET', undefined, { declaredLength: 0 });
    expect(res.status).toBe(200);
    expect(res.json.ok).toBe(true);
  });
});
