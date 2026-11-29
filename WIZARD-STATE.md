# RoutePilot 向导状态机说明（WIZARD-STATE）

> 对应交付物 2。状态机实现在 `frontend/src/wizard/model.ts`（纯函数，无依赖，可独立测试）。
> 后端持久化状态在 `wizard.go` + `service.go`（appState 字段）。
> 两侧字段名一一对应，见 §6。

---

## 1. 设计约束

1. **单一状态来源**：所有流程状态在 `WizardState` 一个 discriminated union 里，`phase` 是唯一判别字段。禁止用互相独立的布尔量（`isChecking` / `isApplying` / `isDone`…）拼流程。
2. **纯函数 reducer**：`wizardReducer(state, action)` 不修改入参，返回新状态。组件只派发动作，不直接改状态。
3. **异步四态 + 两个中间态**：`idle → checking/running → success | warning | failed | cancelled`。任何异步动作都有完整四态。
4. **晚到结果丢弃**：任何异步响应只在对应步骤仍是 `checking`/`running` 时才被采纳，否则静默丢弃——这就是 `cancelled` 的落地方式。

---

## 2. 主状态（Phase）

```
not_started ──START/RESTORE──▶ in_progress ──NEXT×4──▶ (review 步) ──APPLY_BEGIN──▶ applying
                                     │                                              │
                                     │◀────────────── CANCEL/失败回退 ─────────────┤
                                     │                                              ▼
                                     │                                          verifying
                                     │                                              │
                                   SKIP                                           │
                                     ▼                              ┌──────────────┴──────────────┐
                                  skipped                           ▼                             ▼
                                                          VERIFY_DONE(ok)              VERIFY_DONE(fail)
                                                                  │                             │
                                                                  ▼                             ▼
                                                             completed                        failed
                                                                                                   │
                                                                                          RETRY / COMPLETE_ANYWAY
                                                                                                   │
                                                                                                   ▼
                                                                                     in_progress / completed
```

| Phase | 含义 | 可离开方式 |
|---|---|---|
| `not_started` | 未开始（老用户迁移后可能永不进入） | `START`（手动）/ `RESTORE_PREVIOUS`（断点恢复） |
| `in_progress` | 四步流程进行中 | `NEXT` 到下一步 / `SKIP` / `CANCEL` / `APPLY_BEGIN` |
| `applying` | 正在写入系统（内核、模式、接管） | `APPLY_DONE` → verifying 或 failed；`CANCEL` → 回 in_progress |
| `verifying` | 已写入，正在网络健康检查 | `VERIFY_DONE` → completed 或 failed；`CANCEL` → 回 in_progress |
| `completed` | 配置完成（含"verify 失败但用户选择继续"） | `RESET`（仅用于重新运行向导） |
| `skipped` | 用户主动跳过整个向导 | `RESET` |
| `failed` | apply 或 verify 失败 | `RETRY`（回 retryStep）/ `COMPLETE_ANYWAY`（仅 verify 失败且 canContinue）/ `BACK` |

**状态携带的载荷**：

```ts
{ phase: "in_progress" | "applying" | "verifying" } & Snapshot
  where Snapshot = { step: StepId, steps: StepSnapshot, notice: string }

{ phase: "completed" } & Snapshot & { apply: ApplyResult | null, health: HealthCheck | null }
{ phase: "failed" }    & Snapshot & { fail: { stage: "apply" | "verify", issue: WizardIssue }, retryStep: StepId }
{ phase: "not_started" } | { phase: "skipped" }
```

`Snapshot` 在 phase 迁移时原样携带，保证**回到 in_progress 后上一步数据不丢**。

---

## 3. 步骤状态（StepStatus）

每个步骤（`subscribe` / `mode` / `network` / `review`）各自持有：

```
idle ──BEGIN──▶ checking/running ──DONE/ABORT──▶ success | warning | failed
                    │
                    └──CANCEL / BACK 离开──▶ cancelled（晚到结果被丢弃）
```

| 状态 | 使用场景 |
|---|---|
| `idle` | 初始 / 重置后（改了输入会作废旧结论退回 idle） |
| `checking` | 正在做只读检测（订阅验证、环境体检） |
| `running` | 正在写入（review 的 apply 阶段） |
| `success` | 通过 |
| `warning` | 有可继续的问题（如用户选择跳过订阅、TUN 不可用但有替代方案） |
| `failed` | 阻断性问题 |
| `cancelled` | 用户离开/取消后对在途任务的标记 |

**关键规则**（`model.ts` 中以 `if (state.steps.X.status !== "checking") return state` 落地）：

- `SUB_CHECK_DONE` / `SUB_CHECK_ABORT` 只在 `subscribe.status === "checking"` 时生效
- `NET_ENV_DONE` / `NET_ENV_ABORT` 只在 `network.status === "checking"` 时生效
- `APPLY_DONE` / `APPLY_ABORT` 只在 `phase === "applying"` 时生效
- `VERIFY_DONE` / `VERIFY_ABORT` 只在 `phase === "verifying"` 时生效

---

## 4. 动作表（26 个）

### 4.1 流程控制

| 动作 | 前置 | 效果 |
|---|---|---|
| `RESTORE_PREVIOUS { info }` | 任意 | 按 `info.needed/phase/step` 恢复断点；applying/verifying 崩溃态回退到 review |
| `START` | `not_started`/`skipped` | 进入 `in_progress`，步骤重置到 subscribe |
| `NEXT` | `in_progress` 且 `nextBlockedReason === null` | 前进到下一步；review 步不响应（由 APPLY_BEGIN 触发） |
| `BACK` | `in_progress`/`failed` | 回上一步；第一步的 BACK 不动（由宿主关闭向导）；离开检查中的步骤会标 cancelled |
| `SKIP` | `in_progress` | → `skipped`，不写任何配置 |
| `CANCEL` | 见下 | 「不再等待」语义 |
| `RETRY` | `failed` | 回到 `retryStep`，review 退回 idle，保留下游数据 |
| `RESET` | 任意 | 回到 `not_started` |
| `COMPLETE_ANYWAY` | `failed` 且 `fail.stage === "verify"` | → `completed`，review 标 warning |

**CANCEL 的精确语义**（不可中断原生调用时的诚实表达）：

- `in_progress`/`failed`：把 `subscribe.checking`、`network.checking`、`review.running` 标成 `cancelled`，晚到响应被丢弃
- `applying`/`verifying`：退回 `in_progress`（写入本身已在进行，后端继续跑完，但 UI 不再等待）——宿主此时只在未在途 apply 时才记录断点

### 4.2 步骤数据

| 动作 | 效果 |
|---|---|
| `SUB_URL { url }` | 改地址 → 作废旧结论（`check: null, status: idle, force: false`） |
| `SUB_INSECURE { insecure }` | **保留**上一次结论与错误面板，只把 status 退回 idle（让用户勾选后重新验证） |
| `SUB_CHECK_BEGIN` | `status: checking`，清 error/check |
| `SUB_CHECK_DONE { check }` | `check.ok ? success : failed` |
| `SUB_CHECK_ABORT { error }` | `status: failed, error` |
| `SUB_FORCE` | 用户明确"稍后配置" → `force: true, status: warning` |
| `MODE_SET { value }` | 规则/全局；全局 + 零节点 → `status: warning` |
| `NET_SET { value }` | 接管方式；已有 env 则 success，否则 idle；清 force |
| `NET_ENV_BEGIN` | `network.status: checking` |
| `NET_ENV_DONE { env }` | 有阻断 issue → failed；有非阻断 → warning；选 TUN 但 `!tunReady` → warning；同步修正 mode 的全局+零节点警告 |
| `NET_ENV_ABORT { error }` | `network.status: failed` |
| `NET_FORCE { force }` | 系统代理被占用时的显式确认标记 |

### 4.3 写入与验证

| 动作 | 前置 | 效果 |
|---|---|---|
| `APPLY_BEGIN` | `in_progress`/`failed` 且 `step === "review"` | → `applying`，`review.status: running` |
| `APPLY_DONE { result }` | `applying` | `result.ok` → `verifying`；否则 → `failed{stage: "apply"}`，`retryStep: review` |
| `APPLY_ABORT { error }` | `applying` | → `failed{stage: "apply"}` |
| `VERIFY_BEGIN` | `verifying`/`failed` | `review.status: running` |
| `VERIFY_DONE { health }` | `verifying` | `health.ok` → `completed`；否则 → `failed{stage: "verify"}`（issue 取 `health.issues[0]`，无则用合成的 `verify_failed`） |
| `VERIFY_ABORT { error }` | `verifying` | → `failed{stage: "verify"}` |

---

## 5. 门槛函数

**`nextBlockedReason(state): string | null`** —— 集中判断 NEXT 是否放行，避免每个步骤组件各写一份：

| 步骤 | 阻断条件 |
|---|---|
| `subscribe` | 验证中 / 未通过验证且未明确跳过 / 地址为空 |
| `mode` | 恒放行（选择即时生效） |
| `network` | 环境检查中 |
| `review` | apply 进行中 |

**`canLeaveSubscribe(snap)`**：`check.ok === true` **或**（`force === true` 且 `status === "warning"`）。

**`isBusy(state)`**：`applying`/`verifying` 恒真；`in_progress` 下任一步骤处于 `checking`/`running`。UI 据此禁用按钮 + 显示加载态。

---

## 6. 前后端状态字段对照

| 前端（model.ts） | 后端（appState / wizard.go） | 说明 |
|---|---|---|
| `WizardState.phase` | `WizardPhase`（`wizardPhase`） | 7 个取值字符串完全一致 |
| `Snapshot.step` | `WizardStep`（`wizardStep`） | 4 个取值一致 |
| `steps.mode.value` | `WizardMode`（`wizardMode`） | `rule` / `global` |
| `steps.network.value` | `WizardNet`（`wizardNetwork`) | `sysproxy` / `tun` / `none` |
| `phase === "completed"` 时间 | `WizardDoneAt`（`wizardDoneAt`） | Unix 秒 |
| — | `WizardInfo.needed` | 后端统一计算"要不要弹"，前端不自行推断 |

**后端持久化时机**：

- `WizardSetStep(phase, step)` —— 每次步骤/阶段变化
- `WizardSaveChoice(mode, network)` —— 用户改变模式或接管方式
- `WizardComplete()` / `WizardSkip()` —— 终态（写 `WizardDoneAt`）
- `WizardReset()` —— 重新运行向导（清 phase/step，**不动订阅和规则**）

**后端 → 前端恢复**：`GetWizardInfo` 决定 `needed`，含三条迁移规则：

1. 有订阅但无 `wizardPhase`（存量老用户）→ 直接判 `completed`，不弹
2. 停在 `applying`/`verifying`（崩溃残留）→ 对外报 `in_progress` + `review` 步，让用户重新点
3. `wizardStep` 非法 → 回退 `subscribe`；停在 subscribe 但已有订阅 → 自动推进到 `mode`

---

## 7. 异常场景 → 状态落点对照

| 异常（任务书 §五） | 落点 | canContinue |
|---|---|---|
| 订阅链接为空 / 格式错误 | `SubCheck{ok:false, stage, issue}` → subscribe `failed` | true（可跳过） |
| 订阅下载超时 / 解析失败 | 同上，issue 带 elapsedMs | true |
| 订阅无有效节点 | `SubCheck{ok:false, nodes:0}` | true（可跳过） |
| 规则配置缺失 | `EnvCheck.issues` 或 apply 步骤 failed | false |
| TUN 缺管理员权限 | `EnvCheck{admin:false, tunReady:false}` → network `warning` | true（换系统代理） |
| TUN 依赖不可用 | `tunMissing: [...]` 列出缺失项 | true（换系统代理） |
| 系统代理设置失败 | `ApplyResult{ok:false, rolledBack:["系统代理"]}` → `failed{stage:"apply"}` | true（重试） |
| 内核启动失败 | apply 步骤 failed | true（重试） |
| 网络连通性验证失败 | `HealthCheck{ok:false, issues}` → `failed{stage:"verify"}` | true（可 COMPLETE_ANYWAY） |
| 用户中途关闭程序 | 持久化的 `wizardPhase/wizardStep` → 下次 `RESTORE_PREVIOUS` 接上 | — |
| 用户重复点击启动 | 前端 `inFlight` ref + 后端并发锁（`TestWizardApplyRejectsConcurrentApply`） | — |
| 其他代理程序已运行 | `EnvCheck.foreignProxy` 非空 → 默认不覆盖，需 `NET_FORCE` | true |
| 用户在向导期间自行改系统代理 | `waitSystemProxy` 校验实际注册表指向，不符 → failed + 回滚 | true（重试） |

---

## 8. 状态机测试

`frontend/scripts/wizard-model.test.mjs`（24 例，`npm test` 运行）覆盖：

- 初始态 / RESTORE 断点恢复（含崩溃态回退、非法 step 回退）
- NEXT/BACK 门槛（订阅未验证、检查中、apply 中）
- 晚到结果丢弃（`SUB_CHECK_DONE` 在非 checking 时被忽略等）
- CANCEL 的三种 phase 落点
- APPLY/VERIFY 全失败路径（含 `APPLY_ABORT`、`VERIFY_ABORT`、`COMPLETE_ANYWAY` 前置校验）
- SUB_URL 作废旧结论 / SUB_INSECURE 保留结论的差异
- 不可变性（reducer 不修改入参）

Go 侧 16 例（`wizard_test.go`）覆盖持久化、脱敏、并发、迁移、Apply 前置校验。详见 `WIZARD-TEST-REPORT.md`。
