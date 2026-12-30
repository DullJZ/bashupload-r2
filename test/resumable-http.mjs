import test from 'node:test';
import assert from 'node:assert/strict';
import { createHash, randomBytes } from 'node:crypto';
import { setTimeout } from 'node:timers/promises';

const base = process.env.UPLOAD_TEST_URL || 'http://localhost:8793';
const hash = bytes => createHash('sha256').update(bytes).digest('hex');

async function session(chunks, expirationSeconds = 0) {
  const token = randomBytes(32).toString('hex');
  const options = {
    name: 'integration.bin', type: 'application/octet-stream',
    size: chunks.reduce((size, chunk) => size + chunk.length, 0),
    fingerprint: hash(chunks.map(hash).join('')), expirationSeconds,
  };
  const created = await fetch(base + '/api/uploads', {
    method: 'POST', headers: { 'X-Upload-Token': token, 'Content-Type': 'application/json' }, body: JSON.stringify(options),
  });
  assert.equal(created.status, 200, await created.clone().text());
  const info = await created.json();
  const call = (suffix, method = 'GET', body, extra = {}) => fetch(base + '/api/uploads/' + info.id + suffix, {
    method, headers: { 'X-Upload-Token': token, ...extra }, body,
  });
  return { info, call, token };
}

test('real HTTP/R2 upload, part status, idempotent completion, download bytes and expiration', async () => {
  const chunks = [Buffer.alloc(8 * 1024 * 1024, 0x9a), Buffer.from('last-part')];
  const upload = await session(chunks, 2);
  const missing = await upload.call('/complete', 'POST');
  assert.equal(missing.status, 409);
  for (let index = 0; index < chunks.length; index++) {
    const response = await upload.call('/parts/' + (index + 1), 'PUT', chunks[index], { 'X-Part-SHA256': hash(chunks[index]) });
    assert.equal(response.status, 200, await response.clone().text());
  }
  const status = await (await upload.call('')).json();
  assert.equal(status.parts.length, 2);
  const result = await (await upload.call('/complete', 'POST')).json();
  assert.equal(result.state, 'completed');
  assert.ok(/^https?:\/\//.test(result.url));
  const localURL = new URL(new URL(result.url).pathname, base);
  const again = await (await upload.call('/complete', 'POST')).json();
  assert.equal(again.url, result.url);
  const download = await fetch(localURL);
  assert.equal(download.status, 200);
  assert.equal(download.headers.get('X-Expiration-Download'), 'true');
  assert.match(download.headers.get('Content-Security-Policy'), /sandbox/);
  assert.equal(hash(Buffer.from(await download.arrayBuffer())), hash(Buffer.concat(chunks)));
  await setTimeout(2100);
  assert.equal((await fetch(localURL)).status, 404);
  assert.equal((await (await upload.call('/complete', 'POST')).json()).url, result.url);
});

test('real HTTP cancellation rejects further uploads and wrong session tokens', async () => {
  const bytes = Buffer.from('cancel me');
  const upload = await session([bytes]);
  const denied = await fetch(base + '/api/uploads/' + upload.info.id, { headers: { 'X-Upload-Token': '0'.repeat(64) } });
  assert.equal(denied.status, 400);
  assert.equal((await upload.call('', 'DELETE')).status, 200);
  assert.equal((await upload.call('/parts/1', 'PUT', bytes, { 'X-Part-SHA256': hash(bytes) })).status, 409);
});

test('legacy single-request uploads still download once', async () => {
  const body = Buffer.from('legacy upload regression');
  const response = await fetch(base + '/legacy.bin', { method: 'PUT', body });
  assert.equal(response.status, 200);
  const url = (await response.text()).trim().split('\n')[0];
  // Legacy local Wrangler routes may retain the configured production origin.
  const local = new URL(new URL(url).pathname, base);
  const download = await fetch(local);
  assert.equal(download.status, 200);
  assert.equal(hash(Buffer.from(await download.arrayBuffer())), hash(body));
  await setTimeout(200);
  assert.equal((await fetch(local)).status, 404);
});

test('legacy chunked uploads stream through bounded multipart storage', async () => {
  const bytes = Buffer.alloc(8 * 1024 * 1024 + 13, 0x45);
  const body = new ReadableStream({
    start(controller) {
      controller.enqueue(bytes.subarray(0, 19));
      controller.enqueue(bytes.subarray(19));
      controller.close();
    },
  });
  const response = await fetch(base + '/chunked.bin', { method: 'PUT', body, duplex: 'half' });
  assert.equal(response.status, 200, await response.clone().text());
  const url = (await response.text()).trim().split('\n')[0];
  const download = await fetch(new URL(new URL(url).pathname, base));
  assert.equal(hash(Buffer.from(await download.arrayBuffer())), hash(bytes));
});
