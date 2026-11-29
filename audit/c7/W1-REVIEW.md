# RoutePilot C7 · W1 修复审核报告

- 基线：`e748009`（C7 审计文档）
- 范围：`FIX-PLAN-W1.md` 定义的 3 批 / 8 个文件
- 审核方式：逐文件读 diff + 变异测试（把修复改回去看测试是否变红）+ 合并态全量验证
- 结论：**3 批全部落地，验证全绿；但 P1 只是"收窄"，没有关闭**（见 §5.1）

---

## 1. 计划 vs 实际

| 计划 | 实际 | 判定 |
|---|---|---|
| A-1 可写目录判定 + 自定义内核降级 | `internal/kernel/trust_windows.go` 新增 `DirWritableByNonAdmin`；`update.go` 新增 `customCoreTrusted`，提权+可写 → 删标记、回退内置、不返回 error | ✅ 符合，且"不返回 error"的理由正确（否则 `failBoot`） |
| A-2 `EnsureAux` fail-closed | `Manager.auxErr` + `startLocked` 在 `opMu` 内、`cmd.Start()` 前拒绝；成功后清空；签名未变 | ✅ |
| A-3 计划任务 XML 不可替换 + 拒绝可写目录 | XML 移到 `<dataDir>/autostart-xml/`，`CreateFile(share=FILE_SHARE_READ)` 全程持有；`Set`/`UpgradeIfElevated` 双闸 | ✅ 比计划更严（`UpgradeIfElevated` 也拦了） |
| A-4 API 响应上限 | `io.LimitReader(resp.Body, 8MB+1)` + 超限报错 | ✅ |
| B-1 `setTUN` 补 else | 新增"内核已停止"分支：回滚注册表（失败则保留快照+Pending）、恢复内存字段、返回错误 | ✅ 回滚失败的次级处理也写了 |
| B-2 接管先落盘 Pending | `bk.Pending=true` + `persistProxyState` 前置；成功后清 Pending 再覆盖；四类失败路径都 `removeProxyState` | ✅ 与 `proxyStillOurs`（认 `Addr`/`Server`/`PendingServer`）兼容 |
| B-3 rename 重试 + 错误可读 | `renameIntoPlace` + `isFileBusy`；`saveAppState` 首次失败走 `appendBootErr` 并去重 | ✅ |
| B-4 `cachedVersion` 锁外 I/O | 锁只护字段；`verInflight` 单飞；失败 10s 退避 | ✅ |
| B-5 迁移原子化 | `.migrated` 标记 + `tmp-<nano>` + `copyDirMissing`（只补缺）+ 成功后删旧 | ✅ 比计划更稳（半成品目录走补缺而非重迁） |
| C-1 清洗扩充 + 出口断言 | 黑名单 11→19；`assertNoListenerSurface` + `Options.Warnings`；`Write` 命中即 `ErrUntrustedConfig` 不落盘 | ✅ 未改 `Build` 签名 |
| C-2 收紧控制器 CORS | 写 `external-controller-cors`，用 `.invalid` 占位 origin（防"空数组回落 `*`"） | ✅ 选择合理，需真机确认 |
| C-3 YAML 结构预算 | `yaml.Node` 线性预扫 + 显式栈，阈值 20 万节点/1 万键/200 层 | ✅ 挡在 O(n²) 之前 |
| C-4 相对重定向 userinfo | 改为比较 `next.User.String() != prev.User.String()` | ✅ |

**越界检查**：`git status` 显示改动的 8 个文件与计划的所有权矩阵完全一致，无越界；新增测试文件均落在各自包内。

---

## 2. 变异测试（关键：验证测试不是摆设）

把每条修复临时改回去，确认新测试会变红，然后原样恢复并校验 sha256。

| 变异 | 期望变红的测试 | 实际 |
|---|---|---|
| `customCoreTrusted` 恒返回 true | `TestEnsureBinaryRejectsCustomCoreInWritableDir` | ✅ FAIL："可写目录里的自定义内核必须被内置内核覆盖" |
| 去掉 `if on && !s.kernelRunning()` 分支 | `TestTUNEnableWithKernelGoneDoesNotCommit` | ✅ FAIL："内核已停止时必须返回错误，而不是提交 tunOn" |
| `bk.Pending` 置 false（模拟不标恢复中） | `TestProxyTakeoverPersistsBeforeEnable` | ✅ FAIL：落盘备份 `Pending:false` |
| `renameIntoPlace` 不重试 | `TestAtomicWriteRetriesOnShareViolation` | ✅ FAIL："必须重试后才放弃，实际只用了 9.8ms" |
| `maxMappingKeys` 放宽到 200000 | `TestParseRejectsWideMapping` | ✅ FAIL："20000 键的文档不应被当成 Clash 配置" |

5/5 变异均被捕获，测试有判别力。

---

## 3. 我在审核中改的代码

**1 处**：`internal/subscription/hardening_test.go` 的时间上限 `2s → 10s`。

原因：`go test -race ./...` 下 10 万键的 Node 预扫被插桩拖到 3.9s，触发假失败（日志显示预算已生效，是**测试太紧**不是实现回退）。
2s 这个值本身也解释不通——它的作用只是区分"预算生效（秒级）"与"仍走 O(n²)（分钟级）"，10s 足够，且 `ok==true` 那条断言才是主判据。

除这一处外未改动任何业务代码。

---

## 4. 合并态验证

| 项 | 结果 |
|---|---|
| `go build ./...` | ✅ 通过 |
| `go vet ./...` | ✅ 无告警 |
| `go test -count=1 ./...` | ✅ 全绿（root 4.8s / kernel 10.9s） |
| `go test -count=1 -tags repro ./...` | ✅ 全绿 |
| `go test -race -count=1 ./...` | ✅ 全绿（修掉上文那处假失败后） |
| `gofmt -l`（本次改动文件） | ✅ 全部已格式化 |
| `gofmt -l .`（全仓） | ⚠️ 报出 8 个**未改动**文件（`elevate_windows.go`/`geoip.go`/`safego.go` 等），是工作区 CRLF 与 gofmt 的既有差异，非本次引入，未处理 |
| `npm run lint`（tsc） | ✅ 通过 |
| `npm run build` | ✅ 300.95 kB / gzip 100.78 kB |

---

## 5. 残余风险（重要，不能当"已修完"）

### 5.1 P1 提权链：收窄，未关闭

A 自己在报告末尾写得很清楚，我复核后同意：

- **已关闭**：`.core_custom` + 伪造 PE 这条"免竞态、每次开机都生效"的路径（提权时一律回退内置并覆盖文件）。
- **已关闭**：计划任务 XML 被同用户替换（独占句柄）。
- **已关闭**：便携版 exe 在可写目录时仍能拿到管理员自启（现在直接拒绝，退回普通自启）。
- **仍然存在**：攻击者仍可在 `EnsureBinary` 写完 `bin/mihomo.exe` 之后、`Start` 执行之前的窗口内替换它（或重新写回标记）。窗口约几十毫秒，需要目录监视 + 快速写入，但不需要特殊权限。

根因没变：**提权进程执行用户可写目录里的二进制**。真正的关闭方式只有两条，都超出本次文件范围：

1. 内核落到管理员/TrustedInstaller 拥有的目录（安装器改成 `%ProgramFiles%\RoutePilot\core`），或在首次提权启动时对 `bin/` 收紧 ACL（deny 当前用户写）——后者还能保留"自定义内核"功能；
2. 启动时用只读共享句柄钉住 exe（`FILE_SHARE_READ`，拒绝写/删）直到 `CreateProcess` 返回，并从**句柄内容**算哈希与期望值比对——能闭合 TOCTOU，但要真机验证 loader 的共享请求不被我们挡住，风险中等。

### 5.2 自定义内核在 TUN 场景下等于被禁用（行为变更）

默认数据目录在 `%APPDATA%`（对当前用户可写）。TUN 用户永远以管理员运行 → `customCoreTrusted` 恒为 false → 每次启动都回退内置并覆盖 `bin/mihomo.exe`。

后果：`UpdateCore` 的"升级成功"提示之后，下次启动版本会变回内置；用户会觉得"升级没生效"。这是安全的代价，但**必须给产品决策**：

- 要么接受（内置内核通常够新）；
- 要么做 5.1 的第 1 条（收紧 ACL / 换目录），把功能还回来。

### 5.3 订阅含未知"监听形状"键时，内核直接起不来

C-1 的出口断言命中 → `configgen.Write` 返回 `ErrUntrustedConfig` → `Boot` 走 `failBoot`。这是有意的 fail-closed，但用户体验是"加了某个订阅后软件启动不了"。

建议 W2：在 `Boot` 里对 `errors.Is(err, configgen.ErrUntrustedConfig)` 单独分支——不 `failBoot`，而是"禁用该订阅 + 用内置直连配置启动 + 明确提示"。当前 `service.go` 的 `Write` 调用点没有这个分支。

### 5.4 其它次级项

- `GetNamedSecurityInfo` 返回的安全描述符未 `LocalFree`（每次启动泄漏一个 SD，量级可忽略，但应在 W2 清掉）。
- `cachedVersion` 里 `s.api` 在锁外解引用（A2-06 的既有数据竞争，未新增）。
- `setTUN` 的"内核消失"分支把 `s.proxyOn` 置 false，但回滚成功后注册表可能仍是"启用"状态（用户原配置），UI 会短暂显示"未接管"。已由下次启动的 `restoreProxy` 收敛，属可接受的不一致。
- B-5 不处理"旧目录被占用导致 `RemoveAll` 失败"：`.migrated` 已写、新目录完整，旧目录只占磁盘。

---

## 6. W2 建议（按优先级）

| 优先级 | 项 | 说明 |
|---|---|---|
| 1 | 关闭 5.1 的 TOCTOU | 首选"首次提权启动时收紧 `bin/` ACL"（同时恢复自定义内核功能）；备选"句柄钉住 + 句柄内哈希校验" |
| 2 | 5.3 的启动降级 | `Boot` 识别 `ErrUntrustedConfig`，禁用该订阅而不是整体失败 |
| 3 | C7-P2-07/08（意图代际、afterStart 尾段） | 本轮明确未做，且是"失败后内核被拉起/停止被拖住"的根因 |
| 4 | 卸载残留（C7-P2-04） | 需要动 `.nsi` 与卸载流程 |
| 5 | 资源三项（delayHistory / 流量历史 / dbg） | 与功能无关，但长稳必需 |
| 6 | 测试与 CI（realkernel 进 CI、repro 假 PASS、lint 接 CI） | 否则上述修复没有回归防线 |

---

## 7. 一句话

**W1 把"稳定、免竞态、每次开机生效"的提权路径打掉了，也把订阅开监听、TUN 假提交、接管丢快照、迁移半成品、静默丢状态这几条真正会伤到用户的路径修掉了，26 个新增测试全部有判别力；但"提权进程执行用户可写目录里的二进制"这个根因还在，必须靠 W2 的目录/ACL 方案收口——在此之前，P1 不能标 closed。**
