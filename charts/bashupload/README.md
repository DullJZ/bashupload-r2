# Bashupload Helm Chart

用于在 Kubernetes 上部署 bashupload 文件上传服务的 Helm Chart。

## 特性

- **DaemonSet 部署**：在每个工作节点上运行 bashupload 实例
- **Nginx Sidecar**：TLS 终止和反向代理（hostPort 80/443）
- **cert-manager 集成**：自动从 Let's Encrypt 获取通配符证书
- **Cloudflare DNS-01**：支持 DNS-01 验证方式
- **Redis 权威元数据**：alias、哈希、引用、有效期、锁、reader lease 和 GC 状态使用外部 standalone Redis
- **独立清理 Deployment**：默认单副本运行 `cleanup --loop`

## 快速开始

### 添加 Helm 仓库

```bash
helm repo add bashupload https://dulljz.github.io/bashupload-r2
helm repo update
```

### 安装

#### 方式一：使用配置文件

```bash
# 创建 values 配置文件
cat > my-values.yaml <<EOF
r2:
  accountId: "your-account-id"
  accessKeyId: "your-access-key"
  secretAccessKey: "your-secret-key"
  bucketName: "bashupload"

redis:
  url: "redis://redis.example.com:6379/0"

dedup:
  enabled: true
  secret: "replace-with-at-least-32-random-bytes"
  redisPrefix: "bashupload:dedup"

tls:
  clusterIssuer:
    email: "your-email@example.com"
    cloudflare:
      apiToken: "your-cloudflare-api-token"
EOF

# 安装
helm install bashupload bashupload/bashupload -f my-values.yaml
```

#### 方式二：使用 --set 参数

不创建配置文件，直接通过命令行参数安装：

```bash
helm install bashupload bashupload/bashupload \
  --set r2.accountId="your-account-id" \
  --set r2.accessKeyId="your-access-key" \
  --set r2.secretAccessKey="your-secret-key" \
  --set r2.bucketName="bashupload" \
  --set dedup.enabled=true \
  --set-string redis.url="redis://redis.example.com:6379/0" \
  --set-string dedup.secret="replace-with-at-least-32-random-bytes" \
  --set tls.clusterIssuer.email="your-email@example.com" \
  --set tls.clusterIssuer.cloudflare.apiToken="your-cloudflare-api-token"
```

### 前置要求

安装 cert-manager，并提前准备启用 AOF、持久卷、定期备份和 `noeviction` 的 standalone Redis：

```bash
kubectl apply -f https://github.com/cert-manager/cert-manager/releases/download/v1.13.0/cert-manager.yaml
```

## 配置项

| 参数 | 描述 | 默认值 |
|------|------|--------|
| `s3.endpoint` | S3 API 地址（不带桶名），留空沿用 R2 | `""` |
| `s3.region` | 签名区域，自定义端点默认 `us-east-1`，R2 默认 `auto` | `""` |
| `s3.forcePathStyle` | MinIO、RustFS 等可设为 `true` | `false` |
| `s3.bucketName` | 专用桶，留空沿用 `r2.bucketName` | `""` |
| `s3.accessKeyId` / `s3.secretAccessKey` | 成对配置，未指定时沿用 R2 密钥 | `""` |
| `s3.sessionToken` | 使用临时 S3 凭据时配套提供 | `""` |
| `r2.accountId` | Cloudflare R2 账户 ID | `""` |
| `r2.accessKeyId` | R2 Access Key ID | `""` |
| `r2.secretAccessKey` | R2 Secret Access Key | `""` |
| `r2.bucketName` | R2 存储桶名称 | `"bashupload"` |
| `redis.url` | 权威去重元数据使用的外部 Redis URL；启用统计、dedup 或续传时必填且必须以 `redis://` 或 `rediss://` 开头 | `""` |
| `stats.enabled` | 默认随 `redis.url` 自动启用，显式 `true` 需配置 Redis | `null` |
| `stats.redisRetentionHours` | 从 UTC 日末起算的 Redis 保留小时数，仅归档确认后设置 TTL | `72` |
| `stats.flushIntervalSeconds` | 进程内计数刷入 Redis 的间隔（秒） | `30` |
| `stats.metaKey` | 桶根目录以 `meta` 开头的安全 `.json` 文件名，不允许路径 | `meta.json` |
| `stats.archiveTime` | 每日归档时间（UTC，HH:MM） | `00:10` |
| `stats.archiveRetrySeconds` | 归档失败重试间隔（秒） | `900` |
| `stats.historyDays` | 归档保留天数（366–3660） | `367` |
| `stats.cacheTtlSeconds` | 统计缓存有效期（秒） | `3600` |
| `stats.refreshIntervalSeconds` | 统计刷新间隔（秒） | `3600` |
| `stats.redisPrefix` | 传输统计 Redis key 前缀，必须与 `dedup.redisPrefix` 隔离 | `"bashupload:stats"` |
| `resumable.enabled` | 网页断点续传，需配置 `redis.url` | `false` |
| `resumable.redisPrefix` | 续传会话前缀，不能与统计、去重前缀相同或嵌套 | `"bashupload:resumable"` |
| `dedup.enabled` | 对带有效期的上传启用内容去重 | `false` |
| `dedup.secret` | 至少 32 字节且所有 Pod 一致的稳定随机私钥 | `""` |
| `dedup.redisPrefix` | 去重锁、引用与 GC 键前缀；按 bucket/环境隔离 | `"bashupload:dedup"` |
| `dedup.lockTtlSeconds` | 分布式锁 TTL | `"30"` |
| `dedup.lockWaitSeconds` | 获取锁最长等待时间 | `"10"` |
| `dedup.blobGraceSeconds` | 最后引用到期后的 Blob 保护时间 | `"900"` |
| `cleanup.enabled` | 创建单副本清理 Deployment；关闭时 Web Pod 回退内置清理 | `true` |
| `cleanup.intervalSeconds` | 清理循环间隔 | `"300"` |
| `cleanup.batchSize` | 每轮 alias/Blob GC 最大处理数 | `"100"` |
| `cleanup.concurrency` | 普通对象清理并发数 | `"8"` |
| `config.maxUploadSize` | 最大上传大小（字节） | `"5368709120"` |
| `config.maxAge` | 文件最大保存时间（秒） | `"3600"` |
| `config.uploadRateLimit` | 单 IP 每窗口最大上传次数（`"0"` 禁用） | `"10"` |
| `config.uploadRateLimitWindow` | 上传限流窗口时长（秒） | `"60"` |
| `config.trustProxyHeaders` | 是否信任代理头识别客户端 IP（nginx sidecar 场景保持 `"true"`） | `"true"` |
| `tls.clusterIssuer.email` | Let's Encrypt 邮箱 | `"example@example.com"` |
| `nodeAffinity.excludeNodes` | 排除的节点列表 | `[]` |
| `terminationGracePeriodSeconds` | Web Pod 终止宽限期（秒）；须不低于 75s 的关停与统计排空预算，Helm 会拒绝更小的值 | `75` |

完整配置请参考 [values.yaml](./values.yaml)。

### 去重与清理

启用 [Go 网页续传](../../docs/resumable-uploads.md) 时设置 `resumable.enabled=true`，所有 Pod 共用 `redis.url` 和 `resumable.redisPrefix`。开启去重后，带有效期的续传会额外流式读取一次合并后的对象，计算完整文件的 SHA-256；一次性上传不参与去重。

Helm Chart 不部署 Redis。启用 `dedup.enabled` 时，模板会要求非空且以 `redis://` 或 `rediss://` 开头的 `redis.url`，以及至少 32 字节的 `dedup.secret`；统计与去重可以共用该 standalone Redis，但必须分别使用 `stats.redisPrefix`（默认 `bashupload:stats`）和 `dedup.redisPrefix`（默认 `bashupload:dedup`）。这只能校验 URL 的基本 scheme；启用去重时应用镜像必须在启动时 PING Redis，连接或认证失败时 fail-fast。所有 Web Pod 和 cleanup Pod 必须使用相同且长期稳定的 Redis URL、统计前缀、去重前缀和 dedup secret。

Redis 是 alias、内容哈希、引用、有效期、锁、active generation、reader lease 和 GC 元数据的权威存储。R2 保存不透明且不可变的 `b/<48hex>` 文件 Blob，key 不包含 logical ID 或 generation 路径段；Blob 可以保留普通 upload/expiration metadata，但 hash、logical ID 和 alias metadata 只存于 Redis。每个普通（非续传）去重请求只对自己的随机 `b/` key 做一次直接 SDK 上传尝试，但大文件可由 AWS SDK 在这次上传内部使用 multipart，因此不保证只有一次 S3 `PutObject` 调用。不会创建 `t/` 临时对象、S3 `COPY` 或 alias 对象。Cloudflare Worker 不实现该协议，也不得与启用去重的 Go 实例共用同一个 R2 存储桶。客户端仍使用独立的 `/a/...` 下载 URL。当前协议使用多 Key Lua，只支持 standalone Redis，不支持 Redis Cluster。

独立 cleanup Deployment 默认单副本运行。普通 legacy/非去重对象的到期清理仍会执行 R2 bucket LIST；Redis 索引驱动的去重 alias/blob GC 会避免额外的 R2 alias/blob 元数据操作，删除物理 Blob 时仍会访问 R2。将 `cleanup.enabled` 设为 `false` 时，不创建该 Deployment，Web Pod 恢复内置清理循环；启用 Redis 协调时由全局 Redis lease 串行化清理周期。

Redis 不可用时，新的有效期上传会失败，已有 `/a/...` 下载可能暂时返回 503；清理 fail-closed，不会在缺少 Redis 授权时删除 Blob。Redis 必须启用 AOF、持久卷、定期备份和 `noeviction`。灾难恢复从 AOF/持久卷或经过验证的备份恢复 Redis，不能从 R2 重建元数据。恢复后先暂停入口流量，将 Web DaemonSet 调度到不存在的 recovery nodeSelector 并把 cleanup Deployment 缩容为 0，等待两类 Pod 都终止；然后用同一 Secret、ConfigMap 和镜像创建独立的一次性 Job，先运行 `bashupload reconcile --dry-run` 并审阅报告，再单独创建运行 `bashupload reconcile --apply` 的 Job，不要 exec 到已停止或仍在运行的 cleanup 循环。`--apply` 会修复 Redis 派生索引、把缺失 Blob 的记录隔离并移出删除队列，并把 Redis 未知的 R2 Blob 记为孤儿候选；它不会删除任何 R2 对象。孤儿候选在 Blob grace period 之后由 cleanup 删除，期间若重新获得映射、pending 上传或 reader lease 则自动放弃。无法解析映射的队列成员会被移出工作队列并隔离，避免阻塞后续清理。Job 成功后删除 Job、恢复 Web DaemonSet 和 cleanup 副本为 1，再恢复入口流量。具体命令见安装后的 Helm NOTES。不要轮换 `dedup.secret`、更换 `dedup.redisPrefix`，或让现有 R2 bucket 指向空 Redis。应监控 cleanup 日志，并根据上传量调大 `cleanup.batchSize` 或缩短 `cleanup.intervalSeconds`。

### 传输统计

配置 `redis.url` 后默认开启 Go 传输统计；可用 `stats.enabled=false` 关闭。`GET /api/stats?days=N` 读取 S3/R2 归档缓存，不直接查询 Redis。`N` 为 1–366，默认 30；`days=all` 返回永久累计值和保留期内的每日趋势。数据最晚到 UTC 昨日，不含今天；等待首次归档时返回 `204`，关闭统计时返回 `404`。

`cleanup --loop` 或内置清理循环在启动时补归档，首次最多导入 367 天。默认每天 UTC 00:10 更新桶根目录的 `meta.json`，保留 367 天历史。Redis 日统计仅在归档确认后设置过期时间，从对应 UTC 日末起算 72 小时；未确认的数据保留。

**升级前**备份 Redis 与归档对象，确认 S3 支持 `If-Match` 和 `If-None-Match` 条件写入，并将归档对象排除在所有生命周期规则之外。先关闭统计，升级所有 Web 与清理实例，确认旧版本已退出且归档对象不会被下载或清理，再开启统计。 [归档配置与计数规则](../../docs/stats-backends.md)


默认情况下，DaemonSet 会在**所有节点**上部署 Pod（包括控制平面节点）。

如果需要排除特定节点（如控制平面节点），可以配置 `nodeAffinity.excludeNodes`：

```bash
# 排除单个节点
helm install bashupload bashupload/bashupload -f my-values.yaml \
  --set nodeAffinity.excludeNodes[0]="control-plane-node"

# 排除多个节点
helm install bashupload bashupload/bashupload -f my-values.yaml \
  --set nodeAffinity.excludeNodes[0]="node1" \
  --set nodeAffinity.excludeNodes[1]="node2"
```

或在 values 文件中配置：

```yaml
nodeAffinity:
  excludeNodes:
    - control-plane-node
    - another-node
```


## 架构

详细请见博客 https://dulljzblog.jz-home.top/2025/12/20/bashupload-dot-app-deployment-in-k8s/

```
┌─────────────────────────────────────────────────────────┐
│                    Public DNS (多 A 记录)                │
└─────────────────────────┬───────────────────────────────┘
                          │
          ┌───────────────┼───────────────┐
          ▼               ▼               ▼
     ┌─────────┐     ┌─────────┐     ┌─────────┐
     │ Worker1 │     │ Worker2 │     │ Worker3 │
     │ ┌─────┐ │     │ ┌─────┐ │     │ ┌─────┐ │
     │ │Nginx│ │     │ │Nginx│ │     │ │Nginx│ │
     │ │:443 │ │     │ │:443 │ │     │ │:443 │ │
     │ └──┬──┘ │     │ └──┬──┘ │     │ └──┬──┘ │
     │    ▼    │     │    ▼    │     │    ▼    │
     │ ┌─────┐ │     │ ┌─────┐ │     │ ┌─────┐ │
     │ │ App │ │     │ │ App │ │     │ │ App │ │
     │ │:3000│ │     │ │:3000│ │     │ │:3000│ │
     │ └─────┘ │     │ └─────┘ │     │ └─────┘ │
     └─────────┘     └─────────┘     └─────────┘
```

## 许可证

MIT
