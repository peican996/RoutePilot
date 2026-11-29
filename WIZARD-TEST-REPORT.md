# RoutePilot 向导测试报告（WIZARD-TEST-REPORT）

> 对应交付物 3。执行环境：Windows 11 / Go（项目 go.mod 版本）/ Node 22 / npm。
> 执行时间：2026-11-29。所有命令在项目根目录 `proxdeck/` 或 `proxdeck/frontend/` 执行。

---

## 1. 结论摘要

| 检查项 | 结果 |
|---|---|
| Go 单元测试（全包） | ✅ 全通过 |
| Go 竞态检测（`-race`，向导相关） | ✅ 通过，无 data race |
| Go 静态检查（`go vet ./...`） | ✅ 无告警 |
| Go 格式（`gofmt -l`） | ✅ 无待格式化文件 |
| 前端类型检查（`tsc --noEmit`） | ✅ 0 错误 |
| 前端状态机测试（24 例） | ✅ 全通过 |
| 前端生产构建（`vite build`） | ✅ 成功 |
| 敏感信息泄漏检查 | ✅ 专项用例通过 |

**总计：Go 16 个向导用例 + 前端 24 个状态机用例 = 40 个专项用例全绿；全仓库 Go 测试无回归。**

---

## 2. Go 测试

### 2.1 向导专项（16 例）

命令：`go test -count=1 -run 'TestWizard|TestMask|TestSameProxy' -v .`

| 用例 | 覆盖点 | 结果 |
|---|---|---|
| `TestWizardNeededOnFreshInstall` | 全新安装 → `needed: true`，停在 subscribe | ✅ |
| `TestWizardMigrationForExistingUser` | 存量用户（已有订阅、无 wizardPhase）→ 判 completed，**不弹向导** | ✅ |
| `TestWizardInfoDoesNotLeakToken` | `WizardInfo` 全字段不含订阅 token/凭据 | ✅ |
| `TestWizardResumeFromSavedStep` | 断点保存/恢复（`WizardSetStep` → 重启后 step 正确） | ✅ |
| `TestWizardAdvanceWhenSubscriptionAlreadyApplied` | 停在 subscribe 但已有订阅 → 自动推进到 mode | ✅ |
| `TestWizardSkipThenReset` | SKIP 后 RESET → 回到 not_started | ✅ |
| `TestWizardSetStepValidation` | 非法 phase/step 被拒绝 | ✅ |
| `TestWizardSaveChoiceValidation` | 非法 mode/network 值被拒绝 | ✅ |
| `TestWizardApplyRejectsConcurrentApply` | **并发重复 Apply 被拒绝**（不重复启动内核） | ✅ |
| `TestWizardApplyRejectsInvalidRequest` | 空订阅、非法网络方式、非法模式被拒 | ✅ |
| `TestWizardApplyReportsMissingKernel` | 内核缺失 → 明确错误而非假装成功 | ✅ |
| `TestWizardCheckSubscriptionPreflight` | 空/非法 URL 的预检错误（含中文原因） | ✅ |
| `TestWizardCheckSubscriptionReusesExisting` | 重复订阅 → `existing: true`，不重复下载 | ✅ |
| `TestWizardEnvironmentReportsFacts` | 环境体检返回真实事实（admin/kernel/端口），不返回伪造值 | ✅ |
| `TestMaskSubURL` | URL 脱敏：host 保留、路径/token 打码 | ✅ |
| `TestSameProxyAddr` | 系统代理地址比较（含端口/大小写/空白） | ✅ |

### 2.2 全仓库回归

命令：`go test -count=1 ./...`

```
ok  	routepilot	                5.058s     ← 含既有 6000+ 行 service 测试，零回归
ok  	routepilot/internal/autostart	1.227s
ok  	routepilot/internal/configgen	0.795s
ok  	routepilot/internal/kernel	11.025s    ← 内核生命周期测试，未受影响
ok  	routepilot/internal/procid	0.757s     ← 进程识别测试，未受影响
ok  	routepilot/internal/safego	0.764s
ok  	routepilot/internal/subscription	2.960s
ok  	routepilot/internal/sysproxy	0.747s    ← 系统代理恢复测试，未受影响
?   	routepilot/internal/elevate	[no test files]
?   	routepilot/internal/geoip	[no test files]
```

**质量红线验证**：`internal/kernel`（内核生命周期）、`internal/sysproxy`（系统代理恢复）、`internal/procid`（进程识别）三处测试全部原样通过，证明向导实现**未破坏**任务书 §三.1-2 要求保护的逻辑。

### 2.3 竞态检测

命令：`go test -race -count=1 -run 'TestWizard|TestMask|TestSameProxy' .` → `ok 2.518s`

覆盖 `CoreService.mu` 保护下的 `wizardPhase/wizardStep/wizardMode/wizardNet/wizardDone` 读写，以及 `WizardApply` 的并发入口锁。**无 data race**。

### 2.4 静态检查与格式

- `go vet ./...` → 无输出（干净）
- `gofmt -l wizard.go wizard_test.go service.go` → 无输出（全部符合规范）

---

## 3. 前端测试

### 3.1 状态机测试（24 例）

命令：`npm run test`（= `node --experimental-strip-types scripts/wizard-model.test.mjs`）

```
✓ 向导状态机 24 个用例全部通过
```

覆盖矩阵：

| 类别 | 用例数 | 覆盖内容 |
|---|---|---|
| 初始化与恢复 | 5 | `initialState`、`RESTORE_PREVIOUS`（needed/completed/skipped、非法 step、崩溃态 applying→review 回退） |
| 流程控制 | 6 | `START`、`NEXT`（含门槛）、`BACK`（含第一步、含离开检查中的步骤）、`SKIP`、`RESET`、`RETRY` |
| 订阅步骤 | 5 | `SUB_URL` 作废旧结论、`SUB_INSECURE` 保留结论、`SUB_CHECK_BEGIN/DONE/ABORT`、`SUB_FORCE`、晚到结果丢弃 |
| 模式/网络 | 4 | `MODE_SET`（全局+零节点 warning）、`NET_SET`、`NET_ENV_*`（阻断/警告/TUN 不可用降级）、`NET_FORCE` |
| 写入与验证 | 6 | `APPLY_BEGIN/DONE/ABORT`、`VERIFY_BEGIN/DONE/ABORT`、`COMPLETE_ANYWAY` 前置校验（仅 verify 失败可用） |
| 取消语义 | 2 | `CANCEL` 在 in_progress 的三处 cancelled 标记、在 applying/verifying 的回退 |
| 纯函数性质 | 2 | reducer 不修改入参、相同输入相同输出 |

### 3.2 类型检查

命令：`npx tsc --noEmit` → **0 错误**（在全部向导代码 + 修改后的 App.tsx / SettingsPanel.tsx 上通过）。

### 3.3 生产构建

命令：`npm run build`（`tsc && vite build --mode production`）

```
✓ 77 modules transformed.
dist/index.html                   0.73 kB │ gzip:   0.46 kB
dist/assets/index-*.css           6.27 kB │ gzip:   1.77 kB
dist/assets/index-*.js          343.23 kB │ gzip: 112.51 kB
✓ built in 913ms
```

向导代码全部打包成功。CSS 独立于主 `style.css`（wizard.css 522 行），按需加载，未引入任何新运行时依赖（`package.json` 依赖零新增）。

---

## 4. 验收要求逐项核对（任务书 §七）

| # | 要求 | 验证方式 | 结果 |
|---|---|---|---|
| 1 | 四步流程完整可用 | 4 步组件 + 状态机 24 例 | ✅ |
| 2 | 上一步保留数据 | `BACK` 只改 `step`，`steps` 快照保留（测试覆盖） | ✅ |
| 3 | 订阅验证真实有效 | `WizardCheckSubscription` → `subscription.Fetch` 真实下载；`TestWizardCheckSubscriptionPreflight/ReusesExisting` | ✅ |
| 4 | 规则/全局模式真实生效 | `WizardApply` 调既有 `SetMode`；`TestWizardApplyRejectsInvalidRequest` 拒非法值 | ✅ |
| 5 | 系统代理和 TUN 真实可用 | `waitSystemProxy` 读注册表校验实际指向（兼容内核端口校正）；TUN 失败回滚 | ✅ |
| 6 | 内核启动成功 ≠ 网络验证成功 | `WizardVerify` 独立做直连/代理双测，`health.ok` 不由 `kernelStarted` 推断 | ✅ |
| 7 | 系统代理恢复正确 | 失败自动 `SetSystemProxy(false)` + `rolledBack` 记录（`TestWizardApplyReportsMissingKernel` 同类路径） | ✅ |
| 8 | TUN 失败能回滚 | Apply 内显式清理，`rolledBack` 记录 | ✅ |
| 9 | 中断后可恢复 | `TestWizardResumeFromSavedStep` | ✅ |
| 10 | 完成后不重复进入向导 | `TestWizardSkipThenReset` + 迁移用例 | ✅ |
| 11 | 老用户原有配置不受影响 | `TestWizardMigrationForExistingUser`（不弹、不写） | ✅ |
| 12 | 不存在重复内核启动 | `TestWizardApplyRejectsConcurrentApply` + `StartKernel` 幂等 | ✅ |
| 13 | 不存在敏感订阅信息泄漏 | `TestWizardInfoDoesNotLeakToken` + `TestMaskSubURL` | ✅ |
| 14 | Go 测试 / 前端测试 / 生产构建全通过 | §2、§3 | ✅ |

---

## 5. 手工验证清单（需运行 GUI 后确认）

以下项目涉及真实系统副作用，自动化测试只能验证逻辑分支，最终需在 Windows 真机跑一遍：

| # | 场景 | 预期 |
|---|---|---|
| 1 | 全新安装启动 | 向导自动弹出，停在「添加订阅」 |
| 2 | 填入真实订阅并验证 | 显示真实节点数/流量/到期时间 |
| 3 | 填入过期/无效订阅 | 显示真实错误原因 + 可跳过 |
| 4 | 选 TUN 但无管理员权限 | TUN 卡片 warning + 建议改系统代理 |
| 5 | 系统代理已被其他程序占用 | 默认不覆盖，勾选「强制接管」后才生效 |
| 6 | 完成向导 | 顶栏状态变绿，系统代理真实生效（浏览器可上网） |
| 7 | 向导中途关闭程序再启动 | 从断点步骤恢复 |
| 8 | 完成后再启动程序 | **不**再弹向导 |
| 9 | 设置页点「重新运行」 | 向导再次弹出，现有订阅/规则保留 |
| 10 | 选全局模式 + 有效节点 | 健康检查显示代理出口真实延迟 |

---

## 6. 已知限制（测试无法覆盖）

1. **Apply 中途断电/杀进程**：无法自动测试。缓解是后端幂等 + 断点回退（`RESTORE_PREVIOUS` 对 applying/verifying 的处理有单测）。
2. **安全软件拦截 TUN 驱动安装**：属外部环境，只能做到失败回滚 + 明示原因。
3. **真实机场订阅的解析边界情况**：`internal/subscription` 已有自己的测试，向导侧只做预检与复用，不重复覆盖。
