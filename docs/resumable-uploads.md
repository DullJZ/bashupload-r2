# Go browser resumable uploads / Go 网页断点续传

Only the Go service (including Docker and Kubernetes) supports this feature. Use HTTPS or localhost with Web Crypto and IndexedDB. When `/api/config` advertises `resumable`, the browser uploads files larger than 32 MiB in sequential 8 MiB parts. Pause or resume in the page; after a refresh, select the original file in the same browser on the same origin. The browser checks part hashes before resuming. Smaller files and text keep using the regular endpoint.

仅 Go 服务（含 Docker 和 Kubernetes）支持续传。请使用支持 Web Crypto 和 IndexedDB 的浏览器，通过 HTTPS 或 localhost 访问。`/api/config` 启用 `resumable` 后，大于 32 MiB 的文件按 8 MiB 顺序上传，可暂停或继续。刷新后在同一浏览器、同一站点重新选择原文件，浏览器会校验分片哈希再恢复。其余文件和文本仍走普通上传接口。

## Configuration / 配置

- Go: Set `ENABLE_RESUMABLE=true` (default `false`) and `REDIS_URL`. Use the same durable standalone Redis database and `RESUMABLE_REDIS_PREFIX` (default `bashupload:resumable`) across all replicas. Do not reuse or nest this prefix with `DEDUP_REDIS_PREFIX` and `STATS_REDIS_PREFIX`.
- Compose: The bundled Redis uses AOF and a named volume. Resuming is on by default; set `ENABLE_RESUMABLE=false` to opt out.
- Kubernetes: Set `resumable.enabled=true`, `redis.url` and optionally `resumable.redisPrefix` in Helm. In the all-in-one manifest, set `REDIS_URL` in the Secret and the switch and prefix in the ConfigMap.

Go 默认关闭续传。启用时设置 `ENABLE_RESUMABLE=true` 和 `REDIS_URL`。所有副本共用持久化的单机 Redis 数据库和 `RESUMABLE_REDIS_PREFIX`（默认 `bashupload:resumable`），不能与去重、统计前缀相同或嵌套。Compose 内置 Redis（AOF 和命名卷），默认开启续传，可显式设为 `false` 关闭。Helm 设置 `resumable.enabled=true` 和 `redis.url`，可用 `resumable.redisPrefix` 自定义前缀；一体化清单在 Secret 中配置连接地址，在 ConfigMap 中配置开关和前缀。

## Storage and cleanup / 存储与清理

With `ENABLE_DEDUP=true`, completing a resumable upload with an expiration requires one extra streaming read of the assembled object to compute its full SHA-256. Part hashes cannot replace this digest. One-time uploads are never deduplicated.

开启去重后，带有效期的续传在合并后会额外流式读取一次完整对象，计算整个文件的 SHA-256；分片哈希不能代替完整哈希。一次性上传不参与去重。

Unfinished sessions expire after 24 hours without a successful part upload. Keep a bucket rule to abort incomplete multipart uploads after seven days as a fallback. Upgrade web and cleanup instances together.

连续 24 小时未成功上传分片，会话即过期。建议保留桶中 7 天后中止未完成分片上传的生命周期规则，防止残留。请同步升级 Web 和清理实例。
