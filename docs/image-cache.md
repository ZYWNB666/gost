# Kimi 图片磁盘缓存

此功能缓存 `blobproxy.moonshot.cn/blobs/<id>` 的完整图片响应。ID 使用 `/blobs/` 后的完整单层路径（保留 URL 转义形式），不限制业务前缀或后缀，例如 `a.xxx`、`k3.xxx`、`a.xxx.bg_cb`、`k3.xxx.bg_cb` 都可识别，并各自使用完整 ID 作为缓存键和文件名。同一个 blob ID 被视为不可变内容；`sig`、`exp`、`data` 仅在生成缓存键时忽略，回源时保留完整原始签名 URL。

引擎需要信任 GOST 专用 CA。引擎代码、图片 URL 和代理地址可以保持原样。命中后省掉 GOST 到 Kimi 的连接和下载，图片仍需从 GOST 传给引擎。

## 整体架构

```mermaid
flowchart LR
    ENGINE["Python 引擎：信任 GOST CA"] -->|"原始 HTTPS URL，经 HTTP 或 SOCKS5 代理"| PROXY["GOST 代理与目标域名 TLS 处理"]
    PROXY --> CACHE["共享缓存管理器"]
    CACHE --> INDEX["内存索引：完整 ID、路径、大小、修改时间"]
    INDEX -->|"有效命中"| READ["验证文件和元数据，从磁盘流式读取"]
    READ --> ENGINE
    CACHE -->|"未命中，保留原始签名"| ROUTE["同一代理服务优先复用符合条件的回源连接"]
    ROUTE --> ORIGIN["blobproxy.moonshot.cn"]
    CACHE -->|"绕过，使用当前隧道自己的连接"| ORIGIN
    ORIGIN --> STREAM["流式响应：逐块复制到引擎发送路径"]
    STREAM --> ENGINE
    STREAM -. "允许缓存时，同时复制字节" .-> BUFFER["受 maxMemorySize 限制的内存缓冲"]
    BUFFER -->|"完整下载，非阻塞入队"| QUEUE["最多 64 个等待任务"]
    QUEUE --> WORKERS["2 个后台写入器"]
    WORKERS --> DISK["小时目录中的图片与元数据"]
    DISK -->|"两个文件提交成功后登记"| INDEX
    WORKERS --> RELEASE["完成或放弃后释放缓冲引用与额度"]
    POLICY["/etc/gost/image-cache.yaml：每 2 秒热加载"] -.-> CACHE
    CACHE -. "内存计数和缓冲用量" .-> STATS["后台原子更新 stats.json"]
```

HTTP 和 SOCKS5 服务引用同一策略文件时，共享一个缓存管理器。下载转发不等待后台写盘；完整下载入队也不表示已经命中，只有提交成功后的 ID 才可从索引找到。图中的内存缓冲只用于未命中后的缓存填充，命中响应从磁盘读取。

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

参数加在 `/etc/gost/image-cache.yaml` 顶层，与 `enabled`、`ttl` 同级；不要放到 GOST 主配置的 `metadata` 中。创建独立的策略文件，参考 [`examples/image-cache.yaml`](../examples/image-cache.yaml)：

```yaml
enabled: true
directory: /images
ttl: 24h
pinnedHours: []
shareUpstreamConnections: true
caCertFile: /etc/gost/certs/gost-ca.crt
caKeyFile: /etc/gost/certs/gost-ca.key
maxFileSize: 33554432
maxMemorySize: 268435456
statsInterval: 5s
logRequests: true
```

代码默认关闭，`directory` 默认 `/images`。ZIP 安装包启用缓存，目录为 `/data/gost/images`，HTTP 监听 `0.0.0.0:3128`，SOCKS5 监听 `0.0.0.0:3129`，统计间隔为 `1s`；包内其余默认值与下面说明一致。未填写 `ttl` 时默认为 `24h`，支持 `30m`、`48h` 等 Go duration 格式；不支持 `1d`，也不接受零或负值。`maxFileSize` 默认 32 MiB，超过限制仍正常下载，只是不缓存。

`maxMemorySize` 默认 256 MiB（268435456 字节），限制同一策略下正在下载、排队和后台写盘的图片缓冲总容量。HTTP 与 SOCKS5 引用同一策略时共享额度。它限制缓冲区分配的容量，不代表整个进程的 RSS 上限；网络缓冲、索引、运行时及待 GC 回收的内存不在这个数值内。内存不足时释放本次缓存缓冲，继续完整转发图片。此项支持热加载，降低额度不会中断已有缓冲，新分配需等占用降到新额度以内；不允许零或负值，省略字段的旧配置自动使用默认值。

策略文件每 2 秒重新读取，开关、TTL、受保护小时、目录、大小上限、统计刷新间隔、逐请求日志开关及 CA 文件变化自动生效，不需要 GOST `-R`，也不需要重建监听服务。建议将完整策略写入同目录临时文件，再原子重命名。每次加载都会替换整份策略，省略的字段恢复默认值。

空文档、空映射、未知字段、显式 `null`、非整数容量、无效 TTL 和错误的小时格式都会拒绝整次更新。日志出现 `keeping last valid policy` 时，进程继续使用内存中的上一份有效策略。重启后没有这份内存状态，策略缺失或校验失败时先透传，修复后自动恢复。若新策略通过校验，但 CA 不可用或新目录初始化失败，日志会出现 `using pass-through`，新策略的其他设置仍然生效。仅 CA 故障时后台仍会按当前保留策略清理磁盘。

相对文件路径以策略文件所在目录为基准。Docker/Kubernetes 应挂载策略文件的父目录，以便原子替换文件能被容器看见；Kubernetes `subPath` 文件挂载不会自动更新。

多个代理服务引用同一份策略文件时，共享内存索引、缓冲额度、后台队列和文件发布锁。磁盘目录应为专用目录，由单个 GOST 进程管理。多个进程不会协调文件写入，也不会共享内存索引。

### 未命中时复用回源连接

`shareUpstreamConnections` 默认开启。引擎即使每次新建代理隧道，同一代理服务也可以复用到 `blobproxy.moonshot.cn:443` 的空闲 HTTPS 连接，减少 DNS、TCP 和 TLS 建连等待。每个代理服务最多保留 32 条空闲连接，空闲超时 60 秒。没有空闲连接时可以新建连接，32 不限制并发下载数。每个未命中请求仍单独发送自己的完整签名 URL，响应体和写盘缓冲按请求隔离。

HTTP 与 SOCKS5 各自维护连接池。跨隧道复用只用于目标域名的普通 TCP 直连和符合缓存查询条件的未命中请求。按 IP 拨号、指定拨号选项、代理处理器启用认证、代理链、自定义解析器或主机映射、自动选择出口网卡，以及请求绕过缓存时，均保留原有的隧道内连接策略。缓存命中无需获取回源连接。

要对比优化效果，可在新版 `image-cache.yaml` 中把 `shareUpstreamConnections` 临时改为 `false`。策略约 2 秒后生效，后续未命中回到仅隧道内复用，不中断已有下载。比较相近流量和图片大小下的连接复用率与未命中耗时。旧二进制无法识别该配置项，升级时可先保留原策略，回退旧版前应移除新增配置项。

## 内存缓冲、GC 与 OOM 边界

`maxMemorySize` 按需分配，不会在启动时预占配置容量，也不是磁盘缓存或每小时下载量的大小。逻辑占用为：

```text
buffered_bytes = 下载中缓冲容量 + 等待写盘缓冲容量 + 正在写盘缓冲容量
```

每块最多 32 KiB，分配前按切片容量申请额度，包括最后一块尚未使用的空间。入队后缓冲所有权交给后台，请求不再修改它。写盘成功、重复下载被丢弃、写盘失败、取消下载或放弃缓存，都会清除对应缓冲引用并退还额度。额度不足或队列满时只跳过缓存，不截断正常上游响应。

命中时，先查询 ID 索引，再检查 TTL、图片文件属性和元数据，最后从磁盘流式读出图片。命中不申请上述写盘缓冲额度，但仍会使用读取、TLS 和网络发送内存。内存索引长期保存文件条目，操作系统也可能使用文件页缓存。

清除引用和退还额度不等于 GC 已经回收对象，也不等于 RSS 已下降。新请求可在旧对象回收前继续分配；Go 后续回收的堆空间可以复用，空闲内存归还操作系统也有延迟。因此 `buffered_bytes: 0` 表示当前没有图片缓冲额度占用，不能解释为整个进程只剩索引内存。

缓冲额度不包含待 GC 对象、切片管理与分配器开销、索引、连接、TLS/网络缓冲和 goroutine 栈。64 个等待位置和 2 个写入器只限制完整下载的后台任务，缓存模块没有以此限制活跃下载连接数。将额度配置为 16 GiB，不能保证进程总内存低于 16 GiB，也不能排除主机或 cgroup 内存不足时 OOM。

当前代码及打包的 Supervisor 配置没有主动设置 Go 的 `GOMEMLIMIT` 或 `GOGC`。部署时可以另行设置 `GOMEMLIMIT`，促使运行时更积极回收与归还内存；它仍是软限制，应给活跃数据及运行时开销保留余量，不能代替资源容量规划。参见 [Go GC 官方说明](https://go.dev/doc/gc-guide#Memory_limit)。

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

小时目录使用北京时间（UTC+08:00），格式为 `YYYY-MM-DD_HH`，不依赖主机时区。新图片按完整下载、准备提交时的小时选择目录，有新缓存写入时才创建目录。可以按小时目录设置保留策略，缓存键仍是 ID，因此跨小时请求能命中之前目录中的同一图片。

### 按小时保留图片

需要长期保留某一小时的图片时，在 `/etc/gost/image-cache.yaml` 顶层添加 `pinnedHours`，保留其他设置。以下配置让两个北京时间小时目录免于 TTL 过期。

```yaml
pinnedHours:
  - "2026-12-16_16"
  - "2026-12-16_17"
```

- 名单使用小时目录名，不含父路径或通配符。可以提前指定未来的小时。省略或设置为 `[]` 表示不保护任何小时。格式错误的热加载保留上次有效策略。
- 约 2 秒后新策略生效，`stats.json` 的 `pinned_hours` 在下一次统计刷新时显示生效列表。配置持久保留时，重启也会恢复保护。请在过期前设置，已经删除的文件无法恢复。
- 受保护目录中的有效图片和元数据超过 TTL 后仍能命中，空的受保护目录也不会被定时清理。文件完整性、元数据和大小检查继续生效。保护范围按图片实际存储目录确定，不会把其他目录中已经命中的图片复制过来。
- 移除目录名后立即恢复按原修改时间计龄。已超期的条目可能在下次读取或每分钟清理时删除。保护期间应监控磁盘空间，并限制可访问代理的客户端，因为签名到期后本地缓存仍可用。
- TTL 和保护名单一起生效。若手工迁移使同一 ID 有多个副本，启动扫描优先选择受保护副本中最新的一份。修改保护名单会重新选择保留的副本，已解除保护的副本按原修改时间过期。

### 每张图片的回源耗时

新缓存的 `.metadata/<id>.json` 保留顶层 `download_duration_ms`，并用 `timings` 细分耗时。各项以毫秒计，四舍五入到微秒。以下为本地 HTTPS 测试记录。

```json
{
  "size": 70007,
  "modified": 1797491451737447590,
  "header": {"Content-Length": ["70007"], "Content-Type": ["application/octet-stream"]},
  "download_duration_ms": 64.329,
  "timings": {
    "attempts": 1,
    "connection_reused": false,
    "connection_acquire_ms": 2.167,
    "dns_ms": 0.217,
    "tcp_connect_ms": 0.128,
    "tls_handshake_ms": 1.692,
    "request_write_ms": 0.041,
    "wait_first_byte_ms": 26.152,
    "response_headers_ms": 0.057,
    "response_body_ms": 35.912,
    "ttfb_ms": 28.36
  }
}
```

| 字段 | 时间边界或含义 |
| --- | --- |
| `download_duration_ms` | 发起回源请求到完整读到 EOF，包括所有尝试，排除缓存查找、写盘排队和磁盘写入 |
| `attempts` / `retry_ms` | HTTP 传输层获取连接的尝试次数，以及重试时在最后一次尝试之前消耗的时间。无重试时省略 `retry_ms` |
| `connection_reused` / `connection_acquire_ms` | 最后一次是否复用连接，以及本次尝试开始到获取可用连接的时间，含等待连接池 |
| `dns_ms` / `tcp_connect_ms` / `tls_handshake_ms` | 连接获取中的域名解析、TCP 建连、TLS 握手部分。复用连接时这三项为 `null`，不用再次加到总耗时里 |
| `request_write_ms` | 获得连接到 Go 传输层报告请求写入完成 |
| `wait_first_byte_ms` | 请求写入完成到收到响应首字节，含网络和上游处理等待 |
| `response_headers_ms` | 收到首字节到传输层交付响应头 |
| `response_body_ms` | 收到响应头到读完图片。流式转发中的本地处理及下游写入等待也会影响这段时间 |
| `ttfb_ms` | 首次发起回源请求到收到首字节的累计耗时，包含获取连接、请求写入及等待首字节 |

计时使用 Go HTTP 传输层的实际事件。无事件或多次拨号无法准确配对的阶段显示为 `null`。自定义代理链下的建连时序可能反映中间节点。只有最终保留的图片写入对应下载的耗时，这些值不会加入返回引擎的 HTTP 响应头。旧缓存可以正常读取，命中时不会改写或补录耗时。

### 文件发布与清理

响应流只将字节复制到受限内存，完整下载后非阻塞地提交后台任务。后台写入器使用根目录中的独立临时文件，完成图片和元数据的写入、同步后，在发布锁内检查是否已有有效缓存：有则保留先完成的文件、丢弃本次临时文件；没有则依次将图片和元数据原子重命名到小时目录，最后更新索引。索引中不存在正在下载或排队、写盘的条目。读缓存也使用发布锁验证文件，因此不会混用两个下载的图片和响应头。读取失败、文件缺失或元数据不匹配时，按未命中处理并回源。

启动时分批扫描所有小时目录的文件名和属性，重建 `ID → 实际文件路径、大小、修改时间` 内存索引，不读取图片内容，并清理崩溃遗留的临时文件。请求处理查内存索引，不重复遍历目录。旧版本直接放在根目录的缓存文件仍可读取，新文件按小时存放。

未受保护的图片按 `文件修改时间 + 当前 TTL` 判断有效性。缓存命中不会延长保留时间。后台每分钟清理过期文件并删除已清空的未保护小时目录。TTL 热更新也作用于旧文件。

URL 中的 `exp` 和文件保留 TTL 是两回事。只要请求满足缓存条件、本地存在该 ID 且文件仍在 TTL 内或目录受保护，即使 URL 签名已经过期也直接返回本地图片，不连接上游。仍要求 `sig`、`data` 非空以及 `exp` 为正整数；未知查询参数、Range 等绕过规则保持不变。

缓存不存在、已过期或文件不可用时，保留完整原始 URL 回源，由 Kimi 判断签名是否有效。上游返回的 `403 signature expired` 原样转发，不缓存错误；若上游接受请求并返回完整可缓存图片，则正常落盘。重复访问不会刷新图片的本地 TTL。

本地不能验证 Kimi 签名。该策略允许在 URL 授权期限之外复用已保存的图片，适用于可信内部引擎；不同租户应使用独立代理服务、策略文件和缓存目录。

## 请求处理流程

```mermaid
flowchart TD
    R["收到代理请求"] --> E{"目标匹配且缓存、CA 可用？"}
    E -- 否 --> P["普通 TLS 透传"]
    E -- 是 --> T["完成客户端 TLS 握手，读取 HTTP 请求"]
    T --> Q{"请求满足缓存规则？"}
    Q -- 否 --> O["保留原始 URL 回源，直接转发"]
    Q -- 是 --> K["按完整 ID 查询索引，不以 URL 到期时间决定命中"]
    K --> H{"索引存在、在 TTL 内或小时受保护、图片与元数据可用？"}
    H -- 是 --> HIT["从磁盘流式读取并返回引擎"]
    H -- 否 --> F["使用完整原始签名独立回源，符合条件时复用空闲连接"]
    F --> STREAM["流式转发给引擎，响应不等待写盘"]
    F --> V{"响应状态、头部和传输方式允许缓存？"}
    V -- 否 --> N["跳过缓存，正常转发继续"]
    V -- 是 --> BUFFER["读取时逐块复制到受限内存"]
    BUFFER --> OK{"非空、正常 EOF、长度匹配且未超过大小或内存限制？"}
    OK -- 否 --> RELEASE["释放本次缓冲引用与额度，不登记 ID"]
    OK -- 是 --> QUEUE{"策略仍有效且后台队列有空位？"}
    QUEUE -- 否 --> RELEASE
    QUEUE -- 是 --> WRITE["后台使用独立临时文件写入并同步图片和元数据"]
    WRITE --> LOCK["获取发布锁并复核策略"]
    WRITE -- 写入失败 --> RELEASE
    LOCK --> VALID{"当前策略仍允许提交？"}
    VALID -- 否 --> DISCARD["丢弃临时文件"]
    VALID -- 是 --> EXISTS{"同 ID 已有有效缓存？"}
    EXISTS -- 是 --> DISCARD
    EXISTS -- 否 --> D["依次重命名图片与元数据，均成功后才登记 ID"]
    D -- 提交失败 --> DISCARD
    D -- 成功 --> FINISH["释放发布锁，释放缓冲引用与额度"]
    DISCARD --> FINISH
```

图中的“完整”按 HTTP 传输判断。声明了 `Content-Length` 的响应必须收齐指定字节，分块传输必须正常结束。HTTP/1.x 若只靠关闭连接表示结束，代理无法区分正常结束和中途断流，因此仅转发，记录 `store_skipped reason=response_unframed`。空响应记录 `empty_body`。代理不会解码图片，无法验证上游文件本身是否完好，也无法撤回已流式转发给引擎的字节。升级不会追溯判断旧文件当初的传输方式。

图片与元数据分别重命名，两次操作都成功后才更新索引。发布锁保证读取不会看到提交中间状态。序列化后的元数据超过 33 KiB 时，后台放弃提交并记录 `store_skipped reason=metadata_size_limit`，不影响转发。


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

快照中的 `started_at`、`updated_at` 使用 UTC；`enabled` 是配置开关，`active` 表示当前具备拦截缓存条件，`bypass_reason` 说明当前未启用缓存的原因。`directory`、`ttl`、`pinned_hours` 是当前策略，`indexed_files` 是当前内存索引条目数。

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
| `miss_connections` / `miss_reused_connections` | 未命中后获取回源连接的次数 / 其中拿到已使用过的连接的次数 |
| `upstream_errors` / `upstream_canceled` | 收到回源响应头前失败的总次数 / 其中因请求上下文取消而失败的次数 |
| `upstream_read_errors` | 收到响应头后读取上游响应体失败的次数 |
| `cache_writes` / `duplicate_writes_skipped` | 成功提交新缓存 / 同 ID 已有有效缓存而丢弃重复下载的次数 |
| `cache_queued` | 完整响应已成功交给后台写盘的次数，不代表已提交磁盘 |
| `cache_memory_skipped` / `cache_queue_skipped` | 因缓冲内存额度不足 / 后台队列已满而跳过缓存的次数 |
| `cache_write_errors` | 缓存写入或提交失败次数 |
| `response_not_cacheable` / `incomplete_downloads` | 未命中回源后响应不符合缓存条件 / 缓存下载未完整结束次数 |
| `cached_response_bytes` / `upstream_response_bytes` | 分别从缓存和上游 HTTP 响应体实际读出供转发的字节数 |
| `bypass_connections` / `tls_handshake_errors` | 已确认目标域名的连接绕过次数 / 本地 TLS 握手失败次数 |

TLS 透传时无法读取图片请求，因此连接统计独立于请求统计，不参与命中率计算。功能关闭且 SOCKS5 客户端已在本地将域名解析成 IP 时，代理无法确认目标域名，此类连接也不纳入目标连接统计。

所有计数从本次缓存管理器启动开始累计，进程重启后清零，热加载不清零。启动时重新生成 `stats.json`：`started_at` 更新，`hits`、`misses`、`cache_writes` 等计数与命中率从零开始；旧快照不会作为累计计数读回。图片文件继续保留，`indexed_files` 按启动扫描结果重建。统计归零是正常行为，文件成为零字节或残缺 JSON 则不是预期行为。多个处理器引用同一策略文件时共享统计。切换缓存目录后，快照写入新目录，旧目录中的快照停止更新；判断新鲜程度应查看 `updated_at`。磁盘缓存本身仍按原有规则在重启后恢复。

`logRequests` 默认 `true`，控制 INFO 级别的逐请求日志，可热加载关闭。GOST 主配置的 `log.level` 需要为 `info` 或更低，才能看到这些事件。WARN 故障日志不受此开关影响。

| 事件 | 含义 |
| --- | --- |
| `hit` / `miss` / `bypass` | 命中、未命中或请求绕过缓存 |
| `upstream_response` | 回源响应状态、声明的长度及等待响应头的耗时 |
| `upstream_error` / `upstream_read_error` | 收到响应头前失败 / 读取响应体失败。可按 `reason` 区分请求取消、超时、意外 EOF 等原因 |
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

## Prometheus 指标与 Grafana 面板

图片缓存指标已接入 GOST 原生 `/metrics`。在 `/etc/gost/gost.yaml` 顶层配置，与 `services`、`log` 同级：

```yaml
metrics:
  addr: 0.0.0.0:9000
  path: /metrics
```

首次升级此功能需要替换二进制并重启。新版本已修复主配置重载时首次开启 metrics 漏启用代理统计的问题；之后可用 `supervisorctl signal HUP gost-proxy` 重载主配置。主配置重载会重建代理服务和缓存管理器，可能中断正在传输的请求并重置缓存计数；`image-cache.yaml` 的每 2 秒策略热加载不重建服务，也不清零计数。

抓取直接读取内存状态，不读取 `stats.json` 或扫描图片目录，不依赖 `statsInterval`、`logRequests`。HTTP/SOCKS5 引用同一个策略文件时只导出一份缓存统计。所有缓存指标带有策略文件绝对路径标签 `cache`。响应耗时直方图还带有 `result="hit"` 或 `result="miss"`，桶上界用 `le` 表示。`job`、`instance` 由采集端添加。图片 ID、签名 URL 和客户端地址均不加入缓存指标标签。缓存管理器退出时注销指标，重建后使用原标签重新计数。

```bash
curl --noproxy '*' -fsS http://127.0.0.1:9000/metrics | grep '^gost_image_cache_'
```

所有指标均以前缀 `gost_image_cache_` 开头。下表中的 Counter 都从当前缓存管理器启动开始累计：

| 指标后缀 | 类型 | 含义 |
| --- | --- | --- |
| `hits_total` / `misses_total` / `lookups_total` | Counter | 命中、未命中、两者合计 |
| `bypass_requests_total` / `bypass_connections_total` | Counter | 已解密请求绕过次数 / 目标 TLS 连接透传次数 |
| `upstream_requests_total` | Counter | 回源次数，包含未命中和绕过 |
| `miss_connections_total` / `miss_reused_connections_total` | Counter | 未命中回源获取连接的次数 / 其中复用连接的次数。连接获取失败不计，重试可能多次获取 |
| `upstream_errors_total` / `upstream_read_errors_total` | Counter | 获取回源响应头失败（含取消） / 读取响应体失败。HTTP 403 等状态不计入这两项 |
| `upstream_canceled_total` | Counter | `upstream_errors_total` 中由 `context.Canceled` 引起的次数，对应 `event=upstream_error reason=canceled` |
| `tls_handshake_errors_total` | Counter | 本地 TLS 握手失败次数 |
| `cache_queued_total` / `cache_writes_total` | Counter | 成功交给后台的任务数 / 新缓存提交成功次数 |
| `duplicate_writes_skipped_total` | Counter | 已存在有效缓存而丢弃重复下载的次数 |
| `cache_write_errors_total` | Counter | 写盘或提交失败次数 |
| `cache_memory_skipped_total` / `cache_queue_skipped_total` | Counter | 缓冲额度不足 / 队列满而跳过缓存的次数 |
| `response_not_cacheable_total` / `incomplete_downloads_total` | Counter | 响应不符合缓存条件 / 缓存下载未完整结束次数 |
| `cached_response_bytes_total` / `upstream_response_bytes_total` | Counter | 从缓存 / 回源 HTTP 响应体读出的字节数 |
| `response_duration_seconds` | Histogram | 按命中和未命中分别统计成功转发的响应耗时，导出 `_bucket`、`_count` 和 `_sum`，仅在 Prometheus 中提供 |
| `enabled` / `active` | Gauge | 配置开关 / 当前具备缓存条件，值为 0 或 1 |
| `indexed_files` | Gauge | 内存索引条目数，过期清理前可能暂含过期条目 |
| `memory_limit_bytes` / `buffered_bytes` | Gauge | 当前图片缓冲额度 / 下载、排队及写盘合计占用的容量；不是进程 RSS |
| `pending_writes` | Gauge | 已入队且尚未处理完成的任务数，包含排队和正在写盘 |
| `ttl_seconds` / `max_file_size_bytes` | Gauge | 当前保留时间 / 单文件缓存大小上限 |
| `started_timestamp_seconds` | Gauge | 当前缓存管理器启动的 Unix 时间 |
| `hit_ratio` | Gauge | 当前管理器累计命中率，0～1；没有查询时为 0 |

GOST 通用的 `gost_service_requests_total` 按代理连接/handler 生命周期计数，不能代替图片 GET 次数。进程内存和 Go GC 仍使用原生的 `process_resident_memory_bytes`、`go_memstats_heap_alloc_bytes`、`go_memstats_heap_released_bytes`、`go_goroutines` 等指标。

采集配置示例见 [`examples/prometheus-image-cache.yaml`](../examples/prometheus-image-cache.yaml)，可加入 Prometheus 或 vmagent 的 scrape 配置。面板文件 [`examples/grafana-image-cache.json`](../examples/grafana-image-cache.json) 可在 Grafana 导入后选择 Prometheus 数据源（也可指向 VictoriaMetrics），再依次选择 remote_cluster、job、instance、cache。所有面板均按 remote_cluster 筛选；集群多选或选择 All 时，每个集群分别聚合和显示。面板使用 Classic JSON 格式和 `$__rate_interval`，配置方式参考 [Grafana JSON model](https://grafana.com/docs/grafana/latest/visualizations/dashboards/build-dashboards/view-dashboard-json-model/) 与 [Prometheus 变量说明](https://grafana.com/docs/grafana/latest/datasources/prometheus/template-variables/)。

面板默认集群为 beast04，应选择带 `remote_cluster` 标签的集中监控数据源。beast04 现有主 remote_write 的 write relabel 配置会加上 `remote_cluster="beast04"`，无需重复修改抓取配置；仅在 remote_write 阶段添加的标签不会出现在本地 Prometheus 原始样本中。

### 图表口径

- **命中响应耗时 / 未命中响应耗时** 各显示 P50、P75、P90、P95、P99，单位为毫秒。GOST 校验目标域名后、查缓存前开始计时，到代理读完整个响应体并正常完成下游写入调用为止。包含查找、读本地文件或回源、转发和下游写入等待，不含引擎到代理的建连与 TLS 握手，也不等待后台落盘。引擎实际收齐和解码时间需在引擎侧测量。
- 仅计入参与缓存查询且完整转发的 HTTP 200。已知长度时还要与实际读取字节数一致。未命中后因响应策略或资源上限跳过存储的完整 200 仍计入。请求绕过、403、断流、下游写入报错和已知取消均排除在外。分位数根据窗口内各实例的直方图桶合并估算，无样本时留空。升级前没有这些桶，旧日志无法补出相同口径的历史分位数。
- **缓存与回源响应体吞吐** 按实际读出的字节计算 B/s。回源包含未命中、解密后的 HTTP 绕过请求、非 200 的响应体以及中断前读到的字节，不含 HTTP 头部与 TLS 透传流量。两条曲线都无法证明客户端已收齐响应。
- **未命中回源连接复用率** 按 `miss_reused_connections_total` 和 `miss_connections_total` 的窗口增速相除。统计包括隧道内和跨隧道复用，衡量的是获取到的连接中有多少已经用过，与图片缓存命中率相互独立。
- **获取响应失败（含取消）** 与 **其中请求取消** 有包含关系，不能相加。取消表示 GOST 在收到回源响应头前观察到请求上下文取消，具体发起方需结合网关和引擎日志判断。面板用滑动窗口计算每秒速率，排查时从图上时间向前查看整个窗口的 `event=upstream_error` 日志。

常用 PromQL（多个实例先分别 `rate` 再求和；实际使用时加 job/instance/cache 筛选）：

```promql
# 最近 5 分钟命中率，百分比；没有查询时为 NaN，不伪装为 0% 命中
100 * sum(rate(gost_image_cache_hits_total[5m]))
  / sum(rate(gost_image_cache_lookups_total[5m]))

# 图片缓存查询 QPS（命中 + 未命中，不含绕过）
sum(rate(gost_image_cache_lookups_total[5m]))

# 回源 QPS
sum(rate(gost_image_cache_upstream_requests_total[5m]))

# 每个缓存管理器的缓冲占用率，百分比
100 * gost_image_cache_buffered_bytes / gost_image_cache_memory_limit_bytes

# 写盘积压
gost_image_cache_pending_writes

# 每秒从缓存读取、供转发的字节数
sum(rate(gost_image_cache_cached_response_bytes_total[5m]))

# 每秒从回源 HTTP 响应体读取、供转发的字节数
sum(rate(gost_image_cache_upstream_response_bytes_total[5m]))

# 每个集群命中和未命中的 P95 响应耗时（毫秒），保留 result 分组
1000 * histogram_quantile(0.95,
  sum by (remote_cluster, result, le) (rate(gost_image_cache_response_duration_seconds_bucket[5m]))
)

# 最近 1 小时因内存不足跳过的次数
sum(increase(gost_image_cache_cache_memory_skipped_total[1h]))
```

面板时间窗口的命中率应使用 Counter 的 `rate` 或 `increase` 计算，而不是直接展示启动以来的 `hit_ratio`。重启、主配置重载后 Counter 归零是正常行为，监控端保留已采集历史，`rate`/`increase` 能处理已观察到的计数重置；策略文件热加载不会重置 Counter。参见 [Prometheus rate](https://prometheus.io/docs/prometheus/latest/querying/functions/#rate)。

## 二进制和 Supervisor 发布

Supervisor 示例见 [`examples/supervisor-gost.conf`](../examples/supervisor-gost.conf)。将可执行文件路径、主配置路径、日志目录和运行用户对应到现有部署。GOST 运行用户需要能读取 CA 和私钥、读写缓存目录。

构建 Linux amd64 静态二进制：

```bash
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o gost-linux-amd64 ./cmd/gost
```

首次部署、引擎尚未信任 CA 时，发布分为两步：

1. 先升级 GOST 二进制、配置新的处理器类型，策略文件保持 `enabled: false`。更换二进制需要执行 `supervisorctl restart gost-proxy`；若 Supervisor 配置发生变化，则先 `supervisorctl reread`、`supervisorctl update`。确认原有代理下载正常。
2. 引擎镜像加入并信任 CA 后，先用一台测试引擎验证真实图片下载、同 ID 不同签名的缓存复用、重启后的缓存恢复，再将生产策略改为 `enabled: true`。策略约 2 秒内生效，无需重启 Supervisor/GOST。

旧二进制不支持 `pinnedHours`。升级时可先替换二进制并重启，再热加载保护名单。如果目标目录即将过期，请提前备份，并在旧进程停止后、新进程启动前写好名单。回退旧版前请备份受保护目录并移除该字段。

已有部署升级时，先备份并保留当前主配置、策略、CA 和缓存目录，替换二进制后重启 Supervisor 程序（ZIP 示例程序名为 `gost-proxy`，自定义部署使用实际名称）。`maxMemorySize` 是新版可选字段，省略时默认 256 MiB；升级完成后调整额度可热加载。不要用安装包的默认 TTL、大小上限和证书覆盖现场配置。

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
