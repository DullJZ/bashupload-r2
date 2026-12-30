import mime from 'mime';

export const PART_SIZE = 8 * 1024 * 1024;
export const SESSION_TTL = 24 * 60 * 60 * 1000;
const hex64 = /^[a-f0-9]{64}$/;
const cors = {
  'Access-Control-Allow-Origin': '*',
  'Access-Control-Allow-Methods': 'GET, POST, PUT, DELETE, OPTIONS',
  'Access-Control-Allow-Headers': 'Content-Type, Authorization, X-Upload-Token, X-Part-SHA256',
  'Cache-Control': 'no-store',
};

function json(value, status = 200) {
  return Response.json(value, { status, headers: cors });
}

function missingUpload(error) {
  return /NoSuchUpload|does not exist|not found/i.test(error.message);
}

function fail(status, message) {
  throw Object.assign(new Error(message), { status });
}

export async function boundedBody(request, limit) {
  if (Number(request.headers.get('content-length')) > limit) fail(413, 'Request too large / 请求过大');
  const reader = request.body?.getReader();
  const chunks = [];
  let size = 0;
  if (reader) {
    try {
      while (true) {
        const { value, done } = await reader.read();
        if (done) break;
        size += value.length;
        if (size > limit) fail(413, 'Request too large / 请求过大');
        chunks.push(value);
      }
    } finally {
      await reader.cancel();
    }
  }
  const bytes = new Uint8Array(size);
  let offset = 0;
  for (const chunk of chunks) {
    bytes.set(chunk, offset);
    offset += chunk.length;
  }
  return bytes;
}

export async function sha256(bytes) {
  const hash = await crypto.subtle.digest('SHA-256', bytes);
  return Array.from(new Uint8Array(hash), b => b.toString(16).padStart(2, '0')).join('');
}

function authorized(request, env) {
  if (!env.PASSWORD) return true;
  let value = request.headers.get('Authorization') || '';
  if (value.startsWith('Basic ')) {
    try {
      const credentials = atob(value.slice(6));
      if (!credentials.includes(':')) return false;
      value = credentials.slice(credentials.indexOf(':') + 1);
    } catch {
      return false;
    }
  }
  return value === env.PASSWORD;
}

export async function handleResumable(request, env) {
  if (request.method === 'OPTIONS') return new Response(null, { headers: cors, status: 204 });
  if (!env.UPLOAD_SESSIONS) return json({ error: 'Resumable uploads unavailable / 续传未启用' }, 503);
  if (!authorized(request, env)) return json({ error: 'Unauthorized / 密码错误' }, 401);
  const path = new URL(request.url).pathname;
  const match = /^\/api\/uploads\/([a-f0-9]{64})(?:\/(?:parts\/[1-9][0-9]*|complete))?$/.exec(path);
  const creating = path === '/api/uploads' && request.method === 'POST';
  if (!creating && !match) return json({ error: 'Not found / 未找到' }, 404);
  const token = request.headers.get('X-Upload-Token') || '';
  if (!hex64.test(token)) return json({ error: 'Invalid upload token / 上传令牌无效' }, 400);
  const id = await sha256(new TextEncoder().encode(token));
  if (!creating && id !== match[1]) return json({ error: 'Invalid upload token / 上传令牌无效' }, 400);
  if (creating && env.UPLOAD_RATE_LIMITER) {
    const key = request.headers.get('CF-Connecting-IP') || 'unknown';
    try {
      const { success } = await env.UPLOAD_RATE_LIMITER.limit({ key });
      if (!success) return json({ error: 'Too many uploads / 上传过于频繁' }, 429);
    } catch (error) {
      // Match the ordinary upload endpoint's fail-open policy.
      console.error('Rate limiter error:', error);
    }
  }
  const stub = env.UPLOAD_SESSIONS.get(env.UPLOAD_SESSIONS.idFromName(id));
  return stub.fetch(request);
}

// Each session serializes requests and alarms, including across storage awaits.
// Persist intents before R2 mutations so eviction or a lost response is recoverable.
export class UploadSession {
  constructor(ctx, env) {
    this.ctx = ctx;
    this.env = env;
    this.tail = Promise.resolve();
  }

  serialize(operation) {
    const pending = this.tail.then(operation);
    this.tail = pending.catch(() => {});
    return pending;
  }

  fetch(request) {
    return this.serialize(async () => {
      try {
        return await this.handle(request);
      } catch (error) {
        if (!error.status) console.error('Resumable upload failed', error);
        return json({ error: error.status ? error.message : 'Storage unavailable, retry / 存储暂不可用，请重试' }, error.status || 503);
      }
    });
  }

  async save(session) {
    // Issue both writes without yielding so Durable Object storage commits them together.
    await Promise.all([
      this.ctx.storage.put('session', session),
      this.ctx.storage.setAlarm(session.expiresAt),
    ]);
  }

  publicSession(session) {
    return {
      id: session.id, size: session.size, partSize: PART_SIZE,
      parts: Object.entries(session.parts).filter(([, part]) => part.etag)
        .map(([number, part]) => ({ number: Number(number), sha256: part.sha256, size: part.size })),
      state: session.state, expiresAt: session.expiresAt,
      expirationSeconds: session.expirationSeconds,
      url: session.state === 'completed' ? session.url : undefined,
    };
  }

  async handle(request) {
    const path = new URL(request.url).pathname;
    let session = await this.ctx.storage.get('session');
    const token = request.headers.get('X-Upload-Token') || '';
    if (!hex64.test(token)) fail(401, 'Invalid upload token / 上传令牌无效');
    const id = await sha256(new TextEncoder().encode(token));
    if (session && session.id !== id) fail(401, 'Invalid upload token / 上传令牌无效');
    if (session && Date.now() >= session.expiresAt) fail(410, 'Upload session expired / 上传会话已过期');
    if (path === '/api/uploads' && request.method === 'POST') {
      if (!session) {
        let input;
        try { input = JSON.parse(new TextDecoder().decode(await boundedBody(request, 4096))); }
        catch (error) { if (error.status) throw error; fail(400, 'Invalid JSON / 请求格式无效'); }
        if (typeof input?.fingerprint !== 'string' || !hex64.test(input.fingerprint)) fail(400, 'Invalid file fingerprint / 文件指纹无效');
        const maxSize = Number(this.env.MAX_UPLOAD_SIZE || 5368709120);
        if (!Number.isSafeInteger(input.size) || input.size <= 0 || input.size > maxSize || Math.ceil(input.size / PART_SIZE) > 10000) fail(413, 'Invalid file size / 文件大小无效');
        if (typeof input.name !== 'string' || input.name.length > 1024) fail(400, 'Invalid filename / 文件名无效');
        let seconds = input.expirationSeconds ?? 0;
        if (!Number.isSafeInteger(seconds) || seconds < 0 || seconds > 315360000) fail(400, 'Invalid expiration / 有效期无效');
        if (this.env.ALLOW_LIFETIME_OVER_MAX_AGE !== 'true') seconds = Math.min(seconds, Number(this.env.MAX_AGE_FOR_MULTIDOWNLOAD || 86400));
        const type = typeof input.type === 'string' && /^[\w.+-]+\/[\w.+-]+$/.test(input.type) ? input.type : 'application/octet-stream';
        const extension = mime.getExtension(type) || 'bin';
        // The public object key is independent of the private session capability.
        const key = crypto.randomUUID().replaceAll('-', '') + '.' + extension;
        session = {
          id, key,
          size: input.size, fingerprint: input.fingerprint, type, expirationSeconds: seconds, short: input.short === true,
          state: 'initializing', parts: {}, expiresAt: Date.now() + SESSION_TTL,
          url: new URL('/' + key, request.url).href,
        };
        await this.save(session);
      }
      if (session.state === 'initializing') {
        const upload = await this.env.R2_BUCKET.createMultipartUpload(session.key, {
          httpMetadata: { contentType: session.type },
          customMetadata: { resumable: 'true', oneTime: session.expirationSeconds ? 'false' : 'true', expirationSeconds: String(session.expirationSeconds) },
        });
        session.uploadId = upload.uploadId;
        session.state = 'uploading';
        await this.save(session);
      }
      return json(this.publicSession(session));
    }
    if (!session) fail(404, 'Upload session not found / 上传会话不存在');
    if (request.method === 'GET' && path === '/api/uploads/' + session.id) {
      if (session.state === 'completing') await this.complete(session);
      return json(this.publicSession(session));
    }
    if (request.method === 'DELETE' && path === '/api/uploads/' + session.id) {
      if (session.state === 'completed' || session.state === 'completing') fail(409, 'Upload already finalizing / 上传已进入完成阶段');
      await this.abort(session);
      return json(this.publicSession(session));
    }
    const partMatch = /\/parts\/([1-9][0-9]*)$/.exec(path);
    if (request.method === 'PUT' && partMatch) {
      if (session.state !== 'uploading') fail(409, 'Upload is not active / 上传会话不可写');
      const number = Number(partMatch[1]);
      const expected = Math.min(PART_SIZE, session.size - (number - 1) * PART_SIZE);
      if (number > Math.ceil(session.size / PART_SIZE)) fail(400, 'Invalid part number / 分片编号无效');
      const hash = request.headers.get('X-Part-SHA256');
      if (!hex64.test(hash || '')) fail(400, 'Invalid SHA-256 / 校验值无效');
      const body = await boundedBody(request, expected);
      if (body.length !== expected || await sha256(body) !== hash) fail(400, 'Part checksum or length mismatch / 分片校验失败');
      const previous = session.parts[number];
      if (previous && previous.sha256 !== hash) fail(409, 'File differs from original upload / 文件与原上传内容不同');
      if (!previous?.etag) {
        session.parts[number] = { sha256: hash, size: expected };
        await this.save(session);
        const upload = this.env.R2_BUCKET.resumeMultipartUpload(session.key, session.uploadId);
        try {
          const part = await upload.uploadPart(number, body);
          session.parts[number].etag = part.etag;
        } catch (error) {
          if (missingUpload(error)) await this.unavailable(session);
          throw error;
        }
      }
      session.expiresAt = Date.now() + SESSION_TTL;
      await this.save(session);
      return json(this.publicSession(session));
    }
    if (request.method === 'POST' && path.endsWith('/complete')) {
      await this.complete(session);
      return json(this.publicSession(session));
    }
    fail(405, 'Method not allowed / 方法不支持');
  }

  async complete(session) {
    if (session.state === 'completed') return;
    if (!['uploading', 'completing'].includes(session.state)) fail(409, 'Upload is not active / 上传会话不可写');
    const count = Math.ceil(session.size / PART_SIZE);
    const parts = [];
    for (let number = 1; number <= count; number++) {
      const part = session.parts[number];
      if (!part?.etag) fail(409, 'Missing parts / 分片尚未传齐');
      parts.push({ partNumber: number, etag: part.etag });
    }
    const fingerprint = await sha256(new TextEncoder().encode(parts.map(part => session.parts[part.partNumber].sha256).join('')));
    if (fingerprint !== session.fingerprint) fail(409, 'File fingerprint mismatch / 文件指纹不匹配');
    session.state = 'completing';
    await this.save(session);
    let object = await this.env.R2_BUCKET.head(session.key);
    if (!object) {
      const upload = this.env.R2_BUCKET.resumeMultipartUpload(session.key, session.uploadId);
      try {
        object = await upload.complete(parts);
      } catch (error) {
        if (!missingUpload(error)) throw error;
        object = await this.env.R2_BUCKET.head(session.key);
        if (!object) await this.unavailable(session);
      }
    }
    if (object.size !== session.size) fail(409, 'Completed size mismatch / 合并后的大小不匹配');
    session.state = 'completed';
    session.expiresAt = Date.now() + SESSION_TTL;
    // Persist completion before optional short-link creation or returning a response.
    await this.save(session);
    if (session.short) {
      try {
        const response = await fetch(this.env.SHORT_URL_SERVICE || 'https://suosuo.de/short', {
          method: 'POST', body: new URLSearchParams({ longUrl: btoa(session.url) }),
          signal: AbortSignal.timeout(5000),
        });
        const result = await response.json();
        const short = result.ShortUrl;
        if (response.ok && result.Code === 1 && /^https?:\/\//.test(short || '')) {
          session.url = short;
          await this.save(session);
        }
      } catch { /* The durable original URL remains usable. */ }
    }
  }

  async unavailable(session) {
    session.state = 'cancelled';
    session.expiresAt = Date.now() + SESSION_TTL;
    await this.save(session);
    fail(410, 'Stored upload expired, start again / 存储中的上传已失效，请重新上传');
  }

  async abort(session) {
    if (session.state === 'cancelled') return;
    session.state = 'aborting';
    await this.save(session);
    if (session.uploadId) {
      const upload = this.env.R2_BUCKET.resumeMultipartUpload(session.key, session.uploadId);
      try { await upload.abort(); }
      catch (error) {
        if (!missingUpload(error)) throw error;
      }
    }
    session.state = 'cancelled';
    session.expiresAt = Date.now() + SESSION_TTL;
    await this.save(session);
  }

  alarm() {
    return this.serialize(async () => {
      try {
        await this.cleanup();
      } catch (error) {
        // Explicit retry also covers outages longer than the runtime's alarm retry window.
        await this.ctx.storage.setAlarm(Date.now() + 60000);
        console.error('Upload session cleanup will retry', error);
      }
    });
  }

  async cleanup() {
    const session = await this.ctx.storage.get('session');
    if (!session) return;
    if (session.expiresAt > Date.now()) {
      await this.ctx.storage.setAlarm(session.expiresAt);
      return;
    }
    if (session.state === 'completing') {
      // An ambiguous completion must be reconciled before cleanup can proceed.
      await this.complete(session);
      return;
    }
    if (!['completed', 'cancelled'].includes(session.state)) await this.abort(session);
    await this.ctx.storage.deleteAll();
  }
}

export function resumableExpiration(object) {
  const metadata = object?.customMetadata;
  if (metadata?.resumable === 'true' && Number(metadata.expirationSeconds) > 0) {
    return new Date(object.uploaded.getTime() + Number(metadata.expirationSeconds) * 1000).toISOString();
  }
  return metadata?.expirationTime;
}
