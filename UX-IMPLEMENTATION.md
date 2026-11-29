# RoutePilot 首次启动向导 · 设计与交互说明

> 对应任务书《RoutePilot 首次启动向导 UX 重构任务》交付物 1。
> 实现基线：`fdfeb3b` 之上新增，未改动既有内核生命周期 / 系统代理恢复 / TUN 管理逻辑。

---

## 1. 目标与设计原则

**目标**：让普通 Windows 用户第一次打开 RoutePilot，能在四步内完成"订阅 → 模式 → 接管 → 启动"，全程不需要理解 mihomo、TUN、规则组。

**四条实现原则**（贯穿所有代码）：

| 原则 | 落地方式 |
|---|---|
| 不伪造任何数据 | 所有检测走后端真实调用：`subscription.Fetch`、`sysproxy.Current`、`kernel.Manager`、注册表读取。UI 里没有一处写死的节点数 / 延迟 / 状态 |
| 不破坏既有逻辑 | 向导是**调用方**而不是重写方。`wizard.go` 只调用 `CoreService` 已有的导出方法；`subscribe()`、`SetSystemProxy`、`SetTUN`、`StartKernel` 一行未改 |
| 单一状态机 | `frontend/src/wizard/model.ts` 是唯一状态来源，discriminated union + 纯函数 reducer；组件里没有流程布尔量 |
| 失败必须可解释 | 每个异常都产出 `WizardIssue { reason, impact, fix, canContinue }` 四要素，UI 统一渲染 |

---

## 2. 四步交互设计

### 步骤 1 · 添加订阅（`SubscribeStep.tsx`）

**交互**：粘贴订阅地址 → 点「验证」→ 展示真实解析结果 → 「下一步」。

- **验证是真实的**：调用 `WizardCheckSubscription(url, insecure)`，后端 `subscription.Fetch` 真下载、真解析，返回节点数 / 策略组数 / 规则数 / 已用流量 / 到期时间。
- **阶段化反馈**：`stage` 字段区分 `downloading` / `parsing` / `ok`，配合 `elapsedMs` 让用户知道卡在哪一段。
- **重复订阅**：URL 已存在时返回 `existing: true`，UI 明示"复用已有订阅，不重复下载"，不覆盖用户配置。
- **证书错误**：TLS 校验失败时返回 `suggestInsecure: true`，UI 出现「忽略证书校验（不推荐）」勾选框。勾选后重新验证，错误面板保持可见直到验证通过。默认严格校验，不做静默降级。
- **跳过**：允许「稍后配置」，但必须用户主动点，状态记为 `warning`，NEXT 门槛 `canLeaveSubscribe` 只认"验证通过 或 明确跳过"。

**异常覆盖**：空地址、格式错误（非 http/https 或无 host）、下载超时、解析失败、零有效节点。

### 步骤 2 · 选择代理模式（`ModeStep.tsx`）

**交互**：两张卡片——「规则模式（推荐）」「全局模式」。

- 选择即时生效到状态机（`MODE_SET`），无网络调用，所以上一步/下一步不丢选择。
- **全局模式 + 零节点** 时卡片降级为 `warning` 并说明"没有节点，全局模式会走不通"。
- 说明文案用大白话：规则 = "国内网站直连，国外走代理"；全局 = "全部走代理"。

### 步骤 3 · 选择网络接管方式（`NetworkStep.tsx`）

**交互**：三张卡片——「系统代理（推荐）」「TUN 虚拟网卡」「暂不接管」，下方是**真实环境体检**。

- 点「检查运行环境」调用 `WizardEnvironment()`，返回的事实包括：
  - 是否管理员（`IsAdmin`）
  - 内核状态 / 版本 / mixed 端口
  - TUN 依赖是否齐全（`tunReady` + `tunMissing` 列出缺哪个驱动/权限）
  - **系统代理当前是否被别的程序占用**（读注册表 `ProxyServer`，`foreignProxy` 字段）
  - 订阅是否就绪、节点数
- **TUN 依赖不可用**：卡片直接标 warning 并列出缺失项，给出"改用系统代理"的替代建议。
- **系统代理被占用**：默认不覆盖，必须用户勾选「强制接管」（`NET_FORCE`）才放行。这是显式确认，不是静默抢占。
- 检查结果里若存在 `canContinue: false` 的问题，步骤状态为 `failed`，不允许进入下一步。

### 步骤 4 · 检查配置并启动（`ReviewStep.tsx`）

**交互**：一次确认清单 → 点「开始配置」→ 逐步显示写入进度 → 网络验证 → 完成页。

- **清单**回显前三步选择（订阅名、模式、接管方式）+ 环境摘要（管理员、节点数、内核版本）。
- **Apply 阶段**（`WizardApply`）：按 `subscribe → mode → network` 顺序写入，每步返回 `ApplyStepResult { id, status, message, elapsedMs }`，UI 逐步渲染，**不伪造进度条**——进度就是真实步骤完成情况。
- **失败即回滚**：
  - 系统代理设置后校验注册表实际指向，未生效 → 自动 `SetSystemProxy(false)` 关掉，`rolledBack` 字段记录"系统代理"。
  - TUN 启动失败 → 清理 TUN 资源，同样记入 `rolledBack`。
  - 任何一步失败，之前已成功的步骤保持（订阅已写入就保留订阅），不回退用户已有数据。
- **Verify 阶段**（`WizardVerify`）：内核启动成功 ≠ 网络可用。单独做健康检查：
  - 内核 API 是否响应
  - **直连测试**（不走代理访问，对照组）
  - **代理测试**（走当前出口节点）
  - 当前节点名与延迟
  - 任一不通则 `health.ok = false`，绝不把"内核起来了"显示成"网络通了"。
- **verify 失败可继续**：`canContinue: true` 时提供「完成并稍后排查」，跳转提示到诊断方向；`false` 时只能重试或返回。

---

## 3. 全局交互能力

| 能力 | 实现 |
|---|---|
| 跳过整个向导 | 右上角「跳过」→ `WizardSkip()`，标记 `skipped`，不写任何配置。主界面完全可用 |
| 返回上一步 | 「上一步」保留当前步骤已填数据（状态机不动其它步骤的 snapshot）；在检查中离开会把该步骤标 `cancelled`，晚到结果被丢弃 |
| 中断恢复 | 每次步骤变化/选择变化落盘（`WizardSetStep` / `WizardSaveChoice`）。下次启动 `GetWizardInfo` 返回 `needed + step`，自动从断点接上。崩溃停在 applying/verifying 时回退到 review 让用户重新点（后端幂等） |
| 取消 | `CANCEL` 语义是"不再等待这次结果"——在途步骤标 `cancelled`，晚到响应被丢弃。原生调用无法中断，这点在 UI 上不假装 |
| 重复触发保护 | 前端 `inFlight` ref 拦双击；后端 `WizardApply` 有并发锁，重复调用返回 `busy` 错误。内核侧 `StartKernel` 本身幂等 |
| 重新配置 | 设置页「配置向导 · 重新运行」按钮（`SettingsPanel.tsx`），通过事件 `routepilot:open-wizard` 唤起。**不会清除现有订阅和规则** |
| 老用户不打扰 | `GetWizardInfo` 迁移逻辑：已有订阅的存量用户直接判 `completed`，不弹向导（`TestWizardMigrationForExistingUser` 覆盖） |
| 敏感信息 | `WizardInfo` / `SubCheck` 返回的 URL 经 `maskSubURL` 脱敏（保留 host，路径打码）；`TestWizardInfoDoesNotLeakToken` 验证 token 不出现在任何日志/状态里 |

---

## 4. 向导集成位置

```
App.tsx
 └─ <WizardHost />          ← 仅一个挂载点（App.tsx 尾部）
     ├─ 自身判定可见性：completed/skipped/not-needed 时渲染 null
     ├─ 遮罩层 + 四步面板（wizard.css 独立样式，不污染主界面）
     └─ steps/{SubscribeStep,ModeStep,NetworkStep,ReviewStep}.tsx

SettingsPanel.tsx           ← 加一个「重新运行」按钮（+10 行）
service.go                  ← 加 5 个持久化字段（wizardPhase/step/mode/net/doneAt）
wizard.go                   ← 新文件，11 个 Wizard* 导出方法（不改既有方法）
```

主界面渲染路径零改动：向导不显示时 `WizardHost` 返回 `null`，对现有代理 / TUN / 订阅 / 进程分流无任何影响。

---

## 5. 涉及文件清单

| 文件 | 性质 | 说明 |
|---|---|---|
| `wizard.go` | 新增 | 1057 行。向导后端：状态持久化、订阅校验/应用、环境体检、Apply、Verify |
| `wizard_test.go` | 新增 | 368 行。16 个用例 |
| `service.go` | 修改 +32 行 | 仅 `CoreService`/`appState` 加字段与读写，既有方法零改动 |
| `frontend/src/wizard/model.ts` | 新增 | 718 行。状态机（纯函数，可单测） |
| `frontend/src/wizard/WizardHost.tsx` | 新增 | 550 行。宿主、遮罩、步骤条、动作分发 |
| `frontend/src/wizard/parts.tsx` | 新增 | 107 行。Panel/StatusDot/IssueBox 等共享件 |
| `frontend/src/wizard/api.ts` | 新增 | 75 行。绑定调用封装 + errText |
| `frontend/src/wizard/events.ts` | 新增 | 10 行。`OPEN_WIZARD_EVENT` 常量 |
| `frontend/src/wizard/wizard.css` | 新增 | 522 行。独立样式，不碰主 `style.css` |
| `frontend/src/wizard/steps/*.tsx` | 新增 | 4 个步骤组件（681 行） |
| `frontend/scripts/wizard-model.test.mjs` | 新增 | 461 行。24 个状态机用例 |
| `frontend/src/App.tsx` | 修改 +5 行 | 导入 + 挂载 `<WizardHost />` |
| `frontend/src/components/SettingsPanel.tsx` | 修改 +10 行 | 「重新运行向导」入口 |
| `frontend/package.json` | 修改 +1 行 | 注册 `npm test` |
| `frontend/bindings/routepilot/*` | 自动 | `wails3 generate bindings` 生成，只增不改 |

**未触碰**（任务书红线）：`internal/kernel/*`、`internal/sysproxy/*`、`internal/subscription/*`、`internal/configgen/*`、内核生命周期管理、系统代理恢复逻辑、进程识别逻辑、既有 `subscribe()` 业务方法。

---

## 6. 技术实现难度

| 模块 | 难度 | 说明 |
|---|---|---|
| 状态机 model.ts | 中 | 难点在"晚到结果丢弃"和不可变更新；已用纯函数 + 24 例覆盖 |
| wizard.go Apply/回滚 | **高** | 跨内核/注册表/TUN 三类副作用，失败路径比成功路径长。已按"每步独立 try + 显式 rollback"实现 |
| 订阅校验复用 | 低 | 直接调 `fetchSubscription`/`applySubscriptionExpect`，不复制业务逻辑 |
| 环境体检 | 中 | 需要汇总 admin/kernel/TUN/注册表多方事实，但都是已有接口的组合 |
| 前端四步 UI | 低 | 纯展示 + 分发 action，无业务逻辑 |
| 与主界面集成 | 低 | 事件总线 + 单挂载点，5 行侵入 |

---

## 7. 潜在风险

1. **Apply 阶段进程被杀**：无法回滚已写入的系统代理。缓解：下次启动 `GetWizardInfo` 发现停在 applying 时回退到 review 让用户重做；`StartKernel`/`SetSystemProxy` 幂等，重做安全。**残留风险**：极端情况下系统代理指向已退出的端口，需用户重新点一次向导或在设置页手动关。
2. **TUN 驱动状态依赖外部**：`tunReady` 检查只能反映"当前是否可装"，装的过程中被安全软件拦截仍会失败。已回滚 + 明示原因，但无法预防。
3. **证书校验跳过**：`insecure: true` 是显式用户选择，但长期看是安全隐患。建议后续把该选择也落盘到订阅元数据并在设置页可见可撤销（当前仅本次向导会话内有效）。
4. **订阅 token 脱敏**：`maskSubURL` 覆盖了 `WizardInfo`/`SubCheck` 出口，但若未来新增返回 URL 的接口需同步脱敏。已用测试固定行为。
5. **双击竞态**：前端用 `inFlight` ref 同步拦截 + 后端并发锁双保险，但 Wails 调用无请求取消，极快连点仍可能排队执行两次 `WizardCheckSubscription`（只读，无害）。`WizardApply` 已被锁保护。

---

## 8. 验收标准（对照任务书 §七）

| 要求 | 状态 | 证据 |
|---|---|---|
| 四步流程完整可用 | ✅ | 四步组件 + 状态机 24 例 |
| 上一步保留数据 | ✅ | `BACK` 只改 `step`，`steps` 快照原样保留（`model.ts` BACK 分支） |
| 订阅验证真实有效 | ✅ | `WizardCheckSubscription` 走 `subscription.Fetch`；`TestWizardCheckSubscriptionPreflight` |
| 规则/全局模式真实生效 | ✅ | `WizardApply` 调 `SetMode`，健康检查验证实际出口 |
| 系统代理和 TUN 真实可用 | ✅ | `waitSystemProxy` 读注册表校验实际指向（含端口校正兼容）；TUN 失败回滚 |
| 内核启动成功不误判为网络成功 | ✅ | `WizardVerify` 单独做直连/代理双测，`health.ok` 不由 `kernelStarted` 推断 |
| 系统代理恢复正确 | ✅ | 失败自动 `SetSystemProxy(false)` + `rolledBack` 记录 |
| TUN 失败能回滚 | ✅ | Apply 内显式清理 |
| 中断后可恢复 | ✅ | `TestWizardResumeFromSavedStep` |
| 完成后不重复进入 | ✅ | `TestWizardSkipThenReset` / 迁移测试 |
| 老用户配置不受影响 | ✅ | `TestWizardMigrationForExistingUser`（有订阅 → 判 completed，不弹） |
| 无重复内核启动 | ✅ | `TestWizardApplyRejectsConcurrentApply` + `StartKernel` 幂等 |
| 无敏感订阅信息泄漏 | ✅ | `TestWizardInfoDoesNotLeakToken` / `TestMaskSubURL` |
| Go/前端测试/生产构建全通过 | ✅ | 见 `WIZARD-TEST-REPORT.md` |
