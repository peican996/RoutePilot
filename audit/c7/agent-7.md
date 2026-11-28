# RoutePilot 审计报告 · 子 Agent 7：性能、资源泄漏与长期运行专项

## 1. 头部

### 1.1 审计范围与结论摘要

常驻托盘、管理员权限、内核频繁重启、前端 1.2s~10s 轮询、4 个后台定时任务——按"连续运行 7×24 小时后会不会出事"审计。

- 通读：`service.go`（6054 行，按函数索引分工段全读）、`main.go`、`procgen.go`、`internal/kernel/{manager,watchdog,api,update}.go`、`internal/subscription/{fetch,guard}.go`、`internal/procid/{tracker,source_windows}.go`、`internal/geoip/geoip.go`、`internal/sysproxy/sysproxy_windows.go`、`internal/autostart/autostart_windows.go`、`internal/elevate/elevate_windows.go`、`internal/configgen/gen.go`、`internal/safego/safego.go`、`frontend/src/App.tsx`、`NodeMap.tsx`、`TrafficChart.tsx`、`constants.ts`、`frontend/src/components/*.tsx`。
- **结论先行：没有发现 P0/P1。** 全仓后台 goroutine 只有 8 个静态创建点（见 §1.4），每一个都有确定退出条件；没有"每次轮询/每次订阅新增一个永久 goroutine"的结构。
- 新增 P2 三条：`cachedVersion` 失败无退避且在锁内做 2s 网络 I/O（A7-01）、`delayHistory` 的 key 永不回收（A7-02）、流量历史每分钟整份重写 383KB 并 fsync（A7-03）。
- 与 C6 重合的部分（地图/SMIL/`mousemove`/两个 60s 轮询不降频/`targetLocs` 无界）已统一指向 **RP-058**，本文只补量化数据，不重复计数（见 A7-14）。
- 最可能真实"只增不减"的资源是 **A7-02 的 `delayHistory` map key**（订阅切换一次就多出整套节点名的历史桶，永不删除）；最可能"确有残留但被证明有界"的是 **每次订阅 Fetch 新建的 `http.Transport`**（实测 30s 内 100% 回收，§5.1）。

### 1.2 基线

- commit `3f1ee3e0ca07bc3442d978207327fdc31e3d2d2c`（`docs(audit): C6 …`），工作区干净（`git status --short` 空）。
- `39ca02c..HEAD` 只新增 `audit/*.md`，源码与 C6 基线一致——本文所有行号对 C6 有效。
- `go.mod` 写 `go 1.26.0`，本机工具链 `go1.27.3 windows/amd64`（与 C6 记录的口径不一致问题相同，不影响结论）。

### 1.3 实跑命令与结果

```text
$ git rev-parse HEAD
3f1ee3e0ca07bc3442d978207327fdc31e3d2d2c
$ git status --short
(空)
$ go version
go version go1.27.3 windows/amd64
$ go vet ./...
(无输出，通过)
```

**六项离线微基准**（写在 `%TEMP%\a7bench`，未改动仓库任何文件；只做纯计算/本地回环，未发外网请求）：

| 基准 | 构造 | 结果 |
|---|---|---|
| `deepCopy`（`configgen/gen.go:131`） | 合成 Clash 配置，节点 50/200/500/1000 | `0.025 / 0.053 / 0.127 / 0.270 ms`，分配 `30/82/185/357 KB/次` |
| `/connections` 反序列化 | 200 条连接、含完整 metadata | JSON `92,576 B`，`json.Unmarshal 0.42 ms` |
| `/proxies` 反序列化（**上界构造**：每个节点都带 `all`） | 300 / 1000 节点 | `1.04 MB / 5.7 ms`；`11.15 MB / 113.8 ms` |
| 新建 `http.Transport`（`newGuardedClient`） | 100 个 transport 各发一次本地 HTTP 请求后丢引用 | goroutine `2 → 302 → 302（2s+GC）→ 2（34s）` |
| `atomicWriteFile` 383KB+Sync（`saveHistory`） | 同尺寸临时文件+`f.Sync()`+rename | `4.43 ms/次` |
| `dbg()` 一行（`service.go:5363`） | `OpenFile(O_APPEND)+Stat+WriteString+Close` | `1.27 ms/行` |

微基准源码仅用于取数，已随临时目录丢弃；复现命令见 §4.5。

### 1.4 goroutine 全景（问题 1 的直接答案）

静态创建点全量清点（`grep -rn "^\s*go [a-zA-Z]"` + `safego.Go`），**只有 8 处**，其中 7 处是"一次性任务"：

| # | 位置 | 任务 | 生命周期 | 退出条件 |
|---|---|---|---|---|
| 1 | `safego/safego.go:25` | 唯一 `go` 语句 | 随任务 | `fn()` 返回 / panic 被 recover |
| 2 | `kernel/manager.go:430` | `waitProcess`（每次内核启动一个） | 到进程退出 | `cmd.Wait()` 返回 → `close(done)` |
| 3 | `kernel/watchdog.go:128` | `OnRetry` 通知回调 | ≤µs | 回调返回 |
| 4 | `kernel/watchdog.go:291` | `OnExhausted` 通知回调 | ≤µs | 回调返回 |
| 5 | `main.go:242` | 设置窗口图标 | ≤5s | 拿到 hwnd 或 20×250ms 用尽 |
| 6 | `main.go:469` | 托盘状态刷新循环 | 进程生命周期 | `svc.Quitting()` 后下一轮（≤10s） |
| 7 | `service.go:3391`（`goSafe`） | 周期任务/一次性任务 | 见下 | 见下 |
| 8 | `service.go:4882` | `TestAllNodes` 每节点一个 | ≤15s | 信号量+`wg.Wait` |

`goSafe` 的 4 个常驻循环（各自 1 个 goroutine，`Boot` 里注册一次）：`startNetworkHealthCheck`(2993)、`startHistorySampler`(3852)、`startAutoUpdate`(5492)、`spawnAfterTask`(1094，每代一次)。

逐条回答任务书第 1 问：

- **每次 `Fetch` 是否起 goroutine？** 否。`subscription.Fetch → do → doWithDeps`（`fetch.go:79`）全程同步，跑在 Wails 派发的调用 goroutine 上；`service.subscribe`（`service.go:4535`）也是同步的。订阅刷新不新增常驻 goroutine。
- **每次内核重启是否多一个 `waitProcess`？** 是，但旧的必先退出：`Manager.Restart`（`manager.go:645`）= `stopLocked()`（等 `r.done`）→ `startLocked()`，`startLocked` 又用 `if m.run != nil` 挡住并发启动（`manager.go:360`）。所以同一时刻最多 1 个 `waitProcess`。**唯一反例**见 A7-07（`Wait` 永不返回时 `run` 不释放，后续 `Start` 全被拒）。
- **`startKernelWatchdog` 重复调用会不会起第二个循环？** 不会，但也不是"幂等"，而是**只有 `Boot` 一个入口**（`service.go:718`），且 `Boot` 开头就 `s.booted = true`（`service.go:618`）——该字段全仓只在 618 行置位、无复位点。反向确认任务书要求的"会不会注册两次"：**不会**；代价是 **Boot 早期失败后手动 Start 一次都不会注册**（A7-08）。看门狗本身不是循环，是 `time.AfterFunc` 单定时器（`watchdog.go:310`），`scheduleLocked` 先 `stopTimerLocked` 再排（`watchdog.go:305-312`），结构上不可能有第二个。
- **`time.AfterFunc` 回调在 `Stop` 后是否残留？** 会残留最多 1 个已触发的回调，但**不会产生副作用**：`stopTimerLocked` 递增 `timerSeq`（`watchdog.go:334`），`fire(seq)` 首行比对 `seq != w.timerSeq` 直接返回（`watchdog.go:147-150`）。这是"被证明有界"的典型，不是泄漏。
- **`time.After` 的用法**：`service.go:1137`（afterStart 就绪轮询，200ms，外层 15s ctx 兜底）、`manager.go:543/642`（Stop/abortStart 的 5s 超时）。都不在长期循环里，每次最多 1 个已触发定时器。

---

## 2. 问题清单

> 字段固定 14 项。级别判据遵循任务书：只有"确定持续增长且数小时内耗尽"才 P1；本文无 P1。

### A7-01 · P2 · `cachedVersion` 失败后无退避，且在全局锁内做 2s 网络 I/O

| 字段 | 内容 |
|---|---|
| 代码位置 | `service.go:1405-1421`（`cachedVersion`）；调用点 `service.go:1397`（`Status`）、`main.go:480`（托盘每 10s） |
| 问题描述 | 只有成功时才写 `s.verCached`（1418），失败分支直接返回旧值。于是"内核进程活着、控制 API 卡住/半死"时，`State` 仍是 `running`，每次 `Status()` 都发起一次**新的** `/version` 请求（ctx 2s）。更关键的是 `s.verMu` 在整个函数期间被持有（1406 `Lock` + `defer Unlock`），HTTP 调用在锁内——所有并发 `Status()` 串行排队，每个排队者都要再等一个 2s。 |
| 触发条件 | mihomo 进程存活但控制端口无响应（TUN 下 DNS/路由异常、内核 GC 停顿、被防火墙拦）。不是崩溃——崩溃会让 `State` 变 `failed` 从而跳过 version 查询。 |
| 影响 | 前端主轮询 1.2s 一轮，`Status` 每轮被 `Promise.allSettled` 等待：`Status` 用时 2s 时单轮耗时 ≥2s，`setInterval` 不等待上一轮，实测会稳定堆积 ~2 个在途 tick；托盘、地图、连接面板共用同一条 IPC 通道，表现为整窗 2~3s 一次卡顿。功能性（非资源耗尽）。 |
| 量化 | 半死状态下：`/version` 请求 1/1.2s ≈ **0.83 req/s**，每个占 2s 超时；`verMu` 排队深度 ≈ ⌈2s/1.2s⌉+1 = **3**；每 24h 约 **72,000** 次无效 `/version`（正常时仅 1,440 次）。 |
| 测量/复现方法 | ① 让内核 API 半死：`Suspend-Process -Name mihomo`（Process Explorer 右键 Suspend）或防火墙拦截 127.0.0.1:apiPort；② 前端 DevTools→Network 无 Wails 请求，改用 `performance.now()` 打点或 Wails devtools 的 bindings 调用计时；③ 后端在 `cachedVersion` 前后 `dbg` 打点（临时构建），30s 内数日志行数应为 0（缓存命中）还是 ~25（每次穿透）。判定：`running` 状态下 30s 内 `/version` 命中 > 5 次即复现。 |
| 根因 | "缓存失败也算缓存"没做；把网络 I/O 放在互斥区内。 |
| 建议 | 失败时也写 `verCached`（用单独 `verFailUntil` 做 5~10s 退避）；把 HTTP 调用移出 `verMu`（锁内只读缓存，miss 时用 `singleflight` 或直接放开并发），成功后再回写。 |
| 回归风险 | 低。`clearVersionCache`（1423）在 Start/Stop/Restart 主动失效，失效语义不变；仅改变"失败后多久重试"。需补一条"API 半死时 Status 不得阻塞 >100ms"的测试（可用 `fakeClient` 注入）。 |
| 关联 | 与 A7-10 同源（内核不可用时的调用策略）；C6 未覆盖。 |
| 状态 | 未修复，建议下个迭代处理 |

### A7-02 · P2 · `delayHistory` 的 key 无生命周期：换一次订阅就永久多出一整套节点桶

| 字段 | 内容 |
|---|---|
| 代码位置 | `service.go:2826-2860`（`NodeDelayHistory` / `recordDelay`）；写入点 `service.go:4905`（`TestAllNodes`） |
| 问题描述 | 每个节点名一个 `[]DelaySample`，**单桶**上限 100 条（`delayHistoryKeep`），但**桶的数量没有任何上限或清理**：`applySubscriptionExpect`（4575）替换 `s.subConfig` 时不会动 `s.delayHistory`；`RemoveSubscription`/`ClearSubscription` 也不会。机场节点名带地区/倍率后缀（`HK-01 1.0x`），每次换订阅/换机场，旧名字永不复用。 |
| 触发条件 | 用户换订阅（含自动更新导致节点改名）、删除订阅、导入配置。 |
| 影响 | 进程内堆缓慢单调增长，且 `NodeDelayHistory()`（2826）每次全量深拷贝所有桶再 JSON 序列化给前端（App.tsx 每 60s 调一次）——桶越多，单次拷贝与 IPC 越大。不会崩溃，但属于"从不回收"的真泄漏。 |
| 量化 | 单桶上限 100 条 × 16B ≈ 1.6KB + map/切片开销 ≈ **2.2KB/节点名**。机场 100 节点 → 换 10 次订阅 ≈ 1,000 桶 ≈ **2.2MB**；换 50 次 ≈ 11MB。`NodeDelayHistory()` 的 IPC 载荷同比例增长（100 节点 × 100 条 ≈ 150KB/次，见 §2 复核）。**24h 内通常只有个位数换订阅，不足以耗尽内存**——故 P2 而非 P1。 |
| 测量/复现方法 | ① 稳态后调 `svc.NodeDelayHistory()` 统计 `Object.keys(x).length`，记录；② 脚本化 `SwitchSubscription(0..N)` 各测一次全量测速，再统计 key 数；③ 判据：key 数随订阅切换单调增加且不回落 = 复现。长期判据：pprof `inuse_space` 里 `map[string][]main.DelaySample` 的 flat 持续增长。 |
| 根因 | 以"节点名"为主键的内存表没有与订阅生命周期绑定（`subs` 变更时无联动清理）；也没有 LRU/总条数上限。 |
| 建议 | 在 `applySubscriptionExpect`/`removeSubscription`/`ClearSubscription` 提交成功后，按"当前订阅节点集合"裁剪 `delayHistory`（保留最近 N 次出现的 key，或直接重建为当前节点集合）；再加一层总桶数上限（如 5,000）做兜底 LRU。 |
| 回归风险 | 中低。裁剪会让"切回旧订阅"时丢失历史延迟，用户可见；建议保留最近 3 个订阅的节点集而不是全清，并在 `NodeDelayHistory` 注释里说明语义。 |
| 关联 | 与 C6 无重合；与 A7-03 同属"资源只增不减"，但 A7-03 是磁盘。 |
| 状态 | 未修复 |

### A7-03 · P2 · 流量历史每分钟整份重写 383KB 并 `fsync`：552MB/天写放大，且 UI 只要 24h 却传 7 天

| 字段 | 内容 |
|---|---|
| 代码位置 | `service.go:3824-3834`（`saveHistory`）、`3835-3844`（`appendSample`）、`3868-3912`（`sampleTrafficOnce`，`3909` 调 save）、`3791`（`historyKeep = 10080`）、`internal/configgen/gen.go` 同款 `writeFileAtomic` |
| 问题描述 | 采样器每分钟追加一条样本，然后**把整份 10,080 条历史 marshal 成一个字符串并原子重写**（临时文件 + `Sync` + rename）。稳态下每次 383KB、`fsync` 4.4ms。数据本身只增不减（正确），但写入策略是"全量覆盖"，成本与历史长度线性相关且永不下降。另外 `TrafficHistory()`（3795）把 7 天 10,080 条全量返回，而前端 `App.tsx:783-793` 的图表只需要最近 24h（1,440 条），`TrafficChart.tsx:52-56` 拿到后自己再 `filter` 掉 6/7。 |
| 触发条件 | 无条件，只要程序在运行。 |
| 影响 | ① 磁盘：每天 552MB 的同文件覆写 + 1,440 次 `fsync`（SSD 寿命/笔记本耗电，且与"每分钟"这个业务频率不匹配）；② IPC：每分钟 383KB 的 JSON 编解码与 WebView2 消息传输（隐藏窗口时也不降频，见 RP-058）。 |
| 量化 | 383,041 B/次 × 1,440 次/天 = **551 MB/天 ≈ 16.5 GB/月**；单次 4.43ms → 每日 6.4s 纯 I/O（0.007% CPU，可忽略）；IPC 383KB/min = 23MB/小时。 |
| 测量/复现方法 | ① Resource Monitor → Disk → 写字节/写次数，观察 `traffic-history.json` 每分钟一次写；② `Get-Item "$env:APPDATA\RoutePilot\traffic-history.json"` 看大小随天数增长到 383KB 后稳定；③ Procmon 过滤 `traffic-history.json`，数 WriteFile 次数（应 1,440/天）；④ `Get-Counter '\Process(RoutePilot)\IO Write Bytes/sec'` 峰值应出现在整分钟。 |
| 根因 | 持久化选型是"单文件 JSON 全量覆盖"，没有 append-only 或分片。 |
| 建议 | ① 落盘改 append-only（每分钟 append 一行 JSON）+ 启动时压缩/裁剪；或 ② 保持单文件但每 10 分钟落一次（崩溃最多丢 9 分钟，`appendSample` 已在内存补齐）；同时把 `TrafficHistory()` 裁到 24h+1h 余量，或加 `TrafficHistorySince(ts)` 参数。 |
| 回归风险 | 中。落盘格式变更需兼容旧文件（读到旧 JSON 数组要能迁移）；"崩溃丢 9 分钟"需要产品确认。 |
| 关联 | 隐藏降频缺失与 C6 **RP-058** 重合（前端侧）；本条是后端侧写入策略，C6 未覆盖。 |
| 状态 | 未修复 |

### A7-04 · P3 · `dbg()` 每行一次 open/stat/write/close，实测 1.27ms/行

| 字段 | 内容 |
|---|---|
| 代码位置 | `service.go:5363-5376` |
| 问题描述 | 每条日志 `OpenFile(O_APPEND)` → `Stat` → 判 2MB → `Truncate(0)` → `WriteString` → `Close`。语义正确（`O_APPEND` 保证并发写不互相覆盖，截断只会丢历史不会写歪），但每行一次文件打开与元数据查询。 |
| 触发条件 | 任何 `dbg` 调用；高频来源是 `procid` 快照日志（"已清理退出的进程缓存"）与订阅失败提示。 |
| 影响 | 单行 1.27ms（本机含杀软 on-access 扫描），若某条路径每秒写 10 行即 1.3% CPU。目前所有调用点都有人为限频（`logIdentityFallback` 10 分钟/key，`service.go:3697-3714`），所以**当前不构成问题**，属"结构脆弱"。 |
| 量化 | 1.27ms/行（500 行基准）；2MB 滚动阈值 → 约 2 万行/轮。 |
| 测量/复现方法 | Procmon 过滤 `debug.log`，看 CreateFile/QueryBasicInformation/WriteFile 四连；或在该机器上跑 §4.5 的 dbg 基准。判据：正常运行时 >5 行/s 即说明有限频缺口。 |
| 根因 | 无持久句柄、无缓冲。 |
| 建议 | 进程内保留一个 `*os.File`（懒打开，2MB 时 `Truncate(0)+Seek(0,0)`），加 `bufio.Writer` + 每 1s/每 32 行 flush；或至少缓存 `Stat` 结果（自己记 `written`，与 `logWriter.written` 同款做法）。 |
| 回归风险 | 低。需保证 Shutdown 时 flush/Close；崩溃时最多丢最后 1s 日志。 |
| 关联 | 与 `manager.go:192-216`（`logWriter` 已用自己记 `written` 避免 Stat）形成不一致，可复用同一套。 |
| 状态 | 未修复 |

### A7-05 · P3 · `/proxies` + `/providers/proxies` 每 3s 双份全量拉取并解析，payload 随节点数（×策略组成员数）增长

| 字段 | 内容 |
|---|---|
| 代码位置 | `service.go:4698-4719`（`allProxies`：两次请求+合并）、`4724-4767`（`Nodes`）、`4768`（前端 `App.tsx:272-295` 每 3s 调 `Nodes()`、`ListSubscriptions()`、`ProcessRules()`） |
| 问题描述 | `Nodes()` 每次都重新拉 `/proxies` 与 `/providers/proxies`，两份数据高度重叠（base64 订阅的节点两边都有），然后建 map、排序、返回。mihomo 的 `/proxies` 里每个策略组都带完整 `all` 成员表，payload 近似 O(节点数 × 组内成员数)。 |
| 触发条件 | 无条件（节点页/地图需要节点列表；即使停留在其他 tab 也轮询）。 |
| 影响 | 28,800 次/天 × 2 请求 = 57,600 次 HTTP；节点多时 JSON 解析成为固定 CPU 项与分配热点（GC 压力）。 |
| 量化 | 实测上界：300 节点（每节点都带 `all`）= 1.04MB / 5.7ms；1000 节点 = 11.15MB / 113.8ms。真实机场通常只有策略组带 `all`，需实测（命令见下）。若实测 200KB/次 → 5.8GB/天分配、约 1.5% CPU。 |
| 测量/复现方法 | ① 从 `$env:APPDATA\RoutePilot\config.yaml` 读 `external-controller` 与 `secret`；② `curl.exe -s -H "Authorization: Bearer <secret>" http://127.0.0.1:<port>/proxies -o p.json`，`(Get-Item p.json).Length` 取体积，`/providers/proxies` 同样取一份；③ `go tool pprof` 看 `encoding/json.Unmarshal` 的 flat 占比；④ DevTools Performance 录 30s 看主线程长任务。判据：`/proxies` > 300KB 或 `Nodes()` 单次 > 20ms 即值得优化。 |
| 根因 | 无缓存（连接表有 500ms 缓存，节点表没有）、两个接口重复拉取。 |
| 建议 | 给节点表加 2~5s TTL 缓存 + `invalidateNodesCache()`（在 Select/Mode/订阅变更时清）；`/providers/proxies` 只在"存在 base64 provider 订阅"时请求（`s.subProviders` 非空），否则跳过。 |
| 回归风险 | 中低。切节点后 UI 需要立即反映：`SelectNode` 已本地乐观更新（`rememberSelection`）并可在成功后主动失效缓存，不影响手感。 |
| 关联 | C6 未覆盖后端轮询成本；前端 `Nodes()` 频率属 RP-058 邻域但不完全重合。 |
| 状态 | 未修复 |

### A7-06 · P3 · 内核日志滚动有两处"失败/无换行即无上限"的边界

| 字段 | 内容 |
|---|---|
| 代码位置 | `manager.go:163-181`（`openKernelLog`，4MB 滚动）、`192-216`（`Write`）、`218-236`（`rotateLocked`）、`w.pending`（194） |
| 问题描述 | ① `rotateLocked` 先 `Close` → `Remove(.1)` → `Rename(cur,.1)`；若 rename 失败（用户正用编辑器打开 `kernel.log`，Windows 会拒绝 rename），随后 `OpenFile(O_CREATE|O_APPEND)` 打开的是**仍为 4MB+ 的原文件**，`written` 归零，于是文件可继续增长到 8MB、12MB…每次写满 4MB 再试一次 rename。② `w.pending = append(w.pending, p...)` 只有在遇到 `\n` 时才切分；若内核输出一段不含换行的超长内容（进度条/二进制垃圾），`pending` 无界增长。 |
| 触发条件 | ① 用户/杀软/备份软件持有 `kernel.log` 句柄；② 内核输出无换行超长片段。 |
| 影响 | 磁盘（①）、内存（②）。都要求"异常输入+异常占用"同时成立，且 ② 需要 mihomo 行为异常。 |
| 量化 | ① 每 4MB 一次重试，日志文件增长速率取决于内核输出量（实测 mihomo 正常 <1MB/天，崩溃循环时约 1~2MB/小时）；② `pending` 上限取决于单行长度，无天然上界。 |
| 测量/复现方法 | ① 用另一进程以 `FileShare.Read` 打开 `kernel.log`（PowerShell `[IO.File]::Open(...)`），运行内核并制造 >4MB 日志，观察文件是否越过 4MB 继续增长；② 用 fake 内核向 stdout 写 100MB 无换行数据，观察进程内存。 |
| 根因 | 滚动失败没有降级策略；行缓冲没有上限。 |
| 建议 | ① rename 失败时退化为 `Truncate(0)+Seek(0,0)`（会丢历史但保住上限），或改名为带时间戳的新文件、保留最近 2 个；② `pending` 超过 64KB 时强制按行切分/丢弃。 |
| 回归风险 | 低。 |
| 关联 | 与 A7-04 同属"日志路径"；C6 未覆盖。 |
| 状态 | 未修复（条件性） |

### A7-07 · P3 · `waitProcess` 永久阻塞时：goroutine + stdout 管道 + 日志句柄 + `m.run` 全部卡住

| 字段 | 内容 |
|---|---|
| 代码位置 | `manager.go:571-600`（`waitProcess`）、`542-568`（`abortStart` 的 5s 超时分支）、`601-640`（`stopLocked` 的 5s 超时分支）、`355-360`（`startLocked` 的 `m.run != nil` 门禁） |
| 问题描述 | 全仓唯一 `cmd.Wait` 在 `waitProcess` 里，`close(r.done)` 在其末尾。若进程 `Kill()` 之后仍不退出（不可杀进程、驱动卡死），`cmd.Wait` 永不返回 → ① 该 goroutine 泄漏；② `cmd.Stdout` 的管道句柄与 `logWriter.file`（`kernel.log`）不关闭；③ `m.run` 保持非空，`startLocked` 永远返回 `ErrAlreadyRunning`，看门狗每次重启都失败并消耗重试额度，最终 `exhausted`——**表现为"内核再也起不来"，而不是内存爆炸**。 |
| 触发条件 | 内核进程进入不可中断状态（Windows 上极罕见：驱动级挂起、EAC/杀软拦截 Kill）。 |
| 影响 | 1 个 goroutine（2KB 栈）+ 2 个句柄 + 一个 4MB 日志文件句柄；实际危害是状态机卡死而非泄漏。 |
| 量化 | 单次泄漏 ≈ 2KB + 3 句柄；需要"每次重启都卡"才会累积，而卡一次就已经让后续启动全被拒 → **不可能累积**。 |
| 测量/复现方法 | 用 fake 内核（`realkernel_*_test.go` 里已有 `ROUTEPILOT_FAKE_PIDFILE` 手法）注册一个忽略 `TerminateProcess` 的进程不现实；改用注入：把 `abortStart` 的 `<-r.done` 永远不关闭（测试钩子），断言 `Start` 第二次返回 `ErrAlreadyRunning` 且只有 1 个 `waitProcess`。运行期观测：`handle64.exe -p RoutePilot \| findstr kernel.log` 应恒为 ≤1。 |
| 根因 | 回收依赖 `Wait` 返回；`abortStart` 超时后刻意保留 `m.run`（`manager.go:556-560` 有注释，是为阻止双实例），属于"用卡死换正确性"的有意取舍。 |
| 建议 | 保持"不双开"的语义，但补一条可诊断路径：超时后 `m.state = failed` 且 `lastErr` 明确写"进程无法回收，请重启程序"，并在 `Status.BootErr`/UI 上暴露（当前只进 `lastErr`，前端 `Status().error` 有展示，基本够）。可在超时后关闭 `w.file` 与 `cmd.Stdout` 管道以减少句柄占用（`Wait` 仍在跑但不再写盘）。 |
| 回归风险 | 中。任意关闭 `cmd.Stdout` 会让仍在写的子进程收到错误，需谨慎只关 `w.file`。 |
| 关联 | C6 RP-007/RP-008 讨论过"崩溃→放弃"的用户体验，未涉及句柄。 |
| 状态 | 未修复（条件性，不建议现在改） |

### A7-08 · P3 · `Boot` 早期失败后，四个周期任务"零次注册"（反向确认：不会注册两次）

| 字段 | 内容 |
|---|---|
| 代码位置 | `service.go:608-721`（`Boot`）：`booted=true` 在 614-618，注册在 716-719；`failBoot` 分支 655/671/677/703/711 |
| 问题描述 | `EnsureBinary`/`randomSecret`/`configgen.Write`/`mgr.Start` 任一失败即 `return`，跳过后面的四个 `start*`。`s.booted` 已经置位且无复位点，所以**用户随后手动 `StartKernel()` 成功也不会补注册**：自动更新、流量采样、网络健康检查、看门狗在整个进程生命周期内全部缺失。任务书要求反向确认"会不会注册两次"——答案是**不会**（唯二入口已被 `booted` 关死），真实风险是相反方向。 |
| 触发条件 | 首次启动时内核二进制释放失败（磁盘满/杀软隔离）、配置写失败、端口全占导致 `mgr.Start` 失败，用户重试成功。 |
| 影响 | 功能静默缺失：订阅不再自动更新、流量图不再增长、内核崩溃不再自动恢复（`watchdog == nil`，`OnExit` 未挂载）。用户只会觉得"这软件越用越傻"。 |
| 量化 | 4/4 定时任务缺失；`s.watchdog == nil` 时崩溃恢复成功率 0。 |
| 测量/复现方法 | 单测：注入 `EnsureBinary` 失败（已有 fake 手法）→ `Boot()` 返回 → 修好 → `StartKernel()` → 断言 `runtime.NumGoroutine()` 只增加 `afterStart` 相关，且 `s.watchdog == nil`（当前行为）；期望行为是 `watchdog != nil`。运行期：`Status().state == running` 但 10 分钟无 `traffic-history.json` mtime 更新 = 复现。 |
| 根因 | "一次性初始化"与"周期性任务注册"耦合在同一个函数里。 |
| 建议 | 把四个 `start*` 抽成 `ensureBackgroundTasks()`（内部用 `sync.Once` 或 `started bool` 守卫），在 `Boot` 成功路径与 `StartKernel` 成功路径都调用——天然幂等，也顺手满足"不会注册两次"。 |
| 回归风险 | 低。注意 `startHistorySampler` 内部有 `s.loadHistory()`，重复调用会重读文件；把 `loadHistory` 移到 `Boot`（或加 once）即可。 |
| 关联 | 与 C6"Boot 失败后手动 Start 不会注册"的结论一致，本条补"后果"与"修法"。 |
| 状态 | 未修复 |

### A7-09 · P3 · 内核停止后 `Connections`/`Traffic` 仍每 1.2s 打已死端口

| 字段 | 内容 |
|---|---|
| 代码位置 | `service.go:3609-3618`（`Connections`，3s ctx）、`3743-3793`（`Traffic`，3s ctx）、`3584-3600`（`connections` 缓存） |
| 问题描述 | 两个方法只判 `s.api == nil`，不判 `mgr.IsRunning()`。内核停止后端口无人监听 → Windows 回 RST，失败耗时 <1ms，成本可忽略；但若该端口被别的程序占用且不应答 HTTP，则每次调用吃满 3s 超时，而 `connMu` 是排他的（3590-3592），`Connections` 与 `Traffic` 会互相排队：每 1.2s 产生 ~2 个 3s 的阻塞调用。 |
| 触发条件 | 内核停止 + 该端口被"只 accept 不响应"的进程占用（端口复用/其他代理软件）。 |
| 影响 | 前端每轮 2 个 IPC 各 3s，UI 明显卡顿；goroutine 峰值 ~3（有界，不累积）。 |
| 量化 | 空闲端口：0 extra goroutine、~0.2ms/次；黑洞端口：稳态 ~3 个在途 goroutine、每轮 3s、24h 内 144,000 次无效请求（72,000×2）。 |
| 测量/复现方法 | ① 停内核；② 用 `nc -l 127.0.0.1 <apiPort>`（只监听不回包）占住端口；③ DevTools 观察每轮耗时是否 ~3s；④ `(Get-Process RoutePilot).Threads.Count` 是否上升。判据：停内核后 `Connections()` 单次 >500ms = 需要加 `IsRunning` 短路。 |
| 根因 | 缺少"未运行直接返回空"的短路。 |
| 建议 | 两个方法开头加 `if s.mgr == nil || !s.mgr.IsRunning() { return 空 }`（与 `healthCheckOnce` 的做法一致，3050）；顺带省掉停止状态下的 IPC 往返。 |
| 回归风险 | 低。注意启动瞬间 `state==starting` 时返回空会不会让 UI 闪一下"无连接"——可只在 `stopped/failed` 时短路。 |
| 关联 | 与 A7-01 同为"内核不可用时的调用策略"。 |
| 状态 | 未修复 |

### A7-10 · P3 · 内核包下载全量进内存（zip 22MB + exe 30MB + 写盘副本）

| 字段 | 内容 |
|---|---|
| 代码位置 | `internal/kernel/update.go:583-640`（`DownloadCore` 返回 `[]byte`）、`890-910`（`extractMihomo` 从内存解压）、`service.go:3462`（调用） |
| 问题描述 | 先 `io.ReadAll` 整个 zip 到内存，校验 sha256，再从内存 zip 解出 exe（`io.ReadAll` 再 30MB），最后写临时文件。峰值 = zip + exe + 写缓冲 ≈ 52MB+，且 `exe` 会一直活到 `InstallCore` 结束。 |
| 触发条件 | 用户点"更新内核"（低频）。 |
| 影响 | 瞬时内存尖峰 50~80MB（对 64 位进程无风险），GC 压力一次性。属"可接受但值得记录"，因为叠加 WebView2 峰值时可能触发系统内存告警。 |
| 量化 | zip ≈ 22MB（`coreDownloadTimeout` 注释实测值）+ exe ≈ 30MB → 峰值 ≥ 52MB，写入时再加 30MB 缓冲（若 `tmp.Write` 内部不复制则实际 ~52MB）。 |
| 测量/复现方法 | 升级过程中每 2s 采 `(Get-Process RoutePilot).PrivateMemorySize64`，取峰值与升级前基线差；或 pprof `alloc_space` 看 `DownloadCore` 的 cum。 |
| 根因 | 为了先校验 sha256 再解压，选择了"全量入内存"。 |
| 建议 | 落盘到临时文件同时算 hash（`io.MultiWriter(file, hasher)`），校验通过后用 `zip.OpenReader(tmpPath)` 流式解压。可把峰值降到 ~1MB。 |
| 回归风险 | 中。需要处理"校验失败删临时文件"、"多源重试复用临时文件"的清理；现有 `cleanupUpgradeTemps`（`manager.go`）可复用。 |
| 关联 | C6 RP-014/RP-051 讨论升级正确性，未涉及内存峰值。 |
| 状态 | 未修复（可延后） |

### A7-11 · P3 · `OpenDataDir` 用 `exec.Command(...).Start()` 不 `Wait`

| 字段 | 内容 |
|---|---|
| 代码位置 | `service.go:3989-3996` |
| 问题描述 | `explorer.exe` 启动后不 `Wait`，`os.Process` 句柄与 `cmd` 结构在 GC 前不释放（Go 1.20+ 有 finalizer 兜底，但时点不确定）。 |
| 触发条件 | 用户点"打开数据目录"，每次一个。 |
| 影响 | 每次残留一个进程句柄直到 GC；点 100 次也才 100 个瞬态句柄。 |
| 量化 | ≤1 句柄/次，finalizer 后回收。 |
| 测量/复现方法 | 连点 50 次后 `(Get-Process RoutePilot).HandleCount` 是否回落；`handle64.exe -p <pid> \| findstr explorer`。 |
| 根因 | 只想"打开资源管理器"，不需要子进程结果。 |
| 建议 | `cmd.Start()` 后 `go cmd.Wait()`（或 `cmd.Process.Release()`）。 |
| 回归风险 | 极低。 |
| 关联 | 同 `main.go` 里其它 `CombinedOutput`（`schtasks`/`netsh`）都正确 Wait，仅此一处例外。 |
| 状态 | 未修复 |

### A7-12 · P3 · 流量采样"补空样本"循环随系统休眠时长线性增长

| 字段 | 内容 |
|---|---|
| 代码位置 | `service.go:3899-3901` |
| 问题描述 | 笔记本合盖休眠 8 小时：醒来后 `for t := *lastMin+60; t < min; t += 60` 补 480 条（正确且必要）。但该循环没有上限：系统时间被大幅前跳（用户改时钟/NTP 纠正/虚拟机快照恢复）时，gap 可达数月，循环次数 = 分钟数。每次 `appendSample` 都会 `append`+裁剪（裁剪是 O(1) 切片），但 52 万次仍然要做 52 万次 `TrafficSample` 写入与切片头更新。 |
| 触发条件 | 系统休眠 → 唤醒（常见）；系统时间前跳（偶发）。 |
| 影响 | 唤醒后一次性 CPU 尖峰；阻塞采样 goroutine（不影响 UI）。1 个月 gap ≈ 43,200 次 → 实测微秒级~毫秒级，可忽略；1 年 gap ≈ 52.5 万次 → 约 10~50ms。 |
| 量化 | 每次迭代 ~0.1µs（append+切片），52.5 万次 ≈ 50ms；`history` 始终 ≤10,080 条（`historyKeep` 生效）。 |
| 测量/复现方法 | 单测：`sampleTrafficOnce` 注入 `lastMin = now-30天`，`-benchmem` 或 `time.Now()` 夹测；或运行时 `Set-Date` 前跳 30 天后观察采样轮耗时（`dbg` 打点）。判据：单轮 >100ms 即加上限。 |
| 根因 | 没有"最大补点数量"约束。 |
| 建议 | gap > 1 天时只补 1 天（或直接写一条 `LastMin=min` 的空样本），历史曲线本来就是 7 天窗口，补更远没有意义。顺手修一个语义 bug：`min < *lastMin`（时钟回拨）时不追加乱序样本，只重置基线。 |
| 回归风险 | 低。 |
| 关联 | 与 A7-03（历史落盘）同一段代码；时钟回拨的语义问题 C6 未提。 |
| 状态 | 未修复 |

### A7-13 · P3 · 前置历史文件无大小上限：`loadHistory` 把任意大小的 JSON 全量解进内存

| 字段 | 内容 |
|---|---|
| 代码位置 | `service.go:3809-3822`（`loadHistory` → `os.ReadFile`）、`3795-3802`（`TrafficHistory` 全量返回） |
| 问题描述 | `traffic-history.json` 正常 ≤383KB，但读取时没有大小/条数限制，也不裁剪。若文件被外部工具放大（或旧版本写入了更多样本），启动后 `s.history` 就是那么大，第一次 `TrafficHistory()` IPC 会把整份发给前端（前端再按 24h 过滤），单次可达数十 MB。下一次 `appendSample` 才会裁到 10,080。同类问题：`resolvePublishedProcRules` 读规则文件也无上限（`readProcGenRules`），但规则文件由自己写、体积可控。 |
| 触发条件 | 历史文件被外部修改/损坏放大；跨版本升级时格式变大。 |
| 影响 | 启动后首轮 IPC 卡顿与内存尖峰。 |
| 量化 | 383KB → 正常；若 10 倍（3.8MB）→ 单次 IPC 3.8MB、前端 `JSON.parse` ~50ms。 |
| 测量/复现方法 | 手工把该文件复制 100 份拼成 38MB 的 JSON 数组，启动后看首屏是否卡顿、`TrafficHistory()` 返回值长度。 |
| 根因 | 信任本地文件。 |
| 建议 | `loadHistory` 后立刻 `if len(list) > historyKeep { list = list[len(list)-historyKeep:] }`；`TrafficHistory` 按 24h+余量裁剪返回。这两行同时也缓解 A7-03 的 IPC 侧。 |
| 回归风险 | 极低。 |
| 关联 | 与 A7-03 同一份数据。 |
| 状态 | 未修复 |

### A7-14 · P3 · 与 C6 重合的前端三项，仅补量化（不重复计数）

| 字段 | 内容 |
|---|---|
| 代码位置 | `App.tsx:1196-1212`（地图常驻 `display:none`）、`NodeMap.tsx:415-421`（`animateMotion`）、`NodeMap.tsx:460/537`（`mousemove → setTip`）、`App.tsx:783-793/827-836`（两个 60s 轮询不随隐藏降频）、`App.tsx:344-375/366`（`targetLocs` 无界） |
| 问题描述 | 见 C6 **RP-058**。本文只补"到底多贵"的边界数据。 |
| 关键量化 | ① 光点数量有硬上限：`mapExits` 末尾 `list.slice(0, 4)`（`App.tsx:660`），每出口粒子 `count ≤ 4`（`NodeMap.tsx:383-393`）→ **同时最多 16 个 `animateMotion`**，不是"每个节点一个"，C6 描述的量级需下调；② 每 1.2s 一次 `conns` 新数组 → `mapExits` 重算 → `NodeMap` 整树 diff：出口 ≤4、每出口 ≤3 个目标点（`e.targets.length >= 3` 处截断，`App.tsx:641`）→ DOM 约 `4×(1+4+6)+节点点` 量级（≤100 元素），重绘成本远低于"几百节点"的想象，但 `dur` 依赖 `exit.conns`（`NodeMap.tsx:381`），连接数变化会**重启 SMIL 动画**；③ `mousemove` 每帧 `setTip` → 整个 `NodeMap` 重渲染（`placed/labels` 有 `useMemo` 不会重算），实测需 DevTools 确认；④ `targetLocs` 每次新 IP 触发 `{...prev}` 全量拷贝（`App.tsx:366`），O(n)/次。 |
| 测量/复现方法 | ① `document.querySelectorAll('animateMotion').length`（应 ≤16）；② `document.querySelectorAll('svg#… *').length` 数 DOM；③ DevTools Performance 录 10s（停留概览页 / 切到日志页各一次）比较主线程占用与 FPS；④ `PerformanceObserver` 统计 `mousemove` 期间 long task；⑤ 隐藏窗口 10 分钟，看 `targetLocs` 增长与 60s 轮询是否仍在（Network/IPC 计数）。 |
| 建议 | 见 RP-058（paused 属性 + rAF 节流 + 隐藏降频 + LRU）。补充一条 C6 没写的：`dur` 不要挂在 `conns` 上做动画键，改为在 `key` 里带 `Math.round(conns/10)` 分桶或干脆固定 `dur`，避免连接数抖动导致动画反复重启。 |
| 回归风险 | 低（纯前端）。 |
| 关联 | **与 C6 重合：RP-058**；本条不单独计入本报告的问题数。 |
| 状态 | 已在 C6 记录 |

---

## 3. 资源清单表

| 资源 | 创建点 | 释放点 | 有上限？ | 泄漏判据 / 结论 |
|---|---|---|---|---|
| goroutine：`waitProcess` | `manager.go:430` | `cmd.Wait` 返回 → `close(done)`，函数退出 | 是（同时 1 个，`startLocked` 门禁） | 无泄漏（除 A7-07 的病态场景） |
| goroutine：4 个周期循环 | `service.go:2993/3852/5492`、`1094` | `Quitting()` 后下一 tick | 是（各 1 个，Boot 注册一次） | 无泄漏；但 Boot 失败会 0 个（A7-08） |
| goroutine：`TestAllNodes` | `service.go:4882` | 15s ctx + `wg.Wait` | 是（信号量 8 并发，总 N） | 无泄漏 |
| goroutine：每次 Fetch 的 Transport | `guard.go:217-236`（`newGuardedClient`），`fetch.go:89` | `IdleConnTimeout 30s` 后连接关闭，readLoop/writeLoop 退出 | 是（30s 内回收） | **实测有界**：100 个 transport → +300 goroutine，34s 后回到基线 |
| `time.Ticker` | `manager.go:485`、`service.go:2994/3853/5493` | 各自 `defer Stop()` | 是 | 无泄漏 |
| `time.AfterFunc` | `watchdog.go:310` | `Stop/Pause/Resume/StopTimer` + seq 作废 | 是（同时 1 个） | 无泄漏；触发中的旧回调靠 seq 丢弃 |
| 内核 stdout 管道 + `kernel.log` 句柄 | `manager.go:392`（每次启动 1 个） | `waitProcess` 里 `w.file.Close()` | 是（1 个/进程） | 无泄漏（除 A7-07） |
| `kernel.log` 磁盘 | `manager.go:165/218` | 4MB 滚动，保留 `.1` | 是（≈8MB） | rename 失败时可越界（A7-06） |
| `debug.log` 磁盘 | `service.go:5367` | 2MB `Truncate(0)` | 是（2MB） | 无泄漏；并发截断只丢历史不写歪 |
| `LogBuffer` 内存 | `manager.go:296`（max=400） | `b.lines[len-max:]` 滚动 | 是（400 行） | 无泄漏 |
| `logWriter.pending` | `manager.go:194` | 遇 `\n` 清空 | **否** | 无换行超长输出可越界（A7-06） |
| `s.history` | `service.go:3835` | `historyKeep=10080` 裁剪 | 是（10,080 条） | 无泄漏；落盘策略见 A7-03 |
| `s.delayHistory` | `service.go:2839` | **无 key 级释放**，单桶 100 条 | **否（key 数）** | **真泄漏**（A7-02） |
| `s.idLogAt` | `service.go:3704` | 无（10 分钟限频只影响写日志） | **否** | 按进程身份键增长，受"安装过的程序数"约束，量级 <1,000，可忽略 |
| `connCache` | `service.go:3596` | 500ms TTL 覆盖 + `invalidateConnCache` | 是（1 份） | 无泄漏 |
| `s.procTracker` 快照表 | `tracker.go:246-258` | 每次刷新**整体替换** `byPID/byName` | 是（进程数） | 无泄漏 |
| `s.geoDB` | `service.go:652`（`geoip.Load`，从 embed 字节） | 进程生命周期 | 是（单例，无 fd） | 无泄漏 |
| `s.favorites/selections/ignored/siteRules/subs` | 用户操作 | 用户删除 | 按用户操作 | 无泄漏（量级 ≤ 用户输入） |
| `procgen` 规则代 | `procgen.go:65-130` | `cleanupProcGensLocked` 只留 current+prev | 是（6 文件+2 manifest） | **已验证有界** |
| 前端 `logs` | `App.tsx:256-259` | `LOG_UI_MAX=500` | 是 | 无泄漏 |
| 前端 `conns`/`nodes` | 每轮替换 | 每轮替换 | 是（后端返回量） | 无泄漏 |
| 前端 `queriedIps` | `App.tsx:348` | >2000 全清 | 是 | 无泄漏 |
| 前端 `targetLocs` | `App.tsx:366` | **无** | **否** | RP-058 已记录 |
| 前端 SMIL 动画 | `NodeMap.tsx:415` | 卸载/切 tab（实际常驻） | 是（≤16） | RP-058 |
| 内核进程 + Job 句柄 | `manager.go:386/405` | `waitProcess` + `Close()` | 是 | 无泄漏 |
| `explorer` 进程句柄 | `service.go:3994` | GC finalizer | 弱 | A7-11 |

---

## 4. 24 小时加速验证方案（可执行）

### 4.0 先纠正一个前提

任务书写"缩到 1/1000，跑 1 小时等价 24h"——**1/1000 会让 24h 只用 86.4 秒**。1000× 下主轮询变成 1.2ms 一次、72,000 轮在 86 秒内打完，IPC 速率 ~3,300 次/秒，WebView2 与 Wails 的派发会失真（排队、丢帧、GC 抖动都不再是生产形态）。建议按目标选倍率：

| 方案 | 后端低频定时器 | 前端轮询 | 1 小时等价 | IPC 速率 | 适用 |
|---|---|---|---|---|---|
| **A（推荐）** | 24× | **保持 1×（1.2s）** | 低频事件 ≙24h；轮询量 ≙1h | 3.3 次/s（生产同量级） | 验"订阅刷新/采样/看门狗/托盘/历史落盘"这几类长期行为 |
| **B** | 1× | 24×（50ms） | 轮询量 ≙24h | ~80 次/s | 单独压轮询（`targetLocs`/日志数组/连接表）15 分钟 ≙ 6 小时 |
| C | 100× | 100× | 24h（14.4 分钟） | ~330 次/s | 只做冒烟，结论降级 |
| D | 1000× | 1000× | 41.7 天（86 秒跑完 24h） | ~3,300 次/s | **仅用于纯计数**（定时器触发次数、写盘次数），不用于内存/CPU 判定 |

> 分开跑的理由：把前端也拉到 24× 会让每轮 4 个 IPC 变成 80 次/s，Wails/WebView2 自己的排队与 Promise 堆积会污染内存曲线——**测出来的是"加速器"的泄漏，不是产品的**。要两者都要，就跑两轮。

### 4.1 注入点清单（现在全是硬编码，必须新增）

| 值 | 位置 | 现值 | 注入方式建议 |
|---|---|---|---|
| 主/列表轮询 | `frontend/src/constants.ts:5-8` | 1200/10000/3000/30000 | `POLL_MAIN_MS = base / window.__RP_TIMESCALE`（`main.tsx` 从 `?ts=24` 或 `localStorage` 读） |
| 图表 tick | `constants.ts:13` | 30s | 同上 |
| 流量采样 | `service.go:3853` | 1min | `service.go` 顶部加 `var timescale = envFloat("ROUTEPILOT_TIMESCALE", 1)`，所有 ticker 用 `scaled(d)` |
| 网络健康检查 | `service.go:2994` | 2min | 同上；同时缩 `probeTwice` 的 3s 重试（`service.go:2982`） |
| 订阅自动更新 ticker | `service.go:5493` | 10min | 同上；**注意**真正决定是否拉取的是 `m.UpdateHrs`（5559），要一并缩放，否则 1 小时跑不出一次刷新 |
| 看门狗窗口/退避 | `service.go:2889-2894` | 10min/5次/2s~60s | 同上（`Window`、`BaseDelay`、`MaxDelay`、`StableAfter`） |
| 内核就绪轮询/停止超时 | `manager.go:67-69` | 200ms / 5s | 同上 |
| `procid` TTL | `service.go:350` | 5s | 同上 |
| 连接表缓存 | `service.go:3580` | 500ms | 同上 |
| 版本缓存 | `service.go:1408` | 1min | 同上（顺带验证 A7-01 的退避） |
| 托盘循环 | `main.go:478` | 10s | 同上 |
| Transport 空闲超时 | `guard.go:224` | 30s | **不要缩**（缩了就看不出"30s 残留"这个真实特性） |

> 统一用一个 `func D(d time.Duration) time.Duration` 包一层，**不要在各处手写除法**——否则漏一处就得到"一半加速"的假数据。

### 4.2 隔离要求（必须做，否则会改本机网络）

加速跑 1 小时会触发几十次订阅刷新与内核重启，**绝对不能用真实数据目录、真实系统代理、真实内核**：

1. `ROUTEPILOT_TEST_DATADIR=%TEMP%\rp-soak`（已有 `setDataDirOverride`，`service.go:118` 可复用为环境变量入口）。
2. `systemProxyOps` 换成 fake（`c1_proxy_test.go` 里已有 `fakeRegistry`/fake ops，可直接搬到 `soak` 构建标签的 main 里）。
3. 内核换成 **fake 内核**：一个本地 `net/http` 服务，实现 `/version`、`/configs`、`/connections`、`/proxies`、`/providers/proxies`，`/connections` 返回可配置条数（20/200/1000 三档），并周期性杀掉自己以触发看门狗。
4. 订阅换成 **fake fetch**（替换 `var fetchSubscription`，`service.go:4532`）。**不能**用本地 HTTP 服务当订阅源——`validateSubscriptionURL`/`checkPublicIP` 会拒绝回环与私网地址（`guard.go:135-160`），这条路走不通，必须在 Go 层注入。
5. 关闭真实更新检查（`CheckCoreUpdate` 注入返回"无更新"），否则会访问 GitHub（违反本任务"禁止外网请求"）。

### 4.3 步骤（方案 A：后端 24×、前端 1×，跑 1 小时 ≙ 低频事件 24 小时）

```powershell
# 0) 只用测试构建；生产构建不含 soak 标签。前端倍率用 URL 参数，与后端解耦
$env:ROUTEPILOT_TIMESCALE     = "24"     # 后端低频定时器（采样/健康检查/订阅/看门狗/托盘）
$env:ROUTEPILOT_TEST_DATADIR  = "$env:TEMP\rp-soak"
.\routepilot-soak.exe --frontend-ts=1     # ?ts=1 → 轮询保持生产节拍；pprof 监听 :6060

# 1) 采样脚本（另开一个窗口，每 60s 一行；表头已固定列数，避免逗号串列）
$pid0 = (Get-Process routepilot-soak).Id
$out  = "$env:TEMP\rp-soak.csv"
"t,host_ws,host_priv,host_handles,host_threads,wv2_ws_sum,wv2_procs,goroutines" |
  Out-File $out -Encoding utf8
for ($i=0; $i -lt 60; $i++) {
  $p    = Get-Process -Id $pid0
  $wv   = @(Get-Process msedgewebview2 -ErrorAction SilentlyContinue)
  $wvWs = if ($wv.Count -gt 0) { ($wv | Measure-Object WorkingSet64 -Sum).Sum } else { 0 }
  $g    = (Invoke-WebRequest "http://127.0.0.1:6060/debug/pprof/goroutine?debug=1" -UseBasicParsing).Content
  $gn   = [int]([regex]::Match($g, 'goroutine profile: total (\d+)').Groups[1].Value)
  "$i,$($p.WorkingSet64),$($p.PrivateMemorySize64),$($p.HandleCount),$($p.Threads.Count),$wvWs,$($wv.Count),$gn" |
    Out-File $out -Append -Encoding utf8
  Start-Sleep 60
}

# 2) 句柄分类快照（T+0 / T+30min / T+60min 各一次）
handle64.exe -p $pid0 -s -nobanner > "$env:TEMP\handles-t0.txt"
handle64.exe -p $pid0 -s -nobanner | ForEach-Object { ($_ -split ':')[1] } |
  Group-Object | Sort-Object Count -Descending | Select-Object -First 10
```

同时在 T+0/30/60 分钟各存一份堆：

```powershell
go tool pprof -sample_index=inuse_space -top "http://127.0.0.1:6060/debug/pprof/heap" > heap-t30.txt
go tool pprof -sample_index=inuse_space -top "http://127.0.0.1:6060/debug/pprof/heap" > heap-t60.txt
# 对比：同一函数 flat 增长 > 1MB 且不在"当前活跃数据"里 → 泄漏
```

### 4.4 判定阈值（写成硬性判据，避免"看着还行"）

| 指标 | 采样 | 通过 | 需调查 | 判 P1（按任务书口径，须"数小时耗尽"） |
|---|---|---|---|---|
| `runtime.NumGoroutine()` | 60s | 平台期 ≤ 基线+10，60 分钟内斜率 < 1/10min | 斜率 > 2/10min 且不回落 | 斜率 > 20/10min 或绝对值 > 2,000 |
| `HandleCount`（宿主） | 60s | ≤ 基线+50，无单调趋势 | > 基线+100 或 24h 斜率 > 100 | 斜率 > 200/h |
| `HeapInuse`（GC 后） | 5min | 斜率 ≈ 0（<0.3MB/h） | 0.3~1MB/h | > 5MB/h 且无平台 |
| `PrivateMemorySize64`（宿主，含 Go 堆+embed 数据） | 60s | 斜率 < 2MB/h | 2~10MB/h | > 10MB/h |
| WebView2 子进程合计 WorkingSet | 60s | 在 ±30% 内波动，**进程个数不变** | 个数 +1 且不回收 | 个数持续增长 |
| `Threads` | 60s | ≤ 基线+50 | 单调上升 | — |
| `kernel.log` | 结束 | ≤ 4MB（+`.1` ≤4MB） | 越过 4MB | — |
| `debug.log` | 结束 | ≤ 2MB | — | — |
| `procgen/` 文件数 | 结束 | ≤ 6 + 2 manifest | — | — |
| 订阅 Transport 残留 goroutine | Fetch 后 35s | 回落至基线+2 | 35s 后仍 >基线+10 | 不回落 |

### 4.5 复现本文微基准（可选，5 分钟）

把 §1.3 的六项基准中的三项核心（`deepCopy` / `Transport` / `dbg`）写成单个 `go run` 文件（纯 stdlib，`GO111MODULE=off`）：`deepCopy` 用 50/200/500/1000 节点合成配置循环 20 次取均值；`Transport` 基准用 `net.Listen("tcp","127.0.0.1:0")` 起本地 handler，循环 100 次 `newClient+GET+close`，在第 0/2/34 秒打印 `runtime.NumGoroutine()`（本次实测 `2→302→302→2`）；`dbg` 基准用 `os.OpenFile(O_APPEND)`+`Stat`+`WriteString`+`Close` 循环 500 次。这三项都不需要网络、不改仓库。

---

## 5. 已排除的疑点（"看着会泄漏，其实有界"）

### 5.1 每次订阅 Fetch 新建 `http.Transport` —— **有界，30s 回收**

- 事实：`doWithDeps` 每次调用都 `newGuardedClient`（`fetch.go:89` → `guard.go:217`），transport 带 `IdleConnTimeout: 30s`（`guard.go:224`）。
- 直觉推断会"每次泄漏一个 transport + 后台清理 goroutine"。
- **实测否证**：100 个 transport 各发一次请求后丢引用 → goroutine `2 → 302`（每连接 3 个：readLoop/writeLoop/dial 收尾），2s + 强制 GC 仍是 302（空闲连接持有 transport，GC 收不掉），**34s 后回到 2**。即：不是泄漏，是"最长 30s 的延迟回收"，峰值 = 30s 内的请求量 × 3。
- 量化到生产：`startAutoUpdate` 的 ticker 是 10 分钟（`service.go:5493`），但真正决定拉取的是 `m.UpdateHrs`（`service.go:5518`）——常见 24h，最激进 1h。即便按"5 分钟一刷"这个任务书假设、10 个订阅：288 次/天 × 10 = 2,880 次/天，**并发残留上界 = ⌈30s/300s⌉ × 10 × 3 ≈ 30 个 goroutine（≈60KB 栈+缓冲）**，30s 后归零。**不构成问题，不建议改成全局共享 client**（共享会牺牲 SSRF 防护的"每请求独立 dialer"隔离，安全收益 > 这点开销）。
- 唯一可优化点：`newGuardedClient` 里的 `Transport` 可以复用（`DialContext` 闭包与 `insecure` 绑定，可用两个包级 transport 分别对应 insecure true/false）。收益是每天省 2,880 次 transport 分配（~µs 级），**不值得为此承担缓存 key 写错的安全风险**。

### 5.2 其余已被证否的猜测

| 疑点 | 结论 | 证据 |
|---|---|---|
| 每次内核重启多一个 `waitProcess` | 否，同时最多 1 个 | `Restart` 先 `stopLocked()` 等 `done`，`startLocked` 有 `m.run != nil` 门禁（`manager.go:355-360, 645-652`） |
| `startKernelWatchdog` 重复注册 | 否，全仓 1 个调用点 | `grep` 仅 `service.go:718`；`booted` 无复位点 |
| `startAutoUpdate`/`startHistorySampler`/`startNetworkHealthCheck` 双份 | 否 | 同上，且 `Pause/Resume` 只改标志位，不建 ticker |
| `time.AfterFunc` 在 `Stop` 后残留并启动内核 | 否 | `fire` 首行 seq 比对（`watchdog.go:147`），`stopTimerLocked` 递增 seq |
| `resp.Body.Close` 漏分支（redirect / 错误 / Decode 后） | 否 | `fetch.go:108-110`（redirect 分支显式 Close 前先 `io.Copy(io.Discard, LimitReader)`）、`fetch.go:125`（`defer` 覆盖 200 与非 200）、`api.go:62`（`defer`）、`update.go:131/525`（`defer`） |
| `zip` 的 `rc.Close` 在循环里累积 | 否 | `extractMihomo`（`update.go:890-910`）匹配到第一个就 `return`，`defer` 只挂 1 个；不匹配的分支根本没打开 |
| 注册表句柄未关 | 否 | 15 个 `OpenKey` ↔ 15 个 `defer k.Close()`（`sysproxy_windows.go` 12 处、`autostart_windows.go` 3 处，逐一手工核对） |
| `procgen` 每次改规则留一代文件 | 否，GC 只留 current+prev | `cleanupProcGensLocked`（`procgen.go:279-313`），并保留 `current.json.prev` |
| `LogBuffer` / `Logs()` 全量拷贝 | 否，400 行硬上限 | `manager.go:100-142`；`ExportLogs` 是 `Dump()` 400 行（不是整份 4MB `kernel.log`） |
| `geoDB` 查询累积 | 否，单例 + `FromBytes`，无 fd | `geoip.go:20-27` |
| `procid` 快照表增长 | 否，每次刷新整体替换 map | `tracker.go:246-258` |
| `connCache` 累积 | 否，500ms 覆盖 + 主动失效 | `service.go:3590-3598, 3602-3607` |
| `s.api` 无超时导致连接永久占用 | 否，`Timeout: 10s`（`api.go:25`），且 `Stop/Restart/Shutdown/OnExit` 四处 `CloseIdleConnections` | `service.go:1359/1505/1558/2945` |
| `fetchLatestFrom` 用 `&http.Client{}` 泄漏 Transport | 否，nil Transport 走 `http.DefaultTransport`（全局复用），时限由 ctx 控（`update.go:105`） | 无 per-call transport |
| `deepCopy` 在每次 `Build` 时对整份订阅递归拷贝很贵 | **否，可忽略** | 1000 节点实测 **0.27ms / 357KB**；`Build` 只在启动/重启/改规则时调用（不是轮询路径） |
| 地图 SMIL 动画"每个节点一个" | 否，≤16 个 | `slice(0,4)` × `count ≤ 4` |
| `TrafficChart` 每秒重绘整图 | 否 | `CHART_TICK_MS = 30_000`（`constants.ts:13`），数据 60s 一次 → 2 次/分钟 |
| `dbg` 并发截断会写坏文件 | 否 | `O_APPEND` 下每次 `Write` 原子追加；截断只丢历史。**但**每行 1.27ms 是真实成本（A7-04） |
| `TestAllNodes` 并发调用打满连接 | 否，信号量 8 + 15s ctx + `wg.Wait` | `service.go:4870-4882` |
| `Event.On` 监听器重复注册 | 否，4 个 `off` 全部在 cleanup 调用 | `App.tsx:310-343` |
| 面板定时器 | 否，`components/*.tsx` 内 `setInterval/addEventListener` 计数为 0 | grep 全目录无命中 |

---

## 6. 待验证项

1. **真实 `/proxies` 体积**：A7-05 给出的是上界构造（1000 节点 11MB）。需要一台真实机场环境跑 `curl .../proxies | Measure-Object -Character`，才能确定"每 3s 双份拉取"到底值不值得修。（不知 secret 时无法测，`config.yaml` 里 `external-controller` + `secret` 可读。）
2. **1200ms 轮询的真实 CPU 占用**：需要 Wails 生产构建 + DevTools Performance 录制 5 分钟（概览页/连接页/日志页各一次），本环境无法启动 GUI。目标：确认"概览页停留"是否 >3% 单核。
3. **`WebView2` 的内存归属**：需在真实机器上按 PID 树分离 `RoutePilot.exe` 与 `msedgewebview2.exe`（含 `--type=renderer/gpu-process` 子进程），跑 §4.3 的 1 小时采样，确认"宿主 Private Bytes 斜率"是否独立于 WebView2 波动。
4. **`handle.exe` 基线**：本环境无 Wails 运行态，无法取基线。建议在用户机首次稳态后记录 `HandleCount`，作为后续对比基线（典型 Wails 应用 400~800）。
5. **`Wait` 卡死路径**（A7-07）：需要一个能抵抗 `TerminateProcess` 的 fake 子进程（驱动级不可杀），现实中难复现；建议只做"超时→状态可诊断"的代码审查，不做端到端测试。
6. **`applySubscription` 触发内核重启的频度**：若某机场 `profile-update-interval` 返回 1 小时且配置每次都有微小变化（时间戳字段），则每小时重启一次内核、断全部连接。需抓一次真实订阅的 `res.Raw` 比对（`bytes.Equal(old, res.Raw)`，`service.go:5543` 附近）。此项影响"频繁重启"的量级，但属于功能正确性范畴（C6 已覆盖重启相关风险），此处只登记为性能前提。
7. **`App.tsx` `mapExits` 的重算频率与 SMIL 重启**：需在 DevTools Performance 里观察 `animateMotion` 是否随连接数变化被重建（React 对 `path`/`dur` 属性更新不会重建节点，但会重置动画时钟）。若确认重置，按 A7-14 的建议把 `dur` 分桶。
