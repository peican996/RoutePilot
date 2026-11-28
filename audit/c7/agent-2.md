# RoutePilot C7 审计 · Agent 2：并发 / 竞态 / 状态机（只读）

- 仓库：`C:/Users/wpc/WorkBuddy/代理/proxdeck`
- 基线：`3f1ee3e0ca07bc3442d978207327fdc31e3d2d2c`（`git rev-parse HEAD` 实测一致；`git status --porcelain` 仅 `?? audit/c7/`）
- `git diff --stat 39ca02c..HEAD` = **8 files changed, 2973 insertions(+)**，全部是 `audit/*.md` → 源码与 C6 基线逐字节相同
- 只读：未修改任何源码 / 测试 / 配置，未做 git 写操作。唯一写入：本文件
- 立场：C6 报告（`audit/agent-2.md`、`audit/FINAL-AUDIT.md`）只当线索，不当结论。凡与 C6 重合的条目只写增量证据，并标注「与 C6 重合：RP-xxx」，**不重复计数**

## 0. 计数摘要

| 等级 | 数量 | 编号 |
|---|---|---|
| P0 | 0 | — |
| P1 | 0 | — |
| P2 | 4 | A2-01、A2-02、A2-03、A2-04 |
| P3 | 7 | A2-05 ~ A2-11 |
| **合计（新增）** | **11** | |
| 与 C6 重合但补充了新交错/新路径 | 5 | RP-003/004（A2-01 相邻）、RP-008（A2-02）、RP-010（A2-07）、RP-011（A2-04）、RP-028（A2-11） |

**核心结论三条**

1. **未发现 ABBA 死锁环。** 锁序实际是严格全序 `lifeMu → proxyMu → mu`，另有 `subsMu/rulesMu → mu`、`rulesMu → procGenMu → mu`，全部单向且可证明无反向边（依据见 §2.4）。任务书怀疑的 `setTUN` 反向边**不成立**——`restart()` 在 `withProxyTx` 返回**之后**才调用（`service.go:2320` 结束事务、`:2361` 才重启），`setTUN` 全程不同时持有 `proxyMu` 与 `lifeMu`。
2. **真正的问题不是"锁用错"，而是"锁没覆盖意图"**：`lifeMu` 只保证同一时刻一个生命周期事务，但没有任何变量记录"用户想要内核是开还是关"。于是 (a) 只要 `IsRunning()` 在 Stop 尚未走到 `mgr.Stop` 时被读到 true，7 处"检查 → `RestartKernel()`"的写路径（订阅刷新/切换/删除/导入/规则热更回退）就会在 Stop 结束后把内核重新拉起，并顺手 `resumeWatchdog`（A2-02）；(b) `setTUN(true)` 在准备段与重启段之间内核消失时，会**提交 `tunOn=true` 而不重启内核**，把系统代理留在关闭状态（A2-01）。
3. **`afterStart` 的尾段是代际机制的破口**：`selectProcessTargets()` / `restoreSelections()`（`service.go:1235,1238`）既不做 `generationCurrent` 检查，也不用代际 ctx，用 `context.Background()` 逐个发 API 调用；`StopKernel/Shutdown` 的 `waitAfterTasks` 必须等它们跑完（A2-03）。

---

## 1. 范围与执行记录

### 1.1 文件清单（`wc -l` 实测）

| 文件 | 行数 | 本报告关注点 |
|---|---|---|
| `service.go` | 6054 | 全部锁、代理/TUN 事务、代际、订阅、规则、持久化 |
| `main.go` | 513 | 单实例、退出路径、托盘回调（并发调用方） |
| `procgen.go` | 327 | 进程规则 generation 发布 |
| `internal/kernel/manager.go` | 770 | opMu/mu、Start/Stop/Restart/Close、waitProcess |
| `internal/kernel/watchdog.go` | 341 | wd.mu、fire/ReportExit/Pause/Resume |
| `internal/kernel/api.go` | 289 | HTTP 客户端（并发安全确认） |
| `internal/kernel/job_windows.go` | 118 | jobObject.mu |
| `internal/safego/safego.go` | 62 | panic 兜底语义 |
| `internal/procid/tracker.go` | 260 | tracker.mu 持锁范围 |
| `internal/procid/procid.go` / `source_windows.go` | 258 / 131 | 无共享可变状态确认 |
| `internal/subscription/fetch.go` | 509 | 无包级可变状态确认 |
| `frontend/src/App.tsx` | — | 轮询/事件（只作为并发消费者） |

### 1.2 执行的命令与结果

| 命令 | 结果 |
|---|---|
| `git rev-parse HEAD` / `git status --porcelain` | 基线一致，仅 `audit/c7/` 未跟踪 |
| `git diff --stat 39ca02c..HEAD` | 8 文件 / +2973，全为 `audit/*.md` |
| `grep -n "sync\.\|Mutex\|atomic\." service.go` | 14 把锁，**0 处 `atomic`**、**0 处 `sync.Once`** |
| `grep -rn "close(" --include=*.go .`（排除 `.Close()`） | 仅 `manager.go:577,597` 两处 `close` |
| `grep -rn "sync.Once\|atomic\." --include=*.go .`（非测试） | **0 命中** |
| `awk` 扫描"持 `s.mu` 期间调用会再取锁的函数" | 仅 1 处误报（`service.go:5316` `s.admin()`，不取 `s.mu`） |
| `go test -count=1 -race -run 'TestTUN|TestGeneration|TestStaleAfter|TestShutdownWaits' .` | `ok routepilot 3.441s`（基线绿；下面每条 P2 都是现有测试覆盖不到的） |

### 1.3 与 C6 的差异定位

C6 的并发章节结论是"未发现环、只有 watchdog 意图问题 + OnExit 非原子 + waitProcess panic"。本轮新增的是**路径级**问题：同一根因（缺少意图/代际）在**非 watchdog 路径**上的多处实例，以及 `setTUN` 提交段的一个确定性状态错误。C6 完全没看 `setTUN` 的"内核在准备段消失"分支（`c4_tun_test.go` 只测了 `on=false` 且无内核的情形，见 `c4_tun_test.go:204`）。

---

## 2. 锁清单、加锁点与锁序图

### 2.1 全量锁清单（21 把）

| # | 锁 | 声明 | 保护的数据 | 持有期间的阻塞操作（关键） |
|---|---|---|---|---|
| 1 | `dataDirMu` RWMutex | `service.go:114` | `dataDirOverride` | 无（叶子锁，仅测试写入） |
| 2 | `CoreService.mu` RWMutex | `service.go:156` | 全部标量状态：端口/secret/proxyOn/tunOn/mode/backup/restore*/winHTTP*/gen/genCancel/sub*/procRules/afterClosed 之外的一切 | 仅内存拷贝；`saveAppStateErr` 只在 RLock 内做快照，写盘在锁外（`5391-5436`→`5444`） |
| 3 | `idLogMu` Mutex | `service.go:223` | `idLogAt` 限频表 | 无（`dbg` 在锁外，`3712`） |
| 4 | `lifeMu` Mutex | `service.go:233` | 串行化 Start/Stop/Restart/Shutdown | **持锁等待**：`waitAfterTasks`（可数秒~15s）、`proxyMu`、`mgr.Stop`（≤5s）、`configgen.Write` |
| 5 | `proxyMu` Mutex | `service.go:245` | 全部系统代理/WinHTTP 注册表事务 | 注册表 I/O、`netsh`（无超时，RP-028）、`atomicWriteFile`（fsync） |
| 6 | `subsMu` Mutex | `service.go:260` | 订阅提交段（刷新/切换/删除/清空/自动更新） | 文件读写（订阅原文/元信息） |
| 7 | `rulesMu` Mutex | `service.go:265` | 进程/网站规则读-改-写 | 写盘 + `publishProcRules`（procGenMu） |
| 8 | `procGenMu` Mutex | `service.go:269` | procgen generation 发布/解析/清理 | 3 文件写 + manifest + 目录扫描删除 |
| 9 | `afterMu` Mutex | `service.go:281` | `afterClosed` + `afterWG.Add` 的登记互斥 | 无（Add 后立刻放锁） |
| 10 | `trafficMu` Mutex | `service.go:289` | lastUp/lastDown/rate* | 无 |
| 11 | `histMu` Mutex | `service.go:297` | `history` | 无（写盘在锁外） |
| 12 | `delayMu` Mutex | `service.go:301` | `delayHistory` | 无 |
| 13 | `verMu` Mutex | `service.go:305` | `verCache/verCached` | **持锁发网络请求**：`api.Version(ctx)` 2s（`1414-1419`） |
| 14 | `connMu` Mutex | `service.go:311` | `connCache/connCacheAt` | **持锁发网络请求**：`api.Connections(ctx)` 最长 3s（`3588-3599`） |
| 15 | `Manager.opMu` | `manager.go:254` | 串行化 Start/Stop/Restart/Close | `cmd.Start`、`awaitReady`（≤15s）、`stopLocked`（≤5s） |
| 16 | `Manager.mu` | `manager.go:256` | `state/run/lastErr/closed/OnExit` 读 | 仅内存 |
| 17 | `LogBuffer.mu` | `manager.go:92` | `lines/seq` | 无 |
| 18 | `logWriter.mu` | `manager.go:187` | 日志文件写 + 行切分 | 文件写/滚动 |
| 19 | `Watchdog.mu` | `watchdog.go:52` | crashes/timer/timerSeq/stopped/paused/exhausted/restarting/pendingAgain | `logf`→`s.dbg` 文件写（`124,185,213`） |
| 20 | `Tracker.mu` | `tracker.go:66` | 进程快照缓存 | **持锁枚举全系统进程** `src.List()`（`186`）、`OpenProcess` 校验（`139,147`）、文件身份查询（`153`） |
| 21 | `jobObject.mu` | `job_windows.go:27` | handle/closed/initErr | `CreateJobObject`/`AssignProcessToJobObject` |

> C6 说"`service.go` 13 把锁"（`audit/FINAL-AUDIT.md` RP-066），实测 **14 把**（含 `dataDirMu`）。

### 2.2 `service.go` 各锁的加锁点（行号）

- `lifeMu`：`1433`(Start) `1473`(Stop) `1522`(restartKernel) `1328`(Shutdown)
- `proxyMu`（唯一入口 `withProxyTx:1616`）：`1617`；调用方 `1629` `1636` `1735` `1829` `1985` `2084` `2092` `2252` `2502` `2671`
- `s.mu`：写点 40+ 处，关键为 `1711`(backup+proxyOn) `1885`(Pending 落盘后) `1904`(提交还原) `2148`(reconcile 提交) `2232`(tunChanging) `2434/2452`(TUN 提交) `2770`(Import) `4235`(切换订阅) `4603`(apply 提交) `4791`(selections) `5937`(procRules)
- `subsMu`：`4206` `4329` `4576` `4672` `5563` `5593`
- `rulesMu`：`5690` `5742` `5902`
- `procGenMu`：`procgen.go:66,184`（外加 `service.go` 无直接引用）
- `afterMu`：`1086`(spawn) `1104`(closeGate)
- `connMu`：`3588`(请求+缓存) `3603`(失效)
- `verMu`：`1406`(读+网络) `1424`(清)
- `idLogMu`：`3702`
- `trafficMu`：`3755`
- `histMu`：`3094` `3796` `3818` `3825` `3836`

### 2.3 持锁期间调用的其他函数（可能"锁套锁"）

| 持锁 | 期间调用 | 是否再取锁 |
|---|---|---|
| `lifeMu` | `invalidateKernelGeneration` / `beginKernelGeneration` | `mu.Lock` |
| `lifeMu` | `waitAfterTasks` | `afterMu` + `afterWG.Wait`（**等待 goroutine 退出**） |
| `lifeMu` | `SetSystemProxy` / `restoreSystemProxy` / `retryTunProxyRestore` / `restoreWinHTTPIfPending` | `proxyMu → mu` |
| `lifeMu` | `clearVersionCache` / `invalidateConnCache` / `pauseWatchdog`/`resumeWatchdog` / `wd.Stop` | `verMu` / `connMu` / `wd.mu` |
| `lifeMu` | `s.mgr.Start/Stop/Restart` | `opMu → mu`（+ 最长 15s 就绪探测） |
| `proxyMu` | `setSystemProxyLocked` / `restoreSystemProxyLocked` / `reconcileProxyLocked` / `restoreTunExternalProxyLocked` / `restoreWinHTTPIfPendingLocked` / `takeOverWinHTTP` | `mu.R/Lock`；**只调用 `*Locked` 变体**（已逐个核对，无重入） |
| `proxyMu` | `saveAppStateErr`（`2266,2304,2524,2595`） | `mu.RLock`（快照）→ 锁外写盘 |
| `subsMu` | `currentSubURL`(4578) / `saveSubs`(4629) / `persistSubMeta`(5587) / 内联 `mu.Lock` | `mu.RLock` |
| `rulesMu` | `persistProcRuleSnapshot` → `publishProcRules` | `procGenMu → mu` |
| `procGenMu` | `setProcGenPaths` / `writeLegacyProcSnapshot` | `mu.Lock` / `dbg` |
| `wd.mu` | `logf` → `s.dbg` | 无 Go 锁 |
| `Manager.mu` | 只读 `cb := m.OnExit`；回调在锁外执行（`593-600`） | — |
| `Tracker.mu` | `src.List` / `verify` / `file` / `logf` | 无 Go 锁（Win32 调用） |

### 2.4 锁序图与反向边判定

```
                       ┌──────────────┐
            (1511,1467)│   wd.mu      │  ← 只在 pause/resume/Stop 时短暂持有
                       └──────────────┘        fire() 调 restart 前已释放（watchdog.go:167）
        lifeMu ──┬──► proxyMu ──┬──► mu
          │      │              └──► (注册表 / netsh / fsync)
          │      ├──► verMu
          │      ├──► connMu
          │      ├──► afterMu
          │      └──► opMu ──► mu / jobObject.mu
          ├──► mu
          ├──► wd.mu
          └──► verMu / connMu

        subsMu ──► mu
        rulesMu ──► procGenMu ──► mu
        connMu  ──► (HTTP 3s)            [不取 tracker.mu：identifyConnection 在 connections() 返回后调用]
        tracker.mu ├──► (Win32: 枚举/OpenProcess)
                   └──► s.dbg（无锁）
        logWriter.mu ──► LogBuffer.mu
```

**边全集（持 A 时取 B，均带证据）**

| # | A → B | 证据 |
|---|---|---|
| E1 | lifeMu → mu | `1331`、`1453`、`1487`、`1543`、`1050/1063` |
| E2 | lifeMu → afterMu | `1086`(由 `1468/720/1563` 调用的 afterStart 内) 、`1104` |
| E3 | lifeMu → proxyMu | `1496`→`1617`；`1348/1352/1355`→`1617` |
| E4 | lifeMu → verMu | `1465`、`1502`、`1555` |
| E5 | lifeMu → connMu | `1466`、`1503`、`1556` |
| E6 | lifeMu → wd.mu | `1467`、`1511`、`1561`、`1340` |
| E7 | lifeMu → opMu → mu | `1460`、`1507`、`1550` |
| E8 | proxyMu → mu | `1643`、`1834`、`1736`、`1954`、`1990`、`2101`、`2261`、`2556`、`5391` |
| E9 | subsMu → mu | `4208`、`4235`、`4578`、`4603`、`4673`、`5564`、`5601` |
| E10 | rulesMu → mu | `5691`、`5743`、`5904`、`5921` |
| E11 | rulesMu → procGenMu | `5933`→`procgen.go:66` |
| E12 | procGenMu → mu | `procgen.go:265`(`setProcGenPaths`) |
| E13 | opMu → mu / jobObject.mu | `manager.go:355,424,443,619,677`；`406`、`683` |
| E14 | logWriter.mu → LogBuffer.mu | `manager.go:211` |
| E15 | tracker.mu → 文件/进程枚举 | `tracker.go:186,139,153` |
| E16 | wd.mu → 文件（`dbg`） | `watchdog.go:124,185,213` |

**反向边搜索：全部为 0**

1. **`mu → 任何锁`：0**。用 awk 扫描"`s.mu.Lock()` 到 `Unlock` 之间调用 `saveAppState*/persist*/restore*/SetSystemProxy/RestartKernel/StopKernel/StartKernel/withProxyTx/publishProcRules/TUNState/ProcessRules/Quitting/IsShuttingDown`"→ 唯一命中 `5316` 的 `s.admin()`，其实现（`358-363`）不取任何锁。
2. **`proxyMu → lifeMu`：0**。10 个 `withProxyTx` 闭包逐个核对（`1629,1636,1735,1829,1985,2084,2092,2252,2502,2671`），闭包内只有注册表 I/O、`*Locked` 变体、`saveAppStateErr`、`mu`。**特别是 `setTUN`：`withProxyTx` 在 `2320` 已结束，`restart()` 在 `2361-2362` 才调用**，两者从不重叠。
3. **`subsMu → lifeMu`：0**。6 条路径全部"先 `Unlock` 再 `RestartKernel`"：`4245→4249`、`4386→4387`、`4399→4401`、`4630→4637`、`4687→4690`、`5618→5622`（`applyInactiveSubscription` 解锁后才调 `applySubscription`，后者再按前五条执行）。
4. **`rulesMu → lifeMu`：0**。`SetProcessRule` 在 `5940` 解锁后才 `RestartKernel`（`5957`）；`SetSiteRuleWithType`/`deleteSiteRule` 在 `5713/5763` 解锁后才 `applyGeneratedConfig`（`5715/5765`）。
5. **`procGenMu → rulesMu`：0**；`mu → procGenMu/subsMu/rulesMu`：0。
6. **`wd.mu → lifeMu`：0**。`fire` 在 `watchdog.go:165-167` 置 `restarting` 后**先 `w.mu.Unlock()`** 再 `restart()`（`171`）；`Pause/Stop/Resume` 全程只持 `wd.mu`。
7. **`afterMu → lifeMu/proxyMu`：0**（`afterMu` 只护 `afterClosed` 与 `Add`）。
8. **`mgr.mu → 上层`：0**（`OnExit` 在 `mgr.mu` 释放后调用，`593` 取值 → `594` 解锁 → `600` 调用）。

**结论：图是 DAG，无环；`lifeMu → proxyMu → mu` 是主链全序。任务书假设的 `setTUN → proxyMu → lifeMu` 反向边不成立。**

> 代价：因为 `fire` 必须释放 `wd.mu` 才能调 `restart()`，看门狗对"已进入执行的重启"没有撤销点 → C6 RP-008。这是锁序设计的必然取舍，不是死锁。

---

## 3. 12 个必答问题（直接回答）

| # | 问题 | 结论 |
|---|---|---|
| Q1 | 锁顺序反转 / 死锁 | **未发现环**。全部 16 条边见 §2.4，7 类反向边逐一证伪。触发任意两条并发操作（如 `StopKernel ∥ SetSystemProxy`）最多互相排队，不会互等。唯一"持锁等待另一把锁的持有者"，其持有者不再取前一锁。 |
| Q2 | 重入调用（同锁自死锁） | **不存在**。命名对全部正确：`SetSystemProxy`→`withProxyTx`→`setSystemProxyLocked`；`restoreSystemProxy`→`...Locked`；`reconcileProxy`→`...Locked`；`SetTUN`→`setTUN`（公开层无锁）。`setTUN` 的准备闭包调的是 `restoreSystemProxyLocked`（`2278`，已持 `proxyMu`，正确）；`persistProcRules`→`publishProcRules` 取的是另一把 `procGenMu`。`sync.Mutex` 不可重入的风险点在 `s.mu`：0 处"持写锁再调 `RLock`"。 |
| Q3 | TOCTOU | 5 类：(a) `setTUN` 的 `kernelRunning()` → `restart()`（**真缺陷，A2-01**）；(b) `mgr.IsRunning()` → `RestartKernel()`（**真缺陷，A2-02**，7 处）；(c) `StartKernel` 的 `Status()` 预检 → `mgr.Start`（安全：`Manager.startLocked` 在 `mu` 内做最终判定 `manager.go:360-367`）；(d) `SetSystemProxy(true)` 的 `kernelRunning()`（安全：检查在 `proxyMu` 之内 `1641-1653`，而 Stop 的还原同样要 `proxyMu`，见 §5-4）；(e) `os.Stat` → `Rename`（`procgen.go:166-173` 在 `procGenMu` 内，`openKernelLog:170-172` 只在 `opMu` 启动事务内，均无并发）。 |
| Q4 | double close | **不可能**。全仓仅 `manager.go:577`(exited)、`597`(done) 两处 `close`，都在唯一 `Wait` goroutine（`safego.Go`，每个 `processRun` 只起一次，`430`）。`watchdog.timer` 用 `timerSeq` 而不是 close。`jobObject.close` 有 `closed` 幂等位（`105-108`）。**仓库 0 处 `sync.Once`、0 处 `atomic`**——这里不需要，因为关闭点天然单写者；但也意味着 A2-06 的状态字段没有任何原子性保证。 |
| Q5 | 重复启动（Service/Manager/watchdog 三方） | **结构上不可能产生两个进程**，但可能"多启一次"。三方只有两个入口能并发：Service 层（`lifeMu`）与 watchdog（`restartKernel` 也取 `lifeMu`）→ 串行；`mgr.Start` 直调只出现在 `Boot`（`710`），而 `Boot` 在 `app.Run()` 之前同步执行（`main.go:180`），UI 尚不存在。**最坏交错 = RP-008**：fire 已通过门禁 → 用户在 `lifeMu` 内 Start 成功 → fire 拿到 `lifeMu` 再 `mgr.Restart` 杀一次。`opMu` 保证不会并存。 |
| Q6 | 状态回退 | 5 处 `s.backup = ...` 与 `proxyOn/restoreProxy` 回滚点：**在 `proxyMu` 内的都安全**（`1712,1886,1905,2149/2174,2471`）；**唯一不安全的是 `setTUN` 在进事务前抓的 `prevProxyOn/prevBackup`（`2240-2241`）在失败分支回写（`2327,2340,2347`）**——与 C6 RP-004 同根（重合，不另计）。`Manager` 侧 `Stopped` 覆盖 `Failed` 仅发生在 `m.run==nil && state!=Failed`（`653`），是合理归一；`waitProcess` 清 `lastErr`（`587`）在非主动退出时不清。无"旧状态覆盖新状态"的新增实例。 |
| Q7 | 旧请求覆盖新请求 | `afterStart` 的 11 个副作用点里 **9 个有代际检查**（`/version` 循环 `1128`、hook `1141/1147`、`/configs` `1154`、`mixedPort` 提交 `1159`、端口校正 `1171`+`withProxyTx`、`reconcileProxyForGeneration` `1183`+`withProxyTx`、`restoreTUN/restoreProxy` 消费 `1195`、`tunOn=true` `1216`、`setSystemProxyForGeneration` `1221`+`withProxyTx`），**2 个没有**（`selectProcessTargets`/`restoreSelections`，A2-03）。订阅侧 `subsMu + expectActive` 覆盖了"刷新中切走"（`4578`），但**不覆盖"刷新完成时正撞上用户 Stop"**（A2-02）。`s.backup` 的跨事务覆盖由 `proxyMu` 兜住。 |
| Q8 | goroutine 泄漏 | 每次 Start 只多 1 个 `afterStart` goroutine（`spawnAfterTask:1094`，15s ctx 上界）+ kernel 的 1 个 `waitProcess`（`430`，随进程退出）。二者都有终点；`afterWG` 保证 Stop/Restart 前收尾。**不泄漏，但会拖住**（A2-03：尾段无 ctx，实际终点由 API 超时决定）。周期任务（自动更新/采样/健康检查/托盘）在 `Quitting()` 后自行 return。 |
| Q9 | channel 阻塞 | **无无缓冲 channel 的发送**。全部 channel 只有：`r.exited`/`r.done`（只 close 不 send）、`time.Timer`、`sem`（`make(chan struct{}, 8)`，`service.go:4874`）。唯一的无界等待是 `manager.go:498` `<-r.done`（需 panic 落在 577~597 之间，见 A2-07）。 |
| Q10 | context 取消不完整 | 3 处：`selectProcessTargets`（`1032` `Background`+15s）、`restoreSelections`（`4809` 每组 `Background`+5s）、`cachedVersion`（`1414` `Background`+2s，且持 `verMu`）。`withProxyTx(0,nil,…)` 的 10 个调用点没有 ctx，靠注册表调用本身快速返回；**但 `netsh` 无超时（RP-028）会让 `proxyMu` 无限期占用，进而卡住持 `lifeMu` 的 `Shutdown`**（A2-11）。 |
| Q11 | 异步回调用过期对象 | **没有过期对象**：`s.mgr`、`s.api` 全生命周期只写一次（`659`、`682`），`ResetCore` 只换磁盘文件不换对象；`s.geoDB` 只在 Boot 写。watchdog 的 `Restart` 闭包（`2900-2905`）每次调用都重新读 `s.mgr`，`opts.Restart` 不缓存配置。真正的问题是赋值可见性：`mgr.OnExit = ...`（`2940`）不持 `m.mu`，而 `waitProcess:593` 持锁读 → 与 C6 RP-040 重合。 |
| Q12 | Stop 与后台任务并发 | 5 步顺序正确（`wd.Stop` → 失效代际 → `waitAfterTasks(true)` → 还原代理 → `mgr.Close`），且每步之间没有新的写状态注册者：`spawnAfterTask` 在 `afterClosed` 后拒绝新任务（`1087`），`restartKernel` 在 `shuttingDown` 后拒绝（`1525`）。**但 3 个周期任务不在 `afterWG` 里**（自动更新/流量采样/健康检查），它们可在 `mgr.Close()` 之后继续写 `subs.json`/`history`/发事件（A2-09）；`mgr.Close()` 与 `waitProcess` 对 `m.run` 的写都在 `m.mu` 内且 `Close` 等 `r.done`，无重叠。 |

---

## 4. 问题清单

> 每条都给出"确定性交错或可复现用例设计"；无法给出者标 **待验证**。

### A2-01 · P2 · `setTUN(true)` 在"准备段"与"重启段"之间内核消失时，把 `tunOn` 提交为 `true` 却不重启内核 → 系统代理保持关闭 + UI 谎报 TUN 已开 + 开关被自己的状态机锁死

| 字段 | 内容 |
|---|---|
| 等级 / 置信度 | P2 / 机制**高**（分支确定，可用现有注入点写出确定性用例）；有害终态的可达性**中**（需 Stop 先完成或看门狗不可用，见"触发条件"） |
| 文件 | `service.go` |
| 函数 | `setTUN` |
| 代码位置 | 门禁 `2228`（`if on && !s.kernelRunning()`）；`tunChanging=true` `2237`；准备段 `2252-2320`（`restoreSystemProxyLocked:2278` → `proxyOps().Disable():2282` → 快照落盘 `2304`）；重启门 `2361-2362`（`if s.kernelRunning() { restart() }`，**无 else**）；提交 `2432-2448`（`tunOn=true` / `proxyOn=false` / `backup={}`） |
| 描述 | 开 TUN 的语义是"先关系统代理 → 重启内核带 TUN → 提交 `tunOn=true`"。第 2 步被写成条件语句而不是事务步骤：`kernelRunning()` 为 false 时**直接跳过重启**，随后无条件提交 `tunOn=true`。而第 1 步已经把系统代理关了。提交之后 `setSystemProxyLocked(true)` 会被 `if tun { return "TUN 已开启…" }`（`1666-1668`）拒绝，用户无法用常规开关自救。 |
| 触发条件 | 共同前提：`2361` 的 `kernelRunning()` 返回 false，使重启被跳过。三种来源：**(a) 用户 Stop**：`StopKernel` 先拿到 `lifeMu`、在准备段之前或之后完成 `mgr.Stop`（`1507`），使 `2361` 时内核已停；此时 `pauseWatchdog`（`1511`）已执行，**没有任何人会把内核拉回来** → 终态卡死。**(b) 看门狗已熔断**：内核此前连续崩溃耗尽 5 次额度，崩溃发生在准备段内 → `2361` 为 false 且 `exhausted=true` → 同样卡死。**(c) 内核自行崩溃且看门狗可用**：`2361` 为 false → 跳过重启 → 提交 `tunOn=true`；随后看门狗用 `options()`（`tunChanging=true` → `wantTUN=tunTarget=true`）重启内核，TUN 真的起来了 → **状态自愈**，只留下几秒"UI 说 TUN 已开但实际未接管"的窗口。**因此有害的是 (a)(b)**；(c) 是同一代码缺陷的良性表现。单调用确定性构造：`kernelRunningFn` 第一次 true、之后 false（现有测试注入点 `365-370`），即模拟 (a)(b) 的终态。 |
| 完整调用链 | `SetTUN(true)`（`2208`）→ `setTUN`（`2222`）→ `kernelRunning()`（`2228`，true）→ `mu.Lock` 置 `tunChanging/tunTarget`（`2232-2243`）→ `withProxyTx(0,nil,…)`（`2252`）→ `restoreSystemProxyLocked`（`2278`）→ `proxyOps().Disable()`（`2282`）→ `saveAppStateErr`（`2304`）→ **[并发 `StopKernel` 的 `SetSystemProxy(false)` 被本事务的 `proxyMu` 阻塞在 `1496→1617`，直到 `2320` 事务结束才继续，然后 `1507 mgr.Stop`、`1511 pauseWatchdog` 完成]** → `kernelRunning()`（`2361`，false）→ 跳过 `restart()` → `mu.Lock` 提交 `tunOn=true, proxyOn=false, backup={}`（`2434-2446`）→ `saveAppState`（`2447`）→ 返回 nil（**UI 收到"成功"**）。<br>注：`2320` 释放 `proxyMu` 后到 `2361` 之间只有几条指令，`setTUN` 与 `Stop` 的 `mgr.Stop` 在此处真正赛跑。若 `setTUN` 先到 `2361`（看到 true）则 `restart()` 会阻塞在 `lifeMu` 上、等 Stop 结束后**真的重启内核**（此时 TUN 生效、状态一致，退化为 A2-02 的"Stop 后又被拉起"）；只有 `mgr.Stop` 先完成才落入本条缺陷。这两条都是"锁序正确但意图丢失"的不同表现。 |
| 根因 | "TUN 已生效"这个后置条件只由 `restart()` 的返回值间接保证，但 `restart()` 被放在了 `if kernelRunning()` 里面；提交段不复核"内核此刻确实在跑且加载了 TUN 配置"。同时 `setTUN` 与生命周期事务之间没有互斥（它不取 `lifeMu`，只有准备段借了 `proxyMu`），所以"内核是否存在"这个前提可以在事务中途改变。 |
| 实际影响 | 终态：无内核、系统代理关闭（用户原本的代理设置被 `Disable()` 后只留在 `tunPrevRegistry` 快照里）、`tunOn=true`。① 浏览器等 WinINET 程序直接走直连（在国内等于多数站点不可达，用户感知为"断网"）；② UI/托盘显示 TUN 已开启；③ 点"系统代理"开关被拒绝（"TUN 已开启"），而 TUN 实际不存在 → 用户唯一的出路是关 TUN 再开代理。关 TUN 后能否自动恢复代理取决于 Stop 发生的时刻：若 Stop 在 `2240` 之前就把 `proxyOn` 改成了 false，则 `tunPrevProxyOn=false`，关 TUN 不会恢复代理；若 Stop 在 `2240` 之后才生效（本交错即如此，`prevProxyOn` 已捕获为 true），关 TUN 时因内核未运行只置 `restoreProxy=true`（`2492`），要等下次启动才恢复。两种情况都不会当场把代理还回来。④ 若用户点的是 Stop，看门狗已被 `pauseWatchdog`，内核不会自愈（崩溃场景下 watchdog 会用 `tunTarget=true` 重启，反而自愈——这条路径反而"看起来正常"）。 |
| 复现方法 | 单测（无需并发，用现成 harness `newC1Service`/`tunService`）：`svc.kernelRunningFn = func() bool { n++; return n == 1 }`（首次 true，之后 false），`restart := func() error { t.Fatal("不应重启") }`，调用 `svc.setTUN(true, restart)` → 当前实现返回 `nil`，且 `svc.tunOn==true`、`svc.proxyOn==false`、`fake.enabled==false`。修复后应返回错误且 `tunOn==prevTUN`、注册表已回滚。 |
| 修复建议 | 把"提交"绑定到"重启确实发生过"：`if err := s.restartForTUN(on); err != nil { 走失败回滚 }`，并在 `restart()` 返回后立刻在 `mu` 内复核 `s.mgr.Status().State == running`；`kernelRunning()` 为 false 时按"切换失败"处理（回滚注册表 + `errTUNKernelGone`），绝不提交 `tunOn`。根因修法是让 `setTUN` 成为 `lifeMu` 事务的一部分（例如 `withKernelLifecycle(func(){...})`），使"检查内核存在 → 重启 → 提交"不可被打断；仅在注册表段内保留 `proxyMu`。 |
| 测试建议 | 新增 `TestTUNEnableWithKernelGoneDoesNotCommit`：(a) 上面的单调用变体；(b) 并发变体：`restart` 注入点里先 `svc.StopKernel()` 再返回错误，断言 `tunOn==false`、`proxyOn` 回到切换前、注册表恢复。放 `c4_tun_test.go`（测试文件已存在，主控/整改阶段补，本阶段不新增）。 |
| 是否历史遗留 | 是（`git log` 中 TUN 事务重构后一直存在；`c4_tun_test.go:204` 只覆盖 `on=false` 的无内核分支）。与 C6 的关系：RP-003 只讨论"失败分支在 `proxyMu` 外写注册表"，未涉及"成功分支在没有内核时提交"。 |

### A2-02 · P2 · 任何"`IsRunning()` → `RestartKernel()`"的写路径都会把正在被用户停止的内核重新拉起（刷新结果落在 Stop 窗口内即触发）

| 字段 | 内容 |
|---|---|
| 等级 / 置信度 | P2 / 高（调用链确定；窗口来自真实超时值） |
| 文件 | `service.go` |
| 函数 | `applySubscriptionExpect` / `SwitchSubscription` / `removeSubscription` / `ClearSubscription` / `ImportConfig` / `applyGeneratedConfig` / `SetProcessRule`；被调 `restartKernel` |
| 代码位置 | 7 处前置检查：`4248`、`4400`、`4636`、`4689`、`2806`、`5803`、`5942`；`restartKernel` 只检查 `Quitting/IsShuttingDown`（`1525`）；`mgr.Restart` 对 `stopped` 状态直接"stop 空操作 + start"（`manager.go:662-668` + `stopLocked:620-623`） |
| 描述 | 这 7 处都是"内核在跑就重启以应用新配置"。`IsRunning()` 与 `RestartKernel()` 之间没有保存任何"用户是否想让它停"的信息；`RestartKernel` 拿到 `lifeMu` 时只问"程序是否在退出"，不问"内核是不是用户刚停的"。`Manager.Restart` 的 `stopLocked` 对 `StateStopped && run==nil` 返回 nil（成功），随后 `startLocked` 正常拉起 → **Stop 被完整忽略**。 |
| 触发条件 | 用户在"订阅刷新/切换/删除/导入/规则变更"进行中点了"停止内核"，且**刷新结果在 Stop 尚未完成时返回**。注意精确条件：`applySubscriptionExpect` 的 `IsRunning()`（`4636`）必须在内核状态仍是 `running` 时执行，即 `StopKernel` 已拿到 `lifeMu` 但还没走到 `mgr.Stop`（典型耗时在 `SetSystemProxy(false)`：注册表写 + 可能的 `netsh`，几十 ms 到数秒）。此时 `apply` 调用 `RestartKernel` → 阻塞在 `lifeMu` → Stop 完成后 restart 执行 → 内核被拉起。**反向顺序是安全的**（Stop 全部完成 → `IsRunning()` false → 跳过重启），所以这不是"每次都发生"，而是"Stop 期间完成刷新才发生"；窗口 = `StopKernel` 的持锁时长。刷新网络等待 90s（`4538`）/自动更新 60s（`5525`）只是让"刷新结果恰好在 Stop 期间返回"变得容易。 |
| 完整调用链 | 并发两条：<br>**A**：`RefreshSubscription`（`4658`）→ `subscribe`（`4535`）→ `fetchSubscription`（`4553`，最长 90s）→ `applySubscriptionExpect`（`4575`）→ `writeSubscriptionFiles`/`saveSubs`（`4585-4629`）→ `mu.Lock` 提交（`4603-4627`）→ `subsMu.Unlock`（`4630`）→ `mgr.IsRunning()`（`4636`，**true**）→ `RestartKernel`（`4249/4637`）→ `restartKernel:1522` 阻塞在 `lifeMu`。<br>**B**：`StopKernel`（`1473` 已持 `lifeMu`）→ `invalidateKernelGeneration` → `waitAfterTasks` → `SetSystemProxy(false)`（`1496`，慢点）→ `mgr.Stop`（`1507`）→ `pauseWatchdog`（`1511`）→ 释放 `lifeMu`。<br>→ A 继续：`restartKernel` 检查 `Quitting/IsShuttingDown`（均 false）→ `invalidateKernelGeneration` → `mgr.Restart`（`1550`）→ **内核重新启动** → `resumeWatchdog`（`1561`）→ `afterStart`。 |
| 根因 | 缺少"用户意图代际"。`lifeMu` 提供串行化，但不提供"谁赢了"；`gen` 只保护 afterStart 的副作用，不保护"内核该不该运行"。这与 C6 RP-008 是**同一个根因的第二条触发路径**（RP-008 是 watchdog 的已触发回调，本条是用户触发的写路径）。 |
| 实际影响 | ① `StopKernel` 返回成功后，内核在 `RestartKernel` 排到 `lifeMu` 时立刻被重新拉起，UI 状态从 stopped 跳回 running（用户看到"停止没生效"）；② `restartKernel(manual)` 末尾 `resumeWatchdog()`（`1560-1562`）把用户刚 `Pause` 的自动恢复**重新打开**，用户失去"不再自动重启"的意图；③ 系统代理保持关闭（Stop 已还原，restart 的 `afterStart` 不会重开，因为 `restoreProxy` 已被消费），所以不会造成隐私泄露，也不会留下"代理指向死端口"；④ 若刷新内容与当前一致（`maybeAutoRefresh` 的 `bytes.Equal` 分支 `5543` 已规避），不会走到重启，窗口只发生在内容真变化时。 |
| 复现方法 | 确定性构造（不需要竞速）：用现成注入点 `fetchSubscription`（`4532`）阻塞在 channel 上 → `go svc.Subscribe(url)` → 等它进入 fetch → 测试自己 `svc.proxyMu.Lock()`（模拟"Stop 正卡在注册表段"）→ `go svc.StopKernel()`（它会阻塞在 `SetSystemProxy(false)`）→ 释放 fetch，等 `applySubscriptionExpect` 走完 `IsRunning()==true` 并阻塞在 `lifeMu` → 释放 `proxyMu` → Stop 完成 → 断言 fake manager 的 `Start` 被再次调用、`Status().State==running`（当前会；修复后不应）。前端侧：点"刷新订阅"，在刷新完成前后的 1-2 秒内点"停止"。 |
| 修复建议 | 在 `CoreService` 增加单调 `intentEpoch`（由 `StartKernel/StopKernel/Shutdown/MarkQuitting` 自增，受 `mu` 保护）；`restartKernel` 在**取到 `lifeMu` 之后**读一次 epoch，并与调用方在发起时记录的 epoch 比对，不等则返回 `errIntentSuperseded`。对 7 处调用方，改为 `restartIfStillIntended(epoch, reason)`；或者更简单：这些路径在 `mgr` 状态为 `stopped` 时**只落盘不重启**（把"应用新配置"降级为"下次启动生效"），因为用户明确停过。watchdog 的 `restartKernel` 用同一把 epoch 即可同时修掉 RP-008。 |
| 测试建议 | `TestStopDuringSubscriptionRefreshNotResurrected`（注入 `fetchSubscription` barrier + fake manager 计数 `Start` 调用）；`TestSetProcessRuleAfterStopDoesNotRestart`（`SetProcessRule` 在 stopped 时返回成功且 `Start` 计数不变）。 |
| 是否历史遗留 | 是。与 C6 重合：RP-008 同根因（本条是新触发路径）；RP-020/021 讨论的是"连点导致多次重启"，不是"Stop 被覆盖"。 |

### A2-03 · P2 · `afterStart` 尾段 `selectProcessTargets` / `restoreSelections` 无代际检查、无 ctx：Stop/Shutdown 被拖住（持 `lifeMu` 等 `afterWG`），迟到的组选择会覆盖用户刚做的选择

| 字段 | 内容 |
|---|---|
| 等级 / 置信度 | P2 / 高（代码事实；阻塞时长 = 15s + 5s×已选组数，可算） |
| 文件 | `service.go` |
| 函数 | `afterStart` / `selectProcessTargets` / `restoreSelections` / `waitAfterTasks` |
| 代码位置 | `afterStart` 最后一次代际检查 `1231`，随后 `1235 selectProcessTargets()`、`1238 restoreSelections()`（**两者之后无任何 `generationCurrent`**）；`selectProcessTargets` 用 `context.Background()` `1032`；`restoreSelections` 每组 `context.Background()` `4809`；`waitAfterTasks` `1102-1109`（`afterWG.Wait()` 无超时）被 `Stop:1488`、`Start:1454`、`Restart:1544`、`Shutdown:1346` 调用 |
| 描述 | 代际机制的设计声明是"所有阻塞步骤前后都验证 generation，防止晚到的任务修改新实例"（`1117-1118` 注释）。尾段两个函数破坏了这一声明：它们不复核代际、不吃 `parent` ctx，用 `Background` 发 `PUT /proxies/{group}`；`waitAfterTasks` 又必须等整个 goroutine 返回。于是"Stop 已返回、内核已重建"之后，旧代际仍可能对新内核发组选择请求。 |
| 触发条件 | (a) **拖住生命周期**：内核重启后 `afterStart` 进入尾段（`/version`+`/configs` 已成功，通常 100-500ms 后），此时用户点 Stop/Start/Restart 或退出 → `waitAfterTasks` 等尾段跑完：`selectProcessTargets` 最多 15s（ctx 共享），`restoreSelections` 最多 `5s × len(s.selections)`（每组一个新 ctx；`selections` 是用户手选过的组，通常 1~3 个）。可复现用例：在 `afterVersionHook` 里让 `/configs` 正常返回，然后在 `s.api` 的 `Select` 上注入 2s 延迟 × 3 组，测量 `StopKernel()` 的耗时 ≈ 6s（当前实现）。<br>(b) **覆盖用户新选择**：`restoreSelections` 先在 `4799-4804` 拷一份 `s.selections`，再逐组 `Select`。用户在这个循环期间点了另一个节点 X：`SelectNode` 成功 → `rememberSelection` 把 X 写进 `s.selections` 并落盘（`4793`）；旧循环随后用快照里的 Y 再 `Select` 一次 → **内核实际是 Y，磁盘和 UI 是 X**。窗口 = 剩余组数 × 5s，`len=1` 时也有几十~几百 ms（一次 HTTP 往返）。 |
| 完整调用链 | `StartKernel:1468`/`restartKernel:1563`/`Boot:720` → `afterStart(gen,genCtx)` → `spawnAfterTask:1094` → goroutine → … → `1231 generationCurrent`（true）→ `selectProcessTargets:1018`（`api.Select` × N，15s）→ `restoreSelections:4798`（快照→逐组 `api.Select`，5s/组）；期间 `StopKernel:1473` 取 `lifeMu` → `invalidateKernelGeneration:1487` → `waitAfterTasks(false):1488` **阻塞到上面的循环结束** → 才 `SetSystemProxy(false)`/`mgr.Stop` |
| 根因 | 代际检查被当成了"入口检查"而不是"每个副作用前检查"；尾段两个函数把 `ctx` 换成了 `Background`，因此既不能被取消，也不能感知代际。`afterWG` 的等待没有上界，把"异步任务的时长"直接变成了"生命周期事务的时长"。 |
| 实际影响 | ① 用户点停止/退出后，界面/进程要卡 0.1s~15s+（退出时窗口已消失但 `mihomo.exe` 还在跑，任务管理器里能看到残留）；② 用户刚切的节点被静默改回，且磁盘记录与内核实际不一致（下次重启又会"变回去"，因为磁盘是 X）；③ 若 `s.selections` 里包含已失效的节点，每组 API 还会等满 5s 才失败。 |
| 复现方法 | 单测：把 `s.api` 指向 `httptest`，对 `PUT /proxies/*` 加 `time.Sleep(2s)`；`svc.selections = {"G1":"A","G2":"B","G3":"C"}`；`svc.spawnAfterTask(gen,ctx, func(){ ... 直接调 svc.selectProcessTargets(); svc.restoreSelections() })`；在另一 goroutine 调 `svc.StopKernel()` 并计时。断言修复后 `StopKernel` 在 1s 内返回（因为 ctx 取消）。并发覆盖用例：`restoreSelections` 循环中 `svc.SelectNode("G1","X")`，断言最终 `api` 收到的最后一次 `G1` 选择是 X。 |
| 修复建议 | ① 把 `gen, ctx` 传进两个函数（`selectProcessTargets(ctx, gen)`、`restoreSelections(ctx, gen)`），每次 `Select` 前 `if !s.generationCurrent(gen, ctx) { return }`；② `restoreSelections` 改为"逐组读取当前 `s.selections[group]`"而不是整表快照，并且在 `Select` 成功后复查 `s.selections[group] == node`（末次赢）；③ `waitAfterTasks` 加"代际已失效则最多等 X 秒"的上界，或让 `spawnAfterTask` 的任务体一律用 `parent` ctx。注意：不要用 sleep/超时掩盖，根因是 ctx 与代际没有贯穿。 |
| 测试建议 | `TestStopWaitsBoundedAfterStartTail`（计时断言）、`TestStaleAfterStartCannotOverrideSelection`（复用 `service_generation_test.go` 的 barrier 风格）。 |
| 是否历史遗留 | 是（`gen` 机制引入后尾段未同步）。与 C6 重合：RP-021 讲的是"连点的末次赢"，不涉及 `afterStart` 尾段；C6 A2-01 的时序表 #14 声称"afterStart ∥ Stop 安全（代际失效 + ctx 取消 + afterWG.Wait）"，**该结论对尾段两个函数不成立**。 |

### A2-04 · P2 · `app-state.json` 仍是"最后写入者赢"，且无关写入（拖窗/收藏/选点/切模式）可以覆盖正在执行的 TUN/代理事务刚落下、且已被 `saveAppStateErr` 判定成功的恢复依据

| 字段 | 内容 |
|---|---|
| 等级 / 置信度 | P2 / 高（结构确定；需要"落盘顺序"这一确定性交错） |
| 文件 | `service.go` |
| 函数 | `saveAppStateErr` / `saveAppState` / `setTUN` / `SaveWindowBounds` / `ToggleFavorite` / `rememberSelection` / `SetMode` / `SetHomeLocation` / `SetSmartRouting` |
| 代码位置 | 快照 `5391-5436`（`RLock` 内），`RUnlock` 后 `json.MarshalIndent`+`appStateWriter`（`5440-5444`）；**没有 `stateSaveMu`**；TUN 协议依赖点 `2266`（`saveAppStateErr` 成功才允许改注册表）、`2304`（`afterDisable` 落盘）、`2524`、`2595`；无关写入者 `5452`、`3217`、`4793`、`3952`、`3180`、`5646` |
| 描述 | `saveAppStateErr` 只保证"我这一份字节写成功"，不保证"它还在"。协议要求（`2273` 注释："快照已在盘上，现在才允许改动注册表"）在"多写者"下不成立：G1 在 `5391` 取到**旧快照**（不含 `tunPrevRegistry`），`RUnlock` 后去 marshal；G2（TUN 事务）写完含 `tunPrevRegistry` 的新快照并返回 nil、继续改注册表；G1 的 `atomicWriteFile` 落在 G2 之后 → 盘上变回旧快照。 |
| 触发条件 | 确定性交错（不需要同一毫秒）：<br>T0 用户拖动窗口 → `SaveWindowBounds`（`5448`）→ `saveAppState` → 在 `5391` 取快照 S1（此时 TUN 事务尚未写入）。<br>T1 `SaveWindowBounds` 开始 `json.MarshalIndent`（含 `favorites`/`selections` 拷贝，毫秒级）。<br>T2 `SetTUN(true)` 的 `saveAppStateErr`（`2304`）完成：盘上是 S2（含 `tunPrevRegistry`/`tunAfterDisable`），返回 nil → `2282 Disable()` 改注册表。<br>T3 `SaveWindowBounds` 的 `appStateWriter` 落盘 S1 → **`tunPrevRegistry` 从盘上消失**。<br>T4 进程被杀/断电 → 下次启动 `loadAppState` 读到 S1：`tunPrevRegistry`/`tunAfterDisable`/`tunProxyPending` 全空。 |
| 完整调用链 | 写者 A：`SaveWindowBounds`（`5448`，托盘隐藏/`WM_CLOSE` 也会调 `main.go:208,264`）→ `s.mu.Lock` 改窗口字段 → `saveAppState`（`5452`）→ `saveAppStateErr` → `s.mu.RLock` 快照（`5391`）→ `RUnlock`（`5436`）→ `appStateWriter`（`5444`）。写者 B：`setTUN` → `withProxyTx` → `saveAppStateErr`（`2304`）→ … → `proxyOps().Disable()`（`2282`）。两者之间没有任何互斥。 |
| 根因 | 持久化层是"整文件覆盖 + 无写者串行"，而 TUN/代理事务把"落盘成功"当成了"恢复依据已安全"，把一次写入当成了提交点。这也解释了为什么 `saveAppStateErr` 的存在没有真正提高安全性。 |
| 实际影响 | 丢的字段恰好是"机器级恢复依据"：`tunPrevRegistry`（用户原始代理四字段）、`tunAfterDisable`、`tunProxyPending`、`winHTTPPending`、`ProxyOn`。崩溃后：① 用户原来的系统代理配置无法再自动还原（注册表停在 `Disable()` 之后的状态）；② 若丢的是 `ProxyOn`，下次启动按旧意图"不接管"或"擅自接管"（后者更糟）。与 C6 RP-001 的差别：那条是接管路径没有先落盘，这条是"落盘了但被覆盖"。 |
| 复现方法 | 用现成注入点 `appStateWriter`（`5386`）：包一层，让**第二次**写入（按调用序）延迟 200ms 并在延迟前后打印快照里的 `TunPrevRegistry`；并发跑 `go svc.SaveWindowBounds(...)` 与 `svc.setTUN(true, noopRestart)`；断言最终文件里 `tunPrevRegistry` 不为 nil（当前实现会偶发/必现为 nil，取决于延迟注入点）。更确定的形式：在 `appStateWriter` 里对 `SaveWindowBounds` 的那次调用阻塞，等 `setTUN` 的 `saveAppStateErr` 返回后再放行，然后读文件。 |
| 修复建议 | 加 `stateSaveMu sync.Mutex`，把"取快照 + marshal + 写盘"整段串行（每个写者进入时重新取快照），这是最小根因修复；进一步可给 `appState` 加单调 `Revision`，落盘时若发现盘上 revision 更新则放弃本次覆盖（防跨进程/跨实例）。**不要**只给 TUN 路径加重试。 |
| 测试建议 | `TestConcurrentAppStateWritesPreserveTunSnapshot`（上面的确定性交错）；`TestAppStateWriterSerialized`（并发 50 个写者，断言最终文件字段集合是某个完整快照而非混合）。现有 `repro_persist_test.go` 的 T10/T11 是空转（C6 RP-067 已指出），不能依赖。 |
| 是否历史遗留 | 是。与 C6 重合：RP-011（结论相同）。本条的增量是：证明**非 TUN 路径的普通写入者**（拖窗/收藏/选点/模式）足以击穿 TUN 事务"先落盘后改注册表"的协议，因此 RP-011 不是"偶发丢更新"而是"可确定构造的恢复依据丢失"。 |

### A2-05 · P3 · `ImportConfig` 绕过 `subsMu`/`rulesMu` 整表提交：与 `SetProcessRule`/订阅刷新互相覆盖，且不更新 `subURL/subConfig`

| 字段 | 内容 |
|---|---|
| 等级 / 置信度 | P3 / 高（代码事实；导入是低频操作） |
| 文件 | `service.go` |
| 函数 | `ImportConfig` |
| 代码位置 | `2770-2779`（`mu` 内整表替换 `subs/procRules/siteRules/ignored/smartRouting`）；对比 `SetProcessRule` 的 `5902 rulesMu`、`SwitchSubscription` 的 `4206 subsMu` |
| 描述 | 注释（`262-265`）声明 `rulesMu` 串行化"进程/网站规则的读-改-写事务"，但导入是一整张表的替换，只取了 `mu`。任何正持 `rulesMu` 的 `SetProcessRule`（它刚在 `5921-5931` 基于旧表算出 `next`，`persistProcRuleSnapshot` 写盘，`5937` 提交）都会与导入交错：导入先提交 → `SetProcessRule` 用旧底稿覆盖 → 导入的规则丢失；或反过来。订阅同理（`applySubscriptionExpect` 在 `4576 subsMu` 内先落盘再 `4603` 提交）。 |
| 触发条件 | 用户在导入（前端双击会弹两次文件框，RP-055 已记）或并发点"设为直连/节点"时；也可是自动更新 `maybeAutoRefresh` 与导入并发。窗口 = 导入的 `json.Unmarshal`+`normalizeProcRules`+多次 `writeFileAtomic`（毫秒~数十毫秒）。 |
| 完整调用链 | `ImportConfig`（`2760`）→ `mu.Lock` 替换 `procRules`（`2772`）→ `Unlock`（`2779`）→ `persistSiteRules`（`2783`）→ `saveSubs`（`2787`）→ `writeFileAtomic(process-rules.json)`（`2793`）→ `writeProcRulesYAML`（`2802`）→ `RestartKernel`（`2807`）。并发 `SetProcessRule`（`5867`）→ `rulesMu`（`5902`）→ 快照旧 `procRules`（`5904-5912`）→ `persistProcRuleSnapshot`（`5933`）→ `mu.Lock; s.procRules = next`（`5937`） |
| 根因 | 锁的"覆盖面"按入口划分（规则入口用 `rulesMu`、订阅入口用 `subsMu`），而导入是横跨两者的入口，谁都没进。 |
| 实际影响 | 规则/订阅的**静默丢失**（用户会感知为"导入完又变回去了"或"刚设的进程分流没了"）；且 `subURL/subConfig/subInfo` 没更新（C6 RP-012），导致"界面是导入的订阅、内核加载旧订阅"。 |
| 复现方法 | 单测：`svc.rulesMu` 已被另一 goroutine 持有（或直接并发调用 `SetProcessRule` 与 `ImportConfig`，各 100 次，断言最终 `ProcessRules()` 等于最后一次成功调用的结果——当前会随机丢）。 |
| 修复建议 | `ImportConfig` 依次取 `rulesMu` + `subsMu`（顺序与既有 `rulesMu → mu`、`subsMu → mu` 兼容，两者之间无嵌套需求，可固定 `rulesMu → subsMu` 或干脆只取 `mu` 并把"整表替换"改成"经两个子事务逐项提交"）。导入还应重置 `activeIdx` 并同步 `subURL/subConfig`（RP-012）。 |
| 测试建议 | `TestImportConfigSerializedWithRuleUpdate`（并发 100 轮）；`TestImportConfigResetsActiveSubscription`（RP-012 的回归）。 |
| 是否历史遗留 | 是。与 C6 重合：RP-012（元数据不同步）与 RP-055（导入无门控）相邻，但**并发覆盖**这一点 C6 未提。 |

### A2-06 · P3 · 指针/状态字段的写入不在 `mu` 内：`s.app`、`s.geoDB`、`s.mgr`、`s.api` 与 boot 期后台 goroutine 的读取没有 happens-before（形式数据竞争）

| 字段 | 内容 |
|---|---|
| 等级 / 置信度 | P3 / 高（代码事实）；实际触发需要极窄时序，属"race detector 才能看见"的一类 |
| 文件 | `service.go` / `main.go` |
| 函数 | `Boot` / `Attach` |
| 代码位置 | `s.geoDB = db`（`655`，无锁）；`s.mgr = mgr`（`659`，无锁）；`s.api = …`（`682`，在 `mu.Lock` 内**但** `683 api := s.api` 之后被闭包捕获）；`Attach`（`1320`，`s.app = app` 无锁）；读侧：`s.app`（`2908,2929,3044,3079,3118,3384,3436,3454,4306,5554`）、`s.mgr`（`3017,3140,3408,3518,3535,3957,3975,5803,5942,5990`）、`s.geoDB`（`4916,4928`） |
| 描述 | 这些字段是"启动期写一次、运行期只读"，但写入与读取之间**没有任何同步原语**：`watchdog.OnRetry/OnExhausted`、健康检查、自动更新、历史采样这些 goroutine 在 `Boot:716-720` 创建，`Attach` 在 `main.go:221` 才执行；`s.geoDB` 在 `Boot:655` 写，`ResolveTargets`（`4914`）从 Wails goroutine 读。Go 内存模型不保证这些读取看到写入（实践中因为时间相隔远而总是看到，`-race` 需要真实并发才能报）。 |
| 触发条件 | 需要 `Boot` 的写入与后续读取在同一瞬间（例如内核在 `Boot:710` 成功后立即崩溃 → `OnExit` 在 `startKernelWatchdog:2940` 赋值前后读 `s.watchdog`/`s.app`）。C6 A2-11 只提了 `OnExit`，本条是同类字段的集合。 |
| 完整调用链 | `main:180 svc.Boot()` → `655/659` 无锁赋值 → `718 startKernelWatchdog`（创建 wd，`2936` 在 `mu` 内写 `s.watchdog`，但 `2940` 无锁写 `mgr.OnExit`）→ `main:221 svc.Attach(app)` 无锁写 `s.app`；并发读：`waitProcess:593`（持 `m.mu`）→ `2940` 闭包 → `s.Quitting()`（持 `mu.RLock`） |
| 根因 | 用"启动顺序"代替"同步"；`s.mgr`/`s.api`/`s.app`/`s.geoDB` 没有像 `s.watchdog` 那样在 `mu` 内赋值。 |
| 实际影响 | 理论上可能读到 nil（漏一次自动恢复/事件）或撕裂指针（Go 保证指针写原子，实际不会撕裂，只可能读到旧值）。影响面：漏事件、漏一次健康检查、地图少一层标注。不导致崩溃。 |
| 复现方法 | `-race` 下在 `Boot` 成功后立即 `mgr` 内杀进程（用 fake manager）并并发 `Attach`：`go test -race` 可能报 `WARNING: DATA RACE`（需构造窗口）。确定性更差，标 **待验证（需 -race + barrier 注入）**。 |
| 修复建议 | 统一 `SetApp/SetManager/SetAPI/SetGeoDB` 在 `mu` 内赋值，读侧用 `mu.RLock` 取值（或启动完成后一次性打包成不可变 `runtime` 结构体，用 `atomic.Pointer` 发布）；`mgr.SetOnExit` 在 `m.mu` 内赋值（与 RP-040 同修）。 |
| 测试建议 | `TestBootFieldPublication`（barrier 注入 + `-race`）。 |
| 是否历史遗留 | 是。与 C6 重合：RP-040（只覆盖 `OnExit`）；C6 的"已排除 #15"称 `s.mgr` 无竞争，理由是"读者都在赋值之后创建"——对 `s.app`（`Attach` 在 goroutine 创建之后）与 `s.geoDB`（Wails 读）不成立。 |

### A2-07 · P3 · `waitProcess` panic 若落在 `close(exited)` 与 `close(done)` 之间，`awaitReady` 的 `<-r.done` 会无界等待并长期持 `opMu`

| 字段 | 内容 |
|---|---|
| 等级 / 置信度 | P3 / 机制确定，窗口极窄（行 577~597 之间只有 `m.mu` 操作） |
| 文件 | `internal/kernel/manager.go` |
| 函数 | `waitProcess` / `awaitReady` / `startLocked` |
| 代码位置 | `waitProcess:571-609`（`close(r.exited):577`、`close(r.done):597`，**无 defer**）；`awaitReady:496-499`（`case <-r.exited: <-r.done` 无超时）；`safego.Go(..., nil)`（`430`） |
| 描述 | C6 RP-010 已指出"panic 静默吞掉 + 收尾无 defer 会把内核管理砖化"。本条的增量是第二条砖化路径：如果 panic 发生在 `577` 之后、`597` 之前，`exited` 已关闭而 `done` 永不关闭 → `awaitReady` 的 `<-r.done`（`498`）永不返回，`opMu` 被永久持有，`Start/Stop/Restart/Close` 全部挂死（比 `Run` 泄漏更难恢复）。 |
| 触发条件 | `waitProcess` 在 577-597 之间 panic。该区间只有 `m.mu.Lock()`、`m.run == r`、`intentional` 读取、状态赋值、`close(r.done)`——正常不会 panic；只有在 `close(r.done)` 被重复关闭（不可能，单 goroutine）或运行时 panic（OOM/栈溢出）时。因此概率极低。 |
| 完整调用链 | `startLocked:430` → `safego.Go` → `waitProcess` → `close(r.exited):577` → **panic** → `protect`（`safego.go:42-51`，`report==nil` → 静默 return）→ goroutine 结束，`done` 未关；`awaitReady:497 <-r.exited` 命中 → `498 <-r.done` 永久阻塞 → `startLocked` 不返回 → `opMu` 不释放 |
| 根因 | 收尾不是 `defer`；`<-r.done` 没有超时/ctx。 |
| 实际影响 | 与 RP-010 相同的"内核管理永久卡死"，但恢复手段更差（`Stop` 也进不去 `opMu`）。 |
| 复现方法 | 需在 `waitProcess` 577-597 之间注入 panic（要新增 hook，现有 `m.hook` 只在 `process-started`/`before-running`）。标 **待验证（需新增注入点）**。 |
| 修复建议 | `waitProcess` 用 `defer` 依次 `close(r.exited)`、状态归一、`close(r.done)`；`awaitReady` 改成 `select { case <-r.done: case <-ctx.Done(): }`；`safego.Go` 传真实 reporter。 |
| 测试建议 | 与 C6 的 T-D 合并；额外断言 `Stop()` 在 1s 内返回。 |
| 是否历史遗留 | 是。与 C6 重合：RP-010（本条为同一函数上的第二条后果链）。 |

### A2-08 · P3 · `procid.Tracker` 持锁做全系统进程枚举 / `OpenProcess` / 文件查询：1.2s 的连接轮询会互相排队，且持锁写日志

| 字段 | 内容 |
|---|---|
| 等级 / 置信度 | P3 / 高（代码事实） |
| 文件 | `internal/procid/tracker.go` |
| 函数 | `LookupName` / `LookupPID` / `refreshLocked` |
| 代码位置 | `121-123`（持 `t.mu` 整个 `LookupName`）、`186`（`t.src.List()` 持锁）、`139/147`（`t.verify` → `OpenProcess`+`GetProcessTimes` 持锁）、`153`（`t.file` 文件查询持锁）、`250-254`（`log`→`s.dbg` 在锁内） |
| 描述 | 快照刷新（枚举全系统进程）与逐进程 `OpenProcess` 校验都在 `Tracker.mu` 内完成；`LookupName` 由 `Connections()`（`3627`，前端 1.2s 一次）逐条连接调用。慢机器/进程多时单次刷新可达数十 ms~数百 ms，所有并发 `LookupName` 串行排队；`s.dbg` 在锁内做 `os.OpenFile`+`WriteString`（磁盘慢时进一步放大）。 |
| 触发条件 | 连接数多（每条连接一次 `LookupName`）+ 快照过期（5s TTL）+ 机器进程多/杀软扫描时。 |
| 完整调用链 | `Connections:3609` → `identifyConnection:3667` → `procTracker.LookupName:114` → `t.mu.Lock:121` → `refreshLocked:178` → `src.List:186`（`CreateToolhelp32Snapshot` 遍历）→ `verify`（`OpenProcess`）；另一 goroutine 同时 `LookupPID` → 阻塞在 `t.mu` |
| 根因 | 把"慢 I/O"放进了缓存锁；缓存本可以用 `atomic.Pointer` 快照 + 单飞（singleflight）刷新。 |
| 实际影响 | 连接面板加载变慢、Wails IPC 排队；`Connections()` 有自己的 3s ctx，但 `LookupName` 不吃 ctx，ctx 到期后 handler 仍需等锁。不造成死锁（`t.mu` 是叶子锁，见 §2.4 E15）。 |
| 复现方法 | 单测：`Source.List` 注入 200ms 延迟，20 个 goroutine 并发 `LookupName`，测总耗时（当前 ≈ 20×200ms 的排队；修复后应 ≈ 200ms）。 |
| 修复建议 | 拆成 `snapshot atomic.Pointer[map]` + `refresh` 单飞（`sync.Mutex` 只护"谁在刷新"），读取走原子快照；`verify` 移到锁外；日志在锁外。 |
| 测试建议 | `TestTrackerConcurrentLookupDoesNotSerializeOnIO`（计时 + `-race`）。 |
| 是否历史遗留 | 是。C6 未涉及（只审了 PID 复用语义）。 |

### A2-09 · P3 · `Shutdown` 只等 `afterWG`，不等自动更新/流量采样/健康检查三个周期 goroutine：它们可在 `mgr.Close()` 之后继续写盘/发事件

| 字段 | 内容 |
|---|---|
| 等级 / 置信度 | P3 / 高（代码事实） |
| 文件 | `service.go` |
| 函数 | `Shutdown` / `startAutoUpdate` / `startHistorySampler` / `startNetworkHealthCheck` |
| 代码位置 | `Shutdown:1327-1366`（只 `waitAfterTasks(true):1346`）；三个循环的创建 `716-719`；循环退出条件只看 `Quitting()`（`3002`、`3856`、`5496`），**不看 `shuttingDown`**；`Shutdown` 不会设置 `quitting`（只有 `MarkQuitting:2703` 设） |
| 描述 | `Shutdown` 可能由 `main.go:274`（`app.Run` 失败）或 `RelaunchElevated:3568` 调用，这两条路径**没有先 `MarkQuitting()`**。三个周期 goroutine 此时仍在跑：`maybeAutoRefresh` 可能正在 `fetchSubscription`（60s）→ 之后 `applySubscriptionExpect` 写 `subs.json` 并 `RestartKernel`（被 `shuttingDown` 拒绝，安全）；`sampleTrafficOnce` 可能正在写 `traffic-history.json`；`healthCheckOnce` 可能在 `probeTwice` 里 `Sleep(3s)`。它们都不在 `afterWG` 里，`Shutdown` 不等。 |
| 触发条件 | 退出路径不经托盘"退出"（例如 Wails 初始化失败、或 `RelaunchElevated`），且恰有周期任务在执行。 |
| 完整调用链 | `main:270 app.Run()` 返回 err → `svc.Shutdown()`（`1327`）→ `wd.Stop` → `invalidateKernelGeneration` → `waitAfterTasks(true)` → 还原代理 → `mgr.Close()`（`1362`）→ 返回 → `os.Exit(1)`；并发：`startAutoUpdate` goroutine（`5492`）→ `maybeAutoRefresh`（`5501`）→ `fetchSubscription`（`5526`）→ `applyInactiveSubscription`（`5540`）→ `saveSubs`（`5617`） |
| 根因 | 后台任务的登记机制有两套（`afterWG` 只覆盖 afterStart），周期任务靠 `Quitting()` 自停，而 `Shutdown` 与 `quitting` 是两个独立状态。 |
| 实际影响 | ① 退出瞬间可能多写一次 `subs.json`/`history.json`（原子写，不会损坏）；② 事件 `Emit` 到已销毁的 `app`（`5555`、`3045`）——Wails v3 的 `Event.Emit` 在 app 关闭后行为未定，最坏 panic，被 `safego` 兜住（但 `maybeAutoRefresh` 由 `tickSafe` 包裹，panic 只会丢这一轮）；③ 若 `applyInactiveSubscription` 在 `mgr.Close` 后调用 `applySubscription` → `RestartKernel` 被 `IsShuttingDown` 拒绝，不会复活内核（已验证 `1525`）。**不会导致退出失败或内核残留。** |
| 复现方法 | 单测：`svc.Quitting` 保持 false → 手动 `go svc.maybeAutoRefresh()`（`fetchSubscription` 注入阻塞）→ 调 `svc.Shutdown()` → 释放 fetch → 断言 `saveSubs` 被调用（当前会；修复后不应）。 |
| 修复建议 | 把三个周期任务也纳入一个 `bgWG`（或统一"后台任务注册表"），`Shutdown` 先 `quitting=true` 再 `bgWG.Wait()`；`maybeAutoRefresh` 的 apply 阶段前再检查 `IsShuttingDown()`。 |
| 测试建议 | `TestShutdownWaitsForBackgroundLoops`（注入阻塞 + WaitGroup 断言）。 |
| 是否历史遗留 | 是。C6 的“已排除 #9”只论证了“panic 不会让循环停摆”，没论证“Shutdown 是否等它们”。 |

### A2-10 · P3 · `Boot` 的恢复意图（`restoreProxy`）不与用户的显式操作合并：`afterStart` 晚到的 `setSystemProxyForGeneration(true)` 可能撤销用户刚做的"关闭代理"

| 字段 | 内容 |
|---|---|
| 等级 / 置信度 | P3 / 高（代码事实；窗口约 100-500ms，实际触发概率低） |
| 文件 | `service.go` |
| 函数 | `afterStart` / `setSystemProxyForGeneration` / `SetSystemProxy` |
| 代码位置 | `loadAppState:5323`（`restoreProxy = st.ProxyOn`）；消费点 `1199-1202`（读 `restoreProxy` 后清零）；`1221-1229`（`wantProxy && gen` → `setSystemProxyForGeneration`）；`SetSystemProxy:1628`（用户路径不碰 `restoreProxy`） |
| 描述 | `restoreProxy` 是"上次退出时的意图"，只在 `afterStart` 里被消费。若用户在启动后、`afterStart` 执行到 1221 之前手动关掉代理（`SetSystemProxy(false)` 成功、`proxyOn=false`），`restoreProxy` 仍是 true → `afterStart` 又把代理打开。用户会看到托盘勾选自己弹回。 |
| 触发条件 | 上次退出时 `proxyOn=true`；本次启动内核就绪快（<1s）；用户在窗口出现后立刻点关闭代理。 |
| 完整调用链 | `Boot:622 loadAppState`（`restoreProxy=true`）→ `710 mgr.Start` 成功 → `715 beginKernelGeneration` → `720 afterStart`（goroutine）→ … → `1199 startupRestorePlan(restoreTUN=false, restoreProxy=true)` → `1201 restoreProxy=false` → `1221 setSystemProxyForGeneration(gen,ctx)`；并发：用户 `SetSystemProxy(false)`（`1628`）→ `restoreSystemProxyLocked`（`1722`）→ `proxyOn=false, backup={}` → `saveAppState`（`1728`）→ 之后 `afterStart` 的 `setSystemProxyLocked(true)`（`1636`）重新 `Enable` 并写 `proxyOn=true` |
| 根因 | "启动恢复"与"用户操作"没有版本号/时间戳比较；`restoreProxy` 被读走后清零，但清零与"用户已明确关闭"之间没有仲裁。 |
| 实际影响 | 用户关闭代理后 0.1-0.5s 被重新打开；注册表与 UI 短暂不一致；不会造成错误还原（备份仍是用户原始值）。 |
| 复现方法 | 单测：`svc.restoreProxy = true`；用 `afterVersionHook` 卡住 `afterStart`；调 `svc.SetSystemProxy(false)`；放行；断言最终 `proxyOn`（当前为 true，期望 false）。 |
| 修复建议 | 给"用户对系统代理的最后一次显式操作"记一个 epoch/时间戳（`SetSystemProxy` 与 `setTUN` 都自增），`afterStart` 在真正写注册表前比较：若用户已显式操作过，则跳过恢复并把 `restoreProxy` 落盘为 false。 |
| 测试建议 | `TestManualProxyOffWinsOverBootRestore`。 |
| 是否历史遗留 | 是。C6 未涉及。 |

### A2-11 · P3 · 生命周期路径上的"有限阻塞放大器"：`verMu`(2s)、`connMu`(3s)、`opMu`(≤15s) 都在 `lifeMu` 之下被等待

| 字段 | 内容 |
|---|---|
| 等级 / 置信度 | P3 / 高（代码事实） |
| 文件 | `service.go` / `internal/kernel/manager.go` |
| 函数 | `StartKernel` / `StopKernel` / `restartKernel` / `cachedVersion` / `connections` |
| 代码位置 | `clearVersionCache` 在 `lifeMu` 内 `1465,1502,1555`；`verMu` 持锁发请求 `1414-1419`（2s）；`invalidateConnCache` 在 `lifeMu` 内 `1466,1503,1556`；`connMu` 持锁发请求 `3588-3599`（3s）；`mgr.Start` 就绪探测 15s（`manager.go:436`） |
| 描述 | 这些锁本身是叶子锁（无环），但 `Status()` 每 1.2s 一次会在 `verMu` 内打 `/version`（2s 超时），`Connections()` 在 `connMu` 内打 `/connections`（3s）。内核卡死时，用户点 Stop 要等在 `lifeMu` 里排队的 `clearVersionCache`/`invalidateConnCache`，最坏多等 2+3s；再加 `mgr.Stop` 的 5s，一次"停止"可能 10s 才返回。叠加 `netsh` 无超时（RP-028）时，`proxyMu` 可无限期占用，`Shutdown`（持 `lifeMu` 等 `proxyMu`）会让进程无法退出。 |
| 触发条件 | 内核 API 无响应（挂起）/ `netsh` 挂起。 |
| 完整调用链 | `Status:1370` → `cachedVersion:1405` → `verMu.Lock:1406` → `api.Version`（2s）；用户 `StopKernel:1473` 取 `lifeMu` → `1502 clearVersionCache` → 阻塞在 `verMu` |
| 根因 | 把网络 I/O 放进缓存锁 + 生命周期路径依赖这些锁的"快速返回"。 |
| 实际影响 | Stop/Start/退出延迟数秒；`netsh` 挂起时退出永久卡住（任务管理器残留 `RoutePilot.exe`，内核被 Job 带走但系统代理留在死端口）。 |
| 复现方法 | 用 `httptest` 模拟 `/version` 永不返回（handler 阻塞），调 `Status()` 占住 `verMu`，同时 `StopKernel()` 计时（当前 ≈2s）。`netsh` 需真机验证（RP-028）。 |
| 修复建议 | `cachedVersion` 改为"锁内只读缓存，锁外请求"（single-flight）；`connections` 同理（已有 500ms 缓存，可把请求移到锁外 + 双检）；`netsh` 改 `CommandContext` + 超时（RP-028）。 |
| 测试建议 | `TestStopNotBlockedBySlowVersionProbe`（计时）。 |
| 是否历史遗留 | 是。与 C6 重合：RP-028（netsh 无超时）；新增的是 `verMu/connMu` 这两个放大器。 |

---

## 5. 已排除的疑点（"看上去像死锁/竞态，实际有保证"，含保证在哪）

1. **`setTUN` 与 `StopKernel` 的 ABBA**（任务书重点怀疑）：**不成立**。`setTUN` 的准备段在 `withProxyTx`（`2252`）内只拿 `proxyMu`，事务在 `2320` 结束；`restart()` 在 `2361-2362` 才调用，此时 `proxyMu` 已释放。`setTUN` 从不"持 `proxyMu` 取 `lifeMu`"。反过来 `StopKernel` 是"持 `lifeMu` 取 `proxyMu`"（`1496`），两者是同一方向。全部 10 个 `withProxyTx` 闭包已逐个核对，无 `RestartKernel/StopKernel/StartKernel` 调用。
2. **`Shutdown` 的五步顺序**：`wd.Stop`（`1340`）先于任何重启可能；`invalidateKernelGeneration`（`1345`）先于 `waitAfterTasks`；代理还原（`1348-1357`）在 `mgr.Close`（`1362`）之前。`restartKernel` 在 `lifeMu` 内先查 `shuttingDown`（`1525`），而 `Shutdown` 在 `lifeMu` 内置位（`1332`），所以"Shutdown 期间被 watchdog 拉起"不可能。`mgr.Close` 与 `waitProcess` 对 `m.run` 的写都在 `m.mu` 内，且 `Close` 的 `stopLocked` 等 `r.done`（`640-650`）。
3. **`saveAppStateErr` 持 `mu.RLock` 写盘**：**不是死锁**，它在 `5436` 就 `RUnlock` 了，写盘在锁外。它的问题是"丢更新"（A2-04），不是自死锁；也不存在"持写锁调 `RLock`"（awk 全量扫描 0 命中）。
4. **`SetSystemProxy(true)` 与 `StopKernel` 的 TOCTOU**：**安全**。`kernelRunning()` 检查发生在 `setSystemProxyLocked` 内部（`1651`），而该函数只在 `proxyMu` 内被调用（`1617`）；`StopKernel` 的还原也要 `proxyMu`（`1496`→`1617`）。因此"检查通过 → Stop 完成 → 仍写注册表"不可能发生。唯一的"内核消失"途径是进程自行崩溃（不在 `proxyMu` 保护范围内），由 `watchdog.OnExhausted:2923` 兜底（RP-007 的 2 分钟窗口）。
5. **`CloseConnection`/`CloseAllConnections` 持 `mu` 调网络**：**没有**。两者不取 `mu`（`3715-3738`），只在结束时 `invalidateConnCache`（`connMu`）。`connections()` 持 `connMu` 做请求（3s），但 `identifyConnection`（会取 `tracker.mu`）在 `connections()` 返回后调用（`3627`），`defer` 已解锁 → **不存在 `connMu → tracker.mu` 边**。
6. **`watchdog` 与 `restartKernel` 的死锁**：`fire` 在 `watchdog.go:165-167` 置 `restarting` 后立即 `Unlock`，`restart()` 在锁外调用；`Pause/Stop/Resume` 只持 `wd.mu`。因此 `lifeMu → wd.mu`（暂停）与 `wd.mu →（释放后）lifeMu`（fire）不构成环。**代价**是无法撤销在途重启（RP-008），这是设计取舍。
7. **channel double close**：只有 `waitProcess` 一个 goroutine 持有 `processRun` 的关闭权（`430` 每 run 只调用一次），`exited`/`done` 各关一次；`Stop/abortStart` 只 `Kill` + 等 `done`。`timer` 用 `timerSeq` 作废旧回调而不是 close。`jobObject.close` 幂等。
8. **`WaitGroup` 复用**：`afterWG.Add` 只发生在 `spawnAfterTask`（`1091`），而它只被 `afterStart` 调用，`afterStart` 的调用者（`Start/Stop/Restart/Boot/Shutdown`）都在 `lifeMu` 内先 `waitAfterTasks` 再 `Add`。`sync.WaitGroup` 的"Add 必须在 Wait 返回之后"规则满足；不存在"Add 与 Wait 并发"。
9. **`RequestID`/响应乱序（前端）**：`App.tsx:230-242` 用 `seq` 丢弃迟到响应（`mine !== seq` 直接 return）；两个轮询 effect 的依赖是 `hidden`，变化时 cleanup 清 interval，不会叠加两个定时器。
10. **`procgen` 的 `Stat→Rename` TOCTOU**：`writeProcGenManifestLocked`（`procgen.go:154-178`）只在 `publishProcRules` 内被调用，而后者全程持 `procGenMu`（`66`），`resolvePublishedProcRules` 也持 `procGenMu`（`184`），因此"检查 `cur` 存在 → 复制 prev → rename"没有并发写者。
11. **`migrateDataDir`/`ensureGeodata`/`openKernelLog` 的 `Stat→写`**：都在 `Boot` 同步段或 `opMu` 启动事务内（`manager.go:392`），没有并发调用者。
12. **`Tracker` 的 PID 复用**：以 `Created` 判定、采用前实时 `verify`（`tracker.go:139-151`），不参与内核判断（C6 已论证），不重复。

---

## 6. 状态变量：写入者 / 读取者 / 保护矩阵

### 6.1 `CoreService` 状态字段

| 状态 | 写入者（函数:行） | 读取者（代表性） | 保护 | 裸读写？ | 生命周期 |
|---|---|---|---|---|---|
| `mixedPort` | `Boot:679`、`afterStart:1164`、`setTUN` 无 | `options:748`、`Status:1372`、`setSystemProxyLocked:1644`、`updateSystemProxyPort:1744`、`restoreProxyTransactionLocked:1869` | `mu` | 否 | Boot → 进程退出 |
| `apiPort/dnsPort` | `Boot:680-681` | `options:749-750`、`Status:1372` | `mu` | 否 | 同上 |
| `secret` | `Boot:678` | `options:751` | `mu` | 否 | 同上 |
| `proxyOn` | `1713`(开)、`1906/1940`(关)、`2149`(reconcile)、`2183`、`2327/2333/2340/2347`(TUN 回滚)、`2371`、`2437`、`2472` | `Status:1372`、`ProxyEnabled:2686`、`afterStart:1165`、`setSystemProxyLocked:1651`、`updateSystemProxyPort:1737` | `mu` | 否 | 进程级 |
| `tunOn` | `1217`(afterStart)、`2369`、`2436`、`2454`、`5313/5317`(load)、`s.tunOn` 无其他 | `options:736`、`TUNState:2679`、`Status:1372`、`setSystemProxyLocked:1657`、`setTUN:2239`、`retryTunProxyRestore:2661`、`saveAppStateErr:5405` | `mu` | 否 | 进程级 |
| `tunChanging/tunTarget` | `2237-2238`、`2323`、`2366`、`2435`、`2453` | `options:737-738`、`setSystemProxyLocked:1658`、`reconcileProxyLocked:2102`、`setTUN:2233` | `mu` | 否 | 单次 TUN 事务 |
| `backup` | `1712`、`1886`、`1905`、`2149`、`2174`、`2328/2341/2348`、`2471`、`1939` | `setSystemProxyLocked:1659`、`restoreSystemProxyLocked:1835`、`updateSystemProxyPort:1749`、`setTUN:2241` | `mu` | 否 | 进程级（含落盘副本） |
| `restoreProxy` | `5323`(load)、`1201`、`1300/1310/1315`、`1941`、`2184/2190`、`2377/2379`、`2478`、`2492` | `afterStart:1199` | `mu` | 否 | 启动 → afterStart 消费 / TUN 失败置位 |
| `restoreTUN` | `5310`(load)、`1200` | `afterStart:1199` | `mu` | 否 | 同上 |
| `winHTTPPending` | `1977`(take over)、`2006`(restore)、`5337`(load) | `takeOverWinHTTP:1955`、`restoreWinHTTPIfPendingLocked:1991`、`Boot:645`、`saveAppStateErr:5416` | `mu` | 否 | 进程级 |
| `tunPrevProxyOn` | `2242` 读、`2240` 存 prev、`2329/2342/2349` 回滚、`2370`、`2440`、`2456`、`5324`(load) | `2455` | `mu` | 否 | TUN 事务 / 落盘 |
| `tunPrevRegistry/tunAfterDisable/tunRestoreTxn/tunProxyPending` | `2262-2264`、`2301-2302`、`2310-2314`、`2334-2337`、`2343-2344`、`2350-2353`、`2411-2424`、`2442-2445`、`2513-2533`、`2548-2551`、`2591-2594`、`5325-5336` | `setTUN` 关路径 `2457-2458`、`restoreTunExternalProxyLocked:2556-2559`、`retryTunProxyRestore:2655-2661`、`saveAppStateErr:5424-5435` | `mu` | 否 | TUN 事务 / 跨启动 |
| `gen/genCancel` | `1048-1058`、`1062-1070` | `1078`、`1159`、`1195`、`1216`、`5543`(subs 不同物) | `mu` | 否 | 每次内核启动 |
| `shuttingDown/quitting` | `1332`、`2705` | `1078`、`1436`、`1525`、`1648`、`2700`、`2901/2916/2947`、`3002/3856/5496/475`(main.go) | `mu` | 否 | 进程级（单向） |
| `booted/bootErr` | `614-618`、`1260`、`1285-1288` | `Status:1372`、`Boot:614` | `mu` | 否 | 进程级 |
| `mode` | `3950`(SetMode)、`5352-5356`(load)、`ImportConfig` 不改 | `options:727`、`Mode:3224`、`healthCheckOnce:3023`、`Status:1372` | `mu` | 否 | 进程级 |
| `subs/activeIdx/subURL/subConfig/subRaw/subInfo/subTargets/subProviders` | `4160-4163`、`4235-4242`、`4354-4369`、`4391-4398`、`4603-4627`、`4682-4686`、`4513-4519`、`2770-2779`(Import)、`4135`(load) | `ListSubscriptions:4183`、`saveSubs:4168`、`Subscription:4651`、`options:742-744`、`selectProcessTargets:1022-1026` | `mu`（`subsMu` 只串行化"提交阶段"） | 否（但 `ImportConfig` 不取 `subsMu`，见 A2-05） | 进程级 |
| `procRules/siteRules/ignored/selections/favorites` | `2770-2779`、`5057-5059`、`5109-5111`、`5135-5139`、`4791`、`3211`、`5937` | `ProcessRules:5852`、`options:743-745`、`restoreSelections:4799-4804`、`SiteRules`/`IgnoredProcesses` | `mu`（`rulesMu` 串行化规则 RMW） | 否（`ImportConfig` 例外） | 进程级 |
| `procProxyPath/procDirectPath` | `265-275`(procgen) | `options:755-756` | `mu` | 否 | 进程级 |
| `mixedPort` 相关缓存 `connCache/connCacheAt` | `3597-3598`、`3604-3605` | `3590` | `connMu` | 否 | 进程级 |
| `verCache/verCached` | `1417-1418`、`1425-1426` | `1408` | `verMu` | 否 | 进程级 |
| `lastUp/lastDown/rateUp/rateDown/lastTick` | `3759-3771` | `3759-3772` | `trafficMu` | 否 | 进程级 |
| `history` | `3796-3841`、`3096`(读) | `TrafficHistory:3796`、`checkTrafficAlertToday:3096` | `histMu` | 否 | 进程级（落盘） |
| `delayHistory` | `2845-2849` | `NodeDelayHistory:2827` | `delayMu` | 否 | 进程级 |
| `idLogAt` | `3702-3711` | `3706` | `idLogMu` | 否 | 进程级 |
| `s.mgr` | `659`（**无锁**） | 30+ 处（`1439,3017,3408,3518,5803,5942,5990`…） | **无** | **是**（A2-06） | Boot 写一次 |
| `s.api` | `682`（`mu` 内）+ `683` 局部 | 40+ 处 | 写有 `mu`，读**无锁** | **读裸** | Boot 写一次 |
| `s.app` | `1320`（无锁） | `2908,2929,3044,3079,3118,3384,3436,3454,4306,5554` | **无** | **是**（A2-06） | `Attach` 写一次 |
| `s.geoDB` | `655`（无锁） | `4916,4928` | **无** | **是**（A2-06） | Boot 写一次 |
| `s.watchdog` | `2937`（`mu`） | `1333`、`2706`、`2957`、`2967` | `mu` | 否 | Boot 写一次 |
| `s.procTracker` | `350`（构造） | `3676` | 无（构造后只读） | 形式裸读 | 进程级 |
| `afterClosed` | `1105` | `1087` | `afterMu` | 否 | 首次 Shutdown |

### 6.2 `Manager`（真实常量 `stopped/starting/running/stopping/failed`）

| 状态/字段 | 写入者（manager.go） | 读取者 | 保护 | 说明 |
|---|---|---|---|---|
| `state` | `374`(starting)、`471`(running)、`463/465`(failed)、`533/553`(failed)、`586/589`(stopped/failed)、`645`(failed)、`654`(stopped) | `Status:714`、`IsRunning:694`、`startLocked:360-364`、`stopLocked:620` | `mu` | 全部写点都在 `mu` 内 |
| `run` | `425`(设)、`463`(清)、`551`(清)、`583`(清) | `Status:719`、`startLocked:360/444`、`stopLocked:624`、`JobAttached:701` | `mu` | 只在"进程已确认死亡/提交前已退出"时清 |
| `lastErr` | `375`(清)、`448`、`472`(清)、`554`、`566`、`587`(清)、`590`、`627`(清)、`646`、`655`(清) | `Status:715` | `mu` | `587` 只在 `intentional||err==nil` 时清 |
| `OnExit` | `service.go:2940`（**不持 `m.mu`**） | `waitProcess:593`（持 `m.mu`） | **不对称**（C6 RP-040） | 见 A2-06 |
| `closed` | `678` | `startLocked:356` | `mu` | Close 后 Start 拒绝 |
| `r.intentional` | `533`、`632` | `581`（`mu` 内） | `mu` | 与 `waitProcess` 的读同步 |
| `r.exitErr` | `576`（`close(exited)` 之前） | `448,466,499` | channel close 的 happens-before | 只在 `exited` 关闭后读 |

**状态机表（From → To，标注合法/非法/未处理）**

| From \ To | stopped | starting | running | stopping | failed |
|---|---|---|---|---|---|
| stopped | ✔ 幂等 `620-623` | ✔ `374` | —（必经 starting） | — | — |
| failed | ⚠ **未处理**：`620-623` 早退，状态与 `lastErr` 都不动（C6 A2-06，UI 停红） | ✔ `360-363` 允许重试 | — | ⚠ 仅 `run!=nil`（abortStart 超时残留）时可达 `632`（C6 A2-08） | ✔ 幂等 |
| starting | ⚠ 瞬时（`abortStart` 置 intentional → `586` 写 stopped，随即 `553` 改 failed） | ❌ `360-363` → ErrAlreadyRunning（合法拒绝） | ✔ `471`（双检 `444`+`exited` `458`） | ✔ `534`（仅 abortStart） | ✔ `465/553/563` |
| running | ✔ `586`（intentional 或 exit 0；**exit 0 也走这里**，C6 A2-05） | ❌ 无路径 | ❌ `360-363` 拒绝 | ✔ `632` | ✔ `589` |
| stopping | ✔ `586/654` | ❌ `364-367`（opMu 下不可达，防御） | — | — | ⚠ `645`（kill 后 5s 未收尾，进程可能还活着；C6 A2-07） |

**本报告新增的非法/未处理格子**：无（A2-01 的 `tunOn=true` 是 Service 层隐式状态，不在 Manager 状态机内，见 6.3）。

### 6.3 Service 层隐式状态机（TUN 事务）

| 阶段 | `tunChanging` | `tunTarget` | `tunOn` | `proxyOn` | 注册表 | 合法性 |
|---|---|---|---|---|---|---|
| 空闲 | false | 上次值 | x | y | 与 x/y 一致 | ✔ |
| 开 TUN 准备段 | **true** | true | false | false（已 `Disable`） | 关闭 | ✔（中间态，受 `tunChanging` 保护） |
| 开 TUN 重启成功 | false | true | **true** | false | 关闭 | ✔ `2434-2447` |
| 开 TUN 重启失败（内核活着） | false | true | `prevTUN` | false | 回滚 | ✔ `2361-2429` |
| **开 TUN 重启被跳过（内核已不存在）** | false | true | **true** | false | **关闭** | ❌ **A2-01：无 TUN、无内核、无代理，UI 谎报** |
| 关 TUN 重启成功 | false | false | false | 按 `tunPrevProxyOn` | 恢复 | ✔ `2451-2507` |
| Shutdown 时 `tunChanging=true` | true | x | 不变 | 不变 | 可能已关闭 | ⚠ 未处理：`Shutdown` 不检查 `tunChanging`，还原代理时 `reconcileProxyLocked` 会因 `tunChanging` 跳过（`2101-2106`），但 `restoreSystemProxyLocked` 不跳过 → 可能在 TUN 准备段中途把代理写回（与 C6 RP-003 同族） |

---

## 7. 待验证项

1. **A2-01 的并发变体**在真机上的可操作性：托盘"TUN 模式"与主窗口"停止内核"是否都可在同一时刻点击（托盘菜单未在 `tunChanging` 期间禁用，`main.go:391-400`）；以及准备段实际耗时（依赖注册表/磁盘速度）。**静态确定，真机计时待测。**
2. **A2-02 的用户可感知性**：`RestartKernel` 成功后 `resumeWatchdog` 是否会让 UI 显示"运行中"（需要看前端 `applyPolledStatus`），以及前端是否会在 stopped 状态下隐藏"停止"入口（C6 未覆盖）。
3. **A2-03 的组数量**：`s.selections` 的实际条目数（只由 `SelectNode`/`rememberSelection` 写入；`selectProcessTargets` 不写）——若恒为 1，阻塞上界是 15s+5s，仍是秒级。
4. **A2-06**：`-race` 下能否用 barrier 让 `Attach` 与 `s.app` 读取真正并发；当前只是形式竞争。
5. **A2-07**：`waitProcess` 577-597 之间发生 panic 的现实途径（除 OOM/栈溢出外基本没有），定级 P3 的依据。
6. **A2-09**：Wails v3 `app.Event.Emit` 在 `app.Run` 返回后的行为（panic 还是静默丢弃）——决定"多写一次文件"是否升级为崩溃。
7. **`netsh` 挂起时 `Shutdown` 的实际表现**（A2-11 + RP-028）：需真机断网/杀软拦截场景。
8. **A2-10 的窗口**：`Boot` 完成到窗口可见的实际延迟（决定用户能否在 `afterStart` 尾段之前点到代理开关）。

---

## 8. 附：本报告与 C6 的对应关系

| C6 条目 | 本报告 | 关系 |
|---|---|---|
| RP-003（TUN 失败分支锁外写注册表） | A2-01、6.3 表末行 | 同一函数的**成功**路径缺口（新） |
| RP-004（TUN 前置快照锁外读） | §3-Q6、A2-01 的 `2240-2241` | 重合，不另计 |
| RP-008（watchdog 在途重启不可撤销） | A2-02 | 同根因的**非 watchdog** 路径（新，7 处） |
| RP-010（waitProcess panic 静默 + 无 defer） | A2-07 | 同一函数的第二条后果链（增量） |
| RP-011（app-state 整文件覆盖丢更新） | A2-04 | 增量：给出"普通写者击穿 TUN 协议"的确定性交错 |
| RP-021（节点选择末次赢） | A2-03(b) | 增量：`afterStart.restoreSelections` 的迟到覆盖 |
| RP-028（netsh 无超时） | A2-11 | 增量：`Shutdown` 持有 `lifeMu` 等 `proxyMu`，会把"GUI 卡"升级为"退不出" |
| RP-039（UpdateCore 三次取 lifeMu） | §3-Q3、§5 | 不另计（结论一致） |
| RP-040（OnExit 非原子） | A2-06 | 合并进"无锁字段"集合 |
| C6 A2-01 时序表 #14（afterStart ∥ Stop 安全） | A2-03 | **部分不成立**（尾段两个函数） |
| C6 已排除 #15（`s.mgr` 无竞争） | A2-06 | **部分不成立**（`s.app`/`s.geoDB`/`s.mgr` 读侧无同步） |
