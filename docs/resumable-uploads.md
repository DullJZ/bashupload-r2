# Browser resumable uploads / 网页断点续传

Cloudflare Workers and the standalone Go service support resumable uploads. Use HTTPS or localhost with Web Crypto and IndexedDB. When `/api/config` advertises `resumable`, the browser uploads files larger than 32 MiB in sequential 8 MiB parts. Pause or resume in the page; after a refresh, select the original file in the same browser on the same origin. The browser checks part hashes before resuming. Smaller files and text keep using the regular endpoint.

Cloudflare Worker 和 Go 服务均支持续传。请使用支持 Web Crypto 和 IndexedDB 的浏览器，通过 HTTPS 或 localhost 访问。`/api/config` 启用 `resumable` 后，大于 32 MiB 的文件按 8 MiB 顺序上传，可暂停或继续。刷新后在同一浏览器、同一站点重新选择原文件，浏览器会校验分片哈希再恢复。其余文件和文本仍走普通上传接口。

## Cloudflare Worker

Deploy the Worker code, `public/` assets and `wrangler.toml` together. The `UPLOAD_SESSIONS` binding maps to the SQLite-backed `UploadSession` Durable Object (`v1-upload-sessions` migration). Preserve any existing migrations and append this one once. Each upload has a separate session. The browser stores a random session token and file metadata in IndexedDB, not the file or password. Without the binding the browser uses ordinary uploads, subject to the Cloudflare request size limit.

同步更新 Worker、网页资源和 `wrangler.toml`，保留原有迁移历史，追加一次 `v1-upload-sessions`。无需 Redis。请确认账号支持 SQLite Durable Objects，使用独立的 `R2_BUCKET`，不要与 Go 部署共用桶。浏览器只在 IndexedDB 保存令牌和文件信息，不保存文件内容或密码；清除站点数据后无法恢复。若绑定或浏览器存储不可用，普通上传仍受 Cloudflare 单次请求大小限制。

The Worker accepts the configured `Authorization` password and a random `X-Upload-Token` for each session. Creation (`POST /api/uploads`) is rate limited; parts are not counted as new uploads. `GET /api/uploads/{id}` lists confirmed parts, `PUT /api/uploads/{id}/parts/{number}` verifies the length and `X-Part-SHA256`, `POST /api/uploads/{id}/complete` checks the combined fingerprint and returns a download URL, and `DELETE /api/uploads/{id}` cancels. Alarms clean up sessions independently of `NO_CLEANUP`. A completed receipt remains retryable for 24 hours; download lifetime starts at multipart completion.

使用 Node.js 22.12+ 运行本地测试。请勿指向生产存储。 / Run locally with Node.js 22.12+ and isolated local storage:

```sh
npm ci
npm test
npx wrangler dev --local --ip 127.0.0.1 --port 8793
# In a second terminal / 另开终端
UPLOAD_TEST_URL=http://127.0.0.1:8793 npm run test:integration
```

## Go / Docker / Kubernetes

- Go: Set `ENABLE_RESUMABLE=true` (default `false`) and `REDIS_URL`. Use the same durable standalone Redis database and `RESUMABLE_REDIS_PREFIX` (default `bashupload:resumable`) across all replicas. Do not reuse or nest this prefix with `DEDUP_REDIS_PREFIX` and `STATS_REDIS_PREFIX`.
- Compose: The bundled Redis uses AOF and a named volume. Resuming is on by default; set `ENABLE_RESUMABLE=false` to opt out.
- Kubernetes: Set `resumable.enabled=true`, `redis.url` and optionally `resumable.redisPrefix` in Helm. In the all-in-one manifest, set `REDIS_URL` in the Secret and the switch and prefix in the ConfigMap.

Go 默认关闭续传。启用时设置 `ENABLE_RESUMABLE=true` 和 `REDIS_URL`。所有副本共用持久化的单机 Redis 数据库和 `RESUMABLE_REDIS_PREFIX`（默认 `bashupload:resumable`），不能与去重、统计前缀相同或嵌套。Compose 内置 Redis（AOF 和命名卷），默认开启续传，可显式设为 `false` 关闭。Helm 设置 `resumable.enabled=true` 和 `redis.url`，可用 `resumable.redisPrefix` 自定义前缀；一体化清单在 Secret 中配置连接地址，在 ConfigMap 中配置开关和前缀。

## Storage and cleanup / 存储与清理

With `ENABLE_DEDUP=true`, completing a resumable upload with an expiration requires one extra streaming read of the assembled object to compute its full SHA-256. Part hashes cannot replace this digest. One-time uploads are never deduplicated.

开启去重后，带有效期的续传在合并后会额外流式读取一次完整对象，计算整个文件的 SHA-256；分片哈希不能代替完整哈希。一次性上传不参与去重。

Unfinished sessions expire after 24 hours without a successful part upload. Keep a bucket rule to abort incomplete multipart uploads after seven days as a fallback. Upgrade web and cleanup instances together.

连续 24 小时未成功上传分片，会话即过期。建议保留桶中 7 天后中止未完成分片上传的生命周期规则，防止残留。请同步升级 Web 和清理实例。
