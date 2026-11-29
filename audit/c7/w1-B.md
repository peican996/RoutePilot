# W1-B 修复报告：事务与持久化（service.go）

- 基线：`e748009` + 并行 Agent 的工作区改动（`internal/` 未由本批次触碰）
- 独占文件：`service.go`、`w1b_persist_test.go`（新增）；`main.go` **未改**
- 验证：`go build ./...` 通过；`go test -count=1 .` 通过；`go test -race -count=1 -run 'TestT0|TestR1|TestC5' .` 通过；
  新增测试单跑与 `-race` 均通过
- 公开签名：`setTUN` / `atomicWriteFile` / `CoreService.*` 全部未变；只新增私有字段与私有函数

---

## B-1 内核消失时不得提交 `tunOn=true`（C7-P2-06）

**改前**（`service.go:2440` 起，原逻辑在 2361）：`on=true` 的准备段已 `Disable()` 系统代理并落盘快照，之后只判断
`if s.kernelRunning()`；为 false 就跳过重启，直接落入 `if on { tunOn=true; proxyOn=false; backup={} }`。终态＝"无内核 + 系统代理已关
+ UI 显示 TUN 开启"，再开系统代理又被 `if tun { return "TUN 已开启…" }` 拒绝，用户只能重启软件。

**改后**（`service.go:2579-2612`）：新增前置分支 `if on && !s.kernelRunning()`：
1. 先在锁外 `applyProxySnapshot(previousRegistry)`，把准备段关掉的注册表还回用户原始配置；
2. 锁内 `tunChanging=false`、`tunOn=prevTUN`、`proxyOn=false`、`backup={}`、`restoreProxy=prevProxyOn`（内核已死，无法当场重新接管）；
3. 回滚成功 → 清空 `tunPrevRegistry/tunAfterDisable/tunRestoreTxn`、`tunProxyPending=false`；
   回滚失败 → 保留快照 + `tunRestoreTxn={Begin:afterDisable, Want:previousRegistry}` + `tunProxyPending=true`，交给下次启动还原；
4. `saveAppState()` 后返回 `fmt.Errorf("内核已停止，TUN 切换已取消")`。

`on=false` 分支一行未动。

**测试** `TestTUNEnableWithKernelGoneDoesNotCommit`
`kernelRunningFn` 用计数实现"入口 true / 之后 false"，`restart` 计数器断言 0 次。
变红条件：恢复"提交 tunOn=true 并返回 nil"、或忘记清 `tunChanging`、或注册表未回滚到用户原值、或 app-state 落盘仍是 `TUN=true`。

## B-2 系统代理接管：先落盘 Pending，再改注册表（C6 RP-001）

**改前**（`setSystemProxyLocked`，`service.go:1804`，原 1673-1720）：`captureProxySnapshot → Enable → ClearAutoConfigURL → persistProxyState`。
中间崩溃＝注册表指向我方死端口、磁盘上没有任何还原依据，下次启动仍会把死代理当用户原配置。

**改后**（`service.go:1852-1901`），复用现成的 `Pending`，不新增字段语义：
1. `bk.Pending=true`、`bk.PendingServer=bk.Server`（原始地址），`persistProxyState`；失败 → `applyProxySnapshot` + `removeProxyState` + 返回；
2. `Enable` / `ClearAutoConfigURL`；任一失败 → `applyProxySnapshot` + 删 `proxy.json` + 返回；
3. 代际复查失败仍按原逻辑回滚（同样补了删除备份）；
4. 成功后 `bk.Pending=false` 再 `persistProxyState` 覆盖；这一步失败按"接管失败"回滚并删备份，**绝不留 Pending**（否则 UI 永久报"上次恢复未完成"）；
5. `s.backup` 仍在全部成功后才赋值（未破坏）。

**风险**：`Pending` 语义从"恢复中"扩展到"接管中"。依赖 `recoverPendingProxyRestore`（`service.go:1390`）在启动时按 Pending 重放；
其 `restoreProxyTransactionLocked` 的 `proxyStillOurs` 把 `bk.Server`／`bk.PendingServer` 都算作"我们"，因此"接管中崩溃"的终态是
"下次启动还原成用户原配置"，不会误伤外部软件。接管期间（毫秒级）磁盘上的 `proxy.json` 是 Pending 状态，跨进程读取会看到"恢复未完成"，
但进程内读写都在 `proxyMu` 内。另：原实现只在 `Enable` 失败时 `applyProxySnapshot`，现在多了"磁盘写失败但 `Enable` 尚未调用"的回滚分支（幂等写回原值）。

**测试** `TestProxyTakeoverPersistsBeforeEnable`（两阶段）
- 阶段一 `failEnable=true`：在 `enableHook` 里读 `proxy.json`，断言 `Saved && Pending && PendingServer=="127.0.0.1:7897"`；
  失败后断言注册表回滚、`proxy.json` 不再 Pending、`proxyOn=false`。
- 阶段二正常接管：`enableHook` 里断言 Pending 已落盘；结束后断言 `Saved && !Pending && Addr==127.0.0.1:17890 && Server==用户原值`。
变红条件：把 `persistProxyState` 挪回 `Enable` 之后；或成功路径忘记清 Pending；或失败路径没有删除备份。

## B-3 `atomicWriteFile` 占用重试并报出真实原因（C7-P2-12）

**改前**（`service.go:2224`，原 2041）：`os.Rename` 一次失败直接返回裸错误；`saveAppState` 失败只写 `debug.log`（GUI 里无人可见）。

**改后**：
- `service.go:2267 renameIntoPlace`：首次失败后按 50/100/200ms 重试 3 次（共 4 次尝试，最坏 350ms）；
  最终失败时错误形如 `替换 <path> 失败：文件被其他程序占用: <err>`，可用 `errors.Is(err, windows.ERROR_SHARING_VIOLATION)` 解包。
- `service.go:2286 isFileBusy`：`ERROR_SHARING_VIOLATION` / `ERROR_ACCESS_DENIED` / `os.IsPermission`。
- 新增依赖 `golang.org/x/sys/windows`（已在 `go.mod`，`main.go` 早已使用）。
- `service.go:5635 saveAppState`：失败时 `dbg` + **首次** `appendBootErr("配置保存失败，重启后会丢失本次修改: …")`；
  成功后复位 `saveStateWarned`（字段 `service.go:171`），同一轮持续失败只提示一次，恢复后再失败会重新提示。

**测试** `TestAtomicWriteRetriesOnShareViolation`
用 `windows.CreateFile(share=0)` 独占持有目标文件 → 断言返回错误、错误含 `path` 与"占用"、耗时 ≥300ms（证明重试）、目标文件内容仍是旧值；
释放句柄后同一调用成功写入。
变红条件：去掉重试（耗时断言 + 裸错误不含路径）；或改成"失败就删目标文件"（内容断言）。
附带测试 `TestSaveAppStateWarnsOnceOnFailure`：注入 `appStateWriter` 持续失败，连续 3 次 `saveAppState` 后 `bootErr` 里"配置保存失败"只出现 1 次；
恢复成功再失败后出现第 2 次。变红条件：退回只 `dbg`（计数 0）或每次失败都 append（计数 3）。

## B-4 `cachedVersion` 网络 I/O 移出锁 + 失败退避（C7-P2-15）

**改前**（`service.go:1540`，原 1405）：`verMu.Lock(); defer Unlock()` 包住一次最长 2s 的 `/version`；
失败不写缓存，前端 1.2s 轮询 × 内核僵死 ⇒ 每次都要等满 2s，所有 `Status()` 调用者排同一个锁。

**改后**（`service.go:1540-1592`）：
- 锁内只读缓存；命中直接返回；
- 失败退避：`verFailUntil = now+10s`（字段 `service.go:315`），窗口内直接返回旧值；
- 未命中且无在途请求：`verInflight=true` → **解锁** → HTTP → 加锁回写（成功清 `verFailUntil`，失败置 10s 退避）→ 返回；
- 在途期间的其他调用者直接拿旧值（不排队、不叠加超时）。`clearVersionCache` 同时清 `verFailUntil`（升级内核后立即刷新）。

**并发正确性**：`verCache/verCached/verFailUntil/verInflight` 只在 `verMu` 内读写，HTTP 期间不持锁；`verInflight` 由单一 goroutine
置位/复位（`resp, err :=` 之后只有一条加锁段，无提前 return 遗漏）。不使用 `sync.Cond`，因此没有"忘记 Signal"或"持锁等待"的死锁面。
代价：并发时后来者可能拿到空版本一瞬间（`Status().Version` 短暂为空），可接受——比 UI 卡 2s 好。

**测试** `TestCachedVersionDoesNotBlockOnLock`（对应计划里的验收名）
`httptest` 服务端用 `started`/`release` 两个 channel 扣住首个请求：第二个 `cachedVersion()` 必须在请求释放前返回（2s 超时兜底）；
断言 `/version` 只被请求 1 次；随后切换为 500，`clearVersionCache` 后再调 4 次，断言请求计数不再增长。
变红条件：把 HTTP 放回锁内（第二调用阻塞 2s 超时）；或去掉退避（计数增长）；或去掉 in-flight 合并（计数 >1）。

## B-5 数据目录迁移原子化（C7-P2-13）

**改前**（`service.go` 原 478-513）：`os.Stat(newDir)==nil` 直接 return；`copyDirAll` 只在返回错误时 `RemoveAll(newDir)`。
进程在复制中途被杀 ⇒ 留下缺文件的正式目录 ⇒ 下次启动"目录已存在"直接跳过 ⇒ 永远缺一半且不再重试。

**改后**（`service.go:486-655`）：
- 新增可注入的 `var userConfigDir = os.UserConfigDir`（`486`，仅为测试替换，非公开 API）；
- 完成判据改为 `<newDir>/.migrated` 标记（`574`）：有标记才跳过；
- 启动先 `cleanupMigrateTempDirs`（`585`）删除 `<base>/RoutePilot.tmp-*` 残留；
- 无旧目录：正式目录存在则补标记后返回；
- 同卷且正式目录不存在：仍优先 `os.Rename`（原子），随后写标记；
- 其余情况：`copyDirAll` 到 `RoutePilot.tmp-<UnixNano>` → 正式目录不存在则 `os.Rename` 整体就位；
  已存在（半成品）则 `copyDirMissing`（`601`，**只补缺、绝不覆盖**）→ 删 tmp；
- 全部就位后才 `writeMigrateMarker`，失败则不删旧目录（下次继续补，收敛）；成功才 `RemoveAll(oldDir)`。

**测试** `TestMigrateResumesAfterPartialCopy`
构造 `ProxDeck/{a,c,bin/b}` + 半成品 `RoutePilot/{a(内容更新)}` + 残留 `RoutePilot.tmp-123456`，跑两次：
断言 `a.txt` 未被覆盖、`c.txt`/`bin/b.txt` 补齐、`.migrated` 存在、旧目录与残留 tmp 均被删除、二次运行幂等。
另加 `TestMigrateMarksExistingDirWithoutLegacy`（无旧目录时给已存在目录补标记）。
变红条件：恢复"目录存在就跳过"（缺文件断言）；或补齐时覆盖已有文件（`keep-me` 断言）；或漏写标记/漏清 tmp。

## 未做 / 已知限制

1. **未改 `main.go`**：5 项都在 `service.go` + 根包测试内闭合。
2. **B-5 未处理旧目录被占用导致 `RemoveAll` 失败**：失败被忽略，但 `.migrated` 已写、正式目录已完整，旧目录只占磁盘且下轮不再迁移。
3. **B-5 与 `dataDirOverride`**：`migrateDataDir` 走 `userConfigDir()`，测试注入该变量；生产行为不变。
4. **非 Windows 构建**：`service.go` 本就依赖 `internal/sysproxy`（`//go:build windows`），根包不可在非 Windows 构建，新增 import 无移植性影响。
5. **并行干扰**：另一批 Agent 正在改 `internal/{kernel,configgen,subscription,autostart}`；本次所有 `go build ./...` / `go test` 期间均为绿色，若后续 `internal/` 出现半成品错误与本批次无关。

