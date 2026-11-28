# RoutePilot C7 · 历史问题回归报告（REGRESSION-REPORT）

- 基线：`3f1ee3e0ca07bc3442d978207327fdc31e3d2d2c`
- 对照：C6 报告 `audit/FINAL-AUDIT.md`（RP-001 ~ RP-073）
- 关键前提：`39ca02c..HEAD` **只有 8 个 `audit/*.md`**，源码与测试零改动 → C6 的行号在本轮仍全部有效
- 独立复核：本文由 Agent 8 逐条回读代码（`audit/c7/agent-8.md` §2）+ 主 Agent 抽查（RP-001 / RP-002 / RP-011 / RP-015 / RP-031 / RP-067）

---

## 1. 结论摘要

| 指标 | 数量 |
|---|---|
| C6 问题总数 | 73 |
| **本轮复核「仍存在」（原样成立）** | **68** |
| 需修正表述 / 等级 | 4（RP-025、RP-031、RP-033、RP-062） |
| 主论断不成立、但同条另有真实问题（根因替换） | 1（RP-016） |
| **完全误报（整条撤销）** | **0** |
| 历史整改声称（C1~C5.1）核对 | 12 条声称 **全部成立**，无「文档说修了、代码没修」 |
| 弱守护（有测试但守不住） | 3 处（Start 的 Job 失败路径、升级摘要/大小/白名单、afterDisable 的序号注入） |

**一句话**：C6 的 73 条没有一条需要整条撤销；真正需要修正的是**一条主论断（RP-031）被证伪**、**一条根因被替换（RP-016：不是栈溢出，而是 O(n²) CPU DoS）**、两条子论断/数字错误（RP-033、RP-062）、一条等级偏高（RP-025）。

---

## 2. 逐条回归表

> 状态：`仍存在` / `需修正` / `不成立`。「C7 关联」指本轮新发现中与它同根因或同模块的条目（编号见 `audit/c7/FINAL-AUDIT.md`）。

| RP | C6 | 状态 | 当前证据（文件:行） | 调整 | C7 关联 |
|---|---|---|---|---|---|
| RP-001 | P1 | 仍存在 | `service.go:1689`（写 HKCU）→`1707`（才落盘）；`1970`（netsh）→`1979`（app-state）；启动侧 `1304`/`2117` 因 `!Saved` 返回 | — | **A1-01/A4-01**（同一目录的 LPE，见 P1-01） |
| RP-002 | P1 | 仍存在 | `update.go:45`（镜像做 JSON 入口）、`458`（白名单含 gh-proxy）、`617-620`（摘要） | **P2**（A4-02 独立判定） | 主控实测 gh-proxy 对 `example.com` 返回 404，子论断已删 |
| RP-003 | P2 | 仍存在 | `2366` 先清 `tunChanging`；`2389/2395/2401` 回滚在 `proxyMu` 外 | — | A2-01（同函数另一分支） |
| RP-004 | P2 | 仍存在 | `2240-2241` 锁外读 `proxyOn/backup`；`2257-2260` 不复核 | 可议 P3 | — |
| RP-005 | P2 | 仍存在 | `1899-1901` 删备份失败即 return，`1904-1907` 不执行 | — | — |
| RP-006 | P2 | 仍存在 | `1948-1979` 四处 `s.dbg`；`1670` 拒绝再开 | — | A8-01（零断言） |
| RP-007 | P2 | 仍存在 | `2940-2951` OnExit 不还原；`2915-2932` 仅 OnExhausted 还原 | — | — |
| RP-008 | P2 | 仍存在 | `watchdog.go:147-176`；`service.go:1525-1553` | — | **A2-02**（新增 7 条触发路径） |
| RP-009 | P2 | 仍存在 | `710-720` 后台任务只在成功路径安装 | — | — |
| RP-010 | P2 | 仍存在 | `manager.go:430`（nil reporter）；`571-597` 收尾非 defer | — | — |
| RP-011 | P2 | 仍存在 | `5388-5444` 无 `stateSaveMu`；`5378-5382` 失败仅 dbg | — | **A2-04**（普通写者可确定性击穿 TUN 协议） |
| RP-012 | P2 | 仍存在 | `2760-2812` 不动 `activeIdx/subURL`；`4492-4509` 回退 `subscription.yaml` | — | A6-04 |
| RP-013 | P2 | 仍存在 | `Boot:710-713` 无自愈；`update.go:923-939` `backupPath` 只写不读 | — | A4-01 相邻 |
| RP-014 | P2 | 仍存在 | `3483-3506` 任何 Restart 错误都回滚 | — | — |
| RP-015 | P2 | 仍存在 | `gen.go:156-174`（黑名单实为 **11** 项，C6 写 12 有误）；`proxy-providers`/`geox-url` 未处理 | — | **A5-03**（新增 4 个监听键）、A3 待 |
| RP-016 | P2 | **需修正（根因替换）** | `fetch.go:367-377` `yaml.Unmarshal`；`gen.go:131-148` 递归 `deepCopy` | **原判「8MiB 深嵌套→栈溢出 fatal」不成立**：yaml.v3 有 10000 层硬上限，A3 实测 50 万层 5ms 报错、进程不崩。真实风险是**唯一键检查 O(n²)**：16 万键 95.9s，8MiB（≈83 万键）外推 40–90 分钟单核满载且不可取消，可持久化 | **A3-01（本轮 P2）** |
| RP-017 | P2 | 仍存在 | `package.py:44-54`、`build.ps1:64`、`ci.yml:67`、`release.yml:58` 均无 `-tags production` | — | — |
| RP-018 | P2 | 仍存在 | `coreservice.js:29/45/264/557` 导出 4 个生命周期方法 | — | — |
| RP-019 | P2 | 仍存在 | `fetch.go:170`→`service.go:4556`→`App.tsx:440/1159`；`5529` 打完整 URL；`5365` 0644 | — | — |
| RP-020 | P2 | 仍存在 | `SwitchSubscription:4205-4251` 无短路，`4248-4250` 无条件重启 | — | — |
| RP-021 | P2 | 仍存在 | `SelectNode:4768-4780` 无锁；`rememberSelection` 无条件落盘 | — | A2-03（尾段覆盖） |
| RP-022 | P2 | 仍存在 | `SettingsPanel.tsx:424` `key={r.domain}`；后端键 `type\|domain` | — | — |
| RP-023 | P2 | 仍存在 | `702`/`4247`/`4633` 三处 `_ =` | — | — |
| RP-024 | P2 | 仍存在 | `.golangci.yml` 启用；`ci.yml` 无该步骤 | — | — |
| RP-025 | P2 | 仍存在 | `ci.yml:60`（repro 无 race）、`101-102`（race 无 repro） | **P3**（实测 `-race -tags repro` 全绿，无已知风险） | — |
| RP-026 | P2 | 仍存在 | `Boot:608-721` 零测试；`startupRestorePlan` 只测纯函数 | — | A8-02 |
| RP-027 | P2 | 仍存在 | `update.go:464-477/584-586/608-611/617-620`；测试侧 0 命中 | — | — |
| RP-028 | P3 | 仍存在 | `sysproxy_windows.go:268-275` 无 ctx；在 `proxyMu` 内 | — | — |
| RP-029 | P3 | 仍存在 | `1691/1697/1704/1708` 四处 `_ =` | — | A8-01 |
| RP-030 | P3 | 仍存在 | `SetOverride:157-168` 无空值语义；`proxyStillOurs:1915-1925` | — | — |
| RP-031 | P3 | **需修正（主论断不成立）** | `2663-2673` 先判 `prev.Saved && !tunOn`；`2576-2579` 缺 `afterDisable` 明确拒绝；`tunOn=true` 只在 `2436` 之后 | 维持 P3，但改写为「无判定依据时 `clearTunSnapshot` 永久丢弃用户原始四字段」 | 被 `c5_1_proxy_test.go:306-308` 固化为期望 |
| RP-032 | P3 | 仍存在 | `main.go:380-389` 勾选只在初始化取值 | — | — |
| RP-033 | P3 | 需修正（子论断矛盾） | `watchdog.go:310` 无 recover；`174-176` `restarting=false` 非 defer | 删去「restarting 永真吞掉后续恢复」半句（进程已被 panic 带走） | — |
| RP-034 | P3 | 仍存在 | `manager.go:585-591`、`600` | — | A2-05 |
| RP-035 | P3 | 仍存在 | `620-623` | — | — |
| RP-036 | P3 | 仍存在 | `640-649`→`585-587` | — | — |
| RP-037 | P3 | 仍存在 | `540-556`→`360-363` | — | — |
| RP-038 | P3 | 仍存在（需真机） | `679-681`；`manager.go:732-743` | — | — |
| RP-039 | P3 | 仍存在 | `3464-3483`、`3521-3530` 三次独立 `lifeMu` | — | A4-03（两次升级争 `.bak`） |
| RP-040 | P3 | 仍存在 | `2940` 无锁写；`manager.go:593` 持锁读 | — | — |
| RP-041 | P3 | 仍存在（风险接受） | `guard.go:101-103`；`SetSubInsecure` + UI 开关 | — | — |
| RP-042 | P3 | 仍存在（可达性极低） | `guard.go:64-78` 缺 `2002::/16`、`2001::/32`、`::/96` | — | **A3-07**：实测 `[::7f00:1]`/`[2002:7f00:1::]` 在本机"连接成功"但被 Meta TUN 适配器吞掉、收不到字节 → 不构成内网穿透 |
| RP-043 | P3 | 仍存在 | `fetch.go:357-361`；`service.go:5518` 溢出；ticker 10 分钟 | — | — |
| RP-044 | P3 | 仍存在 | `4089-4105` 两次写无事务 | — | — |
| RP-045 | P3 | 仍存在 | `guard.go:96-125`、`188-207` | — | — |
| RP-046 | P3 | 仍存在 | `3521-3523` `_ = StopKernel`；先清标记后删文件 | — | — |
| RP-047 | P3 | 仍存在 | `4107-4121` 改名保留→`4167-4179` 覆盖 | — | — |
| RP-048 | P3 | 仍存在 | `3809-3821`→`3824-3831` | — | — |
| RP-049 | P3 | 仍存在 | `568-580` 只比 size；写失败 `_ =` | — | — |
| RP-050 | P3 | 仍存在 | `manager.go:326-340` `os.WriteFile` | — | **P1-01 的第二个向量** |
| RP-051 | P3 | 仍存在 | `2041-2076` 无父目录 fsync；`update.go:659-689` 同 | — | — |
| RP-052 | P3 | 仍存在 | `3407` 无 `coreUpdateMu` | — | A4-03 |
| RP-053 | P3 | 仍存在 | `478-483` 绕过 override | — | **A6-03**（迁移半成品） |
| RP-054 | P3 | 仍存在 | `package.json:15` `lint=tsc`，无 eslint 依赖 | — | — |
| RP-055 | P3 | 仍存在 | `App.tsx:950` 无 confirm；后端无大小上限 | — | A2-05（导入绕过 rulesMu） |
| RP-056 | P3 | 仍存在 | `App.tsx:691-720` 乐观锁 4s | — | — |
| RP-057 | P3 | 仍存在 | `3331-3351` 不调 `rememberSelection` | — | — |
| RP-058 | P3 | 仍存在 | `App.tsx:791/834` 不降频；`166/366` 无上限 | — | A7 待 |
| RP-059 | P3 | 仍存在 | `3063-3070` 溢出；`5448-5452` 无范围校验 | — | — |
| RP-060 | P3 | 仍存在 | `2730-2757` 导出含 URL/token | — | — |
| RP-061 | P3 | 仍存在 | `index.html:10` `?v=1.1.3` vs 1.6.0 | — | — |
| RP-062 | P3 | 需修正（数字） | JS `export function` = **76**（C6 写 79）；Go = 77；差集 `IsShuttingDown` | 结论不变 | — |
| RP-063 | P3 | 仍存在 | `App.tsx:144` 单值 `testingNode`；`5942-5944` 文案 | — | — |
| RP-064 | P3 | 仍存在 | `main.go:100-141` 零测试 | — | A1-05（Local\\ 锁） |
| RP-065 | P3 | 仍存在 | `c3_persist_test.go:12` 无 override；`procgen.go:77` MkdirAll | — | A8-03 |
| RP-066 | P3 | 仍存在（结构） | `service.go` 6054 行 / 77 导出方法 / 15 处锁声明 | — | — |
| RP-067 | P3 | 仍存在（已实跑） | `repro_persist_test.go:17-44/48-103`；`repro_concurrency_test.go:161-190` | — | A8-06 |
| RP-068 | P3 | 仍存在（结构） | 两套原子写、两套 fake kernel（`ROUTEPILOT_FAKE_KERNEL` vs `NEXUSLINK_FAKE_KERNEL`）、两份归属判定 | — | A6-07 |
| RP-069 | P3 | 仍存在 | `internal/elevate`/`geoip` 零测试；`api.go` 仅间接 | — | — |
| RP-070 | P3 | 仍存在 | `3471`/`3521`/`3523` 三处 `_ =` | — | A8-07 |
| RP-071 | P3 | 仍存在 | `App.tsx:207` `console.warn` | — | — |
| RP-072 | P3 | 仍存在 | 测试 `time.Sleep` 31 处；`lifecycle_test.go:60-71/449-474` | — | A8-08 |
| RP-073 | P3 | 仍存在 | `release.yml` 无 test/vet/signtool；`ci.yml` 无 realkernel | 关注度可升 P2 | `-tags realkernel` 实测 13.73s 全绿 |

---

## 3. 被推翻 / 需修正的 5 条（本轮新增判断）

### 3.1 RP-031：主论断不成立（C6 唯一一条实质误判）

C6 说「TUN 前置段崩溃后，启动时不校验注册表与 TUN 一致性，极端情况下双接管」。
复核：`retryTunProxyRestore`（`2656-2673`）先判 `prev.Saved && !tunOn`，再进 `restoreTunExternalProxyLocked`，后者在 `2576-2579` 因缺 `afterDisable` **明确拒绝还原**；而 `tunOn=true` 只在 `2436`（重启成功、注册表已 Disable）之后写入，所以任何崩溃点的 app-state 里 `TUN` 都是 false → **双接管不可达**。
**真实残余**：窗口 b 里 `clearTunSnapshot()` 会**永久丢弃**用户原始代理四字段，只留一条 bootErr；且该行为被 `c5_1_proxy_test.go:306-308` 当成期望固化。等级仍 P3，但描述必须改写。

### 3.2 RP-033：子论断自相矛盾

「panic 会终止进程」与「panic 后 restarting 永真会吞掉后续恢复」互斥。前者成立（`time.AfterFunc` 回调无 recover），后者不成立（进程已死）。删后半句即可。

### 3.3 RP-062：数字错误

C6 写「JS 79 函数」，实测 `grep -c "^export function"` = **76**，Go = 77，差集恰为 `IsShuttingDown`。结论（binding 漂移）正确。

### 3.4 RP-025：建议降级 P2 → P3

实测 `go test -race -tags repro ./...` 全绿（kernel 14.09s），当前**没有**被漏掉的竞态。这是"未来防线缺口"，与 RP-024 同性质。修复仍是一行。

### 3.5 RP-016：主论断不成立（栈溢出是假阳性），但同条存在真实 DoS

C6 判断「8MiB 深嵌套 YAML → `goroutine stack exceeds` → 进程不可恢复地死亡」。
A3 用独立进程实测：yaml.v3 的 decoder 有 `max depth of 10000` 硬上限，50 万层输入 **5ms 报错**，进程不崩；`deepCopy` 也不会被递归到爆栈（解析阶段就被拒）。
**但同一份输入另有真实风险**：`yaml.v3` 的唯一键检查（`decode.go:769-781`）是 O(n²)，实测 2 万/4 万/8 万/16 万键 = 0.74s/3.59s/26.2s/**95.9s**；8MiB 可达约 83 万键，外推 **40–90 分钟单核满载**，且 `Parse` 不接受 ctx、无法取消。若订阅同时带合法 `proxies`，解析成功后原文落盘 → **每次启动都再卡一次**（持久化 DoS）。
→ 条目保留，但根因从「递归深度」改为「唯一键二次复杂度 + 无 ctx 取消」，统一编号见 `FINAL-AUDIT.md` 的 P2 表。

---

## 4. 历史整改（C1~C5.1）核对

12 条声称全部在代码中成立：

| # | 声称 | 结论 | 守住它的测试 |
|---|---|---|---|
| 1 | 先恢复→回读校验→再删备份 | 成立（`1890→1894→1899`） | `TestT02`、`TestR1RestoreWriteFailuresKeepBackup` |
| 2 | 恢复失败必须上报并中止 Stop | 成立（`1891/1895/1500`） | `TestT02`、`TestR1BootRetriesPendingRestore` |
| 3 | TUN 回滚覆盖 PAC/Override/WinHTTP | 成立（`1778-1785`） | `TestT03`、`TestT04` |
| 4 | 异常退出靠 Pending 恢复 | 成立（`1879-1887`、`1295-1318`） | `TestT01`、`TestC5TunCrashBeforeCommitRestoresOnBoot` |
| 5 | 外部修改不得被覆盖 | 成立（`1915-1944`、`2140-2145`） | `TestT16`、`TestR1ExternalChangeAfterFailedRestore…` |
| 6 | Start/Stop/Restart 由 opMu 串行 | 成立（`manager.go:349/613/663`） | `TestConcurrentStartOnlyOneInstance` 等 |
| 7 | Job 失败必须上报并中止启动 | 成立，但**缺 Start 路径的直接断言** | `TestJobObjectAssignInvalidPID` |
| 8 | 订阅 SSRF 三重校验 | 成立 | `guard_test.go`、`redirect_test.go`、`TestReproT17` |
| 9 | 升级原子性（备份→tmp→重试→回滚） | 成立，但**摘要/大小/白名单零测试** | `TestInstallBinaryBackupAndRollback` 等 |
| 10 | 配置损坏保留原文件 | 成立（`config_files.go:31-99`） | `TestCorruptConfigIsPreservedAndReported` |
| 11 | 开 TUN 前快照先落盘 | 成立（`2266-2271`） | 在 `disableHook` 内读盘的用例 |
| 12 | C5.1 四条 P1 全 closed | 成立 | `TestC51*` 四条 |

**没有「文档说修了、代码里没修」的情况。** 这些修复的共性是：都覆盖了「正常路径 + 明确的失败路径」，但**都没覆盖「并发写者」与「用户可写目录」这两类边界** —— 这正是 C7 新问题的分布规律（见下节）。

---

## 5. C7 新问题与历史修复的关系（重要）

| C7 新问题 | 对应的历史修复 | 为什么没被守住 |
|---|---|---|
| P1-01（`.core_custom` + 用户可写目录 + 提权自启 = LPE） | C3 §4.2 升级原子性 | 历史修复只保证「替换过程不损坏」，从未讨论「谁有权替换」 |
| A2-02（Stop 后被刷新路径拉起） | C1-KERNEL §3.1 opMu 串行 | opMu 保证串行，**不保证意图**；历史测试全是"并发调 Start/Stop"，没有"Stop 后另一路径重启" |
| A2-04（普通写者击穿 TUN 落盘协议） | C1 §2.4 / C5 §1.3 Pending 协议 | 协议假设「只有 TUN 事务在写 app-state」，实际有 22 个写者 |
| A5-03（订阅新增监听面） | C3 §4.1 / C6 RP-015 | 清洗是黑名单，历史加固只补了当时已知的键 |
| A6-03（迁移半成品永不重试） | — | 迁移是 2026-11 改名时新增的，从未有测试 |
| A6-02（rename 被占用即失败） | C3/C4 原子写 | 单测在 Linux 语义下通过，Windows 的共享语义未覆盖 |

**结论**：历史修复不是"假的"，而是"单线程、单故障源"的修复。C7 的价值在于把**多写者、多身份（中等 vs 高完整性）、多平台语义（Windows 共享/ACL）**这三类边界补齐。

---

## 6. 待真机验证（无法在静态/普通权限下判定）

1. RP-001 的毫秒级崩溃窗口（需 hook + 真实注册表）
2. RP-006 WinHTTP 字节级一致性（需管理员 + `reg export`）
3. RP-015 / A5-03：订阅 provider / `external-doh-server` 是否真被内核采用（需靶机 + `netstat`）
4. RP-016 的**真实可利用形态**（8MiB 宽 mapping 是否必然 40–90 分钟）：A3 已用 16 万键实测 95.9s 并二次外推，8MiB 全量未跑满（避免长时间占机），需在隔离机上补一次端到端计时
5. RP-038：mihomo 端口冲突时退出还是顺延
6. A1-01：计划任务是否真的以 HighestAvailable 存在（本机 `schtasks` 被安全策略拦截，未能取证）
7. A1-07：TUN 被强杀后路由/网卡是否残留（需真机 `route print`）
