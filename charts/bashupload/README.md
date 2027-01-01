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

### 前置要求

安装 cert-manager，并提前准备启用 AOF、持久卷、定期备份和 `noeviction` 的 standalone Redis：

```bash
kubectl apply -f https://github.com/cert-manager/cert-manager/releases/download/v1.13.0/cert-manager.yaml
```

以下命令从仓库根目录运行，使用本地 Chart。新安装统一使用 `-n bashupload --create-namespace --set namespace.create=false`，由 Helm 创建发布命名空间，避免 Chart 重复创建 Namespace。**实际部署位置是 `.Release.Namespace`**；`namespace.name` 不能替代 `-n`，省略 `-n` 通常部署到 `default`。升级时沿用原 release 名、命名空间及 `namespace.create` 设置，尤其不要移除原来由 Chart 管理的 Namespace。若不在 `bashupload`，需同步调整集中 Alloy 的 Pod 发现命名空间和对应 Role、RoleBinding；采集器本身仍在 `monitoring`。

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
helm install bashupload ./charts/bashupload -n bashupload --create-namespace --set namespace.create=false -f my-values.yaml
```

#### 方式二：使用 --set 参数

不创建配置文件，直接通过命令行参数安装：

```bash
helm install bashupload ./charts/bashupload -n bashupload --create-namespace --set namespace.create=false \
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

### 指标与入站授权（0.2.2）

默认 `metrics.enabled=false`：不增加角色标签、监听端口或 NetworkPolicy，即使旧 values 含网络策略选项也不会启用。`config.port` 是业务端口，不能与同 Pod 的 Nginx 80/443 冲突；仅在开启指标时保留 9090。Web 和独立 cleanup 各自使用 Pod IP 的 `:9090/metrics`，不通过 Service、hostPort 或 Nginx 发布。

启用前确认镜像支持 `METRICS_ADDR`、CNI 执行 NetworkPolicy，并检查所有匹配策略的**允许规则并集**；已有全端口放行会绕过隔离。托管策略只允许 `monitoring` 中带 `app.kubernetes.io/name=metrics-alloy` 的 Pod 访问 9090，不允许额外来源直连应用端口，不修改出站。根据入口选择**一种**配置：

```bash
# 本项目公开 hostPort 80/443：明确允许所有来源访问这两个端口
helm template bashupload ./charts/bashupload -n bashupload --set namespace.create=false \
  --set metrics.enabled=true,networkPolicy.enabled=true,networkPolicy.allowPublicWeb=true

# 已有策略按来源放行 80/443：只新增采集授权，否则业务入口将被阻断
helm template bashupload ./charts/bashupload -n bashupload --set namespace.create=false \
  --set metrics.enabled=true,networkPolicy.enabled=true,networkPolicy.allowPublicWeb=false

# 外部策略已完整隔离两个角色的指标并放行业务与采集：不创建策略
helm template bashupload ./charts/bashupload -n bashupload --set namespace.create=false \
  --set metrics.enabled=true,networkPolicy.enabled=false
```

预览后把所选命令最后一行 `--set` 参数追加到安装命令，或使用 `helm upgrade` 并带上完整的原环境配置。若原版本固定了镜像，显式更新 `image.bashupload.tag`。不要把公开授权用于已有来源限制的部署。回退时先确认移除策略后的权限，必要时提前配置外部策略，避免滚动期间仍在监听的旧 Pod 失去保护。

**原生清单**默认同样不开启指标、不新增策略。先在安全位置准备已替换占位符的清单副本，下面的 `manifest` 指向该副本。只选择一个命令，先审查输出再通过管道交给 `kubectl apply -f -`（不要将含 Secret 的输出写入日志）：

```bash
manifest=./charts/bashupload-all-in-one.yaml
# 公开入口：同时启用采集和 80/443；不要遗漏 PUBLIC
sed -e 's/^# METRICS //' -e 's/^# PUBLIC //' "$manifest"
# 仅当已有策略放行业务入口时使用：不扩大 80/443 的来源范围
sed -e 's/^# METRICS //' "$manifest"
```

原生回退时重新应用未启用指标的清单，等待两类工作负载滚动完成。`kubectl apply` 不会删除已省略的策略；确认归属和移除影响后，仅删除本次创建的 `bashupload-web-ingress`、`bashupload-cleanup-ingress`。切换为限制来源时应重新应用包含策略但不含 PUBLIC 规则的版本。

回归测试（仅需 Bash 和 Helm）：`bash charts/bashupload/tests/metrics.sh`。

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
helm install bashupload ./charts/bashupload -n bashupload --create-namespace --set namespace.create=false -f my-values.yaml \
  --set 'nodeAffinity.excludeNodes[0]=control-plane-node'

# 排除多个节点
helm install bashupload ./charts/bashupload -n bashupload --create-namespace --set namespace.create=false -f my-values.yaml \
  --set 'nodeAffinity.excludeNodes[0]=node1' \
  --set 'nodeAffinity.excludeNodes[1]=node2'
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
