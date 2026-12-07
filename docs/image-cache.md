# Kimi 图片磁盘缓存

此功能缓存 `blobproxy.moonshot.cn/blobs/<id>` 的完整图片响应。ID 使用 `/blobs/` 后的完整单层路径（保留 URL 转义形式），不限制业务前缀或后缀，例如 `a.xxx`、`k3.xxx`、`a.xxx.bg_cb`、`k3.xxx.bg_cb` 都可识别，并各自使用完整 ID 作为缓存键和文件名。同一个 blob ID 被视为不可变内容；`sig`、`exp`、`data` 仅在生成缓存键时忽略，回源时保留完整原始签名 URL。

引擎需要信任 GOST 专用 CA。引擎代码、图片 URL 和代理地址可以保持原样。命中后省掉 GOST 到 Kimi 的连接和下载，图片仍需从 GOST 传给引擎。

## 生成和安装证书

在 GOST 主机的项目目录执行一次：

```bash
sudo bash scripts/generate-image-cache-ca.sh /etc/gost/certs
```

脚本调用 OpenSSL 生成 RSA 3072 位、SHA-256 签名、有效期 3650 天的专用 CA。生成以下两个文件，并输出公共证书指纹；已有文件时拒绝覆盖：

| 文件 | 用途 |
| --- | --- |
| `/etc/gost/certs/gost-ca.crt` | CA 公共证书，提供给 GOST，也加入引擎镜像信任库 |
| `/etc/gost/certs/gost-ca.key` | CA 私钥，权限 0600，仅留在 GOST 主机 |

GOST 会用这个 CA 自动签发 `blobproxy.moonshot.cn` 的 TLS 证书，无需手工生成网站证书。生成脚本使用的参数见 [OpenSSL 官方文档](https://docs.openssl.org/3.0/man1/openssl-req/)。

让 Supervisor 的 GOST 运行用户能读取目录和证书；例如配置了 `user=gost` 时：

```bash
sudo chown gost:gost /etc/gost/certs /etc/gost/certs/gost-ca.crt /etc/gost/certs/gost-ca.key
```

只将 `gost-ca.crt` 复制到引擎构建目录的 `certs/gost-ca.crt`。Debian/Ubuntu 系 Python 镜像在最终运行阶段、切换业务用户之前加入：

```dockerfile
RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates \
    && rm -rf /var/lib/apt/lists/*
COPY certs/gost-ca.crt /usr/local/share/ca-certificates/gost-ca.crt
RUN update-ca-certificates
ENV SSL_CERT_FILE=/etc/ssl/certs/ca-certificates.crt \
    REQUESTS_CA_BUNDLE=/etc/ssl/certs/ca-certificates.crt
```

这些环境变量用于常见的 HTTPX/Requests 客户端；如果引擎显式指定了其他证书包或忽略环境配置，仍需调整实际下载客户端。引擎镜像中不要放入私钥，也不要在每次镜像构建时重新生成 CA。引擎完成证书信任和真实下载联调前，保持缓存开关关闭。

## 配置

参考 [`examples/gost-image-cache.yaml`](../examples/gost-image-cache.yaml)，将现有 HTTP 服务的 `handler.type` 改为 `http-image-cache`，或将 SOCKS5 服务改为 `socks5-image-cache`。保留已有认证、监听地址、链路、限流和访问控制配置。

```yaml
handler:
  type: http-image-cache
  metadata:
    imageCache.config: /etc/gost/image-cache.yaml
```

创建独立的策略文件，参考 [`examples/image-cache.yaml`](../examples/image-cache.yaml)：

```yaml
enabled: true
directory: /images
ttl: 24h
caCertFile: /etc/gost/certs/gost-ca.crt
caKeyFile: /etc/gost/certs/gost-ca.key
maxFileSize: 33554432
maxMemorySize: 268435456
statsInterval: 5s
logRequests: true
```

默认关闭，`directory` 默认 `/images`。未填写 `ttl` 时默认为 `24h`，支持 `30m`、`48h` 等 Go duration 格式；不支持 `1d`，也不接受零或负值。`maxFileSize` 默认 32 MiB，超过限制仍正常下载，只是不缓存。

`maxMemorySize` 默认 256 MiB（268435456 字节），限制同一策略下正在下载、排队和后台写盘的图片缓冲总容量。HTTP 与 SOCKS5 引用同一策略时共享额度。它限制缓冲区分配的容量，不代表整个进程的 RSS 上限；网络缓冲、索引、运行时及待 GC 回收的内存不在这个数值内。内存不足时释放本次缓存缓冲，继续完整转发图片。此项支持热加载，降低额度不会中断已有缓冲，新分配需等占用降到新额度以内；不允许零或负值，省略字段的旧配置自动使用默认值。

策略文件每 2 秒重新读取，开关、TTL、目录、大小上限、统计刷新间隔、逐请求日志开关及 CA 文件变化自动生效，不需要 GOST `-R`，也不需要重建监听服务。建议以临时文件加原子重命名发布配置。无效配置保留上一份有效策略；首次启动配置缺失或无效时使用普通代理，并持续等待配置修复。

相对文件路径以策略文件所在目录为基准。Docker/Kubernetes 应挂载策略文件的父目录，以便原子替换文件能被容器看见；Kubernetes `subPath` 文件挂载不会自动更新。

多个代理服务引用同一份策略文件时，共享内存索引、缓冲额度、后台队列和文件发布锁。磁盘目录应为专用目录，由单个 GOST 进程管理。多个进程不会协调文件写入，也不会共享内存索引。

## 磁盘和过期时间

```text
/images/
├── stats.json                    # 定期更新的运行统计
├── 2026-12-04_14/
│   ├── a.example_image_1           # 原始图片字节，没有后缀
│   └── .metadata/
│       └── a.example_image_1.json
└── 2026-12-04_15/
    ├── a.example_image_2
    └── .metadata/
        └── a.example_image_2.json
```

小时目录使用北京时间（UTC+08:00），格式为 `YYYY-MM-DD_HH`，不依赖主机时区。新图片按完整下载、准备提交时的小时选择目录，有新缓存写入时才创建目录。小时目录只用于分组，缓存键仍是 ID，因此跨小时请求能命中之前目录中的同一图片。

响应流只将字节复制到受限内存，完整下载后非阻塞地提交后台任务。后台写入器使用根目录中的独立临时文件，完成图片和元数据的写入、同步后，在发布锁内检查是否已有有效缓存：有则保留先完成的文件、丢弃本次临时文件；没有则依次将图片和元数据原子重命名到小时目录，最后更新索引。索引中不存在正在下载或排队、写盘的条目。读缓存也使用发布锁验证文件，因此不会混用两个下载的图片和响应头。读取失败、文件缺失或元数据不匹配时，按未命中处理并回源。

启动时分批扫描所有小时目录的文件名和属性，重建 `ID → 实际文件路径、大小、修改时间` 内存索引，不读取图片内容，并清理崩溃遗留的临时文件。请求处理查内存索引，不重复遍历目录。旧版本直接放在根目录的缓存文件仍可读取，新文件按小时存放。

每次读取均按 `文件修改时间 + 当前 TTL` 判断有效性，缓存命中不会延长保留时间。后台每分钟清理过期文件，并删除已清空的小时目录；不会仅按目录名称删除整小时的数据。TTL 热更新也作用于旧文件：缩短 TTL 会令旧文件更早失效；延长 TTL 可以延长尚未删除文件的保留时间，无法恢复已经删除的文件。

URL 中的 `exp` 和文件保留 TTL 是两回事。只要请求满足缓存条件、本地存在该 ID 且文件 TTL 未过期，即使 URL 签名已经过期也直接返回本地图片，不连接上游。仍要求 `sig`、`data` 非空以及 `exp` 为正整数；未知查询参数、Range 等绕过规则保持不变。

缓存不存在、已过期或文件不可用时，保留完整原始 URL 回源，由 Kimi 判断签名是否有效。上游返回的 `403 signature expired` 原样转发，不缓存错误；若上游接受请求并返回完整可缓存图片，则正常落盘。重复访问不会刷新图片的本地 TTL。

本地不能验证 Kimi 签名。该策略允许在 URL 授权期限之外复用已保存的图片，适用于可信内部引擎；不同租户应使用独立代理服务、策略文件和缓存目录。

## 请求处理流程

```mermaid
flowchart TD
    S[启动时扫描所有小时目录的文件名和属性] --> I[建立 ID 到实际路径的内存索引]
    R[收到 HTTPS 代理连接] --> E{功能开启且目标匹配?}
    E -- 否 --> P[普通 HTTPS 透传]
    E -- 是 --> C{证书和缓存目录可用?}
    C -- 否 --> P
    C -- 是 --> T[完成客户端 TLS 握手并读取请求]
    T --> Q{可缓存的图片 GET?}
    Q -- 否 --> O[保留原始签名回源]
    Q -- 是 --> K[按 ID 查询内存索引，不受 URL 到期时间影响]
    I -. 提供索引 .-> K
    K --> H{索引存在且未过期且文件可读?}
    H -- 是 --> HIT[直接返回本地图片]
    H -- 否 --> F[使用原始签名独立回源]
    F --> STREAM[流式转发给引擎，响应不等待写盘]
    F --> BUFFER[可缓存响应同时复制到受限内存]
    BUFFER --> OK{完整成功且内存额度足够?}
    OK -- 是 --> QUEUE{后台队列有空位?}
    QUEUE -- 是 --> WRITE[后台写入独立临时文件并同步图片和元数据]
    WRITE --> LOCK[获取文件发布锁并复核策略]
    LOCK --> EXISTS{已有有效缓存?}
    EXISTS -- 是 --> DISCARD[保留已有文件并丢弃本次临时文件]
    EXISTS -- 否 --> D[提交两个文件成功后才将 ID 加入索引]
    OK -- 否 --> N[释放缓冲并跳过缓存，转发继续]
    QUEUE -- 否 --> N
    WRITE -- 写盘失败 --> N
    D --> UNLOCK[释放发布锁]
    DISCARD --> UNLOCK
    CFG[每 2 秒读取策略文件] -. 更新开关 .-> E
    CFG -. 更新现有文件的 TTL 判断 .-> H
```

未命中请求各自回源，边转发边复制到内存，不执行缓存文件写入、同步或重命名。后台固定 2 个写入器，队列最多等待 64 个完整响应；入队不等待空位，队列满则释放缓冲并跳过本次缓存。总内存额度包含下载中、排队中和写入中的缓冲，不会因为磁盘变慢而无限积压。

同一 ID 的请求可以同时下载，不等待另一请求写盘。在后台提交前，新请求仍未命中；提交完成后才能命中。先完成的有效缓存保留，晚完成的重复下载不会覆盖它或刷新其保留时间。失败结果和部分图片不缓存。对于索引中不存在的 ID，查询不持有磁盘发布锁，因此不会等后台写盘才能开始回源。

仅缓存普通 `GET` 的完整 `200` 图片响应，包括 `application/octet-stream`。未知查询参数、Range、条件请求、Cookie、Authorization、响应 Vary、Set-Cookie、压缩编码、禁止缓存指令等走正常回源。对上游显式提供 `max-age`、`s-maxage`、`Expires` 或要求重新验证的响应，当前版本直接转发，不以本地 TTL 覆盖上游规则。多个同名 HTTP 响应头会一并检查。ID 不做业务格式正则匹配，只保留文件名检查：非空、最多 250 字节（为元数据文件的 `.json` 后缀预留空间）、不含路径分隔符、ASCII 空白或控制字符；点号开头的名称保留给内部暂存和元数据文件。启动扫描使用相同规则，根目录中的旧版平铺缓存还需存在配套元数据，避免把 `stats.json` 等辅助文件当成图片。

## 故障时的行为

| 情况 | 行为 |
| --- | --- |
| 开关关闭 | 新连接使用原始 HTTPS 透传；已解密连接停止缓存并继续转发 |
| CA/私钥缺失、不匹配、过期或尚未生效 | 在客户端 TLS 握手前绕过缓存；修复后自动恢复 |
| CA 即将在一分钟内到期 | 提前使用原始 HTTPS 透传 |
| 客户端不信任 CA 等握手中途失败 | 当前连接结束，后续连接透传一分钟；当前连接无法无缝切回原始 TLS |
| 缓存目录初始化失败 | 普通代理继续工作，后台尝试恢复 |
| 文件消失、读取打开失败、元数据损坏 | 缓存未命中，使用原始请求回源 |
| 磁盘写入失败、空间不足、文件超过大小上限 | 放弃缓存，正常转发上游响应 |
| 图片缓冲内存耗尽、后台队列已满 | 释放本次缓存缓冲并跳过缓存，继续转发，不等待额度或队列空位 |
| 上游失败或响应中途断开 | 不提交缓存，不保存错误或部分图片 |

目标域名使用 HTTP/1.1，兼容不发送 ALPN 的客户端；只支持 HTTP/2 的客户端和其他域名原样透传。SOCKS5 本地解析成 IP 时，通过 ClientHello 的 SNI 识别目标。该功能自己处理 TLS，包装的原有处理器的 sniffing/MITM 配置不会重复执行。

GOST 回源仍验证真实服务器证书。GOST 镜像中安装公共 CA 包；只有 CA 公共证书安装到引擎镜像，CA 私钥仅提供给 GOST。代码没有关闭客户端或上游的证书验证。

## 统计文件和日志

统计文件位于 `<directory>/stats.json`，默认 `/images/stats.json`。请求处理只更新内存计数，后台按 `statsInterval` 写入快照，默认 `5s`，最小 `1s`，支持热加载。文件通过临时文件加原子重命名替换，读取时不会遇到半份 JSON。写入失败不影响图片下载；持续出现相同错误时只记录一次警告，恢复后记录恢复事件。

可定期重新打开文件查看；普通 `tail -f` 会跟随被替换的旧文件，不适合这个快照：

```bash
watch -n 1 cat /images/stats.json
```

快照中的 `started_at`、`updated_at` 使用 UTC；`enabled` 是配置开关，`active` 表示当前具备拦截缓存条件，`bypass_reason` 说明当前未启用缓存的原因。`directory`、`ttl` 是当前策略，`indexed_files` 是当前内存索引条目数。

`memory_limit_bytes` 是当前配置的缓冲总额度，`buffered_bytes` 是下载、排队、写盘合计占用的缓冲容量，`pending_writes` 是排队及正在写盘的任务数（不含尚未下载完的响应）。热加载调低额度后，占用可能暂时高于新额度，已有任务完成后会释放。

`cache_lookups = hits + misses`，`hit_rate = hits / cache_lookups`，取值为 0～1，无查询时为 0。例如以下节选表示命中率 80%：

```json
{"cache_lookups": 10, "hit_rate": 0.8, "counters": {"hits": 8, "misses": 2}}
```

`counters` 中的主要计数含义如下：

| 字段 | 含义 |
| --- | --- |
| `hits` / `misses` | 缓存查询命中 / 未命中次数 |
| `bypass_requests` | 已解密但绕过缓存、直接回源的请求数，不计入命中率分母 |
| `upstream_requests` | 已解密请求发起回源的次数，包含未命中和绕过 |
| `upstream_errors` / `upstream_read_errors` | 获取上游响应失败 / 读取上游响应体失败次数；HTTP 错误状态本身不等于网络错误 |
| `cache_writes` / `duplicate_writes_skipped` | 成功提交新缓存 / 同 ID 已有有效缓存而丢弃重复下载的次数 |
| `cache_queued` | 完整响应已成功交给后台写盘的次数，不代表已提交磁盘 |
| `cache_memory_skipped` / `cache_queue_skipped` | 因缓冲内存额度不足 / 后台队列已满而跳过缓存的次数 |
| `cache_write_errors` | 缓存写入或提交失败次数 |
| `response_not_cacheable` / `incomplete_downloads` | 未命中回源后响应不符合缓存条件 / 缓存下载未完整结束次数 |
| `cached_response_bytes` | 从缓存响应体中读取、供回传的字节数，不代表客户端确认收到的字节数 |
| `bypass_connections` / `tls_handshake_errors` | 已确认目标域名的连接绕过次数 / 本地 TLS 握手失败次数 |

TLS 透传时无法读取图片请求，因此连接统计独立于请求统计，不参与命中率计算。功能关闭且 SOCKS5 客户端已在本地将域名解析成 IP 时，代理无法确认目标域名，此类连接也不纳入目标连接统计。

所有计数从本次缓存管理器启动开始累计，进程重启后清零，热加载不清零。多个处理器引用同一策略文件时共享统计。切换缓存目录后，快照写入新目录，旧目录中的快照停止更新；判断新鲜程度应查看 `updated_at`。磁盘缓存本身仍按原有规则在重启后恢复。

`logRequests` 默认 `true`，控制 INFO 级别的逐请求日志，可热加载关闭。GOST 主配置的 `log.level` 需要为 `info` 或更低，才能看到这些事件。WARN 故障日志不受此开关影响。

| 事件 | 含义 |
| --- | --- |
| `hit` / `miss` / `bypass` | 命中、未命中或请求绕过缓存 |
| `upstream_response` | 回源响应状态、声明的长度及等待响应头的耗时 |
| `store_queued` | 完整响应已进入后台写盘队列，此时还不能保证缓存命中 |
| `store` / `store_skipped` | 新缓存提交并登记索引完成，或因响应规则、大小/内存限制、队列已满、已有有效缓存而跳过提交 |
| `store_failed` / `store_discarded` | 落盘失败或当前下载不再满足提交条件 |
| `bypass_connection` | 目标连接使用 TLS 透传及原因 |

日志消息示例：

```text
image cache: event=hit id=a.example_image_1 reason=- status=200 bytes=38062 duration_ms=0.250
```

逐请求日志记录合法 blob ID、固定原因、状态、字节数及当前阶段耗时；故障日志补充错误类型或本地磁盘错误。新增缓存日志不记录完整签名 URL、签名参数或请求头。`duration_ms` 对应当前事件阶段，不应将命中查询或回源响应头耗时理解为整次图片传输耗时。

`store_queued.duration_ms` 是从请求开始到完整下载入队的累计耗时；`store.duration_ms` 还包含后台排队和落盘耗时，不能当成引擎等待时间或纯磁盘写入时间。客户端接收与后台写盘互不等待，日志也不代表客户端已经确认收到全部数据。内存不足和队列满分别记录 `event=store_skipped reason=memory_limit`、`event=store_skipped reason=queue_full`。

## 二进制和 Supervisor 发布

Supervisor 示例见 [`examples/supervisor-gost.conf`](../examples/supervisor-gost.conf)。将可执行文件路径、主配置路径、日志目录和运行用户对应到现有部署。GOST 运行用户需要能读取 CA 和私钥、读写缓存目录。

构建 Linux amd64 静态二进制：

```bash
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o gost-linux-amd64 ./cmd/gost
```

按当前引擎尚未加入 CA 的状态，发布分为两步：

1. 先升级 GOST 二进制、配置新的处理器类型，策略文件保持 `enabled: false`。更换二进制需要执行 `supervisorctl restart gost`；若 Supervisor 配置发生变化，则先 `supervisorctl reread`、`supervisorctl update`。确认原有代理下载正常。
2. 引擎镜像加入并信任 CA 后，先用一台测试引擎验证真实图片下载、同 ID 不同签名的缓存复用、重启后的缓存恢复，再将生产策略改为 `enabled: true`。策略约 2 秒内生效，无需重启 Supervisor/GOST。

运行中关闭缓存只需将 `enabled` 改为 `false`，无需重启进程。若问题来自新二进制本身，恢复发布前保留的二进制和主配置，再通过 Supervisor 重启。CA 公共证书留在引擎信任库中不影响原始 HTTPS 透传。

一个缓存目录只由一个 GOST 进程管理。替换部署时应让旧进程退出后再启动使用同一目录的新进程；多实例使用各自的缓存目录。

正常关闭缓存管理器时停止接受新的写盘任务，并等待已入队的完整下载处理完毕。被强制终止或主机异常退出时，尚未提交的内存任务可能丢失；已入队不等于已落盘。未提交的临时文件不会作为完整缓存使用，重启时会清理。

## 自动测试

```bash
go test -race ./internal/imagecache/... -count=1
go build -o /tmp/gost-image-cache ./cmd/gost
go test ./internal/imagecache -run '^$' -bench BenchmarkRebuildIndex -benchtime=1x
```

自动测试覆盖不同签名复用、过期 URL 命中有效缓存、未命中时保留原始 URL 回源与 403 不缓存、同 ID 并发下载与完整落盘、后台发布阻塞时响应仍完整返回、内存和队列耗尽、热加载调低内存额度、未完成下载和磁盘故障时释放缓冲、关闭时处理已入队下载、跨小时/跨零点轮换、跨小时并发发布、旧布局兼容、重启索引恢复、过期后空目录清理、TTL 更新、自动配置热加载、CA 生成与拒绝覆盖、CA 失效透传，以及真实 HTTP/SOCKS5 代理认证与跨协议共享。TLS 测试通过可信测试 CA 验证上游，不使用 `InsecureSkipVerify`。
