# BashUpload Golang 版本 - Docker 部署指南

这是 BashUpload 的高性能 Golang 版本，使用 S3 API 访问 Cloudflare R2 或其他 S3 兼容存储，并使用 Redis 协调内容去重与定时清理。

## 📁 目录结构

```
docker/go/
├── main.go                # 主应用程序
├── dedup.go               # Redis/R2 去重、reader lease 与清理协议
├── stats.go               # Redis 传输统计、聚合与重试
├── go.mod                 # Go 模块依赖
├── Dockerfile             # Docker 镜像构建文件（多阶段）
├── docker-compose.yml     # Docker Compose 配置
├── .env.example           # 环境变量配置示例
├── start.sh               # 启动脚本
└── README.md              # 本文档
```

## 快速开始

### 1. 准备对象存储

使用 MinIO、RustFS 或其他 S3 服务时，先创建专用桶，再按下方「自定义 S3」配置，不需要 Cloudflare 账户。

在 Cloudflare 控制台中：

1. 创建 R2 存储桶
2. 生成 R2 API Token
3. 记录 `Account ID`, `Access Key ID`, `Secret Access Key`

### 2. 配置环境变量

```bash
cd docker/go
cp .env.example .env
```

编辑 `.env` 文件：

```env
R2_ACCOUNT_ID=your_account_id
R2_ACCESS_KEY_ID=your_access_key_id
R2_SECRET_ACCESS_KEY=your_secret_access_key
R2_BUCKET_NAME=your_bucket_name
REDIS_URL=redis://redis:6379/0
STATS_REDIS_PREFIX=bashupload:stats
STATS_ENABLED=true
STATS_REDIS_RETENTION_HOURS=72
STATS_FLUSH_INTERVAL_SECONDS=30
STATS_META_KEY=meta.json
STATS_ARCHIVE_TIME=00:10
STATS_ARCHIVE_RETRY_SECONDS=900
STATS_HISTORY_DAYS=367
STATS_CACHE_TTL_SECONDS=3600
STATS_REFRESH_INTERVAL_SECONDS=3600
ENABLE_DEDUP=true
DEDUP_SECRET=<至少 32 字节的随机值>
```

可用 `openssl rand -hex 32` 生成 `DEDUP_SECRET`。所有 Web 与 cleanup 实例必须使用相同且长期稳定的 Secret、Redis URL 和去重前缀。

Docker Compose 会启动启用 AOF、持久化卷和 `noeviction` 的 standalone Redis，以及独立的 `bashupload-cleanup` 服务。生产环境还必须定期备份 Redis 并验证恢复流程。启用去重后，Redis 是 alias、内容哈希、引用、有效期和 GC 元数据的权威存储，R2 保存不透明的 `b/<48hex>` 文件 Blob；Blob 可以带普通 upload/expiration metadata，但 hash、logical ID 和 alias metadata 只存于 Redis。客户端仍使用 `/a/...` 下载 URL。Cloudflare Worker 不实现该协议，也不得与启用去重的 Go 实例共用同一个 R2 存储桶。

### 3. 启动服务

```bash

# 直接使用 docker-compose
docker-compose up -d

# 查看日志
docker-compose logs -f
```

服务将在 `http://localhost:3000` 上运行。

### 4. 测试服务

```bash
# 测试文件上传
curl http://localhost:3000 -T test.txt

# 测试带过期时间的上传
curl -H "X-Expiration-Seconds: 3600" http://localhost:3000 -T test.txt

# 测试短链接上传
curl http://localhost:3000/short -T test.txt
```

## 技术特性

### 核心优势

1. **原生并发**: 使用 Goroutines 实现高效并发处理
2. **低内存占用**: 静态编译的二进制文件，无运行时依赖
3. **快速启动**: 毫秒级启动时间
4. **高性能**: 原生性能，无解释器开销
5. **小镜像**: 多阶段构建，最终镜像仅 ~20MB

### 实现细节

- **S3 客户端**: 使用 AWS SDK for Go v1
- **MIME 检测**: gabriel-vasile/mimetype 库
- **流式处理**: 直接流式传输文件，不占用内存
- **异步删除**: 使用 Goroutine 异步删除一次性文件
- **独立清理**: Compose 由单独的 `bashupload-cleanup` 容器运行 `cleanup --loop`
- **并发清理**: 普通 legacy/非去重对象仍通过 R2 bucket LIST 扫描并使用有界 worker pool；去重 alias/blob GC 使用 Redis 索引，避免额外的 R2 alias/blob 元数据操作

### 安全特性

- **非 root 用户**: 容器内使用专用用户运行
- **静态编译**: 无动态链接库依赖
- **最小镜像**: 基于 Alpine Linux
- **健康检查**: 内置健康检查端点

## 配置说明

### 自定义 S3

以下配置可替代全部 `R2_*` 变量：

```dotenv
S3_ENDPOINT=http://minio:9000
S3_REGION=us-east-1
S3_FORCE_PATH_STYLE=true
S3_BUCKET_NAME=bashupload
S3_ACCESS_KEY_ID=your_access_key_id
S3_SECRET_ACCESS_KEY=your_secret_access_key
```

- `S3_ENDPOINT` 是服务 API 地址，不含桶名、凭据、查询参数或片段。生产环境请用 HTTPS。容器内的 `localhost` 指容器自身，应使用可达的服务名。Compose 不会自动创建 MinIO 或存储桶。
- 自定义地址默认签名区域为 `us-east-1`，使用 AWS S3 时请填写实际区域及对应的区域端点。`S3_FORCE_PATH_STYLE` 默认 `false`；没有桶名子域名解析时设为 `true`。
- `S3_BUCKET_NAME` 优先于 `R2_BUCKET_NAME`。S3 密钥必须成对提供；临时凭据可附加 `S3_SESSION_TOKEN`，过期后需更新并重启。三项全部未设置时，沿用 `R2_ACCESS_KEY_ID` 和 `R2_SECRET_ACCESS_KEY`。
- Web、cleanup 和 reconcile 必须指向相同的专用桶。清理会扫描桶中对象，不要与其他应用共用。切换桶不会迁移文件；不要把原桶的 Redis 去重索引或续传会话直接用于空桶。

### Cloudflare R2（原有配置）

不设置 `S3_ENDPOINT` 时，根据 `R2_ACCOUNT_ID` 生成原有 Cloudflare 地址，区域默认 `auto`。

- `R2_ACCOUNT_ID`: Cloudflare 账户 ID
- `R2_ACCESS_KEY_ID`: R2 API Token 的 Access Key
- `R2_SECRET_ACCESS_KEY`: R2 API Token 的 Secret Key
- `R2_BUCKET_NAME`: R2 存储桶名称

### 可选配置

- `MAX_UPLOAD_SIZE`: 最大上传大小（字节），默认 5GB
- `MAX_AGE`: 文件最大保存时间（秒），默认 3600（1小时）
- `MAX_AGE_FOR_MULTIDOWNLOAD`: 多次下载模式下的最大保存时间（秒），默认 86400（24小时）。服务端强制执行，超过限制的有效期会被自动调整为此值（除非启用 `ALLOW_LIFETIME_OVER_MAX_AGE`）
- `ENABLE_SHORT_URL`: 是否启用短链接，默认 `false`
- `ALLOW_LIFETIME_OVER_MAX_AGE`: 是否允许超过 MAX_AGE 的过期时间，默认 `false`
- `PASSWORD`: 上传密码保护（可选）
- `SHORT_URL_SERVICE`: 短链接服务地址，默认 `https://suosuo.de/short`
- `PORT`: 服务端口，默认 3000
- `UPLOAD_RATE_LIMIT`: 单 IP 每窗口最大上传次数，`0` 禁用，默认 10
- `UPLOAD_RATE_LIMIT_WINDOW`: 上传限流窗口时长（秒），默认 60
- `TRUST_PROXY_HEADERS`: 是否信任 `X-Real-IP`/`X-Forwarded-For` 识别客户端 IP，默认 `true`；服务直接暴露公网（无反向代理）时设为 `false`，防止伪造头绕过限流
- `REDIS_URL`: 续传、统计和去重共享的 Redis 连接地址；统计使用 `STATS_REDIS_PREFIX`，Redis-only 去重使用 `DEDUP_REDIS_PREFIX`
- `STATS_ENABLED`: 启用统计，需配置 `REDIS_URL`，默认 `true`
- `STATS_REDIS_RETENTION_HOURS`: 从 UTC 日末起算的 Redis 保留小时数，仅归档确认后设置 TTL，默认 `72`
- `STATS_FLUSH_INTERVAL_SECONDS`: 进程内计数刷入 Redis 的间隔（秒），默认 `30`
- `STATS_META_KEY`: 桶根目录以 `meta` 开头的安全 `.json` 文件名，不允许路径，默认 `meta.json`
- `STATS_ARCHIVE_TIME`: 每日归档时间（UTC，HH:MM），默认 `00:10`
- `STATS_ARCHIVE_RETRY_SECONDS`: 归档失败重试间隔（秒），默认 `900`
- `STATS_HISTORY_DAYS`: 归档保留天数（366–3660），默认 `367`
- `STATS_CACHE_TTL_SECONDS`: 统计缓存有效期（秒），默认 `3600`
- `STATS_REFRESH_INTERVAL_SECONDS`: 统计刷新间隔（秒），默认 `3600`
- `STATS_REDIS_PREFIX`: 传输统计键前缀，默认 `bashupload:stats`；必须与 dedup 前缀隔离且长期稳定
- `ENABLE_RESUMABLE`: 网页断点续传，默认 `false`；Compose 内置 Redis，默认 `true`。启用时必须配置 `REDIS_URL`
- `RESUMABLE_REDIS_PREFIX`: 续传会话前缀，默认 `bashupload:resumable`，所有副本一致且与统计、去重前缀不能相同或嵌套
- `ENABLE_DEDUP`: 是否对带有效期的上传启用内容去重，默认 `false`
- `DEDUP_SECRET`: 至少 32 字节且长期稳定的随机私钥；启用去重时必须设置
- `DEDUP_REDIS_PREFIX`: 去重 Redis 键前缀，默认 `bashupload:dedup`；必须按 R2 bucket/环境隔离且长期稳定
- `DEDUP_LOCK_TTL_SECONDS`: 写入/清理锁 TTL，默认 30 秒；小于 3 秒的值会回退到默认值
- `DEDUP_LOCK_WAIT_SECONDS`: 获取去重锁的最长等待，默认 10 秒
- `DEDUP_BLOB_GRACE_SECONDS`: 最后一个 alias 到期后 Blob 的额外保护时间，默认 900 秒
- `CLEANUP_INTERVAL_SECONDS`: 独立清理循环间隔，默认 300 秒
- `CLEANUP_BATCH_SIZE`: 每轮 alias 和 Blob GC 的最大处理数，默认 100
- `CLEANUP_CONCURRENCY`: 普通对象清理 worker 数，默认 8

## 网页断点续传

大于 32 MiB 的文件按 8 MiB 分片上传。刷新后在同一浏览器、同一站点重新选择原文件即可继续。开启去重后，带有效期的续传会额外流式读取一次合并后的对象，计算完整文件的 SHA-256；一次性上传不参与去重。详见[续传配置与清理](../../docs/resumable-uploads.md)。

## 内容去重与清理

去重仅适用于带有效期的上传。服务端流式计算 SHA-256，并使用 `DEDUP_SECRET` 做 HMAC 派生。相同内容共享不可变、随机且不透明的 `b/<48hex>` Blob；该 key 不包含 logical ID 或 generation 路径段。Redis 为每次上传保存独立 alias 元数据，客户端继续获得 `/a/...` URL，因此有效期和 Content-Type 相互独立。Blob 可以保留普通的 upload/expiration metadata，但 hash、logical ID 和 alias metadata 只存于 Redis。每个普通（非续传）去重请求只对自己的随机 `b/` key 做一次直接 SDK 上传尝试；对于大文件，AWS SDK 可以在这次上传内部使用 multipart，因此不保证只有一次 S3 `PutObject` API 调用。不会创建 `t/` 临时对象、S3 `COPY` 或 alias 对象。`X-Content-SHA256` 是可选完整性校验，不是去重前提；跨域客户端使用该请求头时，CORS 必须允许 `X-Content-SHA256`。启用去重时应用镜像启动必须 PING Redis，连接或认证失败应 fail-fast；Helm/Compose 的配置校验不能替代连通性检查。

Redis 使用 token 校验的分布式锁串行化同一内容的发布，以 alias/hash/ref/expiry/active-generation/GC 元数据管理生命周期。下载开始前会注册带 TTL 且持续续租的 reader lease；清理只有在没有有效 alias 引用和活跃 reader 时才能设置 deleting marker，并在摘除 active generation 后删除唯一物理 Blob。新上传会使用新的 generation，因此旧清理任务不能误删新 Blob。

普通 legacy/非去重对象的到期清理仍会对 R2 bucket 执行 LIST。只有去重 alias/blob GC 由 Redis 索引驱动，并避免为 alias、引用和 Blob 生命周期执行额外的 R2 元数据操作；实际 Blob 删除仍会访问 R2。

独立清理进程运行：

```bash
./bashupload cleanup --loop
```

`reconcile` 是一次性维护命令，不要和 Web 或常驻 cleanup 同时运行。

Redis 协调失败时，新的有效期上传会失败；已有 `/a/...` 下载在元数据不可用或无法取得 reader lease 时返回 503。Blob 清理为 fail-closed，Redis 错误不会授权 R2 删除。Redis 必须使用 AOF、持久卷、定期备份和 `noeviction`，且当前仅支持 standalone Redis，不支持 Redis Cluster。

灾难恢复必须从 AOF/持久卷或经过验证的备份恢复 Redis。R2 中的 `b/<48hex>` Blob 及其普通 upload/expiration metadata 不能重建 Redis 中的 alias、哈希和引用状态。恢复 Redis 后先停止 Web 与 cleanup 流量，先看报告再应用：

```bash
./bashupload reconcile --dry-run
./bashupload reconcile --apply
```

先审阅 `--dry-run` 输出：`redisMissingInR2` 或 `aliasesInvalid` 大于零表示权威元数据与 R2 已不一致，应先排查再执行 `--apply`。`--apply` 会修复派生索引，把 Blob 已消失的记录移入 `quarantine-blobs`/`quarantine-aliases` 并从删除队列移出，同时把 Redis 不认识的 R2 Blob 记为孤儿候选（`orphan-blobs`/`orphan-candidates`）。`--apply` 本身不删除任何 R2 对象；孤儿候选由一个 blob grace period 之后的 cleanup 周期删除，期间若该 Blob 重新获得映射、pending 上传或 reader lease 则自动放弃删除。清理时无法解析的队列成员会被移出工作队列并记入 `quarantine-blobs`，避免损坏成员永久阻塞批次。`DEDUP_SECRET` 和 `DEDUP_REDIS_PREFIX` 必须保持稳定；不要让现有 R2 bucket 指向空的 Redis 数据库。

## 传输统计

配置 `REDIS_URL` 后 Go 传输统计默认开启，可用 `STATS_ENABLED=false` 关闭。`GET /api/stats?days=N` 读取 S3/R2 归档缓存，不直接查询 Redis。`N` 为 1–366，默认 30；`days=all` 返回永久累计值和保留期内的每日趋势。数据最晚到 UTC 昨日，不含今天；等待首次归档时返回 `204`，关闭统计时返回 `404`。

`cleanup --loop` 或内置清理循环在启动时补归档，首次最多导入 367 天。默认每天 UTC 00:10 更新桶根目录的 `meta.json`，保留 367 天历史。Redis 日统计仅在归档确认后设置过期时间，从对应 UTC 日末起算 72 小时；未确认的数据保留。

**升级前**备份 Redis 与归档对象，确认 S3 支持 `If-Match` 和 `If-None-Match` 条件写入，并将归档对象排除在所有生命周期规则之外。先关闭统计，升级所有 Web 与清理实例，确认旧版本已退出且归档对象不会被下载或清理，再开启统计。 [详细说明](../../docs/stats-backends.md)

上传仅在服务已生成可用下载链接后计数；下载按传输完成
时刻归入 UTC 日期。中断下载表示响应传输过程中读取失败或客户端断开，包括首
字节前中断，实际已发送的字节会计入 `partialDownloadBytes`。统计按 UTC 日在
内存中聚合，Redis 写入使用幂等批次 receipt，失败后保留并重试；正常关停会先停止
HTTP 流量，最多等 30 秒在途请求、再等 15 秒超出关停期限的请求，最后用 30 秒排空已接收
统计（合计 75 秒，Kubernetes 宽限期须不低于 75 秒，避免 SIGKILL 截断排空）。Redis 长期不可用超过关停时限或进程崩溃时，
尚未刷新的内存统计仍可能丢失，但不会让已经成功的上传或下载失败。Redis-only 去重的既有 fail-closed 契约保持不变。

```bash
curl 'http://localhost:3000/api/stats?days=30'
```


### 资源限制

在 `docker-compose.yml` 中已配置资源限制：

```yaml
deploy:
  resources:
    limits:
      cpus: '2'
      memory: 512M
    reservations:
      cpus: '0.5'
      memory: 128M
```

### 并发优化

Go 运行时会自动使用所有可用 CPU 核心。如需限制：

```yaml
environment:
  - GOMAXPROCS=4  # 限制使用 4 个 CPU 核心
```

### 内存优化

Go 的垃圾回收器会自动管理内存。如需调整：

```yaml
environment:
  - GOGC=100  # GC 触发阈值（默认 100）
```

## 生产部署

### 1. 使用 Nginx 反向代理

```nginx
upstream bashupload {
    server localhost:3000;
    keepalive 32;
}

server {
    listen 80;
    server_name bashupload.example.com;

    client_max_body_size 5G;
    client_body_timeout 300s;

    location / {
        proxy_pass http://bashupload;
        proxy_http_version 1.1;
        proxy_set_header Connection "";
        proxy_set_header Host $host;
        proxy_set_header X-Real-IP $remote_addr;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_set_header X-Forwarded-Proto $scheme;

        proxy_read_timeout 300s;
        proxy_send_timeout 300s;
    }
}
```

### 2. HTTPS 配置

```bash
certbot --nginx -d bashupload.example.com
```

### 3. 负载均衡

运行多个实例：

```yaml
services:
  bashupload-go-1:
    <<: *bashupload-template
    ports:
      - "3001:3000"

  bashupload-go-2:
    <<: *bashupload-template
    ports:
      - "3002:3000"
```

配置 Nginx 负载均衡：

```nginx
upstream bashupload {
    least_conn;
    server localhost:3001;
    server localhost:3002;
    keepalive 64;
}
```

## 本地开发

### 不使用 Docker

```bash
# 安装依赖
go mod download

# 配置环境变量
export R2_ACCOUNT_ID=your_account_id
export R2_ACCESS_KEY_ID=your_access_key_id
export R2_SECRET_ACCESS_KEY=your_secret_access_key
export R2_BUCKET_NAME=your_bucket_name

# 运行
go run .

# 编译
go build -o bashupload .
./bashupload
```

### 热重载开发

```bash
# 安装 air
go install github.com/cosmtrek/air@latest

# 运行
air
```

## 构建与部署

### 手动构建

```bash
# 构建 Docker 镜像
docker build -t bashupload-go:latest -f Dockerfile ../..

# 运行容器
docker run -d \
  --name bashupload-go \
  -p 3000:3000 \
  --env-file .env \
  bashupload-go:latest
```

### 交叉编译

```bash
# Linux AMD64
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o bashupload-linux-amd64 .

# Linux ARM64
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o bashupload-linux-arm64 .

# macOS
CGO_ENABLED=0 GOOS=darwin GOARCH=amd64 go build -o bashupload-darwin-amd64 .

# Windows
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -o bashupload-windows-amd64.exe .
```

## 监控与日志

### Prometheus / Grafana

Web 和 `cleanup --loop` 可通过 `METRICS_ADDR` 启用独立的 `/metrics`，默认关闭。进程内计数器重启后归零，不依赖 `STATS_ENABLED`；抓取不访问 Redis 或对象存储。接口没有鉴权，不要通过公网、Nginx 或 hostPort 发布。已配置存储环境变量时，在 `docker/go` 下运行：

```sh
METRICS_ADDR=127.0.0.1:9090 go run .
# 在另一终端执行 / In another terminal:
curl -fsS http://127.0.0.1:9090/metrics
```

K8s 同时更新 Web 和 cleanup 至 `0.2.2` 或更高版本。按 [Chart 说明](../../charts/bashupload/README.md) 显式开启指标和入站隔离，由[集中 Alloy](../../docs/metrics/README.md) 每 30 秒抓取。两个进程若在同一主机网络运行，必须用不同端口。

- `bashupload_http_requests_total{route,status_class}`、`bashupload_http_inflight`、`bashupload_http_request_duration_seconds`：只计 Go 处理的请求，不含 Nginx 直接拒绝的请求。`bashupload_rate_limited_total` 计 HTTP 429。
- `bashupload_uploads_total{mode}`：成功发布的 regular、dedup、resumable 上传。`bashupload_dedup_total{result}` 区分 hit/miss。`bashupload_uploaded_bytes_total` 是逻辑文件字节数，不是 S3 实际写入量。
- `bashupload_downloads_total{result}`：只有流复制无错误且字节数与预期一致才计 complete，其他为 partial。`bashupload_downloaded_bytes_total` 包含部分下载实际写出的字节。未进入复制阶段的 404 等看 HTTP 指标。
- `bashupload_s3_operations_total{operation,result}`、`bashupload_s3_retries_total`、`bashupload_s3_operation_duration_seconds`：按 SDK 操作计量，含重试耗时，不包含 GetObject 返回后的流式读取。
- `bashupload_cleanup_runs_total{result}`、`bashupload_cleanup_duration_seconds` 和 `bashupload_cleanup_last_success_timestamp_seconds`：按过期清理及 GC 周期计量：`success`、`partial`（对象处理失败）或 `error`（周期失败或取消）。仅完全成功更新时间戳；`bashupload_cleanup_object_errors_total{operation}` 统计对象级失败，不含单独的续传会话清理和统计归档。首次成功前时间戳为 0，独立清理部署只查 `role="cleanup"`。

Grafana Explore 示例（上传速率、下载结果、存储异常、清理距今秒数）：

```promql
sum by (mode) (rate(bashupload_uploads_total{job="bashupload",role="web"}[5m]))
sum by (result) (increase(bashupload_downloads_total{job="bashupload"}[15m]))
sum by (node,operation,result) (increase(bashupload_s3_operations_total{job="bashupload",result!~"success|not_found"}[5m]))
time() - bashupload_cleanup_last_success_timestamp_seconds{job="bashupload",role="cleanup"}
```

按 8 个路由、5 个 HTTP 状态类别、约 12 种 S3 操作和每个直方图 11 条时序估算，4 个 Web + 1 个 cleanup 预留约 2,000 条新增时序。实际用量以 `count({job="bashupload"})` 及 Grafana Cloud 用量页为准。

### 查看日志

```bash
# 实时日志
docker-compose logs -f bashupload-go

# 最近 100 行
docker-compose logs --tail=100 bashupload-go
```

### 容器状态

```bash
# 查看状态
docker-compose ps

# 查看资源使用
docker stats bashupload-go

# 健康检查
docker inspect bashupload-go | grep -A 10 Health
```

### 性能分析

Go 内置 pprof 性能分析工具。添加到 main.go：

```go
import _ "net/http/pprof"

func main() {
    go func() {
        log.Println(http.ListenAndServe("localhost:6060", nil))
    }()
    // ... 其他代码
}
```

访问 http://localhost:6060/debug/pprof/

## 故障排查

### 无法连接到 R2

检查：
```bash
# 测试网络连接
docker exec bashupload-go wget -O- https://${R2_ACCOUNT_ID}.r2.cloudflarestorage.com

# 查看详细日志
docker-compose logs bashupload-go | grep -i error
```

### 内存不足

调整资源限制：
```yaml
deploy:
  resources:
    limits:
      memory: 1G  # 增加内存限制
```

### 并发问题

查看 goroutine 数量：
```bash
# 启用 pprof
curl http://localhost:6060/debug/pprof/goroutine?debug=1
```

## 性能基准测试

### 上传测试

```bash
# 单文件上传
time curl http://localhost:3000 -T largefile.bin

# 并发上传测试
seq 1 100 | xargs -P 10 -I {} curl http://localhost:3000 -T test.txt
```

### 下载测试

```bash
# 使用 ab (Apache Bench)
ab -n 1000 -c 100 http://localhost:3000/testfile.txt

# 使用 wrk
wrk -t4 -c100 -d30s http://localhost:3000/testfile.txt
```

### 预期性能

在标准配置下（2 CPU, 512MB RAM）：
- **并发上传**: 500+ req/s
- **并发下载**: 1000+ req/s
- **内存占用**: 20-50MB
- **CPU 使用**: 10-30%

## 更新服务

```bash
# 拉取最新代码
git pull

# 重新构建
docker-compose build

# 重启服务（零停机）
docker-compose up -d

# 清理旧镜像
docker image prune -f
```

## 从 Node.js 迁移

### 无缝迁移

1. 常规上传/下载 API 保持兼容，带有效期的下载 URL 继续使用 `/a/...`
2. 启用去重后，去重数据在 R2 仅新增不透明 `b/` 文件 Blob；alias/hash/ref/expiry 元数据只存于 Redis
3. 切换前应部署启用 AOF/PV/备份的 Redis 和独立 cleanup，并保持 `DEDUP_SECRET` 与 `DEDUP_REDIS_PREFIX` 稳定
4. Cloudflare Worker 或其他部署不得共用该去重 R2 存储桶

### 迁移步骤

```bash
# 1. 停止 Node.js 版本
cd docker
docker-compose down

# 2. 启动 Go 版本
cd go
cp ../env .env
docker-compose up -d

# 3. 验证功能
curl http://localhost:3000 -T test.txt
```

## 安全建议

1. **设置密码**: 配置 `PASSWORD` 环境变量
2. **非 root 运行**: 已默认配置
3. **最小权限**: 容器仅暴露必要端口
4. **定期更新**: 保持 Go 版本和依赖最新
5. **日志监控**: 定期检查异常访问

## 对比 Node.js 版本

| 特性 | Go 版本 | Node.js 版本 |
|-----|---------|--------------|
| 内存占用 | 15-30MB | 50-100MB |
| 镜像大小 | ~20MB | ~200MB |
| 启动时间 | <100ms | ~1-2s |
| 并发性能 | ⭐⭐⭐⭐⭐ | ⭐⭐⭐⭐ |
| CPU 效率 | ⭐⭐⭐⭐⭐ | ⭐⭐⭐ |
| 开发体验 | ⭐⭐⭐⭐ | ⭐⭐⭐⭐⭐ |

## 贡献与反馈

如有问题或建议，欢迎提交 Issue 或 PR。

## License

与主项目保持一致
