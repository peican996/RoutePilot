# RoutePilot C7 审计 · Agent 1：Windows 系统级安全边界（只读）

- 审计基线：`3f1ee3e0ca07bc3442d978207327fdc31e3d2d2c`（`git status` 干净）
- 与 C6 基线的差异：`git diff --stat 39ca02c..HEAD` = **仅 8 个 `audit/*.md`**，源码零变化。本报告不复述 C6，只做三件事：(a) 用代码复核 C6 的系统级结论；(b) 补 C6 完全没看的机器级面（ACL / 计划任务 / 卸载残留 / 多会话 / CWD-PATH）；(c) 纠正 C6 的个别推断。
- 只读：未修改任何源码/测试/配置，未做 git 写操作，未发外网请求。唯一写入：本文件。
- 未跑测试（主控已全绿）；使用 `Read`/`grep`/`go env`（读 Go 标准库源码以确认 `exec.LookPath` 的 Windows 行为）。

---

## 0. 结论摘要

| 等级 | 数量 | 编号 |
|---|---|---|
| P0 | 0 | — |
| P1 | 2 | A1-01、A1-02 |
| P2 | 5 | A1-03 ~ A1-07 |
| P3 | 5 | A1-08 ~ A1-12 |

一句话：**注册表事务层（接管/还原/Pending）经过 C6 之后已经没有新的高危缺口；本轮的高危结论整体从"配置正确性"移到了"以管理员身份执行谁"**——程序会把 `%APPDATA%`（同用户任意中等完整性进程可写）里的 `mihomo.exe` 以管理员身份 `CreateProcess`，并且会把"最高权限、每次登录静默提权"的计划任务指向可能位于用户可写目录的 exe。C6 对前者只从"升级信任根"角度讨论过，完全没意识到 `.core_custom` 是一个**攻击者可自建的文件**；对后者（安装器/计划任务/卸载）明确列为未审（`agent-5.md:497`）。

---

## 1. 八个必答问题（直接回答）

| # | 问题 | 结论 | 代码依据 |
|---|---|---|---|
| Q1 | 会不会误改用户原有系统设置？ | **会改 8 类机器级状态**，全部有恢复点，但 3 类没有卸载兜底（计划任务、HKCU Run、HKLM WinHTTP）。全表见 §2。恢复失败时唯一兜底是 `proxy.json` / `app-state.json` 的 Pending 重试，**进程被杀且不再启动则无任何兜底**。 | §2 总表 |
| Q2 | 会不会把 A 软件的配置恢复成 B 软件的？ | **地址不同 → 会让步**（`proxyStillOurs` 返回 false → `relinquishProxyLocked` 不写注册表）。**但地址相同、其余字段变了 → 会用陈旧四字段覆盖对方的新配置**（A1-10，C6 只讨论了"地址变了"这一种）。**WinHTTP 侧完全没有归属判定**，无条件写回旧二进制（A1-04，C6 未覆盖）。 | `service.go:1871-1875`、`1915-1925`、`1989-2011` |
| Q3 | `s.admin()` 与真实操作之间有 TOCTOU 吗？ | **没有缓存，也没有"UAC 被撤销"这回事**：`admin()` 每次实时调 `IsElevated()`（`GetCurrentProcessToken().IsMember(Administrators)`），进程令牌在生命周期内不可变，过滤令牌下该组是 deny-only → 返回值恒为 false，不会"中途变 true/false"。真正的窗口是另一个：`admin()==true` 但 HKLM 写入仍可能因策略/ACL 失败，此时错误只进 `dbg`（RP-006）。 | `service.go:358-363`、`internal/elevate/elevate_windows.go:22-43` |
| Q4 | 三个注册表事务的"第 N 步失败"回滚覆盖度？ | `Enable`（3 写 + notify）与 `applyProxySnapshot`（4 写）**字段覆盖完整、顺序正确**（Enable 最后写 `ProxyEnable`），回滚由 `applyProxySnapshot(bk)` 兜底；缺口是**回滚自身的错误被 `_ =` 丢弃**（RP-029）。`takeOverWinHTTP`（HKLM）**没有任何回滚**：`netsh` 失败即放弃，且可能已被 netsh 部分改写（A1-04 相邻，静态推断）。`AutoConfigURL` 删除失败会触发整体回滚，是正确的。 | `sysproxy_windows.go:46-64`、`service.go:1768-1794`、`1689-1710`、`1965-1979` |
| Q5 | 退出后是否残留系统级配置？ | **残留 4 项**：① 计划任务（卸载不删，见 A1-06）；② HKCU Run 项（卸载不删）；③ HKLM `WinHttpSettings`（非管理员退出无法还原，卸载器也不管）；④ **TUN 的 wintun 适配器/路由/DNS**（进程被 `TerminateProcess` 杀掉，mihomo 无机会撤销，A1-07）。不残留：监听端口（随进程释放）、Job 句柄、互斥体、47914 端口。 | §2、A1-06、A1-07 |
| Q6 | 会不会误杀其他进程？ | **不会**。全仓仅有 3 处 kill，全部是 `exec.Cmd.Process.Kill()`（`manager.go:407/538/636`），即 CreateProcess 时拿到的**本进程句柄**，与 PID 复用无关；无 `taskkill`/按镜像名枚举/`TerminateProcess` 直调。`CloseConnection` 走 mihomo HTTP `DELETE /connections/{id}`，**只断连接不杀进程**。Job 只 `assign` 本 Manager 自己启动的 PID。唯一理论窗口是 `assign(pid)` 内部的 `OpenProcess(pid)`（A1 已排除，见 §4）。 | `job_windows.go:84-96`、`manager.go:406`、`api.go:230-236` |
| Q7 | 有没有提权/权限混淆？ | **有，两条 P1**：(a) `.core_custom` 标记 + 用户可写的 `bin/mihomo.exe` → 管理员代码执行（A1-01）；(b) 计划任务 `HighestAvailable` 指向便携版路径（A1-02）；(c) 计划任务 XML 经 `%TEMP%` 传给提权 `schtasks` 的 TOCTOU（A1-03）。**`RelaunchElevated` 的参数拼接不可注入**（`ShellExecuteW` 不传参数，只传 `os.Executable()`）；**单实例锁同名同会话**（`Local\` 按会话、不按完整性级别隔离）→ 提权实例与普通实例不会各起一个，但跨会话/跨用户会（A1-05）。 | 见各条 |
| Q8 | 服务与 GUI 之间有认证问题吗？ | **没有 Windows 服务**（全仓 0 命中 `x/sys/windows/svc`/`CreateService`/`OpenSCManager`）。全部逻辑在 GUI 进程内，服务/更新/TUN 没有守护者。后果见 A1-07 与 §5-Q8。 | grep 实测 |

---

## 2. 系统副作用总表（状态项 × 写入点 × 恢复点 × 兜底 × 原子性）

| # | 机器级状态 | 写入点 | 恢复点 | 恢复失败兜底 | 原子性 |
|---|---|---|---|---|---|
| 1 | `HKCU\...\Internet Settings\ProxyServer` | `sysproxy.Enable` `L53` / `SetServer` `L115` | `applyProxySnapshot`→`SetServer`（`service.go:1778`） | `proxy.json` Pending 重试；**文件丢失 = 永久残留**（RP-001） | 否（3 值 3 次 `SetValue`） |
| 2 | `ProxyOverride` | `L56` | `L1779` → `SetOverride` `L157-168` | 同上；空串会写成"存在但为空"（RP-030） | 否 |
| 3 | `ProxyEnable`(DWORD) | `L59`（最后写） | `L1785` → `SetEnabled` `L84-100` | 同上 | 否，但顺序保证"半接管"最轻 |
| 4 | `AutoConfigURL`（删除） | `ClearAutoConfigURL` `L203-214` | `L1780-1784` 按备份决定写回/删除 | 同上 | 单值 |
| 5 | `HKLM\...\Connections\WinHttpSettings` | `netsh winhttp set proxy` `L268-275` | `RestoreWinHTTP` `L245-264` | `app-state.json` 的 `winHTTPPending`；**非管理员无法还原；无归属校验；卸载不还原** | 否（由 netsh 写，可能连带其它值，未验证） |
| 6 | `HKCU\...\Run\RoutePilot` | `setRunValue` `L221-239` | `removeRunValue` `L241-251` | **卸载器不删**（A1-06） | 单值 |
| 7 | 计划任务 `\RoutePilot`（HighestAvailable） | `schtasks /Create /XML` `L277` | `deleteTask` `L284-290` | **卸载器不删**；非管理员删不掉（A1-06/A1-11） | 否（临时 XML + 注册两步） |
| 8 | `%APPDATA%\RoutePilot\*`（config.yaml、app-state、subs、proxy.json、日志） | 多处 | 设计上不恢复（卸载时询问是否删除） | 无 | 单文件多为 tmp+rename |
| 9 | `bin\mihomo.exe`、`bin\wintun.dll`、`wintun.dll` | `EnsureBinary`/`EnsureAux` | 哈希自愈（每次 Boot） | `.core_custom` 存在时**跳过哈希**（A1-01） | rename 原子 |
| 10 | TUN 适配器 / 路由表 / DNS | mihomo（`tun.auto-route`、`dns-hijack any:53`） | mihomo 正常退出时自撤 | **`TerminateProcess` 杀掉 → 无兜底**（A1-07） | 不受本程序控制 |
| 11 | 监听端口 17890/19090/11053 | mihomo | 进程退出即释放（Job 保证） | — | — |
| 12 | `127.0.0.1:47914` 监听 + `Local\RoutePilot.SingleInstance` | `main.go:107-139` | 进程退出即释放 | — | — |

---

## 3. 问题清单

### A1-01 · P1 · `.core_custom` 是攻击者可自建的标记：以管理员身份执行 `%APPDATA%` 下任意 PE（本地提权）

| 字段 | 内容 |
|---|---|
| 文件 | `internal/kernel/update.go`、`internal/kernel/manager.go`、`service.go` |
| 函数 | `EnsureBinary` / `IsCustomCore` / `startLocked` |
| 代码位置 | `update.go:49`（`coreCustomMark = ".core_custom"`）、`update.go:432-435`（`IsCustomCore` 只 `os.Stat`）、`update.go:923-930`（命中标记后**只做 `validatePE` 就直接采用**）、`update.go:781-793`（`validatePE` 只校验 `MZ` + `PE\0\0`）、`manager.go:386-391`（`exec.Command(exe,...)`）、`service.go:465-474`（`dataDir()=%APPDATA%\RoutePilot`）、`service.go:661`（Boot 里 `mgr.EnsureBinary`） |
| 问题描述 | "手动升级过内核"的唯一凭据是 `bin\.core_custom` 这个**普通文件**，内容是一个时间戳，无签名/无 HMAC/无来源绑定。攻击者只要创建这 0 字节即可让 `EnsureBinary` 完全跳过内置内核的 SHA-256 比对，然后 `exec.Command` 直接运行 `bin\mihomo.exe`。该目录位于 `%APPDATA%`（`os.UserConfigDir()`），ACL 继承自用户配置目录 → **同一用户的任意中等完整性进程都可写**，而被 `CreateProcess` 的是一个**高完整性（管理员）进程**。同时 `EnsureAux` 对 `wintun.dll` 的哈希重写只是竞态级防御（攻击者可在 `EnsureAux` 校验后、mihomo `LoadLibrary` 前替换），并不是边界。 |
| 触发条件 | ① 受害者机器上本程序曾以管理员运行（开启 TUN 的必经路径，或通过 `HighestAvailable` 计划任务在每次登录时自动提权）；② 同用户的中等完整性进程（下载的"绿色软件"、被钓鱼的浏览器扩展宿主、破解补丁等）执行两步：`echo x > %APPDATA%\RoutePilot\bin\.core_custom`；把自己的任意合法 PE 覆盖到 `%APPDATA%\RoutePilot\bin\mihomo.exe`；③ 下一次程序以管理员启动（登录 / 用户点"以管理员身份运行"）→ 管理员代码执行。**无竞态、无 UAC 弹窗、每次登录复现（持久化）。** |
| 完整调用链 | `main()`（`main.go:166`）→ `svc.Boot()`（`main.go:180`）→ `Boot`（`service.go:608`）→ `mgr.EnsureBinary(embeddedKernel)`（`service.go:661`）→ `EnsureBinary`（`update.go:914`）→ `IsCustomCore` 为真（`update.go:923`）→ `os.ReadFile(bin/mihomo.exe)` + `validatePE` 通过（`update.go:924-929`）→ `m.exePath = target`（`update.go:927`）→ `mgr.Start(confPath)`（`service.go:710`）→ `startLocked`（`manager.go:354`）→ `exec.Command(exe,"-d",dataDir,"-f",confPath)`（`manager.go:386`）→ `cmd.Start()`（`manager.go:396`）。此时若 GUI 已提权（TUN 场景 / 计划任务），子进程继承高完整性令牌。 |
| 根本原因 | 把"本地文件存在性"当成了"可信升级已完成"的证明。信任根落在**与被保护对象同一个可写目录**里，等于没有信任根。这与 RP-002（镜像 JSON 同时给摘要与 URL）是同一类错误的不同表现：**锚点与被锚定物同源**。 |
| 实际影响 | 本机任意用户态恶意代码 → 管理员权限（可关闭 Defender、安装驱动、读其他用户数据）。对本产品尤其严重：它是"常驻 + 高权限 + 每次登录自启"的组合，等于给攻击者一个持久化的管理员启动器。 |
| 复现方法 | ① 普通权限启动程序，开 TUN（触发 UAC）→ 以管理员重启；② 退出程序；③ 普通 CMD：`type nul > "%APPDATA%\RoutePilot\bin\.core_custom"`，把任意 PE（如 `whoami.exe` 的副本加一行 `net user` 脚本不可行，需真实 PE，可直接用 `C:\Windows\System32\cmd.exe` 复制）覆盖 `mihomo.exe`；④ 以管理员启动程序 → `mihomo.exe`（即 cmd）被以管理员拉起（`kernel.log` 里会有它的输出）。**静态推断 + 代码事实，需 Windows 真机确认 ACL 继承（`icacls`）。** |
| 修复建议 | 三选一（推荐 1+2）：① 标记文件里写入**内核文件的 SHA-256 + HMAC(本机密钥/DPAPI)**，`EnsureBinary` 校验不一致即回退内置；② 只在 `UpdateCore` 的完整校验通过后 `markCustom`，且标记内容绑定 digest；③ 保证 `dataDir` 及其 `bin` 在提权运行时用**显式 DACL**（仅 Administrators + SYSTEM 可写）创建，普通用户不可写（这也顺带修掉 `wintun.dll` 的竞态）。另：把 `EnsureBinary` 的"自定义"分支改为"哈希 ∈ 已签名白名单"。 |
| 测试建议 | 新增纯函数 `verifyCustomCore(exePath, markPath) error`：构造"标记存在 + exe 哈希≠标记内哈希"→ 断言返回错误且 `EnsureBinary` 回退内置；"标记不存在"→ 覆盖内置；"标记与 exe 匹配"→ 采用。ACL 部分无法单测，列入真机矩阵。 |
| 是否历史遗留 | 是（C1 引入自定义内核时即存在）。`与 C6 重合：A4-01/A4-02 只覆盖"升级流程本身被投毒"，**未覆盖"标记可被本地攻击者伪造"**，故单列。` |
| 置信度 | 机制：高（代码事实）；可利用性：高（无竞态、无额外权限）；ACL 继承：中（**静态推断，需 `icacls` 真机确认**）。 |

---

### A1-02 · P1 · 计划任务以 `HighestAvailable` 指向可位于用户可写目录的 exe（便携版分发下的登录期提权劫持）

| 字段 | 内容 |
|---|---|
| 文件 | `internal/autostart/autostart_windows.go`、`service.go`、`package.py` |
| 函数 | `taskXML` / `createTask` / `UpgradeIfElevated` |
| 代码位置 | `autostart_windows.go:295-297`（`taskXML` → `HighestAvailable`）、`299-341`（XML 模板：`<RunLevel>%s</RunLevel>`、`<Command>%s</Command>`）、`253-282`（`createTask`：写临时 XML → `schtasks /Create /XML ... /F`）、`service.go:636-640`（**每次管理员启动都无提示地升级自启方式**） |
| 问题描述 | 计划任务以"最高可用权限 + 登录触发 + 无执行时限（`PT0S`）"运行 `<Command>%s</Command>`，其中 `%s = os.Executable()`，**未校验该路径是否位于管理员可写目录**。安装版路径是 `$PROGRAMFILES64\RoutePilot`（安全），但项目的主分发形态之一就是 `package.py` 产出的**便携 zip**（"解压即用"，README 明示配置在 `%APPDATA%`）——用户把 exe 解压到 `Downloads`/桌面后开启自启，任务就永久指向一个**同用户可任意覆盖**的文件，且每次登录由 Task Scheduler 静默以管理员执行。C6 只从"测试缺口"角度提过单实例锁（RP-064），从未看安装器/计划任务（`agent-5.md:497` 自认未审）。 |
| 触发条件 | ① 便携版被解压到用户可写目录（默认行为）；② 用户以管理员运行并在设置里打开"开机自启"（`s.admin()==true` → `Set(on,true)` → `createTask`）；或用户此前用普通 Run 自启、之后任意一次以管理员启动 → `Boot` 的 `UpgradeIfElevated` 自动升级为计划任务（**用户没有同意"改成静默提权"**）；③ 同用户中等完整性进程替换该 exe；④ 下次登录 → 管理员执行。 |
| 完整调用链 | `SetAutoStart(on)`（`service.go:3547`）→ `autostart.Set(on, s.admin())`（`3548`）→ `createTask()`（`autostart:164/193`）→ `os.Executable()`（`254`）→ `taskXML(exe)`（`258/295`）→ `schtasks /Create /XML`（`277`）。自动升级路径：`Boot`（`service.go:636`）→ `UpgradeIfElevated()`（`637`）→ `st==taskNotFound && runValueExists()`（`192`）→ `createTask()`（`193`）→ `deleteRunValue()`（`199`）。 |
| 根本原因 | 把"路径可执行"当成"路径可信"。Windows 的登录任务本质是"以高权限运行某路径"，因此**路径的 ACL 就是权限边界**；代码里没有任何 ACL/签名/目录校验，也没有把任务固定到安装目录（例如 `%ProgramFiles%`）或 `AppData\Local\Programs` 之外的受保护位置。 |
| 实际影响 | 便携版用户 → 持久化管理员代码执行（每次登录，无需 UAC）。即使不考虑攻击：把"最高权限、无时间限制"的任务指向 `Downloads` 也是不稳健的（用户清理下载目录后任务每登录失败一次）。 |
| 复现方法 | 便携版解压到 `D:\tools\RoutePilot\`（用户可写）→ 管理员启动 → 打开自启 → `schtasks /Query /TN RoutePilot /XML` 可见 `RunLevel=HighestAvailable` 且 `Command=D:\tools\RoutePilot\RoutePilot.exe` → 替换该 exe → 注销重登 → 替换体以管理员运行。**需真机验证（UAC + 计划任务）。** |
| 修复建议 | ① `createTask` 前校验 `exe` 所在目录的 ACL：若 `BUILTIN\Users`/当前用户在目录上有 `Write`/`CreateFiles`，**拒绝创建 HighestAvailable 任务**，降级为 Run 键并提示"便携版无法静默提权，请安装到 Program Files"；② 任务 `<Command>` 改为指向 `%ProgramFiles%` 下的受保护安装副本（或由提权实例把自身复制到受保护目录后再注册任务）；③ 任务加 `RestartOnFailure`/`ExecutionTimeLimit` 收紧；④ `UpgradeIfElevated` 增加用户确认（当前是静默）。 |
| 测试建议 | 把"目录是否可信"抽成纯函数 `isTrustedExePath(path) (bool, reason string)`（输入路径 + 注入的 ACL 查询），用例：`C:\Program Files\...`→true；`C:\Users\x\Downloads\...`→false；`%LOCALAPPDATA%\Programs\...`→false（当前用户可写）。再断言 `createTask` 在 false 时不调用 `schtasks`。 |
| 是否历史遗留 | 是（计划任务自启自 C1 起就有，便携版分发更早）。**C6 未覆盖**（agent-5 明确列为未审范围）。 |
| 置信度 | 机制：高（代码事实）；可利用性：高（便携版场景，无竞态）；"安装版不受影响"：高。 |

---

### A1-03 · P2 · 计划任务 XML 经 `%TEMP%` 传给**提权**的 `schtasks`：本地 TOCTOU 提权原语

| 字段 | 内容 |
|---|---|
| 文件 | `internal/autostart/autostart_windows.go` |
| 函数 | `createTask` |
| 代码位置 | `L263` `os.CreateTemp("", "routepilot-task-*.xml")` → `L269` `f.Write(xmlData)` → `L273` `f.Close()` → `L277` `exec.Command("schtasks","/Create","/TN",taskName,"/XML",name,"/F").CombinedOutput()` |
| 问题描述 | `os.CreateTemp("", ...)` 落在 `%TEMP%`（`C:\Users\<u>\AppData\Local\Temp`），DACL 继承自用户临时目录 → **同用户中等完整性进程对该文件有写权限**。而读取它的 `schtasks.exe` 由**已提权**的父进程启动（`createTask` 只在 `elevated==true` 时被调用）。在 `f.Close()`（273）与 `schtasks` 打开文件（277）之间，攻击者替换 XML 内容即可让 Task Scheduler 注册**任意任务**（典型用法：`RunLevel=HighestAvailable` + `Command=cmd.exe /c ...`，或注册 SYSTEM 任务）→ 管理员/SYSTEM 代码执行。这是 Windows 上经典的"临时文件 TOCTOU + 提权消费方"模式。 |
| 触发条件 | 攻击者与受害者在同一用户、同一会话；在 `%TEMP%` 上放 `ReadDirectoryChangesW` 监视 `routepilot-task-*.xml`，用 oplock 卡住写句柄以拉长窗口；受害者（提权实例）打开/切换自启。窗口是毫秒级，需要竞态胜利。 |
| 完整调用链 | `SetAutoStart(true)`（`service.go:3547`）→ `autostart.Set(true,true)`（`3548/164`）→ `createTask()`（`253`）→ `os.CreateTemp("",…)`（`263`）→ `f.Write`（`269`）→ `f.Close`（`273`）→ `exec.Command("schtasks", … "/XML", name …)`（`277`）。 |
| 根本原因 | 用一个"低权限可写"的中转文件向高权限消费者传递**权威配置**。正确做法是把中转文件放在只有管理员可写的位置（或显式收紧 DACL），或改用不受 TOCTOU 影响的通道。 |
| 实际影响 | 竞态成功时 = 本地提权到管理员/SYSTEM（远高于 A1-01 的"同用户"限制，可注册 SYSTEM 任务）。竞态失败（文件被独占）时 = 自启创建失败（功能拒绝服务）。 |
| 复现方法 | 用 Process Monitor 观察 `schtasks.exe` 对 `%TEMP%\routepilot-task-*.xml` 的 `CreateFile/ReadFile`；在 `Close` 与 `Create` 之间用 oplock 替换内容，断言任务 XML 变为注入内容。**需真机 + 提权验证。** |
| 修复建议 | ① 在 `dataDir` 之外新建 `%ProgramData%\RoutePilot\tasks`，用显式 DACL（仅 Administrators/SYSTEM）创建并 `FILE_FLAG_DELETE_ON_CLOSE` 语义写入；② 或者不用 XML：`schtasks /Create /TN ... /TR "<exe>" /SC ONLOGON /RL HIGHEST`（无中转文件，代价是引号/路径处理）；③ 写完后 `os.Chmod` 无意义（Windows），必须用 `SetNamedSecurityInfo` 设 DACL。 |
| 测试建议 | 抽 `var writeTaskXML func(data []byte) (path string, cleanup func(), err error)`，测试断言"返回路径的父目录不是 `os.TempDir()`"（修复后），并断言 `createTask` 在写失败/权限失败时不调用 `schtasks`。TOCTOU 本身无法单测，列入真机矩阵。 |
| 是否历史遗留 | 是。**C6 未覆盖**（agent-1..6 均无计划任务分析）。 |
| 置信度 | 机制：高（代码事实）；可利用性：中（需竞态胜利，静态推断）。 |

---

### A1-04 · P2 · WinHTTP 还原没有归属校验：无条件用旧二进制覆盖当前 HKLM 设置

| 字段 | 内容 |
|---|---|
| 文件 | `service.go`、`internal/sysproxy/sysproxy_windows.go` |
| 函数 | `restoreWinHTTPIfPendingLocked` / `takeOverWinHTTP` / `RestoreWinHTTP` |
| 代码位置 | `service.go:1989-2011`（读 `winHTTPBackup` → `RestoreWinHTTP(backup)`，**中间不读当前 HKLM 值**）、`1948-1980`（`takeOverWinHTTP` 也不判断"当前 WinHTTP 是否已指向本机端口/是否由别的实例写的"）、`sysproxy_windows.go:245-264`（`RestoreWinHTTP` 直接 `SetBinaryValue/DeleteValue`） |
| 问题描述 | HKCU 侧有一整套 `proxyStillOurs` + `relinquish` 的"外部已接管就让步"的哲学（`service.go:1871-1875`、`1912-1944`），**HKLM WinHTTP 侧完全没有对应实现**：只要 `winHTTPPending==true`，无条件把备份字节写回。因此凡是"我们接管 WinHTTP 之后、还原之前"发生的任何外部变更（企业组策略下发新的 WinHTTP 代理、另一个实例、另一个代理软件的 `netsh` 配置、用户手工 `netsh winhttp set proxy`）都会被静默回滚成我们接管前的旧值。 |
| 触发条件 | ① 管理员开启系统代理（`takeOverWinHTTP` 成功，`winHTTPPending=true`）；② 期间组策略/IT 脚本/另一代理软件设置 WinHTTP；③ 用户关闭代理或程序退出（`restoreWinHTTPIfPending`）→ 旧字节覆盖。另一种更常见的组合：多会话（见 A1-05）两个实例各自备份，交错还原，最终留下一个**谁都不认领的死端口**。 |
| 完整调用链 | 接管：`SetSystemProxy(true)`（`service.go:1628`）→ `setSystemProxyLocked`（`1641`）→ `takeOverWinHTTP(addr)`（`1718`）→ `WinHTTPRaw`（`1965`）→ `EnableWinHTTP`（`1970`）→ `winHTTPPending=true`+`saveAppState`（`1975-1979`）。还原：`SetSystemProxy(false)`（`1722`）/`Shutdown`（`1355`）/`Boot`（`642`）/`failBoot`（`1276`）→ `restoreWinHTTPIfPending`（`1984`）→ `restoreWinHTTPIfPendingLocked`（`1989`）→ `RestoreWinHTTP(backup)`（`2001`）。 |
| 根本原因 | 备份结构只记"接管前是什么"，不记"我接管后写成了什么"，因此无法判断"当前值是否仍属于我"。HKCU 的 `proxyBackup.Addr` 正是为此存在（`proxyStillOurs` 用它），WinHTTP 缺这一半。 |
| 实际影响 | ① 企业环境：IT 下发的 WinHTTP 代理被个人代理软件覆盖回旧值，表现为"策略不生效"；② 多实例/多用户：永久死端口（无人再认领，因为两边的 `winHTTPPending` 都会被置 false）；③ 用户手工用 `netsh winhttp set proxy` 修复后，下次启动又被改回去。均为**静默**（只有 `dbg`）。 |
| 复现方法 | 管理员开代理 → 另开 cmd `netsh winhttp set proxy 127.0.0.1:9999` → 程序退出 → `netsh winhttp show proxy` 显示的是接管前的值（9999 被抹掉）。**需真机 + 管理员。** |
| 修复建议 | 备份里同时保存接管后写入的值（或直接保存 `addr`），还原前先 `WinHTTPRaw()` 比对：若当前值既不是我写入的值、也不是备份值 → 说明外部改动，**放弃还原并清 `winHTTPPending`**（与 HKCU 的 `relinquishProxyLocked` 语义对齐），把"未还原"写进 `bootErr`。 |
| 测试建议 | 给 `systemProxyOps` 加 `WinHTTPRaw` 的 fake 可变值，用例：接管→外部改成 X→还原→断言 `RestoreWinHTTP` 未被调用且 `winHTTPPending==false`、`bootErr` 含提示。 |
| 是否历史遗留 | 是。`与 C6 重合：RP-006` 只覆盖"错误被吞/部分接管被当成功"，**未覆盖"无条件覆盖外部设置"**，故单列。 |
| 置信度 | 高（代码事实）；触发概率：企业环境/多用户下中。 |

---

### A1-05 · P2 · 单实例锁使用 `Local\`（按会话）而非 `Global\`（按机器）：多用户/多会话可同时运行两个实例

| 字段 | 内容 |
|---|---|
| 文件 | `main.go` |
| 函数 | `acquireInstanceMutex` / `acquireSingleInstance` |
| 代码位置 | `main.go:69` `const instanceMutexName = "Local\\RoutePilot.SingleInstance"`；`100-119`（`CreateMutexW` + `ERROR_ALREADY_EXISTS`）；`122-141`（重试 30×150ms + 47914 端口补充） |
| 问题描述 | `Local\` 命名空间按**登录会话**隔离，不按用户、不按完整性级别。同一会话内"提权实例 + 普通实例"会正确互斥（这点 C6 的疑问可以排除），但：① 快速用户切换 / RDP 多会话 / 多用户同时登录时，**每个会话各有一个实例**；② 两个实例共享同一台机器的 HKLM `WinHttpSettings` 与同一块 TUN 适配器名（mihomo 的 `Meta`）；③ 47914 端口只是"能拿到就多一层保险"，拿不到不阻止启动（`137-139`），因此不构成第二道锁。 |
| 触发条件 | 用户 A 与用户 B 同时登录（或同一用户开了 RDP 会话）；两人都用本程序并各自开系统代理（管理员）。 |
| 完整调用链 | `main()`（`main.go:166`）→ `acquireSingleInstance`（`122`）→ `acquireInstanceMutex`（`100`）→ `CreateMutexW(Local\...)`（`107`）→ 不同会话 → 都返回 `ok=true` → 两个 `Boot()` 各自 `takeOverWinHTTP`（`service.go:1948`）→ 交错 `restoreWinHTTPIfPending`（`1989`）→ 死端口（见 A1-04）。TUN 侧：第二个 mihomo 创建同名适配器失败或抢同一路由，表现为一方 TUN 起不来。 |
| 根本原因 | 单实例语义被定义为"每会话一个"，而它保护的资源（HKLM、TUN、路由表）是**机器级**的。 |
| 实际影响 | 多用户机器上互相破坏对方的代理/TUN；最坏组合是 A1-04 的"永久死 WinHTTP"。单用户单会话（绝大多数场景）无影响。 |
| 复现方法 | 两个本地账号同时登录（或 `runas /user:user2` 起第二个会话），各启动一次程序，`tasklist | findstr RoutePilot` 看到 2 个进程。**需真机。** |
| 修复建议 | 改用 `Global\RoutePilot.SingleInstance`（注意 `Global\` 需要 `SeCreateGlobalPrivilege`，普通用户默认**没有**——因此更实际的做法是：用 `Global\` 的**只读探测**（`OpenMutex`）判断"机器上已有实例"，失败则降级为提示"另一用户正在使用本程序，无法接管系统级代理"，或只允许非接管模式运行）。同时把 47914 端口从"补充"改成"机器级锁失败时的显式拒绝"。 |
| 测试建议 | 抽 `instanceMutexName` 为变量，测试断言名字前缀为 `Global\`（修复后）；行为测试需真机（跨会话）。 |
| 是否历史遗留 | 是。`与 C6 重合：RP-064` 只提"零测试"，**未提 `Local\` 的语义错误**，故单列。 |
| 置信度 | 高（代码事实）；实际影响：中（多用户场景）。 |

---

### A1-06 · P2 · 卸载不清理任何机器级状态：计划任务、HKCU Run、HKLM WinHTTP、HKCU 代理接管

| 字段 | 内容 |
|---|---|
| 文件 | `routepilot-installer.nsi` |
| 函数 | `Section "Uninstall"` |
| 代码位置 | `routepilot-installer.nsi:74-94`（只 `Delete` exe/uninstaller/快捷方式 + `DeleteRegKey` 两个卸载信息键 + 可选删 `%APPDATA%\RoutePilot`） |
| 问题描述 | 卸载器**没有**：`schtasks /Delete /TN RoutePilot`；`DeleteRegValue HKCU ...\Run RoutePilot`（及 `NexusLink`/`ProxDeck`）；恢复 HKCU `Internet Settings`（若上次崩溃留下接管）；恢复 HKLM `WinHttpSettings`；停止正在运行的进程。而 `EnsureBinary`/`EnsureAux` 也把 `mihomo.exe`/`wintun.dll` 放在 `%APPDATA%`（用户选择"保留配置"时连这些都不会删）。 |
| 触发条件 | 用户正常卸载（尤其未先"退出程序"）。 |
| 完整调用链 | 控制面板卸载 → `uninstall.exe` → `Section Uninstall`（`74`）→ 无 `schtasks` 调用、无 Run 键删除、无注册表代理还原。 |
| 根本原因 | 安装/卸载脚本与运行时的"系统副作用清单"没有对齐；卸载逻辑只按"文件 + 自己的卸载键"思考，没有按"我改过哪些机器级状态"思考。 |
| 实际影响 | ① 残留 `HighestAvailable` 登录任务指向已删除的 exe → 每次登录 Task Scheduler 报错（事件日志噪音），并且**留下一个"只要该路径出现文件就会以管理员执行"的持久化点**（与 A1-02 叠加时风险更高：路径若在用户可写目录，卸载后仍是提权入口）；② 残留 HKCU Run 项；③ 若卸载前代理处于接管态（崩溃/强杀），注册表永久指向 `127.0.0.1:17890` → **用户卸载后全机断网**，且因为程序已删，没有任何自动恢复途径；④ HKLM WinHTTP 同理（影响 Windows Update / 商店）。 |
| 复现方法 | 管理员开系统代理 → 任务管理器强杀 → 卸载 → `netsh winhttp show proxy` 与 `reg query "HKCU\...\Internet Settings"` 仍指向 17890；`schtasks /Query /TN RoutePilot` 仍存在。**需真机。** |
| 修复建议 | 卸载前 `ExecWait '"$INSTDIR\RoutePilot.exe" --uninstall-restore'`（新增一个"只做还原然后退出"的命令行入口），或直接在 NSIS 里：`nsExec::Exec 'schtasks /Delete /TN RoutePilot /F'`、`DeleteRegValue HKCU "...\Run" "RoutePilot"`、`nsExec::Exec 'netsh winhttp reset proxy'`（**仅在确认是我们接管的情况下**，需读取 `proxy.json`/`app-state.json` 判断，否则会破坏别人的设置）；`RMDir /r "$APPDATA\RoutePilot"` 默认改为勾选。 |
| 测试建议 | 无法单测；列入真机矩阵（卸载后 4 项断言：任务不存在、Run 键不存在、WinHTTP 直连、HKCU 代理为用户原值）。 |
| 是否历史遗留 | 是。**C6 未覆盖**（安装器属未审范围）。 |
| 置信度 | 高（代码事实：NSIS 全文只有 21 行卸载逻辑）。 |

---

### A1-07 · P2 · 停止内核/TUN 一律 `TerminateProcess`，mihomo 无机会撤销 `auto-route` 路由与 wintun 适配器

| 字段 | 内容 |
|---|---|
| 文件 | `internal/kernel/manager.go`、`internal/configgen/gen.go`、`service.go` |
| 函数 | `stopLocked` / `Close` / `waitProcess` |
| 代码位置 | `manager.go:636` `r.cmd.Process.Kill()`（Windows = `TerminateProcess`）；`manager.go:672-689`（`Close` 先 `stopLocked` 再 `job.close()`）；`configgen/gen.go:337-353`（`tun.auto-route: true`、`dns-hijack: ["any:53"]`）；`service.go:1361-1365`（`Shutdown` → `mgr.Close()`） |
| 问题描述 | 路由表、DNS、wintun 适配器全部由 **mihomo 自己**管理（应用侧只写 `auto-route`/`dns-hijack` 两个开关），因此"撤销"只能发生在 mihomo 的**正常退出路径**上。而本程序对内核只有一种停止方式：`Process.Kill()` = `TerminateProcess`（无 `CTRL_C_EVENT`、无 `/shutdown` API、无 `CREATE_NEW_PROCESS_GROUP`），加上 Job Object 的 `KILL_ON_JOB_CLOSE`（`job_windows.go:100-118`）在 GUI 崩溃时兜底，结果都是**内核被硬杀**。于是"关闭 TUN / 停止内核 / 退出程序 / GUI 崩溃"四种场景下，都要依赖"mihomo 被杀后 Windows 自动收拾"——而路由与虚拟网卡属于内核态状态，不会随进程死亡回滚。 |
| 触发条件 | 任意一次 TUN 会话以 `SetTUN(false)`、`StopKernel`、`RestartKernel`（TUN 相关切换会重启内核）、`Shutdown`、或 GUI 崩溃结束。 |
| 完整调用链 | `SetTUN(false)`（`service.go:2208`）→ `setTUN`（`2222`）→ `restart = s.RestartKernel`（`2362`）→ `RestartKernel`（`1515`）→ `mgr.Restart`（`manager.go:662`）→ `stopLocked`（`618`）→ `r.cmd.Process.Kill()`（`636`）→ mihomo 立即消失（不执行 `defer`/清理）。GUI 崩溃路径：`job.close()`（`job_windows.go:101`）→ `CloseHandle` → `KILL_ON_JOB_CLOSE` 生效。 |
| 根本原因 | 把"进程已结束"当成"系统状态已回滚"。TUN 是唯一一个**副作用不在我们事务体系内**的机器级状态（`proxyMu` 保护的是注册表，不覆盖路由表/网卡）。 |
| 实际影响 | **静态推断（需真机）**：TUN 会话被硬杀后，`0.0.0.0/0` 类路由仍指向 "Meta" 虚拟网卡而其上没有消费者 → 全机流量黑洞（浏览器、更新、DNS 全部超时），直到用户禁用网卡或重启；DNS 若落在适配器上同理。若同时发生"上次 TUN 未恢复 + 本次非管理员"（`startupRestorePlan` → 回落系统代理，`service.go:1198-1228`），会出现"残留 TUN 路由 + 系统代理"双重接管，表现更混乱。 |
| 复现方法 | 开 TUN → `taskkill /f /im mihomo.exe`（等价于我们的 `Kill`）→ `route print` 查看默认路由是否仍指向 Meta；`ping 223.5.5.5`。**需真机 + 管理员。** |
| 修复建议 | ① 停止前先调 mihomo 的受控关闭通道（HTTP `PUT /configs?force=false` + 关闭 tun，或 `POST /shutdown` 若版本支持），`stopTimeout` 后再 `Kill`；② 或应用侧记录"TUN 生效中"，在 `SetTUN(false)`/`Shutdown`/下次启动时用 `netsh interface` 清理 `Meta` 适配器与默认路由（需管理员，正是 TUN 已有权限）；③ 至少把"TUN 未正常关闭"写进 `bootErr` 并在下次启动时校验路由表。 |
| 测试建议 | 无法单测；真机矩阵：TUN 开启 → 三种结束方式（正常关闭/强杀 GUI/强杀内核）→ 分别断言 `route print` 与 `Get-NetAdapter` 无残留。 |
| 是否历史遗留 | 是。`与 C6 相关：A2-02/A2-10 把 Job 的 kill-on-close 当作"清理兜底"，未讨论"被杀的内核无法回滚路由"`；C6 的 Windows 矩阵第 4 项只要"关闭后路由复原"但用的是正常关闭路径。 |
| 置信度 | 机制：高（代码事实）；后果：中（**依赖 mihomo/sing-tun 在 Windows 上的实际清理行为，需真机验证**）。 |

---

### A1-08 · P3 · `netsh` / `schtasks` 经 PATH + **当前目录**解析：CWD 放同名 exe 会让 WinHTTP 接管静默失败（Go 的 `ErrDot`），仅在 `execerrdot=0` 时才是劫持

| 字段 | 内容 |
|---|---|
| 文件 | `internal/sysproxy/sysproxy_windows.go`、`internal/autostart/autostart_windows.go` |
| 函数 | `EnableWinHTTP` / `queryTaskState` / `createTask` / `deleteTask` |
| 代码位置 | `sysproxy_windows.go:269` `exec.Command("netsh", ...)`；`autostart_windows.go:116`、`277`、`285` `exec.Command("schtasks", ...)`；内核 CWD = `m.dataDir`（`manager.go:387`），GUI 自身 CWD 继承父进程 |
| 问题描述 | 四处外部命令都只用裸名字，依赖 `LookPath`。我核对了本机 Go 标准库 `os/exec/lp_windows.go`：`lookPathExts` **先查 `.\<name>`（当前目录）**，命中则返回 `ErrDot`（除非 `GODEBUG=execerrdot=0`）；未命中再按 `%PATH%` 顺序找。因此：① 若进程 CWD 里有 `netsh.exe`/`schtasks.exe`（用户从 `Downloads` 双击、或"便携版+资源管理器当前目录"启动），**命令直接失败**——WinHTTP 接管只记 `dbg`（RP-006）→ 用户以为已接管，实际没有；自启设置则直接报错；② 若攻击者能让 `GODEBUG=execerrdot=0` 进入环境（用户级环境变量 / 由父进程继承），同一路径会变成**真实的提权命令劫持**（`netsh` 在管理员进程里跑）；③ `%PATH%` 中若存在用户可写目录排在 `System32` 之前（`%APPDATA%\npm`、Python Scripts 等常见），风险相同。 |
| 触发条件 | ① CWD 可写且放了同名文件（便携版从下载目录启动）；② 或 PATH 前置了可写目录；③ 或 `GODEBUG=execerrdot=0`。 |
| 完整调用链 | `SetSystemProxy(true)` → `setSystemProxyLocked`（`service.go:1641`）→ `takeOverWinHTTP`（`1718/1948`）→ `ops.EnableWinHTTP`（`1970`）→ `sysproxy.EnableWinHTTP`（`268`）→ `exec.Command("netsh")`（`269`）。 |
| 根本原因 | 依赖 PATH 解析来调用系统工具，而不是 `%SystemRoot%\System32\netsh.exe` 绝对路径。 |
| 实际影响 | 默认配置下是**功能失败 + 静默**（与 RP-006 叠加）；在 ③ 的条件下升级为磁盘上的权限提升。当前 `go.mod`/构建无 `execerrdot=0`，因此现状按"劫持不成立、拒绝服务成立"计。 |
| 复现方法 | 在 `C:\Users\x\Downloads\` 放一个假 `netsh.exe`，从该目录启动程序（CWD=Downloads），管理员开系统代理 → `debug.log` 出现 `WinHTTP enable failed: ... exec: "netsh": cannot run executable found relative to current directory`。**需真机。** |
| 修复建议 | 统一用绝对路径：`filepath.Join(os.Getenv("SystemRoot"), "System32", "netsh.exe")` / `schtasks.exe`；或 `exec.CommandContext` + `cmd.Dir` 固定为受保护目录。 |
| 测试建议 | 抽 `var system32 = ...`，测试断言命令行第一个参数是绝对路径且位于 `%SystemRoot%`。 |
| 是否历史遗留 | 是。**C6 未覆盖**（agent-1 只讨论 `netsh` 无超时 RP-028）。 |
| 置信度 | 高（已读 Go 标准库实现）；真机表现：需验证。 |

---

### A1-09 · P3 · 非管理员 + 遗留 `winHTTPPending` 时，"关闭系统代理"必然返回错误（HKCU 已成功还原）→ UI 报失败、托盘勾选回弹

| 字段 | 内容 |
|---|---|
| 文件 | `service.go`、`main.go` |
| 函数 | `setSystemProxyLocked`（off 分支）/ `restoreWinHTTPIfPendingLocked` |
| 代码位置 | `service.go:1722-1729`（`restoreSystemProxyLocked` 成功后立即 `return err`（`1725-1727`））、`1989-2000`（非管理员返回 error 且不动状态）；`main.go:381-389`（托盘错误时 `proxyItem.SetChecked(!on)`） |
| 问题描述 | HKCU 还原成功 ≠ 整个 `SetSystemProxy(false)` 成功。若 `winHTTPPending` 仍是 true 且当前非管理员（例如上次以管理员开过代理后崩溃，这次普通启动），关闭动作会在 HKCU 已完全还原、`proxy.json` 已删除之后，因为 WinHTTP 无法还原而返回错误。UI 把这一半成功显示为失败，托盘还把勾选回弹成"已开启"。 |
| 触发条件 | 管理员会话遗留 `winHTTPPending` → 以普通权限启动 → 点关闭（或托盘关闭）。 |
| 完整调用链 | `SetSystemProxy(false)`（`1628`）→ `setSystemProxyLocked`（`1641`）→ `restoreSystemProxyLocked`（`1722`，成功）→ `restoreWinHTTPIfPendingLocked`（`1725`）→ 非管理员 → `return fmt.Errorf(...)`（`1999`）→ `setSystemProxyLocked` 返回 error（`1726`）→ 前端 `run()` 显示错误；托盘 `SetChecked(!on)`（`main.go:385`）。 |
| 根本原因 | 把"部分成功"折叠成单一 error，没有区分"HKCU 已还原、WinHTTP 待提权"。 |
| 实际影响 | 用户困惑"关不掉"，反复点击；托盘状态与实际相反（与 RP-032 同族）。不造成系统状态损坏。 |
| 复现方法 | 单测可复现：`newC1Service` + `elevated=false` + `winHTTPPending=true` → `SetSystemProxy(false)` → 断言返回 error 但 `fake.enabled==原值`、`svc.proxyOn==false`。 |
| 修复建议 | 返回结构化结果（`ProxyOffResult{WinHTTPRestored bool, WinHTTPErr error}`），主流程返回 nil，把 WinHTTP 失败写 `bootErr` + 前端 toast；托盘勾选以 `Status().ProxyOn` 为准而不是 `!on`。 |
| 测试建议 | 上述单测 + 一条"托盘源"无法测，改为断言 `bootErr` 含 WinHTTP 关键字。 |
| 是否历史遗留 | 是。`与 C6 重合：RP-006 同源（WinHTTP 错误处理），但表现不同（这里是"把成功报成失败"，C6 只写"把失败报成成功"），故单列。` |
| 置信度 | 高（代码事实）。 |

---

### A1-10 · P3 · HKCU 还原只用"地址"判定归属：地址相同但 Override/PAC 变了 → 旧四字段覆盖第三方的新配置

| 字段 | 内容 |
|---|---|
| 文件 | `service.go` |
| 函数 | `proxyStillOurs` / `restoreProxyTransactionLocked` |
| 代码位置 | `service.go:1871-1875`（`proxyStillOurs(bk, cur)` 为真即继续还原）、`1915-1925`（只比较 `Addr/Server/PendingServer` 三个**地址**）、`1768-1794`（`applyProxySnapshot` 无条件写四字段） |
| 问题描述 | 归属判定只看 `ProxyServer` 字符串。构造时序（"两个代理软件交替接管"）：<br>① 用户装 A（Clash，`127.0.0.1:7890`，Override=`localhost;*.corp`，PAC 空）→ 我们接管：捕获 `bk={Server:7890,Override:"localhost;*.corp",Enabled:1}`，写 `17890`；<br>② 用户关闭我们的代理（或崩溃后重启）→ 但 A 的守护进程在我们写 `17890` 后又把地址写回 `7890`（A 的"系统代理守卫"是常见功能）；<br>③ 期间用户在 A 里新增了一条绕过规则（Override 变为 `localhost;*.corp;*.internal`），或 A 切换到 PAC 模式（PAC 变为 `http://127.0.0.1:9090/pac`）；<br>④ 我们还原：`cur=7890 == bk.Server` → 判定"仍属我方" → `applyProxySnapshot(bk)` 把 **Override 写回旧值、把 PAC 清空（bk.AutoConfigURL==""）**；<br>⑤ 结果：A 的新绕过规则丢失、A 的 PAC 模式被关掉，A 认为自己的配置没变（它不会重写）。<br>对比 TUN 侧：`tunRestoreUserChanged` 是**逐字段**比较 `Begin` 与当前值（`service.go:2617-2652`），任一字段变化即放弃 → 明显更严。两套判定强度不对称（C6 的 RP-068 只提到空串语义不同，没提这个）。 |
| 触发条件 | 第三方代理软件与我们共用同一个监听地址（例如两者都用 7890，或用户把它们都配成同一个端口），且在我们下次还原前改了 Override/PAC。 |
| 完整调用链 | `SetSystemProxy(false)`/`Shutdown`/`Boot` → `restoreSystemProxy`（`1828`）→ `restoreSystemProxyLocked`（`1833`）→ `restoreProxyTransactionLocked`（`1856`）→ `ops.Current()`（`1871`）→ `proxyStillOurs` 真 → `applyProxySnapshot(bk)`（`1890`）。 |
| 根本原因 | 备份结构没有记录"我接管时写下的完整样貌"，归属判定退化为"地址相等"，而地址是最不具区分度的字段。 |
| 实际影响 | 静默覆盖第三方软件（或用户手工）的 bypass 列表 / PAC 配置；不造成断网（A 的地址仍在），但"我改的设置又变回去了"这类不可解释的行为。 |
| 复现方法 | 单测：`fake` 设 `Server=7890,Enabled=true,Override="新值",PAC="http://pac"`，`bk={Server:7890,Override:"旧值",AutoConfigURL:""}` → 调 `SetSystemProxy(false)` → 断言 `fake.Override=="新值"`（现状会变成"旧值"，测试应失败）。 |
| 修复建议 | 备份里加 `TakenOver`（我写入的四字段完整样貌），还原前比较**当前四字段是否等于 TakenOver**；不等于 → `relinquish`。与 TUN 侧的 `Begin/Want` 判定统一成一套（C6 RP-068 建议合并）。 |
| 测试建议 | 上述单测 + "地址相同、Override 不同 → 不覆盖" + "地址相同、PAC 不同 → 不覆盖" 两条 table。 |
| 是否历史遗留 | 是。`与 C6 重合：RP-030（空串语义）/RP-068（三份判定）相邻，但本条的"地址相同即认领导致覆盖他人新配置"是新结论。` |
| 置信度 | 高（代码事实）；触发概率：取决于是否与第三方共用端口，中低。 |

---

### A1-11 · P3 · 自启权限只能升不能降；`Enabled()` 查询失败即显示"已开启"

| 字段 | 内容 |
|---|---|
| 文件 | `internal/autostart/autostart_windows.go` |
| 函数 | `Set` / `Enabled` / `UpgradeIfElevated` |
| 代码位置 | `L179-181`（非管理员 + 已存在计划任务 → 直接报错"请以管理员身份运行后再切换"）、`L122-132`（`queryTask` 出错 → `return true`）、`L187-201`（`Boot` 里的静默升级） |
| 问题描述 | ① 一旦计划任务存在，普通权限下**既关不掉也降不了级**（`deleteTask` 需要管理员），用户想"改回普通自启"时必须先提权，且 `Set(true,false)` 走到 `L179-181` 直接报错，没有"删除任务后写 Run 键"的路径；② `Enabled()` 在 `schtasks` 查询失败（权限/本地化文案未命中/服务异常）时返回 `true`，UI 把"未知"显示成"已开启"，用户点关闭又报错 → 死循环；③ `UpgradeIfElevated` 在任意一次管理员启动时把 Run 键**静默**升级为最高权限计划任务，用户没有同意"以后每次登录都静默提权"。 |
| 触发条件 | ① 用户以管理员开过自启后想关掉或降级；② `schtasks` 输出文案不在 `classifyTaskQuery` 的 4 个关键词里（`L68-76`）。 |
| 完整调用链 | `SetAutoStart(false)`（`service.go:3547`）→ `autostart.Set(false,false)`（`139`）→ `deleteRunValue()`（`150`）→ `deleteTask()`（`152`）→ 非管理员 → 返回错误（`153`）。`Enabled`：`AutoStart()`（`3543`）→ `Enabled()`（`122`）→ `queryTask` 出错 → `true`（`128-129`）。 |
| 根本原因 | 自启的"两种形态"没有统一状态机；`taskUnknown` 被当作"可能已启用"而不区分"应提示用户"。 |
| 实际影响 | 功能可用性/信任问题：用户无法撤销一个静默提权的自启项；UI 状态可能长期说谎。与 A1-02 叠加时，"静默升级"是 A1-02 触发链的一环。 |
| 复现方法 | 管理员开自启 → 普通权限启动 → 关闭自启 → 报错"关闭管理员自启失败（需要管理员权限）"。**需真机。** |
| 修复建议 | `Set(false, …)` 遇到 `taskPresent && !admin` 时，提示"需要管理员"并**同时**写 Run 键禁用标记？更好：提供一个确定的"仅 Run 键"模式开关，或把任务删除纳入下次提权启动的待办（落盘 `pendingAutostartOff`）。`Enabled()` 改为返回 `(bool, error)`，UI 区分"未知"。 |
| 测试建议 | `classifyTaskQuery` 已有测试；补 `Set(false,false)` + `st=taskPresent` 的断言（返回 error 且不写 Run 键）。 |
| 是否历史遗留 | 是。**C6 未覆盖**。 |
| 置信度 | 高（代码事实）。 |

---

### A1-12 · P3 · 单实例互斥体名可被抢占（拒绝服务）；`RelaunchElevated` 的 400ms 退出与 4.5s 重试竞争

| 字段 | 内容 |
|---|---|
| 文件 | `main.go`、`service.go` |
| 函数 | `acquireInstanceMutex` / `RelaunchElevated` |
| 代码位置 | `main.go:100-119`（任何同会话进程先 `CreateMutexW("Local\\RoutePilot.SingleInstance")` 即让我们判为"已在运行"）、`122-133`（重试 30×150ms = 4.5s）、`service.go:3567-3572`（`Shutdown()` 同步执行完才 `os.Exit`，中间 `time.Sleep(400ms)`） |
| 问题描述 | ① 互斥体没有 ACL/随机化，同会话任意进程可先创建同名对象 → 本程序认为"已在运行"而退出（纯 DoS，无提权）；② `RelaunchElevated` 先 `ShellExecuteW("runas")` 拉起新实例，再在本进程里同步 `Shutdown()`；`Shutdown` 包含 `waitAfterTasks` + `mgr.Close()`（`stopTimeout=5s`），**可能超过新实例的 4.5s 重试窗口** → 新实例放弃并弹"已经在运行"，随后旧实例退出 → **用户点"提权重启"后一个实例都不剩**（且此时代理已被旧实例还原，网络正常但程序没了）。 |
| 触发条件 | ① 恶意/误装程序占用该互斥体名；② `mgr.Close()` 因 mihomo 未及时退出而耗时 >4.5s（stopTimeout 5s）。 |
| 完整调用链 | `main()`（`166`）→ `acquireSingleInstance`（`122`）→ `acquireInstanceMutex`（`100`）；提权：前端 `onElevate`（`App.tsx:423`）→ `RelaunchElevated`（`service.go:3560`）→ `RelaunchAsAdmin`（`elevate:47`）→ `s.Shutdown()`（`3568`）→ `os.Exit`（`3571`）。新实例：`main` → `acquireSingleInstance` → 4.5s 内旧实例仍持有互斥体 → 返回 false → `showAlreadyRunning`。 |
| 根本原因 | 互斥体名是全局可预测字符串（无 DACL）；进程交接没有"等旧实例真正退出/信号量握手"的协议，只靠固定 4.5s 猜测。 |
| 实际影响 | DoS（无法启动）/ 提权重启失败（用户体验，且容易误判为崩溃）。无权限提升。 |
| 复现方法 | ① PowerShell 用 .NET `Mutex` 创建同名对象 → 启动程序 → 弹"已经在运行"；② 在 `Shutdown` 的 `mgr.Close` 前注入 6s 阻塞 → 点提权重启 → 新实例弹"已在运行"，旧实例 6s 后退出。 |
| 修复建议 | ① 给互斥体设置 DACL（仅当前用户/管理员 `SYNCHRONIZE`），或改用"名字里带用户 SID 哈希 + 端口"的组合；② 提权重启改为：先 `Shutdown` → 再 `RelaunchAsAdmin`（顺序反转），或新实例在 `ERROR_ALREADY_EXISTS` 时轮询等待至 15s 并显示"正在切换权限…"。 |
| 测试建议 | 顺序反转可测：注入 `shutdownHook`，断言"调用 Relaunch 时 Shutdown 已完成"。互斥体 DACL 需真机。 |
| 是否历史遗留 | 是。`与 C6 重合：RP-064`（零测试）相邻；`Local\` 语义见 A1-05。 |
| 置信度 | 高（代码事实）；触发概率：低。 |

---

## 4. 已排除的疑点（含对 C6 结论的纠正）

1. **防火墙**：**不存在该副作用**。`grep -rn "advfirewall\|INetFw\|Firewall\|firewall"`（`*.go`/`*.nsi`/`*.ps1`/`*.xml`/`*.yml`）**0 命中**。TUN 依赖 wintun 的路由，不需要防火墙规则；也没有 `netsh advfirewall` 调用。C6 未提，我也未发现——这是"无"而不是"没查"。
2. **系统 DNS / hosts**：**不存在该副作用**。无 `SetInterfaceDnsSettings`、无 `ipconfig`、无 hosts 写入。DNS 由 mihomo 通过 `tun.dns-hijack: ["any:53"]`（`configgen/gen.go:344-345`）+ 内部 `dns.listen=127.0.0.1:<dnsPort>`（`gen.go:329-335`）接管，属内核行为（A1-07 的残留风险适用于它）。
3. **Windows 服务**：**不存在**。`grep "x/sys/windows/svc\|CreateService\|OpenSCManager\|StartService"` 0 命中。全部逻辑在 GUI 进程内 → GUI 崩溃即无守护（内核被 Job 带走）、每次开机需靠计划任务提权、提权面就是一个普通桌面进程（A1-01/A1-02 的前提）。**这也是"没有服务间认证问题"的原因——不是做对了，而是没有这条攻击面。**
4. **`s.admin()` 的 TOCTOU**：**不成立**。`elevate.IsElevated`（`elevate_windows.go:22-43`）每次实时查询当前进程令牌；令牌在进程生命周期内不可变，UAC 的"过滤令牌"让 `Administrators` 组为 deny-only，`IsMember` 恒 false。不存在"启动时缓存后失效"的问题。C6 未展开，此处确认无问题。
5. **`RelaunchAsAdmin` 的 `ShellExecuteW` 注入**：**不成立**。`elevate_windows.go:61-68` 的 `lpParameters=0`、`lpDirectory=0`，只传 `os.Executable()` 作为 `lpFile`（不经命令行解析）；路径含空格/引号都不会被当作参数。数据目录路径也不参与拼接。
6. **计划任务 XML 的引号问题**：**不成立**。`taskXML` 用 `<Command>%s</Command>` 且**无 `<Arguments>`**（`autostart:336-340`），Task Scheduler 的 `ExecAction` 把 Command 当应用路径（`lpApplicationName` 语义），带空格的路径不需要引号；`html.EscapeString` 已处理 `& < > " '`。真正的风险是**路径可写**（A1-02）与**临时 XML 的 TOCTOU**（A1-03），不是引号。C6 未涉及。
7. **Job 是否会把"用户自己启动的 mihomo"带走**：**不会**。Job 只 `assign` 本 Manager 在 `startLocked` 里 `cmd.Start()` 得到的 PID（`manager.go:406`），不枚举镜像名；`grep` 确认全仓无 `taskkill`/按名杀进程。
8. **`OpenProcess(pid)` 的 PID 复用窗口**（`job_windows.go:84`）：**理论存在，实际不可达**，与 C6（A2 的 Q3/已排除-2）结论一致。补充一点代码事实：`cmd.Process` 已经持有进程句柄，但 Go 未导出，因此这里只能按 PID 二次开句柄；若要彻底消除，可在 `assign` 内额外比对 `GetProcessTimes` 创建时间（仓库已有 `procid.ProcessMatches` 可复用），成本很低。**不计数为缺陷。**
9. **`CloseConnection`/`CloseAllConnections` 会不会杀进程**：**不会**。两者都是 mihomo HTTP API 的 `DELETE /connections/{id}` 与 `DELETE /connections`（`api.go:230-236`），语义是断连接。
10. **`procid` 会不会杀进程**：**不会，只读**。`source_windows.go:25/102` 只用 `PROCESS_QUERY_LIMITED_INFORMATION` 查询路径与创建时间，无 `PROCESS_TERMINATE`。
11. **提权实例与普通实例是否共享数据目录/单实例锁**：**共享**（同一用户 → 同一 `%APPDATA%`；同一会话 → 同一 `Local\` 互斥体），因此**不会并发写**（A1-05 的跨会话例外除外）。C6 的"权限混淆"担心在此可以排除；真正的问题是 ACL 无隔离 → A1-01。
12. **`0644/0600` 在 Windows 上的真实效果**（纠正 C6 `agent-3.md:133` 的隐含担忧）：Go 的 `perm` 在 Windows 上**只映射到"只读"属性**，不设置 ACL；文件 ACL 继承自父目录。`%APPDATA%` 的默认 ACL 已排除其他非管理员用户，因此"同机其他用户可读订阅 token"**不成立**；**同一用户的中等完整性进程可读写**（这才是 A1-01 的关键，也是"改 0600 没用"的原因）。需 `icacls` 真机确认。
13. **"非管理员启动时的降级路径会不会碰 HKLM"**：**不会**。`startupRestorePlan(restoreTUN, restoreProxy, false)` 返回 `wantProxy=true`（`service.go:1248-1256`），走 `setSystemProxyForGeneration` → `setSystemProxyLocked` → `takeOverWinHTTP` 首行 `if !s.admin() { return }`（`1949-1951`）。HKLM 全程不写。这条 C6 未明确，我确认它是正确的。
14. **manifest 是否 `requireAdministrator`**：**不是，`asInvoker`**（`build/windows/wails.exe.manifest` 的 `requestedPrivileges`）。因此默认双击不弹 UAC，只有在开 TUN / 开自启 / 手动点"以管理员重启"时才提权——这解释了为什么 A1-01/A1-02 需要一个"曾经提权"的前置条件，也说明"静默提权的计划任务"是攻击面的主要来源。
15. **安装目录**：`InstallDir "$PROGRAMFILES64\RoutePilot"`（`routepilot-installer.nsi:15`）→ **安装版的 exe 不可被普通用户替换**，A1-02 的劫持仅适用于便携版；A1-01 与安装方式无关（数据目录永远在 `%APPDATA%`）。

---

## 5. 待验证（需 Windows 真机 / 提权 / ACL）

| # | 待验证项 | 验证方法 | 影响条目 |
|---|---|---|---|
| V1 | `%APPDATA%\RoutePilot\bin` 及其中文件的实际 ACL 与完整性标签 | `icacls "%APPDATA%\RoutePilot\bin"`；以标准用户尝试覆盖 `mihomo.exe` | A1-01 |
| V2 | 高完整性进程在 `%APPDATA%` 新建文件的完整性标签 | `Process Explorer` 看文件的 Mandatory Label | A1-01 |
| V3 | 便携版 + 计划任务的真实提权：替换 exe → 注销重登 | 真机 UAC + `schtasks /Query /XML` | A1-02 |
| V4 | `%TEMP%` 上能否用 oplock 稳定赢得 XML 替换竞态 | ProcMon + oplock 脚本 | A1-03 |
| V5 | `netsh winhttp set proxy` 失败时 HKLM 是否被部分改写 | ProcMon 监控 `WinHttpSettings` 写入 | A1-04 / RP-006 |
| V6 | 两个本地账号同时登录，各起一个实例后 WinHTTP/TUN 的表现 | RDP 或快速用户切换 | A1-05 |
| V7 | 卸载后 4 项残留（任务/Run/WinHTTP/HKCU 代理） | 卸载脚本 + 注册表/命令检查 | A1-06 |
| V8 | `taskkill /f /im mihomo.exe` 后 `route print` 与 `Get-NetAdapter` 是否残留 Meta 网卡与默认路由 | 管理员 CMD + `route print` | A1-07（**若确认残留，应升级为 P1**） |
| V9 | 从含 `netsh.exe` 的目录启动后开系统代理，`debug.log` 是否出现 `ErrDot` | 真机 | A1-08 |
| V10 | `RelaunchElevated` 在 `mgr.Close` 慢路径下是否出现"两个都没了" | 注入 6s 阻塞或用大内核强制慢退出 | A1-12 |
| V11 | mihomo 是否支持受控关闭（`POST /shutdown` 或 `/configs` 关 tun），以便 A1-07 的修复方案落地 | 读 mihomo 文档/实测 | A1-07 |

---

## 6. 与 C6 的关系（回归确认，不重复计数）

| C6 条目 | 本轮复核结论 | 新证据 / 说明 |
|---|---|---|
| RP-001（接管先改注册表后落盘） | **成立**，不重复 | 我复核 `service.go:1689/1696/1707`、`1965-1979` 顺序无误。C6 未提"WinHTTP 侧连备份文件都没有"，已并入 A1-04 的背景。 |
| RP-003 / RP-004（TUN 失败回滚在锁外、前置快照锁外读） | **成立**，不重复 | 复核 `2366`、`2389/2395/2401`、`2239-2260`。 |
| RP-005 / RP-006 / RP-007 | **成立**，不重复；RP-006 的"错误被吞"与 A1-09（把成功报成失败）是两个方向 | — |
| RP-028（`netsh` 无超时） | **成立**，不重复；A1-08 是同一个 `exec.Command` 的**另一个**问题（解析路径） | — |
| RP-029（回滚错误被 `_ =`） | **成立**，不重复 | — |
| RP-030（`ProxyOverride` 空串 / `cur==""`） | **成立**，不重复；A1-10 是"地址相同但其它字段变了"的新情形 | — |
| RP-031 / RP-032 / RP-064 | **成立**，不重复；A1-05/A1-12 分别给 `Local\` 语义与互斥体抢占/提权交接补了新证据 | — |
| A2 的"Job kill-on-close 是清理兜底" | **部分修正**：Job 能保证**进程**不残留，但保证不了**内核态状态**（路由/网卡/DNS）回滚 → A1-07 | `job_windows.go:101-118` + `configgen:337-353` |
| A2 的"PID 复用实际不可达" | **维持**，并补充"可用 `procid.ProcessMatches` 彻底消除" | `job_windows.go:84` |
| A4-01 / A4-02（升级信任根、坏内核自愈） | **成立**，不重复；A1-01 是"标记文件可被本地伪造"的新向量，C6 完全未涉及 | `update.go:432-435/923-930` |
| agent-3 的"日志 0644 可被同机其他用户读" | **纠正**：Windows 下 perm 不设 ACL，`%APPDATA%` 默认 ACL 已排除其他非管理员用户；真正的读者是**同一用户**的进程 | §4-12 |
| agent-5 自认未审"msix / 安装器提权与升级路径" | **本轮补齐**：A1-02/A1-03/A1-06 | `routepilot-installer.nsi`、`autostart_windows.go` |

---

## 7. 命令与文件清单（可复现）

- 基线：`git rev-parse HEAD`、`git status --porcelain`、`git diff --stat 39ca02c..HEAD`（仅 8 个 md）。
- 全文 Read：`internal/sysproxy/sysproxy_windows.go`(275)、`internal/elevate/elevate_windows.go`(77)、`internal/autostart/autostart_windows.go`(352)、`internal/kernel/job_windows.go`(118)、`main.go`(513)、`routepilot-installer.nsi`、`build/windows/wails.exe.manifest`、`package.py`、`build.ps1`。
- 区间 Read：`service.go:60-140/320-440/460-512/600-780/1190-1265/1327-1476/1620-2020/2208-2488/3520-3610/5370-5450`、`internal/kernel/manager.go:286-470/500-710`、`internal/kernel/update.go:430-446/781-793/900-1005`、`internal/configgen/gen.go:320-356`、`internal/kernel/api.go:230-236`、`frontend/src/App.tsx:390-430`。
- 标准库核对：`C:\Program Files\Go\src\os\exec\lp_windows.go`（`lookPathExts` 先查 `.\<name>`、命中返回 `ErrDot`）。
- `grep`：`advfirewall|INetFw|Firewall`、`SetInterfaceDnsSettings|ipconfig|hosts`、`TerminateProcess|taskkill|OpenProcess|AssignProcessToJobObject`、`x/sys/windows/svc|CreateService|OpenSCManager`、`core_custom|IsCustomCore`。

---

*本报告只读审计；未修改任何代码、测试、配置，未做 git 写操作。唯一写入的文件为本文件。凡涉及真实 UAC / ACL / 计划任务 / 路由表的行为均已标注"静态推断，需 Windows 真机验证"。*
