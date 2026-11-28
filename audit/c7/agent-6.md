# C7 · Agent 6 · 数据一致性与崩溃恢复（只读审计）

## 1. 头部

| 项 | 内容 |
|---|---|
| 审计对象 | RoutePilot（Go / Wails v3，Windows 桌面代理客户端） |
| 仓库 | `C:/Users/wpc/WorkBuddy/代理/proxdeck` |
| 基线 | `3f1ee3e0ca07bc3442d978207327fdc31e3d2d2c` |
| 工作区 | 干净（`git status --short` 输出为空） |
| 审计范围 | **全部**持久化文件的写入路径、原子性、内存/磁盘顺序、并发写、崩溃点、版本迁移、损坏后行为 |
| 审计方式 | 只读静态审查 + 行号逐条核对 + `%TEMP%` 下独立小程序验证 Windows 真实语义 |
| 结论摘要 | **新增 P0 = 0，P1 = 0，P2 = 4，P3 = 5**；复核确认 C6 的 RP-001 成立（本报告给出精确崩溃点，不重复计数） |
| 与 C6 的关系 | 读 `audit/agent-4.md`、`audit/agent-1.md`、`audit/FINAL-AUDIT.md` 全文，结论逐条独立复核；重合项只做"与 C6 重合"标注，不重复计数 |

### 1.1 命令与结果

| 命令 | 结果 |
|---|---|
| `git log --oneline -3` | `3f1ee3e docs(audit): C6…` → `39ca02c` → `b899962`，与任务书基线一致 |
| `git status --short` | 空 |
| `grep -rn "os.WriteFile\|os.Create(\|os.OpenFile(" --include=*.go`（排除测试/frontend） | 仅 5 处非原子写：`config_files.go:60`（损坏文件备份的退化复制）、`internal/kernel/manager.go:174,226`（内核日志）、`manager.go:337`（wintun.dll）、`service.go:5365`（debug.log） |
| `grep -n "writeFileAtomic"` | 调用点 22 处；实现 3 份 + 内联 2 份（详见 §2、A6-07） |
| `grep -n "saveAppState()"` | **22 处**调用点（C6 记为 8 处，实为 22，见 Q3） |
| `grep -n "saveSubs()"` | 7 处调用点 |
| `%TEMP%` 实测（Go 1.27.3 / NTFS） | 见下表 |

实测（`%TEMP%/rp_atomic`，不写入仓库）：

| 实验 | 结果 |
|---|---|
| `os.Rename(tmp, dst)`，dst 已存在 | **成功**，内容被替换（Windows 走 `MoveFileEx(MOVEFILE_REPLACE_EXISTING)`） |
| dst 被另一进程以 **共享模式 0** 打开（模拟杀软/编辑器） | **失败**：`Access is denied` |
| dst 被 **Go 自己的 `os.Open`** 打开 | **失败**：`Access is denied`（`syscall_windows.go:395` 的 `sharemode = FILE_SHARE_READ\|FILE_SHARE_WRITE`，**不含 `FILE_SHARE_DELETE`**） |
| `os.Chmod(f, 0o600)` 后 `Stat().Mode()` | **`-rw-rw-rw-`** — Windows 上 0600 完全无效 |

## 2. 持久化文件总清单（22 项）

> "原子"= tmp+Write+`Sync`+Close+Rename；"权限"列为代码意图，**Windows 上 0600/0644 均不生效**（实测，见 A6-07）。

| # | 路径（相对 `%APPDATA%\RoutePilot`） | 写入函数（行号） | 原子 | 权限 | 损坏后行为 | .bak |
|---|---|---|---|---|---|---|
| 1 | `app-state.json` | `saveAppStateErr` 5390；`appStateWriter` 5386 | 是 | 0600 | 改名 `.corrupt-<ts>`，bootErr，不加载 | 否 |
| 2 | `proxy.json` | `persistProxyState` 2036 | 是 | 0600 | **原地保留**，bootErr，不加载（A6-01） | 否 |
| 3 | `subs.json` | `saveSubs` 4167 | 是 | 0600 | 改名 `.corrupt-*`，内存空（RP-047） | 否 |
| 4 | `subscription.yaml`（旧布局） | `applySubscriptionExpect` 4590 | 是 | 0600 | 不校验；被 `loadSavedSubscription` 兜底读取（A6-04） | 否 |
| 5 | `subscription.json`（旧 meta） | 4597、`persistSubMeta` 5482 | 是 | 0600 | 不校验（`os.ReadFile`+`Unmarshal` 失败即 return） | 否 |
| 6 | `sub-<hash>.yaml` | `writeSubscriptionFiles` 4091 | 是 | 0600 | 解析失败只 `dbg` | 否 |
| 7 | `sub-<hash>.provider.yaml` | `writeSubscriptionFiles` 4097 | 是 | 0600 | 无校验；`len==0` 时 `os.Remove`（4120） | 否 |
| 8 | `config.yaml` | `configgen.Write` 407 → `gen.go:426` | 是 | 0600 | 只被内核读；损坏 = 内核起不来（`failBoot`） | 否 |
| 9 | `site-rules.json` | `persistSiteRules` 5119 | 是 | 0600 | 改名 `.corrupt-*`（`readConfigJSON` 体系） | 否 |
| 10 | `process-rules.json`（旧） | `writeLegacyProcSnapshot` 144；`ImportConfig` 2793 | 是 | 0644 | 改名 `.corrupt-*` | 否 |
| 11 | `process-ignored.json` | 2798、5161 | 是 | 0644 | 改名 `.corrupt-*` | 否 |
| 12 | `process-proxy.yaml` / `process-direct.yaml`（旧） | 5275 / 5278 | 是（**成对非事务**） | 0644 | 无校验 | 否 |
| 13 | `procgen/current.json` | `writeProcGenManifestLocked` 154 | 是（两次原子：`.next` 再 rename） | 0644 | 回退 `.prev`，再回退旧平铺文件 | `current.json.prev` |
| 14 | `procgen/{proxy,direct,rules}-<gen>` | `publishProcRules` 104 | 是 | 0644 | manifest 哈希校验失败即弃用该代 | 上一代文件 |
| 15 | `bin/mihomo.exe` | `EnsureBinary` 914；`installBinary` 641 | 是 + 4 次重试 | 0755 | PE 校验不过 → 清标记 + 写内置 | `mihomo.exe.bak` |
| 16 | `bin/mihomo.exe.bak` | `copyFileAtomic` 809 | 是 | 0755 | 不校验 | — |
| 17 | `bin/.core_custom` | `markCustom` 438 | 是 | 0644 | 内容不读（只看存在性） | 否 |
| 18 | `bin/wintun.dll` + `wintun.dll` | `EnsureAux` 337 | **否**（`os.WriteFile`） | 0644 | 每次启动按哈希比对自愈（RP-050） | 否 |
| 19 | `geoip.metadb` / `geosite.dat` | `ensureGeodata` 578 | 是 | 0644 | **仅比 size**（RP-049） | 否 |
| 20 | `traffic-history.json` | `saveHistory` 3831 | 是 | 0644 | 解析失败静默丢弃，60s 后覆盖（RP-048） | 否 |
| 21 | `core-upgrade.json` | `SaveUpgradeRecord` 741 | 是 | 0644 | **生产代码无读者**（RP-013） | 否 |
| 22 | `debug.log` | `dbg` 5363 | **否**（O_APPEND + >2MB 截断） | 0644 | 不读 | 否 |

写入者清单（用于并发判断）：`app-state.json` 22 个入口；`proxy.json` 4 个（`setSystemProxyLocked` 1707、`updateSystemProxyPort` 1755、`restoreProxyTransactionLocked` 1882、`relinquishProxyLocked` 1934，均**受 `proxyMu` 串行**）；`subs.json` 7 个（其中 `SetSubInsecure` 4275 / `saveSubs` 4293 **不持 `subsMu`**）；`procgen/*` 全部受 `procGenMu`；`bin/*` 受 `mgr.opMu`/`EnsureBinary` 单次启动期调用；`traffic-history` 受 `histMu`（但 `saveHistory` 在锁外写盘）。

## 3. 问题清单

### A6-01（P2）`proxy.json` 损坏时既不备份也不锁死，下一次接管把它静默覆盖 —— 用户原始代理四字段永久丢失

| 字段 | 内容 |
|---|---|
| 文件 | `service.go`、`config_files.go` |
| 函数 | `readProxyState` 2013、`recoverPendingProxyRestore` 1295、`setSystemProxyLocked` 1689-1707 |
| 调用链 | `Boot` 621 → `recoverPendingProxyRestore` → `readProxyState` 返回 error → 只 `appendBootErr`；随后用户点"开启系统代理" → `SetSystemProxy` → `setSystemProxyLocked` → `!bk.Saved` → `captureProxySnapshot` 1673（此时注册表可能仍指向我方死端口）→ `ops.Enable` 1689 → `persistProxyState` 1707 **覆盖损坏文件** |
| 描述 | `app-state.json` / `subs.json` / `site-rules.json` 都走 `readConfigJSON` + `preserveCorruptFile`（改名保留），唯独 `proxy.json` 用裸 `json.Unmarshal`，错误只上报不保留。而 `proxy.json` 是"用户原始代理设置"（Server/Override/AutoConfigURL/Enabled）**唯一**的落盘副本。 |
| 证据 | `service.go:2013-2034` 无 `preserveCorruptFile`；对比 `loadAppState` 5296 → `reportConfigProblem` → `preserveCorruptFile`（`config_files.go:86`） |
| 触发条件 | 多写一次/断电/磁盘满导致 `proxy.json` 截断（原子写使之概率低，但非零：见 A6-02 的 rename 失败也会留下旧内容与内存不符）→ 用户重启 → 再次开启代理 |
| 实际影响 | 损坏的还原依据被新快照覆盖后，**用户原本的代理服务器地址/PAC/绕过列表不可再恢复**（Windows 注册表不保留历史）。表现：用户关掉本程序后，原来公司代理/另一个代理软件失效，需手工重配。 |
| 根因 | 同一目的的两套读取器（`readConfigJSON` vs 裸 `Unmarshal`），错误处理不一致。 |
| 修复建议 | `readProxyState` 改用 `readConfigJSON` + `preserveCorruptFile`，并在损坏时置"只读闸门"（禁止自动覆盖，类似 RP-047 建议的 `subsReadonly`）。 |
| 测试方案 | 写 `{"saved":tr` 到 `proxy.json` → `Boot` → 断言生成 `.corrupt-*` 且 `SetSystemProxy(true)` 被拒（当前会被覆盖）。 |
| 置信度 | **高**（代码路径逐行） |
| 与 C6 关系 | 与 RP-001（先改注册表后落盘）互补，**新发现**，不重复计数 |

### A6-02（P2）Windows 上目标文件被任何"不带 `FILE_SHARE_DELETE` 的句柄"打开时，`os.Rename` 必失败 —— 所有落盘静默失败

| 字段 | 内容 |
|---|---|
| 文件 | `service.go:2041`、`internal/configgen/gen.go:426`、`internal/kernel/update.go:849` |
| 函数 | `atomicWriteFile` / `configgen.writeFileAtomic` / `atomicWriteBytes` |
| 描述 | 三份实现都用 `os.Rename` 覆盖目标。实测：目标被 `os.Open`（Go 默认共享 `READ|WRITE`，**无 `DELETE`**）、Notepad、多数 AV 扫描器、Explorer 预览、OneDrive 增量同步打开时，`Rename` 返回 `Access is denied`。 |
| 证据 | 实测输出：`2. 目标被独占打开时 Rename FAIL: Access is denied`；`2b. 目标被 Go os.Open 打开时 Rename FAIL`；`GOROOT/src/syscall/syscall_windows.go:395 sharemode := FILE_SHARE_READ \| FILE_SHARE_WRITE` |
| 实际影响 | ① `app-state.json`：失败只 `dbg`（5379-5383），用户在"开了备份软件/杀软实时扫描"的机器上会**持续静默丢状态**（收藏、窗口位置、TUN 快照、`winHTTPPending`）；② `config.yaml`：`configgen.Write` 返回 error → `applyGeneratedConfig`/`Boot` 报错（可见，但表现为"生成配置失败"这种与真实原因无关的文案）；③ `proxy.json`：失败被上层当"保存备份失败"回滚 → 用户点开启代理失败，文案不指向文件占用。 |
| 根因 | Windows 没有"替换被占用文件"的语义（除 `MoveFileEx` + 对方 `SHARE_DELETE`）；实现未做"占用时重试/退避 + 明确上报"。 |
| 修复建议 | ① 三份实现合并为一份（见 A6-07）；② `Rename` 失败按 50/100/200ms 重试 3 次（与 `replaceFileWithRetry` 一致的策略）；③ `saveAppState` 失败必须 `appendBootErr` + 前端事件，不能只 `dbg`；④ 文案区分"文件被占用"。 |
| 测试方案 | 用 `syscall.CreateFile(share=0)` 持有 `app-state.json` → 调 `ToggleFavorite` → 断言 UI 得到失败反馈（当前只有 dbg）。 |
| 置信度 | **高**（真机实测 + 源码核对） |
| 与 C6 关系 | RP-011 讲"无串行化丢更新"，本条是**另一条独立根因**（rename 直接失败）；新发现 |

### A6-03（P2）数据目录迁移"复制到一半崩溃"会留下半成品新目录，此后**永远不再迁移**，用户配置表现为"全部消失"

| 字段 | 内容 |
|---|---|
| 文件 | `service.go` |
| 函数 | `migrateDataDir` 478、`copyDirAll` 520 |
| 代码位置 | 482-486（`os.Stat(newDir)==nil` 直接 return）、512-516（仅 `copyDirAll` **返回错误**时才 `RemoveAll(newDir)`）、518（`RemoveAll(oldDir)`） |
| 描述 | 跨卷/被占用时走 `copyDirAll` 逐文件原子写。`cleanup` 只在**函数返回错误**的分支执行；**进程崩溃/断电**时函数不会返回，于是 `RoutePilot/` 目录已存在但只含部分文件。下次启动第一行 `os.Stat(newDir)` 命中 → 直接 return → 旧目录 `NexusLink/`（含完整 `app-state.json`、`subs.json`、订阅原文）**再也不会被搬**。 |
| 触发条件 | 首次从旧名字升级启动 + 数据目录跨卷（旧版本装在另一盘/漫游目录被重定向）+ 迁移中崩溃/被强杀。 |
| 实际影响 | 用户看到：订阅列表空、进程规则空、TUN/代理状态全丢（读的是半成品目录），而真实数据静静躺在 `%APPDATA%\NexusLink`。无任何提示（`dbg` 都没写，因为没走到错误分支）。**可人工恢复**（把旧目录内容拷回来），故 P2 而非 P1。 |
| 根因 | 迁移完成标记用"目录是否存在"隐式表达，而目录在第一步 `MkdirAll` 就存在了。 |
| 修复建议 | 迁移改为：复制到 `RoutePilot.tmp-<ts>/` → 全部成功后 `Rename` 成 `RoutePilot/` → 最后删旧目录；或在 `RoutePilot/` 里写 `.migrated` 标记文件，缺失则**重试**迁移（只补缺文件，不覆盖已有）。 |
| 测试方案 | 在 `copyDirAll` 注入"写到第 2 个文件后 panic"（`writeFileAtomic` 变量已可注入）→ 再跑一次 `migrateDataDir` → 断言旧目录内容被补齐（当前不会）。 |
| 置信度 | **高**（控制流可静态确认；崩溃注入可复现） |
| 与 C6 关系 | RP-053 只讲"绕过 `dataDir()` override"，本条是**迁移原子性**，新发现 |

### A6-04（P2）删除订阅与 `SetSubInsecure` 并发时 `subs.json` 会"复活"已删订阅，启动时再用 `subscription.yaml` 兜底解析出**别的订阅**的节点

| 字段 | 内容 |
|---|---|
| 文件 | `service.go` |
| 函数 | `saveSubs` 4167、`SetSubInsecure` 4275、`removeSubscription` 4328、`loadSavedSubscription` 4464 |
| 代码位置 | `saveSubs` 4168-4177（RLock 快照 → **锁外**写盘）；`SetSubInsecure` 4275 → `saveSubs` 4293（改完内存直接写盘，**不持 `subsMu`**）；`removeSubscription` 4372-4375（先 `os.Remove` per-sub 文件，再 `saveSubs`）；`loadSavedSubscription` 4492-4499（per-sub 文件缺失 → 回退 `subscription.yaml`） |
| 描述 | 两条真实序列：<br>**(a) 丢更新/复活**：`SetSubInsecure` 的快照 S1（含订阅 X）在 `saveSubs` 内先算好；与此同时 `removeSubscription(X)` 持 `subsMu` 完成删除并写出 S2（不含 X），但 S1 的 `Rename` **后落地** → 磁盘 `subs.json` 重新包含 X，而 X 的 `sub-<hash>.yaml` 已被删。<br>**(b) 崩溃窗口**：`4372-4374` 已删 per-sub 文件、`4375` 尚未写 `subs.json` 时崩溃 → 磁盘仍把 X 记为 active。<br>两者在下次启动合流到 `loadSavedSubscription`：X 无 per-sub 文件 → 回退读 `subscription.yaml`。而 `subscription.yaml` 只有在**列表清空**时才被删（4389），删除单个订阅时它保留着"上一次拉取过的任意订阅"的原文 → **用 X 的 URL 解析另一份订阅的配置**，并在 4506 把它写成 `sub-<hash(X)>.yaml`，缺陷被永久固化。 |
| 实际影响 | 用户删掉的订阅回来了；更糟的是"界面显示订阅 X、内核加载订阅 Y 的节点"（流量计费/隐私归属错乱）。 |
| 根因 | ① `SetSubInsecure` 未纳入 `subsMu` 事务；② `saveSubs` 的"快照-写盘"不在锁内；③ `loadSavedSubscription` 的回退条件过宽（任何缺失都当"旧布局"）。 |
| 修复建议 | ① `SetSubInsecure` 包进 `subsMu`；② 给 `subs.json` 加"写序/代数"字段或用 `stateSaveMu` 串行（同 RP-011 修法）；③ 回退 `subscription.yaml` 前校验其 URL 与 `meta.URL` 一致（`subMeta.URL` 就在 meta 里，`subscription.yaml` 无 URL，但可要求"仅在 `subs.json` 也在旧布局（items 空）时"才回退）。 |
| 测试方案 | `-race` 下并发 100 次 `SetSubInsecure` 与 `removeSubscription`，断言最终 `subs.json` 不含已删 URL；再构造"删除后崩溃"磁盘态，断言启动后不加载 `subscription.yaml`。 |
| 置信度 | 写序倒置：**高**（无锁串行是事实）；串味：**中高**（需 `subscription.yaml` 与目标订阅不一致，删除单订阅的常见路径即满足） |
| 与 C6 关系 | RP-047（损坏→空覆盖）、RP-012（ImportConfig 回退）相邻但**不是同一条**；新发现 |

### A6-05（P3）`current.json.prev` 的"先删后拷"窗口，以及 `.next` / `.tmp-*` 残留永不清理

| 字段 | 内容 |
|---|---|
| 文件 | `procgen.go` |
| 函数 | `writeProcGenManifestLocked` 154、`cleanupProcGensLocked` 279 |
| 代码位置 | 167（`os.Remove(prev)`）→ 168（`copyFile(cur, prev)`）→ 173（`Rename(tmp, cur)`） |
| 描述 | ① 若在 167 与 168 之间崩溃：`prev` 不存在、`cur` 仍指旧代（可用）→ 只是丢了回滚槽位；此后若 `cur` 再损坏则无 `prev` 兜底（降级到旧平铺文件）。② `writeFileAtomic(cur+".next")` 会派生 `.current.json.next.tmp-*`；`cleanupProcGensLocked` 只删 `proxy-`/`direct-`/`rules-` 前缀（300-303），`.next`、`.next.tmp-*`、`.current.json.prev.tmp-*` **永久滞留**（对比 bin 目录有 `cleanupUpgradeTemps`）。 |
| 实际影响 | 回滚槽位偶发缺失（P3）；`procgen/` 目录随时间累积垃圾文件（每次崩溃/断电 1-2 个，无上限）。 |
| 修复建议 | ① 改成"写 `prev.next` → `Rename` 覆盖 `prev`"（避免删除窗口）；② `cleanupProcGensLocked` 增加 `strings.HasPrefix(e.Name(), ".")` 分支清理 tmp。 |
| 置信度 | **高** |
| 与 C6 关系 | RP-051 只讲"无目录 fsync"；本条是**命名/清理逻辑**，新发现 |

### A6-06（P3）连续两次纯 direct/proxy 进程规则变更后，`config.yaml` 里引用的 generation 已被删除（悬空引用）

| 字段 | 内容 |
|---|---|
| 文件 | `procgen.go`、`service.go` |
| 函数 | `publishProcRules` 65（→`cleanupProcGensLocked` 134）、`SetProcessRule` 5867（纯 direct/proxy 走 `targetInvolved==false`，5946-5950 **不重写 config.yaml**） |
| 描述 | `cleanup` 保留"当前代 + `current.json.prev` 指向的一代"。第一次变更后，磁盘上 `config.yaml` 引用的 gen N 变成 `prev`（保留）；**第二次**变更后 `prev` 换成 N+1，gen N 的文件被删，而磁盘 `config.yaml` 仍写着 `./procgen/proxy-<N>.yaml`。 |
| 为什么只有 P3 | 已核实所有消费方：① 运行中的内核已把 provider 载入内存，且 provider 定义**无 `interval`**（`configgen/gen.go:271-284` 只有 `type/behavior/path`）→ 不会周期性重读文件；② 任何 `RestartKernel`/`reloadConfig`/`Boot` 都先 `configgen.Write` 再启动；③ 降级的老版本读平铺文件而非 `config.yaml`。故当前**无实际读取方**。 |
| 实际影响 | 只是磁盘上留一份指向不存在文件的配置；若未来有人"直接拿 `config.yaml` 手工重启内核"就会读不到 provider。 |
| 修复建议 | 纯 direct/proxy 路径也调一次 `configgen.Write`（成本低），或 `cleanup` 额外保留"上一代+上上代"。 |
| 置信度 | **高**（机制）；影响面已逐一排除，故 P3 |
| 与 C6 关系 | 新发现 |

### A6-07（P3）`0600/0644` 在 Windows 上是空操作；三份原子写实现重复且都缺父目录 fsync

| 字段 | 内容 |
|---|---|
| 文件 | `service.go:2041`、`internal/configgen/gen.go:426`、`internal/kernel/update.go:849`（+ `809 copyFileAtomic`、`update.go:957 EnsureBinary` 内联、`update.go:660 installBinary` 内联） |
| 描述 | ① 实测 `os.Chmod(0o600)` 后 `Mode()` 仍是 `-rw-rw-rw-`：Go 在 Windows 只切换只读位，**DACL 完全不变**（实际保护来自 `%APPDATA%\Roaming` 的继承 ACL）。`config.yaml`（含 API secret）、`app-state.json`（含 WinHTTP 备份）声明的"仅本人可读"**不成立**。② 6 份 tmp+Sync+Rename 实现行为不一致（只有 3 份带 `MkdirAll`；`gen.go` 版无 `MkdirAll`）。③ 全部只 `f.Sync()`，**不 fsync 父目录**，Windows 上未用 `MOVEFILE_WRITE_THROUGH`。 |
| 断电最坏情形 | NTFS 上"数据已落盘、目录项未提交"时，重启后可能看到：旧文件仍在（新文件丢失）→ 回到上一版；极端情况目标文件缺失。对 `app-state.json`/`subs.json` 是"回退一版"（P3）；对 `mihomo.exe` 替换是"exe 缺失 → `EnsureBinary` 重写内置"（自愈）。**不会**出现"半截 JSON"（`Sync` 已覆盖数据面）。 |
| 与 C6 关系 | **与 C6 重合：RP-051**（目录 fsync）、**部分重合 RP-019**（日志权限）；本条新增的独立事实是"0600 在 Windows 完全无效"+ 6 份实现并存，故单列 P3 但不计为新风险类别 |

### A6-08（P3）内核替换成功但 `markCustom` 前崩溃 → 下次启动静默退回内置内核，用户以为"升级成功又被还原"

| 字段 | 内容 |
|---|---|
| 文件 | `internal/kernel/update.go` |
| 函数 | `installBinary` 641、`EnsureBinary` 914 |
| 代码位置 | 686-689（`replaceFileWithRetry` 成功，`replaced = true`）、692（`markCustom`，失败才回滚）；`EnsureBinary` 930-937（无 `.core_custom` → 按哈希比对 → 覆盖为内置） |
| 描述 | 崩溃点在"新 exe 已上位、`.core_custom` 未写"之间。下次启动 `IsCustomCore` 为 false，且 `sha256(exe) != sha256(embed)` → **用内置内核覆盖新内核**；`.bak` 里还是"更旧"的版本，无人使用。 |
| 实际影响 | 用户看到"升级完成 → 重启软件 → 版本号变回去了"，且 `core-upgrade.json` 记着一次"成功替换"（与事实矛盾）。数据可自愈（内置内核可用），故 P3。 |
| 修复建议 | 先写 `.core_custom.pending` → 替换 → 校验启动成功 → 改名为 `.core_custom`；`EnsureBinary` 见到 `.pending` 且无 `.custom` 时回滚 `.bak`。 |
| 置信度 | **高** |
| 与 C6 关系 | RP-013 是"PE 合法但起不来"的启动自愈缺失；本条是**同一事务的更早崩溃点**（替换与标记之间），单列为新崩溃点 |

### A6-09（P3）错误文案要求用户"先重试恢复"，但**没有**任何"重试恢复"入口

| 字段 | 内容 |
|---|---|
| 文件 | `service.go` |
| 代码位置 | 1670（`"上次系统代理恢复尚未完成，请先重试恢复或以管理员身份重启"`）；导出方法只有 `SetSystemProxy`(1628) / `SystemProxyState`(2199) / `ProxyEnabled`(2683) |
| 描述 | `bk.Saved && bk.Pending` 时拒绝开启代理，并指引用户"重试恢复"，但 `grep "^func (s \*CoreService) [A-Z]"` 显示没有任何 `RetryProxyRestore` 类绑定（`grep -rn "RetryProxyRestore"` 只命中测试）。用户唯一可行路径是**关闭开关**（`SetSystemProxy(false)` → `restoreSystemProxyLocked` 会重试）或重启，而开关此刻在 UI 上通常显示为"关"。 |
| 实际影响 | 用户被卡在"点开启 → 报错让我重试 → 找不到重试按钮"。功能可用性缺陷，非数据损坏。 |
| 修复建议 | 新增 `RetryProxyRestore()` 绑定并在 banner 里放按钮；或文案改为"请先关闭系统代理开关再重新开启，或重启程序"。 |
| 置信度 | **高** |
| 与 C6 关系 | 与 RP-005 相邻（Pending 卡死），本条的独立点是**指引与能力不一致** |

### 计数

| 级别 | 新增 | 说明 |
|---|---|---|
| P0 | 0 | — |
| P1 | 0 | 复核确认 C6 的 **RP-001**（`service.go:1689` 已改注册表、`1707` 才落盘）成立，本报告在 §4 给出精确崩溃点，不重复计数 |
| P2 | 4 | A6-01、A6-02、A6-03、A6-04 |
| P3 | 5 | A6-05、A6-06、A6-07、A6-08、A6-09 |

## 4. 十问逐条回答

**Q1 写入一半是否损坏**：22 个文件中 20 个走 tmp+Sync+Rename；**未走**的 2 个：`wintun.dll`（`manager.go:337` `os.WriteFile`，RP-050）、`debug.log`（`service.go:5365` `O_APPEND`，本就不需要原子）。另有 1 处退化复制 `config_files.go:60`（`os.WriteFile`，只在 rename 备份失败时写 `.corrupt-*`，失败会返回错误，不触碰活文件）。`copyFileAtomic`（`update.go:809`）实现正确（io.Copy → Chmod → Sync → Close → Rename）。**没有**任何路径直接写"活文件"的一半。

**Q2 内存/磁盘顺序**：
- 正确（先盘后内存）：`setSystemProxyLocked` 1707→1712；`restoreProxyTransactionLocked` 1882→1885（写 Pending 后立即同步内存）；TUN 前置快照（`saveAppStateErr` 2266 在 `restoreSystemProxyLocked` 2276 **之前**，`afterDisable` 2304 也在进入内核重启之前）；`clearTunSnapshot` 2524-2532（失败回滚内存）；`SetProcessRule` 5933（先 `persistProcRuleSnapshot` 成功再 `s.procRules = next`）。
- **错误（先注册表后盘）**：`setSystemProxyLocked` 1689/1696 先改注册表，1707 才 `persistProxyState`，1712/1715 才改内存 = C6 RP-001（P1）。失败时会 `applyProxySnapshot` 回滚，但**崩溃不会**。
- 失败回滚完整性：`s.backup` 只在 `persistProxyState` 成功后更新（1712），失败时保持旧值 ✔。`saveAppState` 失败后内存中已改的字段**不回滚**（设计如此：内存是真相，下次保存会带上）；风险是 A6-02 导致的持续静默失败。

**Q3 多 goroutine 同时写**：
- 有锁：`proxy.json`（`proxyMu`）、`procgen/*`（`procGenMu`）、`bin/*`（`mgr.opMu`）、`subs.json`（7 个调用点中 6 个持 `subsMu`，**但 `SetSubInsecure` 4275 的 `saveSubs` 4293 不持**）。
- **无锁**：`app-state.json` —— 22 个 `saveAppState()` 调用点，其中来自后台 goroutine 的有：`goSafe("启动后置任务")` 1094 → `afterStart` → `SetSystemProxy(true)` → 1715；`goSafe("网络健康检查")` 2993；`goSafe("节点测速")` 4882（→ `rememberSelection` 4793）；`goSafe("订阅自动更新")` 5492。与 UI 线程的 `ToggleFavorite` 3217 / `SaveWindowBounds` 5452 / `SetMode` 3952 可真正并发。
- **最坏丢字段组合（C6 RP-011 的具体化）**：启动后置任务在 `2460`（关 TUN 提交 `tunOn=false`、`tunPrevProxyOn=false`，但 `tunPrevRegistry` 仍 `Saved`）取快照 S_old；用户此时点收藏 → `ToggleFavorite` 取快照 S_new（含新收藏 + 同样的 `tunOn=false`）；S_new 先 rename、S_old 后 rename → 磁盘 = S_old：**收藏丢失**，且若 S_old 取自 `2427`/`2356` 分支，则 `tunProxyPending=true` + `tunPrevRegistry` 快照**被写回**，而 `tunOn=false` → 下次启动 `retryTunProxyRestore` 用旧快照**再恢复一次外部代理**，把用户此刻正在用的新代理设置覆盖掉；若丢的是 `winHTTPPending`，则 WinHTTP 永久停留在被接管状态且无人还原。
- `subs.json`：`saveSubs` 的"快照在锁内、写盘在锁外"同样存在倒置（A6-04）。

**Q4 原子重命名边界**：`os.Rename` 覆盖已存在文件在 Windows 上**可行**（实测 1）；**目标被占用即失败**（实测 2/2b，且 Go 自己的 `os.Open` 就会造成占用）；失败路径：`atomicWriteFile` 返回 err → defer 删 tmp → 目标保持旧内容（不会损坏），错误由调用方处理（`app-state`/`traffic` 只 `dbg`，`config.yaml`/`subs` 上报）。跨卷：`writeFileAtomic` 的 tmp 由 `os.CreateTemp(filepath.Dir(path), ...)` 创建 → **必然同目录同卷**，不存在 `EXDEV`；`migrateDataDir` 的跨卷场景已由 `copyDirAll` 逐文件处理。

**Q5 目录 fsync**：缺失（`service.go:2071`、`gen.go:452`、`update.go:881` 之后都没有 `dir.Sync`/`MOVEFILE_WRITE_THROUGH`）。NTFS 最坏回到"上一份完整版本"（旧目录项仍在），不会出现半截文件；对 `mihomo.exe` 最坏是"exe 不存在 → 下次启动写内置"。`atomicWriteBytes`（`update.go:849`）与 `writeFileAtomic`（`service.go:2041`）**逐行等价**（连 `done` 标志都一样），`gen.go:426` 的唯一差别是缺 `MkdirAll` —— 三份重复实现（A6-07）。

**Q6 断电恢复**（每个文件"Write 之后 / Rename 之前"）：磁盘 = **旧文件完整 + `.tmp-*` 残留**；重启读旧文件（`app-state`/`subs`/`proxy`/`config`/`procgen` 各代文件/`mihomo.exe` 均如此）。例外：`EnsureAux` 的 `wintun.dll` 可能被截断为任意长度（无 tmp）→ 下次启动按哈希重写自愈；`debug.log` 可能丢最后一行。tmp 残留：`bin/` 有 `cleanupUpgradeTemps` 清理（989），`procgen/` 只清 `proxy-/direct-/rules-`（A6-05），**数据根目录的 `.app-state.json.tmp-*` 等永无清理**。

**Q7 旧状态覆盖新状态**：RP-011 / RP-047 / RP-048 / RP-044 复核成立。**新的**：① `procgen` 的"先写全再发布 manifest"**成立**（`publishProcRules` 102-123 全部写完 + 校验哈希后才写 manifest，`cleanup` 在失败时删本次文件）+ `resolvePublishedProcRules` 183 有哈希校验与 `prev` 回退 → 这一层是本仓库做得最扎实的部分；② `config.yaml` 与 `process-*.yaml` 之间**无版本错配风险**（内核只读 `config.yaml`，平铺文件仅降级兼容），但 `config.yaml` 可能悬空指向已删 generation（A6-06）；③ `core-upgrade.json` 与 `.bak` **语义不一致**：记录里写着 `backupPath`，但 `.bak` 在下一次升级时被无条件覆盖（`installBinary` 650-654），而记录无人读（RP-013），两者永远不会被同时使用。

**Q8 版本迁移失败**：`loadAppState`/`loadSubs`/`readConfigJSON` 对 `Version > current` 一律 `reportConfigProblem`（`4123` / `5302`）→ `preserveCorruptFile` **改名**保留原文件 + bootErr，然后按默认值启动 → 后续保存会生成**新的** `app-state.json`（旧数据在 `.corrupt-*` 里，用户可从文件名找回）。这**不是**静默覆盖，属可接受设计（P3 级提示已足够）。`migrateDataDir` 的中途失败见 A6-03（**最严重**：复制中断 → 半成品目录被永久接受）。`migrateSingleSub`（4141）**非原子**：`writeFileAtomic(sub-<hash>.yaml)` 失败被 `_ =` 吞掉（4158）→ 仍继续 `s.subs=[m]` 并 `saveSubs`（4164）→ 磁盘出现"`subs.json` 有条目但原文文件缺失"，启动后落入 `subscription.yaml` 兜底（与 A6-04 同一处缺陷）。

**Q9 配置损坏是否白屏**：`readConfigJSON` 四态处理——`configMissing` → 静默按默认；`configEmpty`/`configCorrupt`/`configUnsupported` → `reportConfigProblem`（`dbg` + `appendBootErr` + 改名备份）→ 继续启动。**没有任何 panic 路径**：`saveAppStateErr` 对 `favorites`/`selections` 做了深拷贝（5401-5409），避免并发 map 写；`Boot` 的 4 个 `return`（662/673/706/711）全部是 `failBoot(err)` 后返回，GUI 仍会创建。**但**：`Boot` 在 `main.go:180` **同步**调用，且在 `app.Run()`（268）之前 —— 任何阻塞（`restoreSystemProxy` 里 `netsh` 无超时，RP-028；或 `config.yaml` rename 被占用）会让窗口**根本不出现**，表现类似"启动白屏/未响应"。这不是 panic，而是启动串行化问题（与 RP-028/RP-026 相邻，不重复计数）。

**Q10 恢复操作重复执行**：`recoverPendingProxyRestore`（启动一次）/`retryPendingRestoreLocked`（每次 `reconcileProxyLocked` 命中 Pending 或"注册表已关"）/`retryTunProxyRestore`（启动 + Shutdown）三者都会**重放**。是否安全取决于两个闸门：① `proxyStillOurs`（1915）先判定注册表是否仍是"我们的值"，外部改过则 `relinquish` 放弃（不写注册表）；② `verifyProxySnapshot`（1894）回读校验。**每次启动失败都重试不会无限循环**（每次进程只跑一次），但会**每次都写注册表**（`applyProxySnapshot` 1890 是 4 次 `Set*` 写，幂等）并在 `removeProxyState` 失败时每启动都产生一条 bootErr。`Pending` 清除条件：`restoreProxyTransactionLocked` 成功走到 1905（内存清空）且 `removeProxyState` 成功删掉 `proxy.json`。**存在"恢复成功但标记没清"**：1899 删除失败 → 返回错误、内存 `backup` **保留 Pending=true**（1905 未执行）→ 下次启动/下次端口校正重放同一事务（幂等，但会重复写注册表；且 `setSystemProxyLocked` 因 `bk.Pending` 拒绝用户开启代理 = RP-005 + A6-09）。

## 5. 崩溃点矩阵（核心产物）

> 每条：崩溃位置精确到行；"磁盘状态"指崩溃后重启看到的状态。共 **34 个崩溃点**，覆盖 11 个文件族群。

### 5.1 `proxy.json`（系统代理接管/恢复）

| # | 文件 | 操作 | 崩溃位置 | 磁盘状态 | 重启行为 | 可恢复 | 用户可见后果 |
|---|---|---|---|---|---|---|---|
| 1 | 注册表+`proxy.json` | capture → apply | `service.go:1673` 之后、`1689` 之前 | 注册表未改；无 `proxy.json` | 无事发生 | 是 | 无 |
| 2 | 同上 | **apply → persist** | `1689`/`1696` 之后、`1707` 之前 | 注册表 = 我方端口 + PAC 已清；**无 `proxy.json`**；内存快照随进程消失 | `recoverPendingProxyRestore` 读不到文件直接返回 → `reconcileProxyLocked` 亦返回 → **不做任何还原** | **否** | **全机指向死端口（断网）；用户原始 Server/Override/PAC 永久丢失**（RP-001，P1）。唯一自救：手工关系统代理 |
| 3 | `proxy.json` | persist 落盘 | `1707` 内部（tmp 已写、rename 前） | 旧 `proxy.json`（或不存在）+ `.tmp-*`；注册表已被接管 | 读旧/无文件 → 同 #2 或按旧快照还原 | 部分 | 同 #2（若原本无文件）；若有旧快照则还原成**更早**的代理配置 |
| 4 | `proxy.json`+内存 | persist 成功 → 内存提交 | `1712` 之前、`1707` 之后 | `proxy.json` = 新快照（Saved, Pending=false） | `reconcileProxyLocked` 命中 `Saved` 且注册表==`st.Addr` → `proxyOn=true` 继续接管 | 是 | 无（自愈） |
| 5 | `proxy.json` | 恢复事务：写 Pending | `1879` 之后、`1882` 之前 | 旧 `proxy.json`（`Pending=false`） | 按"正常接管"处理（不重试恢复），下次关闭时再还原 | 是 | 用户"关了但没关掉"（下次再关一次即可） |
| 6 | `proxy.json` | 恢复事务：Pending 已落盘、写注册表 | `1882` 之后、`1890` 之前 | `proxy.json` = `Pending=true` + `PendingServer`；注册表 = 我方端口 | 启动即 `recoverPendingProxyRestore` → 完整重放恢复 | 是 | 无（多一次重试） |
| 7 | `proxy.json` | 写注册表后、校验失败/崩溃 | `1890` 之后、`1894` 之前 | 注册表已还原成用户原值；`proxy.json` 仍 `Pending=true` | 重放：`proxyStillOurs` 判定 `cur==bk.Server` → 再写一次（幂等） | 是 | 无 |
| 8 | `proxy.json` | 校验通过、删备份 | `1899`（`removeProxyState`）失败 | 注册表已还原；`proxy.json` 仍在且 `Pending=true` | 每次启动/每次端口校正都重放一次事务（写 4 个注册表值） | 是 | 开关被锁（RP-005）；用户看到"请先重试恢复"却无入口（A6-09） |
| 9 | `proxy.json` | 删备份成功、内存提交前 | `1899` 之后、`1905` 之前 | `proxy.json` 已删除；内存 `backup` 仍是 Pending | `Saved=false` → 无事发生；`app-state.proxyOn` 可能仍为 true → `afterStart` 重新接管（新快照） | 是 | 无（轻微：app-state 与磁盘不一致，多一次接管） |
| 10 | `proxy.json` | 损坏读取 | `2013-2028`（`json.Unmarshal` 失败） | 文件损坏、**不备份** | 只 bootErr；之后任一次"开启代理"会用新快照**覆盖损坏文件** | 否（覆盖后） | 用户原始代理配置永久丢失（A6-01，P2） |

### 5.2 `app-state.json`

| # | 文件 | 操作 | 崩溃位置 | 磁盘状态 | 重启行为 | 可恢复 | 用户可见后果 |
|---|---|---|---|---|---|---|---|
| 11 | `app-state.json` | 改内存后、序列化前 | 如 `3211` 之后、`3217` 之前 | 旧文件 | 读旧值 | 是 | 收藏/位置/选中节点"回退一步" |
| 12 | `app-state.json` | 序列化后、rename 前 | `5444`（`appStateWriter`）内部 | 旧文件 + `.tmp-*` | 读旧值；`.tmp-*` 永不清理 | 是 | 同上 |
| 13 | `app-state.json` | rename 成功、返回前 | `5444` 返回之后 | 新文件 | 读新值 | 是 | 无 |
| 14 | `app-state.json` | **并发写倒置** | `5396-5424`（快照）与 `5444`（写盘）之间被另一 goroutine 插队 | 较**旧**的快照 | 读旧值；若丢的是 `winHTTPPending`/`tunPrevRegistry` 则机器级还原依据丢（RP-011） | 部分 | 收藏丢失；WinHTTP 永久被接管；**关 TUN 后旧快照被重放，覆盖用户当前代理** |
| 15 | `app-state.json` | 目标被占用导致 rename 失败 | `5444` → `2051-2073` | 旧文件 | 读旧值，**无任何提示**（只 `dbg`） | 是 | 静默丢状态（A6-02，P2） |
| 16 | `app-state.json` | 版本不支持 | `5302`（`configVersionUnsupported`） | 文件被改名为 `.corrupt-*` | 按默认值启动；后续保存生成新文件 | 是（手工改名） | TUN/代理恢复线索"消失"，需从 `.corrupt-*` 手工找回 |

### 5.3 `subs.json` / 订阅文件

| # | 文件 | 操作 | 崩溃位置 | 磁盘状态 | 重启行为 | 可恢复 | 用户可见后果 |
|---|---|---|---|---|---|---|---|
| 17 | `sub-<hash>.yaml` + `subs.json` | 新增/刷新订阅 | `4091` 成功、`4175` 之前 | 新 per-sub 文件 + 旧 `subs.json`（不列该订阅） | 该文件成为孤儿（下次刷写覆盖） | 是 | 无 |
| 18 | `subs.json` | 删除订阅 | `4372-4374`（删 per-sub 文件）之后、`4375`（`saveSubs`）之前 | `subs.json` 仍把已删订阅记为 active；其原文文件已删 | `loadSubs` 载入它 → `loadSavedSubscription` 回退读 `subscription.yaml` → **用被删 URL 解析别的订阅**并写回 `sub-<hash>.yaml` | 是（再删一次） | 删掉的订阅复活；节点归属错乱（A6-04） |
| 19 | `subs.json` | 并发写倒置 | `4168`（快照）与 `4175` 之间 | 旧快照（含已删项） | 同 #18 | 是 | 同 #18 |
| 20 | `subs.json` | 损坏 | `4111`（`reportConfigProblem`） | 改名 `.corrupt-*`；内存空 | 订阅列表空 → 下一次 `saveSubs` 写空列表 | 是（手工） | 全部订阅"消失"（RP-047） |

### 5.4 `config.yaml`

| # | 文件 | 操作 | 崩溃位置 | 磁盘状态 | 重启行为 | 可恢复 | 用户可见后果 |
|---|---|---|---|---|---|---|---|
| 21 | `config.yaml` | 生成配置 | `gen.go:452`（rename 前） | 旧 `config.yaml`（可能引用已删 generation） | 下次启动重新生成 | 是 | 无 |
| 22 | `config.yaml` | 新配置落盘、内核未启动 | `service.go:706` 之后、`711`（`mgr.Start`）之前 | 新 `config.yaml`，无内核进程 | 下次启动重新生成 | 是 | 本次会话无内核（`failBoot` 已提示） |
| 23 | `config.yaml` | 目标被占用 | `gen.go:452` 失败 | 旧 `config.yaml` | `Boot` → `failBoot`（706）→ **无内核**，窗口照常出现 | 是 | "生成配置失败"，实际原因是文件被占用（A6-02） |

### 5.5 `procgen/`

| # | 文件 | 操作 | 崩溃位置 | 磁盘状态 | 重启行为 | 可恢复 | 用户可见后果 |
|---|---|---|---|---|---|---|---|
| 24 | `procgen/*-<gen>` | 写 generation 文件 | `procgen.go:104`（第 N 个文件中途） | 旧 `current.json` 完好 + 若干孤儿 `*-<newgen>` | `resolvePublishedProcRules` 校验旧 manifest → 用旧代；孤儿文件在下次成功发布时被 `cleanup` 删除 | 是 | 无 |
| 25 | `procgen/current.json` | 写 manifest（`.next` → rename） | `procgen.go:163` 或 `173` | 旧 `current.json` + `.next`/`.next.tmp-*` 残留 | 用旧代 | 是 | 无（垃圾文件滞留，A6-05） |
| 26 | `procgen/current.json.prev` | 备份上一代 | `procgen.go:167`（已 `Remove(prev)`）与 `168`（`copyFile`）之间 | `prev` 缺失；`cur` 仍是旧代 | 用 `cur`；**失去回滚槽位** | 是（功能降级） | `cur` 日后损坏时无 `prev` 兜底 |
| 27 | `procgen/current.json` | 切换 current 后、cleanup 前 | `procgen.go:131`（`setProcGenPaths`）之后、`134` 之前 | 新 `current.json` + 旧代文件仍在 | 用新代（`current` 校验通过） | 是 | 无（旧文件下次清理） |

### 5.6 `bin/mihomo.exe` 及其伴生

| # | 文件 | 操作 | 崩溃位置 | 磁盘状态 | 重启行为 | 可恢复 | 用户可见后果 |
|---|---|---|---|---|---|---|---|
| 28 | `mihomo.exe.bak` | 备份旧内核 | `update.go:652`（`copyFileAtomic` 中） | 旧 `.bak`（原子，不会半截）+ `.bak.tmp-*` | 无影响（未开始替换） | 是 | 无 |
| 29 | `mihomo.exe` | 写新内核 tmp | `update.go:660-683` | 旧 exe 完好 + `.mihomo-download-*` | `cleanupUpgradeTemps`（989）清理 | 是 | 无 |
| 30 | `mihomo.exe` | 原子替换 | `update.go:686`（4 次重试后仍失败） | 旧 exe 完好 | 继续用旧内核 | 是 | "替换内核失败（旧内核仍可用）" |
| 31 | `mihomo.exe`+标记 | **替换成功、`markCustom` 前** | `update.go:689` 之后、`692` 之前 | 新 exe + **无 `.core_custom`** + `.bak`=旧 | `EnsureBinary` 哈希比对 → **覆盖为内置内核** | 是 | 升级"白做"，版本号回退（A6-08） |
| 32 | `.core_custom` | 写标记 | `update.go:692` 失败 | 新 exe + 无标记；走回滚分支（`restoreFromBackup`） | 同 #31 | 是 | 报"写入升级标记失败，已回滚旧内核" |
| 33 | `core-upgrade.json` | 写记录 | `service.go:3508`（`SaveUpgradeRecord`） | 内核已是新版；记录缺失/旧 | 无读者，不影响启动 | 是 | 排障信息缺失 |
| 34 | `mihomo.exe`（回滚） | `RollbackBinary` | `update.go:773` → `atomicWriteBytes` | `.bak` 完好；exe 仍是坏的新内核；`.core_custom` 仍在 | `EnsureBinary`：标记在 + PE 合法 → **直接采用坏内核** → `Boot` 失败，**无自愈** | 否（需点"回退内置"） | 每次启动都失败（RP-013）；`core-upgrade.json` 的 `backupPath` 无人读 |

### 5.7 其余文件（要点式，非升级/代理主线）

| 文件 | 崩溃位置 | 磁盘状态 | 重启行为 | 后果 |
|---|---|---|---|---|
| `bin/wintun.dll` / `wintun.dll` | `manager.go:337`（`os.WriteFile` 中途，**无 tmp**） | 长度任意的截断 DLL | 下次启动按 sha256 比对 → 重写自愈 | 本次会话开 TUN 报错（RP-050） |
| `geoip.metadb` / `geosite.dat` | `service.go:578`（rename 前） | 旧文件 | 大小相同 → **不重写** | 等尺寸损坏永不修复（RP-049） |
| `traffic-history.json` | `3831`（rename 前）/ 解析失败 | 旧文件 / 静默丢弃 | 60s 后整文件覆盖 | 历史永久丢失（RP-048） |
| `debug.log` | `5365-5376` | 丢最后一行；`Truncate(0)` 与并发写竞争丢整段 | 继续追加 | 排障线索缺失（与 RP-019 权限问题叠加） |
| `process-*.yaml`（旧版） | `5275`/`5278` 之间 | 两个 provider 属不同版本 | 仅老版本程序会读 | 降级时规则半新半旧（P3，仅降级可见） |
| `site-rules.json` / `process-ignored.json` / `process-rules.json` | rename 前 | 旧文件 | 读旧值 | 规则"回退一步"（可重做） |

## 6. 已排除的疑点

| 疑点 | 结论 | 证据 |
|---|---|---|
| `writeFileAtomic` 的 tmp 会跨卷导致 rename 失败 | **排除** | `os.CreateTemp(filepath.Dir(path), ...)` → 同目录同卷（`service.go:2046`、`gen.go:429`、`update.go:855`） |
| 断电会留下"半截 JSON" | **排除** | 先 `f.Sync()`（2065）再 rename；数据面已持久化，最坏回退一版 |
| `procgen` 是"边写边发布"、内核可能读到混合版本 | **排除** | 三个文件全部 `writeFileAtomic` 成功 + sha256 校验（`102-110`）后才写 manifest（`120`）；读取侧 `verifyProcGen`（233）逐文件校验哈希，并回退 `.prev` 与旧平铺文件 |
| 运行中内核会因 `cleanupProcGensLocked` 删文件而丢规则 | **排除** | provider 定义无 `interval`（`configgen/gen.go:271-284`），mihomo 不周期重读 file provider；任何重载前都先 `configgen.Write` |
| `saveAppStateErr` 在锁外 marshal map 会 panic | **排除** | `favorites`/`selections` 均在锁内深拷贝（5401-5409），注释与实现一致 |
| `os.Rename` 在 Windows 上不能覆盖已存在目标 | **排除** | 实测成功（`MoveFileEx` + `REPLACE_EXISTING`） |
| `config.yaml` 与 `process-*.yaml` 版本错配会让内核读到半新规则 | **排除** | 内核只读 `config.yaml`；平铺文件仅老版本读取 |
| `saveSubs` 存在数据竞争（map/slice 并发） | **排除** | 锁内 `append([]subMeta(nil), s.subs...)` 拷贝（4170） |
| `proxy.json` 的 `Pending` 会无限循环重试导致 CPU/磁盘打满 | **排除** | 每次进程启动只重放一次；`proxyStillOurs` 先判定，`relinquish` 不写注册表 |

## 7. 待验证项（需真机断电/故障注入）

| # | 待验证 | 方法 | 预期 |
|---|---|---|---|
| T1 | 崩溃点 #2（apply→persist）后重启是否真无任何还原 | 注入 `persistProxyState` 返回 error **且不执行 `applyProxySnapshot` 回滚**（模拟断电），再 `Boot` | 注册表仍指向死端口，`bootErr` 为空 → 证实 RP-001 的"无痕迹" |
| T2 | A6-02 在真实 AV（Defender 实时保护）下是否复现 | 用 Defender 扫描目录同时高频 `ToggleFavorite`，统计 `dbg` 里 `save app state failed` 出现次数 | 出现 `Access is denied` |
| T3 | A6-03 半迁移后是否真的不再搬 | 伪造 `RoutePilot/`（仅 2 个文件）+ `NexusLink/`（完整），再 `Boot` | 读半成品，`NexusLink` 原地不动 |
| T4 | 目录 fsync 缺失造成的实际回退幅度（RP-051） | 真机断电测试台：反复"写 app-state → 立即硬断电"，统计回退版本数 | 0~1 版回退，无文件缺失 |
| T5 | A6-04 的串味是否可稳定复现 | 构造 `subs.json`（X active）+ 无 `sub-A.yaml` + `subscription.yaml`=B 的原文 → `Boot` | 观察到 `sub-A.yaml` 被写成 B 的内容 |
| T6 | `netsh` 挂起是否真会让窗口不出现（Q9） | 把 `netsh` 换成 `sleep 300`（测试注入），观察 `app.Run()` 前是否卡住 | 窗口迟迟不出现 |
