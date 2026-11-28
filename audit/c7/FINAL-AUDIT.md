# RoutePilot C7 · 统一审计报告（FINAL-AUDIT）

- 项目：RoutePilot（Go 1.26/1.27 + Wails v3.1.0，Windows 桌面代理客户端，内置 mihomo v1.19.33）
- 审计基线：`3f1ee3e0ca07bc3442d978207327fdc31e3d2d2c`（= `origin/main`，工作区干净）
- 与 C6 基线 `39ca02c` 的差异：**只有 8 个 `audit/*.md`，源码与测试零改动**
- 形式：8 个子 Agent 独立深度审查 + 主 Agent 独立复核（回读代码 / 实机取证 / 受控实测）
- 本阶段**未修改任何源码、测试、配置**；新增文件全部在 `audit/c7/`
- 日期：2026-11-29

---

## 1. 基线核对（主 Agent 实跑）

```
git fetch origin --prune        → 无新提交
git rev-parse HEAD              → 3f1ee3e0ca07bc3442d978207327fdc31e3d2d2c
git rev-parse origin/main       → 同
git status --short              → 空
git diff --stat 39ca02c..HEAD   → 8 files, +2973，全部 audit/*.md
git log --oneline -30           → 最近一次源码提交仍是 39ca02c（b899962 之前为 C1~C5 系列整改）
```

**关键推论**：本轮不存在"新代码引入的新缺陷"。C7 的 72 条全部是**此前从未被发现**的既有缺陷。这决定了整改优先级应依据"后果"而非"新旧"。

附加实机事实（本轮特有，C6 没有）：审计期间本机有一个运行实例（`RoutePilot.exe` PID 14932 / `mihomo.exe` PID 6548），因此拿到了真实监听面、真实 ACL、真实发布产物的取证（见 §6、§11）。

---

## 2. 八个 Agent 完成情况

| Agent | 主题 | 报告 | P0 | P1 | P2 | P3 | 合计 |
|---|---|---|---|---|---|---|---|
| 1 | Windows 系统级安全边界 | `agent-1.md`（366 行） | 0 | 2 | 5 | 5 | 12 |
| 2 | 并发 / 竞态 / 状态机 | `agent-2.md`（534 行） | 0 | 0 | 4 | 7 | 11 |
| 3 | 网络协议与 SSRF 深度复测 | `agent-3.md`（482 行） | 0 | 0 | 1 | 6 | 7 |
| 4 | 升级链路与供应链 | `agent-4.md`（481 行） | 0 | 1 | 1 | 7 | 9 |
| 5 | API / 前端 / 本地攻击面 | `agent-5.md`（434 行） | 0 | 0 | 3 | 5 | 8 |
| 6 | 数据一致性与崩溃恢复 | `agent-6.md`（333 行） | 0 | 0 | 4 | 5 | 9 |
| 7 | 性能 / 资源泄漏 / 长稳 | `agent-7.md`（483 行） | 0 | 0 | 3 | 11 | 14 |
| 8 | 测试有效性 / 历史回归 | `agent-8.md`（343 行） | 0 | 0 | 2 | 6 | 8 |
| **合计（原始）** | | | **0** | **3** | **23** | **52** | **78** |

8/8 全部完成；无 Agent 报告缺失、无 Agent 修改源码。

---

## 3. 去重与裁决

原始 78 条 → 裁决后 **72 条**。

| 合并/调整 | 涉及条目 | 裁决 |
|---|---|---|
| 同一根因合并 | A1-01 + A4-01 + A4-03 + A1-02 | 合并为 **C7-P1-01**（一个根因、三个向量） |
| 同一根因合并 | A5-02（0600 无效）+ A6-07（三份原子写 + 无目录 fsync） | 合并为一条 P3（降级：`%APPDATA%` 的 ACL 已隔离其他用户） |
| 与 C6 重合不计新增 | A2-04 = RP-011；A3-07 = RP-042；A7-14 = RP-058；A4-02 = RP-002（降级） | 不计数，见 `REGRESSION-REPORT.md` |
| C6 根因替换 | C6 RP-016（深嵌套栈溢出）→ A3-01（宽 mapping O(n²)） | RP-016 标记"需修正"，A3-01 计新增 |
| 降级 | A6-01（proxy.json 损坏后被覆盖）P2 → P3 | 损坏文件本身已不可用，边际损失只是"失去可人工恢复的副本" |
| 降级 | A5-02（0600 无效）P2 → P3 | 同用户进程本来就能读；真正风险是"以为设了权限"的错觉 |
| 维持 | A1-07（TUN 硬杀残留）P2 | 后果严重但依赖 mihomo/sing-tun 实际行为，标"待真机" |

**最终：P0 = 0，P1 = 1，P2 = 19，P3 = 52，真实新增缺陷 72 条。**

---

## 4. 与 C6 的关系

| 项 | 数量 |
|---|---|
| C6 问题仍原样成立 | 68 / 73 |
| 需修正（表述/论断/数字/等级） | 4（RP-025、RP-031、RP-033、RP-062） |
| 主论断不成立、但同条另有真实问题（根因替换） | 1（RP-016：栈溢出 → O(n²) CPU DoS） |
| C6 整条误报（无代码事实） | **0** |
| C6 仍开放的 P1 | 2（RP-001、RP-002） |

C6 中被本轮**推翻**的部分（详见 `REGRESSION-REPORT.md` §3）：

1. **RP-016**：8MiB 深嵌套 **不会**栈溢出（yaml.v3 `max_flow_level=10000`，50 万层 5ms 报错）。真实风险是**唯一键检查 O(n²)**（16 万键 95.9s，8MiB 外推 40–90 分钟单核）。
2. **RP-031**：TUN 前置崩溃**不会**造成"TUN + 系统代理双接管"（启动侧有 `prev.Saved && !tunOn` 校验，`2576-2579` 缺依据时明确拒绝）。真实残余是"无判定依据时静默丢弃用户原始四字段"。
3. **RP-033**：C6 的"panic 后 restarting 永真会吞掉后续恢复"与"panic 会终止进程"自相矛盾，后半句撤销。
4. **RP-062**：JS binding 函数是 76 个（C6 写 79），Go 77 个，差集仅 `IsShuttingDown`。
5. **C6 的一条"已排除"结论也错了**：C6 说"`Del("Authorization")` 会让 userinfo 订阅永远 401"；实测 Basic 头正常发出（由 `Transport` 从 `URL.User` 生成），真实问题反而是**相对重定向继承 userinfo 后被拒绝**（A3-02）。

---

## 5. P1（1 条）

### C7-P1-01 · 高完整性执行"用户可写目录里的二进制/DLL" —— 本地提权（LPE）

| 字段 | 内容 |
|---|---|
| 等级 / 置信度 | **P1 / 高**（代码 + 本机 ACL 已实证；计划任务存在性未取证） |
| 文件 | `service.go`（Boot/EnsureBinary 调用）、`internal/kernel/manager.go`（`EnsureBinary` 923-939、`EnsureAux` 326-342）、`internal/autostart/autostart_windows.go`（`taskXMLWithRunLevel` 296-345） |
| 函数 | `Manager.EnsureBinary` / `Manager.EnsureAux` / `CoreService.Boot` / `autostart.Set` |
| 代码位置 | `update.go:432-436`（`IsCustomCore` = 只看文件是否存在）；`update.go:923-939`（有标记 → 仅 `validatePE` → 直接采用）；`update.go:781-795`（`validatePE` 只查 MZ + e_lfanew + "PE\0\0"，**68 字节即可伪造**）；`manager.go:337-339`（`EnsureAux` 写失败只 `m.Logs.Add`）；`autostart:296`（`HighestAvailable`） |
| 代码事实 | 本机实测：`%APPDATA%\RoutePilot\bin` 的 ACL 为 `SYSTEM / Administrators / PC\wpc` 三者 **FullControl**，即**任何以当前用户身份运行的进程**都能写；目录里确实存在 `.core_custom`（25 字节）与 `mihomo.exe`（61,192,704 字节）；`Boot` → `mgr.Start` 以 `exec.Command(exe, "-d", dataDir, "-f", conf)` 启动它，`cmd.Dir = dataDir`，且该进程继承 GUI 的完整性级别（TUN 场景为**高**）。 |
| 三个向量 | **(a) `mihomo.exe` + `.core_custom`**：普通权限进程写一个 68 字节以上带 MZ/PE 头的任意 PE，再建空标记 → 下次以管理员启动（或登录时计划任务静默提权）即以高完整性执行。<br>**(b) `wintun.dll`**：普通权限进程把 `bin\wintun.dll`（或 `dataDir\wintun.dll`）替换成恶意 DLL 并以 `share=0` 独占持有 → `EnsureAux` 的哈希比对通过后不需要写，或写失败只记日志 → mihomo 从 exe 目录/工作目录加载该 DLL。<br>**(c) 便携版 exe**：若分发为便携 zip 且开启"管理员自启"，计划任务的 `<Command>` 指向用户可写目录里的 `RoutePilot.exe`，替换后登录即高完整性执行（安装版指向 `%PROGRAMFILES64%`，不受此向量影响）。 |
| 完整调用链 | `启动（用户双击/计划任务）` → `main.go` 单实例 → `svc.Boot()`（`service.go:608`）→ `loadAppState` → `mgr.EnsureBinary(embeddedKernel)`（`661`）→ `IsCustomCore(dataDir)`（`update.go:923`）→ `os.ReadFile(target)` + `validatePE`（`924-926`）→ `m.exePath = target` → `mgr.EnsureAux`（`666`）→ `mgr.Start`（`710`）→ `exec.Command(exe, …)`（`manager.go:386`） |
| 根因 | 把"内核"当作**数据**放在用户可写的 `%APPDATA%`，却在**高完整性**上下文里执行它；完整性判据是"看起来像 PE"（68 字节）而不是"哈希等于内置/官方"。同一根因派生两个落点（exe 与 DLL），所以合并为一条。 |
| 实际影响 | 中等完整性 → 高完整性，**无需 UAC 提示**（计划任务 `HighestAvailable` 在登录时静默提权；或用户下次开 TUN 时被动触发）。攻击者只需在当前用户上下文落两个文件，即可获得管理员权限并持久化。对"普通用户 + 管理员账户"的常见配置成立。 |
| 复现方法 | ①（普通权限）`copy calc.exe %APPDATA%\RoutePilot\bin\mihomo.exe`，`echo x > %APPDATA%\RoutePilot\bin\.core_custom`；② 注销重登（或手动以管理员启动）；③ 任务管理器看 mihomo.exe 的"以管理员身份"列 / 进程完整性级别。向量 (b)：用 `CreateFile(share=0)` 持有 `bin\wintun.dll` 后再启动，Process Monitor 过滤 `Load Image`。 |
| 修复建议 | ① **不要在高完整性上下文执行用户可写文件**：内核安装到 `%ProgramFiles%\RoutePilot\bin`（安装时由提权进程写入，ACL 只允许管理员写），或对 `%APPDATA%` 下的内核目录设置 `icacls` 拒绝当前用户写（需提权，且要考虑便携版）；② 自定义内核改为**强制哈希/签名校验**（把允许的摘要写进二进制或做 minisign 校验），删除 `.core_custom` 这个"信任开关"；③ `EnsureAux` 返回 error，管理员模式下写失败即 `failBoot`；④ 若必须放 `%APPDATA%`，至少把 `bin/` 目录 ACL 改为 `Users: read+execute`，仅 `SYSTEM/Administrators: full`，并在启动时校验 ACL 未被放宽。 |
| 测试建议 | 单测：构造"标记存在 + 伪造 PE"，断言 `EnsureBinary` 拒绝（当前会接受）；`EnsureAux` 写失败断言返回 error。真机：W7-01 / W7-02。 |
| 是否为历史遗留 | 是（`IsCustomCore` 的语义从引入起就是"存在即信任"）。C6 完全未覆盖（C6 只从"镜像投毒"角度看升级信任，没意识到标记文件是攻击者可自建的）。 |

---

## 6. P2（19 条）

> `✔` = 主 Agent 亲自回读代码或实机确认；其余为抽检行号后采信。

| 编号 | Agent | 位置 | 问题 | 实际影响 | 修复要点 | 置信度 |
|---|---|---|---|---|---|---|
| C7-P2-01 | A1-03 | `autostart_windows.go:259-277` | 计划任务 XML 先写 `%TEMP%\routepilot-task-*.xml`，再交给（已提权的）`schtasks /XML` 读取 | 同用户中等完整性进程可在"写完→被读"之间替换 XML → 创建任意高权限任务（本地提权原语，需赢得竞态，oplock 可稳定化） | 改为管道/内存（`schtasks /Create /XML -` 不支持，则用 COM `ITaskService` 直接注册），或创建后以 `share=0` 独占并校验 | 高 |
| C7-P2-02 | A1-04 | `service.go:1989-2011`；`sysproxy_windows.go:245-264` | WinHTTP 还原**无归属校验**，直接用陈旧备份覆盖当前 HKLM 设置 | 第三方软件或组策略在此期间改过 WinHTTP → 被悄悄改回旧值；企业环境会与 GPO 打架 | 还原前比对当前值与"我方写入值"，不一致则放弃并提示 | 高 |
| C7-P2-03 | A1-05 | `main.go:69` | 单实例锁用 `Local\`（按会话） | 快速用户切换 / 双 RDP 会话下同一用户可起两个实例，同写 `%APPDATA%` → 配置互相覆盖 | 改 `Global\` 并处理 ACL；或数据目录级文件锁 | 高 |
| C7-P2-04 | A1-06 | `routepilot-installer.nsi`、`autostart:285`、`sysproxy` | 卸载不清理机器级状态：计划任务、`HKCU\...\Run`、HKLM WinHTTP、HKCU 代理四字段 | 用户在"代理开启"状态卸载 → 机器留着指向死端口的代理，表现为卸载后断网 | 卸载脚本先调用程序做一次还原（或独立小工具），再删任务/键 | 高 |
| C7-P2-05 | A1-07 | `manager.go:636`（`Process.Kill`）；`gen.go:337-353` | 停内核/TUN 一律 `TerminateProcess`，mihomo 无机会撤销 `auto-route` 路由与 wintun 适配器 | 强杀后可能残留默认路由指向已消失的网卡 → 全机流量黑洞，直到重启 | 先走 mihomo 受控关闭（API/信号），超时再 Kill；启动时校验并清理残留路由 | 中（**待真机**） |
| C7-P2-06 | A2-01 | `service.go:2361-2362,2432-2446` ✔ | `if s.kernelRunning() { restart() }` **无 else**，随后无条件提交 `tunOn=true` | 准备段与重启段之间内核消失（用户点停止/崩溃）→ 无内核、系统代理已关、`tunOn=true`：UI 谎报 TUN 已开、代理开关被"TUN 已开启"拒绝 → 用户实际断网且无法自救 | 把"重启"变成事务步骤，失败即回滚注册表并返回错误；提交前复核 `State==running` | 高 |
| C7-P2-07 | A2-02 | `4248/4400/4636/4689/2806/5803/5942`；`1525-1553` | 7 处"`IsRunning()` → `RestartKernel()`"没有"用户意图"判据 | 用户点"停止"后，正在进行的订阅刷新（90s 窗口）/自动更新（60s）会把内核重新拉起，并把 `pauseWatchdog` 重新 `Resume` | 引入 `intentEpoch`；或 stopped 状态下"只落盘不重启" | 高 |
| C7-P2-08 | A2-03 | `service.go:1235,1238`；`1032/4809` | `afterStart` 尾段 `selectProcessTargets`/`restoreSelections` 无 `generationCurrent`、用 `Background()` ctx | Stop/退出被拖住（每组 ≤5s，最多 15s）；迟到的组选择覆盖用户刚点的节点，磁盘与内核不一致 | 传入 `gen, ctx` 并在每次 `Select` 前校验；末次赢 | 高 |
| C7-P2-09 | A3-01 | `fetch.go:367-377`；yaml.v3 `decode.go:769-781` | yaml.v3 唯一键检查是 **O(n²)**，而 `Parse` 无 ctx/无规模上限 | 一个 8MiB、约 83 万键的订阅可占满单核 **40–90 分钟**（16 万键实测 95.9s）；若同时含合法 `proxies` 则原文落盘 → **每次启动重复卡死**（可持久化 DoS），期间 UI 无法操作、`Quitting()` 也中断不了 | 用 `yaml.Node` 先做结构预算（单 mapping 键数/总节点/深度），超限拒绝；`Parse` 接 ctx | 高（实测） |
| C7-P2-10 | A5-01 | mihomo `external-controller`（127.0.0.1:19090） | 控制器对任意 `Origin` 返回 `Access-Control-Allow-Origin: *`，预检放行 `PUT` ✔（本机 `curl` 实测） | 任意网页可跨源读写控制器——只要拿到 secret。secret 每次启动随机（32B hex，不可猜），但同用户进程可从 `config.yaml` 读到 | 无需改代码即可缓解（每启动轮换已存在）；建议把 `config.yaml` 移出可读范围或缩短 secret 生命周期；上游若支持 `external-controller-cors` 可显式收紧 | 高（行为实测）/中（利用前提） |
| C7-P2-11 | A5-03 | `gen.go:156-174` | 订阅清洗黑名单漏了 `external-controller-tls` / `external-doh-server` / `external-controller-unix` / `external-controller-pipe`（mihomo 二进制中已确认这些 tag 存在） | 订阅可让内核绑定 **0.0.0.0** 的新监听（DoH/控制器），绕过"只监听回环"的设计；LAN 内可达且 UI 无提示 | 清洗改白名单；至少补齐上述键 + `tls` + `geox-url` | 中高（键存在已实测；`bind-address` 是否约束它们需上游确认） |
| C7-P2-12 | A6-02 | `service.go:2041`、`gen.go:426`、`update.go:849` | 三份原子写都用 `os.Rename` 覆盖；Windows 上目标被任何不带 `FILE_SHARE_DELETE` 的句柄打开时 `Rename` 必失败（本机实测 `Access is denied`） | 杀软/备份/编辑器持有 `app-state.json` 时，`saveAppState` 只写 `debug.log` → 收藏、窗口位置、**TUN/WinHTTP 快照**静默丢失 | 合并三份实现；失败按 50/100/200ms 重试；失败必须上报 UI | 高（实测） |
| C7-P2-13 | A6-03 | `service.go:482-486,512-518` | 数据目录迁移用"目录存在"当完成标记；`copyDirAll` 中途崩溃时新目录已存在 | 下次启动直接 return → 旧目录（含完整订阅/规则/状态）**永不再迁移**，用户看到"配置全没了"，且无任何提示 | 先复制到 `RoutePilot.tmp-<ts>` 再整体 rename；或写 `.migrated` 标记，缺失则补齐 | 高 |
| C7-P2-14 | A6-04 | `service.go:4328-4405`、`4275-4300` | `removeSubscription` 与 `SetSubInsecure` 并发时，`saveSubs` 用旧快照覆盖 → 已删订阅"复活"；启动再靠 `subscription.yaml` 兜底解析出别的订阅 | 删除失效、订阅内容错配（隐私/计费风险） | 两处共用 `subsMu` 的读-改-写；`saveSubs` 前重新取快照 | 中 |
| C7-P2-15 | A7-01 | `service.go:1405-1421` ✔ | `cachedVersion` 持 `verMu` 做 2s 网络 I/O；失败不写"失败缓存" | 内核"活着但 API 半死"时，每 1.2s 的 `Status()` 都穿透并发起新请求 → 队列深度 ~3、界面每 2–3s 卡一次；24h 约 7.2 万次无效请求 | 失败也记退避时间；HTTP 调用移出锁 | 高 |
| C7-P2-16 | A7-02 | `service.go:2826-2860,4905` | `delayHistory` 以节点名为 key，**桶数量无上限、订阅切换不清理** | 每换一次订阅就多一整套节点桶（≈2.2KB/节点名），`NodeDelayHistory()` 每次全量深拷贝 → 内存与 IPC 单调增长 | 订阅变更后按当前节点集裁剪；加总桶数上限 | 高 |
| C7-P2-17 | A7-03 | `service.go:3824-3844,3909` | 流量历史每分钟**整份重写** 383KB 并 `fsync`；`TrafficHistory()` 返回 7 天而前端只用 24h | 551MB/天写放大（16.5GB/月）、1,440 次 fsync/天；每分钟 383KB IPC | append-only 或降低落盘频率；查询裁到 24h | 高 |
| C7-P2-18 | A8-01 | `c1_proxy_test.go:18-19,44,126-129` | `failEnable`/`failDisable` **从未被置 true**；`winHTTPCalls` 只增不读 | `setSystemProxyLocked` 的三条回滚分支与 `takeOverWinHTTP` 的四个错误分支**零断言** → RP-006/RP-029 长期不可见 | 补两条失败注入用例 | 高 |
| C7-P2-19 | A8-02 | `service.go:5404-5435`/`5283` | `app-state` 字段级往返零覆盖（`WinHTTPBackup`/`WinHTTPPending` 在测试中 0 命中） | 漏写一个字段（直接决定"重启后能不能上网"）全套 263 个测试仍全绿 | 一条表驱动 round-trip（≈30 行） | 高 |

---

## 7. P3（52 条）

> 按模块归类；每条都能落到具体行号，详细证据见对应 `agent-*.md`。这里的"位置"只给关键一处。

| 编号 | Agent | 位置 | 问题（一句话） |
|---|---|---|---|
| C7-P3-01 | A1-08 | `sysproxy:269`、`autostart:116/277` | `netsh`/`schtasks` 走 PATH 搜索；CWD 有同名 exe 时 Go 返回 `ErrDot`（静默失败），`execerrdot=0` 时可劫持 |
| C7-P3-02 | A1-09 | `service.go:1725-1727` | 非管理员 + 遗留 `winHTTPPending` 时"关闭系统代理"必然报错（HKCU 已成功），UI 报失败、托盘勾选回弹 |
| C7-P3-03 | A1-10 | `proxyStillOurs:1915-1925` | 归属判定只看地址：地址相同但 Override/PAC 变了 → 旧四字段覆盖第三方新配置 |
| C7-P3-04 | A1-11 | `autostart:170-210` | 自启权限只能升不能降；`queryTask` 失败即显示"已开启" |
| C7-P3-05 | A1-12 | `main.go:100-141` | 互斥体名可被同会话进程抢占（DoS）；`RelaunchElevated` 400ms 退出与 4.5s 重试存在竞争 |
| C7-P3-06 | A2-05 | `service.go:2770-2779` | `ImportConfig` 绕过 `rulesMu`/`subsMu` 整表提交，与规则/订阅写入互相覆盖 |
| C7-P3-07 | A2-06 | `service.go:659,1320,3560` | `s.app/geoDB/mgr/api` 无锁赋值，与 boot 期后台 goroutine 无 happens-before（形式竞态） |
| C7-P3-08 | A2-07 | `manager.go:577-597` | `waitProcess` panic 若落在两个 `close` 之间，`awaitReady` 的 `<-r.done` 无界等待并长期持 `opMu` |
| C7-P3-09 | A2-08 | `procid/tracker.go:186,139` | `Tracker` 持锁做全系统进程枚举/`OpenProcess`/文件查询，1.2s 轮询互相排队 |
| C7-P3-10 | A2-09 | `service.go:1327-1366` | `Shutdown` 只等 `afterWG`，不等自动更新/采样/健康检查三个周期 goroutine → 可在 `mgr.Close()` 后继续写盘 |
| C7-P3-11 | A2-10 | `service.go:1199-1220` | `afterStart` 晚到的 `setSystemProxyForGeneration(true)` 可能撤销用户刚做的"关闭代理" |
| C7-P3-12 | A2-11 | `service.go:1406`、`connMu`、`opMu` | 生命周期路径上的"有限阻塞放大器"：`verMu` 2s、`connMu` 3s、`opMu` ≤15s 都在 `lifeMu` 之下等待 |
| C7-P3-13 | A3-02 | `guard.go:244-247`、`fetch.go:105` | `user:pass@` 订阅遇**相对重定向**会继承 userinfo 被拒 → 这类订阅永远失败，错误信息不可理解（C6 的 401 结论被推翻） |
| C7-P3-14 | A3-03 | `api.go:60-71` | 内核 API 响应 `io.ReadAll` 无上限；端口被抢占时把 `Bearer <secret>` 明文发给抢占者 |
| C7-P3-15 | A3-04 | `fetch.go:273-329`、`gen.go:131-148` | 8MiB 响应在解析层放大 ~32 倍常驻内存，`deepCopy` 再翻一倍（与 A7 的内存基线叠加） |
| C7-P3-16 | A3-05 | `guard.go:178-208` | 注释称"每跳重新解析域名"，实际同源重定向复用连接、不重新 resolve（安全上无影响，注释与实现不一致） |
| C7-P3-17 | A3-06 | `update.go:890-908,464-477` | `extractMihomo` 200MB 全量驻留内存；`validateDownloadURL` 不限端口、允许 userinfo |
| C7-P3-18 | A3-07 | `guard.go:64-78` | IPv4-compatible / 6to4 / Teredo 仍未拦（`::7f00:1`、`2002:7f00:1::`）；本机因 TUN 接管无法证明可达（=C6 RP-042） |
| C7-P3-19 | A4-04 | `update.go:989-1005` | 升级临时文件清理矩阵不完整：`dataDir` 下的 `..core-upgrade.json.tmp-*`、`.app-state.json.tmp-*` 永不清理（本机存在 11-11 的孤儿） |
| C7-P3-20 | A4-05 | `release.yml` | tag 直发不跑测试、无签名；tag 名插值进 shell（需 write 权限才可利用） |
| C7-P3-21 | A4-06 | `.github/workflows/*.yml` | 6 处 `uses:` 全部 tag 固定而非 SHA；`npm ci` 会执行 PR 修改的 lockfile 里的 postinstall；`setup-go cache: true` |
| C7-P3-22 | A4-07 | `go.mod`、`ci.yml` | 工具链不固定（`go 1.26.0` / CI 1.26 / 本机 1.27.3），`GOTOOLCHAIN=auto` 会自行下载；`go run …goversioninfo@v1.7.0` 不进 `go.sum` |
| C7-P3-23 | A4-08 | `gen-resources.py` | geo 数据哈希策略为 `warn`，内容不强制校验 |
| C7-P3-24 | A4-09 | `service.go:3407-3420` | 版本门禁在内核未运行时整体失效；自定义内核可上报任意版本号反向利用 |
| C7-P3-25 | A5-02/A6-07 | `service.go:2041`、`gen.go:418`、`procgen:314` | `0600/0644` 在 Windows 上是空操作；三份原子写实现重复且都缺父目录 fsync |
| C7-P3-26 | A5-04 | `service.go:5365`、`kernel.log` | 内核日志全量持久化访问域名（最多 8MB），"清空日志"只清内存 |
| C7-P3-27 | A5-05 | `127.0.0.1:17890` | 混合端口是免认证转发代理（本机进程可借出口）；**浏览器不能利用（已实测：origin-form 400）** |
| C7-P3-28 | A5-06 | `service.go:595-606`、`manager.go:732-743` | 端口"先探测后绑定"TOCTOU；启动校验可被同机进程冒充 |
| C7-P3-29 | A5-07 | `frontend/index.html` | 无任何 CSP，`noCacheHTML` 不注入安全头；与 DevTools 常开（RP-017）叠加无纵深 |
| C7-P3-30 | A5-08 | `CopySubscriptionURL` | 含 token 的订阅 URL 写入系统剪贴板（剪贴板历史/跨进程可读） |
| C7-P3-31 | A6-01 | `service.go:2013-2034` | `proxy.json` 损坏不保留副本，下一次接管静默覆盖（降级：损坏文件本已不可用） |
| C7-P3-32 | A6-05 | `procgen.go` | `current.json.prev` 的"先删后拷"窗口；`.next`/`.tmp-*` 残留永不清理 |
| C7-P3-33 | A6-06 | `service.go:5252-5280`、`procgen` | 连续两次纯 direct/proxy 规则变更后，`config.yaml` 引用的 generation 已被删除（悬空引用） |
| C7-P3-34 | A6-08 | `update.go:692-700` | 替换成功但 `markCustom` 前崩溃 → 下次启动静默退回内置，用户以为"升级又被还原" |
| C7-P3-35 | A6-09 | `service.go:1670`、`1248-1278` | 错误文案要求"先重试恢复"，但**没有任何"重试恢复"入口** |
| C7-P3-36 | A7-04 | `service.go:5363-5375` | `dbg()` 每行一次 open/stat/write/close，实测 1.27ms/行；2MB 截断与并发写有竞态 |
| C7-P3-37 | A7-05 | `service.go:4698-4722` | `/proxies` + `/providers/proxies` 每 3s 双份全量拉取，payload 随节点数×组成员数增长 |
| C7-P3-38 | A7-06 | `manager.go` 日志泵 | 内核日志滚动两处"失败/无换行即无上限"的边界 |
| C7-P3-39 | A7-07 | `manager.go:571-597` | `waitProcess` 永久阻塞时 goroutine + stdout 管道 + 日志句柄 + `m.run` 全部卡住 |
| C7-P3-40 | A7-08 | `service.go:710-720` | Boot 早期失败后四个周期任务零注册（反向确认：不会注册两次） |
| C7-P3-41 | A7-09 | `service.go:3584-3665` | 内核停止后 `Connections`/`Traffic` 仍每 1.2s 打已死端口（每次等到超时） |
| C7-P3-42 | A7-10 | `update.go:506-561` | 内核包下载全量进内存（zip 22MB + exe 30MB + 写盘副本），峰值 ~110MB |
| C7-P3-43 | A7-11 | `service.go:3989-3995` | `OpenDataDir` 用 `exec.Command(...).Start()` 不 `Wait` → 每次泄漏一个进程句柄 |
| C7-P3-44 | A7-12 | `service.go:3868-3912` | 流量采样"补空样本"循环随系统休眠时长线性增长（休眠 8h → 480 次空转写入） |
| C7-P3-45 | A7-13 | `service.go:3809-3821` | `loadHistory` 把任意大小的 JSON 全量解进内存，无上限 |
| C7-P3-46 | A8-03 | `c5_1_proxy_test.go` 等 | 按"第 N 次写盘"注入故障，实现微调即失准（脆弱测试） |
| C7-P3-47 | A8-04 | `c3_persist_test.go:32-55` | 唯一一条"原子写"测试只验证"无残留临时文件"，不验证崩溃中途的旧文件完好 |
| C7-P3-48 | A8-05 | `gen_test.go` | 把"待修行为"固化为期望：`TestBuildMergesRuleProviders` 断言订阅 provider 被保留（正是 RP-015 的根因） |
| C7-P3-49 | A8-06 | `repro_persist_test.go:43` 等 | repro 用例用 `t.Logf("FAIL: …")` 表达结论，与 `--- PASS` 冲突（已实跑证实） |
| C7-P3-50 | A8-07 | `ci.yml` | `realkernel` 集成测试能跑、13.73s、单条 0.23s，但 CI 永不执行 |
| C7-P3-51 | A8-08 | `T01-T18-REPRODUCTION.md` | 测试编号与语义脱节（T10/T11/T18 已不测当年那个问题），文档不再是事实来源 |
| C7-P3-52 | A8 补充 | `lifecycle_test.go:498`（`TestJobObjectAssignInvalidPID`） | "Start 因 Job 分配失败而中止"这条路径**没有直接断言**（测试只验证 `job.assign` 本身失败），与 A8-01 同属"注入点存在但没接线" |

---

## 8. 最危险的 10 个

| # | 编号 | 一句话 | 为什么排前面 |
|---|---|---|---|
| 1 | **C7-P1-01** | 高完整性执行 `%APPDATA%` 里的 exe/DLL | 唯一能从中完整性跨到高完整性的路径；三个向量、无需 UAC |
| 2 | **C6 RP-001**（仍开放） | 接管先改注册表后落盘，崩溃丢还原依据 | 唯一能造成"开机断网 + 原配置永久丢失" |
| 3 | **C7-P2-11** | 订阅可让内核绑 `0.0.0.0` 新监听 | 直接推翻"只监听回环"的设计承诺；绕过所有应用侧 SSRF 防线 |
| 4 | **C7-P2-06** | `setTUN` 在内核消失时仍提交 `tunOn=true` | 终态"无内核 + 系统代理关闭 + UI 说 TUN 已开"，用户无法自救 |
| 5 | **C7-P2-09** | 8MiB 订阅 → 单核 40–90 分钟且可持久化 | 攻击成本极低、恢复需手工删文件 |
| 6 | **C7-P2-04** | 卸载残留代理/任务/WinHTTP | 卸载后整机断网，且用户不会想到是"已卸载的软件" |
| 7 | **C7-P2-02** | WinHTTP 还原覆盖外部/GPO 设置 | 企业环境静默失效，排障成本极高 |
| 8 | **C7-P2-13** | 迁移半成品 → 配置"消失"且永不重试 | 数据仍在但用户看不到，容易误判为"数据丢了" |
| 9 | **C7-P2-07** | 用户 Stop 后被订阅刷新拉起 | 直接违背用户意图，且会重新打开看门狗 |
| 10 | **C7-P2-12** | rename 被占用即失败 → 状态静默丢失 | 在装杀软/备份的机器上是常态，且丢的是恢复依据 |

---

## 9. 发布阻断项（建议）

**当前版本不具备发布条件。** 阻断项 5 个（3 个 C7 新增 + 2 个 C6 遗留）：

1. **C7-P1-01**（LPE）——必须封堵；否则"安装即给本地攻击者留后门"。
2. **C7-P2-11**（订阅新增监听）——一行黑名单改动即可，成本极低、收益极高。
3. **C7-P2-06**（TUN 假提交）——影响"能不能上网"，且修复面小（一个 if 的 else 分支）。
4. **C6 RP-001**（接管顺序）——仍未修。
5. **C6 RP-002**（升级信任根）——仍未修（已降 P2，但发版前至少应删除镜像 JSON 入口）。

---

## 10. 整改建议（供第二阶段分派）

### 10.1 修复顺序与文件范围

| 批次 | 内容 | 文件 | 冲突风险 |
|---|---|---|---|
| **B0 安全阻断** | C7-P1-01（内核/ DLL 信任根）、C7-P2-11（清洗白名单） | `internal/kernel/manager.go`、`internal/kernel/update.go`、`internal/configgen/gen.go`、`internal/autostart/*`、`service.go`（Boot） | 中：`gen.go` 与 A3 的 provider 校验同文件 |
| **B1 事务正确性** | C7-P2-06（TUN 提交）、C6 RP-001（接管顺序）、C7-P2-02（WinHTTP 归属）、C7-P2-04（卸载清理） | `service.go`、`internal/sysproxy/*`、`routepilot-installer.nsi` | **高**：`service.go` 需独占 |
| **B2 持久化** | C7-P2-12（rename 重试）、C7-P2-13（迁移）、C7-P2-14（subs 并发）、C6 RP-011（stateSaveMu） | `service.go`、`config_files.go`、`procgen.go` | 高：与 B1 同文件，必须串行 |
| **B3 生命周期** | C7-P2-07（意图代际）、C7-P2-08（afterStart 尾段）、C6 RP-008 | `service.go`、`internal/kernel/watchdog.go` | 高 |
| **B4 网络** | C7-P2-09（yaml 结构预算）、C7-P3-13（userinfo 重定向）、C7-P3-14（API 响应上限） | `internal/subscription/*`、`internal/kernel/api.go` | 低 |
| **B5 性能** | C7-P2-15/16/17 | `service.go`（三处热点函数） | 中 |
| **B6 测试/CI** | C7-P2-18/19、C6 RP-024/025/027 | 测试文件、`ci.yml`、`.golangci.yml` | 低（只动测试与 workflow） |

### 10.2 是否需要迁移

| 变更 | 需要迁移？ | 说明 |
|---|---|---|
| 内核目录迁到 `%ProgramFiles%` 或收紧 ACL | **是（安装器级）** | 需在升级时移动已有 `bin/`，并处理"旧目录仍可写"的降级窗口；便携版需单独策略 |
| 流量历史改 append-only | **是（数据格式）** | 需兼容旧 JSON 数组，首次启动转换并保留 `.bak` |
| `app-state` 加 `Revision` | 否（加字段） | 旧文件缺字段即 0，兼容 |
| `subs.json` 加 `Readonly` 闸门 | 否（加字段） | 同上 |
| `proxy.json` 改 `readConfigJSON` | 否 | 仅读取路径变更；损坏文件改名保留 |
| 计划任务 XML 改 COM 注册 | 否 | 任务名不变，覆盖创建即可 |
| `intentEpoch` | 否 | 纯内存 |

**无需数据库迁移**（全部是文件级存储）。

---

## 11. Windows 真机验证缺口

完整矩阵见 `WINDOWS-TEST-MATRIX.md`（35 项）。本轮**未执行**、必须真机补的 9 类：

1. 提权链（W7-01/02/03/04）：伪造 `.core_custom`、占用 `wintun.dll`、替换便携版 exe、XML TOCTOU
2. 计划任务实际状态（`schtasks` 被本机安全策略拦截，未能取证 HighestAvailable 是否真的生效）
3. 多会话双实例（W7-05）
4. 卸载残留（W7-06）
5. TUN 强杀后的路由/网卡残留（W7-11）
6. WinHTTP 字节级还原与外部修改判定（W7-08）
7. 订阅注入新监听键后 `netstat` 是否真的多出端口（W7-17）
8. 数据目录迁移中途崩溃（W7-22）
9. 24h 加速长稳（W7-27~30）

已实测（普通权限、只读）：监听面 4 个回环端口 + TUN 内部 2 个；控制器 `ACAO: *`；混合端口 origin-form 400；`%APPDATA%\RoutePilot\bin` ACL 为当前用户 FullControl；`.core_custom` 存在；`dist-release/RoutePilot.exe` **无** `-tags=production`（`go version -m` 实测）。

---

## 12. 待验证（不算缺陷，但影响定级）

| 项 | 关联 | 需要什么 |
|---|---|---|
| 计划任务是否真以 HighestAvailable 存在 | C7-P1-01 | 管理员 + `schtasks /query /xml`（本机被拦） |
| mihomo 是否真的请求订阅里的 provider URL | C6 RP-015 | 本地 `httptest` + 真内核 |
| `external-doh-server`/`external-controller-tls` 是否不受 `bind-address` 约束 | C7-P2-11 | 真机 `netstat` |
| TUN 强杀后路由/网卡是否残留 | C7-P2-05 | 管理员 + `route print` |
| 8MiB 宽 mapping 是否真的 40–90 分钟 | C7-P2-09 | 隔离机端到端计时（当前 16 万键 95.9s 实测 + 二次外推） |
| `::7f00:1` / 6to4 是否可达回环 | C7-P3-18 | 关闭 TUN 的真机 |
| 两处 `App.tsx` 轮询在隐藏时的实际频率 | C6 RP-058 | GUI + DevTools |

---

## 13. 交付物

```
audit/c7/
  agent-1.md                系统级安全边界（366 行）
  agent-2.md                并发/竞态/状态机（534 行，含锁序图与无环证明）
  agent-3.md                网络协议与 SSRF 深度复测（含 12 组实测探针）
  agent-4.md                升级链路与供应链（481 行，含升级崩溃点矩阵）
  agent-5.md                API/前端/本地攻击面（含本机监听面实测）
  agent-6.md                数据一致性与崩溃恢复（含全量崩溃点矩阵）
  agent-7.md                性能/资源泄漏/长稳（含 24h 加速方案与微基准）
  agent-8.md                测试有效性/历史回归（73 行回归表 + 15 例抽检）
  FINAL-AUDIT.md            本文件
  REGRESSION-REPORT.md      C6 73 条逐条回归 + 4 条修正 + 历史整改核对
  WINDOWS-TEST-MATRIX.md    35 项真机矩阵
```

---

## 14. 一句话结论

**C6 修得不错，但修的都是"单线程、单故障源"的路径。C7 把三条此前从未被审视的边界——「谁有权替换要执行的文件」「订阅内容能指挥内核开什么监听」「多个普通写者能否击穿你精心设计的落盘协议」——全部打开了，其中最重的是一条从中完整性到高完整性的本地提权链。当前版本不建议发布。**
