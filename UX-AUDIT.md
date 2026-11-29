# RoutePilot 易用性（UX）专项审计报告

- 项目：RoutePilot（Go + Wails v3 + React 18 + TypeScript + mihomo）
- 审计基线：`fdfeb3b`（`fix(security): W1 三路并行修复`），工作区含未提交的 W1 相关测试文件
- 审计性质：**第一阶段，只分析、不改代码**。本阶段唯一写入为本文档。
- 审计方法：逐文件通读前端（`App.tsx` 1337 行、6 个面板、`utils/constants/types`、`style.css` 1740 行）+ 后端能力矩阵核对（`service.go` 全部导出方法、`main.go` 托盘/窗口/事件、`internal/{procid,configgen,kernel,sysproxy,subscription,geoip}`）+ 实测基线命令
- 代号约定：`A1`…`A5` 对应五个子 Agent 的分工域；`UX-xx` 为全局问题编号

## 基线实测（本次实跑，非引用）

| 命令 | 结果 | 备注 |
|---|---|---|
| `cd frontend && npx tsc --noEmit` | 通过 | 17s，零输出 |
| `go version` / `node -v` | go1.27.3 / v22.22.2 | 与 `go.mod` 声明 go 1.26.0 兼容 |
| `wails3` 可用性 | `/c/Users/wpc/go/bin/wails3` 存在 | **新增后端方法后可自行生成 bindings**，这是本次改动能落地的前提 |
| 代码检索核对 | 76 个绑定方法中 **24 个前端零调用** | 见 §2.3，是"已有能力未暴露"的证据源 |

> 本轮未运行 `go build` / `go test` / `npm run build` 全量基线（第一阶段不改代码，无需回归门）。历史审计（`audit/FINAL-AUDIT.md`，基线 `39ca02c`）记录 `go build`/`go vet`/`go test`/`npm run build` 全绿，本次仅新增结论：**TypeScript 在 `fdfeb3b` 上仍为零错误**。

---

## 1. 结论摘要

### 1.1 一句话

这是一个**工程完成度远高于同类个人项目、但产品化程度明显不足**的代理控制台：内核生命周期、系统代理恢复事务、进程身份识别（路径优先 + 降级留痕）都做得比商业产品更严谨；但"普通 Windows 用户第一次打开它能不能自己上网"这条最基本的路径，**当前是断的**——没有向导、没有空状态引导、没有故障自查，所有答案都写在 `docs/usage.md` 里，而普通用户不会去读仓库文档。

### 1.2 易用性总分

**48 / 100（4.8 / 10）** — 详见 §3。分层看：

| 层次 | 评分 | 判断 |
|---|---|---|
| 视觉与工艺 | 8.0 / 10 | HUD 风格统一、动效克制、对比度达标（`--text-faint` 已提到 `#7889ab`） |
| 核心能力可达性 | 6.0 / 10 | 按程序分流确实做出来了，但入口单一、列表封顶 15 条、认不出程序 |
| 新用户自助完成率 | 2.5 / 10 | **最短板**：无向导、无引导、无诊断 |
| 反馈与容错 | 4.0 / 10 | 反馈会被滚动位置吞掉；承诺的通知实际不弹 |

### 1.3 最值得改进的 10 个问题（按优先级）

| # | 编号 | 问题 | 级别 | 一击致命点 |
|---|---|---|---|---|
| 1 | UX-01 | 首次启动无向导，新用户无法自助完成"加订阅 → 选节点 → 开接管" | **P0** | 初始页是概览，页面上没有任何"下一步"按钮 |
| 2 | UX-02 | 操作反馈被滚动位置吞掉，`note`/`err` 共用同一条横幅互相覆盖 | **P0** | 设置页往下滚 2 屏后，任何成功/失败提示都在视口外 |
| 3 | UX-06 | 「流量告警」是空开关：后端发事件，前端无人监听 | **P0** | 违反"所有按钮必须有真实业务行为" |
| 4 | UX-03 | 进程列表硬封顶 15 条，无"显示更多" | **P0** | 40+ 进程的机器上，后半段程序只能靠 130px 宽过滤框捞 |
| 5 | UX-04 | 程序行只有 `exe · 父目录`，无图标、无友好名、路径不可复制 | **P0** | 用户不知道 `svchost.exe · System32` 是不是该直连 |
| 6 | UX-05 | 概览页是展示板不是控制中心，异常时无自救入口 | **P0** | 内核崩了只有一行红字 + 日志页 |
| 7 | UX-07 | 危险操作防护不一致：原生 `confirm` × 4，停止内核/关 TUN 零确认 | **P0** | 顶栏"停止内核"紧贴状态标签，误点即全系统断网 |
| 8 | UX-08 | 没有任何故障诊断能力，排障全靠读 mihomo 日志 | **P1** | 普通用户看不懂 `initial configuration error` |
| 9 | UX-09 | 订阅有效性无闭环：失败只有一句异常串，无原因分层、无重试路径 | **P1** | 证书错误要 `error` 含"证书"两字才出现救援按钮 |
| 10 | UX-10 | 设置页"一锅炖"：常用/高级混排，12 行的"运行信息"里塞了 5 个设置项 | **P1** | 想改"开机自启"要滚到页面最底部第 20 行 |

紧随其后（P1/P2，见 §6）：无响应式与最小窗口、导航不可键盘操作、文档与 UI 三处不一致、内核升级进度事件未注册。

### 1.4 三条结构性判断

1. **问题不在"缺功能"，在"缺入口与缺反馈"。** 按程序分流、多订阅、智能分流、站点规则、地图多出口、托盘切节点——这些都在，且实测可用。真正缺的是把已有能力串成一条用户能走的路。
2. **现有交互有一处系统性缺陷：反馈载体只有一条横幅。** 见 §8.1，它导致"点了没反应"的错觉反复出现（`App.tsx:766` 的注释就是开发者自己被这个坑坑过之后打的补丁）。
3. **后端已有两个"半成品"必须收编而不是重造**：`IgnoreProcess/IgnoredProcesses`（忽略名单，无 UI、**且没有移除接口**）和 `QuickNodes/QuickSelectNode`（托盘用）。A1 的"新程序通知"、A4 的"托盘程序分流"必须建在它们之上。

---

## 2. 现状盘点（必须以此为准，后续不得重复实现）

### 2.1 信息架构现状

```
侧栏 198px 固定  │ 概览 / 节点 / 连接 / 日志 / 设置        + 底部：系统代理开关、状态灯
顶栏 56px        │ 页面标题 + 模式胶囊 + 停止/启动内核
主区 .page       │ 单列纵向流，overflow-y:auto，padding 18/22
```

| 页面 | 实际内容（按渲染顺序） |
|---|---|
| 概览 | 地图（常驻挂载，`display` 切换）→ 内核状态卡 + 实时流量卡（2 列）→ 24 小时流量卡 →「按程序分流」**纯说明文字卡** |
| 节点 | 代理模式切换行 → 订阅卡（多订阅列表）→ 节点卡（过滤/排序/测速 + 2 列节点网格 + 右键菜单） |
| 连接 | 进程策略卡（列表 15 条封顶）→ 活动连接表（200 行分页）→ 站点出口小弹窗 |
| 日志 | 搜索/级别/计数/导出/清空 + 日志流 |
| 设置 | 网络接管（流量接管、网站分流）→ 流量告警 → 数据与备份 → 系统信息（内核/端口/目录/经纬度/进程识别/自启/全部直连/订阅/代理方式/权限） |

### 2.2 已有功能清单（**已实现，禁止重复开发**）

**按程序分流（核心差异化，完成度最高）**
- 三态策略 `proxy / direct / follow` + `target:<节点或策略组>`，落库为 `path:<小写全路径>` / `name:<小写exe>`（`internal/procid`），**同名不同目录不合并**，降级为名称匹配时界面标「仅名称」并留日志（`ConnectionsPanel.tsx:191-198`）
- 改完即刻生效：纯 direct/proxy 走 rule-provider 热刷新；涉及指定节点才重载配置（`service.go:6215-6243`），并补断旧连接
- 已设规则但当前没连接的程序也留在列表（`ConnectionsPanel.tsx:83-85`）
- 前端乐观更新 + 4 秒守卫 + 失败回滚（`App.tsx:691-720`、`1037-1067`）
- 进程过滤（名/路径）、单条连接断开、全部断开（带确认）、目标域名出口规则（精确/后缀）

**订阅**
- 多订阅并存、点击切换（按 URL 定位而非下标）、立即刷新、自动更新（按订阅自带周期）、`subscription-userinfo` 解析为用量/到期、`insecure` 跳过证书校验 + 一键恢复、复制订阅链接
- 拉取侧已有有效性底线：HTTP 非 2xx / 空内容 / **解析出 0 节点** 均报错（`internal/subscription/fetch.go:289-323`）

**节点**
- 全量测速 / 单节点测速、收藏置顶、按延迟排序、延迟历史趋势（↑↓→ + 悬停 5 次记录）、过滤、右键菜单（设出口/测速/收藏/复制名）、2 列网格

**接管与生命周期**
- 系统代理（注册表 + WinHTTP，带快照/回滚/待恢复重试）、TUN（快照 + 提权 + 与系统代理互斥）、模式 rule/global/direct、内核看门狗、网络健康检查、崩溃事件、启动恢复决策
- 窗口位置尺寸记忆 + 虚拟屏钳制（`main.go:233-237`、`285-314`）、关窗隐藏不退出、单实例互斥

**托盘（已有，易被误判为缺失）**
- 显示窗口 / 系统代理 checkbox / TUN checkbox / 代理模式三选 radio / **切换节点子菜单（前 8 个，收藏优先，60s 按签名重建）** / 退出
- 图标状态色（绿/黄/红）+ tooltip（`main.go:365-513`）

**设置**
- 内核检查更新/升级/回退内置、开机自启、地图本机经纬度、流量告警阈值、全部直连、权限显示、提权重启、导出/导入配置、查看生效规则（可过滤，200 条截断）、打开数据目录、流量历史 24h 图

**通知**
- WebView2 Notification：订阅自动更新 / 内核崩溃 / 网络降级（`App.tsx:31-51`、`310-343`）

**日志**
- 增量拉取（`LogsSince` + 序号 + 代数防串）、搜索、级别过滤、导出、清空、接近底部才自动跟随

### 2.3 后端有、前端零调用的能力（24 个，本次专项的"免费弹药"）

`Attach` `Boot` `ClearSubscription` `DeleteSiteRule` `HomeLocation`* `IgnoreProcess` `IgnoredProcesses` `IsAdmin` `IsFavorite` `Logs` `MarkQuitting` `Mode` `ProxyEnabled` `QuickNodes` `QuickSelectNode` `Quitting` `RemoveSubscription` `RestartKernel` `SaveWindowBounds` `SetSiteRule` `Shutdown` `SwitchSubscription` `SystemProxyState` `TUNState` `WindowBounds`

（`*` 为多行调用写法逃过首次检索，实际已用；其余 24 个确认前端零调用。）

| 能力 | 现状 | 本次用途 |
|---|---|---|
| `IgnoreProcess` / `IgnoredProcesses` | 只有"加"，**没有移除接口**；无 UI；随配置导出 | A1「新程序通知 · 不再提示」必须复用，并**补 `UnignoreProcess`** |
| `QuickNodes` / `QuickSelectNode` | 仅托盘在用 | A4 托盘"程序分流"可复用同一选择器逻辑 |
| `SystemProxyState` / `TUNState` / `ProxyEnabled` / `Mode` / `IsAdmin` | 仅托盘与内部使用 | A3 诊断中心**直接作为真实检测数据源**，不必新写读注册表代码 |
| `RestartKernel` | 未暴露到 UI | A3「一键修复」的安全动作之一 |
| `WindowBounds` / `SaveWindowBounds` | 仅 `main.go` | A5 小尺寸适配需要读当前尺寸做断点 |

### 2.4 后端**确实没有**、本次必须新增的能力

| 缺口 | 影响的分工 | 备注 |
|---|---|---|
| 首启标记 / 向导进度持久化 | A2 | `appState` 无任何 onboarding 字段 |
| 诊断类接口（DNS/TUN 适配器/链路） | A3 | 无任何 `Check*` / `Diagnose*` 方法 |
| 进程图标 / 友好名 | A1 | 无任何 shell32 / version.dll 调用 |
| 批量改策略 / 撤销日志 | A1 | 只能循环单条 → N 次配置重载 |
| 手动选 exe（原生文件对话框） | A1 | WebView2 的 `<input type=file>` 拿不到完整路径 |
| 全局热键注册 | A4 | 现有 "全局快捷键" 实为**窗口内** keydown（`App.tsx:840-865`） |
| 忽略名单移除 | A1 | 见 §2.3 |
| `traffic-alert` 前端监听 | A4/A5 | 后端已 emit，前端无 `Events.On` |

---

## 3. 易用性评分细则

| # | 维度 | 权重 | 得分 | 加权 | 评分依据（可核查） |
|---|---|---|---|---|---|
| 1 | 首次上手（无订阅 → 能上网） | 20% | 2.5 | 0.50 | 无向导；初始 tab 是 `overview`（`App.tsx:172`）；概览空状态下无 CTA；`docs/usage.md` 是唯一指引 |
| 2 | 核心任务效率（日常按程序分流） | 18% | 6.0 | 1.08 | 三态+指定节点做得好；但 15 条封顶、无批量、无图标、过滤框 130px |
| 3 | 状态可见性 | 14% | 5.5 | 0.77 | 状态灯/模式胶囊/延迟色齐备；但"为什么没走代理"无解释（需读 chains） |
| 4 | 反馈与错误恢复 | 12% | 4.0 | 0.48 | 单横幅 + 滚动吞反馈；`note`/`err` 互相覆盖；无 Toast 栈；无撤销 |
| 5 | 危险操作防护 | 8% | 5.0 | 0.40 | 4 处原生 confirm（删订阅/全断/升内核/回退）；停止内核、关 TUN 零确认 |
| 6 | 信息架构与导航 | 10% | 6.0 | 0.60 | 五页划分合理；设置页混排；无命令面板；无诊断入口 |
| 7 | 视觉与一致性 | 6% | 8.0 | 0.48 | 设计系统统一（`--accent` / `.card` / `.kv`）；少数内联样式散落 |
| 8 | 键盘与无障碍 | 6% | 3.0 | 0.18 | 58 个 `<button>` 但仅 11 个 aria-*；导航是 `<div onClick>` 不可聚焦；switch 无 `aria-checked` |
| 9 | 文案与文档一致性 | 4% | 5.0 | 0.20 | 中英混排未统一；`usage.md` 三处与 UI 不符（见 §6.9） |
| 10 | 自适应与缩放 | 2% | 3.0 | 0.06 | `style.css` 仅 1 个 `@media`（`prefers-reduced-motion`）；无最小窗口尺寸；多处 `calc(100vh - Npx)` 硬编码 |
| **合计** | | **100%** | | **4.75** | **48 / 100** |

> 计分口径：5.0 = 达到同类商业产品（Clash Verge / v2rayN 新版）中位水平；8.0+ = 明显优于同类。首次上手给 2.5 而非 0，是因为订阅输入框的 placeholder 直接给了完整 URL 形态、节点页空状态有「+ 添加订阅」按钮（`NodesPanel.tsx:360-370`）——有路，但没人领着走。

---

## 4. 十个问题的详细方案

### UX-01｜首次启动无向导（P0）

**现象**：全新机器启动后落在概览页：地图上只有一个绿点（本机），内核状态卡显示版本 + `PID`，"实时流量"全 0，"按程序分流"是一段 80 字说明。没有"去添加订阅"，没有"你现在还没接管流量"的提示。

**证据**：`App.tsx:172` 初始 `tab="overview"`；`OverviewPanel.tsx:113-122` 该卡只有文字；`service.go:739-852` `Boot()` 无条件启动内核（即使无订阅），所以状态灯是绿的——**绿的让人以为已经好了**。

**影响**：新用户第一步就卡住，且误判"已经能用"。

**方案**：见 §5.2（A2）。核心是"三问三步"：`你主要用浏览器还是全部程序 → 粘贴订阅链接 → 现在开接管`，每步都可跳过、可返回、可中断续做。

**难度**：M（前端 ~500 行新组件 + Go 侧 4 个小方法）。

### UX-02｜反馈被滚动吞掉，`note`/`err` 互相覆盖（P0）

**现象**：反馈只有一条横幅，渲染在 `.page` 容器顶部（`App.tsx:1186-1192`）。`.page` 是滚动容器（`style.css:361-365`），用户在设置页滚到下半部分时，横幅在视口之外——点"保存"看起来毫无反应。此外 `err` 与 `note` 同时存在时两条横幅叠加，且 `banner` 由 `err || bootErr || (running ? "" : error)` 决定（`App.tsx:1159`），**长驻错误会永久压住操作反馈**。

**证据**：`App.tsx:765-766` 的注释是开发者自认："全局提示条在 .page 顶部，用户滚到设置页底部时根本看不见——点了按钮像没反应就是这个原因"，随后为"检查更新"单独加了 `coreCheckMsg` 贴按钮。这是**局部打补丁**，系统性缺陷仍在：`onExportConfig`、`onImportConfig`、`SetTrafficAlertLimit`、`SetHomeLocation`、`onToggleAutoStart`、站点规则增删改全部受影响。

**方案**：见 §5.5（A5）+ §8.1（统一反馈契约）。落点：右下角固定 Toast 栈（`position: fixed`），最多 3 条，`success/error/info` 三色，支持 8 秒内"撤销"动作；长驻状态（`bootErr`、内核崩溃原因）改为可折叠的状态条，不占用瞬时反馈通道。

**难度**：S（新组件 + 替换调用点，无后端改动）。

### UX-06｜流量告警是空开关（P0）

**现象**：设置页写"当日流量超过阈值时弹出系统通知"，但：

- 后端 `service.go:3371` `s.app.Event.Emit("traffic-alert", ...)` 发出事件
- `main.go:92` 注册了该事件
- **前端 `App.tsx:311-342` 只监听了 4 个事件，没有 `traffic-alert`**

→ 用户设了阈值，永远收不到通知。

**证据**：`grep -rn "Events.On" frontend/src` 结果只有 `sub-auto-updated` / `kernel-crashed` / `core-update-progress` / `network-degraded`。

**同族缺陷**：`core-update-progress` 被前端监听（`App.tsx:325`）、被后端 emit（`service.go:3707`），但**未在 `main.go:86-93` 的 `init()` 里注册**，而该处注释明确写着"Emit 的事件必须在这里注册，否则前端 Events.On 收不到"。因此"更新中 42%"的进度大概率永远不显示。此项需真机验证后定性（P1）。

**方案**：前端补 `traffic-alert` 监听 → `notify()` + Toast；`main.go` 补注册 `core-update-progress`。两处改动各 ≤3 行。

**难度**：XS。**风险**：极低（纯增量）。

**验收**：把阈值设为 1MB，跑满 1MB 流量，窗口隐藏状态下能收到 Windows 通知。

### UX-03｜进程列表 15 条封顶（P0）

**现象**：`PROC_LIST_MAX = 15`（`constants.ts:22`），`filteredProcs.slice(0, PROC_LIST_MAX)`（`ConnectionsPanel.tsx:179`），**没有"显示更多"**。桌面容器只有 `max-height: 236px`（`style.css:1055-1060`），实际一屏只能看 6 行左右。

**影响**：一台日常 Windows 机器同时联网进程 30-60 个。用户想让"迅雷直连"不吃代理，必须先知道它叫 `Thunder.exe`，再用 130px 宽的过滤框输入。若不知道名字 → 无法完成核心任务。

**方案**（A1）：去掉硬上限，改为容器内滚动 + 虚拟化不需要（≤300 行 DOM 可接受，`useMemo` 已就位）+ 分组视图（运行中 / 已停止 / 最近使用）+ 过滤维度扩展（名/路径/策略/是否有连接）。详见 §5.1。

**难度**：S-M。**风险**：每个连接轮询 1.2s（`POLL_MAIN_MS`）会重算列表，行数从 15 涨到 100+ 后需保证不抖：行组件 `React.memo` + 只对 `(key, policy, count)` 建签名。

### UX-04｜认不出程序是什么（P0）

**现象**：程序行显示 `procKeyLabel` = `basename · 父目录名`（`utils.ts:21-29`），例如 `chrome.exe · Chrome`。没有图标，没有产品名（"Google Chrome"），完整路径只在 `title` 悬停提示里（`ConnectionsPanel.tsx:189`），**不能复制**。

**影响**：`msedge.exe · Edge` 能认，`svchost.exe · System32`、`a1b2c3.exe · Temp`、中文名 exe 就完全靠猜。而"该不该直连"恰恰要求知道这是什么软件。

**方案**（A1）：图标（shell32 提取，32×32，按路径+mtime 缓存，失败降级为首字母色块）+ 友好名（version resource `FileDescription`，失败降级 basename 去 `.exe`，再失败用已知映射表）+ 路径行（左截断 + 复制按钮 + 可选"在资源管理器中显示"）。**不引入新依赖**：`golang.org/x/sys/windows` 已具备全部所需调用。详见 §5.1。

**难度**：M（Win32 GDI + PNG 编码，约 200 行；必须异步缓存，不能阻塞 UI 线程）。

### UX-05｜概览页不是控制中心（P0）

**现象**：概览 4 个区块全是"看"，0 个"做"。`OverviewPanel.tsx:113-122` 用一段 80 字说明替代了「按程序分流」入口。异常时（内核崩溃、订阅过期、代理未接管）概览页没有任何红点/入口。

**影响**：用户打开软件的第一屏无法回答"我现在安全吗、要改哪里"。

**方案**（A4）：概览改为"状态 + 主控 + 摘要"三段式：顶部状态英雄卡（已保护/未接管/异常 + 主开关 + 当前出口 + 一键测速 + 异常时"诊断"按钮），中部三小卡（出口 / 分流概况 / 订阅余量到期），下部保留地图与 24h 图。删除纯文字卡。详见 §5.4。

**难度**：S（数据全部已有：`status`/`traffic`/`conns`/`procRules`/`sub`/`nodes`）。

### UX-07｜危险操作防护不一致（P0）

**现象**：

| 操作 | 当前防护 | 评价 |
|---|---|---|
| 停止内核（顶栏） | **无**（`Topbar.tsx:33-39`） | 紧贴模式胶囊，误点全系统断网；TUN 下直接掉全部流量 |
| 关闭 TUN（设置） | **无**（`SettingsPanel.tsx:316-321`） | 同上 |
| 全部断开 | `window.confirm`（`App.tsx:740`） | 文案好，但样式与产品割裂 |
| 删除订阅 | `window.confirm`（`App.tsx:476`） | 同上 |
| 升级内核 | `window.confirm`（`App.tsx:889`） | 同上 |
| 回退内核 | `window.confirm`（`App.tsx:918`） | 同上 |
| 导入配置（覆盖） | **无** | 会覆盖订阅 + 进程规则，静默生效（`App.tsx:950-967`） |
| 断单条连接 | 无 | 可接受（代价低） |
| 全部直连 | 开关即生效 | 可接受（有明确 label），但建议首次弹一次说明 |

**方案**（A5）：统一 `ConfirmDialog` 组件（标题/正文/危险色/确认词/可要求输入"停止"二字），替换 4 处原生 confirm，补 3 处缺失确认（停止内核、关 TUN、导入配置）。`window.confirm` 在 WebView2 里是阻塞式原生框，无法主题化、无法在确认前展示上下文（例如"当前有 37 条连接"）。

**难度**：S。**风险**：确认弹窗过多会引发"确认疲劳"，因此只对**不可一键撤销 + 影响全局连通性**的操作强制，其余走"执行 + Toast 撤销"。

### UX-08｜无诊断能力（P1）

**现象**：可观测性全部堆在"日志"页（mihomo 原始输出），需要用户把 `Failed to fetch` / `initial configuration error` 翻译成"节点挂了 / 订阅坏了"。概览、侧栏、托盘都没有"检查一下"。

**方案**（A3）：新增「诊断」页 + 7 项真实检测 + 分级结论 + 单项修复（需确认）+ 报告导出（**必须脱敏订阅 token**）。详见 §5.3。

**难度**：M-L（7 个检测器，其中 TUN 适配器枚举与 DNS 探测是新增 Win32/网络代码）。

### UX-09｜订阅有效性无闭环（P1）

**现象**：`onSubscribe` 只有 `try/catch` → 失败写 `err`（`App.tsx:435-443`）。失败原因原样抛给用户（例如 `订阅返回 HTTP 403`），没有"是链接过期 / 需要忽略证书 / 网络不通 / 内容不是订阅"的分层判断。跳过证书校验的救援按钮**仅当 `sub.error` 字符串包含"证书"** 才出现（`NodesPanel.tsx:274`），依赖后端文案措辞。

**方案**（A2）：订阅步骤内联"体检结果"：`URL 合法性 / 可达性(HTTP 状态+耗时) / 内容类型 / 节点数 / 是否需要忽略证书 / 流量与到期`，每项独立状态，失败给一条明确下一步。落到向导第 2 步与节点页订阅卡（复用同一组件）。

**难度**：S-M（后端已有 0 节点校验与 TLS 错误识别 `fetch.go:175`，只需把细分原因结构化返回）。

### UX-10｜设置页混排（P1）

**现象**：一张 `.card` 里 12 个 `.kv` 行，混着只读信息（内核版本/端口/数据目录/订阅/权限）与可交互设置（地图经纬度、进程识别、开机自启、全部直连）。"全部直连"是最危险的模式开关，却和"数据目录"这种只读行并列（`SettingsPanel.tsx:755-766`）。"进程识别"是硬编码字符串 `always（已开启）`（`:741-743`），虽然与 `configgen/gen.go:299` 一致，但属于"写死的真相"，配置若变会撒谎。

**方案**（A5）：四组分类 + 高级折叠 + 组内搜索；"全部直连"移入"排查工具"子组并给一次说明弹层；"进程识别"改为读配置渲染（或直接删掉，因为不可配置）。

**难度**：S-M（纯前端重组，但涉及设置页整体重写，须单一 owner）。

---

## 5. 五个分工域的完整方案

> 每节都给出：现状分析 → 已有功能清单 → UX 问题 → 改进方案（含新增 API 签名）→ 涉及文件 → 难度 → 风险 → 验收标准。

### 5.1 A1 · 进程管理中心

#### 现状分析

进程策略现在是**一张卡嵌在「连接」页顶部**（`ConnectionsPanel.tsx:148-253`），与"活动连接表"上下相邻。数据来源：`conns` 聚合 + `procRules`（`App.tsx:76-107` 逻辑在组件内 `useMemo`）。身份键由后端 `procid` 保证路径优先，前端只做展示（`utils.procKeyLabel`）。

#### 已有功能清单（不得重复实现）

1. 三态 + 指定节点（含失效目标保留显示 `已失效：xxx`）
2. 路径身份聚合，同名程序不合并；降级身份标「仅名称」+ 悬停解释
3. 已设规则但未运行的程序仍在列表
4. 文本过滤（匹配 key 与 label，即含完整路径）
5. 单条改策略：乐观更新 + 4s 守卫 + 失败回滚 + "N 条旧连接已断开"提示
6. 连接数徽标（`N 连接` / `未运行`）

#### UX 问题

| 编号 | 问题 | 证据 |
|---|---|---|
| A1-1 | 15 条硬上限，无"显示更多" | `constants.ts:22`、`ConnectionsPanel.tsx:179` |
| A1-2 | 无图标、无友好名，路径不可复制 | `ConnectionsPanel.tsx:189-199` |
| A1-3 | 只能按文本筛，不能按"策略/是否运行/连接数"筛 | `ConnectionsPanel.tsx:101-107` |
| A1-4 | 无多选、无批量 | 全局检索无 checkbox 相关代码 |
| A1-5 | 无"最近使用"，一次性程序（安装包、更新器）改完规则后彻底消失 | 列表仅由 `conns ∪ procRules` 构成 |
| A1-6 | 无法手动添加未运行过的程序（规则只能被动产生） | 无文件选择入口；后端无对应方法 |
| A1-7 | 无模板，重复场景每次手点 3-5 次 | 无相关代码 |
| A1-8 | 无新程序提示，忽略名单（`IgnoreProcess`）完全没暴露且**无移除接口** | §2.3 |
| A1-9 | 撤销只有隐式失败回滚，没有显式"撤销上一次" | `App.tsx:702-719` |

#### 改进方案

**布局**：从「连接」页抽出独立卡片区（仍留在连接页，不新增页面），结构：

```
┌ 程序（ProcessPanel） ───────────────────────────────────────────────┐
│ [搜索 名/路径]  [状态▾ 全部|运行中|已停止]  [策略▾ 全部|代理|直连|跟随|指定]  [共 63 个 · 12 已设策略] │
│ ───────────────────────────────────────────────────────────────── │
│ ☐ [ico] Google Chrome      chrome.exe        210 连接   [代理|直连|跟随]  [指定节点▾] │
│              C:\Program Files\Google\Chrome\Application\chrome.exe  ⧉ │
│ ☐ [ico] 迅雷               Thunder.exe       未运行     [代理|直连|跟随]  [指定节点▾] │
│ ───────────────────────────────────────────────────────────────── │
│ 已选 3 项  →  [批量设为: 代理 | 直连 | 跟随]  [指定节点▾]  [取消]        │
└────────────────────────────────────────────────────────────────────┘
```

**逐项设计**

1. **图标**：`ProcessIcon(key) string` 返回 `data:image/png;base64,...`。实现走 `SHGetFileInfoW(SHGFI_ICON|SHGFI_SMALLICON)` → `GetIconInfo` + `DrawIconEx` 到 32bpp DIB → `png.Encode`。缓存 `map[path]{dataURL, mtime}`，TTL 进程内常驻。**失败一律降级**为首字母色块（`hue = hash(key) % 360`），确保永不出现空白格。
2. **友好名**：`ProcessInfoBatch(keys []string) []ProcInfo`（批量，单次 IPC）返回 `{key, displayName, exeName, path, exists, degraded}`。`displayName` 取自版本资源 `FileDescription`（`GetFileVersionInfoW` + `VerQueryValueW("\StringFileInfo\040904B0\FileDescription")`），空则用 basename 去后缀，再空用已知表（`chrome.exe → Google Chrome`、`wechat.exe → 微信`…，20 条以内硬编码）。
3. **路径**：同行第二行，`direction: rtl` 左截断（保留文件名），点击整行复制；`⧉` 按钮 `navigator.clipboard.writeText`（已在 `App.tsx:1324` 使用，无需新依赖）；右键菜单加"在资源管理器中显示"→ `RevealProcess(key)`（`ShellExecuteW explorer /select,`）。
4. **筛选**：三组筛选并列，均为本地计算。状态来自 `count > 0`；策略来自 `procRules[key]` 的四分类；连接数排序点表头式切换。
5. **批量**：行首 checkbox + 表头全选（作用于**当前筛选结果**，选中数在批量条上明示）。批量条固定在卡片底部（`position: sticky`）。提交走：
   ```go
   // 一次持久化、一次配置重载、一次旧连接清理；不循环调用 SetProcessRule。
   type BatchResult struct { Changed int; ClosedConns int; Token string }
   func (s *CoreService) SetProcessRulesBatch(changes map[string]string) (BatchResult, error)
   ```
   实现要点：复制 `s.procRules` → 应用全部变更 → 校验全部 target（任一非法则整体不落盘）→ `persistProcRuleSnapshot` 一次 → 若涉及 target 则一次 `reloadConfig` → 统一 `closeProcessConnections`。**必须复用现有 `rulesMu` 与 generation 发布路径**，不能另起一套写入。
6. **最近使用**：新增 `RecentProcesses() []RecentProc`（`{key, lastSeen}`，环形缓冲 30 条，落 `recent-procs.json`），在 `Connections()` 采样时顺手更新（已有 1.2s 节拍，零额外轮询）。UI 上"运行中"分组之后追加"最近使用"分组（灰显 + 显示"N 分钟前"），保证一次性程序改完规则后仍可见。
7. **手动添加**：`PickExecutable() (string, error)` → `GetOpenFileNameW`（filter `*.exe`）→ 后端转 `procid.FromProcess("", path).Key` → 返回 key，前端把它并入列表（不存在于 conns/procRules 时以"未运行"呈现）。
8. **模板**：`ProcessTemplates()/SaveProcessTemplate(name, map)/ApplyProcessTemplate(name)/DeleteProcessTemplate(name)`，落 `proc-templates.json`。内置 3 个只读模板（"游戏直连"＝选中 exe 设 direct，"下载走指定节点"＝选中 exe 设 target，"办公跟随规则"＝follow），自定义模板可存。UI 入口：批量条右侧"存为模板 ▾"与"套用模板 ▾"。
9. **新程序通知**：前端做集合差分（`seenKeys`，会话内）；命中且不在 `IgnoredProcesses()` 时，弹出**非模态**底部内联卡（不是 modal——1.2s 轮询下 modal 会毁掉操作）：
   ```
   [ico] 新程序正在联网：Thunder.exe   [代理] [直连] [跟随规则] [详情] [不再提示]
   ```
   窗口隐藏时改走 Windows 通知（复用 `notify()`）。"不再提示"调 `IgnoreProcess`。**必须在设置页提供"已忽略的程序"列表 + 恢复按钮** → 为此新增：
   ```go
   func (s *CoreService) UnignoreProcess(proc string) error
   ```
   （`loadIgnored`/`IgnoreProcess` 已有，新增移除并落盘即可。）
10. **撤销**：后端变化日志（单层或 10 深），`SetProcessRulesBatch` 返回 `Token`；
    ```go
    func (s *CoreService) UndoProcessChange(token string) error
    ```
    Toast 里给"撤销"按钮，8 秒窗口（复用 `TOAST_NOTE_MS` 同族常量，新增 `TOAST_UNDO_MS = 8000`）。撤销本质是"用旧快照再发布一次"，因此天然幂等、不破坏 generation 机制。

#### 涉及文件

| 文件 | 变更 | owner |
|---|---|---|
| `frontend/src/components/ProcessPanel.tsx` | **新增**（主容器 + 筛选 + 批量条） | A1 |
| `frontend/src/components/proc/ProcRow.tsx` | 新增（行 + 图标 + 路径 + 三态） | A1 |
| `frontend/src/components/proc/NewProcPrompt.tsx` | 新增（新程序内联卡） | A1 |
| `frontend/src/components/proc/TemplateMenu.tsx` | 新增 | A1 |
| `frontend/src/components/ConnectionsPanel.tsx` | 移除进程卡，仅保留连接表与站点弹窗 | A1（唯一一次） |
| `frontend/src/hooks/useProcCenter.ts` | 新增（聚合/筛选/选中/差分） | A1 |
| `frontend/src/constants.ts` | 删 `PROC_LIST_MAX`，新增 `TOAST_UNDO_MS`、`PROC_RECENT_MAX` | A1 |
| `service.go` | 新增 8 个方法 + `ProcInfo` 等类型 | A1 |
| `service_procicon_windows.go` | 新增（shell32/version.dll 封装） | A1 |
| `frontend/bindings/**` | 重新生成 | 集成 owner |

#### 技术实现难度

| 子项 | 难度 | 估算 |
|---|---|---|
| 列表重构 + 筛选 + 批量 UI | S | 1.5 天 |
| 批量 API + 撤销 | M | 1 天（规则串行/发布路径要读透） |
| 图标 + 友好名 | M | 1.5 天（GDI 编码 + 缓存 + 降级） |
| 最近使用 + 手动添加 + 模板 | S | 1 天 |
| 新程序通知 + 忽略名单闭环 | M | 1 天 |

#### 潜在风险

1. **破坏进程识别语义**（最高风险）：任何展示层改动都不得改变 `key`（`path:<小写>` / `name:<小写>`），`ProcInfoBatch` 只读不写；批量接口必须按 `procid.ParseKey` 校验，非法键整体拒绝。
2. **批量 = N 次配置重载**：若实现偷懒循环 `SetProcessRule`，10 个程序会触发 10 次内核 reload，TUN 下会看到明显断流。必须单次发布。
3. **图标提取阻塞**：`SHGetFileInfo` 对网络路径/被杀进程可能耗时数百毫秒。必须放 goroutine + 磁盘缓存，前端先渲染色块占位。
4. **忽略名单是名称级**：`sanitizeProcName` 拒绝路径（`service.go:5439-5452`），所以"不再提示"对同名程序会一起静默。UI 必须写明"同一 exe 名的程序将一起静默"。
5. **DOM 膨胀**：100+ 行 × 1.2s 重渲染。行组件 `memo` + 传给行的 props 只允许原始值。

#### 验收标准

- 63 个程序的机器上，滚动可见全部程序；无"显示更多"按钮也能到达最后一条。
- 选中 5 个程序批量设 direct：后端只发生 **1 次** `reloadConfig`（`debug.log` 中 `StopKernel`/`SetProcessRule` 相关记录计数可验），Toast 出现"撤销"，点撤销后 5 条规则全部回到原值。
- 断网的机器（无网络）打开列表：图标 100% 有占位，不出现空白/长白屏。
- `go test ./...` 全绿；新增测试覆盖：批量原子性（含一个非法 target 时全不生效）、撤销幂等、`UnignoreProcess` 落盘。
- 原有用例 `c4_procgen_test.go` / `process_identity_test.go` / `real kernel_procgen_test.go` 全绿（证明未动身份/发布逻辑）。

---

### 5.2 A2 · 首次启动向导

#### 现状分析

无任何 onboarding 概念。`appState` 结构（`service.go:5536-5611`）字段只有 mode/TUN/代理/selections/窗口/经纬度/收藏/智能分流。`Boot()` 无条件建配置并启动内核，所以首启"看起来一切正常"（绿灯），但实际没有订阅、没有节点、未接管流量。

#### 已有功能清单（不得重复实现）

1. 订阅添加 + 拉取 + 校验（0 节点即报错）
2. 全量/单节点测速（真实 `Delay`）
3. 系统代理开关（免管理员）、TUN 开关（需管理员）+ `RelaunchElevated`
4. 权限检测（`status.admin`）、内核状态（`status.state`）
5. 提权重启后窗口自动重开（`main.go:274` 路径）
6. 配置持久化框架（`appState` + `writeFileAtomic` + 版本兼容检查）

#### UX 问题

| 编号 | 问题 |
|---|---|
| A2-1 | 首启无任何差异化呈现，绿灯误导"已可用" |
| A2-2 | 三步（订阅/节点/接管）分散在 3 个页面、2 个区域，无顺序提示 |
| A2-3 | 订阅失败只有异常串，无"下一步该做什么" |
| A2-4 | 系统代理 vs TUN 的选择需要理解"什么程序读系统代理"，无通俗解释 |
| A2-5 | 无管理员权限时没有任何前置告知，用户点 TUN 才发现开关是灰的 |
| A2-6 | 中断后无恢复；下次启动又要从头找 |
| A2-7 | 老用户升级若加向导会**重复弹出**（必须做迁移判定） |
| A2-8 | 无"重新配置"入口（老用户想再走一遍流程无处可去） |

#### 改进方案

**触发判定（后端）**

```go
type OnboardingState struct {
    Needed    bool   // 未完成 且 无激活订阅
    Step      int    // 1..5，0 表示未开始
    Skipped   bool
    Completed bool
}
func (s *CoreService) Onboarding() OnboardingState
func (s *CoreService) SetOnboardingStep(step int) error
func (s *CoreService) CompleteOnboarding(skip bool) error
func (s *CoreService) ResetOnboarding() error
```

`Needed` 的判定必须同时满足：`!st.OnboardingDone && sub.url == "" && len(s.subs) == 0`。

**老用户迁移（关键）**：`loadAppState` 读到 `OnboardingDone == false` 且 `sub.url != ""` → 视为已完成并静默落盘。这样升级不会弹窗（A2-7）。

**步骤设计（5 步，每步都可跳过/返回）**

| 步 | 标题 | 内容 | 真实数据源 |
|---|---|---|---|
| 1 | 你主要拿它做什么 | 两选一卡片：**只让浏览器/微信走代理**（系统代理，免管理员）/ **所有程序都走代理**（TUN，需管理员）。选 TUN 且 `!admin` → 就地显示"需要授权" + `RelaunchElevated` 按钮 | `status.admin` |
| 2 | 添加订阅 | URL 输入 + 粘贴按钮 + "体检"结果 5 项（合法性/可达性/内容类型/节点数/是否需忽略证书）；成功显示 `N 个节点 · 剩 X GB · YYYY-MM-DD 到期`。允许"我还没有订阅，先跳过" | `Subscribe()` + `Subscription()` |
| 3 | 挑一个节点 | 自动测速前 4 个 + 显示延迟色，默认选最快；也可"我自己选"跳节点页 | `TestAllNodes()` + `SelectNode()` |
| 4 | 开始接管 | 按第 1 步的选择显示唯一开关（系统代理 或 TUN），拨上后**验证**：`proxyOn` 为真 / `tun` 为真，并显示"已接管 ✓" | `SetSystemProxy` / `SetTUN` |
| 5 | 完成 | 三条后续引导（① 连接页给程序分流 ② `Ctrl+K` 任何操作 ③ 关窗后仍在托盘运行）+「打开连接页」/「知道了」 | 静态 |

**交互约束**
- 全屏遮罩 + 右侧窄卡片（不遮挡左侧导航，用户随时可逃）。
- 底部固定：`[跳过]` `[上一步]` `[下一步/完成]`；右上角 `×` = 跳过并记录 `Skipped`（老用户不再弹，但设置页保留"重新配置向导"入口）。
- 每步 `SetOnboardingStep` 落盘 → 中途退出可续（A2-6）。
- **永不阻塞**：即使用户关掉向导，所有页面功能照常可用；向导只是"覆盖层"，不是路由闸门。
- 拉取订阅超时（后端 90s）×  → 向导内单独 30s 超时 + "网络较慢，继续等待/跳过"。

#### 涉及文件

| 文件 | 变更 |
|---|---|
| `frontend/src/components/onboarding/OnboardingWizard.tsx` | 新增（容器 + 步骤路由） |
| `.../onboarding/steps/Step*.tsx` | 5 个新增 |
| `.../onboarding/useOnboarding.ts` | 新增（状态机 + 落盘调用） |
| `App.tsx` | 仅在 `<div className="app">` 内追加一次渲染（**单点、由集成 owner 合并**） |
| `service.go` | 新增 4 方法 + `appState` 加 3 字段（`OnboardingDone/OnboardingStep/OnboardingSkipped`） |
| `SettingsPanel.tsx` | 末尾"重新运行配置向导"按钮（A5 合并时加入，避免同文件冲突） |

#### 难度与风险

难度 **M**（约 3 天）。风险：
1. `appState` 加字段必须兼容旧文件（缺失 = false），且**不能**让"有订阅但无标记"的老用户被弹窗——迁移判定是硬要求。
2. 第 4 步"拨开关"会真实修改系统代理/TUN。若用户在向导里选了 TUN 又中途退出，必须保证状态一致（不要"选了一半"）。做法：只在用户点"下一步"时提交，不在选择时提交。
3. 提权重启会把窗口关掉重开（`RelaunchElevated`），向导必须能在重启后恢复到第 1 步，不能白屏。
4. 订阅拉取在向导里同步等待，必须给进度与可跳过。

#### 验收标准

- 全新数据目录（`%APPDATA%\RoutePilot` 清空）启动 → 5 步内可完成"能打开 google.com"（系统代理路径，普通权限）。
- 第 2 步中断（杀进程）→ 重启回到第 2 步，已填 URL 保留。
- 复制一份已有订阅的 `app-state.json` 启动 → **不弹向导**。
- 向导关闭后，所有页面可用，状态一致（无"半开"的系统代理）。
- 100% 权限下走 TUN 分支：点"需要授权"→ UAC → 重启后回到向导对应步骤。

---

### 5.3 A3 · 网络诊断中心

#### 现状分析

零诊断能力。可用的真实数据源已就位：`Status()`（含 state/pid/version/proxyOn/tun/admin/mixedPort）、`SystemProxyState()`、`TUNState()`、`Subscription()`（含 error/nodes/expire）、`Delay()`（真测速）、`Connections()`（含 `processKey`）、`sysproxy.Current()`、`kernel.Manager.Status()`、`dbg` 日志。

#### 已有功能清单（不得重复实现）

1. 内核运行状态与版本（`Status` + 带缓存的 `cachedVersion`）
2. 系统代理真实状态（注册表读，`sysproxy.Current()`）
3. TUN 状态位（`s.tunOn`，非管理员强制 false）
4. 订阅元信息与错误串
5. 节点延迟测试（`TestNode` / `TestAllNodes`）
6. 连接列表含进程身份（`ProcessKey`）
7. 日志导出（`ExportLogs`）

#### UX 问题

| 编号 | 问题 |
|---|---|
| A3-1 | 故障只能靠人读 mihomo 日志 |
| A3-2 | 无"逐层检查"概念：用户不知道 IPv6/DNS/TUN 适配器/端口占用其中哪一环坏了 |
| A3-3 | 无"结论"：日志里的 30 行报错不会自动翻译成"你的节点挂了，换一个" |
| A3-4 | 无修复动作：知道原因也要自己找入口（"取消证书校验"藏在节点页订阅卡） |
| A3-5 | 无可交付物：想让别人帮忙看，只能手工截图 |
| A3-6 | 内核崩溃事件只是一行红字（`App.tsx:318-323`），无后续动作 |

#### 改进方案

**入口**：新增第 6 个导航项「诊断」（`Tab` 加 `diagnose`）。同时在以下位置放入口：概览异常态按钮、"内核异常"通知点击、设置页维护组。

**检查项（7 项，全部真实）**

| ID | 检查 | 实现 | 判定 |
|---|---|---|---|
| `kernel` | 内核进程 + 控制 API | `mgr.Status()`；`api.Version(ctx 2s)` | 进程活 + API 通 = ok；进程活但 API 不通 = fail（"内核僵死"） |
| `sysproxy` | 系统代理 | `sysproxy.Current()` 与期望 `127.0.0.1:<mixedPort>` 比对；并读 WinHTTP（`WinHTTPRaw`） | 未开启但 `state!=running` = skip；开启但地址不符 = fail（"端口漂移"） |
| `tun` | TUN | `TUNState()` + `admin()` + 适配器枚举（`GetAdaptersAddresses`，找描述含 `Mihomo`/`wintun`） | 意图开但无适配器 = fail；非管理员 = warn（"无法创建虚拟网卡"） |
| `subscription` | 订阅 | `Subscription()`：`nodes>0`、`error==""`、`expire` 未过期、`fetchedAt` 距今 | 0 节点 = fail；7 天内到期 = warn |
| `node` | 节点连通 | `api.Delay(当前出口, 3s)`；失败再测前 2 个备选 | 当前不通但备选通 = warn（"当前节点不可用，建议切换到 X"） |
| `dns` | DNS | ① `net.Resolver` 解析 `www.baidu.com`（3s）② 直连 UDP 查 `223.5.5.5:53`（3s，绕过本地配置）③ 读生成配置的 `dns.enhanced-mode` 与 `nameserver` ④ 解析 `localhost` 是否异常 | 系统解析失败 + 直连成功 = fail（"系统 DNS 被污染/不可用"）；两者都失败 = warn（"网络本身不通"） |
| `proc` | 进程识别 | 取最近 50 条连接，统计 `processKey != ""` 占比 | <50% = warn（"部分程序无法识别归属，可能未用 TUN 或权限不足"） |

**结果模型**

```go
type DiagItem struct {
    ID     string   // kernel/sysproxy/...
    Level  string   // ok | warn | fail | skip
    Title  string   // "系统代理"
    Detail string   // 真实数据，如 "注册表指向 127.0.0.1:7890，期望 127.0.0.1:7897"
    Cause  string   // "内核重启后端口被重新分配，系统代理未同步"
    FixLabel string // "把系统代理同步到 7897"
    FixAction string // 白名单动作 ID
    Danger bool
}
func (s *CoreService) RunDiagnostic(id string) (DiagItem, error) // 单项，供逐项进度
func (s *CoreService) RunAllDiagnostics() ([]DiagItem, error)
func (s *CoreService) ApplyDiagFix(action string) (string, error) // 返回结果描述
func (s *CoreService) ExportDiagnosticReport() (string, error)    // markdown
```

**修复动作白名单（只允许映射到已有能力）**

| action | 实际调用 | 危险 |
|---|---|---|
| `sync-sysproxy` | `SetSystemProxy(true)` 后校正端口 | 是（需确认） |
| `restart-kernel` | `RestartKernel()` | 是 |
| `start-kernel` | `StartKernel()` | 否 |
| `disable-tun` | `SetTUN(false)` | 是 |
| `refresh-sub` | `RefreshSubscription()` | 否 |
| `select-fastest` | `TestAllNodes()` + 选最快 + `SelectNode` | 否 |
| `elevate` | `RelaunchElevated()` | 是（会重启窗口） |
| `open-sub-page` | 前端跳到节点页 | 否 |

**UI**：进度式清单（每项一行：状态圆点 + 标题 + 一行 detail + 右侧"修复"），顶部总览「3 项通过 / 1 项警告 / 1 项失败」，跑完给一条**人话结论**（"你上不了网的最可能原因是：系统代理指向了已停用的端口。点右侧修复即可"）。

**报告导出**：Markdown，含时间戳、版本、7 项结果、最近 120 行日志。**强制脱敏**：订阅 URL 的 `token`/`key` 参数替换为 `***`，`s.secret` 不出现。用现有 Blob 下载模式（`App.tsx:933-948`）。

#### 涉及文件

| 文件 | 变更 |
|---|---|
| `frontend/src/components/DiagnosePanel.tsx` | 新增 |
| `frontend/src/components/diag/DiagRow.tsx` | 新增 |
| `frontend/src/types.ts` | 加 `Tab` 的 `"diagnose"` + `DiagItem` |
| `Sidebar.tsx` / `Topbar.tsx` | 加导航项与标题（**由集成 owner 一次性改**） |
| `service.go` | 4 个新方法 |
| `internal/diag/`（新包） | 检测器实现（纯 Go，便于单测） |
| `service_diag_windows.go` | TUN 适配器枚举 |

#### 难度与风险

难度 **M-L**（约 4 天）。风险：
1. **DNS 检测不能走 mihomo**（否则自证）。必须用系统解析器 + 直连公共 DNS 双路对比，否则结论无意义。
2. **总耗时**：7 项串行最坏 ~15s。必须逐项流式返回（`RunDiagnostic` 单项），不能一个请求卡 15s。
3. **修复动作会改真实状态**：所有 `Danger=true` 必须走 `ConfirmDialog`，且修复后**自动重跑该项**验证结果，不允许"点了就说已修复"。
4. TUN 适配器枚举在 Win10 某些版本上 `GetAdaptersAddresses` 返回的描述可能是 `Wintun Userspace Tunnel`，匹配要宽松。
5. 报告脱敏遗漏 = 泄露订阅。必须有单测：给定含 token 的 URL，输出不含原始 token。

#### 验收标准

- 服务端阻塞 7897 端口模拟"内核僵死"→ `kernel` 项必须 fail 且文案指出"进程存在但 API 无响应"。
- 手动把系统代理改成 `127.0.0.1:1` → `sysproxy` 项 fail，detail 显示实际值 vs 期望值；点修复后重跑变 ok。
- 断网 → `dns` / `node` 项如实 fail，`kernel`/`sysproxy` 仍 ok（不误伤）。
- 导出报告里 `grep -c "token="` 为 0 或值为 `***`。
- 全部检测项数据与 `Status()`/注册表实际值一致（无 mock）。

---

### 5.4 A4 · 概览、托盘与快捷操作

#### 现状分析

概览是展示页（`OverviewPanel.tsx` 125 行）。托盘已相当完整（`main.go:365-513`）：显示窗口/系统代理/TUN/模式/切换节点(8)/退出 + 状态色 + 节点菜单 60s 重建。快捷键 `Ctrl+Shift+P/T` 是 **`window.addEventListener("keydown")`**（`App.tsx:840-865`），只在窗口聚焦时生效，注释称"全局快捷键"名不副实。

#### 已有功能清单（不得重复实现）

1. 概览：内核状态、实时流量、24h 曲线、多出口地图（常驻挂载保缩放）
2. 托盘：上述全部菜单项 + 图标状态色 + tooltip
3. 快捷键（窗口内）：`Ctrl+Shift+P` 切系统代理、`Ctrl+Shift+T` 全量测速（含输入框焦点豁免、长按去重）
4. 通知：`notify()` + 4 个事件监听

#### UX 问题

| 编号 | 问题 |
|---|---|
| A4-1 | 概览无控制能力（见 UX-05） |
| A4-2 | 无"分流概况"：63 个程序里设了几个、指定了几个，全靠去连接页数 |
| A4-3 | 订阅余量/到期只在节点页，概览看不到（而这是最该每天扫一眼的信息） |
| A4-4 | 托盘无"程序分流"入口，也不显示当前出口节点 |
| A4-5 | 无实时流量迷你面板（托盘 tooltip 只有状态词，`main.go:496`） |
| A4-6 | 无命令面板，找"给某程序设直连"要 3 次点击 + 滚动 |
| A4-7 | 快捷键只在窗口内生效，且无任何 UI 提示（用户不知道有） |
| A4-8 | 快捷键无冲突处理，`Ctrl+Shift+P` 与 VS Code 命令面板同键（窗口内无冲突，但一旦做全局就会撞） |

#### 改进方案

**A. 概览控制中心**（重写 `OverviewPanel.tsx`，仅此一处）

```
┌ 状态英雄卡 ────────────────────────────────────────────────────────┐
│  ● 已保护                                        当前出口  香港 01 · 42ms │
│  系统代理 127.0.0.1:7897                          [重新测速]  [诊断]      │
│  ┌ 系统代理 [ON] ┐   ┌ TUN [OFF] ┐               （二选一，非当前项置灰并说明原因）│
└──────────────────────────────────────────────────────────────────┘
┌ 分流概况 ─────────┐ ┌ 订阅 ────────────┐ ┌ 今日流量 ─────────┐
│ 63 个程序          │ │ 机场A  剩 42.1 GB │ │ ↓ 1.2 GB ↑ 88 MB │
│ 12 个已设策略      │ │ 到期 2026-12-31   │ │ 峰值 8.4 MB/s     │
│ 3 个指定了节点     │ │ [刷新]            │ │                   │
│ [管理 →]           │ │                   │ │                   │
└───────────────────┘ └───────────────────┘ └───────────────────┘
（图表 / 地图）
```

状态三态：`已保护`（接管成功）/`未接管`（内核跑但 proxy/tun 都关，主按钮变"一键接管"）/`异常`（内核失败或 API 不通，主按钮变"诊断"）。数据全部已有，无新后端接口（`procRules` + `sub` + `traffic`）。

**B. 托盘增强**

| 新增 | 实现 | 风险 |
|---|---|---|
| tooltip 带出口 + 今日流量 | 复用 `Status()`/`Traffic()`，在现有 10s 刷新里顺手更新 | 低 |
| "程序分流"子菜单（最近 5 个） | 新 `QuickProcs() []QuickProc`（key/label/当前策略/连接数），点选在 proxy/direct/follow 间循环 | 中（菜单重建节奏） |
| "诊断"菜单项 | 打开主窗口并切到 diagnose tab（`win.Show()` + `app.Event.Emit("goto-tab","diagnose")`） | 低 |
| "复制诊断信息" | 调 `ExportDiagnosticReport()` 写剪贴板（`application.Clipboard`） | 低 |

**C. Ctrl+K 命令面板**（纯前端，新组件 `CommandPalette.tsx`）

命令源（`useMemo` 一次性构建）：
- 切页 6 条、测速、开/关系统代理、开/关 TUN、切规则/全局模式、开诊断
- 订阅：刷新、切换（每个订阅一条）
- 程序：每个程序两条（"设为代理"/"设为直连"），只在输入后出现（避免 63×2 条常驻）
- 节点：每个节点一条"设为出口"，只在输入后出现

实现：`Cmd/Ctrl+K` 打开 → `input` 自动聚焦 → 模糊匹配（子串 + 打分，不引第三方库）→ `↑↓` 选择，`Enter` 执行，`Esc` 关闭。**所有命令必须映射到真实已有 API**，不允许出现"演示命令"。

**D. 全局快捷键**（Go 侧）

```go
// main.go：RegisterHotKey + 冲突检测
func registerHotkeys(app *application.App, win *application.WebviewWindow)
// 默认：Ctrl+Alt+P（系统代理）、Ctrl+Alt+T（测速）；可关闭
```

- 注册失败（`ERROR_HOTKEY_ALREADY_REGISTERED`）→ 写入设置页"快捷键"组显示"⚠ 已被其他程序占用"，并允许改键或关闭。
- **不默认占用** `Ctrl+Shift+P`（编辑器惯例）与任何单键。
- 设置页展示当前键位（A5 在设置页加"快捷键"组）。

**E. 实时流量迷你面板**：**P2 推迟**。理由：需要新建一个 `WebviewWindow`（frameless/always-on-top）并处理多窗口状态同步，成本远高于收益；先用 (B) 的 tooltip + 概览卡满足 90% 需求。

#### 涉及文件

`OverviewPanel.tsx`（重写）、`CommandPalette.tsx`（新增）、`hooks/useCommands.ts`（新增）、`main.go`（托盘 + 热键，**单 owner**）、`service.go`（`QuickProcs`）、`SettingsPanel.tsx`（快捷键组，由 A5 合并）。

#### 难度与风险

难度 **M**（约 3.5 天）。风险：
1. `main.go` 是托盘+窗口唯一入口，多 agent 改动会冲突 → **本域独占**。
2. 托盘菜单重建已有 60s 节流与签名比较（`main.go:500-509`），`QuickProcs` 的频率必须一致，否则菜单抖动。
3. 全局热键会永久占用系统组合键，必须可关闭且失败可见。
4. 命令面板里"设为直连"会真实改规则 → 需要 Toast + 撤销（依赖 A1 的撤销能力，顺序上 A1 先于 A4 的这部分）。

#### 验收标准

- 概览三态切换正确（拔掉订阅 → 未接管；杀内核 → 异常）。
- 托盘"切换节点"与"程序分流"在订阅更新后 60s 内同步，不出现点击死节点静默失败。
- `Ctrl+K` 输入 "chr" 能列出 Chrome 的两条命令并执行成功。
- 全局热键在窗口失焦时生效；被占用时设置页显示冲突提示。
- 概览页无任何硬编码演示数字（所有数字可追溯到 `status/traffic/sub/procRules`）。

---

### 5.5 A5 · 设置页与交互一致性

#### 现状分析

设置页 791 行、单列 6 张卡；`style.css` 只有 1 个 `@media`（`prefers-reduced-motion`）；无最小窗口尺寸；交互反馈载体单一（横幅）；58 个 `<button>`、11 个 `aria-*`、约 10 个 `<div onClick>`。

#### 已有功能清单（不得重复实现）

1. 设置项：系统代理/TUN 开关、提权重启、智能分流、网站规则 CRUD、流量告警、导出/导入配置、查看规则（可过滤）、内核检查/升级/回退、开机自启、地图经纬度、全部直连、权限与端口展示、打开数据目录
2. 状态类：`busy` 全局计数、`subBusy`/`siteBusy`/`siteRowBusy`/`coreUpdating`/`testing` 局部忙、`err`/`note` + 定时清理
3. 样式基建：`:focus-visible` 焦点环、`prefers-reduced-motion` 降级、`.empty`、`.banner`、`.kv`、`.segmented`

#### UX 问题

| 编号 | 问题 |
|---|---|
| A5-1 | 分类只靠 3 个 `.settings-section`，实际内容 6 张卡，高级项与常用项混排 |
| A5-2 | 反馈载体单一且会被滚动吞（UX-02） |
| A5-3 | 空状态不统一：规则列表空、站点规则空都渲染"什么都没有"，无说明无 CTA |
| A5-4 | 加载状态不统一：有的"加载中…"，有的按钮变文字，有的什么都没有（首屏 `0`/`—` 闪烁） |
| A5-5 | 错误状态不统一：全局红横幅 / 按钮下方 hint / 无提示三种并存 |
| A5-6 | 危险确认三态混杂：有 confirm / 无 confirm / 开关即生效 |
| A5-7 | 无响应式：窗口缩到 900px 时 `grid-2` 挤压、进程行换行错乱、表格溢出 |
| A5-8 | 无最小窗口尺寸，可缩到 200×100（`main.go` 无 `SetMinSize`） |
| A5-9 | 导航 `<div onClick>` 不可 Tab 聚焦；switch 无 `aria-checked`；modal 无焦点陷阱；表格无 `scope` |
| A5-10 | 文案不统一："程序/进程"、"节点/线路"、"接管/代理"混用；`usage.md` 与 UI 三处不符 |

#### 改进方案

**A. 设置页重构（分组 + 折叠 + 搜索）**

| 组 | 内容 | 默认 |
|---|---|---|
| 接管方式 | 系统代理、TUN、提权、智能分流 | 展开 |
| 程序与网站分流 | 进程模板入口、网站规则、查看生效规则 | 展开 |
| 订阅与内核（高级） | 订阅自动更新、内核版本/升级/回退、进程识别 | **折叠** |
| 维护与排查 | 全部直连、提权重启、打开数据目录、导出/导入、地图经纬度、快捷键、重新运行向导 | 展开 |

组标题旁加"搜索设置"输入框（过滤 `.kv` 行，纯前端）。

**B. 统一反馈契约（**本域最重要的产出，其他人依赖它**）**

```ts
// hooks/useToast.ts
type Toast = { id: number; kind: "success"|"error"|"info"; text: string;
               action?: { label: string; run: () => void }; ttl: number };
const { push } = useToast();   // 最多 3 条，右下角 fixed 栈
```

- 位置 `position: fixed; right: 18px; bottom: 18px`，**永远可见**。
- `success` 3s / `info` 5s / `error` 8s；有 `action` 时 8s（并用进度条显示剩余）。
- 同一 `kind+text` 3 秒内去重（防 1.2s 轮询刷屏）。
- **迁移规则**：瞬时操作结果 → Toast；长驻状态（`bootErr`、内核崩溃原因）→ 顶部可折叠状态条（不覆盖 Toast 通道）。

**C. 空 / 加载 / 错误三态组件**

```tsx
<EmptyState icon="nodes" title="还没有添加订阅" desc="订阅里包含你所有的节点和分流规则"
            action={{label:"粘贴订阅链接", run:openSubInput}} />
<InlineError text={msg} onRetry={refetch} />
<Button loading={saving}>保存</Button>   // 按钮内 spinner，宽度不变避免跳动
```

所有异步按钮统一用 `useAsyncAction(fn)`：返回 `{run, loading, error}`，**禁止**再手写 `setXxxBusy(true)/finally(false)` 样板（当前有 5 套并行写法）。

**D. 危险操作**

`ConfirmDialog`：标题、正文（含上下文数字，如"当前有 37 条连接"）、危险色主按钮、可选"输入 STOP 确认"（仅用于"导入配置覆盖"）。替换 4 处原生 confirm，补 3 处缺失。

**E. 响应式与最小尺寸**

- `main.go`：`mainWindow.SetMinSize(880, 560)`。
- 断点：`≤1180px` → `grid-2` 单列、进程行允许两行；`≤980px` → 侧栏折叠为 56px 图标栏（仅图标 + tooltip）、顶栏标题缩小；`≤880` 已由最小尺寸拦住。
- 替换所有 `calc(100vh - Npx)` 为 `flex` + `min-height: 0`，避免窗口变矮时内容被裁掉。
- 表格：`table-wrap` 已是 `overflow: auto`，补 `min-width` 让列不挤压。

**F. 键盘与无障碍**

| 项 | 改法 |
|---|---|
| 导航 | `.nav-item` 改 `<button role="tab">`，容器 `role="tablist"`，支持 `↑↓`/`Home`/`End` |
| 开关 | `.switch` 加 `role="switch"` + `aria-checked` + `aria-label`（已有 label 的复用） |
| 弹层 | `role="dialog" aria-modal="true"`，开时聚焦首元素、`Esc` 关闭、焦点陷阱、关闭后归还焦点 |
| 表格 | `<th scope="col">`，排序列 `aria-sort` |
| 日志 | `aria-live="polite"` + 200ms 节流（避免 1.2s 播报轰炸） |
| 快捷键 | 统一到 A4 的 `useCommands`，加 `?` 打开快捷键帮助 |

**G. 文案统一（术语表，落 `copy.ts`）**

| 现状 | 统一为 |
|---|---|
| 程序 / 进程（混用） | **程序**（指 exe）；"进程"仅在日志/IPC 语境 |
| 节点 / 线路 | **节点** |
| 接管 / 代理（动词混用） | **接管**（系统代理或 TUN 生效）；"走代理"指流量出口 |
| 指定节点 / 固定节点 | **指定出口** |
| 直连（三种含义） | 模式直连 → **全局直连（排查用）**；程序直连 → **此程序直连**；规则直连 → **直连** |
| TUN / PID / API | 保留英文，首次出现加括注 |

**H. 文档对齐（3 处硬错误）**

| 位置 | 文档写的 | 实际 |
|---|---|---|
| `usage.md` §2 表格 | 订阅卡片有**星标**按钮 | 星标在**节点卡**上（`NodesPanel.tsx:401-420`） |
| `usage.md` §3 | 「默认序」切换 延迟 / **名称** / 默认 | 只有 延迟 / 默认 两态（`NodesPanel.tsx:343-349`） |
| `usage.md` §9 目录树 | `cache.db # 流量历史` | 实际是 `traffic-history.json`（`service.go:4056-4059`）；目录树还缺 `procgen/`、`process-ignored.json`、`site-rules.json` |

#### 涉及文件

`public/style.css`（断点 + Toast + 组件类）、`components/ui/{Toast,ConfirmDialog,EmptyState,Button,InlineError}.tsx`（新增）、`hooks/{useToast,useAsyncAction}.ts`（新增）、`SettingsPanel.tsx`（重写，**单 owner**）、`Sidebar.tsx`/`Topbar.tsx`（a11y + 折叠）、`App.tsx`（挂 Toast Provider，**集成 owner 一次性**）、`main.go`（`SetMinSize`）、`constants.ts`（新增 TTL）、`copy.ts`（新增）、`docs/usage.md`（订正）。

#### 难度与风险

难度 **M**（约 4 天，其中 CSS/断点 1.5 天）。风险：
1. **Toast 与既有 `note/setNote` 大面积耦合**（`SettingsPanel` 通过 props 收 `setNote`/`schedNoteClear`）。迁移必须"先并存、后收敛"：新代码用 Toast，旧调用点保持可用，一个 PR 内不混删，否则会出现"点了没反馈"的中间态。
2. 设置页重写会丢失细节（如 `coreCheckMsg` 贴按钮的补丁、`siteRowBusy` 行级禁用）。**必须逐项对照现有 791 行做 checklist**。
3. 断点改动可能让原本正常的 1080×720 默认尺寸出现回归 → 默认尺寸回归必须人工截图比对。
4. `role="tab"` 改造会让 `nav-item` 样式依赖 `div` 选择器的地方失效，需同步 `style.css`。

#### 验收标准

- 880×560 与 1920×1080 下无横向滚动条、无元素重叠、关键操作可达（截图比对）。
- 任意滚动位置执行"保存"都能看到反馈。
- 全键盘可完成：切页 → 打开设置 → 切 TUN → 确认弹窗 → 关闭弹窗（无鼠标）。
- `axe` 类检查无 critical（可选，无新依赖可用浏览器 DevTools Lighthouse）。
- 文档三处错误已改正，术语表在 UI 中一致（`grep` 不出现被废弃词）。

---

## 6. 功能重复与设计冲突（第二阶段必须先裁决）

| # | 冲突 | 现状 | 裁决 |
|---|---|---|---|
| 1 | 进程策略入口 | 只在连接页 | **不新增独立页面**，扩展现有卡；概览/托盘只做"摘要 + 跳转"，不复制编辑能力 |
| 2 | 网站规则两处 UI | 设置页「网站分流」卡 + 连接行「指定」弹窗（`ConnectionsPanel.tsx:374-459`），两处都能选 exact/suffix 与同一批出口 | 保留两入口（场景不同：一个批量管理、一个就地改），但抽 `SiteRuleEditor` 共享组件，避免两套下拉选项逻辑各自漂移（现状已出现"设置页下拉带延迟、弹窗下拉不带"的差异） |
| 3 | 测速入口 5 个 | 节点页按钮、地图按钮、右键菜单、设置页「刷新延迟」、快捷键 | 删掉**设置页**那个（`SettingsPanel.tsx:354-361`），它是第 5 个冗余入口；保留 4 个 |
| 4 | "直连"三种语义同名 | 模式 direct / 进程 direct / 规则直连 | 强制改名（§5.5 G）；`modeLabel("direct")` 改「全局直连」 |
| 5 | 系统代理开关两处 | 侧栏底部 + 设置页 | **保留**（快捷入口是好设计），状态已同源（`status.proxyOn`），不改 |
| 6 | 危险动作三套确认 | `window.confirm` ×4 / 无确认 ×3 / 开关即生效 | 统一 `ConfirmDialog`；开关类（全部直连、智能分流）不弹确认但 Toast 必须说明后果 |
| 7 | 五套局部 busy | `busy` 计数、`subBusy`、`siteBusy`、`siteRowBusy`、`coreUpdating`、`testing` | 保留语义（粒度不同），但统一由 `useAsyncAction` 产生，禁止再手写 |
| 8 | 反馈四通道 | banner / WebView2 Notification / 托盘图标色 / （新）Toast | 明确分工：**banner=长驻状态**、**Toast=瞬时结果**、**Notification=窗口隐藏时的异步事件**、**托盘色=长期健康**。不许交叉 |
| 9 | 新程序通知 vs 忽略名单 | 后端有名单无 UI 无移除 | 必须补齐"设置 → 已忽略的程序 → 恢复"，否则该功能一旦上线就是单向门 |
| 10 | `Tab` 类型扩张 | 现有 5 项；A3 加 `diagnose` | 一处改三处（`types.Tab`、`TITLES`、`Icon`/`NAV`），由集成 owner 一次提交，其他 agent 不得动这两个文件 |
| 11 | 首次向导 vs 现有空状态 | 节点页空状态已有「+ 添加订阅」（`NodesPanel.tsx:360-370`） | 两者并存：向导负责首启，空状态负责"删光订阅后"的回归路径，文案互链 |
| 12 | `node-filter` / `procFilter` 等 UI 状态放在 App | `NodesPanel` 的过滤词由 App 持有（因 3s 轮询） | 新面板（进程中心）的筛选状态**放组件内**，不要继续往 App 堆；App 只保留轮询数据 |

---

## 7. 页面结构调整建议

### 7.1 调整前后对比

| 页面 | 现在 | 建议 | 变化 |
|---|---|---|---|
| 概览 | 地图 + 状态 + 流量 + 图 + 文字卡 | 状态英雄卡 + 3 摘要卡 + 地图 + 图 | 重写，删文字卡 |
| 节点 | 模式 + 订阅 + 节点 | 不变（补订阅体检内联） | 小改 |
| 连接 | 进程卡(15 条) + 连接表 | 程序中心(全量/筛选/批量/图标) + 连接表 | 抽组件重写 |
| 日志 | 不变 | 不变 | 无 |
| 设置 | 6 卡混排 | 4 组 + 折叠 + 搜索 | 重写 |
| **诊断** | 不存在 | 新增（7 项检查 + 修复 + 导出） | 新增 |
| 侧栏 | 5 项 | 6 项（+诊断），≤980px 折叠为图标 | 改 |
| 顶栏 | 标题 + 模式 + 停止内核 | 标题 + 模式 + **诊断图标（异常时高亮）** + 停止内核（带确认） | 改 |
| 覆盖层 | — | 首启向导、Ctrl+K 面板、Toast 栈、ConfirmDialog | 新增 |

### 7.2 为什么"诊断"值得单独一页

它是**唯一能让用户自助恢复**的入口，且天然需要多步进度、可导出。塞进设置页会重蹈"混排"覆辙；做成弹窗则无法承载 7 项清单 + 报告导出。同时它给异常态提供了统一落点（概览、通知、顶栏三处都指向它）。

---

## 8. 统一设计约定（实施前必须先落地，防止各 agent 各写一套）

### 8.1 反馈契约

| 场景 | 载体 | 位置 | 时长 |
|---|---|---|---|
| 操作成功（可逆） | Toast success + 撤销 | 右下角 fixed | 3s（带撤销 8s） |
| 操作失败 | Toast error + 重试 | 右下角 fixed | 8s |
| 长驻异常（bootErr / 内核崩溃 / 订阅过期 >7 天） | 顶部状态条（可折叠） | `.page` 首行 | 常驻直到恢复 |
| 后台异步事件（窗口隐藏） | Windows 通知 | 系统 | 系统默认 |
| 长期健康 | 托盘图标色 + 侧栏状态灯 | — | 常驻 |

### 8.2 三态组件

| 态 | 组件 | 规则 |
|---|---|---|
| 空 | `<EmptyState>` | 必须给"为什么空"+"一个主操作"，禁止只有一句"暂无数据" |
| 加载 | `<Button loading>` / `<Skeleton>` | 首屏列表用骨架（3 行），禁止 `0` / `—` 闪烁 |
| 错误 | `<InlineError>` | 就地显示 + 重试，禁止把局部错误升级成全局横幅 |

### 8.3 危险操作分级

| 级别 | 判据 | 处理 |
|---|---|---|
| L1 可逆、局部 | 改单个程序策略、断单条连接 | 直接执行 + Toast(可撤销) |
| L2 影响连通性 | 停止内核、关 TUN、全部断开、导入配置 | ConfirmDialog |
| L3 不可逆/覆盖 | 回退内核、删除订阅（最后一个） | ConfirmDialog + 说明后果 |

### 8.4 术语表

见 §5.5 G。落 `frontend/src/copy.ts`，所有用户可见字符串从这里取（**不引入 i18n 框架**，但为未来预留 key）。

### 8.5 禁止事项（对应质量要求）

- 禁止 `Math.random()` / 常量数组生成的"演示数据"进入任何面板。
- 禁止按钮只 `setNote("已执行")` 而背后没有真实调用。
- 禁止在前端硬编码"always/已开启"这类状态（要么读接口，要么删）。
- 禁止为了动效/虚拟滚动引入新 npm 依赖（当前 `dependencies` 仅 3 个，必须保持）。
- 禁止改动 `procid` 的 key 语义、`configgen` 的生成逻辑、系统代理/TUN 事务、看门狗。

---

## 9. 文件所有权与并行冲突矩阵

**硬规则**：同一文件同一时间只能有一个 agent 写。

| 文件 | 独占 owner | 说明 |
|---|---|---|
| `App.tsx` | **集成 owner（主 Agent）** | 所有 agent 提交"接入 patch 说明"，由集成 owner 一次性落盘 |
| `types.ts` / `constants.ts` / `copy.ts` | 集成 owner | 共享契约，禁止分散修改 |
| `Sidebar.tsx` / `Topbar.tsx` | 集成 owner | 导航项与标题集中改 |
| `SettingsPanel.tsx` | **A5** | A2/A4 的新入口以"patch 说明"提交，A5 合并 |
| `ConnectionsPanel.tsx` | **A1** | A1 从中抽出进程卡 |
| `OverviewPanel.tsx` | **A4** | 整页重写 |
| `NodesPanel.tsx` | A2（订阅体检内联） | 冲突小，A2 独占 |
| `main.go` | **A4** | 托盘 + 热键 + `SetMinSize`（`SetMinSize` 由 A5 提需求，A4 执行） |
| `service.go` | **按方法分段** | A1: 进程类；A2: onboarding；A3: diag；A4: QuickProcs。写前先在 PR 描述里声明方法名，避免同函数区冲突 |
| `style.css` | **A5** | 其他 agent 只允许用已有类，不新增 CSS |
| `docs/usage.md` | A5 | 最后统一订正 |

**并行批次**（每批结束后必须 `tsc` + `go build` 通过再进下一批）：

```
批 0（串行，1 人）：A5 先落地 ui/Toast、ui/ConfirmDialog、ui/EmptyState、hooks/useAsyncAction、
                    copy.ts、useToast Provider 挂载（App.tsx 唯一一次改动）
批 1（并行 3 路）：A1 进程中心 ｜ A3 诊断页 ｜ A4 概览重写
批 2（并行 3 路）：A2 向导 ｜ A1 批量/撤销/模板 ｜ A4 托盘 + Ctrl+K
批 3（串行）：     A5 设置页重写（合并所有新入口）+ 响应式 + a11y + 文档订正
批 4（串行）：     联调、真机矩阵、性能与回归
```

---

## 10. 分阶段实施计划

### P0（让普通用户能自己用起来；预计 8-9 个工作日）

| 序 | 项 | 域 | 依赖 |
|---|---|---|---|
| 0 | 共享 UI 基建（Toast/Confirm/Empty/useAsyncAction/copy） | A5 | — |
| 1 | 修 `traffic-alert` 监听 + `core-update-progress` 注册 | A5/A4 | — |
| 2 | 首启向导（5 步） | A2 | 0, 1 |
| 3 | 进程中心：全量列表 + 筛选 + 图标 + 友好名 + 路径复制 | A1 | 0 |
| 4 | 概览控制中心（三态 + 主开关 + 摘要卡） | A4 | 0 |
| 5 | 危险操作统一确认（含停止内核/关 TUN/导入配置） | A5 | 0 |

**P0 出口标准**：全新机器，不看文档，5 分钟内完成"打开网页走代理"；任一操作都有可见反馈；危险操作有确认。

### P1（让用户能自己排障、批量操作；预计 8-10 天）

| 序 | 项 | 域 |
|---|---|---|
| 6 | 诊断中心（7 项 + 修复 + 导出脱敏） | A3 |
| 7 | 批量改策略 + 撤销 | A1 |
| 8 | 订阅体检（向导 + 订阅卡共用） | A2 |
| 9 | 托盘增强（tooltip/程序分流/诊断入口）+ Ctrl+K | A4 |
| 10 | 设置页四组重构 + 响应式 + 最小窗口 | A5 |
| 11 | 键盘与无障碍（nav/switch/dialog/表格） | A5 |

### P2（锦上添花；预计 5-6 天）

| 序 | 项 | 域 |
|---|---|---|
| 12 | 程序模板 + 最近使用 + 手动添加 exe | A1 |
| 13 | 新程序联网通知 + 忽略名单闭环（含 `UnignoreProcess`） | A1 |
| 14 | 全局热键 + 冲突处理 | A4 |
| 15 | 诊断报告增强（含最近连接 Top10） | A3 |
| 16 | 托盘流量迷你面板（需新窗口，评估后再做） | A4 |

---

## 11. 测试与验收标准

### 11.1 自动化（每批必跑）

| 命令 | 门槛 |
|---|---|
| `go build ./...` | 通过 |
| `go vet ./...` | 零输出 |
| `go test -count=1 ./...` | 全绿（现有 774 项自检口径不变） |
| `cd frontend && npx tsc --noEmit` | 零错误（基线已确认） |
| `cd frontend && npm run build` | 通过，产物体积增量 < 40 KB |
| `wails3 generate bindings` | 无冲突，`frontend/bindings` 变更被提交 |

**新增必测（Go 单测）**

1. `SetProcessRulesBatch`：a) 全部合法 → 单次发布；b) 含一个非法 target → 零变更；c) 空 map → 无操作。
2. `UndoProcessChange`：改 → 撤销 → 规则与快照逐键相等；重复撤销幂等。
3. `UnignoreProcess`：加 → 移除 → 落盘内容正确。
4. `Onboarding` 迁移：有订阅无标记 → `Needed=false`；无订阅无标记 → `Needed=true`；`ResetOnboarding` 后 `Needed=true`。
5. 诊断脱敏：给定含 `token=` 的订阅 URL，报告输出不含原值。
6. 诊断单项在"内核僵死"（进程在、API 不通）下返回 `fail`，不得 `ok`。

### 11.2 手工矩阵（必须真机，禁止用静态审查代替）

| 维度 | 取值 |
|---|---|
| OS | Windows 10 22H2 / Windows 11 23H2+ |
| 权限 | 普通用户 / 管理员 |
| 接管 | 未接管 / 系统代理 / TUN |
| 窗口 | 880×560（最小）/ 1080×720（默认）/ 1920×1080，DPI 100% / 150% |
| 数据 | 全新空目录 / 已有订阅（升级路径）/ 损坏的 app-state.json |
| 网络 | 正常 / 断网 / 订阅域名不可达 / 节点全挂 |
| 键盘 | 仅键盘完成首启向导全流程 |

### 11.3 逐项验收（摘要）

| 项 | 判定 |
|---|---|
| 首启向导 | 全新环境 5 步内能上网；中断可续；老用户不弹 |
| 进程中心 | 63 个程序全部可达；批量 5 个只触发 1 次重载；撤销生效 |
| 图标/友好名 | 断网环境 100% 有占位；Chrome/微信/迅雷显示产品名 |
| 概览 | 三态切换正确；无硬编码数字 |
| 诊断 | 7 项与真实状态一致；修复后自动复检；报告脱敏 |
| 反馈 | 任意滚动位置可见；同文案 3s 去重 |
| 危险操作 | L2/L3 全部确认；`Esc` 可取消；取消后无副作用 |
| 响应式 | 最小尺寸无横向滚动、无重叠 |
| 无障碍 | 键盘可走完全流程；switch 有 `aria-checked` |
| 回归 | 代理接管/恢复、TUN、订阅、进程分流四类原功能用例全绿 |

**回归红线（任何一项失败即回滚该批）**：系统代理在退出/崩溃后能被恢复；TUN 开关不残留虚拟网卡；进程规则在重启后仍生效；订阅切换不丢当前激活项。

---

## 12. 明确不做（避免范围蔓延）

1. **不做底层重构**：不重写轮询机制、不引入状态管理库（Redux/Zustand/Jotai）、不改后端配置生成。
2. **不做完整 i18n**：只做术语统一 + 文案集中（`copy.ts`），不加语言切换。
3. **不做虚拟滚动**：进程/节点数量在数百级，`memo` + 分页足够；引入虚拟化会带来测量与滚动锚定问题。
4. **不做托盘迷你窗**（P2 再评估，需新窗口 + 多窗口状态同步）。
5. **不改 `procid` / `configgen` / 系统代理事务 / 看门狗**。这四块是已有测试覆盖最深的部分，UX 不需要碰它们。
6. **不做主题切换**（明/暗）：当前暗色体系完整，加亮色是另一个专项。

---

## 13. 需要产品决策的 5 个问题

| # | 问题 | 建议 | 影响面 |
|---|---|---|---|
| 1 | 向导是否强制（不完成就限制功能）？ | **不强制**。完成率会低一些，但避免了"首次启动被卡住"的最坏体验 | A2 |
| 2 | 诊断页是否作为第 6 个一级导航？ | **是**。它是自救入口，藏在设置里等于没有 | A3/A4/A5 |
| 3 | 托盘"程序分流"是否允许直接改策略（无需打开主窗口）？ | **允许**，但限 proxy/direct/follow 三态，不做"指定节点"（托盘选节点体验太差） | A4 |
| 4 | 全局热键默认开启还是默认关闭？ | **默认关闭**（先解决可见性，再谈效率；默认占用系统键会招致反感） | A4 |
| 5 | 新程序通知默认开还是默认关？ | **默认开，但只提示不阻塞**（内联卡，3s 自动淡出，可"不再提示"） | A1 |

---

## 附录 A：审计证据索引

| 结论 | 证据位置 |
|---|---|
| 初始页为概览、无引导 | `frontend/src/App.tsx:172`、`OverviewPanel.tsx:113-122` |
| 反馈横幅在滚动容器顶部 | `App.tsx:1186-1192`、`style.css:361-365`；开发者自述 `App.tsx:765-766` |
| 进程列表 15 条封顶且无"更多" | `constants.ts:22`、`ConnectionsPanel.tsx:179`、`style.css:1055-1060` |
| 程序行无图标/无友好名/路径仅 title | `ConnectionsPanel.tsx:189-199`、`utils.ts:21-29` |
| 流量告警无人监听 | `service.go:3371`（emit）、`main.go:92`（注册）、`App.tsx:310-343`（4 个监听，无此项） |
| 升级进度事件未注册 | `App.tsx:325`（监听）、`service.go:3707`（emit）、`main.go:86-93`（未注册，且注释声明必须注册） |
| 停止内核无确认 | `Topbar.tsx:33-39`；`service.go:1635-1676`（会先恢复系统代理，安全但会断流） |
| 关 TUN 无确认 | `SettingsPanel.tsx:316-321` |
| 4 处原生 confirm | `App.tsx:476`、`740`、`889`、`918` |
| 导入配置无确认 | `App.tsx:950-967` |
| 进程识别写死 `always` | `SettingsPanel.tsx:741-743`、`configgen/gen.go:299` |
| 忽略名单无移除接口 | `service.go:5396-5430`（仅 `IgnoreProcess`/`IgnoredProcesses`） |
| "全局快捷键"实为窗口内 | `App.tsx:838-865`（`window.addEventListener`） |
| 托盘已有能力 | `main.go:365-513` |
| 仅 1 个媒体查询、无最小窗口 | `style.css:94`；全仓无 `SetMinSize` |
| 导航不可键盘聚焦 | `Sidebar.tsx:107-124`（`div onClick`） |
| 无 onboarding 字段 | `service.go:5536-5611`（`loadAppState` 全部字段） |
| 文档三处不符 | `docs/usage.md` §2 星标、§3 三态排序、§9 `cache.db` vs `service.go:4056-4059` |
| 批量若循环单条 = N 次重载 | `service.go:6215-6231`（涉及 target 时 `reloadConfig`） |
| 订阅已有 0 节点校验 | `internal/subscription/fetch.go:289-323` |

## 附录 B：新增后端 API 汇总（全部为增量，不改任何现有签名）

```go
// A1 进程中心
func (s *CoreService) ProcessInfoBatch(keys []string) []ProcInfo
func (s *CoreService) ProcessIcon(key string) string            // data URL，失败返回 ""
func (s *CoreService) PickExecutable() (string, error)
func (s *CoreService) RevealProcess(key string) error
func (s *CoreService) SetProcessRulesBatch(changes map[string]string) (BatchResult, error)
func (s *CoreService) UndoProcessChange(token string) error
func (s *CoreService) RecentProcesses() []RecentProc
func (s *CoreService) ProcessTemplates() []ProcTemplate
func (s *CoreService) SaveProcessTemplate(name string, rules map[string]string) error
func (s *CoreService) ApplyProcessTemplate(name string) (BatchResult, error)
func (s *CoreService) DeleteProcessTemplate(name string) error
func (s *CoreService) UnignoreProcess(proc string) error

// A2 向导
func (s *CoreService) Onboarding() OnboardingState
func (s *CoreService) SetOnboardingStep(step int) error
func (s *CoreService) CompleteOnboarding(skip bool) error
func (s *CoreService) ResetOnboarding() error

// A3 诊断
func (s *CoreService) RunDiagnostic(id string) (DiagItem, error)
func (s *CoreService) RunAllDiagnostics() ([]DiagItem, error)
func (s *CoreService) ApplyDiagFix(action string) (string, error)
func (s *CoreService) ExportDiagnosticReport() (string, error)

// A4 托盘/命令
func (s *CoreService) QuickProcs() []QuickProc
```

`appState` 新增 3 字段（缺失即零值，向后兼容）：`OnboardingDone bool` / `OnboardingStep int` / `OnboardingSkipped bool`。

---

*报告结束。本阶段未修改任何源码。等待确认后按 §10 的批次顺序实施，P0 第一批从"共享 UI 基建"开始。*
