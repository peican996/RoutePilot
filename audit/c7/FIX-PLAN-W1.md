# RoutePilot · 修复计划 W1（三个子 Agent 并行）

- 基线：`e748009`（C7 审计文档已推送）
- 目标：**只做 4 条阻断项 + 5 条同文件高价值项**，其余 60 余条留 W2
- 硬约束：三个 Agent **文件所有权互斥**，且任一时刻仓库可编译

---

## 1. 为什么必须按"文件"切，而不是按"问题"切

`service.go` 一个文件里同时住着代理事务、TUN、持久化、订阅、流量采样。C7 的 72 条里有 30+ 条要动它。**按问题分组必然三人同改一个文件**，所以本轮按文件所有权切三块：

| 批次 | 独占文件 | 覆盖的问题 |
|---|---|---|
| **A 安全边界** | `internal/kernel/{manager,update,api}.go`、`internal/autostart/autostart_windows.go` | C7-P1-01、C7-P3-14 |
| **B 事务与持久化** | `service.go`、`main.go`（必要时）、根目录 `*_test.go` | C7-P2-06、C6 RP-001、C7-P2-12、C7-P2-13、C7-P2-15 |
| **C 订阅与配置面** | `internal/configgen/gen.go`、`internal/subscription/{fetch,guard}.go` | C7-P2-11、C7-P2-10、C7-P2-09、C7-P3-13 |

三块之间**零文件重叠、零签名变更**。

唯一需要跨包协作的地方是 `Boot` 对 `EnsureAux` 的错误处理——已通过"错误内化到 Manager"避免改 `service.go`：

> `EnsureAux` 签名不变，失败时记 `m.auxErr`；`Manager.Start()` 在 `auxErr != nil` 时直接返回错误。这样 A 不用碰 `service.go`。

---

## 2. 并行纪律（每个 Agent 必须遵守）

1. **只改自己那几行文件**；需要改别的包时**停下并报告**，不许自行扩大。
2. **不改公开签名**：`Manager.EnsureBinary / EnsureAux / Start / Restart`、`configgen.Build`、`subscription.Parse`、`CoreService.*` 全部保持原签名。
3. **不写 `bin/`**（会与其它 Agent 的构建产物互相锁）；用 `go vet` + `go test` 验证，不落盘 exe。
4. **每个改动都要有对应测试**（在自己包的 `*_test.go` 里加），且测试在**非提权**环境可跑。
5. **不 commit、不 push**；改动留在工作区。
6. 完成后 `gofmt -l` 自己的文件必须为空，`go build ./...` 必须通过。

---

## 3. 批次 A：安全边界（C7-P1-01 + C7-P3-14）

### A-1 `.core_custom` 不再"存在即信任"

现状：`IsCustomCore` 只看 `bin/.core_custom` 是否存在；`EnsureBinary` 读到标记就只做 `validatePE`（68 字节可伪造）并直接采用。

改法（**不引入密码学剧场**——密钥放哪都可被同用户读，签名无意义）：

- 新增内部函数 `dirWritableByCurrentUser(dir string) bool`：在目录里尝试 `CreateTemp` + 删除，成功即视为"当前用户可写"。失败（权限拒绝）视为不可写。
- `EnsureBinary` 逻辑改为：
  1. 无标记 → 内置内核（原有路径）；
  2. 有标记 **且** `dirWritableByCurrentUser(binDir)` 为真 → **不采用**自定义内核，删除标记，回退内置，并通过 `m.Logs.Add` 输出一条明确警告（"自定义内核位于用户可写目录，已回退内置内核"）；
  3. 有标记且目录不可写（安装到 Program Files 或已收紧 ACL）→ 保留原逻辑（`validatePE` + 大小校验）。
- 注意：**不能返回 error**。`Boot` 收到 error 会 `failBoot`，用户升级后会直接打不开软件；回退内置是安全且可用的行为。
- `IsCustomCore` 语义不变（仍返回标记是否存在），另加一个内部 `customCoreTrusted(binDir)` 供上面的分支使用。

### A-2 `EnsureAux` 失败必须 fail-closed

现状：`os.WriteFile` 失败只 `m.Logs.Add`，恶意 DLL 留在原地，高完整性 mihomo 照样加载。

改法：
- `Manager` 增加字段 `auxErr error`（`mu` 保护）。
- `EnsureAux` 写失败时记录到 `auxErr`（保留原有日志），**签名不变**。
- `Start()` 在拿到 `opMu` 后先检查 `auxErr`，非空则返回 `fmt.Errorf("附属文件写入失败，已拒绝启动内核: %w", auxErr)`；启动成功一次后清空 `auxErr`。

### A-3 计划任务：XML 不可被替换 + 拒绝用户可写目录

现状：`createTask` 把 XML 写到 `%TEMP%`，关闭句柄后再让 `schtasks` 读——中间可被同用户进程替换。

改法：
- XML 临时文件改放**数据目录**下的 `task-xml\` 子目录（仍是用户可写，但可控），文件名用随机 GUID。
- 写入后**重新打开并持有**句柄：`windows.CreateFile(path, GENERIC_READ, FILE_SHARE_READ, ...)`（**只允许别人读、不允许写/删**），在 `schtasks` 执行期间保持打开，执行完再关闭删除。这样攻击者无法在窗口内替换内容。
- `Set(enable=true, elevated=true)` 时校验 `filepath.Dir(exe)`：若 `dirWritableByCurrentUser` 为真 → **拒绝创建 HighestAvailable 任务**，返回明确错误（"程序位于用户可写目录，不能创建管理员自启，请安装到 Program Files"）。非提权自启（HKCU Run）不受影响。
- `deleteTask` 不变。

### A-4 内核 API 响应体加上限（C7-P3-14）

`internal/kernel/api.go` 的 `io.ReadAll(resp.Body)` 改为 `io.ReadAll(io.LimitReader(resp.Body, 8<<20))`，超限返回错误（避免被占位进程灌 25MB+）。

### A 的验收

- `go build ./...`
- `go test ./internal/kernel/... ./internal/autostart/...`
- 新增测试至少覆盖：目录可写时自定义内核被回退（用 `t.TempDir()` 构造）、`EnsureAux` 失败后 `Start` 返回错误、`api` 超限响应被拒绝。
- **注意**：A-3 的"拒绝可写目录建任务"只能测纯函数（如把判断抽成 `canUseElevatedAutostart(exe string) error`），不要真的调 `schtasks`。

---

## 4. 批次 B：事务与持久化（4 条 + 1 条）

### B-1 `setTUN(true)` 必须有 else（C7-P2-06）

`service.go:2361` 现在是：

```go
if s.kernelRunning() {
    if err := restart(); err != nil { ...回滚...; return ... }
}
if on { ...提交 tunOn=true... }
```

改为：内核不存在时按"切换失败"处理——回滚注册表（`applyProxySnapshot`/`restoreSystemProxyLocked` 视上下文）、恢复 `tunChanging=false`、返回 `fmt.Errorf("内核已停止，TUN 切换已取消")`，**绝不提交 `tunOn=true`**。

同时复核 `on=false` 分支不受影响。

### B-2 系统代理接管改成"先落盘 Pending 再改注册表"（C6 RP-001）

现状：`ops.Enable` → `ClearAutoConfigURL` → `persistProxyState`。中间崩溃 = 注册表已指向我方死端口、磁盘无还原依据。

改法（复用现成的 `Pending` 机制，不新增字段语义）：

1. `captureProxySnapshot` 后，把 `bk.Pending = true`、`bk.PendingServer = 原始 Server`，先 `persistProxyState(bk)`；
2. 再 `Enable` / `ClearAutoConfigURL`；
3. 成功后把 `bk.Pending = false` 再 `persistProxyState(bk)` 一次（覆盖）；
4. 任一步失败 → `applyProxySnapshot(bk)` 回滚 + **删除** `proxy.json`（`removeProxyState`），返回错误。

关键：`recoverPendingProxyRestore` 已能在启动时按 `Pending` 重放恢复，所以"接管中崩溃"的终态会变成"下次启动自动还原成用户原配置"，而不是"永久丢失"。
注意 `setSystemProxyLocked` 里 `bk.Saved && bk.Pending` 的拒绝分支：接管成功后必须清掉 Pending，否则 UI 会误报"上次恢复未完成"。

### B-3 `atomicWriteFile` 遇占用要重试并上报（C7-P2-12）

- `os.Rename` 失败时按 50/100/200ms 重试 3 次（与 `update.go` 的 `replaceFileWithRetry` 同策略）。
- 仍失败时：错误必须带 `path` 与 `errors.Is(err, windows.ERROR_SHARING_VIOLATION)` 的提示（"文件被其他程序占用"）。
- `saveAppState` 的失败路径保持"不再静默"：至少把错误放进 `s.appendBootErr` 或 `dbg` 升级为可见日志一次（**不要**每次轮询刷屏）。

### B-4 `cachedVersion` 把 I/O 移出锁 + 失败退避（C7-P2-15）

现状：`verMu.Lock()` 后 `defer Unlock()`，中间做 2s HTTP；失败不写缓存。

改法：
- 锁内只读缓存；未命中则**解锁**再发请求，成功后加锁回写；
- 失败时写一个"失败时间戳"（`verFailUntil`），10s 内不再重试；
- 并发穿透用一个 `singleflight` 式的在途标记（`verInflight bool` + `sync.Cond` 或用 `chan struct{}`），避免同一时刻多个请求。

### B-5 数据目录迁移改原子（C7-P2-13）

`migrateDataDir`：先复制到 `<base>/RoutePilot.tmp-<ts>`，整体 `os.Rename` 成正式目录，最后删旧目录；`copyDirAll` 中途失败则删除临时目录并返回错误。已存在正式目录时保持"跳过"语义，但改为"仅当目录内存在 `.migrated` 标记才跳过"。

### B 的验收

- `go build ./...`、`go test .`（根包）
- 新增测试：`TestTUNEnableWithKernelGoneDoesNotCommit`、`TestProxyTakeoverPersistsBeforeEnable`（注入 `proxyOps` 失败，断言 `proxy.json` 存在且 `Pending=true`）、`TestAtomicWriteRetriesOnShareViolation`（用 `windows.CreateFile(share=0)` 持锁）、`TestCachedVersionDoesNotBlockOnLock`、`TestMigrateResumesAfterPartialCopy`。
- **不要**改 `internal/` 下任何文件；如发现必须改，停下报告。

---

## 5. 批次 C：订阅与配置面（4 条）

### C-1 清洗从"黑名单"升级为"白名单 + 断言"（C7-P2-11）

不要做成严格白名单（会打断机场自带的 `sniffer`/`experimental` 等合法配置）。采用**两层**：

1. 扩充 `strippedSubscriptionKeys`：加 `external-controller-tls`、`external-controller-unix`、`external-controller-pipe`、`external-controller-cors`、`external-doh-server`、`tls`、`geox-url`、`geo-auto-update`。
2. `Build` 末尾加**断言**：扫描最终 cfg 的所有 top-level key，命中以下任一模式即返回错误（而不是静默透传）：
   - 前缀 `external-`
   - 后缀 `-port`（`port`/`socks-port`/`redir-port`/`tproxy-port` 已删）
   - 等于 `listeners` / `tunnels` / `authentication` / `tls`
   
   注意 `Build` 目前返回 `map[string]any`，**签名不能改** → 把断言结果记到 `o.Warn`（Options 加字段）或通过 `Logger` 回调；`configgen.Write` 在发现告警时返回 error。**给 C 的授权：可以在 `Options` 里加字段，但不改 `Build` 的签名。**

### C-2 显式收紧控制器 CORS（C7-P2-10）

`Build` 里写 `cfg["external-controller-cors"] = map[string]any{"allow-origins": []string{}, "allow-private-network": false}`。

> 风险：若 mihomo v1.19.33 不认这个键（或空数组等于"允许全部"），可能不生效甚至启动失败。要求：加一个常量 `enableControllerCORS = true`，并在报告里写明"需真机 W7-18 验证；若启动失败把常量改 false 即可回滚"。

### C-3 YAML 解析加结构预算（C7-P2-09）

`parseClashConfig` 前先 `yaml.Unmarshal(body, &node yaml.Node)`，遍历节点统计 `总节点数 / 单 mapping 键数 / 深度`，超阈值（建议：总节点 > 200_000、单 mapping 键 > 10_000、深度 > 200）直接返回 `(nil, false)` 并记录一次告警；通过后再走原来的 `yaml.Unmarshal` 到 `map[string]any`。

> 说明：`yaml.Node` 解析是线性的（实测 4 万键 33ms），可挡住 O(n²) 的 `uniqueKeys`。遍历时**不要**递归无限深（用显式栈）。

### C-4 相对重定向不再误判 userinfo（C7-P3-13）

`redirectAllowed` 里把 `if next.User != nil` 改为"仅当 `next.User.String() != prev.User.String()` 时拒绝"。这样 `base.Parse("/b")` 继承来的同一份 userinfo 不再被拒，而真正换成新凭据的跳转仍被拦。

### C 的验收

- `go build ./...`
- `go test ./internal/configgen/... ./internal/subscription/...`
- 新增测试：注入 `external-doh-server` 后 `Build` 不产出该键且产生告警；10 万键 YAML 在 200ms 内被拒绝；带 userinfo 的相对重定向成功、换成新 userinfo 的仍被拒。

---

## 6. 我会怎么审核（第三阶段）

1. `git diff` 逐文件读：只允许出现约定的文件；发现越界立即回退该文件。
2. 逐条对照本计划：**行为是否真的改了**（不是只加注释/日志）。
3. 反向测试：把关键修复"改回去"跑一次测试，确认新测试会红（否则就是假测试）。
4. 全量验证：`gofmt -l .`、`go vet ./...`、`go test ./...`、`go test -tags repro ./...`、`go test -race ./...`、`npm run lint`、`npm run build`。
5. 冲突检查：`git diff --stat` 与三份报告对照；`go build ./...` 在合并态必须通过。
6. 出一份 `audit/c7/W1-REVIEW.md`：每条"计划 vs 实际"、测试有效性、剩余风险、W2 建议。

---

## 7. 本轮不做（明确留给 W2）

- 生命周期类：C7-P2-07（意图代际，30+ 调用点）、C7-P2-08（afterStart 尾段）
- 卸载残留、TUN 硬杀残留、多会话锁（需要安装器/真机）
- 资源类：delayHistory、流量历史、dbg 性能
- 测试体系与 CI：C7-P2-18/19、P3-46~52
- 依赖升级、Actions SHA 固定

**理由**：这些都要求"改调用方"或"跨文件"，与并行纪律冲突；且 W1 已覆盖 4 条阻断项，先把发布门打开。
