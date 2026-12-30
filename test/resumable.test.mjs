import test from 'node:test';
import assert from 'node:assert/strict';
import { UploadSession, PART_SIZE, sha256, handleResumable, resumableExpiration } from '../src/resumable.js';

function fixture() {
  const values = new Map();
  const storage = {
    get: async key => structuredClone(values.get(key)),
    put: async (key, value) => values.set(key, structuredClone(value)),
    setAlarm: async () => {},
    deleteAll: async () => values.clear(),
  };
  let object;
  let writes = 0;
  let completions = 0;
  let aborts = 0;
  let failAfterComplete = false;
  let failPart = false;
  const parts = new Map();
  const upload = {
    uploadPart: async (number, body) => {
      writes++;
      parts.set(number, body);
      if (failPart) { failPart = false; throw new Error('lost part response'); }
      return { partNumber: number, etag: `etag-${number}` };
    },
    complete: async receipt => {
      completions++;
      object = { size: receipt.reduce((size, part) => size + parts.get(part.partNumber).length, 0) };
      if (failAfterComplete) { failAfterComplete = false; throw new Error('lost completion response'); }
      return object;
    },
    abort: async () => { aborts++; },
  };
  const env = {
    R2_BUCKET: {
      createMultipartUpload: async () => ({ uploadId: 'test-upload' }),
      resumeMultipartUpload: () => upload,
      head: async () => object,
    },
  };
  let instance = new UploadSession({ storage }, env);
  const token = 'a'.repeat(64);
  const idPromise = sha256(new TextEncoder().encode(token));
  async function call(method, suffix = '', body, hash, givenToken = token) {
    const path = suffix === 'create' ? '/api/uploads' : '/api/uploads/' + await idPromise + suffix;
    const headers = { 'X-Upload-Token': givenToken };
    if (hash) headers['X-Part-SHA256'] = hash;
    const response = await instance.fetch(new Request('https://upload.test' + path, { method, headers, body }));
    return { status: response.status, data: await response.json() };
  }
  async function create(chunks, extra = {}) {
    const hashes = await Promise.all(chunks.map(sha256));
    return call('POST', 'create', JSON.stringify({ name: 'test.bin', size: chunks.reduce((sum, b) => sum + b.length, 0), fingerprint: await sha256(new TextEncoder().encode(hashes.join(''))), ...extra }));
  }
  return {
    storage, values, env, call, create, parts,
    restart: () => { instance = new UploadSession({ storage }, env); },
    alarm: () => instance.alarm(),
    expire: () => { values.get('session').expiresAt = Date.now() - 1; },
    lostComplete: () => { failAfterComplete = true; },
    lostPart: () => { failPart = true; },
    stats: () => ({ writes, completions, aborts }),
    removeObject: () => { object = undefined; },
  };
}

test('resumes persisted parts after eviction and completes exactly once', async () => {
  const f = fixture();
  const chunks = [new Uint8Array(PART_SIZE).fill(7), new Uint8Array([1, 2, 3])];
  const created = await f.create(chunks, { expirationSeconds: 999999 });
  assert.equal(created.status, 200);
  assert.equal(created.data.expirationSeconds, 86400);
  assert.notEqual(created.data.id, 'a'.repeat(64));
  assert.equal((await f.call('POST', '/complete')).status, 409);
  assert.equal((await f.call('PUT', '/parts/1', chunks[0], await sha256(chunks[0]))).status, 200);
  f.restart();
  assert.equal((await f.call('GET')).data.parts.length, 1);
  await f.call('PUT', '/parts/1', chunks[0], await sha256(chunks[0]));
  assert.equal(f.stats().writes, 1);
  assert.equal((await f.call('PUT', '/parts/2', chunks[1], await sha256(chunks[1]))).status, 200);
  f.lostComplete();
  assert.equal((await f.call('POST', '/complete')).status, 503);
  f.restart();
  const completed = await f.call('GET');
  assert.equal(completed.data.state, 'completed');
  f.removeObject(); // One-time download may consume the object before retry.
  assert.equal((await f.call('POST', '/complete')).data.url, completed.data.url);
  assert.equal(f.stats().completions, 1);
});

test('validates part ranges, hashes, size, immutable retries and whole-file fingerprint', async () => {
  const f = fixture();
  const body = new Uint8Array([1, 2, 3]);
  await f.create([body]);
  assert.equal((await f.call('PUT', '/parts/2', body, await sha256(body))).status, 400);
  assert.equal((await f.call('PUT', '/parts/1', body, 'bad')).status, 400);
  assert.equal((await f.call('PUT', '/parts/1', body, '0'.repeat(64))).status, 400);
  assert.equal((await f.call('PUT', '/parts/1', new Uint8Array(4), '0'.repeat(64))).status, 413);
  assert.equal((await f.call('GET', '', undefined, undefined, 'b'.repeat(64))).status, 401);
  f.lostPart();
  assert.equal((await f.call('PUT', '/parts/1', body, await sha256(body))).status, 503);
  const different = new Uint8Array([3, 2, 1]);
  assert.equal((await f.call('PUT', '/parts/1', different, await sha256(different))).status, 409);
  assert.equal((await f.call('PUT', '/parts/1', body, await sha256(body))).status, 200);
  f.values.get('session').fingerprint = '0'.repeat(64);
  assert.equal((await f.call('POST', '/complete')).status, 409);
  assert.equal(f.stats().completions, 0);
});

test('cancel, expiration and concurrent cleanup never publish partial data', async () => {
  const f = fixture();
  const body = new Uint8Array([1]);
  await f.create([body]);
  const results = await Promise.all([f.call('DELETE'), f.call('PUT', '/parts/1', body, await sha256(body))]);
  assert.equal(results[0].status, 200);
  assert.equal(results[1].status, 409);
  assert.equal(f.stats().aborts, 1);
  f.expire();
  await Promise.all([f.alarm(), f.alarm()]);
  assert.equal(f.values.size, 0);
  assert.equal(f.stats().aborts, 1);
  const g = fixture();
  await g.create([body]);
  g.expire();
  assert.equal((await g.call('GET')).status, 410);
  await g.alarm();
  assert.equal(g.stats().aborts, 1);
});

test('enforces total limit and protects API routing', async () => {
  const f = fixture();
  f.env.MAX_UPLOAD_SIZE = '2';
  assert.equal((await f.create([new Uint8Array(3)])).status, 413);
  assert.equal((await f.create([new Uint8Array(0)])).status, 413);
  assert.equal((await f.call('GET')).status, 404);
  assert.equal((await handleResumable(new Request('https://upload.test/api/uploads'), {})).status, 503);
  assert.equal((await handleResumable(new Request('https://upload.test/api/uploads', { method: 'OPTIONS' }), {})).status, 204);
  assert.equal((await handleResumable(new Request('https://upload.test/api/uploads'), { UPLOAD_SESSIONS: {}, PASSWORD: 'secret' })).status, 401);
});

test('download lifetime starts at multipart completion and preserves legacy metadata', () => {
  const uploaded = new Date('2026-01-01T12:00:00Z');
  assert.equal(resumableExpiration({ uploaded, customMetadata: { resumable: 'true', expirationSeconds: '3600' } }), '2026-01-01T13:00:00.000Z');
  assert.equal(resumableExpiration({ uploaded, customMetadata: { expirationTime: 'legacy' } }), 'legacy');
});

test('storage lifecycle expiration ends a session without endlessly retrying completion', async () => {
  const f = fixture();
  const body = new Uint8Array([1]);
  await f.create([body]);
  await f.call('PUT', '/parts/1', body, await sha256(body));
  f.env.R2_BUCKET.resumeMultipartUpload = () => ({ complete: async () => { throw new Error('NoSuchUpload'); } });
  assert.equal((await f.call('POST', '/complete')).status, 410);
  assert.equal((await f.call('GET')).data.state, 'cancelled');
  f.expire();
  await f.alarm();
  assert.equal(f.values.size, 0);
});


test('rejects invalid creation input before starting multipart storage', async () => {
  const f = fixture();
  assert.equal((await f.call('POST', 'create', 'null')).status, 400);
  assert.equal((await f.create([new Uint8Array(1)], { fingerprint: ['a'.repeat(64)] })).status, 400);
  assert.equal((await f.create([new Uint8Array(1)], { expirationSeconds: false })).status, 400);
  assert.equal(f.values.size, 0);
});

test('password and token checks precede dispatch; rate limit counts creation, not parts', async () => {
  const token = 'c'.repeat(64);
  const id = await sha256(new TextEncoder().encode(token));
  const calls = [];
  const env = {
    PASSWORD: 'test-password',
    UPLOAD_RATE_LIMITER: { limit: async ({ key }) => { calls.push(key); return { success: false }; } },
    UPLOAD_SESSIONS: {
      idFromName: name => name,
      get: name => ({ fetch: () => { calls.push(name); return new Response('ok'); } }),
    },
  };
  const send = (method, path, password, capability = token) => handleResumable(new Request('https://upload.test/api/uploads' + path, {
    method, headers: { Authorization: password, 'X-Upload-Token': capability, 'CF-Connecting-IP': '192.0.2.1' },
  }), env);
  assert.equal((await send('POST', '', 'wrong')).status, 401);
  assert.equal((await send('POST', '', env.PASSWORD, 'bad')).status, 400);
  assert.equal((await send('POST', '', env.PASSWORD)).status, 429);
  assert.equal((await send('PUT', `/${id}/parts/1`, `Basic ${btoa('user:' + env.PASSWORD)}`)).status, 200);
  assert.deepEqual(calls, ['192.0.2.1', id]);
});
