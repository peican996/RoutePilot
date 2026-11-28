# RoutePilot C7 审计 · 子报告 3：网络协议与 SSRF 深度复测

- **基线**：`3f1ee3e0ca07bc3442d978207327fdc31e3d2d2c`（工作区干净；`39ca02c..HEAD` 仅新增 `audit/*.md`，源码与 C6 基线一致）
- **审计对象**：`internal/subscription`（订阅下载：URL→DNS→拨号→重定向→响应体→解析）、`internal/kernel/update.go`（内核升级下载）、`internal/kernel/api.go`（本机内核控制 API）
- **性质**：只读审计。**仓库零改动**（`git status --short` 为空）。所有实测在 `%TEMP%\a3sub` 独立 module 中进行（复制 `fetch.go` / `guard.go` 源码 + 自写探针测试），未 `git add`、未写入仓库。
- **红线遵守**：全部请求只打 `127.0.0.1` 上的 `httptest`；DNS 一律用注入的 `resolve`；**未对任何外网地址发起请求**。
- **与 C6 的关系**：C6 `audit/agent-3.md` 结论"应用侧 SSRF 主链路未发现绕过"——本报告**用更狠的手法复核后确认该结论成立**（未推翻），但**推翻了 C6 的两条具体判断**（见 §0.3 表）并把 C6 的 P2「YAML 深嵌套栈溢出」替换为一条**实测可复现的 CPU DoS**。

## 0.1 复测方法（为什么能拿到 C6 没拿到的证据）

C6 的多数判断是读码推断。本次把 `fetchDeps` 的三个注入点（`resolve` / `dialTCP` / `timeout`）全部接管：

- `resolve` 注入 → 可构造任意 DNS 应答（混合解析、私网、阻断、阻塞）；
- `dialTCP` 注入 → 可把任意"已校验 IP"改投到本地 `httptest` 监听，**从而在不碰外网的前提下走完真实拨号逻辑**；
- 另外用 `httptest.NewUnstartedServer` + 自签证书 + `GetConfigForClient` 抓 ClientHello（SNI/ALPN）。

临时 module 结构：

```
%TEMP%\a3sub\go.mod                       module a3sub（yaml.v3 走本地 modcache，GOPROXY=off）
%TEMP%\a3sub\subscription\{fetch,guard}.go  仓库源码原样复制（未修改一个字节）
%TEMP%\a3sub\subscription\a3_probe_test.go  自写探针（12 组）
%TEMP%\a3sub\kernelapi\api.go             仓库 internal/kernel/api.go 原样复制（仅改 package 名）
%TEMP%\a3sub\cmd\{nest,yamlprobe,validkeys,memamp,dial}  独立进程探针
```

## 0.2 执行命令与结果

| # | 命令 | 结果 |
|---|---|---|
| 1 | `go version` | `go1.27.3 windows/amd64` |
| 2 | `git log --oneline -3` / `git status --short` | `3f1ee3e docs(audit): C6…`；工作区干净 |
| 3 | `go test ./internal/subscription/ -count=1`（仓库，基线） | `ok routepilot/internal/subscription 1.937s` |
| 4 | `go test ./subscription/ -run TestA3URLMatrix` | 38 条字面量/畸形 URL 全部符合预期（详见 §2） |
| 5 | `go test ./subscription/ -run TestA3MixedDNSBothOrders` | 4 种混合解析顺序**全部拒绝**，目标服务 0 命中 |
| 6 | `go test ./subscription/ -run TestA3RedirectHops` | 0/1/5 跳成功，6 跳 `ErrTooManyRedirects` |
| 7 | `go test ./subscription/ -run TestA3FirstHopUserInfoAuth` | `Authorization: Basic YWxpY2U6c2VjcmV0` **被发出**（C6 判断错误） |
| 8 | `go test ./subscription/ -run TestA3PerHopResolveAndConnReuse` | 同源 3 跳：resolve **仅 1 次**、拨号 **1 次**（连接复用） |
| 9 | `go test ./subscription/ -run TestA3CrossPortAndSubdomainResolve` | 换端口/换子域：resolve 2 次、拨号 2 次（重新校验） |
| 10 | `go test ./subscription/ -run TestA3BodyLimits` | CL 超限/无 CL chunked/gzip 炸弹 100MiB 全部 `ErrResponseTooLarge`，gzip 炸弹 **20.5ms** 内截止 |
| 11 | `go test ./subscription/ -run TestA3Timeouts` | 响应头挂死 400ms 断、慢速滴流 500ms 断、resolve 阻塞 301ms 返回 |
| 12 | `go test ./subscription/ -run TestA3TLSMinVersion` | 服务端只给 TLS1.0/1.1 + `insecure=true` → `protocol version not supported`（MinVersion 生效） |
| 13 | `go test ./subscription/ -run TestA3TLSSNI` | `SNI="public.test"`、`alpn=[]`（未开 h2） |
| 14 | `go test ./subscription/ -run TestA3NipIOAndBoundary` | nip.io→127.0.0.1 被拦；恰好 8MiB 放行；空响应报错 |
| 15 | `go test ./kernelapi/ -run TestLocalAPISquat` | 占位进程收到 `Authorization: Bearer deadbeefcafe` |
| 16 | `go test ./kernelapi/ -run TestLocalAPIReadAll` | 25MiB 非法响应体**全量读入**（HeapAlloc +25.0MiB） |
| 17 | `go run ./cmd/nest deepflow 500000` / `yamlprobe flow 500000` | 50 万层：`yaml: exceeded max depth of 10000`，**5ms 返回，不崩** |
| 18 | `yamlprobe keys 20000/40000/80000/160000` | 0.74s / 3.59s / 26.2s / **95.9s**（超线性） |
| 19 | `go run ./cmd/validkeys 1000` | 合法 `proxies` + 1000 个多余 key → `nodes=1`，**解析成功**（可落盘） |
| 20 | `go run ./cmd/memamp` | 8MiB 订阅 → `nodes=79238`、`HeapAlloc 8.4→270.9 MiB`（**32.1×**） |
| 21 | `go run ./cmd/dial` | `[::7f00:1]/[2002:7f00:1::]/[fd00:ec2::254]` 在本机"连接成功"——实为 `Meta` 虚拟网卡（Clash/mihomo TUN 默认 ULA 段 `fdfe:dcba:9876::1/126`）吞掉，收不到任何字节 |

## 0.3 结论摘要

| 等级 | 数量 | 编号 |
|---|---|---|
| P0 | 0 | — |
| P1 | 0 | — |
| P2 | 1 | A3-01（yaml.v3 唯一键 O(n²) → 单个 8MiB 订阅可让单核满载约 40–90 分钟，不可取消、可持久化） |
| P3 | 6 | A3-02 ~ A3-07 |

**C6 结论复核表**

| C6 判断 | 本次结论 | 依据 |
|---|---|---|
| "应用侧 SSRF 主链路未发现绕过" | **确认成立**（未推翻） | 38 条字面量 + 4 种混合 DNS + 6 类重定向 + 逐跳复检，全部拦在预期位置 |
| "重定向绕过 SSRF 已修复" | **确认** | 6 跳拒绝；跨站 0 命中；https→http 拒绝 |
| A3-03【P2】"8MiB 深嵌套 YAML → 栈溢出 fatal，不可 recover" | **推翻（假阳性）** | yaml.v3 v3.0.1 扫描器有 `max_flow_level=10000` 硬上限：50 万层输入 **5ms 返回错误**，`Parse` 全程无 panic（`go run ./cmd/nest deepflow 500000`） |
| "`Del("Authorization")` 会把 Go 由 userinfo 生成的 Basic 头删掉 → 用户密码型订阅永远 401" | **推翻（假阳性）** | 实测服务端收到 `Basic YWxpY2U6c2VjcmV0`；该头由 `Transport` 在写请求时从 `URL.User` 生成，`Header.Del` 无效 |
| A3-04【P3】`::7f00:1`/6to4/Teredo 未被拦 | **确认缺口存在，但可利用性仍未证实** | URL 层确实放行；本机拨号被 TUN 接管，无法证明可达回环（§4.3） |

---

# 1. 问题清单

## A3-01【P2】yaml.v3 唯一键检查是 O(n²)：一个 8MiB 订阅可占满单核 40–90 分钟，且不可取消、可持久化

| 字段 | 内容 |
|---|---|
| 文件 | `internal/subscription/fetch.go`；上游库 `gopkg.in/yaml.v3@v3.0.1/decode.go` |
| 函数 | `Parse` → `parseClashConfig` → `yaml.Unmarshal`；库内 `(*decoder).mapping` |
| 代码位置 | `fetch.go:367-377`（`yaml.Unmarshal(body, &map[string]any)`）；`fetch.go:273-329`（`Parse` 全路径无 ctx、无超时、无规模限制）；yaml `decode.go:769-781`（唯一键双重循环）、`decode.go:341-345`（`uniqueKeys` 默认 true） |
| 描述 | yaml.v3 为检测重复键，对**每个 block/flow mapping** 做 `for i … for j := i+2 …` 的两两比较（`decode.go:773`）。成本是 O(k²)，k 为该 mapping 的直接键数。`Parse` 把它作用在**攻击者完全控制的 8MiB 响应体**上，且整条链**没有任何 ctx 检查**（`Fetch` 的 90s ctx、`maybeAutoRefresh` 的 60s ctx 都止于下载阶段，`Parse` 在 ctx 之外）。 |
| 触发条件 | 订阅（或 http 订阅被 MITM）返回一份 YAML：顶层（或任一 mapping）放 ~80 万个唯一键，如 `k0: 1\nk1: 1\n…`。若同时带上合法的 `proxies:` 段，则解析**成功**，恶意原文被写入磁盘。 |
| 实际影响 | ① 实测 `100 万字节 / 16 万键 = 95.9 秒`；`8MiB ≈ 83 万键`，按实测二次外推 **≈ 40–90 分钟单核 100%**，期间：添加/刷新订阅的 UI 调用直接挂住、自动更新协程被独占（10 分钟 ticker 全部错过）、`Quitting()` 也无法中断；② 若文档同时合法（`proxies` 非空），解析最终成功 → `writeSubscriptionFiles` 落盘（`service.go:4585`）→ **每次启动 `loadSavedSubscription`（`service.go:4501`）再解析同一份文件**，形成"重启即卡死一小时"的持久化 DoS；③ 与 `40 万键/1.6MB` 的实测曲线一致，攻击成本极低（一个 8MB 静态文件）。 |
| 根因 | 只限制了字节数（8MiB），把"内容不可信"理解为"可能格式不对"，没考虑"格式对但规模畸形"；同时误以为库层有深/宽限制（库只限制了**深度** 10000，没有限制**宽度**）。 |
| 修复建议 | ① 在 `Parse` 入口做**结构预算**：先用 `yaml.Node`（解析线性，实测 4 万键 33ms）遍历一遍，统计 `maxDepth / 总节点数 / 单 mapping 键数`，超阈值（如单 mapping > 5000 键、总节点 > 20 万）直接拒绝；② 或改用 `yaml.NewDecoder` + `KnownFields` 逐节点流式处理，避免整树装载；③ 给 `Parse` 传入 ctx 并在遍历中定期 `ctx.Err()`；④ `Fetch` 层把 `Parse` 放进可取消的后台任务，UI 可中止。 |
| 测试方案 | 单测（本报告未改仓库）：`TestParseRejectsWideMapping`，body = `proxies:[…]` + `strings.Repeat("k: 1\n")` 的 5 万键，断言 200ms 内返回 error。 |
| 置信度 | **已实测（高）**：20k=0.74s、40k=3.59s、80k=26.2s、160k=95.9s（同一份 `yaml.Unmarshal(map[string]any)`）；端到端 `doWithDeps+Parse` 用 389KB 实测 3.48s。8MiB 全量未跑满（预计 40–90 分钟），趋势按最短二次拟合外推。 |
| 与 C6 关系 | **替代 C6 A3-03**：C6 的"深嵌套→栈溢出"被证伪，但"8MiB 能造成 DoS"的结论方向正确、机制错了；C6 计入的 RP 编号不应重复计数，本条为新的独立技术根因。 |

## A3-02【P3】带 `user:pass@` 的订阅一旦发生**相对重定向**必然失败（可用性回归，且 C6 对它的描述是错的）

| 字段 | 内容 |
|---|---|
| 文件 | `internal/subscription/guard.go` / `fetch.go` |
| 函数 | `redirectAllowed`（`next.User != nil` 即拒）/ `doWithDeps`（`current.Parse(loc)`） |
| 代码位置 | `guard.go:244-247`；`fetch.go:105-116`；`fetch.go:86`（`req.Header.Del("Authorization")`） |
| 描述 | 两个独立事实：① `Del("Authorization")` **对 userinfo 无效**——该头是 `net/http.Transport` 在写请求时从 `req.URL.User` 现算的，实测服务端收到 `Basic YWxpY2U6c2VjcmV0`，所以 C6 的"永远 401"不成立；② 反过来，`url.URL.ResolveReference` 对**相对** `Location` 会**继承 base 的 User**（实测 `http://alice:secret@public.test:PORT/a` + `Location: /b` → `http://alice:secret@public.test:PORT/b`，`user!=nil:true`），随即被 `redirectAllowed` 以"重定向目标携带 userinfo"拒绝。 |
| 触发条件 | 订阅地址形如 `https://user:pass@panel.example.com/api/v1/client/subscribe?token=…`，而面板返回任意 301/302（http→https 跳转、加尾斜杠、CDN 归一化都会触发）。 |
| 实际影响 | 这类订阅**永远拉取失败**，错误信息是"重定向目标携带 userinfo"，用户完全无法理解；不构成凭据泄漏（请求被拒，第二跳未发出，实测第三方 0 命中）。 |
| 根因 | `redirectAllowed` 把"目标 URL 字面量里写了 userinfo"与"从 base 继承来的 userinfo"混为一谈；没有在 `next.User == current.User` 时豁免。 |
| 修复建议 | 拒绝前先比较：`if next.User != nil && next.User.String() != current.User.String() { 拒绝 }`；或在 `current.Parse(loc)` 后执行 `next.User = nil` 并显式沿用首跳 `Authorization`（首跳与同站目标同源，凭据不跨站）。 |
| 测试方案 | 表驱动：base 带 userinfo + `Location: /b`、`Location: //same.host/b`、`Location: https://same.host/b`、`Location: https://u:p@same.host/b` 四例，断言前两例允许、后两例（不同 userinfo）拒绝。 |
| 置信度 | **已实测（高）**：`TestA3FirstHopUserInfoAuth`、`TestA3RelativeRedirectInheritsUserInfo`。 |
| 与 C6 关系 | **推翻 C6** §5"userinfo 首跳携带凭据…导致永远 401"的因果描述（401 不会发生，Authorization 照发）；本条为替代结论。 |

## A3-03【P3】本机内核 API 客户端：响应体 `io.ReadAll` 无上限 + 端口被抢占时 secret 明文外泄

| 字段 | 内容 |
|---|---|
| 文件 | `internal/kernel/api.go`；`service.go` |
| 函数 | `(*Client).do`；`NewClient`；`pickPort` / `randomSecret` |
| 代码位置 | `api.go:64`（`io.ReadAll(resp.Body)`，**无 LimitReader**）；`api.go:22-28`（`http://` 明文 + `Timeout:10s`）；`api.go:52-54`（`Authorization: Bearer <secret>`，走 header，非 query）；`service.go:584-604`（`randomSecret` 32 字节 / `pickPort` 先 bind 再 close）、`service.go:680-682` |
| 描述 | ① `do` 对响应体没有任何大小上限，`/connections`、`/proxies` 这类接口由内核返回，一旦内核被替换/被伪造即可把应用内存打满；② `pickPort` 用"bind 成功即认为可用"选端口，选完立刻 `Close`，mihomo 真正监听要等到进程起来——这个窗口里任何本机进程都能抢占；抢占者收到的第一件事就是 `Authorization: Bearer <secret>`（实测）。 |
| 触发条件 | 同机低权限进程在应用启动瞬间抢占 `127.0.0.1:9090`（或 `pickPort` 探测后被抢占），或内核被替换为恶意/异常实现。 |
| 实际影响 | ① secret 泄漏给本机进程：secret 是 256 bit，无法暴力猜，泄漏后该进程可读写本机内核 API（切节点、读连接列表、改配置路径），属**同机提权链的一环**；② 无上限读：实测 25MiB 响应被完整读入（HeapAlloc +25.0MiB），可持续推高直至 OOM。注意：这是**本机**信任边界问题，不是远程 SSRF。 |
| 根因 | 认为"127.0.0.1 就是可信"；端口选择与端口使用之间存在 TOCTOU；`do` 未复用订阅链已有的 `LimitReader` 习惯。 |
| 修复建议 | ① `io.ReadAll(io.LimitReader(resp.Body, 8<<20))`（与订阅链一致）；② 端口不预选：让 mihomo 用 `external-controller: 127.0.0.1:0` 不可行（mihomo 不支持），改为启动后从 `/version` 的响应校验 `Meta:true` 且 `version` 前缀匹配；③ 或在 API 端口上先用一个"哨兵握手"确认对端是 mihomo 再发 secret；④ 至少把 secret 从 `Authorization` 改为 mihomo 支持的 `?secret=` 是不对的（会进日志），保持 header 是对的。 |
| 测试方案 | 单测：`httptest` 返回 25MiB，断言 `do` 返回 `ErrResponseTooLarge`；端口抢占用 `net.Listen` 占用后再 `NewClient`，断言首个请求**不携带** secret（修复后）。 |
| 置信度 | **已实测（高）**（`kernelapi` 两个用例）。 |
| 与 C6 关系 | 新增（C6 未覆盖 `api.go`）。 |

## A3-04【P3】8MiB 响应体在解析层放大 32 倍常驻内存，`configgen.deepCopy` 再翻一倍

| 字段 | 内容 |
|---|---|
| 文件 | `internal/subscription/fetch.go`；`internal/configgen/gen.go` |
| 函数 | `Parse` / `collectClashMeta`；`Build` → `deepCopy` |
| 代码位置 | `fetch.go:284-292`（整棵树装进 `res.Config` 并常驻）、`fetch.go:380-418`（每个节点再建一个 `NodeInfo`）；`gen.go:131-148`（`deepCopy` 递归复制整棵树）、`gen.go:184-194` |
| 描述 | 8MiB 的 `proxies` YAML 解析后**常驻约 271MB**（32.1×，`map[string]any` + `reflect` 开销 + `NodeInfo` 副本），`Build` 时 `deepCopy` 再复制一份，峰值约 540MB；`res.Raw`（8MiB）与 `ProviderContent` 另计。 |
| 触发条件 | 用户添加一个"节点极多/字段极长"的订阅；或 MITM 的 http 订阅。 |
| 实际影响 | 32 位进程会直接 OOM；64 位进程在 4GB 机器上会造成明显卡顿/换页。单次性，不持久（不改变安全边界，但可被用作本地资源耗尽）。 |
| 根因 | 没有"解析后驻留规模"预算；`deepCopy` 是整树深拷贝而非按需视图。 |
| 修复建议 | 与 A3-01 合并处理：解析阶段统计节点数/字段总长，超阈值拒绝；`Build` 改为浅拷贝 + 白名单字段重建（反正 `sanitize` 也是字段级操作）。 |
| 测试方案 | `memamp` 探针（本报告已跑）：断言 8MiB 输入 HeapAlloc 增量 < 100MiB。 |
| 置信度 | **已实测（高）**：`nodes=79238`，`HeapAlloc 8.4→270.9 MiB`。 |
| 与 C6 关系 | 与 C6 A3-03 同族但机制不同（C6 讲崩溃，本条讲内存放大），不重复计数。 |

## A3-05【P3】注释声称"每一跳都会重新解析域名"，实际同源重定向复用连接、不重新 resolve

| 字段 | 内容 |
|---|---|
| 文件 | `internal/subscription/fetch.go` / `guard.go` |
| 函数 | `doWithDeps` 循环 + `guardedDialContext` |
| 代码位置 | `fetch.go:109-110`（注释"域名/IP 还会在拨号时重新解析"）；`guard.go:188-207`（`DialContext` 只在建连时执行） |
| 描述 | `http.Transport` 以 `host:port` 为键复用连接。实测同源 3 跳：`resolve` **只被调用 1 次**、`dialTCP` **1 次**；换端口或换子域才变成 2 次（重新解析+重新校验）。也就是说"逐跳重新校验"只在**换 authority** 时发生。 |
| 触发条件 | 同源（同 host:port）多次 302。 |
| 实际影响 | **不构成 SSRF 绕过**：复用的连接本身就连在已校验的公网 IP 上，攻击者无法借此把流量导到内网；只是与注释不符，且若未来引入"允许跨站跳转"或"按域名做 allowlist"的改动，这条假设会变成真正的漏洞。 |
| 根因 | 注释描述的是"每跳重跑 URL 校验"（这部分是真的，`fetch.go:111`），被误读成"每跳重新 DNS"。 |
| 修复建议 | 改注释为"每跳重跑 URL 校验；换 authority 时重新解析并校验 IP"；若要求严格逐跳校验，可每跳 `Transport.CloseIdleConnections()` 或在 `CheckRedirect` 里禁用复用（代价是每跳多一次 TCP/TLS）。 |
| 测试方案 | `TestA3PerHopResolveAndConnReuse`（本报告已写），断言 resolve 计数。 |
| 置信度 | **已实测（高）**。 |
| 与 C6 关系 | 新增（C6 未测连接复用）。 |

## A3-06【P3】内核升级：`extractMihomo` 200MB 全量驻留 + `validateDownloadURL` 不限端口/userinfo

| 字段 | 内容 |
|---|---|
| 文件 | `internal/kernel/update.go` |
| 函数 | `extractMihomo` / `validateDownloadURL` / `DownloadCore` / `fetchCoreZip` |
| 代码位置 | `update.go:905`（`io.ReadAll(io.LimitReader(rc, 200<<20))`）、`update.go:539-562`（`buf.Bytes()` 累积 200MB）、`update.go:464-477`（只校验 scheme+hostname）、`update.go:487-493`（镜像前缀拼接） |
| 描述 | ① 下载的 zip（≤200MB）与解压出的 exe（≤200MB）**同时驻留内存**，峰值 ~400MB，且 `DownloadCore` 逐候选重试时旧的 `data` 尚未释放；② URL 校验只看 `Scheme=="https"` 与 `Hostname()` 白名单，**端口与 userinfo 不限**（`https://github.com:8443/...`、`https://u:p@objects.githubusercontent.com/...` 都放行）。 |
| 触发条件 | 正常升级（内存峰值）；URL 校验缺口需先控制 release JSON（MITM/账号接管），但摘要校验要求攻击者能伪造 sha256 → 实际不可利用。 |
| 实际影响 | 内存放大（低配机器升级时可能 OOM）；URL 缺口被 sha256 摘要与 https 证书双重兜住，**未发现可利用路径**。 |
| 根因 | 只对"能不能执行"做了 fail-closed（摘要+PE），没对"内存占用"设预算。 |
| 修复建议 | 解包改为流式写临时文件（`zip.File.Open` → `io.Copy` 到文件，边写边算 sha256），避免两份 200MB 同时驻留；`validateDownloadURL` 追加 `u.Port()==""` 与 `u.User==nil`。 |
| 测试方案 | 单测：构造 200MB 全零 zip（压缩后很小），用 `testing.AllocsPerRun` 或 `runtime.MemStats` 断言峰值 < 250MB。 |
| 置信度 | 静态推断（高，代码直读）；内存峰值未实测（会真下载，超范围）。 |
| 与 C6 关系 | 与 C6 agent-4 的下载链结论不冲突，属补充。 |

## A3-07【P3】IPv4-compatible / 6to4 / Teredo 仍未被 `checkPublicIP` 覆盖（维持 C6 A3-04，但补了可达性实测）

| 字段 | 内容 |
|---|---|
| 文件 | `internal/subscription/guard.go` |
| 函数 | `checkPublicIP` / `blockedCIDRs` |
| 代码位置 | `guard.go:64-78`、`guard.go:128-147` |
| 描述 | `[::7f00:1]`、`[::127.0.0.1]`、`[2002:7f00:1::]`、Teredo `2001::/32` 均 `IsGlobalUnicast()==true` 且不在 `blockedCIDRs` → **URL 层放行**（实测）。 |
| 触发条件 | `http://[::7f00:1]/`、`http://[2002:7f00:1::]/`。 |
| 实际影响 | 本机实测（Windows 11，`Meta` 虚拟网卡在线）：所有 v6 目标连接都被 TUN 接口 `fdfe:dcba:9876::1/126` 接受后静默丢弃（能 `Write` 成功、读超时），**无法证明可达回环/内网**；`[::ffff:127.0.0.1]` 归一为 v4 后被正确拒绝（refused）。故维持"规则缺口存在、可利用性低"。 |
| 根因 | 按 RFC 6890 表挑选，漏了过渡机制地址段。 |
| 修复建议 | `blockedCIDRs` 追加 `2002::/16`、`2001::/32`、`::/96`（注意 `::1`/`::` 已被前面的 loopback/unspecified 先拦）。 |
| 测试方案 | 在 `TestCheckPublicIPRanges` 的 blocked 表加 `"::7f00:1"`、`"2002:7f00:1::"`。 |
| 置信度 | 规则缺口：**已实测**；可利用性：**未证实**（TUN 干扰）。 |
| 与 C6 关系 | 与 C6 A3-04 重合（同一结论），不重复计数；本条新增"本机拨号实测"证据。 |

---

# 2. 实测矩阵

> "对应测试是否存在"指**仓库现有测试**；本报告的探针在 `%TEMP%`，未入库。

## 2.1 IP / 主机字面量（`validateSubscriptionURL`）

| 输入 | 期望 | 实际 | 结论 | 现有测试 |
|---|---|---|---|---|
| `http://127.0.0.1/` | 拒绝 | `ErrBlockedAddress` | 拦 | 有 |
| `http://localhost/` `LOCALHOST` `localhost.` `a.localhost` | 拒绝 | 同上 | 拦 | 有 |
| `http://localhost../` | 拒绝 | **URL 层放行**（`host="localhost.."`），靠 DNS/拨号兜底 | 兜底拦 | 无 |
| `http://10.0.0.1/` | 拒绝 | 拦 | 拦 | 有 |
| `http://172.15.255.255/` | 放行 | 放行 | 正确边界 | 无 |
| `http://172.16.0.1/` `http://172.31.255.255/` | 拒绝 | 拦 | 拦 | 有（16.1.1） |
| `http://172.32.0.1/` | 放行 | 放行 | 正确边界 | 无 |
| `http://192.168.0.1/` | 拒绝 | 拦 | 拦 | 有 |
| `http://[::1]/` | 拒绝 | 拦 | 拦 | 有 |
| `http://[::ffff:127.0.0.1]/` | 拒绝 | 拦（归一为 `127.0.0.1`） | 拦 | **无** |
| `http://[::ffff:169.254.169.254]/` | 拒绝 | 拦（归一为 `169.254.169.254`） | 拦 | **无** |
| `http://[::ffff:8.8.8.8]/` | 放行 | 放行 | 正确 | **无** |
| `http://[fe80::1]/` `http://[fd00:ec2::254]/` | 拒绝 | 拦 | 拦 | 有/无 |
| `http://[::7f00:1]/` `http://[2002:7f00:1::]/` Teredo | 拒绝 | **放行** | **缺口**（A3-07） | 无 |
| `http://2130706433/` `0x7f000001` `0x7f.1` `0177.0.0.1` `127.1` | 拒绝 | 拦（`isNumericHost`） | 拦 | 部分 |
| `http://127.0.0.1./` `0x7f000001./` | 拒绝 | 拦 | 拦 | 无 |
| `http://1.2.3.4.nip.io/` | URL 层放行 | 放行 | 预期（靠 DNS） | 无 |
| `http://127.0.0.1.nip.io/`（注入解析=127.0.0.1） | 拒绝 | 拨号阶段 `ErrBlockedAddress: 127.0.0.1` | 拦 | 无 |
| `http://evil.com\@127.0.0.1/` | 拒绝/无法解析 | `net/url: invalid userinfo` | 拦 | 无 |
| `http://127.0.0.1%2f@evil.com/` | 放行（host=evil.com） | 放行，`host="evil.com"` | 无差分 | 无 |
| `http://evil.com#@127.0.0.1/` | 放行（host=evil.com） | 放行，fragment 被丢弃 | 无差分 | 无 |
| `http://127.0.0.1%00.evil.com/` | 拒绝 | `invalid URL escape "%00"` | 拦 | 无 |
| `http://１２７.０.０.１/`（全角） | 拒绝 | URL 层放行 → DNS 失败/注入时 IP 校验拦 | 兜底拦 | 无 |
| 301 字符 host | 拒绝 | URL 层放行 → DNS `name too long` | 兜底拦 | 无 |

## 2.2 混合 DNS（同一域名同时答公网 + 私网）

| 顺序 | 期望 | 实际 | 结论 |
|---|---|---|---|
| 公网, 10.0.0.7 | 整体拒绝 | `ErrBlockedAddress: 10.0.0.7`，目标 0 命中 | 拦 |
| 10.0.0.7, 公网 | 整体拒绝 | 同上 | 拦 |
| 公网, fd00::1 | 整体拒绝 | `ErrBlockedAddress: fd00::1` | 拦 |
| `::ffff:公网`, `::ffff:192.168.1.1` | 整体拒绝 | `ErrBlockedAddress: 192.168.1.1` | 拦 |

## 2.3 重定向

| 输入 | 期望 | 实际 | 结论 | 现有测试 |
|---|---|---|---|---|
| 0/1/5 跳同源 | 成功 | 成功 | 通过 | 有（5 跳无） |
| 6 跳 | 拒绝 | `ErrTooManyRedirects（超过 5 次）` | 拦 | 有 |
| 自指循环 | 拒绝 | 同上 | 拦 | 有 |
| 跨站 `evil.test` | 拒绝且第三方 0 命中 | 拒绝，0 命中 | 拦 | 有 |
| 同源换端口 | 允许，重新解析+拨号 | 允许，resolve=2、dial=2 | 正确 | **无** |
| 子域 `sub.public.test` | 允许，重新解析+拨号 | 允许，resolve=2、dial=2 | 正确 | 有 |
| https→http | 拒绝 | `ErrInsecureRedirect` | 拦 | 有 |
| 302→`http://u:p@same.host/` | 拒绝 | `ErrBlockedAddress: 携带 userinfo` | 拦 | 有 |
| 首跳 `u:p@` + 相对 302 | 期望可用 | **被拒**（A3-02） | 可用性缺陷 | 无 |

## 2.4 响应体

| 输入 | 期望 | 实际 | 结论 | 现有测试 |
|---|---|---|---|---|
| `Content-Length: 8MiB+1` | 报错 | `ErrResponseTooLarge：声明 8388609 字节` | 拦 | 有 |
| 无 CL / chunked 8.75MiB | 报错 | `ErrResponseTooLarge：超过 8388608 字节` | 拦 | 有 |
| 恰好 8MiB | 放行 | 放行 `len=8388608` | 正确边界 | **无** |
| gzip 炸弹（1KB→100MiB） | 8MiB 处报错 | `ErrResponseTooLarge`，**20.5ms** | 拦，内存有界 | **无** |
| 空响应 | 报错 | `订阅返回空内容` | 拦 | 无 |

## 2.5 超时

| 场景 | 预算 | 实际 | 结论 |
|---|---|---|---|
| 响应头挂死（sleep 3s） | 400ms | `context deadline exceeded` @400ms | 覆盖 |
| 慢速滴流（每 100ms 1 字节，声明 1000 字节） | 500ms | `context deadline exceeded` @500ms，**body 读取阶段也被覆盖** | 覆盖 |
| resolve 阻塞且不理会 ctx | 300ms | 301ms 返回（`Client.Timeout` 生效；**但拨号 goroutine 会滞留**到 resolve 返回） | 覆盖（有 goroutine 泄漏） |
| 生产默认 | 45s ctx + 20s 响应头 + 10s TLS 握手 + 10s dialer | 见 §4.5 | 无"读 body 无超时"路径 |

## 2.6 TLS

| 场景 | 期望 | 实际 | 结论 |
|---|---|---|---|
| 服务端只支持 TLS1.0/1.1 + `insecure=true` | 失败 | `remote error: tls: protocol version not supported` | `MinVersion: TLS12` 生效 |
| 抓 ClientHello | SNI=原域名 | `SNI="public.test"`、`alpn=[]` | SNI 正确（未被改成 IP）；**未协商 h2** |
| 自签证书 + insecure=false | 失败并提示 | `isTLSError` → 提示"可在订阅卡片上选择忽略证书校验" | 无自动降级（见 §4.4） |

## 2.7 解析层规模

| 输入 | 期望 | 实际 | 结论 |
|---|---|---|---|
| 10 万节点（10.4MB，超 Fetch 上限） | 成功 | 895ms / heap 339MiB | 32× 放大（A3-04） |
| 8MiB `proxies`（7.9 万节点） | 成功 | 613ms / heap **270.9MiB** | 32.1× 放大 |
| 单行 4MiB | 不崩 | 正常返回 | 无危害 |
| 深嵌套 flow 1 万层 | 成功 | `err=nil` | — |
| 深嵌套 flow 10 001 层 | 报错不崩 | `yaml: exceeded max depth of 10000` | **C6 栈溢出说法被证伪** |
| 深嵌套 flow 50 万层 | 报错不崩 | 同上，**5ms** | 同上 |
| 1 万键 / 2 万键 / 4 万键 / 8 万键 / 16 万键 | 线性 | 2ms / 0.74s / 3.59s / 26.2s / **95.9s** | **超线性（A3-01）** |
| 合法 proxies + 1000 多余键 | 成功 | `nodes=1`，解析成功 | 可落盘 → 持久化 DoS |

---

# 3. `guard.go` 防护规则逐条复核

| # | 规则 | 位置 | 复核结论 | 依据 |
|---|---|---|---|---|
| 1 | scheme 只允许 http/https | guard.go:101-103 | **仍有效** | `file/ftp/gopher` 实测拒绝 |
| 2 | 必须有 host | guard.go:104-106 | **仍有效** | `http:///path` 拒绝 |
| 3 | `localhost` / `*.localhost`（大小写、尾点归一） | guard.go:107-110 | **仍有效** | 4 种写法全拦；`localhost..` 由拨号兜底 |
| 4 | 主机含 `%` 视为 zone | guard.go:111-114 | **仍有效** | `[fe80::1%25eth0]` 拦截 |
| 5 | IP 字面量 → `checkPublicIP` | guard.go:115-118 | **仍有效** | 见 §2.1 |
| 6 | 数字形式主机（全数字/点、`0x`） | guard.go:119-123, 271-287 | **仍有效** | `2130706433`/`0x7f.1`/`0177.0.0.1`/`127.1`/尾点变体全拦 |
| 7 | `To4()` 归一 + 全局可路由判定 | guard.go:128-140 | **仍有效** | `::ffff:169.254.169.254` 拦、`::ffff:8.8.8.8` 放行 |
| 8 | 补充 CIDR 13 段 | guard.go:64-78 | **仍有效，有缺口** | `::7f00:1`/`2002::/16`/Teredo 未覆盖（A3-07） |
| 9 | 重定向目标不得带 userinfo | guard.go:245-247 | **有效但过严** | 相对重定向继承 base 的 user → 误杀（A3-02） |
| 10 | 禁 https→http 降级 | guard.go:248-250 | **仍有效** | 单测 + 本报告复核 |
| 11 | 只允许同站（相等或父子域，标签边界） | guard.go:251-253, 259-269 | **仍有效** | `evil-example.com`/`example.com.evil.test` 边界正确 |
| 12 | 每跳重跑 #1~#8 | fetch.go:105-113 | **仍有效** | 6 类重定向全拦 |
| 13 | 每跳重建 Header，删 Referer/Auth/Cookie | fetch.go:79-87 | **有效**（userinfo 例外） | 跨站 0 命中；但 `Del("Authorization")` 对 userinfo 无效（A3-02） |
| 14 | 最大 5 跳 | guard.go:20, fetch.go:102-104 | **仍有效** | 5 跳成功 / 6 跳报错 |
| 15 | 拨号前解析 + 全部 IP 校验 + 用校验后 IP 连接 | guard.go:152-208 | **仍有效**（本项是整条防线核心） | 混合 DNS 4 种顺序全拒；`dialTCP` 收到的 addr 恒为 IP |
| 16 | 声明长度 > 8MiB 拒绝 | fetch.go:125-127 | **仍有效** | 实测 |
| 17 | 实际读取 > 8MiB 报错（非截断） | fetch.go:128-134 | **仍有效** | chunked 8.75MiB 拒 |
| 18 | 空响应拒绝 | fetch.go:135-137 | **仍有效** | 实测 |
| 19 | 总超时 45s + 响应头 20s + TLS 10s | guard.go:44-59, 217-225 | **仍有效** | 缩短预算后实测三阶段都断 |
| 20 | TLS≥1.2；insecure 仅显式开启 | guard.go:220, fetch.go:157-171 | **仍有效** | TLS1.1 服务端被拒；无自动降级（`isTLSError` 只用于文案，唯一调用点 fetch.go:165） |
| 21 | `Proxy: nil`，不走系统代理 | guard.go:218 | **仍有效** | 代码直读；避免借本机代理绕过 |

**新增/未覆盖向量**

| 向量 | 现状 | 结论 |
|---|---|---|
| 同源重定向不重新 resolve | 连接复用 | 不构成绕过（A3-05） |
| 超宽 mapping（80 万键） | 无预算 | **P2 CPU DoS**（A3-01） |
| 8MiB 解析内存放大 32× | 无预算 | P3（A3-04） |
| 本机 API 响应无上限 / 端口 TOCTOU | 无防护 | P3（A3-03） |

---

# 4. 协议层问题逐条回答

## 4.1 `url.Parse` 与 `net.Dialer` 的解释是否会不一致？

**不会（已实测）**。逐例：

| 输入 | `url.Parse` | 结果 |
|---|---|---|
| `http://evil.com\@127.0.0.1/` | `net/url: invalid userinfo`（Go 在 authority 里禁止裸 `\`） | 直接报错，无差分 |
| `http://127.0.0.1%2f@evil.com/` | `host=evil.com user=127.0.0.1%2F` | 校验 evil.com，拨号 evil.com（同一 `url.URL` 对象） |
| `http://evil.com#@127.0.0.1/` | `host=evil.com`，`@127.0.0.1` 落在 fragment | 同上 |
| `http://127.0.0.1\x00.evil.com/` | `invalid control character in URL` | 报错 |
| 全角 `１２７.０.０.１` | `host=１２７.０.０.１` | 交给 DNS（必然失败）；即便注入 resolve，IP 也过 `checkPublicIP` |
| 301 字符 host | 放行 | DNS 层 `name too long`；注入 resolve 仍过 IP 校验 |

关键结构性原因：校验（`validateSubscriptionURL`）与拨号（`guardedDialContext`）**用的是同一个 `*url.URL`**，且拨号前把 `addr` 再 `SplitHostPort` 后**重新走一遍 `resolvePublicIPs`**，不存在"校验看 A、连接连 B"。此外 `net.Dialer` 的 `inet_aton` 式解析（`127.1`、`0177.0.0.1`、`0x7f.0.0.1`）在代码里**完全用不上**——因为拨号目标永远是 `ip.String()`（`guard.go:200`），不是主机名。

## 4.2 DNS rebinding / TLS SNI / 连接复用

- **rebinding 时间窗**：不存在。`guardedDialContext` 自己 resolve、自己校验、再用**校验过的 IP** 建连（`guard.go:193-205`）；域名不会被系统二次解析。校验对象是"全部解析结果"（`guard.go:170-174`），混合解析整体拒绝。
- **TLS SNI/Host 头**：**仍用原域名**——实测 `SNI="public.test"`（不是 `93.184.216.34`），`Host` 头由 `http.Request` 保留原样。这是必需的：若 SNI 变成 IP，几乎所有正常站点都会握手失败。因此 `guardedDialContext` 的实现是"按 IP 建连 + 保留域名做 TLS/HTTP 语义"，正确。
- **连接复用是否构成风险**：**不构成**。同源重定向复用连接（resolve 1 次），但复用的连接本就落在已校验 IP 上；换 authority（换端口/换子域）时 `Transport` 以 `host:port` 为键必然重连，实测 resolve=2、dial=2。另外本 Transport 因为 `TLSClientConfig` 非 nil，**ALPN 不协商 h2**（实测 `alpn=[]`），也就没有 h2 连接合并（coalescing）把不同域名塞进同一条连接的问题。

## 4.3 代理认证信息 / userinfo

- **首跳 `user:pass@`**：`req.Header.Del("Authorization")` **无效**，服务端实测收到 `Basic YWxpY2U6c2VjcmV0`（C6 结论相反）。凭据只发给用户自己填的那台主机，不构成泄漏。
- **跨跳**：绝对 URL 的 `Location` 若带 userinfo，被 `redirectAllowed` 拒（实测）；相对 `Location` 会从 base 继承 userinfo，也被同一规则拒——**不会带过去**，但会把合法订阅打成失败（A3-02）。跨站跳转本身先被 `sameSiteHost` 拒（第三方 0 命中）。

## 4.4 TLS

| 问题 | 结论 |
|---|---|
| `MinVersion: TLS12` 是否生效 | **生效**：服务端只给 1.0/1.1 时即便 `insecure=true` 也 `protocol version not supported` |
| `InsecureSkipVerify` 作用域 | **per-subscription**：`download(ctx,u,allowInsecure)` 传入，`newGuardedClient(insecure,…)` 每次新建 Transport（`guard.go:213-235`）；`allowInsecure` 来自 `subMeta.Insecure`（`service.go:4542-4550`） |
| "证书失败自动重试 insecure"是否彻底删除 | **已彻底删除**：`isTLSError` 唯一调用点 `fetch.go:165`，只用于拼装提示文案；`download` 在 `allowInsecure==true` 时**不会**再回退到别的模式 |
| `ServerName` 是否被误设 | **未设置**，走默认（= URL host），实测 SNI 正确 |

## 4.5 超时是否完整

| 层 | 覆盖范围 | 实测/结论 |
|---|---|---|
| `Client.Timeout`（= `deps.timeout`，默认 45s） | **整次 `Do`，包含读 body** | 慢速滴流 500ms 预算 → 500ms 断（确认覆盖 body） |
| `ctx`（45s，`fetch.go:72`，跨全部跳） | URL 校验后到 body 读完（含重定向循环） | 有效；`Do` 每跳新建但 ctx 共用 |
| `ResponseHeaderTimeout: 20s` | 等响应头 | 有效 |
| `TLSHandshakeTimeout: 10s` | 握手 | 有效 |
| `Dialer.Timeout: 10s`（`guard.go:57`） | TCP 建连 | 有效 |
| resolve | **由 `LookupIPAddr(ctx)` 的 ctx 控制** | 实测：即使 resolve 完全不理 ctx，`Do` 也会在 `Client.Timeout` 到点时返回（301ms），**但拨号 goroutine 会滞留**到 resolve 自己返回 |

**"读 body 阶段无超时"的路径：不存在**。唯一残留是"resolve 不理 ctx → goroutine 泄漏"，而生产实现是 `net.DefaultResolver.LookupIPAddr(ctx, host)`（`guard.go:47`），会响应 ctx。最坏阻塞（DNS 服务器不回包）：一次 `Fetch` ≈ 45s（ctx 与 `Client.Timeout` 同值，取小者），不会更久。

## 4.6 响应体无限增长点（逐个确认）

| 位置 | 上限 | 结论 |
|---|---|---|
| `subscription/fetch.go:128` | 8MiB（`LimitReader(max+1)` + 超限报错） | ✅ 有界（含 gzip 解压后流，实测） |
| `subscription/fetch.go:97`（重定向中间响应） | 4KiB 后丢弃 | ✅ |
| `kernel/update.go:145`（release JSON） | 8MiB `LimitReader` + `json.Decoder` | ✅ |
| `kernel/update.go:539-562`（zip 下载） | 200MiB（`done > maxCoreDownload` 即报错） | ✅（但驻留 200MB） |
| `kernel/update.go:905`（解包 exe） | 200MiB `LimitReader` + `io.ReadAll` | ⚠️ 有上限但**全量驻留**，与 zip 叠加 400MB（A3-06） |
| `kernel/api.go:64`（本机 API 响应） | **无** | ❌ 无上限（A3-03，实测 25MiB 全读入） |

## 4.7 DNS 查询阻塞

- `net.DefaultResolver.LookupIPAddr(ctx, host)` **受 ctx 控制**：Go 的纯 Go 解析器在 `ctx.Done()` 时关闭 UDP 连接并返回 `context deadline exceeded`。
- Windows 上 resolver 的默认超时：Go 自己控制（默认无独立超时，靠 ctx），**不依赖** Windows DNS 客户端超时（`dnsReadTimeout` 仅用于读单个包）。因此一次 `Fetch` 最坏 ≈ `deps.timeout`（45s），而不是 Windows 的 5s×重试次数。
- 实测补充：即便注入一个**完全不理 ctx** 的 resolve，`Do` 仍在 `Client.Timeout` 到点时返回（函数级 301ms），代价是 goroutine 滞留。

## 4.8 恶意订阅的 CPU/内存耗尽 —— 除深嵌套外的向量

| 向量 | 实测 | 结论 |
|---|---|---|
| **超多 key 的 mapping** | 16 万键/1.6MB → 95.9s；8MiB ≈ 83 万键 → 40–90 分钟 | **P2（A3-01，yaml.v3 唯一键 O(n²)）** |
| 10 万节点 `proxies` | 895ms，heap 339MiB | 32× 内存放大（A3-04 → P3） |
| 超长单行（4MiB 一行） | 无异常，毫秒级 | 无危害 |
| base64 解码炸弹（8MiB base64 → 6MiB 明文 → YAML） | 解码线性；真正成本仍在 YAML | 不构成独立向量 |
| `uriLines` 是否 O(n²) | `strings.Split` + 每行 `Index("://")`，线性；实测 20 万行 URI 毫秒级 | 否 |
| 深嵌套 | 10 000 层上限，超出立即报错 | **不成立（推翻 C6）** |

补充：`Parse` 全路径**没有 ctx**，`subscribe` 的 90s（`service.go:4538`）与 `maybeAutoRefresh` 的 60s（`service.go:5525`）**只覆盖下载**，解析阶段完全不受预算约束——这也是 A3-01 无法靠"用户点取消"缓解的原因。

## 4.9 HTTP 请求走私 / 头注入

**不成立**。出站请求只有 3 个字节级常量头（`User-Agent: clash-ua 常量`、`Accept: */*`，其余显式 `Del`），`fetch.go:83-87` 无任何用户/服务端输入进入 header。用户可控的 URL 走 `http.NewRequestWithContext`（Go 会拒绝含 `\r\n` 的 URL 并在写头时转义）。响应侧 `content-disposition` 仅经 `parseFilename` 存入 `Result.Name` → JSON → React 文本节点（`service.go:5470` 只做状态透出），不参与路径拼接（落盘用 `RawFileName` 的 sha256，`fetch.go:258-261`）。`api.go` 侧路径参数一律 `url.PathEscape`/`url.QueryEscape`（`api.go:149,158,231,243,280`）。

## 4.10 本机内核控制 API

| 问题 | 结论 |
|---|---|
| secret 怎么传 | **HTTP header** `Authorization: Bearer <64 hex>`（`api.go:52-54`），**不走 query**，因此不会被 mihomo 的 access log 记录成 URL |
| 熵 | `randomSecret()` 32 字节 `crypto/rand` → 64 hex = **256 bit**；随机源不可用则启动失败（fail-closed，`service.go:584-592`） |
| `http.Client` 超时 | `&http.Client{Timeout: 10s}`（`api.go:26`），叠加调用方 ctx |
| Transport 复用 | 默认 `http.DefaultTransport`（`hc` 未自定义）→ 复用连接；`CloseIdleConnections` 由 `Client.CloseIdleConnections` 暴露，调用点在内核停止/重启（避免复用旧进程连接） |
| 本机其他进程能否直接打 | **能**——`external-controller` 绑 `127.0.0.1:<pickPort>`，本机任何进程都可发起请求。没有 secret 只能拿到 401；但**抢注端口可拿到 secret**（A3-03，实测） |
| 响应体上限 | **无**（`api.go:64`，A3-03） |

## 4.11 降级 / 回退路径

- `download()` 的 TLS 失败提示：`isTLSError` → "HTTPS 证书校验失败，已中止…可在订阅卡片上选择「忽略证书校验」后重试"（`fetch.go:165-169`）。**只提示，不自动降级**。
- `downloadCandidates`：镜像优先 → 官方兜底（`update.go:487-493`），顺序为
  ①`validateDownloadURL(cand)` → ②`fetchCoreZip`（200MB 上限）→ ③`wantSize` 比对 → ④**sha256 摘要**（`update.go:615-620`）→ ⑤`extractMihomo` → ⑥`validatePE`。
  **摘要在解包之前**（`update.go:613-628`），镜像无法绕过；镜像只影响"从哪拿字节"，不影响"字节是否可信"。
- `extractMihomo` 的 `io.LimitReader(200MB)`：**在内存里累积**（`io.ReadAll` → 200MB 切片），加上 `data` 的 200MB，峰值 ~400MB（A3-06）。

---

# 5. 已排除的疑点（"我试了 X，失败，原因是 Y"）

| 手法 | 结果 | 原因 |
|---|---|---|
| `http://evil.com\@127.0.0.1/`（反斜杠 userinfo 差分） | 失败 | Go `url.Parse` 在 authority 里禁止裸 `\`，直接 `invalid userinfo`；不存在"某解析器认反斜杠"的路径 |
| `http://127.0.0.1%2f@evil.com/`（userinfo 里塞 IP） | 失败 | `Hostname()`=`evil.com`；校验与拨号共用同一 `*url.URL` |
| `http://evil.com#@127.0.0.1/`（fragment 伪造 host） | 失败 | fragment 不参与 `Host`；`Hostname()`=`evil.com` |
| NUL / 控制字符 / `%00` 注入 | 失败 | `url.Parse` 直接拒绝（`invalid URL escape` / `invalid control character`） |
| 十进制 / 十六进制 / 八进制 / 短点分 IP（`2130706433`、`0x7f.1`、`0177.0.0.1`、`127.1`） | 失败 | `isNumericHost` 全数字/点 + `0x` 前缀判定；且拨号目标恒为 `ip.String()`，`inet_aton` 语义根本不生效 |
| 尾点变体（`127.0.0.1.`、`0x7f000001.`、`localhost.`） | 失败 | `TrimSuffix(".")` 后再判；`localhost..` 由拨号阶段兜底 |
| 全角数字域名 | 失败 | DNS 阶段失败；注入 resolve 时结果仍过 `checkPublicIP` |
| 超长 host（301 字符） | 失败 | DNS `name too long`；注入 resolve 时仍过 IP 校验 |
| 混合 DNS（公网+私网，两种顺序、v4-mapped 混合） | 失败 | `guard.go:170-174` 对**全部**解析结果逐个 `checkPublicIP`，任一失败整体拒绝（实测 4 例，目标 0 命中） |
| `127.0.0.1.nip.io` 类"域名指向回环" | 失败 | 拨号前 resolve → `ErrBlockedAddress: 127.0.0.1` |
| gzip 炸弹（1KB → 100MiB） | 失败 | `Transport` 透明解压后 `LimitReader` 作用在**解压流**上，20.5ms 截止 |
| 慢速滴流（每 100ms 1 字节） | 失败 | `Client.Timeout` 覆盖 body 读取（500ms 预算 → 500ms 断） |
| 响应头挂死 | 失败 | `ResponseHeaderTimeout` + ctx |
| 6 跳 / 自指循环 | 失败 | `maxRedirects=5` + 45s 总预算 |
| 跨站 302 偷 token | 失败 | `sameSiteHost` 拒绝，第三方命中 0（且每跳重建 Header，无 Referer） |
| 深嵌套 YAML（50 万层） | 失败 | **yaml.v3 扫描器 `max_flow_level=10000`**，5ms 报错，不崩（推翻 C6） |
| 相对重定向带 userinfo（想把凭据带到下一跳） | 失败 | `redirectAllowed` 拒绝（副作用见 A3-02） |
| 借本机系统代理绕过 IP 校验 | 失败 | `Transport.Proxy = nil` |
| TLS 1.0/1.1 降级 | 失败 | `MinVersion: TLS12`，`insecure` 也不能突破 |
| h2 连接合并（不同 host 复用同一条已校验连接） | 失败 | `TLSClientConfig` 非 nil → 不协商 h2（实测 `alpn=[]`） |
| 用 `user:pass@` 做鉴权的订阅"永远 401"（C6 说法） | **C6 说法错误** | 实测 `Authorization: Basic …` 正常发出 |
| v6 过渡地址（`::7f00:1`/6to4/Teredo）打回环 | **未能证实** | 本机 `Meta` TUN 网卡（`fdfe:dcba:9876::1/126`）接管所有 v6，连接"成功"但零字节返回；无法据此判定可达 |

---

# 6. 待验证项

1. **A3-01 全量计时**：8MiB / ≈83 万键的实际耗时（预计 40–90 分钟，本报告只跑到 1.65MB/95.9s）。建议在独立进程 + `timeout` 下补测，并同时观测 `deepCopy` 阶段。
2. **A3-01 持久化链**：把"合法 proxies + 83 万键"的 8MiB 文件手工放进 dataDir 的 `sub-*.yaml`，实测启动时 `loadSavedSubscription` 的阻塞时长，以及 UI/内核启动是否被推迟。
3. **A3-07 可达性**：在**关闭 TUN** 的干净 Windows/Linux 上重测 `[::7f00:1]`、`[2002:7f00:1::]` 的 connect 返回码；本机因 TUN 无法判定。
4. **A3-06 内存峰值**：真实升级流程（或本地伪造 200MB zip）下 `DownloadCore` 的 RSS 峰值。
5. **真实 DNS rebinding**：需要可控权威 DNS（先答公网、再答私网）。按代码结构（拨号用已校验 IP、无二次解析）理论上不可利用，但缺少第三方工具实证；连接复用场景下（同源多跳）也不会二次解析，仅复用旧 IP。
6. **A3-01 的触发面**：确认前端"添加订阅"是否在 Wails 主线程同步调用 `Subscribe`（若同步，UI 会整体冻结而非仅后台卡住）。

---

# 附录 A：探针文件清单（均在 `%TEMP%\a3sub`，未入库）

| 文件 | 用途 |
|---|---|
| `subscription/a3_probe_test.go` | URL 矩阵、混合 DNS、重定向、userinfo、逐跳 resolve、body 上限、超时、TLS/SNI、跨端口/子域、nip.io、CPU DoS |
| `kernelapi/api_probe_test.go` | 端口抢占拿 secret、25MiB 无上限读 |
| `cmd/yamlprobe` | `yaml.Unmarshal` 的深度/宽度计时基准 |
| `cmd/nest` | 深嵌套 / 超多节点 / 超长行走完整 `Parse` |
| `cmd/validkeys` | "合法 proxies + 海量多余键"是否解析成功 |
| `cmd/memamp` | 8MiB 输入的内存放大测量 |
| `cmd/dial` | v6 过渡地址的真实 connect 行为（受 TUN 影响） |

清理：`rm -rf "%TEMP%\a3sub"`（本报告未修改仓库任何文件，`git status --short` 为空）。
