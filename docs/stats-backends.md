# Go transfer statistics archive

The Go service records transfers in Redis and archives completed UTC days to a single S3/R2 object. The Cloudflare Worker does not implement this endpoint. Use the same settings, Redis database and bucket on every web and cleanup instance.

| Variable | Default | Meaning |
| --- | --- | --- |
| `STATS_ENABLED` | `true` with Redis | Without `REDIS_URL` the default is off. Explicit `true` requires `REDIS_URL`. |
| `STATS_REDIS_RETENTION_HOURS` | `72` | Hours after the end of the UTC day; only confirmed days expire. |
| `STATS_FLUSH_INTERVAL_SECONDS` | `30` | In-memory counter flush interval in seconds. |
| `STATS_META_KEY` | `meta.json` | Bucket-root filename matching `^meta[A-Za-z0-9._-]{0,100}[.]json$`; no paths. |
| `STATS_ARCHIVE_TIME` | `00:10` | Daily UTC archive time (HH:MM). |
| `STATS_ARCHIVE_RETRY_SECONDS` | `900` | Retry interval in seconds after archive failure. |
| `STATS_HISTORY_DAYS` | `367` | Archive window, 366–3660 days. |
| `STATS_CACHE_TTL_SECONDS` | `3600` | Statistics cache lifetime in seconds. |
| `STATS_REFRESH_INTERVAL_SECONDS` | `3600` | Statistics refresh interval in seconds. |

## Safe rollout and recovery

1. Back up Redis and any existing archive. Check that the selected key is not already in use for unrelated data. Exclude it from **all** bucket lifecycle rules and direct public access. Verify that the S3 provider enforces both `If-None-Match` on creation and `If-Match` on updates.
2. Upgrade with `STATS_ENABLED=false` (`stats.enabled=false` in Helm). Wait for **all** old web and cleanup processes to exit. Verify that the new versions protect the archive from file downloads and expiration cleanup before enabling statistics. Keep the key stable across deployments.
3. Run `bashupload cleanup --loop` or use the built-in cleanup loop. It catches up at startup and imports at most 367 days from Redis on the first run, even if a larger history window is configured. Check cleanup logs and `GET /api/stats?days=all`. Monitor Redis memory if archival falls behind.
4. Back up both stores regularly. Once Redis counters expire, Redis alone cannot rebuild earlier history. Do not delete the archive to force a refresh.

## Redis layout

Statistics use daily Redis hashes and retry receipts:

```text
<STATS_REDIS_PREFIX>:daily:<YYYY-MM-DD>
<STATS_REDIS_PREFIX>:receipts:<YYYY-MM-DD>
<STATS_REDIS_PREFIX>:pending-days
<STATS_REDIS_PREFIX>:archived-through
```

`STATS_REDIS_PREFIX` defaults to `bashupload:stats`. A shared Redis instance may also hold Redis-only dedup metadata under `DEDUP_REDIS_PREFIX` (default `bashupload:dedup`); resumable uploads use `RESUMABLE_REDIS_PREFIX` (default `bashupload:resumable`). Keep all three prefixes distinct and stable for the lifetime of the deployment.

Each daily hash contains:

- `uploadCount`, `uploadBytes`
- `downloadCount`, `downloadBytes`
- `partialDownloadCount`, `partialDownloadBytes`

Redis batch receipts make retries idempotent. Daily hashes and receipts have no expiration while archival is unconfirmed. Only after confirmation is their expiration set relative to **the end of the UTC day**, not the time of the write or confirmation. For example, with the default 72 hours, a September 1 counter expires at September 5 00:00 UTC if confirmed by then.

## API

`GET /api/stats?days=N` accepts 1–366 (default 30) or `days=all` for lifetime totals with a trend limited to the retained history. The API reads cached archive data, never live Redis counters. A `200` response contains daily counts and bytes plus totals through at most yesterday UTC; today's transfers are excluded. `204 No Content` means the first archive is pending. `404 Not Found` means statistics are disabled.

## Accounting semantics

- An upload is counted only after the service has stored the payload and produced a usable download link. Failed Redis-authoritative alias publication is not counted.
- A complete download increments `downloadCount` only when the stream finishes without a read error and the actual bytes equal the expected object length. Downloads are assigned to the UTC day on which the stream completes.
- A stream that ends early or returns a read/client disconnect error records the bytes already sent as `partialDownloadBytes` and increments `partialDownloadCount`, including failures before the first payload byte.
- HTTP Range is not a separate statistics category in the current Go download path; `partialDownload*` describes interrupted transfers.
- Transfer handlers aggregate counters by UTC day without waiting for Redis. Failed Redis writes retain the batch in memory and retry with idempotent receipt tracking.
- Graceful shutdown is strictly ordered: the HTTP server stops accepting connections and waits up to 30s for in-flight handlers, then waits up to a further 15s for handlers that outlived that deadline, and only then are the statistics drained (30s). Draining earlier would discard counters from a transfer that completes during the shutdown window. The three phases total 75s, so a Pod needs a termination grace period of at least 75s to avoid `SIGKILL` truncating the drain.
- If Redis remains unavailable past the drain deadline or the process crashes, unflushed in-memory counters are lost; file transfers still fail open.

When `ENABLE_DEDUP=true`, Redis startup remains fail-fast and Redis-only dedup remains authoritative: deduplication stores only opaque `b/<48hex>` blobs, alias/hash/reference/expiration/GC metadata stays under the dedup prefix, and recovery uses `reconcile --dry-run|--apply`, never `reindex`.
