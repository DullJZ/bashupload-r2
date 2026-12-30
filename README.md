# BashUpload-R2

English | [中文](README-zh.md)

Simple file upload service based on Cloudflare Workers and Cloudflare R2 object storage for the command line and browser.

[![Deploy to Cloudflare](https://deploy.workers.cloudflare.com/button)](https://deploy.workers.cloudflare.com/?url=https://github.com/DullJZ/bashupload-r2)

Directly Use: [bashupload.app](https://bashupload.app)

Thanks to [bashupload.com](https://bashupload.com) and its author [@mrcrypster](https://github.com/mrcrypster) for the inspiration.

## Quick Start

```sh
# Upload file with normal URL
curl bashupload.app -T file.txt

# Upload text content (saved as .txt file)
curl bashupload.app -d "Your long text content here"

# Upload with short URL
curl bashupload.app/short -T file.txt

# Upload with custom expiration time (86400 seconds = 24 hours, allows multiple downloads)
curl -H "X-Expiration-Seconds: 86400" bashupload.app -T file.txt
```

Use `alias` in bash to set quick upload

```sh
alias bashupload='curl bashupload.app -T'
alias bashuploadtext='curl bashupload.app -d'
alias bashuploadshort='curl bashupload.app/short -T'
alias bashuploadexpire='curl -H "X-Expiration-Seconds: 3600" bashupload.app -T'
bashupload file.txt              # Returns normal URL
bashuploadtext "your text here"  # Upload text content
bashuploadshort file.txt         # Returns short URL
bashuploadexpire file.txt        # Returns URL with 1 hour expiration
```

To make the alias persistent, add it to your shell configuration file.

```sh
echo "alias bashupload='curl bashupload.app -T'" >> ~/.bashrc
echo "alias bashuploadtext='curl bashupload.app -d'" >> ~/.bashrc
echo "alias bashuploadshort='curl bashupload.app/short -T'" >> ~/.bashrc
echo "alias bashuploadexpire='curl -H \"X-Expiration-Seconds: 3600\" bashupload.app -T'" >> ~/.bashrc
source ~/.bashrc
```

## Browser Upload

- Drag & drop files or click to select files
- Set custom expiration time for files
- Direct download links
- No registration required

## Features

- Simple command-line interface
- Quick text sharing
- Browser-based drag & drop upload
- No registration required
- Direct download links
- Privacy-focused: Files are automatically deleted after download
- Secure file storage with one-time download
- Custom expiration time support: Set file expiration to allow multiple downloads within specified time
- Supports files up to 5GB in size (self-hosting can adjust this limit)
- Support password setting for self-hosting
- Per-IP upload rate limiting (default: 10 uploads per minute) to prevent abuse
- Go/Docker/Kubernetes deployments can SHA-256-deduplicate expiration uploads with Redis

**Privacy Notice:** For your privacy and security, files are automatically deleted from our servers immediately after they are downloaded. Each file can only be downloaded once, **unless you set an expiration time**. When an expiration time is set, the file can be downloaded multiple times until it expires. Make sure to save the file locally after downloading, as the link will no longer work after the first download (for one-time downloads) or after expiration (for time-limited downloads).

## Cloudflare Worker browser resumable uploads

The browser uploads files larger than 32 MiB in 8 MiB parts. Pause, resume or cancel, or reselect the original file after a refresh. Deploy the `UPLOAD_SESSIONS` Durable Object binding and `v1-upload-sessions` migration in `wrangler.toml` alongside R2. No Redis is needed. [Setup and cleanup](docs/resumable-uploads.md)

## Go browser resumable uploads

For files larger than 32 MiB, pause and resume in the browser or reselect the original file after a refresh. Go defaults to `ENABLE_RESUMABLE=false`; set it to `true` and configure `REDIS_URL` to enable it. Compose enables it with bundled Redis. `RESUMABLE_REDIS_PREFIX` defaults to `bashupload:resumable`.

With dedup enabled, resumable uploads with an expiration require one extra streaming read of the assembled object to compute the full SHA-256. One-time uploads are not deduplicated. [Configuration and cleanup](docs/resumable-uploads.md)

## Go Transfer Statistics

Go transfer statistics are enabled by default with `REDIS_URL`; set `STATS_ENABLED=false` to opt out. `GET /api/stats?days=N` reads cached S3/R2 history, not live Redis counters. Request 1–366 days (default 30) or `days=all` for lifetime totals and trends over the retained window. Results end no later than yesterday UTC. The API returns `204` before the first archive and `404` when disabled.

`cleanup --loop` or the built-in cleanup loop catches up on startup, importing at most 367 days initially. By default it updates `meta.json` daily at 00:10 UTC and keeps 367 days of history. Redis counters expire only after archival is confirmed, with a deadline 72 hours after the corresponding UTC day ends. Unconfirmed data is retained.

**Before upgrading**, back up Redis and the archive, verify S3 supports `If-Match` and `If-None-Match` writes, and exclude the archive from all lifecycle rules. Disable statistics while upgrading every web and cleanup instance. Enable archival only after all older versions have stopped and the archive is protected against downloads and cleanup. [Archive settings and accounting](docs/stats-backends.md)

## Go Expiration Deduplication

This protocol exists only on the Go/Docker/Kubernetes deployment. The Cloudflare Worker does not implement content-hash deduplication.

The Go service can deduplicate uploads that include `X-Expiration-Seconds`. Enable it with `ENABLE_DEDUP=true`, a stable random `DEDUP_SECRET` of at least 32 bytes, and the same `REDIS_URL` and `DEDUP_REDIS_PREFIX` on every web and cleanup instance. Redis is authoritative for alias, content-hash, reference, expiration, lock, reader-lease, and GC metadata. R2 stores opaque immutable `b/<48hex>` file blobs; keys do not contain a logical ID or generation path. Blob objects may retain ordinary upload/expiration metadata, but hash, logical-ID, and alias metadata remain Redis-only. Each non-resumable dedup request makes one direct SDK upload attempt to its random `b/` key; the AWS SDK may use multipart internally for large files, so this is not a promise of one S3 `PutObject` call. No `t/` temporary object, S3 `COPY`, or alias object is created. Clients still receive and download independent `/a/...` URLs, and one-time uploads are not deduplicated. Clients may send `X-Content-SHA256` as an optional integrity check; cross-origin deployments must include it in their CORS allowed request headers. The browser does not send this header.


Do not share the dedup R2 bucket with the Cloudflare Worker or another deployment. The Redis key prefix and `DEDUP_SECRET` are part of the stored-data identity and must remain stable for the lifetime of the bucket.

Run a single `bashupload cleanup --loop` instance. The Helm chart creates this cleanup Deployment by default, while web Pods disable their local cleanup loop. Redis must be a durable standalone deployment with AOF persistence on a persistent volume, regular backups, and a `noeviction` policy. Redis Cluster is not currently supported by the multi-key Lua protocol.

Expiration cleanup for ordinary legacy/non-deduplicated objects still performs an R2 bucket LIST. Redis-indexed dedup alias/blob GC avoids extra R2 alias/blob metadata operations; deleting the physical blob still calls R2.

Redis coordination failures make new expiration uploads fail rather than create metadata outside Redis. Existing `/a/...` links require Redis and can temporarily return 503 when metadata or a safe reader lease is unavailable. Cleanup fails closed and does not delete blobs without Redis authorization. Disaster recovery therefore restores Redis from its AOF/persistent volume or a tested backup; R2 cannot reconstruct alias, hash, reference, or expiration metadata. After restoring Redis, stop web and cleanup traffic, review the `./bashupload reconcile --dry-run` report, and only then run `./bashupload reconcile --apply` before resuming service. `--apply` repairs derived indexes, quarantines records whose blobs are gone, and records R2 blobs Redis does not know about as orphan candidates; it never deletes an R2 object. Orphan candidates are deleted by cleanup one blob grace period later unless they regain a mapping, a pending upload, or a reader lease in the meantime. Do not rotate `DEDUP_SECRET`, rename or empty `DEDUP_REDIS_PREFIX`, or point an existing bucket at a fresh Redis database.

## Self-Hosting to Cloudflare

Click the "Deploy to Cloudflare" button above to modify the configuration.

`MAX_UPLOAD_SIZE` is in bytes (default is 5GB), and `MAX_AGE` is in seconds (default is 1 hour). You can adjust these values as needed.

`MAX_AGE_FOR_MULTIDOWNLOAD` is the maximum expiration time allowed for multiple downloads in seconds (default is 86400, which is 24 hours). Users can set custom expiration times up to this limit. This limit is enforced server-side: expiration times exceeding it (e.g. sent directly via `X-Expiration-Seconds`) are automatically reduced to this value unless `ALLOW_LIFETIME_OVER_MAX_AGE` is `true`.

`SHORT_URL_SERVICE` is the short URL service API endpoint (default is `https://suosuo.de/short`), you can change it to your own short URL service if needed. Only support [MyUrls](https://github.com/CareyWang/MyUrls).

`PASSWORD` environment variable is the password that must be provided for upload and download. If password protection is not needed, it can be left blank.

Uploads are rate-limited per client IP (default: 10 uploads per 60 seconds; requests over the limit receive HTTP 429). The Worker version configures this via the `[[ratelimits]]` binding in `wrangler.toml` (remove the binding to disable; requires a recent wrangler — older 4.x versions need the equivalent `[[unsafe.bindings]]` with `type = "ratelimit"` syntax). The Docker versions use the `UPLOAD_RATE_LIMIT` / `UPLOAD_RATE_LIMIT_WINDOW` environment variables (`UPLOAD_RATE_LIMIT=0` disables), plus `TRUST_PROXY_HEADERS=false` when the service is exposed directly without a reverse proxy.

The final step of deployment may show a deployment failure error because the default configuration uses `bashupload.app` as the domain. In fact, the project has already been deployed successfully. You just need to bind your own domain in the Worker project settings.

## Advanced Features

### Custom Expiration Time

You can set a custom expiration time for uploaded files by using the `X-Expiration-Seconds` header. This allows the file to be downloaded multiple times until it expires, after which it will be automatically deleted.

Example:
```sh
# Set 1-hour expiration (file can be downloaded multiple times for 1 hour)
curl -H "X-Expiration-Seconds: 3600" bashupload.app -T file.txt

# Set 24-hour expiration
curl -H "X-Expiration-Seconds: 86400" bashupload.app -T file.txt

# Set 7-day expiration
curl -H "X-Expiration-Seconds: 604800" bashupload.app -T file.txt
```

**Important Notes:**
- Without expiration time, files can only be downloaded once (one-time download)
- With expiration time, files can be downloaded multiple times until expiration
- The maximum allowed expiration time is controlled by `MAX_AGE_FOR_MULTIDOWNLOAD` (default: 24 hours)
- Browser upload also supports setting expiration times through the UI

### Quick Text Sharing

You can quickly share long text snippets, code, logs, or any text content without creating a file first. Simply use `curl -d` to upload text directly, and it will be saved as a `.txt` file.

Example:
```sh
# Share a quick text snippet
curl bashupload.app -d "Here's the error message I'm getting..."

# Share code snippet
curl bashupload.app -d "$(cat script.sh)"

# Share command output
curl bashupload.app -d "$(ls -la)"

# Share with expiration time for multiple views
curl -H "X-Expiration-Seconds: 3600" bashupload.app -d "Meeting notes for today..."

# Combine with short URL for easier sharing
curl bashupload.app/short -d "Your text content here"
```

### Password Protection

To enable password protection, set the `PASSWORD` environment variable in your Cloudflare Worker settings. When PASSWORD is set, both uploads and downloads will require the password to be provided in the Authorization header.

Example with curl:
```sh
# Upload with password
curl -H "Authorization: yourpassword" bashupload.app -T file.txt

# Download with password
curl -H "Authorization: yourpassword" https://bashupload.app/yourfile.txt -o downloaded.txt
```

Setting aliases with password:
```sh
echo "alias bashupload='curl -H \"Authorization: yourpassword\" bashupload.app -T'" >> ~/.bashrc
echo "alias bashuploadshort='curl -H \"Authorization: yourpassword\" bashupload.app/short -T'" >> ~/.bashrc
source ~/.bashrc
```