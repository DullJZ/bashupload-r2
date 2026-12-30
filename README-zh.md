# BashUpload-R2

[English](README.md) | 中文

基于 Cloudflare Workers 和 Cloudflare R2 对象存储构建，适合命令行和浏览器的简单文件上传服务。

[![Deploy to Cloudflare](https://deploy.workers.cloudflare.com/button)](https://deploy.workers.cloudflare.com/?url=https://github.com/DullJZ/bashupload-r2)

直接使用：[bashupload.app](https://bashupload.app)

感谢 [bashupload.com](https://bashupload.com) 及其作者 [@mrcrypster](https://github.com/mrcrypster) 提供的灵感。

## 快速开始

```sh
# 上传文件并返回普通链接
curl bashupload.app -T file.txt

# 上传文本内容（保存为 .txt 文件）
curl bashupload.app -d "你的长文本内容"

# 上传并返回短链接
curl bashupload.app/short -T file.txt

# 上传并设置有效期（86400秒=24小时，允许多次下载）
curl -H "X-Expiration-Seconds: 86400" bashupload.app -T file.txt
```

使用命令行别名快速设置

```sh
alias bashupload='curl bashupload.app -T'
alias bashuploadtext='curl bashupload.app -d'
alias bashuploadshort='curl bashupload.app/short -T'
alias bashuploadexpire='curl -H "X-Expiration-Seconds: 3600" bashupload.app -T'
bashupload file.txt            # 返回普通链接
bashuploadtext "你的文本内容"   # 上传文本内容
bashuploadshort file.txt       # 返回短链接
bashuploadexpire file.txt      # 返回1小时有效期链接
```

要使别名永久生效，请将其添加到你的 shell 配置文件中。

```sh
echo "alias bashupload='curl bashupload.app -T'" >> ~/.bashrc
echo "alias bashuploadtext='curl bashupload.app -d'" >> ~/.bashrc
echo "alias bashuploadshort='curl bashupload.app/short -T'" >> ~/.bashrc
echo "alias bashuploadexpire='curl -H \"X-Expiration-Seconds: 3600\" bashupload.app -T'" >> ~/.bashrc
source ~/.bashrc
```

## 浏览器上传

- 拖拽文件或点击选择文件
- 设置文件的有效期
- 直接下载链接
- 无需注册

## 特性

- 简单的命令行接口
- 快速文本分享
- 浏览器拖拽上传
- 无需注册
- 直接下载链接
- 隐私保护：文件在下载后自动删除
- 安全的文件存储，仅限一次下载
- 支持自定义有效期：可设置文件有效期，在指定时间内允许多次下载
- 支持最大 5GB 的文件（自部署可调整）
- 支持自部署设置密码
- 单 IP 上传限流（默认每分钟 10 次），防止滥用
- Go/Docker/Kubernetes 部署可用 Redis 对带有效期上传做 SHA-256 内容去重

**隐私注意：** 为了您的隐私和安全，文件在下载后会立即从我们的服务器上删除。每个文件**默认只能下载一次**，**除非您设置了有效期**。设置有效期后，文件可以在有效期内多次下载。下载后请务必将文件保存在本地，因为链接在首次下载后（一次性下载）或过期后（有效期下载）将不再有效。


## Cloudflare Worker 网页断点续传

大于 32 MiB 的文件按 8 MiB 分片上传，支持暂停、继续、取消和刷新后重选原文件恢复。部署时同步更新 `wrangler.toml` 的 `UPLOAD_SESSIONS` Durable Object 绑定和 `v1-upload-sessions` 迁移，使用 R2 存储分片，不需要 Redis。详见[配置与清理说明](docs/resumable-uploads.md)。

## Go 网页断点续传

大于 32 MiB 的文件可在浏览器中暂停、继续，刷新后重新选择原文件即可恢复。Go 默认 `ENABLE_RESUMABLE=false`，启用时设为 `true` 并配置 `REDIS_URL`。Compose 内置 Redis，默认开启续传。`RESUMABLE_REDIS_PREFIX` 默认为 `bashupload:resumable`。

开启去重后，带有效期的续传会额外流式读取一次合并后的对象，计算完整文件的 SHA-256；一次性上传不参与去重。详见[配置与清理说明](docs/resumable-uploads.md)。

## Go 传输统计

配置 `REDIS_URL` 后 Go 传输统计默认开启，可用 `STATS_ENABLED=false` 关闭。`GET /api/stats?days=N` 读取 S3/R2 归档缓存，不直接查询 Redis。`N` 为 1–366，默认 30；`days=all` 返回永久累计值和保留期内的每日趋势。数据最晚到 UTC 昨日，不含今天；等待首次归档时返回 `204`，关闭统计时返回 `404`。

`cleanup --loop` 或内置清理循环在启动时补归档，首次最多导入 367 天。默认每天 UTC 00:10 更新桶根目录的 `meta.json`，保留 367 天历史。Redis 日统计仅在归档确认后设置过期时间，从对应 UTC 日末起算 72 小时；未确认的数据保留。

**升级前**备份 Redis 与归档对象，确认 S3 支持 `If-Match` 和 `If-None-Match` 条件写入，并将归档对象排除在所有生命周期规则之外。先关闭统计，升级所有 Web 与清理实例，确认旧版本已退出且归档对象不会被下载或清理，再开启统计。 [归档配置与计数规则](docs/stats-backends.md)

## Go 有效期上传去重

该协议只存在于 Go/Docker/Kubernetes 部署。Cloudflare Worker 不实现内容哈希去重。

Go 部署可对带 `X-Expiration-Seconds` 的上传进行内容去重。需要设置 `ENABLE_DEDUP=true`、至少 32 字节且长期稳定的随机 `DEDUP_SECRET`，并保证所有 Web 与 cleanup 实例使用相同的 `REDIS_URL` 和 `DEDUP_REDIS_PREFIX`。Redis 是 alias、内容哈希、引用、有效期、锁、reader lease 和 GC 元数据的权威存储；R2 保存不透明且不可变的 `b/<48hex>` 文件 Blob，key 不包含 logical ID 或 generation 路径段。Blob 对象可以保留普通 upload/expiration metadata，但 hash、logical ID 和 alias metadata 只存于 Redis。每个普通（非续传）去重请求只对自己的随机 `b/` key 做一次直接 SDK 上传尝试；大文件时 AWS SDK 可能在这次上传内部使用 multipart，因此不能承诺只有一次 S3 `PutObject` 调用。不会创建 `t/` 临时对象、S3 `COPY` 或 alias 对象。客户端仍会获得并通过独立的 `/a/...` URL 下载；一次性上传不参与去重。客户端可发送 `X-Content-SHA256` 做可选完整性校验；跨域部署必须将其加入 CORS 允许的请求头。浏览器上传不会发送该请求头。


不要让 Cloudflare Worker、其他部署与去重服务共用 R2 bucket。Redis key 前缀和 `DEDUP_SECRET` 属于已存储数据的身份，必须在 bucket 的整个生命周期内保持稳定。

生产环境应运行单个 `bashupload cleanup --loop` 实例。Helm 默认创建独立 cleanup Deployment，并关闭 Web Pod 内置清理。Redis 必须是 durable standalone 部署，启用 AOF、持久卷、定期备份和 `noeviction`；当前多 Key Lua 协议不支持 Redis Cluster。

普通 legacy/非去重对象的到期清理仍会执行 R2 bucket LIST。Redis 索引驱动的去重 alias/blob GC 会避免额外的 R2 alias/blob 元数据操作；删除物理 Blob 时仍会访问 R2。

Redis 协调异常时，新的有效期上传会失败，不会在 Redis 之外创建元数据。已有 `/a/...` 链接依赖 Redis，元数据不可用或无法安全取得 reader lease 时可能暂时返回 503。清理采用 fail-closed，未获得 Redis 授权时不会删除 Blob。灾难恢复必须从 AOF/持久卷或经过验证的备份恢复 Redis；R2 无法重建 alias、哈希、引用或有效期元数据。恢复 Redis 后，先停止 Web 与 cleanup 流量，审阅 `./bashupload reconcile --dry-run` 报告，再运行 `./bashupload reconcile --apply`，确认后才恢复服务。`--apply` 会修复派生索引、隔离 Blob 已消失的记录，并把 Redis 未知的 R2 Blob 记为孤儿候选；它不会删除任何 R2 对象。孤儿候选会在一个 blob grace period 后由 cleanup 删除，期间若重新获得映射、pending 上传或 reader lease 则自动放弃。不要轮换 `DEDUP_SECRET`、清空或更换 `DEDUP_REDIS_PREFIX`，也不要让现有 bucket 指向全新的 Redis 数据库。

## 自部署到Cloudflare

点击上方的 "Deploy to Cloudflare" 按钮，修改配置。

其中，`MAX_UPLOAD_SIZE`单位为字节（默认为 5GB），`MAX_AGE`单位为秒（默认为 1小时），可以根据需要进行调整。

`MAX_AGE_FOR_MULTIDOWNLOAD` 是允许多次下载的最大有效期时间，单位为秒（默认值是86400，即24小时）。用户可以设置不超过此限制的自定义有效期。此限制在服务端强制执行：超过限制的有效期（例如直接通过 `X-Expiration-Seconds` 头设置）会被自动调整为此值，除非 `ALLOW_LIFETIME_OVER_MAX_AGE` 设置为 `true`。

`SHORT_URL_SERVICE` 是短链接服务的 API 端点（默认为 `https://suosuo.de/short`），如果需要，可以将其更改为您自己的短链接服务。仅支持 [MyUrls](https://github.com/CareyWang/MyUrls)。

`PASSWORD` 环境变量为上传、下载必须提供的密码。如果不需要密码保护，可以将其留空。

上传按客户端 IP 限流（默认每 60 秒 10 次，超限请求返回 HTTP 429）。Worker 版本通过 `wrangler.toml` 中的 `[[ratelimits]]` 绑定配置（删除绑定即禁用；需较新的 wrangler，旧版 4.x 需改用等价的 `[[unsafe.bindings]]`、`type = "ratelimit"` 语法）；Docker 版本使用 `UPLOAD_RATE_LIMIT` / `UPLOAD_RATE_LIMIT_WINDOW` 环境变量（`UPLOAD_RATE_LIMIT=0` 禁用），服务直接暴露公网（无反向代理）时需设置 `TRUST_PROXY_HEADERS=false` 防止伪造头绕过限流。

编译部署最后一步可能会出现部署失败的错误，原因是默认使用了配置文件中的 bashupload.app 作为域名。事实上项目已经部署成功，在Worker项目设置中进行域名绑定即可。

## 高级功能

### 自定义有效期

通过使用 `X-Expiration-Seconds` 头部，您可以为上传的文件设置自定义有效期。这允许文件在过期前被多次下载，过期后文件将自动删除。

示例：
```sh
# 设置1小时有效期（文件可多次下载1小时）
curl -H "X-Expiration-Seconds: 3600" bashupload.app -T file.txt

# 设置24小时有效期
curl -H "X-Expiration-Seconds: 86400" bashupload.app -T file.txt

# 设置7天有效期
curl -H "X-Expiration-Seconds: 604800" bashupload.app -T file.txt
```

**重要说明：**
- 不设置有效期时，文件只能下载一次（一次性下载）
- 设置有效期后，文件在有效期内可多次下载
- 最大允许的有效期由 `MAX_AGE_FOR_MULTIDOWNLOAD` 控制（默认：24小时）
- 浏览器上传也通过UI支持设置有效期

### 快速文本分享

您可以快速分享长文本片段、代码、日志或任何文本内容，无需先创建文件。只需使用 `curl -d` 直接上传文本，它将自动保存为 `.txt` 文件。

示例：
```sh
# 分享快速文本片段
curl bashupload.app -d "这是我遇到的错误信息..."

# 分享代码片段
curl bashupload.app -d "$(cat script.sh)"

# 分享命令输出
curl bashupload.app -d "$(ls -la)"

# 设置有效期以便多次查看
curl -H "X-Expiration-Seconds: 3600" bashupload.app -d "今天的会议记录..."

# 结合短链接方便分享
curl bashupload.app/short -d "你的文本内容"
```

### 密码保护

要启用密码保护，请在 Cloudflare Worker 设置中设置 `PASSWORD` 环境变量。当设置 PASSWORD 后，上传和下载都需要在 Authorization 头中提供密码。

使用 curl 的示例：
```sh
# 带密码上传
curl -H "Authorization: yourpassword" bashupload.app -T file.txt

# 带密码下载
curl -H "Authorization: yourpassword" https://bashupload.app/yourfile.txt
```

设置含密码的alias别名：
```sh
echo "alias bashupload='curl -H \"Authorization: yourpassword\" bashupload.app -T'" >> ~/.bashrc
echo "alias bashuploadshort='curl -H \"Authorization: yourpassword\" bashupload.app/short -T'" >> ~/.bashrc
source ~/.bashrc
```
