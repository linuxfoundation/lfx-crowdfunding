// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

import type { IncomingMessage } from 'node:http';
import { defineEventHandler, createError, getRequestHeader, setResponseHeader } from 'h3';

// The largest request body the BFF reads. Every route here takes a small JSON payload; the
// biggest is the fundraise form, a few KB.
export const MAX_BODY_BYTES = 64 * 1024;

const BODY_METHODS = new Set(['POST', 'PUT', 'PATCH', 'DELETE']);

// Reads the stream up to `limit` bytes. Resolves null once it runs over; the rest is discarded
// as it arrives, so nothing more is held in memory.
function readBounded(req: IncomingMessage, limit: number): Promise<Buffer | null> {
  return new Promise((resolve, reject) => {
    const chunks: Buffer[] = [];
    let size = 0;
    const onData = (chunk: Buffer) => {
      size += chunk.length;
      if (size <= limit) {
        chunks.push(chunk);
        return;
      }
      req.off('data', onData).off('end', onEnd);
      req.resume();
      resolve(null);
    };
    const onEnd = () => resolve(Buffer.concat(chunks));
    req.on('data', onData).on('end', onEnd).on('error', reject);
  });
}

// h3's readBody has no size limit, so cap the body before any route reads it.
export default defineEventHandler(async (event) => {
  if (!BODY_METHODS.has(event.method.toUpperCase())) return;

  const tooLarge = () => {
    setResponseHeader(event, 'connection', 'close');
    return createError({ statusCode: 413, statusMessage: 'Request body too large' });
  };

  // A chunked body declares no length (and overrides Content-Length), so read it here with a
  // bound and hand it to h3: readBody uses req.rawBody when set instead of reading the stream.
  if (/\bchunked\b/i.test(getRequestHeader(event, 'transfer-encoding') ?? '')) {
    const body = await readBounded(event.node.req, MAX_BODY_BYTES);
    if (body === null) throw tooLarge();
    (event.node.req as IncomingMessage & { rawBody?: Buffer }).rawBody = body;
    return;
  }

  if (Number.parseInt(getRequestHeader(event, 'content-length') ?? '', 10) > MAX_BODY_BYTES) {
    throw tooLarge();
  }
});
