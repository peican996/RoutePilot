# C7 · Agent-4 审计报告：升级链路与供应链安全

## 1. 头部

| 项 | 内容 |
|---|---|
| 审计对象 | RoutePilot（Go 1.26 / Wails v3，Windows 桌面代理客户端） |
| 仓库 | `C:/Users/wpc/WorkBuddy/代理/proxdeck` |
| 基线 | HEAD = `3f1ee3e0ca07bc3442d978207327fdc31e3d2d2c`；`git status --porcelain` 为空（实测） |
| 审计方式 | 只读静态审查 + 在 `%TEMP%` 下用标准库 `net/url` 实测 URL 解析语义（未 import 仓库代码、未发任何外网请求、未触发任何内核下载/替换） |
| 与 C6 关系 | `39ca02c..HEAD` 仅新增 `audit/*.md`，源码与 C6 基线一致；C6 结论**逐条独立复核**，不采信 |
| 结论摘要 | **P0 = 0，P1 = 1，P2 = 1，P3 = 7**（其中 1 条为对 C6 RP-002 的**降级**，1 条为 C6 未发现的新增 P1） |
| 最严重两条 | **A4-01（P1，C6 未报）** 自定义内核 + `%APPDATA%` 用户可写 + `HighestAvailable` 计划任务 = 本地中完整性→高完整性提权；**A4-02（P2，对 RP-002 降级）** 摘要与下载地址同源 |

### 1.1 12 问速查索引

| # | 问题 | 结论一句话 | 详见 |
|---|---|---|---|
| 1 | 下载源是否可绕过 | 8 个经典绕过**全部被封**；唯一能通过并指向异地主机的形态是"嵌套代理 URL"，但它**只能来自被伪造的 JSON**，不能由前端注入 | §6.1 / A4-02 |
| 2 | 校验对象与执行文件是否一致 | 一致（`data` → 摘要 → 同一份 `data` 解包）；解包后确实**零二次校验**，`validatePE` 最小只需约 68 字节、可任意伪造；"zip 内多条同名条目"仅在摘要被同时伪造时才有意义 → 理论问题 | §6.2 |
| 3 | 路径穿越 / Zip Slip | **结构上不可能**：全仓仅 1 处 `zip.` 调用，且只 `ReadAll` 到内存，**从不把 zip 条目名当路径落盘** | §6.3 |
| 4 | 符号链接攻击 | zip 侧无风险（不落盘）；`os.Rename` 覆盖 symlink 时替换链接本身而非目标；`bin/` 可被同用户任意写 → 但真正的边界在 A4-01（提权），不在 symlink | A4-01 / §6.4 |
| 5 | 旧版本降级 | 后端**确实强制**了"新版本 > 当前"（`info.HasUpdate`），C6 关于"只在 UI 层"的前提需修正；但 `Current==""`（内核未运行）时门禁整体失效 | §6.5 / A4-09 |
| 6 | 是否可能执行未验证的二进制 | **是**：`.core_custom` 存在时只做 `validatePE`。标记文件由同用户可任意创建/删除 → A4-01 | A4-01 |
| 7 | 断电恢复 | 6 个崩溃点全部列矩阵；除"替换后标记前（首次升级）"会**静默丢弃升级**外均可自愈；`cleanupUpgradeTemps` 覆盖 binDir 内 5 类孤儿，**不覆盖数据目录下的 `..core-upgrade.json.tmp-*`** | §3 / A4-04 |
| 8 | 临时目录竞争 | 两次并发升级会把 `.bak` 覆盖成"新内核"，**回滚点丢失**；`lastBackup` 是纯内存态，重启后 `RollbackBinary` 必然失败（`LastUpgradeRecord` 生产零读者，实测确认） | §3.2 / §6.8（与 C6 重合） |
| 9 | Actions 不安全权限 | `ci.yml` **无 `permissions:` 块**（PR 场景依赖仓库默认，建议显式 `contents: read`）；无 `pull_request_target`；`release.yml` 的 `contents: write` 只作用于 tag/workflow_dispatch | §4 |
| 10 | 第三方 Actions 供应链 | 全部 `uses:` 均为 **tag 固定、非 SHA**（3 个官方 action × 2 个 workflow）；**无** upload/download-artifact 跨 job 传二进制；**无** `softprops/action-gh-release`（用的是 `gh release upload`） | §4 |
| 11 | 依赖混淆 / 未约束依赖 | `go.mod` 全部有版本、**无 `replace`**；`go.sum` 27 行，4 个直接依赖 + 5 个间接依赖齐全；前端 `lockfileVersion: 3`、53 个包**全部有 integrity**、0 缺失；无 yaml.v3 之外的解析库 | §5 |
| 12 | 构建脚本 | `build.ps1` 无 `Invoke-Expression`；`package.py` 有 `shell=True` + argv 直拼（**tag 名可控 → cmd 注入**，但需 write 权限）；`fetch-assets.py` 从网络下载并写入仓库，**strict 模式逐个 sha256 校验（geo 两个文件降为 warn）**；NSIS 安装到 `$PROGRAMFILES64` + admin，未见未加引号路径 | A4-05 / A4-08 |

### 1.2 执行过的命令与结果

| 命令 | 结果 |
|---|---|
| `git rev-parse HEAD` / `git status --porcelain` | `3f1ee3e…` / 空 |
| `grep -rn "zip\." --include=*.go . \| grep -v _test` | **仅 1 处**：`internal/kernel/update.go:891`（zip Slip 结论的关键证据） |
| `grep -rn "ModeSymlink\|f.Mode()" --include=*.go .` | **0 命中**（解包不检查、也不需要检查条目类型） |
| `grep -rn "WinVerifyTrust\|Authenticode\|signature" --include=*.go .` | **0 命中**：全仓无 Authenticode / 签名校验 |
| `grep -rn "DownloadAndReplace" --include=*.go .` | 仅 `update.go:571` 定义 + `upgrade_test.go:151` 调用 → **生产路径不用它** |
| `grep -rn "LastUpgradeRecord\|LastBackupPath\|RollbackBinary"` | `LastUpgradeRecord` 生产**零读者**；`RollbackBinary` 唯一生产调用点 `service.go:3488`；`LastBackupPath` 仅测试读取 |
| `grep -c "replace" go.mod` | **0** |
| 前端 `package-lock.json` 解析（脚本统计） | `lockfileVersion: 3`，`packages: 53`，`missing integrity: 0` |
| **`%TEMP%/c7url` 下用 `net/url` 实测 19 条 URL** | 见 §6.1 表（复刻 `validateDownloadURL` 的 `u.Scheme` + `strings.ToLower(u.Hostname())` 判定，未 import 仓库包） |
| `go version` | `go1.27.3 windows/amd64`（高于 `go.mod` 声明的 `1.26.0`） |

> 未运行任何测试（不必要且可能触碰 `bin/`）；未运行 `UpdateCore` 相关路径；未发外网请求。

---

## 2. 问题清单

> 编号 A4-01 起。与 C6 重合的条目在"备注"里写 `与 C6 重合：RP-xxx`；只有**改变定级或推翻结论**时才单列。

### A4-01（P1，C6 未报）`EnsureBinary` 对 `.core_custom` 内核零完整性校验 + 内核目录在用户可写路径 + `HighestAvailable` 计划任务自启 = 本地中完整性 → 高完整性提权

| 字段 | 内容 |
|---|---|
| 文件 | `internal/kernel/update.go`、`internal/kernel/manager.go`、`service.go`、`internal/autostart/autostart_windows.go` |
| 函数 | `EnsureBinary`(update.go:914-985) / `IsCustomCore`(432-435) / `validatePE`(781-793) / `Manager.startLocked`(manager.go:370-396) / `Boot`(service.go:658-713) / `autostart.Set`+`UpgradeIfElevated`(autostart_windows.go:139/296) |
| 代码位置 | update.go:923-930（`IsCustomCore` 为真 → 只 `validatePE` → 直接 `return target`）；update.go:782-792（校验只有 MZ + `PE\0\0`）；update.go:433（标记 = `os.Stat(bin/.core_custom)` 成功即可）；manager.go:386（`exec.Command(exe, …)`）；service.go:661（Boot 启动内核前必经 `EnsureBinary`）；service.go:465-474（数据目录 = `os.UserConfigDir()/RoutePilot` = `%APPDATA%\RoutePilot`）；autostart_windows.go:296（`taskXMLWithRunLevel(exe, "HighestAvailable")`） |
| 调用链 | 登录 → 计划任务 `RoutePilot`（RunLevel=HighestAvailable）→ 高完整性进程 → `CoreService.Boot` → `mgr.EnsureBinary(embeddedKernel)` → `IsCustomCore` 为真 + `validatePE` 通过 → `m.exePath = %APPDATA%\RoutePilot\bin\mihomo.exe` → `mgr.Start` → `exec.Command(m.exePath, "-d", dataDir, "-f", config.yaml)` → **以高完整性执行攻击者的 PE** |
| 描述 | `%APPDATA%` 是该用户**完全控制**的目录，中完整性（普通）进程可任意写入。攻击者只需两步：① 把任意 PE 写到 `%APPDATA%\RoutePilot\bin\mihomo.exe`；② 在同目录创建 0 字节文件 `.core_custom`。`validatePE` 的最小要求是"文件 ≥ 0x40 字节、`MZ`、`e_lfanew+4 ≤ len`、该偏移处为 `PE\0\0`"——一个 68 字节的伪造文件即可通过，**它甚至不必能运行**（能运行更好）。此后每次开机，这个文件都会以 `HighestAvailable` 被采用并执行，且**没有任何后续校验会推翻它**（`EnsureBinary` 只在 PE 头不合法或文件缺失时才回退内置，update.go:931-938）。 |
| 触发条件 | (a) 用户启用了"管理员自启"（TUN 用户的常规配置：`SetAutoStart(true)` 在 `s.admin()` 为真时写 `HighestAvailable` 计划任务，service.go:3548 + autostart_windows.go:139-158）；(b) 更隐蔽的一条：只要用户在管理员会话下启动过**任意一次**且此前用过 Run 键自启，`Boot` 里的 `autostart.UpgradeIfElevated()`（service.go:636-640）会**静默**把普通自启升级为 `HighestAvailable` 计划任务——用户没有再次选择"以管理员自启"。 |
| 实际影响 | 中完整性代码执行 → 高完整性代码执行（可改 Program Files、装服务/驱动、改 HKLM、读其它进程内存），并获得**持久化**（计划任务 + `.core_custom` 双重保险，升级不会清除、卸载不删）。攻击成本：一次 `WriteFile` + 一次 `CreateFile`。**攻击者唯一需要的能力是"以该用户身份跑一段代码"**——浏览器下载后双击、任何未提权的恶意脚本、供应链投毒的 npm 包、同机其它低权限应用均可。 |
| 根因 | ① 可执行代码被放在"受保护程度低于其运行权限"的目录里（CWE-426/427 类）；② "已手动升级"的语义被实现为**一个同用户可创建的空文件**，而这个文件的作用是"关闭完整性校验"；③ 全仓无 Authenticode / 内嵌公钥校验，唯一的真实性锚点是**下载当时**的 sha256，落盘后不再复验。 |
| 修复建议 | (a) 把内核二进制移出 `%APPDATA%`：管理员运行时用 `%ProgramData%\RoutePilot\bin`（ACL 只允许 Administrators 写），或非管理员运行时的 `%LOCALAPPDATA%` 且**配合 (b)**；(b) 落盘时把"该内核的 sha256 + 来源 URL + 时间"写进一个**由管理员 ACL 保护**的清单文件，`EnsureBinary` 每次启动复算 sha256 与清单比对，不匹配即回退内置（可与 A4-02 的签名方案合并）；(c) `.core_custom` 不再单独作为"跳过校验"的开关——它必须与清单成对出现；(d) 若要立刻止血：`EnsureBinary` 在 `s.admin()` 为真时，拒绝采用**非 `%ProgramFiles%` / 非 Administrator-owned** 目录下的自定义内核。 |
| 测试方案 | 构造"合法 PE + `.core_custom`"置于 `dataDir/bin`，`EnsureBinary` 后断言：修复前 `exePath == 该文件`（当前行为）；修复后返回错误或回退内置。再加一条断言：`IsCustomCore` 为真但无签名清单时不得采用。 |
| 置信度 | 代码路径：**高**（逐行确认）；可利用性：**高**（前提是管理员自启已启用，这是 TUN 用户的常规配置）；若产品**从不**以管理员运行，本条降为 P2。 |
| 备注 | 与 C6 `A4-02`/`RP-013` **不重合**：那条讲的是"PE 合法但起不来 → 无法自愈"（可用性），本条讲的是"PE 合法即可执行 → 提权"（机密性/完整性）。C6 的 A4-10 提到 `EnsureAux` 的 `os.WriteFile`，但没意识到 `wintun.dll` 与 `mihomo.exe` 的**校验强度不对称**——见 A4-03。 |

### A4-02（P2，对 C6 RP-002 **降级**）升级信任根 = 第三方镜像返回的 JSON；摘要与下载地址同源，摘要不能证明来源

| 字段 | 内容 |
|---|---|
| 文件 | `internal/kernel/update.go` |
| 函数 | `repoAPIEndpoints`(43-46) / `fetchLatestFrom`(119-149) / `downloadCandidates`(487-493) / `validateDownloadURL`(464-477) / `DownloadCore`(583-632) |
| 代码位置 | L45（镜像 JSON 入口）、L40-42（**错误的**安全论断）、L127（JSON 请求用默认 `http.Client`，**无 `CheckRedirect`**）、L458（白名单含 `gh-proxy.com`）、L489-490（host 等于镜像时原样返回）、L472-475（只看 `u.Hostname()`）、L615-620（摘要比对） |
| 调用链 | `UpdateCore`(service.go:3412) → `kernel.CheckUpdate` → `fetchLatest` → `fetchLatestFrom(镜像 URL)` → 得到 `{tag_name, assets[].browser_download_url, digest, size}` → `UpdateCore` 把 `info.URL/info.Digest/info.Size` **原样**传给 `DownloadCore`(service.go:3457) → `downloadCandidates` → `fetchCoreZip` → 大小/摘要/PE 三重校验**全部基于同一份 JSON 里的值** |
| 描述 | 代码注释声称"镜像既改不了产物也伪造不出匹配的摘要"。**这句话是错的**：`digest` 与 `browser_download_url` 来自**同一份 JSON**，能伪造 JSON 的一方可以同时伪造两者。我把攻击面拆成必须分开评估的两层：<br>**(L1) 能否让伪造的 URL 通过白名单？** 能，且只有一种形态：`https://gh-proxy.com/https://<任意>/x.zip`（§6.1 实测通过）。其余 18 种绕过尝试全部失败。<br>**(L2) L1 是否必要？** **不必要**。即使白名单严格到只允许 `github.com`，攻击者只要在**自己的 GitHub 仓库**发一个 release 资产（免费、匿名可注册、5 分钟），`browser_download_url` 就是合法的 `https://github.com/attacker/x/releases/download/v9/x.zip`，配一个与之匹配的 `digest`，三条校验全过。**因此"白名单可被嵌套 URL 绕过"不是本问题的根因，只是把"攻击载荷必须托管在 GitHub"降级为"可托管在任何地方"的放大器。**C6 在 FINAL-AUDIT §7.2 用一次 `curl` 把这条降级为"不构成 SSRF"，方向是对的，但**降级的理由选错了**——它否掉的是"任意主机可达"，而真正的缺陷是"摘要与来源同源"，这一点一条 curl 也否不掉。<br>**(L3) 谁能伪造 JSON？** ① 运营/攻陷 `gh-proxy.com` 的一方（无需任何证书，它本身就是该域名的合法 TLS 端点）；② 在用户根证书库里有 CA 的一方（企业 MITM 代理，常见于装了 Fiddler/Charles/公司网关的机器）。**两者都不是"纯网络、无凭证"的攻击者能的。** |
| 触发条件 | ① `api.github.com` 不可达（国内常见 403/超时/被 RST）→ `fetchLatest` 落到镜像入口；② 镜像返回伪造 JSON（`tag_name` 更高以通过 `info.HasUpdate`）；③ 用户点"升级内核"。**用户不会看到任何异常**：进度条正常、摘要"校验通过"、PE 校验通过。 |
| 实际影响 | 以当前进程权限（TUN 场景 = 管理员）替换并执行任意 PE，`.core_custom` 保证下次启动不回退。等价于"一个第三方 HTTP 代理服务的运营方 = 全体用户的管理员 RCE"。 |
| 根因 | ① 把"摘要"当作独立于来源的可信锚点，实际上锚点与来源同源；② 把"能否下载"（可用性，适合用镜像）与"能否信任"（真实性，绝不能用镜像）混在同一个 JSON 通道里；③ `fetchLatestFrom` 连 `CheckRedirect` 都没有（update.go:127），JSON 请求的重定向目标完全不受白名单约束——比产物下载（L509-514 有校验）还弱。 |
| 修复建议 | **按性价比排序**：(a) **把 `gh-proxy.com` 从 `repoAPIEndpoints` 移除**（L45）——镜像只保留为"产物下载通道"（`downloadCandidates` 仍然有用），JSON 只从 `api.github.com` 取。这一步就能让本条彻底消失，成本一行；(b) `fetchLatestFrom` 加 `CheckRedirect`，只允许 `api.github.com`；(c) 纵深防御：`validateDownloadURL` 拒绝 `u.Path` 以 `http://`/`https://` 开头的嵌套形态（注意：`downloadCandidates` 自己会生成这种形态给 `gh-proxy.com`，所以要么给"镜像候选"单独一个受限校验器，要么把嵌套目标限定为 `github.com` 前缀）；(d) 根治：release 页或内嵌公钥做 minisign/cosign 验签，使摘要不再依赖运行时 JSON。 |
| 测试方案 | ① `httptest` 提供伪造 JSON（`browser_download_url` 指向本机，`digest` 与之匹配），断言修复后 `DownloadCore` 拒绝；② table test 断言 `validateDownloadURL("https://gh-proxy.com/https://e.x/x.zip")` 修复后返回错误；③ 断言 `repoAPIEndpoints` 不再包含非 `api.github.com` 的 JSON 入口。 |
| 置信度 | 代码事实：**高**；"L1 可通过"：**高**（§6.1 实测）；"L2 不必要"：**高**（推理即可，不需要外网）；"可利用性"：**中**（需镜像被控或受信 CA 中间人） |
| 备注 | **与 C6 重合：RP-002，但定级从 P1 降为 P2，且根因定位修正**（C6 原文把"嵌套 URL → 任意主机"当作主机制，实测与推理都表明它不是必要条件，也不是充分条件）。降级理由见 §6.7。 |

### A4-03（P3）`EnsureAux` 的写入失败被静默吞掉 → 用一个"被锁定的 `wintun.dll`"即可绕过哈希防护，加载任意 DLL

| 字段 | 内容 |
|---|---|
| 文件 | `internal/kernel/manager.go` |
| 函数 | `EnsureAux`(326-342) |
| 代码位置 | L332-336（哈希相同则 `continue`，设计正确）、**L337-339**（`os.WriteFile` 失败只 `m.Logs.Add`，**不返回错误、不中止启动**） |
| 调用链 | `Boot`(service.go:666) → `EnsureAux` → 覆盖失败仅记日志 → `Boot` 继续 → `mgr.Start`(710) → `exec.Command(exe, …)`（mihomo 从 exe 所在目录加载 `wintun.dll`，`cmd.Dir = m.dataDir`） |
| 描述 | `wintun.dll` 有哈希比对（比 `mihomo.exe` 强），方向是对的。但写失败被吞掉：攻击者以中完整性进程**独占打开** `%APPDATA%\RoutePilot\bin\wintun.dll`（`CreateFile` 不带 `FILE_SHARE_WRITE`）并保持句柄，`os.WriteFile` 会失败 → 只写一行日志 → 高完整性启动的 mihomo 照常加载攻击者的 DLL。与 A4-01 是同一根因（用户可写目录 + 高完整性执行），但这条**不需要 `.core_custom`**，也不需要伪造 PE 头。 |
| 触发条件 | 攻击者进程在 RoutePilot 启动的瞬间持有该文件的独占句柄（自启场景下只需 `HKCU\...\Run` 里放一个常驻小进程，登录时先于计划任务运行）。 |
| 实际影响 | 与 A4-01 同（高完整性代码执行）；额外说明：`dataDir` 下也有一份 `wintun.dll`（L327 的 `dirs` 包含 `m.dataDir`），两处都需要写成功才安全，任一失败即开洞。 |
| 根因 | 把"防御性文件的落盘"当作 best-effort，把"密钥材料/可执行代码"的完整性当作可以降级为日志的事项。 |
| 修复建议 | `EnsureAux` 返回 `error`，`Boot` 在**管理员**模式下写失败即 `failBoot`（非管理员可降级为警告）；或写入前先 `os.Chmod`/删除旧文件再重命名（`atomicWriteBytes`），并对 `ERROR_SHARING_VIOLATION` 重试。 |
| 测试方案 | 用 `windows.CreateFile`（`upgrade_test.go:118-132` 已有同类手法）独占打开目标，调 `EnsureAux`，断言修复后返回错误。 |
| 置信度 | 代码：**高**；可利用性：**中**（需要在启动瞬间持有句柄，但可用常驻进程稳定做到） |
| 备注 | 与 C6 重合：`A4-10`/RP 未列（C6 把 `os.WriteFile` 归为"非原子写，能自愈"的 P3）。**本条改变了它的定级依据**：问题不是"非原子"，而是"失败被忽略 + 目标在高完整性进程的 DLL 搜索路径上"。 |

### A4-04（P3）升级临时文件的清理矩阵不完整：数据目录下的 `..core-upgrade.json.tmp-*` 等孤儿永不清理

| 字段 | 内容 |
|---|---|
| 文件 | `internal/kernel/update.go` |
| 函数 | `cleanupUpgradeTemps`(989-1005) / `atomicWriteBytes`(849-883) / `SaveUpgradeRecord`(741-747) |
| 代码位置 | L993-996（只扫 `binDir` 的 5 个 pattern）；`SaveUpgradeRecord` 的目标在 **`m.dataDir`**（L746），其临时名由 `atomicWriteBytes` 生成 = `.` + `core-upgrade.json` + `.tmp-*` = `..core-upgrade.json.tmp-*`，**落在 `dataDir`，不在扫描范围** |
| 描述 | `bin/` 内的 5 类孤儿（`.mihomo-download-*`、`.mihomo-embed-*`、`.mihomo.exe.bak.tmp-*`、`.mihomo.exe.tmp-*`、`..core_custom.tmp-*`）覆盖完整（逐个与生成点核对：`copyFileAtomic` 的 `"."+Base(dst)+".tmp-*"` 对 `dst=mihomo.exe.bak` 正是第 3 个 pattern ✓）。缺失的是 `dataDir` 层：`core-upgrade.json`、`app-state.json`、`subs.json`、`proxy.json`、`subscription.json` 的 `atomicWrite` 孤儿都不在任何清理逻辑里。 |
| 触发条件 | 在这些写入过程中断电/强杀。 |
| 实际影响 | 极低：孤儿是隐藏文件、几十字节到几 KB、不参与任何读取；只有反复崩溃才会累积。仅影响"目录干净度"与排障时的困惑。 |
| 根因 | 清理逻辑绑定在 `binDir`，而 `atomicWriteBytes` 是通用工具。 |
| 修复建议 | 若在意：在 `Boot` 早期对 `dataDir` 做一次同 pattern 的清扫（`.…tmp-*`），或让 `atomicWriteBytes` 自己 `defer` 清理（它已经有 `done` 标志，进程被强杀时无解）。 |
| 测试方案 | 静态清单即可，不必写测试。 |
| 置信度 | **高**（生成点与清理点可逐一对齐） |

### A4-05（P3）发布流水线：tag 直发不跑任何测试、无签名；tag 名被直接插值进 shell 与 argv（注入需 write 权限）

| 字段 | 内容 |
|---|---|
| 文件 | `.github/workflows/release.yml`、`package.py` |
| 函数 | 整个 workflow；`package.py:run()`(24-25) / `main()`(87-96) |
| 代码位置 | release.yml:5-12（`on:`；`tags: ['v*']` 在 L7）、14-15（`permissions: contents: write`）、43-45（`ref="${{ github.event.inputs.tag \|\| github.ref_name }}"` 与 `echo "tag=$ref"`）、60（`python package.py ${{ steps.ver.outputs.version }}`）、68-86（上传段；**全文无 `go test` / `go vet` / `gofmt` 任何一步**）；package.py:26（`shell=(os.name == "nt")`）、116-122（`[makensis, f"/DAPP_VERSION={version}", …]` 走 `shell=True`） |
| 描述 | ① **tag 可以指向任意 commit，且 CI 不在 tag 上运行**（ci.yml 只有 `push: branches:[main]` 与 `pull_request`）→ `git tag v9.9.9 <任意未过检的 commit> && git push --tags` 就会把一个**从未跑过测试**的构建发布出去。C6 的 RP-073 成立，我确认其机制并补充"CI 不会在 tag 上触发"这一关键细节。② 发布产物**无 Authenticode 签名**（全仓 `grep` 无 `WinVerifyTrust`/签名步骤），用户无法验证 exe 来源。③ `${{ … }}` 直接写进 `run:` 的 shell 与 `package.py` 的 argv：git ref 允许 `&`、`$`、`"`、`;` 等字符（只禁空格、`~^:?*[\`、`..`、`@{`、结尾 `.`、`.lock`），如 `v1.0&calc` 会在 cmd.exe 里断句。 |
| 触发条件 | ③ 需要能推 tag 的权限（GitHub 上 = write）。②①同理需要 write（或 workflow_dispatch 触发权）。 |
| 实际影响 | 在"已有 write 权限"的前提下**没有额外收益**（能推 tag 就能推代码），所以定为 P3；但它是"发布链路执行仓库内可控字符串"的模式，一旦将来出现"允许外部贡献者打 tag"或"允许非 write 角色触发 workflow_dispatch"，立刻变成 P1。无签名的实际影响更直接：用户无法区分官方包与仿冒包，SmartScreen 会拦截首次运行。 |
| 根因 | 发布与验证解耦；把 ref 名当可信输入。 |
| 修复建议 | (a) release.yml 第一步加 `go test ./...` + `go vet ./...`，或改为"CI 通过后由 CI 触发 release"（`workflow_run` + 校验 conclusion）；(b) 用 `env:` 传 tag 而不是 `${{ }}` 直插 shell（`TAG: ${{ … }}` + `"$TAG"`）；`package.py` 里对 version 加 `re.fullmatch`（`gen-resources.py` 已有这个良好实践，可直接复用）；(c) 加 Authenticode 签名 + 在 Release 页发布 `.sig`。 |
| 测试方案 | 用 `act` 本地跑一次 tag 触发的 release，断言存在 test 步骤；用 `v1.0&echo%20pwned` 的 tag 验证修复后不会执行额外命令（`%20` 不含空格但会被 cmd 解释，注意 git ref 允许 `%`）。 |
| 置信度 | **高**（静态可确认"无测试步骤"）；注入的**可利用性**受"需 write"限制 |
| 备注 | 与 C6 重合：RP-073（确认，并补充"CI 不在 tag 上运行"）。 |

### A4-06（P3）第三方 Actions 全部 tag 固定而非 SHA；`npm ci` 会执行 PR 修改的 lockfile 里的 postinstall；`setup-go cache: true`

| 字段 | 内容 |
|---|---|
| 文件 | `.github/workflows/ci.yml`、`.github/workflows/release.yml` |
| 代码位置 | ci.yml:15/17/22（`actions/checkout@v4`、`actions/setup-go@v5`、`actions/setup-node@v4`）、29-34（`npm ci` 在 PR 上下文执行）；release.yml:24/28/33（同三个 action） |
| 描述 | ① 6 处 `uses:` 全部是**可变 tag**，不是 commit SHA。对官方 action 而言 tag 被移动的攻击需要 GitHub 官方仓库被攻陷（低概率、高影响）；但对本项目而言，改成 SHA 是零成本的确定性提升。② 无 `actions/upload-artifact`/`download-artifact`，**不存在跨 job 传递可执行文件的投毒面**。③ 未使用 `softprops/action-gh-release`（用 `gh release upload` + `GITHUB_TOKEN`），无第三方发布 action。④ `npm ci` 在 `pull_request` 上会执行**PR 修改过的 lockfile** 里任何新依赖的 `postinstall` —— 即"PR → 在 runner 上执行任意代码"。影响被两点限制：runner 是一次性 `windows-latest`；`ci.yml` **没有 `permissions:` 块**，PR 来自 fork 时 `GITHUB_TOKEN` 是只读且无 secrets。⑤ `setup-go`/`setup-node` 的 `cache: true`：GitHub 的缓存作用域按 ref 隔离（PR 的缓存只有该 PR 的 merge ref 能恢复），PR **无法**污染 main 的缓存，风险低。 |
| 触发条件 | ④ 任何 fork PR。 |
| 实际影响 | ④ 的最坏结果是"PR 作者在自己的 PR 构建里执行代码"（本就能做到，因为 PR 作者控制被测代码），**不构成对他人的影响**；真正的风险在于若将来加 `pull_request_target` 或给 PR job 加 secrets/write 权限，这条会立刻变成 P0。 |
| 修复建议 | (a) `permissions: contents: read` 显式写进 `ci.yml`；(b) 三个 action 固定到 SHA（可加注释写版本号）；(c) 若担心 postinstall，加 `npm ci --ignore-scripts`（本项目前端只依赖 react/vite，通常可行，需实测 `esbuild` 是否依赖 postinstall——`esbuild` 确实用 postinstall 装二进制，需保留）。 |
| 测试方案 | 静态检查：`grep -n "uses:" .github/workflows/*.yml` 全部匹配 `@[0-9a-f]{40}`。 |
| 置信度 | **高** |

### A4-07（P3）构建工具链未固定：`go.mod` 声明 `1.26.0`、CI 装 `1.26`、本机是 `1.27.3`，`GOTOOLCHAIN=auto` 会自行下载；`go run …goversioninfo@v1.7.0` 不进 `go.sum`

| 字段 | 内容 |
|---|---|
| 文件 | `go.mod:3`、`.github/workflows/*.yml`、`scripts/gen-resources.py:21` |
| 代码位置 | `go 1.26.0`；ci.yml:18-20 `go-version: '1.26'`；release.yml:28-30 同；gen-resources.py:21 `TOOL = "github.com/josephspurrier/goversioninfo/cmd/goversioninfo@v1.7.0"`、L54 `["go","run",TOOL,…]` |
| 描述 | `go.mod` 的 `go 1.26.0` 是**最低要求**，不是版本锁。`GOTOOLCHAIN=auto`（默认）在工具链低于要求时会**自动从 proxy 下载**，高于要求时直接用本机版本——所以"本地全绿 → CI 全绿 → 发布包"三段可能跑在 1.26.x / 1.26.y / 1.27.3 三个不同编译器上，产物不可复现，且任何一个被投毒的 Go 发行版都会被接受。`go run pkg@version` 这种形式**不写入任何 lockfile**（`go.sum` 里没有 goversioninfo 及其 6 个依赖），其完整性只依赖 `sum.golang.org` 的 checksum DB。 |
| 触发条件 | 工具链自动切换 / 上游 Go 发行物被投毒（低概率）。 |
| 实际影响 | 产物不可复现（无法从 tag 复算出与发布包一致的字节），排障困难；供应链上多了一个"构建期从网络拉取并执行"的环节。 |
| 修复建议 | `go.mod` 加 `toolchain go1.26.x`；CI 用完整版本号（`'1.26.3'`）；`gen-resources.py` 的 TOOL 改为 `tools.go` 或 commit 过的 `go.mod` 依赖，让 `go.sum` 覆盖它。 |
| 测试方案 | 静态：`grep toolchain go.mod`；CI 打印 `go version` 并断言等于期望。 |
| 置信度 | **高** |
| 备注 | 不改变 C6 的 RP-017 结论（`-tags production` 缺失）。**额外回答任务书问题：CI 发现不了 RP-017 的差异**——ci.yml 的 `go build` 同样没有 `-tags production`（ci.yml:67），与 `package.py` 的 `go build` 一致地"错"，且没有任何测试断言构建标签存在。 |

### A4-08（P3）发布包内嵌的 geo 数据哈希策略为 `warn`：geoip.metadb / geosite.dat 的实际内容不强制校验

| 字段 | 内容 |
|---|---|
| 文件 | `assets/manifest.json`、`scripts/fetch-assets.py`、`.github/workflows/release.yml` |
| 代码位置 | manifest：`assets/mihomo.exe`=`strict`、`assets/wintun.dll`=`strict`、`assets/geo/geoip.metadb`=`warn`、`assets/geo/geosite.dat`=`warn`；fetch-assets.py:68-84（`policy_of` → `warn` 时打印"按策略放行"并 `return 0`）、L203-206（已存在且哈希不同 + warn → 直接沿用本地文件）；release.yml:63（`python scripts/fetch-assets.py --download`） |
| 描述 | `mihomo.exe` 与 `wintun.dll` 是 strict——**这两条决定了"内置内核本身不可被投毒"，很好**。但两个 geo 数据文件（合计十几 MB，被 `go:embed` 进发布包）只告警。它们来自 `MetaCubeX/meta-rules-dat` 的 `latest` 标签（每天变），设计上确实无法固定哈希；但后果是：**发布流水线会接受"上游 latest 标签下任意字节"**。geo 数据是纯数据（MaxMind DB / V2Ray dat 格式），被内核解析——理论上存在解析器漏洞面，但不是直接代码执行。 |
| 触发条件 | `meta-rules-dat` 仓库或其 GitHub 账号被投毒/接管。 |
| 实际影响 | 恶意 geo 数据 → 分流规则被篡改（把本该直连的域名导向代理，或把代理流量导向直连），属"正确性/隐私"级影响；若解析器有内存漏洞则上升。 |
| 修复建议 | (a) 把 geo 也改为 strict 并在**每次发布时**同步更新 manifest（发布本来就要人审一次）；(b) 或锁定到具体 release tag 而不是 `latest`；(c) 至少在 CI 里打印 geo 的实际 sha256 并附在 Release notes，让用户可复算。 |
| 测试方案 | 静态：断言发布流程 `--download` 的返回码在 warn 分支下也反映"哈希已变化"。 |
| 置信度 | **高** |

### A4-09（P3）版本门禁在"内核未运行"时整体失效，且可被自定义内核上报的版本号反向利用

| 字段 | 内容 |
|---|---|
| 文件 | `service.go`、`internal/kernel/update.go` |
| 函数 | `UpdateCore`(3412-3426) / `CheckUpdate`(193-224) / `Status` |
| 代码位置 | service.go:3412（`kernel.CheckUpdate(s.Status().Version, …)`）、3418-3420（`if info.Current != "" && !info.HasUpdate`）、update.go:203-214（`cur` 取自传入值，为空则 `hasUpdate=false`）、update.go:210-211（`compareSemver`） |
| 描述 | ① **纠正 C6 的一个前提**：`versionNewer` **不是**只在 UI 层——`CheckUpdate` 在 kernel 包内用 `compareSemver` 算出 `HasUpdate`，`UpdateCore` 用 `info.HasUpdate` 做后端门禁。所以"降级到旧版"在正常情况下被阻止。② 但门禁的两个缺口：(a) `info.Current == ""`（内核未运行/API 不可达）时**整条门禁被跳过**，此时可以安装 `api.github.com` 报的任何版本——包括比已安装版本更旧的（若 GitHub 的 `latest` 因任何原因回退，或用户在"内核未启动"状态下反复升级）；(b) `cur` 来自**正在运行的 mihomo 的 `/version` API**，而 A4-01 允许一个攻击者 PE 冒充内核并上报 `v99.99.99` → `HasUpdate=false` → **安全更新被永久阻断**（攻击者可以钉住一个有已知漏洞的版本）。 |
| 触发条件 | (a) 用户在内核未启动状态点升级；(b) 已植入的自定义内核。 |
| 实际影响 | (a) 极低：`info.URL` 仍来自官方 latest，最坏是"装了一个和当前相同或更旧的官方版本"，且 `.bak` 保留旧版；(b) 属于 A4-01 的次级影响（攻击者已提权，无需再阻断更新）。 |
| 根因 | 把"当前版本"的唯一来源交给被校验对象自身。 |
| 修复建议 | 版本号也持久化一份到 `core-upgrade.json`（或独立的 `core-version.json`，由升级流程写入并随内核一起校验），`CheckUpdate` 以磁盘记录为第一来源、API 为第二来源；`Current == ""` 时应要求显式确认而不是静默放行。 |
| 测试方案 | 单测：`UpdateCore` 在 `Status().Version == ""` 时传入一个 `latest < 已安装` 的 JSON，断言修复后拒绝。 |
| 置信度 | **高**（静态）；触发概率：低 |

---

## 3. 升级崩溃点矩阵

### 3.1 `installBinary` 六个崩溃点（update.go:641-712）

前提：`bin/mihomo.exe` 为当前生效内核；`X` = 新内核；首次升级时无 `.core_custom`、无 `.bak`。

| # | 崩溃位置（精确行） | 磁盘状态 | 下次启动 `EnsureBinary` 行为 | 可恢复 |
|---|---|---|---|---|
| C1 | **备份前** L650 之前 | 一切不变 | 无标记则哈希比对（相同→跳过）；有标记则采用 | 是（无损） |
| C2 | **备份中** L652 `copyFileAtomic` 内（tmp 已建、未 rename） | 多出 `bin/.mihomo.exe.bak.tmp-XXXX`；`mihomo.exe` 完整旧版；`.bak` 为上一版（首次升级则不存在） | L919 `cleanupUpgradeTemps` 删除孤儿 → 用旧版 | 是（无损） |
| C3 | **临时文件写入中** L660-683 | 多出 `bin/.mihomo-download-XXXX`（可能半截）；目标仍是旧版 | 清理 `.mihomo-download-*` → 用旧版 | 是（无损） |
| C4 | **替换前** L684-686（tmp 已 `Sync`+`Close`，未 `Rename`） | 同上（完整的新内核躺在临时文件里） | 清理临时文件 → 用旧版；下载的内容被丢弃 | 是（升级丢失，需重新点一次） |
| C5 | **替换后、标记前** L689-691 | `mihomo.exe` = **X**；`.bak` = 旧版；`.core_custom` 状态取决于是否首次升级 | **首次升级**：无标记 → `IsCustomCore`=false → 哈希(X) ≠ 哈希(embedded) → **用内置内核覆盖 X**（update.go:949-980）→ 升级被静默丢弃，但系统可用<br>**非首次升级**（标记已存在）：仍采用 **X**，直接生效，只是缺 `core-upgrade.json` 记录 | 是（但结果不同） |
| C6 | **标记后** L700-711（`markCustom` 已成功，`m.exePath/lastBackup` 未设） | `mihomo.exe`=X、`.bak`=旧版、`.core_custom` 存在 | 采用 X，正常运行；`lastBackup` 丢失（只影响同进程回滚，进程已死） | 是（无损） |

补充（任务书未点名但同属 `installBinary`）：

| # | 位置 | 磁盘状态 | 下次启动 | 可恢复 |
|---|---|---|---|---|
| C5b | `markCustom` 内部崩溃（原子写，在 `atomicWriteBytes` 的 tmp 阶段） | `mihomo.exe`=X、`.bak`=旧版、多出 `bin/..core_custom.tmp-XXXX`、无标记 | 同 C5「首次升级」→ 内置覆盖 X；孤儿由 L995 清理 | 是 |
| C5c | `markCustom` 返回错误（L692 分支）→ `restoreFromBackup` 也失败 | `mihomo.exe`=X（未回滚成功）、无标记、`.bak`=旧版 | 同 C5「首次升级」→ 内置覆盖 X（**用户的"升级失败"最终变成"变回内置"**，语义正确） | 是 |

**结论**：六个点全部可自愈，唯一"有代价"的是 C5（首次升级被静默丢弃）。**不存在"两处都不可用"的窗口**——`Rename` 的原子性 + 内置内核兜底保证了这一点（这部分 C3 的修复是真实有效的）。

### 3.2 `UpdateCore` 进程级崩溃点（service.go:3407-3514）

| # | 位置 | 磁盘/系统状态 | 下次启动 | 可恢复 |
|---|---|---|---|---|
| U1 | 下载中（3457） | 无任何落盘（`fetchCoreZip` 纯内存，update.go:539-561）；内核仍在跑 | 正常 | 是 |
| U2 | `StopKernel` 成功、`InstallCore` 前（3464-3468） | 内核已停、系统代理已还原；`bin/` 不变 | 正常启动，但系统代理保持关闭（用户意图丢失，见 C6 A4 表 S4） | 部分 |
| U3 | `InstallCore` 成功后、`RestartKernel` 前（3468-3483） | 同 C6；服务处于停止状态 | 采用 X（若有标记）或回退内置 | 是 |
| U4 | `RestartKernel` 失败 → 回滚中（3488） | 见 C6 A4-02（RP-013）：若回滚也失败，进入"PE 合法但起不来"的僵局 | **不可自愈**（只能手动"回退内置"） | **否** —— 与 C6 重合：RP-013 |

### 3.3 临时文件清理覆盖核对

| 生成点 | 临时文件名实际形态 | 在 `binDir` | 被 `cleanupUpgradeTemps` 覆盖 |
|---|---|---|---|
| `installBinary`(660) `CreateTemp(binDir,".mihomo-download-*")` | `.mihomo-download-<rand>` | 是 | ✅ L994 |
| `EnsureBinary`(950) `CreateTemp(binDir,".mihomo-embed-*")` | `.mihomo-embed-<rand>` | 是 | ✅ L994 |
| `copyFileAtomic`(817) 备份 `.bak` | `.mihomo.exe.bak.tmp-<rand>` | 是 | ✅ L995 |
| `atomicWriteBytes`(854) 恢复 `mihomo.exe` | `.mihomo.exe.tmp-<rand>` | 是 | ✅ L995 |
| `atomicWriteBytes`(854) 写 `.core_custom` | `..core_custom.tmp-<rand>` | 是 | ✅ L995 |
| `atomicWriteBytes`(854) 写 `core-upgrade.json` | `..core-upgrade.json.tmp-<rand>` | **否（在 dataDir）** | ❌ **A4-04** |
| `writeFileAtomic`(service.go) 写 `app-state.json` 等 | `.app-state.json.tmp-<rand>` | 否（dataDir） | ❌（同上，影响可忽略） |

### 3.4 并发两次 `UpdateCore` 的落盘序列（问题 8）

| 时刻 | A | B | 磁盘 |
|---|---|---|---|
| t1 | `copyFileAtomic(old → .bak)` | | `.bak`=old, target=old |
| t2 | `Rename(tmpA → target)` | | target=new1 |
| t3 | | `copyFileAtomic(new1 → .bak)` | **`.bak`=new1**（原始 old 丢失） |
| t4 | | `Rename(tmpB → target)` | target=new2 |
| t5 | A `RestartKernel` 失败 → `RollbackBinary()` → `restoreFromBackup(.bak)` | | target=**new1**（一个用户从未选择的版本） |

- `.bak` **会被第二次备份覆盖成"新内核"**，原始回滚点永久丢失。
- `lastBackup` 由最后成功者写入 → `RollbackBinary` 回滚到谁，取决于交错顺序，语义不确定。
- `LastBackupPath()` 生产零读者；`LastUpgradeRecord()` 生产零读者（实测 grep）。重启后 `lastBackup=""` → `RollbackBinary` 返回 `"没有可用的旧内核备份"`（update.go:720-722）——**C6 说"重启后不可用"成立，我独立确认**。
- 可达性：UI 按钮在升级期间 `disabled`（SettingsPanel.tsx:642），但后端无 `TryLock`（`DownloadCore`/`InstallCore` 都不取 `lifeMu`）。与 C6 重合：A4-12（未单列）。

---

## 4. Actions 盘点表

### 4.1 `uses:` 全量（共 6 处，2 个 workflow）

| Workflow | 位置 | `uses` | 版本形态 | SHA 固定 | 该 job 的权限 | 风险 |
|---|---|---|---|---|---|---|
| ci.yml | 15 | `actions/checkout@v4` | 可变 tag | ❌ | ci.yml **无 `permissions:` 块** → 继承仓库默认（fork PR 只读） | 低（官方 action；tag 可被移动） |
| ci.yml | 17 | `actions/setup-go@v5` | 可变 tag | ❌ | 同上 | 低；`cache: true`（PR 缓存按 ref 隔离，无法污染 main） |
| ci.yml | 22 | `actions/setup-node@v4` | 可变 tag | ❌ | 同上 | 低；`cache: npm` 同上 |
| ci.yml | 75/77/82 | `actions/checkout@v4`、`setup-go@v5`、`setup-node@v4`（race job） | 同上 | ❌ | 同上 | 同上 |
| release.yml | 24 | `actions/checkout@v4` | 可变 tag | ❌ | **`contents: write`**（workflow 级） | 中：write 权限 + `ref:` 取自 tag 输入 |
| release.yml | 28/33 | `actions/setup-go@v5`、`actions/setup-node@v4` | 可变 tag | ❌ | `contents: write` | 同上 |

- **无** `pull_request_target`（`grep -rn pull_request_target .github/` 零命中）。
- **无** `actions/upload-artifact` / `download-artifact` → 不存在"跨 job 传递可执行文件"的投毒面（打包与上传在**同一个 job** 内完成）。
- **无** 第三方 release action（`softprops/action-gh-release` 零命中）；上传用 `gh release upload --clobber`（release.yml:86）。
- `ci.yml` 对 PR 会执行 PR 的代码（`npm ci` + `npm run build` + `go build` + `go test`），但 **job 无任何 secret、token 为只读、runner 是一次性的**。

### 4.2 `ci.yml` 门禁清单（回答问题"CI 能否发现问题"）

| 门禁 | 存在 | 位置 | 备注 |
|---|---|---|---|
| `npm ci` + `npm run lint` + `npm run build` | ✅ | ci.yml:29-34 | |
| `go vet ./...` | ✅ | ci.yml:42 | |
| **`gofmt -l` 失败即退** | ✅ | ci.yml:44-53（`shell: bash`，显式 `exit 1`） | 任务书问的这条**存在**；`git log` 里 `85bd108 修 gofmt 检查：注释块与函数错位` 是"为过门禁而调整注释块位置"，非关闭门禁 |
| `go test ./...` | ✅ | ci.yml:56 | |
| `go test -tags repro ./...` | ✅ | ci.yml:60 | 非 `-race`（C6 RP-025） |
| `go test -race ./...` | ✅（独立 job） | ci.yml:102 | 需 MinGW |
| **`-tags production` 断言** | ❌ | — | 与 `package.py` 同样缺失 → **CI 发现不了 RP-017** |
| **`-tags realkernel` 集成测试** | ❌ | — | RP-073 的另一半 |
| **`govulncheck` / `staticcheck` / `golangci-lint`** | ❌ | — | C6 RP-024 |
| 构建产物与发布产物一致性 | ❌ | — | release.yml 完全不跑 ci.yml 的任何一步 |

---

## 5. 依赖清单与约束情况

### 5.1 Go（`go.mod` / `go.sum`）

| 模块 | 版本 | 直接/间接 | `go.sum` 有 h1 | 备注 |
|---|---|---|---|---|
| `github.com/oschwald/maxminddb-golang` | v1.13.1 | 直接 | ✅ | geoip 解析 |
| `github.com/wailsapp/wails/v3` | v3.1.0 | 直接 | ✅ | 唯一的大依赖面 |
| `golang.org/x/sys` | v0.48.0 | 直接（+ v0.1.0 的 go.mod） | ✅ | |
| `gopkg.in/yaml.v3` | v3.0.1 | 直接 | ✅ | **唯一的解析库**，未见 yaml.v2/gjson/mapstructure 等替代 |
| `github.com/coder/websocket` | v1.8.14 | 间接 | ✅ | |
| `github.com/ebitengine/purego` | v0.11.1 | 间接 | ✅ | |
| `github.com/go-ole/go-ole` | v1.3.0 | 间接 | ✅ | |
| `github.com/godbus/dbus/v5` | v5.2.2 | 间接 | ✅ | Linux 相关，Windows 构建不参与但仍在 sum |
| `golang.org/x/term` | v0.46.0 | 间接 | ✅ | |
| `github.com/stretchr/testify` / `davecgh/go-spew` / `pmezard/go-difflib` / `gopkg.in/check.v1` | — | 测试间接 | ✅ | |

- **`replace` 指令：0 条**（`grep -c replace go.mod` = 0）→ 不存在"指向本地目录/分支"的隐患。
- `go.sum` 27 行 = 13 个模块 + 1 个额外的 `x/sys v0.1.0/go.mod`；`go.mod` 中出现的每个模块+版本在 `go.sum` 中都有对应行 → **无缺失**。
- `go 1.26.0`（无 `toolchain` 行）→ 见 A4-07。
- 未引入 `// indirect` 之外的任何可疑包；未发现 typosquat（模块路径均为主流、可核对）。

### 5.2 前端（`frontend/package.json` / `package-lock.json`）

| 项 | 结果 |
|---|---|
| `lockfileVersion` | **3** ✅ |
| `packages` 条目 | 53 |
| 缺 `integrity` 的条目 | **0** ✅（全部 `sha512-…`） |
| `resolved` 全为 registry.npmjs.org | ✅（未见 `npm:`/`git:`/`file:` 协议别名） |
| `package.json` 用 `^` 范围 | 是（`react ^18.2.0` 等）——但所有安装路径（`npm ci`、`build.ps1` 的 `npm ci` 分支）都以 lock 为准，**行为一致**；仅当 `package-lock.json` 被删时 `build.ps1` 会退化为 `npm install`（此时 `^` 生效，不可复现）——属理论情况 |
| `@wailsio/runtime` | `3.1.0`（**精确版本，无 `^`**）✅ 与 Go 侧 `wails/v3 v3.1.0` 对齐 |

### 5.3 构建期工具 / 基础镜像（不进 lockfile 的部分）

| 工具 | 固定方式 | 风险 |
|---|---|---|
| `goversioninfo@v1.7.0`（`go run`） | 模块版本固定，但**不入 `go.sum`** | 中低（依赖 sum.golang.org） |
| `golang:1.26-trixie`（Dockerfile.cross:17） | tag，非 digest | 低（仅交叉编译辅助，发布不用） |
| `golang:alpine` / `gcr.io/distroless/static-debian12`（Dockerfile.server:16-17） | tag，非 digest | 低（server 模式，发布不用） |
| `garble v0.16.0` | 版本固定 | 低（默认不启用） |
| `mingw`（ci.yml `choco install mingw`） | **未固定版本** | 低（仅 `-race` job，可影响测试结果不可影响发布产物） |
| `curl`（fetch-assets.py 优先使用） | 系统自带 | 低 |
| 内嵌资源（`assets/*`） | strict sha256（geo 为 warn） | 见 A4-08 |

---

## 6. 已排除的疑点（逐条给依据）

### 6.1 问题 1：8 种白名单绕过 —— **全部失败**（`%TEMP%` 下用 `net/url` 实测）

复刻 `validateDownloadURL` 的判定（`u.Scheme=="https"` + `allowed[u.Hostname()]`）后实测：

| 构造 | `url.Parse` 结果 | `Hostname()`（小写） | 是否通过 |
|---|---|---|---|
| `https://github.com@evil.com/x`（userinfo 混淆） | Host=`evil.com` | `evil.com` | ❌ 拒绝 |
| `https://evil.com#@github.com`（fragment 混淆） | Host=`evil.com` | `evil.com` | ❌ 拒绝 |
| `https://github.com.evil.com/x`（后缀） | Host=`github.com.evil.com` | `github.com.evil.com` | ❌ 拒绝 |
| `https://GITHUB.COM/x`（大小写） | Host=`GITHUB.COM` | `github.com` | ✅ **通过**（但连的确实是 github.com，无收益） |
| `https://github.com:8443/x`（端口） | Host=`github.com:8443` | `github.com` | ✅ **通过**（连 github.com:8443，攻击者无法控制） |
| `https://github.com/../..//evil` | Host=`github.com`, Path=`/../..//evil` | `github.com` | ✅ **通过**（请求仍发往 github.com，Go 不做路径归一，无穿越） |
| `https://gіthub.com/x`（西里尔 `і`, U+0456） | Host=`gіthub.com`（**url.Parse 不做 IDNA 归一**） | `gіthub.com` | ❌ 拒绝 |
| `https://github.com./x`（末尾点） | Host=`github.com.` | `github.com.` | ❌ 拒绝 |
| `https://github.com\@evil.com/x` | **parse error**（invalid userinfo） | — | ❌ 拒绝 |
| `https://github.com%40evil.com/x` | **parse error**（invalid URL escape） | — | ❌ 拒绝 |
| `https://user:pw@github.com/x` | Host=`github.com` | `github.com` | ✅ 通过（正常） |
| `https:github.com/x`（无 `//`） | Host=`` | `` | ❌ 拒绝 |
| **`https://gh-proxy.com/https://evil.example/x.zip`** | Host=`gh-proxy.com`, Path=`/https://evil.example/x.zip` | `gh-proxy.com` | ✅ **通过** ← **唯一的真实绕过形态** |

**关键结论**：路径层校验是"host 精确匹配 + 小写归一"，写得比常见实现更严（例如它天然免疫 `%40`/`%2e` 编码混淆，因为 `url.Parse` 直接报错）。**唯一缺陷是"把 `gh-proxy.com` 这种"代理任意 URL"的服务当成普通白名单主机"**，这让 `u.Path` 里的绝对 URL 成了第二跳。但这一点**只有在 URL 来自被伪造的 JSON 时才有意义**（见 6.7）。

### 6.2 问题 2：校验对象与实际执行文件是否一致 —— **一致，且不存在"校验 A 用 B"**

调用链逐字节核对：

1. `fetchCoreZip` 把响应体累积到 `bytes.Buffer`（update.go:539-549）→ 返回 `data []byte`（唯一的一副本）；
2. `wantSize` 与 `len(data)` 比（L608）；
3. `sha256.Sum256(data)` 与 `wantDigest` 比（L615-617）；
4. `extractMihomo(data)`（L622）→ `zip.NewReader(bytes.NewReader(data), len(data))`，**同一份字节**；
5. `validatePE(exe)`（L626）→ `installBinary(exe)`（service.go:3468）→ 写盘。

**中间没有任何一次"重新落盘再读回"**，所以不存在"校验对象与执行对象不同"的经典问题。C6 的判断成立。

**解包后确实零二次校验**：`extractMihomo` 不校验大小/摘要/条目数，直接 `io.ReadAll(io.LimitReader(rc, 200<<20))`。`validatePE` 只查 `len>=0x40`、`MZ`、`e_lfanew ∈ (0, len-4]`、该处 `PE\0\0`——**约 68 字节的最小伪造即可通过**（实测逻辑：`off=0x40` 时需 `len>=0x44`）。它挡不住任何有意的伪造，只能挡"解包错了文件"。

**"第一条 `mihomo*.exe`"的顺序问题**：`zip.Reader.File` 的**顺序 = 中央目录顺序**，即 zip 写入者完全控制；`pickWindowsAsset` 只保证"下载的是名字含 windows/amd64/compatible 的 zip"，不保证 zip 内部结构。所以理论上可以构造一个"两个 `mihomo*.exe`、第一个是恶意"的 zip。**但对攻击者无意义**：如果他能提供 zip，他就能提供匹配的 `digest`（因为 digest 与 URL 同源，见 A4-02）——那第一个条目是不是恶意根本不重要。反之，若 digest 来自可信源（官方），他不可能造出匹配的 zip（需要 sha256 碰撞）。**结论：仅理论问题，不构成独立缺陷**；但它是"为什么必须把摘要锚定到可信源"的又一个理由。

### 6.3 问题 3：Zip Slip —— **结构上不可能**

`grep -rn "zip\." --include=*.go . | grep -v _test` → **仅 `internal/kernel/update.go:891`**（`zip.NewReader`）。`extractMihomo` 之后只做 `f.Open()` + `io.ReadAll`，**没有任何 `filepath.Join(dir, f.Name)` 或 `os.Create`**。落盘目标路径永远是 `filepath.Join(m.dataDir,"bin","mihomo.exe")`（常量）。`f.Name` 只用于 `filepath.Base` + 前缀/后缀匹配，**从不参与路径构造**。

`filepath.Base` 的行为（Windows）：`..\..\evil.exe` → `evil.exe`；`C:\mihomo.exe` → `mihomo.exe`（能通过前缀匹配，但内容仍只读进内存）；`\\?\C:\mihomo.exe` → `mihomo.exe`；含 NUL 的 `mihomo\x00.exe` → `mihomo\x00.exe`（前缀匹配失败，被跳过）。**无论哪种，都没有路径被使用**。

同一结论适用于 `scripts/fetch-assets.py`：它用 `zipfile.ZipFile(...).read(member)` **按名字取内容到内存**（L196-199），不做 `extractall` → 无 Zip Slip。

### 6.4 问题 4：符号链接

- **zip 侧**：`grep "ModeSymlink\|f.Mode()"` **零命中**，且不落盘 —— 无需关心条目类型，**无风险**（不是"忘了检查"，而是"不需要检查"）。
- **`os.Rename` 与 symlink/junction**：Windows 上 `os.Rename` → `MoveFileExW(MOVEFILE_REPLACE_EXISTING)`，作用对象是**目录项本身**（reparse point），不会跟随到 link target。因此"把 `bin/mihomo.exe` 换成指向别处的 symlink，让安装写到系统目录"这条路不成立——安装只会**替换掉那个链接**，写不到目标。
- **`bin/` 可被普通用户替换吗**：`%APPDATA%\RoutePilot\bin` 属于当前用户，中完整性进程**完全可写**。这不是 symlink 问题，而是 A4-01 的前提。与 Agent 1 的交叉：Agent 1 看的是"文件系统权限面"，我这里的判断是——**权限本身符合 Windows 常规（用户目录归用户），问题在于"把可执行代码放在这里、然后以更高权限执行它"**。

### 6.5 问题 5：旧版本降级 —— 后端**确实**强制了，但有两个缺口

- **纠正 C6 的前提**：`versionNewer`(update.go:426-429) 与 `compareSemver`(350-423) 在 kernel 包内；`CheckUpdate`(193-224) 用它们算出 `HasUpdate`；`UpdateCore`(service.go:3418-3420) 用 `info.HasUpdate` 做**后端**门禁。所以"版本比较只在 UI 层"**不成立**。
- `UpdateCore` 还会拒绝与 `info.URL` 不一致的入参（service.go:3421-3423）→ **前端无法注入任意 URL**（这条也纠正了"用户/前端传入任意 URL"的假设）。
- 两个缺口见 **A4-09**（`Current==""` 时门禁失效；自定义内核可伪造版本号）。

### 6.6 问题 7（断电）与问题 8（并发）的已排除部分

- **不会出现"半替换"**：`replaceFileWithRetry`(797-806) 直接 `os.Rename` 覆盖，**不再先删后改名**（update.go:974-975 的注释明确说明这是 C3 的修复），崩溃只可能"全旧/全新"。
- **备份先于替换且已 fsync**：`copyFileAtomic` 的 `tmp.Sync()` 在 `Rename` 之前（L835-841），`installBinary` 的备份在 L650-657 先于 L660 的临时文件。目录未 fsync 的问题归 C6 A4-11（我不重复）。
- **临时名唯一**：全部 `os.CreateTemp`（update.go:660/817/854、service.go:2046、gen.go:428）→ 文件系统层面不会冲突。
- **并发不会产生 0 字节内核**：`Rename` 原子 + 唯一临时名；最坏是 `.bak` 语义错乱（§3.4）。

### 6.7 **RP-002 的独立复核与定级：P1 → P2**

**我推翻的是 C6 的"机制"，保留的是 C6 的"缺陷"。**

C6 的原始论证链是："白名单只看 host → 可用 `https://gh-proxy.com/https://<任意>` 下载任意主机 → RCE"。我逐项检验：

| 环节 | 我的结论 | 依据 |
|---|---|---|
| 摘要与 URL 同源，摘要不能证明来源 | **成立（缺陷真实存在）** | update.go:59-66/615-620，同一份 JSON |
| 代码注释"镜像伪造不出匹配的摘要" | **错误** | update.go:40-42 |
| 嵌套 URL 能通过白名单 | **成立** | §6.1 实测 |
| 嵌套 URL 是**必要条件** | **不成立** | 攻击者用自己的 GitHub 仓库发 release 即可满足任何"只允许 github.com"的白名单，成本≈0 |
| 嵌套 URL 是**充分条件** | **不成立** | 还要能伪造 JSON |
| 伪造 JSON 需要什么 | **控制 `gh-proxy.com`（运营方/被攻陷），或拥有用户信任的根 CA（MITM）** | update.go:45/127；JSON 请求连 `CheckRedirect` 都没有，但 TLS 仍要求该域名证书 |
| 纯网络、无凭证的攻击者能否触发 | **不能** | 需先具备上述能力之一 |

**成本/收益**：
- 若攻击者是 `gh-proxy.com` 的运营方：成本 = 改一份 JSON（0 元、0 技术门槛），收益 = 全体 RoutePilot 用户的管理员 RCE。**这是真实的供应链信任集中**，但由于"要求某个具名第三方主动作恶/被攻陷"，属**需要特定前置能力**的路径。
- 若攻击者走 MITM：需要先在用户机器装根证书（等价于已有端点控制权），此时他本可直接改 `api.github.com` 的响应，**镜像的存在与否不改变结论**。
- `gh-proxy.com` 是匿名运营的公共加速代理（见注释 update.go:456-458、479-484），其可信度**低于** GitHub 官方 API —— 把一个"匿名第三方"提升为"升级信任根"，这是设计缺陷而非实现 bug。

**定级：P2。** 理由一句话：**缺陷真实（摘要与来源同源 + 注释的安全论断是错的 + 白名单给了虚假的安全感），但触发它必须先控制一个具名第三方镜像或持有受信 CA，不满足 P1 所需的"可被无凭证攻击者利用"门槛。** 同时明确：**C6 提出的修复方向（把镜像从 JSON 入口降级为产物下载通道，最终引入签名）是正确的，且属于"低成本、高收益"——一行删除即可把本条彻底消除。** 若维护者决定保留镜像作为 JSON 入口，则应把它标注为"已接受的风险"并在 UI 明示，否则本条应重新升为 P1（因为那是"明知有洞仍保留"）。

补充两个 C6 没提的同源问题：
1. `fetchLatestFrom` 用裸 `&http.Client{}`（update.go:127），**JSON 请求的重定向完全不受白名单约束**——产物下载有 `CheckRedirect`（L509-514），JSON 反而没有。若 `api.github.com` 被 302 到任意主机（需要 MITM），JSON 就被替换。修复成本 3 行。
2. `repoAPIEndpoints` 里两个入口的返回**不做交叉校验**（例如"两个入口的 `tag_name`/`digest` 必须一致"），否则即使镜像被控，也能被官方入口发现。这是一个便宜且有效的加固。

### 6.8 其他已排除项

| 疑点 | 结论与依据 |
|---|---|
| `DownloadAndReplace` 是否在生产路径 | **否**（仅 `upgrade_test.go:151` 调用）。生产是 `DownloadCore` + `InstallCore` 两段式，好处是下载期间不断网（service.go:3429-3462） |
| 前端能否注入任意下载 URL | **不能**（service.go:3421-3423 强制 `url == info.URL`），且 `url==""` 也无法绕过后续逻辑 |
| 是否可在 zip→exe 之间"换文件" | 不能，全程内存单副本（§6.2） |
| `EnsureBinary` 会不会误删 `.bak` | 不会，`cleanupUpgradeTemps` 的 pattern 均以 `.` 开头且带 `tmp-`，正式文件与 `.bak` 不匹配 |
| `ResetCore` 的删除范围是否过大 | 范围正确（只 `bin/mihomo.exe` + `.core_custom`，service.go:3522-3523），问题在顺序与错误忽略（C6 A4-06，不重复） |
| `migrateDataDir` 会不会吃用户数据 | 不会（`os.Stat(newDir)` 成功即返回；`copyDirAll` 失败返回 error 后 `RemoveAll(newDir)` 保旧，service.go:478-513） |
| NSIS 是否装到可写目录 | **否**：`InstallDir "$PROGRAMFILES64\RoutePilot"` + `RequestExecutionLevel admin`（routepilot-installer.nsi:20-22）；`InstallDirRegKey` 读的是 `HKLM\Software\RoutePilot`（非管理员不可写）。未见未加引号路径（`File`/`OutFile`/`CreateShortCut` 均安全或路径无空格）。**唯一小问题**：卸载段 `RMDir /r "$APPDATA\RoutePilot"` 在**提权**上下文中执行，`$APPDATA` 可能解析到"管理员账户的" `%APPDATA%` 而非原用户 → 卸不干净或删错目录（功能性，非安全） |
| `build.ps1` 是否有 `Invoke-Expression` | **无**（全文无 `iex`/`Invoke-Expression`/`&` 拼接外部输入）；`$Version` 只传 `gen-resources.py`（该脚本 `re.fullmatch` 校验，safe）与固定的 `go build` 参数 |
| `package.py` 的 `shell=True` 是否危险 | 有**潜在**注入（§A4-05 ③），但 `version` 来自 tag → 需 write 权限；`gen-resources.py` 的 regex 校验可以照搬过来消除它 |
| `scripts/fetch-assets.py` 是否"从网络下载并写入仓库" | **是**（`--download` 模式），但 **strict 逐个 sha256 校验**（`verify()`，L68-84），geo 两个是 `warn`（A4-08） |
| 是否存在 `http://` 下载 | 不能：`validateDownloadURL` 强制 `u.Scheme == "https"`（L469-471），且重定向也要过同一校验 |
| 大小上限 | 有且双保险：`ContentLength > 200MB` 直接拒（L529-531）+ 读取过程中累计超 200MB 即中止（L544-548）+ zip 条目读取上限 200MB（L905） |

---

## 7. 待验证项

| # | 项 | 为什么没验 | 怎么验 |
|---|---|---|---|
| V1 | `gh-proxy.com` 是否只转发 GitHub 域名 | **禁止外网请求**。C6 曾实测 `https://gh-proxy.com/https://example.com/` → 404，提示它可能只放行 github.com | 维护者用 `curl -sI 'https://gh-proxy.com/https://example.com/'` 与 `.../https://raw.githubusercontent.com/...` 各打一次。若确认只转发 GitHub，则 A4-02 的"任意主机"放大器不成立，但"攻击者自有 GitHub 仓库"路径仍在 |
| V2 | `gh-proxy.com/https://api.github.com/repos/MetaCubeX/mihomo/releases/latest` 是否真的返回 JSON（而不是 404/HTML） | 同上 | 同上。若返回 404，则镜像入口是死代码 → 国内升级功能整体失效（功能 bug），A4-02 风险归零 |
| V3 | GitHub Release 资产是否仍带 `assets[].digest` 字段 | 同上 | `curl -s https://api.github.com/repos/MetaCubeX/mihomo/releases/latest \| jq '.assets[0].digest'`。为空则升级全链路 fail-closed（安全但不可用） |
| V4 | `%APPDATA%` 上是否有额外的 ACL 保护（例如被 EDR/SRP 加固） | 需真机 | 在普通用户会话下 `icacls "%APPDATA%\RoutePilot\bin"`，确认当前用户有 `(F)`。若有写权限 → A4-01 前提成立 |
| V5 | `HighestAvailable` 计划任务在"标准用户（非 Administrators 组）"下的实际令牌 | 需真机 | 用标准用户启用管理员自启，`whoami /groups` 看是否仍为 Medium IL。若是，则 A4-01 对该用户降为 P2 |
| V6 | 真实的"替换后立即断电"是否会让 `Rename` 丢失（`MOVEFILE_WRITE_THROUGH` 缺失） | 需真机断电 | C6 A4-11 的真机矩阵，我不重复 |
| V7 | 两次并发 `UpdateCore` 的实际交错（§3.4 是静态推演） | 不想触发真实下载/替换（纪律） | 修复后加 `TryLock` 再写一个不需要网络的 `InstallCore` 并发测试 |
| V8 | `go test -tags realkernel` 的 4 个集成测试当前是否仍能过 | 会真启动内核，可能碰 `bin/`（纪律禁止） | 维护者在干净机器上跑 |

---

## 8. 统计与一句话结论

| 等级 | 条数 | 编号 |
|---|---|---|
| P0 | 0 | — |
| P1 | 1 | A4-01（**C6 未报**：自定义内核 + 用户可写目录 + HighestAvailable 自启 = 本地提权） |
| P2 | 1 | A4-02（RP-002 **降级**：信任根与摘要同源） |
| P3 | 7 | A4-03、A4-04、A4-05、A4-06、A4-07、A4-08、A4-09 |

**对 C6 的净修正：**
1. **RP-002 从 P1 降为 P2**，并修正机制定位——真正的风险不是"白名单能下任意主机"（那只是放大器），而是"摘要与来源同源，因此第三方镜像的运营方 = 全体用户的管理员 RCE"。修复首选是**把镜像从 JSON 入口移除**（一行）。
2. **C6 关于"版本比较只在 UI 层"的前提不成立**：后端 `UpdateCore` 用 `info.HasUpdate` 强制了"新版本 > 当前"（缺口见 A4-09）。
3. **新增 P1（A4-01）**：C6 的 A4-02/RP-013 只看到"PE 合法但起不来"的可用性问题，没看到"PE 合法即可执行"的提权问题；`wintun.dll` 有哈希比对而 `mihomo.exe` 没有，这个不对称是设计信号被误读的地方。
4. **确认** C6 的 RP-073（tag 直发不跑测试）并补充"CI 不在 tag 上触发"；**确认** CI 有 `gofmt -l` 门禁（任务书问的这条存在，且是被"修注释块位置"满足的）；**确认** CI 发现不了 RP-017（两处 `go build` 同样缺 `-tags production`）；**确认** RP-027（摘要/大小/白名单三条分支零测试）。

**一句话**：替换事务本身（备份→临时文件→Sync→Rename→标记）是健壮的，断电矩阵里唯一有代价的是"首次升级被静默丢弃"；风险不在"换文件"而在**"换完之后凭什么相信这个文件"**——上游是"与摘要同源的第三方 JSON"（A4-02），落盘后是"一个同用户可创建的空文件就能关掉全部校验"（A4-01）。
