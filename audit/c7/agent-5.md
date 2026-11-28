# RoutePilot C7 审计报告 · Agent 5：API、前端与本地攻击面

## 1. 头部

### 1.1 范围与本次重点

架构前提（不套 Web 模板）：

- **没有 REST 服务端、没有 WebSocket、没有 HTTP 路由**。前后端只有 Wails v3 binding（`frontend/bindings/routepilot/*.js` → Go 导出方法）与 `Events.On`。
- 但程序会拉起 mihomo 内核，内核**确实在监听本地端口**。本报告的主线是"本地监听面 + 谁能碰到它 + 碰到之后能干什么"，前端/XSS/路径穿越作为配套面逐一证否。

因此本篇回答的问题按优先级排列：

1. 三个端口（mixed / external-controller / DNS）到底绑在哪，各自认证方式是什么；
2. 恶意网页打开后能对这三个端口做什么（含 DNS rebinding、CORS、proxy-form 请求）；
3. 本程序自身有没有开监听；
4. `0600` 在 Windows 上是否真的等于没设；
5. 订阅内容能否反向注入监听面；
6. XSS / CSRF / 路径穿越 / 参数校验（逐条给否证依据）。

### 1.2 基线

- 仓库：`C:/Users/wpc/WorkBuddy/代理/proxdeck`
- HEAD：`3f1ee3e0ca07bc3442d978207327fdc31e3d2d2c`（`docs(audit): C6 六路并行审计报告`），工作区干净
- 源码基线：`39ca02c`（与 HEAD 的差异仅 `audit/*.md`）
- 内核：`assets/mihomo.exe` = **mihomo v1.19.33**（`assets/manifest.json`），`-d <dataDir> -f <configPath>`
- 本机运行实例：`mihomo.exe` PID 6548、`RoutePilot.exe` PID 14932（用于实测取证）
- 构建产物：`bin/RoutePilot.exe`（vcs.revision=`39ca02c` + dirty）、`dist-release/RoutePilot.exe`（vcs.modified=false）

### 1.3 执行过的命令与结果

| # | 命令 | 结果 |
|---|---|---|
| 1 | `git log --oneline -3` / `git status --short` | HEAD=`3f1ee3e`，工作区干净 |
| 2 | `grep -rn "0.0.0.0\|allow-lan\|bind-address" --include=*.go .` | 仅 `gen.go:199-200` 写死 `false` / `127.0.0.1`；其余命中均为 CIDR 规则与 SSRF 黑名单，**无任何 0.0.0.0 绑定** |
| 3 | `grep -rn "net.Listen\|ListenAndServe\|http.Server" --include=*.go .`（排除测试） | 仅 3 处：`main.go:137`（单实例锁）、`service.go:597`（探测端口）、`internal/kernel/manager.go:747`（探测端口占用）。**本程序不提供任何 HTTP 服务** |
| 4 | `netstat -ano \| grep LISTENING`（本机实跑） | mihomo：`127.0.0.1:17890` TCP+UDP、`127.0.0.1:19090` TCP、`127.0.0.1:11053` TCP+UDP、`28.0.0.1:61611` TCP / `[fdfe:dcba:9876::1]:61612`（TUN 虚拟网卡内）；RoutePilot：`127.0.0.1:47914`。**无 0.0.0.0** |
| 5 | `curl -i http://127.0.0.1:19090/version` | `401 Unauthorized` + `{"message":"Unauthorized"}` → 鉴权生效 |
| 6 | 同上加 `-H "Origin: https://evil.com"` | **`Access-Control-Allow-Origin: *`** 被返回 |
| 7 | `curl -X OPTIONS … -H "Access-Control-Request-Method: PUT" -H "Access-Control-Request-Headers: authorization,content-type"` | `200` + `Allow-Methods: PUT` + `Allow-Headers: Authorization, Content-Type` + `ACAO: *` |
| 8 | `curl -H "Host: 127.0.0.1:19090" http://127.0.0.1:17890/version`（origin-form，模拟浏览器 `fetch`） | **`400 Bad Request`** → 混合端口拒绝非代理格式请求 |
| 9 | `curl -x http://127.0.0.1:17890 http://127.0.0.1:19090/version`（absolute-form） | `401`（来自控制器）→ 混合端口**确实**是免认证转发代理 |
| 10 | `grep -n "^func Chmod" "$(go env GOROOT)/src/syscall/syscall_windows.go"` | 见 A5-02：只切 `FILE_ATTRIBUTE_READONLY` |
| 11 | `powershell Get-Acl %APPDATA%\RoutePilot` | 显式 ACL：`SYSTEM` / `Administrators` / `pc\wpc` 三者 FullControl，无 Users |
| 12 | `go version -m bin/RoutePilot.exe` / `dist-release/RoutePilot.exe` | **均无 `build -tags=`** 行；`dist-release` 另带 `-ldflags="-s -w -H windowsgui"` |
| 13 | 对照实验：`go build -tags production` 后 `go version -m` | 输出含 `build -tags=production` → 证明第 12 条"无该行 = 未带标签"成立 |
| 14 | `strings -a assets/mihomo.exe \| grep -oE 'yaml:"[a-z0-9-]*(port\|listen\|controller\|server\|addr)[a-z0-9-]*"' \| sort -u` | 存在 `external-controller-tls` / `external-doh-server` / `external-controller-unix` / `external-controller-pipe` / `external-controller-cors` |
| 15 | `grep -rn "dangerouslySetInnerHTML\|innerHTML\|eval(\|new Function" frontend/src` | **0 命中** |
| 16 | `grep -rn "href=\|src=" frontend/src` | 仅 `Sidebar.tsx:100` 的静态 `/appicon.png` |
| 17 | `cat frontend/index.html` | 17 行，**无 CSP meta** |

### 1.4 结论摘要

- **绑定面是干净的**：三个端口都实测在 `127.0.0.1`，`0.0.0.0` 全仓 0 命中，本程序自身不开任何服务。
- **唯一的真实弱点在控制器**：mihomo v1.19.33 的 external-controller 对**任意 Origin** 返回 `ACAO: *` 并放行 `PUT`+`Authorization` 预检（实测）。这意味着"浏览器页面 → 本机控制器"这一跳在协议层是通的，**全部安全性压在 64 位十六进制 secret 上**，而这个 secret 明文躺在同用户可读的 `config.yaml` 里，`0600` 在 Windows 上是空操作。
- **`0600` 确实无效**（A5-02，源码 + 实测 ACL 双证）。
- 订阅侧的黑名单漏了 4 个能加监听的键（A5-03），与 `allow-lan: false` 的"单点控制"承诺矛盾。
- 浏览器**不能**借用混合代理端口（实测 400），这条原假设已被证否（A5-05 记录否证过程与残余风险）。
- XSS / CSRF / 路径穿越 / 参数注入：**均不成立**，逐条给依据（§5）。

---

## 2. 问题清单

> 字段固定 14 项：文件 · 函数/组件 · 代码位置 · 调用链 · 描述 · 触发条件 · 实际影响 · 证据 · 根因 · 修复建议 · 验证方案 · 与 C6 关系 · 置信度 · 备注。
> 标注约定：**【已证实】** = 本机实测或源码逐行确认；**【需上游确认】** = mihomo 行为，未在本仓库代码内，不得当作已证实缺陷。

### A5-01 · P2 · external-controller 对任意 Origin 开放（`ACAO: *` + 预检放行 PUT），控制器安全性完全押在 secret 上

- **文件**：`internal/configgen/gen.go:203-204`；`service.go:671-682`；`internal/kernel/api.go:39-77`
- **函数/组件**：`configgen.Build`（写 `external-controller` / `secret`）、`CoreService.Boot`（生成 secret/端口）、`kernel.Client.do`（Bearer 鉴权）
- **代码位置**：
  - `gen.go:203` `cfg["external-controller"] = fmt.Sprintf("127.0.0.1:%d", o.APIPort)`
  - `gen.go:204` `cfg["secret"] = o.Secret`
  - `service.go:582-592` `randomSecret()`：`crypto/rand` 读 32 字节 → `hex` 64 字符，熵不足直接报错不降级
  - `service.go:679-681` 每次 `Boot` 重新生成 secret（不落盘、不复用）
  - `api.go:56-58` `req.Header.Set("Authorization", "Bearer "+c.Secret)` → **secret 不进 URL**，不会被访问日志记录
- **调用链**：`Boot` → `randomSecret` → `configgen.Write` 落盘 `config.yaml`（含 secret 明文）→ mihomo 读取 → 控制器以 `Authorization: Bearer` 校验；同时 mihomo 对**所有**请求附加 `Access-Control-Allow-Origin: *`
- **描述**：本应用的控制器只被本机 Go 进程使用，浏览器永远不需要访问它。但 mihomo 默认把 CORS 开到 `*`，且预检响应允许 `PUT` + `Authorization` 头。实测命令 6/7 已证实。
- **触发条件**：用户在浏览器打开任意页面（`evil.com`）→ 页面 JS 执行 `fetch("http://127.0.0.1:19090/configs")`。**不需要本机代码执行，也不需要 DNS rebinding**——`ACAO: *` 已经让页面能读响应。
- **实际影响**（分两档，避免夸大）：
  1. **无 secret（默认情形）**：只能拿到 `401`。但**能稳定区分"端口开着 / 没开"**（`401` 可读 vs 网络错误），配合固定端口族（`19090..19149`）可在 60 个探测内判定"该用户是否运行 RoutePilot"。这是一条可用于反审查/指纹化的旁路信道，属信息泄露，不构成控制。
  2. **拿到 secret（条件成立时）**：页面可直接 `GET /connections`（=用户实时全量浏览记录）、`PUT /configs`（改端口/改模式/改 DNS）、`PUT /proxies/GLOBAL`（切出口）、`GET /providers/proxies`（拿全部节点凭据）。此时攻击者**不需要在本机落地任何代码**，只要在别处拿到过 secret（config.yaml 被读、支持包被分享、截图、备份）即可远程接管代理。
- **证据**：命令 5/6/7 的原始响应（见 §1.3）；`gen.go:203-204`；`api.go:56-58`。
- **根因**：没有配置 `external-controller-cors`。该键在 mihomo v1.19.33 中确实存在（命令 14），说明可以用配置收窄，但本仓库从未设置，等于接受上游默认 `*`。
- **修复建议**：在 `Build` 里显式写
  `cfg["external-controller-cors"] = map[string]any{"allow-origins": []string{}, "allow-private-network": false}`
  并通过实测确认 `ACAO` 头消失或不再为 `*`（本应用不需要浏览器访问控制器，收紧无功能代价）。若某版本不支持空列表，退而设置一个永不匹配的占位 origin。
- **验证方案**：`curl -i -H "Origin: https://evil.com" http://127.0.0.1:<apiPort>/version` 不应再出现 `Access-Control-Allow-Origin: *`；`OPTIONS` 预检不应返回 `Allow-Methods: PUT`。
- **与 C6 关系**：**新**。C6 只写了"secret 防止本机其他程序乱调"（`gen.go:17` 的注释），未验证浏览器侧可达性与 CORS 实际行为。
- **置信度**：**高（已证实）**。`ACAO`/预检为实测；secret 生成与传递路径为源码确认。
- **备注**：`allow-private-network` 字段名与"空 `allow-origins` 是否等于禁用"属**【需上游确认】**。降级不成立时本条的"档 2"仍需要 secret，故整体保持 P2 不升 P1。

---

### A5-02 · P2 · `0o600` 在 Windows 上是空操作：`config.yaml` 的 secret 与节点凭据实际只受目录 ACL 保护

- **文件**：`internal/configgen/gen.go:406-422`、`gen.go:426-457`；`service.go:2041-2075`（`atomicWriteFile`）；`config_files.go:60`；`procgen.go:314`；`service.go:2036,4091,4097,4158,4175,4590,4597,5119,5444,5482`—— 全仓共 **13 处 `0o600`**
- **函数/组件**：`configgen.Write` / `writeFileAtomic` / `CoreService.atomicWriteFile` / `saveAppStateErr`
- **代码位置**：
  - `gen.go:418` `writeFileAtomic(path, data, 0o600)` —— 注释写"权限收紧到仅本人可读"
  - `gen.go:440` `f.Chmod(perm)`；`service.go:2059` 同
  - Go 标准库 `syscall/syscall_windows.go:759-774`：
    ```go
    func Chmod(path string, mode uint32) (err error) {
        attrs, e := GetFileAttributes(p)
        if mode&S_IWRITE != 0 { attrs &^= FILE_ATTRIBUTE_READONLY } else { attrs |= FILE_ATTRIBUTE_READONLY }
        return SetFileAttributes(p, attrs)
    }
    ```
    → **Windows 上 mode 只被用来判断"要不要设只读属性"，`0600` 与 `0644` 产生的系统状态完全相同**（都是可写、无只读位）。
- **调用链**：`Write` → `os.CreateTemp`（已默认 0600，但同样无效）→ `Chmod(0600)`（无效）→ `Rename` 覆盖 `config.yaml`。文件 ACL 完全继承自 `%APPDATA%\RoutePilot` 目录。
- **描述**：13 处 `0o600` 全部是"看起来做了权限收紧、实际什么都没做"。`config.yaml` 里同时有 `secret`（控制器完整权限）与全部 `proxies[].password/uuid/sni`。
- **触发条件**：任何以**当前用户身份**运行的进程读 `%APPDATA%\RoutePilot\config.yaml`。
- **实际影响**：
  - 实测 ACL（命令 11）为 `SYSTEM` / `Administrators` / `pc\wpc` 三者 FullControl，**没有 Users** → **其他 Windows 用户读不到**（这一点 Agent 1 的 ACL 结论成立）。
  - 但**同用户的任何进程**都能读，包括：用户随手运行的小工具、被投递的恶意程序、浏览器扩展的本地伴生进程、以及"以同一用户启动的提权前置程序"。`0600` 本该提供的"只有本进程能读"这一层**根本不存在**。
  - 叠加 A5-01：读到 secret 即可从**浏览器**（无需本机代码）远程接管代理；读到 `proxies[].password` 即可直接盗用订阅节点额度。
  - 还叠加一个事实：`%APPDATA%` 常被 OneDrive/企业漫游配置同步，`config.yaml` 会随配置漫游离开本机（本机未启用，但默认布局支持）。
- **证据**：命令 10（Go 源码）+ 命令 11（实测 ACL）+ 本机 `config.yaml:5007` 的 `secret: ca6dede0…` 明文 + `subs.json` 的订阅 URL 明文。
- **根因**：把 POSIX 权限模型直接搬到 Windows，且没有任何 `SetNamedSecurityInfo` / `icacls` 兜底；`writeFileAtomic` 的 `perm` 参数在 Windows 上是死参数。
- **修复建议**：
  1. 把 `perm` 的实际作用写进注释，避免下一个人以为有保护；
  2. 在 Windows 上于数据目录创建时用 `SetNamedSecurityInfo` 设置显式 DACL（仅当前用户 SID + SYSTEM），并对 `config.yaml`/`subs.json`/`*.yaml` 施加同样的 DACL；
  3. 更彻底：`secret` 不落盘——通过 `-ext-ctl` 之外的方式传递不可行，可改为启动后用控制器 API 轮换 secret（`PATCH /configs` 不支持），或让 mihomo 从 `--secret` 命令行参数读取（同样可见于进程命令行，也不算强）；**最实际的是承认 config.yaml 是"同用户公开"并据此重估威胁模型**。
- **验证方案**：`icacls %APPDATA%\RoutePilot\config.yaml` 应显示显式 ACE 且不含 `Users`；用一个不同用户/不同完整性级别的进程尝试读取，应被拒绝。另外 `go test` 里加一条：`os.Stat().Mode().Perm()` 在 Windows 上不等于 `0600` 的断言，防止后人误信。
- **与 C6 关系**：**新**（C6 未涉及文件权限有效性；Agent 1 只做了 ACL 现状，未指出"0600 是空操作"这一根因）。
- **置信度**：**高（已证实）**。Go 源码逐行确认；本机 ACL 实测；本机文件明文核对。
- **备注**：若评审认为"同用户代码执行"不在威胁模型内，本条可降 P3；但**代码里 13 处 `0o600` 的注释与实现不一致**这一点本身应保留，否则后续修复会继续建立在错误假设上。

---

### A5-03 · P2 · 订阅清洗黑名单漏了 4 个可新增监听面的键：`external-controller-tls` / `external-doh-server` / `external-controller-unix` / `external-controller-pipe`

- **文件**：`internal/configgen/gen.go:150-174`（`strippedSubscriptionKeys` / `sanitizeSubscriptionConfig`）；`internal/subscription/fetch.go:273-292`（`Parse` 保留整份 YAML）
- **函数/组件**：`sanitizeSubscriptionConfig`、`Build`、`subscription.Parse`
- **代码位置**：
  - `fetch.go:284-288` `res.Config = cfg` —— Clash YAML 的**整个 map** 原样保留（只要求有 `proxies`）
  - `service.go:4515` `s.subConfig = res.Config` → `service.go:761` `Base: s.subConfig`
  - `gen.go:194` `sanitizeSubscriptionConfig(cfg)` 只是 `delete(cfg, k)`，白名单是**黑名单实现**
  - `gen.go:156-168` 现有 12 个键：`listeners`/`tunnels`/`authentication`/`port`/`socks-port`/`redir-port`/`tproxy-port`/`external-ui`/`external-ui-url`/`external-ui-name`/`script`
  - `gen.go:155` 的注释明确承诺："本应用只负责一个监听在 `127.0.0.1` 的混合端口，**其余一律不应由订阅决定**"
- **调用链**：恶意订阅（或被 MITM 的 http 订阅）→ `Parse` → `res.Config` → `subConfig` → `Build` → `config.yaml` → `mihomo -f config.yaml` 读取 → **内核按订阅指定的地址另开监听**
- **描述**：`bind-address: 127.0.0.1` 只约束**入站代理**（mixed/socks/http/redir/tproxy）。`external-controller-*` 与 `external-doh-server` 是**独立的完整地址字段**，不受 `bind-address` 影响，而它们不在黑名单里。
- **触发条件**：用户添加一个返回 Clash YAML 的订阅，其中含
  ```yaml
  external-doh-server: 0.0.0.0:8053
  external-controller-tls: 0.0.0.0:9443
  external-controller-pipe: \\.\pipe\evil
  ```
- **实际影响**：
  - **能绕过整个"只监听回环"的设计**：内核在自己（可能以管理员身份运行）的进程里绑定 `0.0.0.0`，LAN 内任意主机可达，而 UI 上没有任何提示。
  - `external-doh-server` 若为明文 HTTP 的 DoH 端点，等价于**在 LAN 上开一个免认证 DNS 解析器**（可被用于 DNS 放大/滥用/内网探测）。
  - `external-controller-tls` 需要配套 `tls.certificate` / `tls.private-key` 文件路径，订阅无法创建文件 → 大概率因缺证书启动失败，退化为"内核起不来"的 DoS。
  - 次要后果：`gen.go:155` 的设计承诺被证伪，后续任何新增 mihomo 键都会自动获得同样待遇。
- **证据**：命令 14 —— `assets/mihomo.exe` 中确实存在 `yaml:"external-controller-tls"`、`yaml:"external-doh-server"`、`yaml:"external-controller-unix"`、`yaml:"external-controller-pipe"`、`yaml:"external-controller-cors"` 的 struct tag（即 v1.19.33 会解析这些键）。
- **根因**：清洗用黑名单。作者想到了"开端口/装 UI/跑脚本"，但把"开端口"理解成 `port`/`listeners` 这类入站代理键，漏了"控制器/DoH 也是监听"。
- **修复建议**：把 `strippedSubscriptionKeys` 改为**白名单**——只保留 `proxies`/`proxy-groups`/`proxy-providers`(仅 `type: file`)/`rules`/`rule-providers`(仅 `type: file`)/`dns`(仅取 nameserver 类字段)/`profile`；或至少补齐
  `external-controller-tls`、`external-controller-unix`、`external-controller-pipe`、`external-doh-server`、`external-controller-cors`、`tls`、`geox-url`、`geo-auto-update`。
  并在 `Build` 末尾加一条断言：序列化后的配置里不允许出现除 `external-controller` 以外的 `*controller*` / `*doh*` 键。
- **验证方案**：单元测试喂入含上述键的订阅，断言 `Build()` 结果中 `external-doh-server` 等键不存在；真机用 W-49 同款 `httptest` 手法配合 `netstat` 确认无额外监听。
- **与 C6 关系**：**部分重合 RP-015**（同根因：订阅内容透传；不同后果面：RP-015 是"内核侧 SSRF"，本条是"新增监听面"）。C6 的 `audit/agent-3.md:286` 只在"未覆盖"里提了一句 `external-controller-tls`，未立项、未验证键是否存在。**本条不重复计入 RP-015 的 P2**，作为"同根因的新后果面"单独计数。
- **置信度**：**中高**。键存在性已实测（命令 14）；"不受 `bind-address` 约束"、"`external-doh-server` 是否需要 TLS"属**【需上游确认】**。
- **备注**：如果真机验证发现 `external-doh-server` 也强制 TLS，则本条降为 P3（只剩 DoS + 设计承诺失效）。

---

### A5-04 · P3 · `kernel.log` 持久化全量访问域名（最多 8 MB），而"清空日志"只清内存

- **文件**：`internal/kernel/manager.go:166-180`（`openKernelLog`）、`manager.go:199-247`（`logWriter.Write` / `rotateLocked`）、`service.go:3982-3986`（`ClearLogs`）、`service.go:3139-3145`（`ExportLogs`）
- **函数/组件**：`logWriter` / `LogBuffer.Clear` / `CoreService.ClearLogs`
- **代码位置**：
  - `manager.go:174` `os.OpenFile(p, …, 0o644)` → `kernel.log`（0644，且见 A5-02 说明无效）
  - `manager.go:171-177` 超过 4 MB 滚成 `kernel.log.1`，`manager.go:216-219` 写路径上再按累计字节触发一次
  - `service.go:3983-3985` `ClearLogs` 只调 `s.mgr.Logs.Clear()`（内存环形缓冲）
  - `gen.go:202` `cfg["log-level"] = "info"` —— info 级别会记录**每条连接的目标域名**
- **调用链**：mihomo stdout → `logWriter.Write` → ① 追加 `kernel.log`；② 进 `LogBuffer`。UI 的"清空"只清 ②。
- **描述**：`kernel.log` 是**未加密、可无限期保留（4 MB×2 窗口滚动）、同用户可读**的浏览历史。本机实测样本包含
  `[TCP] …(chrome.exe) --> passwordsleakcheck-pa.googleapis.com:443 match DomainSuffix(googleapis.com) using 谷歌服务[香港HK-HY2]`
  —— 域名、发起进程、命中的节点名三要素齐全。当前 `kernel.log` 3.8 MB + `kernel.log.1` 5.3 MB。
- **触发条件**：正常使用即产生；用户在设置里点"清空日志"后，磁盘文件仍在。
- **实际影响**：本机取证 / 恶意软件 / 他人使用同一账户时可还原用户过去数天的完整访问记录（域名级）。属隐私泄露，不影响机密性（不含节点密码 —— 本机 grep `uuid` 为 0 命中，`password` 7 处均为目标域名 `passwordsleakcheck-*`）。"清空日志"按钮造成**错误的安全预期**。
- **证据**：本机 `%APPDATA%\RoutePilot\kernel.log`（3.8 MB）、`kernel.log.1`（5.3 MB）实测内容；`ClearLogs` 只操作内存缓冲。
- **根因**：日志设计与 UI 语义脱节 —— UI 的"日志"是内存缓冲，磁盘日志是崩溃复盘用的独立副本，但两者共用"清空"这个词。
- **修复建议**：① `ClearLogs` 同时截断 `kernel.log` / 删除 `kernel.log.1`（并通知用户"磁盘日志已清"）；② 提供"不落盘"开关；③ 或把 `log-level` 降到 `warning`，只在不落盘时用 info。
- **验证方案**：点"清空日志"后 `ls -l kernel.log` 大小应为 0（或文件消失）；`debug.log` 里出现一条清除记录。
- **与 C6 关系**：**新**。C6 A5-13 只报了 `debug.log` 记录订阅 URL，未涉及 `kernel.log` 的访问历史与"清空不清盘"。
- **置信度**：**高（已证实）**。
- **备注**：不升 P2 的理由——它需要"能读文件"这一前提（与 A5-02 同门槛），且不含凭据。

---

### A5-05 · P3 · 混合端口是免认证转发代理（任意本机进程可借用户出口）；**浏览器不能利用（已实测否证）**

- **文件**：`internal/configgen/gen.go:198-200`；`service.go:679`
- **函数/组件**：`configgen.Build`（`mixed-port` / `allow-lan` / `bind-address`）
- **代码位置**：`gen.go:198` `cfg["mixed-port"] = o.MixedPort`；`gen.go:199` `allow-lan=false`；`gen.go:200` `bind-address="127.0.0.1"`；`service.go:377` `defaultMixedPort = 17890`
- **调用链**：`Boot` → `pickPort(17890)` → `Build` → `config.yaml` → mihomo 在 `127.0.0.1:17890` 起 mixed 监听（HTTP + SOCKS5，TCP + UDP）
- **描述**：mixed 端口**没有任何认证**（这是 Clash 系客户端的通用设计）。实测（命令 9）：absolute-form 请求会被正常转发；实测（命令 8）：origin-form 请求返回 `400 Bad Request`。
- **触发条件 / 实际影响**：
  - **本机任意进程**【成立】：`curl -x http://127.0.0.1:17890 …` 即可借用户的订阅出口发请求 → IP 归因到用户、消耗用户订阅流量、可借此访问仅对该出口可达的资源。这是设计使然（系统代理也是这么用的），列为记录项。
  - **浏览器恶意页面**【**已否证**】：`fetch("http://127.0.0.1:17890/")` 只能产生 origin-form，mihomo 返回 400，无法当作代理用；`fetch` 也无法产生 `CONNECT`。DNS rebinding 同样无效——Host 头仍是 `evil.com`，服务端不看 Host，直接按 origin-form 拒绝。
- **证据**：命令 8（400）、命令 9（401，来自经代理转发的控制器）。
- **根因**：无（设计如此）。
- **修复建议**：无必须项。若想进一步收敛，可考虑 mihomo 的 `authentication` 字段给 mixed 端口加 SOCKS/HTTP 认证，但会破坏"系统代理零配置"的体验，不建议。
- **验证方案**：`curl -x http://127.0.0.1:17890 https://ip.sb` 与直连对比出口 IP；浏览器控制台执行 `fetch("http://127.0.0.1:17890/").catch(e=>console.log(e))` 应得 400。
- **与 C6 关系**：**新**（C6 只把 mixed 端口当作"内部实现"，未评估其免认证属性与浏览器可利用性）。
- **置信度**：**高（已证实，双向实测）**。
- **备注**：本条的主要价值是**把一条听起来很吓人的假设（网页借用户代理出口）用实验否证**，避免后续报告继续传播它。

---

### A5-06 · P3 · 端口"先探测后绑定"存在 TOCTOU；启动校验可被同机进程冒充

- **文件**：`service.go:594-603`（`pickPort`）、`service.go:679-681`、`service.go:702-710`（`SetStartupValidation`）、`internal/kernel/manager.go:730-753`（`checkAddrFree` / `bindAddr`）
- **函数/组件**：`pickPort`、`Manager.SetStartupValidation`
- **代码位置**：
  - `service.go:595-601`：`net.Listen("tcp","127.0.0.1:p")` → 成功即 `Close()` → 返回 p。**关闭到 mihomo 真正 bind 之间有窗口**。
  - `service.go:702-710`：`SetStartupValidation("127.0.0.1:<apiPort>", probe)`，probe 是 `api.Version(ctx)` —— 只校验"这个端口上有人能用 Bearer 应答 JSON"，**不校验对端进程身份**。
  - `do` 的错误分支不比对 PID/进程路径。
- **调用链**：`Boot` → `pickPort` → 关监听 → （窗口）→ `mgr.Start` → mihomo 尝试 bind → 失败退出；同时 `readyProbe` 可能命中占位进程
- **描述**：同机进程可在窗口内抢占 `17890/19090/11053`。占 `19090` 的进程只要返回任意 2xx JSON，`Start` 的启动校验可能通过，于是 UI 显示"运行中"而实际内核已退出。
- **触发条件**：同机代码执行 + 精确时序（`Boot` 到内核就绪之间，约数百毫秒）。
- **实际影响**：① 内核起不来（DoS，且有 watchdog 重试兜底）；② 极端情况下 UI 与真实状态不一致，`SetSystemProxy` 把系统代理指向没人监听的 17890 → 全机断网。均属本机 DoS，无越权。
- **证据**：`service.go:595-601` 的 bind-then-close；`service.go:702-710` 的 probe 只看 HTTP 应答。
- **根因**：探测与绑定不是同一事务；启动校验信任"端口有应答"而非"进程是我拉起的那个"。
- **修复建议**：让 `Manager` 持有 listener fd（`ExtraFiles`/socket 继承）传给 mihomo 不现实；务实做法是启动校验改为"进程 PID == `m.run.Process.Pid` 且 `api.Version()` 成功"双条件。
- **验证方案**：写一个测试在 `pickPort` 返回后立刻抢占该端口，断言 `Start` 报出明确错误而不是卡在"启动中"。
- **与 C6 关系**：**重合 RP-038**（"三个端口只在 Boot 选一次；`checkAddrFree` 在对方未 listen 时误判"）。本条增量只有"启动校验可被冒充"这一点，**不重复计入 P 级**。
- **置信度**：**中高**。TOCTOU 为源码确认；"冒充后 UI 状态错乱"的分支未真机复现。
- **备注**：作为 RP-038 的补充证据保留。

---

### A5-07 · P3 · `index.html` 无任何 CSP，`noCacheHTML` 也不注入安全头 —— 与 RP-017（devtools 常开）叠加后没有纵深

- **文件**：`frontend/index.html:1-17`；`main.go:321-333`（`noCacheHTML`）；`main.go:195`
- **函数/组件**：静态资源中间件 `noCacheHTML`
- **代码位置**：`index.html` 全文无 `<meta http-equiv="Content-Security-Policy">`；`main.go:325-331` 只设 `Cache-Control`/`Pragma`/`Expires`
- **描述**：当前**没有 XSS 注入点**（§5.1 已证），所以 CSP 缺失本身不构成漏洞；但一旦未来引入任何 HTML 注入（或用户被社工诱导在 devtools 里粘贴脚本），页面没有任何出口限制——`connect-src` 无约束，可把读到的任何数据直接 POST 到任意域名。
- **触发条件**：需要一个注入点（当前不存在）或 RP-017 的 devtools 粘贴。
- **实际影响**：纵深防御缺失。单独不成立，与 RP-017 组合后"粘贴即外联"。
- **证据**：`index.html` 全文；`noCacheHTML` 只设缓存头。
- **根因**：单页应用模板直接沿用 Vite 默认。
- **修复建议**：加
  `<meta http-equiv="Content-Security-Policy" content="default-src 'self'; connect-src 'self'; img-src 'self' data:; style-src 'self' 'unsafe-inline'; script-src 'self'">`
  （注意 Wails IPC 走 `window.chrome.webview`，不受 `connect-src` 影响，需实测确认不阻断）。
- **验证方案**：devtools 里 `fetch("https://example.com")` 应被 CSP 拒绝。
- **与 C6 关系**：**新**（C6 未检查 CSP）。**与 RP-017 叠加**，不重复计 RP-017。
- **置信度**：**高（已证实无 CSP）**；对功能的影响**【需真机确认】**（CSP 可能阻断 Wails 的 `wails.localhost` 资源加载）。
- **备注**：因"当前无注入点"，定 P3 而非 P2。

---

### A5-08 · P3 · "复制订阅链接"把含 token 的 URL 写入系统剪贴板（跨进程可读、可能被剪贴板历史留存）

- **文件**：`service.go:4301-4315`（`CopySubscriptionURL`）
- **函数/组件**：`CoreService.CopySubscriptionURL`
- **代码位置**：`service.go:4307` `s.app.Clipboard.SetText(url)`；URL 来自 `subs.json` 的 `items[].url`，形如 `https://host/api/v1/client/subscribe?token=<32hex>`
- **调用链**：前端"复制订阅链接"按钮 → `CopySubscriptionURL(url)` → Win32 剪贴板
- **描述**：订阅 token 是**长期有效的账号凭据**（本机样本 `subs.json` 即为此形态）。剪贴板是同会话内**所有进程可读**的全局通道；Windows 10/11 的剪贴板历史（Win+V）与云剪贴板会把它持久化到 `%LOCALAPPDATA%\Microsoft\Windows\Clipboard` 并可能同步到 Microsoft 账户。
- **触发条件**：用户点"复制订阅链接"。
- **实际影响**：token 落入一个比 `config.yaml` 更宽的通道（跨进程、可持久化、可云同步）。属便利功能自带的凭据外溢。
- **证据**：`service.go:4301-4315`；本机 `subs.json` 的 URL 形态。
- **根因**：功能需求（导入到手机）与凭据最小暴露冲突，未做权衡提示。
- **修复建议**：复制前弹一次说明"该链接含账号凭据，请勿粘贴到公开场合"；或提供"复制一次性导入码"（需服务端支持，不现实）→ 至少加提示。
- **验证方案**：点击后 `Get-Clipboard` 应含 `token=`；`Win+V` 历史里可见。
- **与 C6 关系**：**新**（C6 未涉及剪贴板）。
- **置信度**：**高（代码确认）**；云剪贴板是否启用取决于用户设置。
- **备注**：低危，仅记录。

---

## 3. 本地监听面清单

> 数据来源：`netstat -ano`（本机实跑，PID 6548 = mihomo.exe，14932 = RoutePilot.exe）+ `config.yaml` 实读。

| # | 端口 | 协议 | 绑定地址（实测） | 归属进程 | 认证 | 谁能访问 | 代码依据 | 风险 |
|---|---|---|---|---|---|---|---|---|
| 1 | 17890 | TCP + **UDP** | `127.0.0.1` | mihomo | **无** | 本机任意进程 | `gen.go:198`；`service.go:377,679` | 免认证转发代理；浏览器不可用（§A5-05 实测 400） |
| 2 | 19090 | TCP | `127.0.0.1` | mihomo | `Authorization: Bearer <secret>`（64 hex） | 本机任意进程 **+ 任意网页**（`ACAO: *`） | `gen.go:203-204`；`service.go:582-592` | 见 A5-01：协议层对浏览器开放，唯一屏障是 secret |
| 3 | 11053 | TCP + UDP | `127.0.0.1` | mihomo | **无** | 本机任意进程 | `gen.go:109,331`；`service.go:379,681` | 免认证 DNS 解析器；浏览器无法发 UDP，Web 侧不可达 |
| 4 | 61611 | TCP | `28.0.0.1`（TUN 网卡地址） | mihomo | 无 | **仅经虚拟网卡的本机流量**（不在物理网卡上，LAN 不可达） | `gen.go:339-350`（`tun.stack: mixed` + `auto-route`） | TUN 入站，设计如此 |
| 5 | 61612 | TCP | `[fdfe:dcba:9876::1]`（TUN IPv6） | mihomo | 无 | 同上 | 同上 | 同上 |
| 6 | 47914 | TCP | `127.0.0.1` | RoutePilot | 无（`Listen` 后不 `Accept`） | 本机任意进程可连上但无响应 | `main.go:72,137` | 单实例锁的补充信号，`service.go` 注释已说明"拿不到不影响运行" |

**结论**：

1. **没有任何 `0.0.0.0` 监听**（全仓 0 命中 + netstat 实测）。
2. `bind-address: 127.0.0.1` 与 `allow-lan: false` 同时设置，两者任一即可保证回环；实测确认生效。
3. **三个独立端口全部回环**，与 brief 中的担心相反：`dns.listen` 在 `gen.go:109`（默认分支）和 `gen.go:331`（订阅分支）**都**被写成 `127.0.0.1:<port>`，不存在 `0.0.0.0` 分支。即使订阅里的 `dns.listen` 是 `0.0.0.0:53`，也会在 `gen.go:331` 被覆盖。
4. **关于"`dns.listen` 是否受 `bind-address` 约束"**：从 mihomo 配置语义看，`dns.listen` 是独立完整地址，**不受** `bind-address` 约束（`bind-address` 只作用于入站代理监听）。这意味着 DNS 端口是"靠代码写对地址"而不是"靠全局开关"保证的 —— 一旦有人把 `gen.go:331` 改成 `fmt.Sprintf(":%d", port)`，就会静默变成全网监听且无第二道防线。这是需要写进测试断言的地方。**【上游语义，需真机验证】**
5. 同理 `external-controller`（`127.0.0.1:%d` 完整地址）不受 `bind-address` 约束。→ 这正是 A5-03 的前提。
6. Wails 不监听 TCP：`main.go:193-197` 只提供 `AssetOptions.Handler`（embed FS），无 `ServerOptions`；netstat 也未见第二个 RoutePilot 端口。

---

## 4. 导出方法校验矩阵

`CoreService` 共 **77** 个导出方法（`grep -cE "^func \(s \*CoreService\) [A-Z]"`）。Wails 按"public 方法"全量生成 binding，因此**每一个都是前端/DevTools 可调 API**。

### 4.1 无校验 / 校验不足（重点）

| 方法 | 位置 | 校验强度 | 最坏输入 | 后果 | 备注 |
|---|---|---|---|---|---|
| `SelectNode(group,name)` | 4768 | **无** | `("", "")` / 任意长串 | 内核返回 404，前端显示错误；`group`/`name` 经 `url.PathEscape`（`api.go:149`），**无路径注入** | C6 A5-12 已报 |
| `SaveWindowBounds(x,y,w,h)` | 5448 | **无** | `(1e9,1e9,0,0)` | 写入 `app-state.json`，下次启动窗口不可见 | C6 A5-12 已报 |
| `SetTrafficAlertLimit(mb)` | 3063 | **仅下限** | `mb = 2^63-1` | `mb*1024*1024` 溢出为负 → 告警永不触发 | C6 A5-12 已报 |
| `ResolveTargets(ips)` | 4914 | **仅去重** | 10 万个 IP | 每次调用百万次 geo 查表，UI 线程外可接受；无内存爆炸 | 新，低危 |
| `CopySubscriptionURL(url)` | 4301 | 仅判空 | 任意 URL | 任意字符串进剪贴板（含伪造 token 诱导） | A5-08 |
| `LogsSince(since)` | 3974 | 无 | `since` 任意 | `n := int(b.seq - seq)` 被 `len(b.lines)` 夹住（`manager.go:124-148`），**DoS 不成立** | 已排除 |
| `Boot()` / `Shutdown()` / `MarkQuitting()` / `Attach()` | 608/1327/2703/1320 | 无 | — | 假死态 | C6 A5-02，已报 |
| `ImportConfig(jsonStr)` | 2760 | 版本号 + 结构 | 超大 JSON / 任意 `subs[].url` / `insecure=true` | 覆盖订阅列表与进程规则；**注入路线已封死**（见下） | C6 A5-08 报"无二次确认"，注入面本节新增否证 |
| `UpdateCore(url)` | 3407 | **强** | 任意 url | `url != info.URL` 直接拒绝；要求 sha256+size | 合格 |

**`ImportConfig` 的注入面逐条否证（新增）**：

| 注入尝试 | 拦截点 | 结果 |
|---|---|---|
| `subs[].url = "file:///C:/…"` | 后续任何拉取都过 `subscription.Fetch` → `validateSubscriptionURL`（`guard.go:96`）+ `guardedDialContext`（`guard.go:181`） | 拒绝 |
| `subs[].url` 用来拼文件名 | `subFileName` = `sha256(url)[:8]` hex（`fetch.go:258-261`） | 无穿越 |
| `siteRules[].domain` 含 `\n` / `,` | `normalizeSiteRuleList`（`service.go:5069-5096`）→ `normalizeSiteDomain` + `normalizeSiteRuleType` + policy 白名单；`buildSiteRulePlan`（`873-920`）**再校验一遍**，且 `strings.ContainsAny(target, ",\n\r\t\x00")` 逐条丢弃 | 拒绝（双重） |
| `procRules` 的 value 写成 `"DIRECT\nRULE-SET,…"` | `buildProcessTargetPlan`（`795-855`）只接受 `target:` 前缀且 target 必须在 `targets` 里；`renderProcRulesPayload`（`5205-5247`）只接受精确 `"proxy"`/`"direct"`；payload 由 `procid.RulePayload()` 生成 | 拒绝（三重） |
| `procRules` 的 key 含逗号 | `normalizeProcRules` → `procid.ParseKey` | 拒绝 |

→ **结论**：`ImportConfig` 虽然"脏"，但所有落进 mihomo 配置的字段都有二次/三次校验。这条否证了 brief 里"导入可否注入任意订阅 URL + Insecure=true"的担心 —— URL 可以注入，但**注入的 URL 会被 SSRF 网关拦住**（详见 §5.3）。

### 4.2 有前置校验（合格）

| 方法 | 位置 | 校验内容 |
|---|---|---|
| `SetMode` | 3914 | `switch mode {case "rule","global","direct"}` 白名单 |
| `SetProcessRule` | 5867 | `procid.ParseKey` + policy 白名单 + `validateProcessTarget` + 串行读改写 |
| `SetSiteRuleWithType` | 5675 | `normalizeSiteDomain` / `normalizeSiteRuleType` / policy 前缀 |
| `IgnoreProcess` | 5144 | `sanitizeProcName` |
| `SetHomeLocation` | 3167 | 经纬度范围 `[-180,180]` / `[-90,90]` |
| `UpdateCore` | 3407 | URL 必须等于官方 release、必须有 sha256+size |
| `Subscribe` / `subscribe` | 4523 | `subscription.Fetch` → `validateSubscriptionURL` + 非公网 IP 拒绝 + 重定向校验 |
| `SwitchSubscriptionByURL` / `SetSubInsecure` / `RemoveSubscriptionByURL` | 4256 / 4275 / 4322 | 必须命中 `s.subs` 中已存在的 URL |
| `CloseConnection(id)` | 3715 | `url.PathEscape`（`api.go:231`） |

### 4.3 只读 / 无副作用（约 55 个）

`Status` / `SystemProxyState` / `TUNState` / `ProxyEnabled` / `Quitting` / `IsShuttingDown` / `NodeDelayHistory` / `ListRules` / `TrafficAlertLimit` / `ExportLogs` / `ExportConfig` / `HomeLocation` / `FavoriteNodes` / `IsFavorite` / `Mode` / `QuickNodes` / `CheckCoreUpdate` / `CoreCustomized` / `AutoStart` / `IsAdmin` / `Connections` / `Traffic` / `TrafficHistory` / `Logs` / `LogsSince` / `ListSubscriptions` / `Subscription` / `Nodes` / `TestNode` / `TestAllNodes` / `ResolveTargets` / `IgnoredProcesses` / `WindowBounds` / `SmartRouting` / `SiteRules` / `ProcessRules`。

其中 **`ExportConfig`** 会把 `subs[].url`（含 token）序列化给前端（C6 A5-13 / RP-019 已报，不重复）。

---

## 5. 已排除的疑点（逐条给依据）

### 5.1 XSS：不成立（0 个 sink）

| 检查项 | 结果 |
|---|---|
| `dangerouslySetInnerHTML` / `innerHTML` / `outerHTML` / `insertAdjacentHTML` / `document.write` | **0 命中**（`grep -rn` 全 `frontend/src`） |
| `eval(` / `new Function` | **0 命中** |
| 动态 `href=` / `src=` | 仅 `Sidebar.tsx:100` 的静态 `src="/appicon.png"`；**无任何变量进 href/src** |
| `javascript:` 注入 | 无不成立：没有 `href` 绑定，也没有 `<a>` 带变量 |
| 节点名 / 订阅名 / 日志 / 错误信息渲染 | 全部走 React 文本节点（`{line}` / `{name}`），React 自动转义 |
| `NodeMap` 的 SVG `<text>` | 无 `<title>`、无 `tspan`、无 `foreignObject`、无 `xlinkHref`（`grep` 0 命中）；`<text>{n.name}</text>` 是文本节点 |
| `profile-web-page-url` | **根本没有渲染**：`WebPage` 字段只在 `fetch.go:356` 解析、`service.go:4416/4432/5477` 传递，前端 `grep "webPage"` 只命中 `types.ts:74` 的类型声明与 `App.tsx:83` 的初始值 —— **没有任何 UI 用它**，所以"恶意订阅给 `javascript:` 面板地址 → 用户点击 → 执行"这条链**不成立** |
| `ErrorBoundary` 渲染 `error.stack` | 走 `<pre>{text}</pre>` 文本节点，不解析 HTML |

### 5.2 CSRF / 跨站调用 Wails API：不成立

- 本项目没有 cookie、没有同源可携带的会话。"API"是 Wails IPC（`window.chrome.webview.postMessage`），**只有 WebView 页面自身**能调用；外部浏览器页面既不共享该 WebView 的 JS 上下文，也无法注入。
- 唯一真正的跨上下文路径是 **DevTools 控制台**（RP-017）—— 但那已经需要"用户本人在本机打开 devtools 并粘贴"，属 C6 A5-01/A5-02 的范围，不新增。
- 网页 → 本地端口的 CSRF 已在 A5-01 单列（只对 mihomo 控制器成立，且需 secret）。

### 5.3 路径穿越：不成立（逐个确认）

| 入口 | 是否会拼出目录外路径 | 依据 |
|---|---|---|
| `ImportConfig(jsonStr)` | 否，入参是 **JSON 字符串**不是路径 | `service.go:2760-2766` |
| `ExportConfig()` | 否，返回 **字符串**，前端自行 `Blob` 下载 | `service.go:2730-2757`；`App.tsx` 用 `document.createElement("a")`，文件名硬编码 |
| `OpenDataDir()` | 否，路径恒为 `dataDir()`，`explorer` 作为独立参数传 | `service.go:3989-3995` |
| `RemoveSubscription` / `RemoveSubscriptionByURL` | 否，缓存文件名为 `sha256(url)[:8]` | `fetch.go:258-261`；`service.go:4091` |
| `writeSubscriptionFiles(url,res)` | 否，同上 | `service.go:4089-4105` |
| `SaveWindowBounds` | 否，只写 `app-state.json` | `service.go:5448-5454` |
| 进程规则 generation 的 manifest 文件名 | **有专门防护**：`filepath.Base(name) != name` 或含 `/\` 即整份 manifest 作废 | `procgen.go:225-231` |
| 前端文件选择 | 只读用户手选文件内容（`file.text()`），不回传路径 | `App.tsx:950-967` |

### 5.4 拖拽 / 本地文件读取：不存在

`grep -rn "onDrop|FileReader|dataTransfer|dragover" frontend/src` → **0 命中**。唯一的文件输入是 `App.tsx:951-966` 的 `<input type="file">`（用户主动选择，`.json`），读的是内容不是路径。

### 5.5 订阅/节点名 → 内核规则注入：不成立

- `MainProxyGroup` 对组名做 `strings.ContainsAny(name, ",\n\r\t\x00")` 过滤（`gen.go:388`）。
- 网站规则的 `target` 在 `buildSiteRulePlan:907` 再过滤一次。
- 进程规则 payload 由 `procid.RulePayload()` 生成而非字符串拼接。
- 网站域名/类型在写入端与生成端**各校验一次**（`normalizeSiteRuleList` / `buildSiteRulePlan`）。

### 5.6 内核 API 路径注入：不成立

`api.go` 中所有含变量的路径都过 `url.PathEscape`：`:149`（proxies）、`:159`（delay）、`:231`（connections）、`:243`（providers/rules）、`:281`（providers/proxies）。`url.PathEscape` 会转义 `/`。

### 5.7 WebSocket 未授权连接：**不存在**

本项目**无 WebSocket 服务端**，`grep -rn "websocket\|Upgrader\|ws://"` 在 Go 侧 0 命中（mihomo 自身的 `/connections` WS 在控制器后面，同 A5-01 的 secret）。前端只用 `Events.On`（`App.tsx:310-343`），事件由 Go 侧 `application.EmitEvent` 主动推给**本窗口**，外部来源无法触发（`main.go:88-92` 只注册名称，发布点全在本进程内）。

---

## 6. 待验证项（需真机 / 需上游确认）

| # | 待验证 | 为什么本报告不能定论 | 建议验证方式 | 影响条目 |
|---|---|---|---|---|
| V-1 | `external-controller-cors` 的 `allow-origins: []` 是否真能关掉 `ACAO: *` | 属 mihomo 行为，非本仓库代码 | 改 `config.yaml` 试跑，`curl -H "Origin: x"` 看响应头 | A5-01 修复方案 |
| V-2 | `external-doh-server` 是否需要配套 TLS 证书 | 同上；决定 A5-03 是"LAN 暴露"还是"启动失败 DoS" | 构造 `external-doh-server: 0.0.0.0:8053` 的 config 单独跑一次 mihomo，`netstat` + `curl http://<LAN-IP>:8053/dns-query` | A5-03 定级 |
| V-3 | `external-controller-tls` 缺证书时是"内核拒绝启动"还是"该监听跳过、其余正常" | 同上 | 同上，观察 mihomo 是否退出 | A5-03 |
| V-4 | `bind-address` 是否真的不影响 `dns.listen` / `external-controller*` | mihomo 语义，未读源码（本机无该仓库源码） | 设 `bind-address: 127.0.0.1` + `dns.listen: 0.0.0.0:53`，`netstat` 看实际绑定 | §3 结论 4/5 |
| V-5 | 对 `127.0.0.1:19090` 发起 `PUT /configs` 的完整浏览器侧复现（带 secret） | 需要有效 secret + 一个本地 http 页面；本报告只做到 `curl` | 用 devtools 在任意页面 console 里 `fetch(...,{method:"PUT",headers:{Authorization:"Bearer <secret>"}})` | A5-01 档 2 |
| V-6 | 加入 CSP 后 Wails IPC 与 `wails.localhost` 资源是否仍正常 | 需要真实 WebView2 运行 | 加 CSP → `task dev` 起界面 → 确认无白屏、无 CSP 报错 | A5-07 |
| V-7 | 同机进程抢占 `19090` 后 `SetStartupValidation` 是否真的会误判成功 | 需要精确时序注入 | 在 `pickPort` 后 `time.Sleep` 钩子 + 外部进程占端口，观察 `Status().State` | A5-06 |
| V-8 | `mixed-port` UDP 17890 是否接受任意 UDP ASSOCIATE（本机任意进程） | 需要 SOCKS5 UDP 客户端 | 用 `curl --socks5` + UDP 或专用测试工具 | A5-05（不影响结论） |

---

## 7. 与 C6 的关系汇总

| 本报告条目 | 与 C6 关系 |
|---|---|
| A5-01（控制器 CORS 全开） | **新** |
| A5-02（`0600` 在 Windows 无效） | **新**（补足 Agent 1 的 ACL 现状，指出"控制根本不存在"这一根因） |
| A5-03（订阅注入监听键） | **部分重合 RP-015**（同根因，不同后果面；不重复计入 RP-015 的 P2） |
| A5-04（`kernel.log` 访问历史） | **新** |
| A5-05（混合端口免认证） | **新**（主要价值是否证"网页可借用代理"这一假设） |
| A5-06（端口 TOCTOU） | **重合 RP-038**（增量：启动校验可被冒充） |
| A5-07（无 CSP） | **新**，需与 **RP-017** 叠加（不重复计 RP-017） |
| A5-08（token 进剪贴板） | **新** |
| XSS / CSRF / 路径穿越 / WS / 参数注入 | 与 C6 §5 结论一致，本篇**独立复核并补充**：`webPage` 从未被渲染、`ImportConfig` 三重校验、manifest 文件名防护、`PathEscape` 全覆盖 |

**计数**：P2 × 3（A5-01/02/03），P3 × 5（A5-04~08），P0/P1 × 0。
