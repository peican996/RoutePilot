# C7 审计 · Agent 8：测试有效性与历史问题回归

- 审计对象：RoutePilot（Go + Wails v3 Windows 桌面代理客户端，内置 mihomo）
- 仓库：`C:/Users/wpc/WorkBuddy/代理/proxdeck`
- 基线：`3f1ee3e0ca07bc3442d978207327fdc31e3d2d2c`（`docs(audit): C6 六路并行审计报告`），工作区干净
- 性质：**只读**。未修改任何源码/测试/CI，未 `git add`/`commit`。唯一写入为本文件。
- 报告日期：2026-11-29

---

## 1. 基线核对与命令结果（全部实跑）

### 1.1 关键前提：C6 的行号是否已偏移

```
$ git log --oneline -3
3f1ee3e docs(audit): C6 六路并行审计报告（P1×2 / P2×25 / P3×46）
39ca02c gofmt: 对齐测试表字段
b899962 把启动恢复决策抽成纯函数并补矩阵测试
（exit 0）

$ git status --short
（空，exit 0）

$ git diff --stat 39ca02c..HEAD
 audit/FINAL-AUDIT.md         | 291 +++++
 audit/WINDOWS-TEST-MATRIX.md | 144 +++
 audit/agent-1.md ... agent-6.md | 2970 +++++
 8 files changed, 2973 insertions(+)
（exit 0）
```

**结论：`39ca02c..HEAD` 只新增 `audit/*.md`，源码与测试零改动。** 文件行数逐一复核后与 C6 完全一致（`service.go` 6054、`main.go` 513、`manager.go` 770、`watchdog.go` 341、`update.go` 1005、`guard.go` 287、`fetch.go` 509、`gen.go` 457），函数起始行亦逐一对齐。**因此 C6 报告中的行号在本基线全部仍然有效，本轮无需做行号平移**；本报告给的行号是复核后的当前行号，与 C6 一致处不再单独说明。

### 1.2 本轮实跑的命令

| # | 命令 | 结果 | 退出码 | 说明 |
|---|---|---|---|---|
| 1 | `git rev-parse HEAD` / `git status --short` / `git diff --stat 39ca02c..HEAD` | 见上 | 0 | 基线确认 |
| 2 | `grep -rn "^func Test" --include=*_test.go .` | 263 | 0 | Test 函数总数 |
| 3 | `ls *_test.go internal/*/*_test.go \| wc -l` | 53 | 0 | 测试文件数（根 22 + 内部 31） |
| 4 | `grep -rn "t\.Skip" --include=*_test.go .` | 7 处 | 0 | 见 §4 |
| 5 | `grep -rn "^//go:build" --include=*_test.go .` | 11 个文件 | 0 | `windows`×3 / `realkernel`×4 / `repro`×4 |
| 6 | `grep -rn "testing.Short\|t.Parallel()" --include=*_test.go .` | 0 | 1 | 无 Short、无 Parallel |
| 7 | `grep -rn "t\.Fatal\|t\.Fatalf\|t\.Error" --include=*_test.go . \| wc -l` | 874 | 0 | 断言调用点，密度 3.32/Test |
| 8 | `go test -count=1 -tags repro -run 'TestReproT(10\|11\|18)' -v . ./internal/kernel/` | **全部 PASS，但 T10/T18 打印 "FAIL:"** | 0 | 见 §4，关键证据 |
| 9 | `go test -count=1 -tags repro -run 'TestReproT(05\|06\|07\|08\|09)' -v ./internal/kernel/` | 全部 PASS（T09 打印真实错误） | 0 | T05-T09 有判别力 |
| 10 | `go test -count=1 -run 'TestT0[1-4]\|TestT16\|TestT10Proxy\|TestR1\|TestC51\|TestC5Tun' -v .` | 全部 PASS（2.18s） | 0 | 代理事务主测试集 |
| 11 | `go test -count=1 -tags realkernel ./...` | 全部 ok（kernel 13.73s） | 0 | **真实内核测试本地可跑且全绿** |
| 12 | `go test -race -count=1 -tags repro ./internal/kernel/ .` | ok 14.09s / 5.72s | 0 | **race+repro 组合实测无告警** |
| 13 | `grep -rn "testing.Testing()\|isTest" --include=*.go .` | 0 | 1 | 无测试后门 |
| 14 | `grep -rn "_ = " --include=*.go . \| grep -v _test.go \| wc -l` | 73 | 0 | 生产代码吞错点总量 |

未执行（按分工要求）：全量 `go build`/`go vet`/`go test ./...`（主控已跑且全绿）。

---

## 2. C6 问题回归表（RP-001 ~ RP-073，逐条）

> 状态定义：**仍存在** = 复核代码后确认缺陷成立；**部分/需修正** = 缺陷内核成立但 C6 的表述、影响或数字有误；**不成立** = C6 的主论断在代码上不成立。
> 「调整」列只写我建议的等级变化；空 = 维持 C6 等级。

| RP | C6 等级 | 当前状态 | 当前证据（文件:行） | 调整 | 备注 |
|---|---|---|---|---|---|
| RP-001 | P1 | **仍存在** | `service.go:1689`（Enable 写 HKCU）→ `1707`（persistProxyState）；`1948-1979`（WinHTTP 先 netsh 后 app-state）；启动侧 `1295-1306`、`2112-2119` 均因 `!Saved` 返回 | — | C6 漏看一处兜底：`1672-1680` 若「备份缺失且注册表仍指向本端口」会主动 `Disable()` 并提示重开。但 (a) 要求用户手动点一次开关、(b) 端口漂移后 `1677` 的 `EqualFold(bk.Server, addr)` 不成立 → 会把死端口当成用户原配置保存。结论不变，影响路径更具体。 |
| RP-002 | P1 | **仍存在** | `update.go:43-46`（镜像也做 JSON 入口）；`450-459`（白名单含 `gh-proxy.com`）；`487-493`；`617-620`（摘要比对）；`service.go:3457`（`info.URL`/`info.Digest` 同源传入） | — | 我复核认为 C6 删掉「任意主机/本机 SSRF」子论断**是对的**（未证实且请求源是镜像）。但**利用不需要任意主机**：攻击者只要有自己的 GitHub 仓库，`https://gh-proxy.com/https://github.com/<attacker>/releases/download/...` 必然被转发。故核心论断成立，修复建议 (c)（拒绝嵌套 URL）仍是必需的纵深防御。 |
| RP-003 | P2 | **仍存在** | `2361-2429`：`2366` 先 `tunChanging=false`；`2389/2395/2401` 的 `applyProxySnapshot` 均在 `proxyMu` 之外 | — | 与 `SetSystemProxy`（2387，自身持锁）混用，失败分支一半在锁内一半在锁外，确认结构性不对称。 |
| RP-004 | P2 | **仍存在** | `2240-2241`（锁外读 `proxyOn/backup`）→ `2252` 才进 `withProxyTx`；`2257-2260` 不复核，`2277` 据此决定是否恢复接管 | 可议 P3 | 需要 `setTUN` 与 `SetSystemProxy(true)` 精确交错；后果是「关 TUN 后多出一个用户没设过的代理」，非断网。等级可保留 P2（配置被静默篡改），也可降 P3。 |
| RP-005 | P2 | **仍存在** | `1899-1901` 删备份失败即 return，`1904-1907` 的 `proxyOn=false` 永不执行；`1669-1670` 又用 `bk.Pending` 拒绝再开启 | — | 用户看到开关「开着」但注册表已还原；再点开被拒、再点关仍失败 → 死锁在 UI 层。C6 描述准确。 |
| RP-006 | P2 | **仍存在** | `1948-1979`（4 处错误全部 `s.dbg`）；`1988-2011` 还原失败只返回 error 给 3 个调用点；`642-650` 仅在 Boot 失败时 `appendBootErr` | — | 补强证据：`winHTTPPending`/`winHTTPBackup` 在**全部测试中零断言**（见 A8-01/A8-03），因此「失败后无重试依据」无人守。 |
| RP-007 | P2 | **仍存在** | `mgr.OnExit`（`2940-2951`）只做 `wd.ReportExit`，不还原代理；还原只在 `OnExhausted`（`2915-2932`）与 `Shutdown`（`1348-1357`） | — | 退避 2s→60s、MaxRestarts=5（`2892-2899`，`watchdog.go:326-341`）确认；2~2.5 分钟量级成立。 |
| RP-008 | P2 | **仍存在** | `watchdog.go:147-176`（`restarting=true` 后放锁调 `restart()`，无撤销点）；`service.go:1521-1553`（`restartKernel` 只看 Quitting/ShuttingDown） | — | 与 C6 一致；`Pause` 只能 `stopTimer`（`228-237`），对已进入 `restart()` 的回调无效。 |
| RP-009 | P2 | **仍存在** | `service.go:710-720`：Boot 任一失败 `failBoot`+return，4 个后台任务只在成功路径末尾安装 | — | `failBoot`（`1270-1280`）只补做代理/WinHTTP 还原，不建 watchdog。 |
| RP-010 | P2 | **仍存在** | `manager.go:430`（`safego.Go(..., nil)`）；`571-597`（`close(r.exited)`/`close(r.done)`/`m.run=nil` 均非 defer）；`safego.go:43-51`（nil reporter 直接 return） | — | 机制确定、触发概率低，P2 合理。 |
| RP-011 | P2 | **仍存在** | `5388-5444`：`saveAppStateErr` 只在 `s.mu.RLock` 内拷字段，`Marshal`+`appStateWriter` 在锁外，**无 stateSaveMu**；`5378-5382` 失败只 `dbg` | — | 8 处调用方共用同一整文件覆盖；确认存在丢更新窗口。 |
| RP-012 | P2 | **仍存在** | `ImportConfig`（`2760-2812`）整体替换 `s.subs`，不动 `activeIdx`/`subURL`；`loadSavedSubscription`（`4492-4509`）缺文件时回退 `subscription.yaml` 再 `writeSubscriptionFiles` 写回新 URL 名下 | — | 「界面按 activeIdx 显示 B、内核内容来自 A」链路成立。 |
| RP-013 | P2 | **仍存在** | `Boot:710-713` 失败即 `failBoot` return，无 `.bak`/内置自愈；`update.go:923-939` 的 `backupPath` 只写不读（`RollbackBinary` 只在 `UpdateCore` 内被调用） | — | 需真机确认「PE 合法但起不来」的内核行为（W-29）。 |
| RP-014 | P2 | **仍存在** | `3483-3506`：任何 `RestartKernel()` error 都 `RollbackBinary()`；`1546-1549` 的 `configgen.Write` 失败、`1525-1527` 的 quitting 都会走到这里 | — | 确认「与内核无关的错误也被判为升级失败」。 |
| RP-015 | P2 | **仍存在** | `gen.go:156-174`（黑名单**11** 项，agent-3 写 12 属笔误）；`298-306` 合并保留订阅自带 `rule-providers`；`proxy-providers`/`geox-url` 全文无处理 | — | 需靶机确认内核是否真发请求（W-49）；透传事实确定。 |
| RP-016 | P2 | **仍存在（机制）** | `fetch.go:367-377`（`yaml.Unmarshal` 无深度限制）；`gen.go:131-148`（`deepCopy` 递归无限深）；`fetch.go:273-292`（无 recover） | — | 8MiB 内是否必触发 `goroutine stack exceeds` 仍需子进程实测，C6 已如实标注。 |
| RP-017 | P2 | **仍存在** | `package.py:44-54`、`build.ps1:64`、`.github/workflows/ci.yml:67`、`release.yml:58`（调 package.py）四处均无 `-tags production` | — | `build/windows/Taskfile.yml:60` 有该标签，但发版链路不走它 → 与 C6 结论一致。 |
| RP-018 | P2 | **仍存在** | `frontend/bindings/routepilot/coreservice.js:29/45/264/557` 导出 `Attach/Boot/MarkQuitting/Shutdown` | — | `grep -c "^func (s \*CoreService) [A-Z]"` = 77，恰好这些方法都是 public。 |
| RP-019 | P2 | **仍存在** | `fetch.go:170`（`%w` 包 `*url.Error`，含完整 URL）→ `service.go:4556`（写入 `subInfo.Error`）→ `App.tsx:440`（`setErr`）→ `App.tsx:1159`（横幅）；`service.go:5529`（`dbg` 打完整 URL）；`dbg` 建文件用 `0o644`（`5365`） | — | 四处链路全部复核。 |
| RP-020 | P2 | **仍存在** | `SwitchSubscription`（`4205-4251`）无 `idx==activeIdx` 短路，结尾 `4248-4250` 无条件 `RestartKernel()` | — | 与 C6 一致。 |
| RP-021 | P2 | **仍存在** | `SelectNode`（`4768-4780`）无锁、无「末次赢」；`rememberSelection`（`4783-4794`）成功后无条件落盘；`App.tsx:691-720` 的 `onSetProc` 不接 `busy` | — | 需真机/GUI 验证实际表现（W-33）。 |
| RP-022 | P2 | **仍存在** | `frontend/src/components/SettingsPanel.tsx:424` `key={r.domain}`；后端去重键是 `ruleType\|domain`（`normalizeSiteRuleList:5089`、`SetSiteRuleWithType` 的匹配条件 `Type==rt && domain`），因此同域名 exact+suffix **按设计**可并存 | — | 前端 key 只用 `domain` → 两条规则只有一个 React 节点，确认冲突。 |
| RP-023 | P2 | **仍存在** | `service.go:702`（Boot）、`4247`（SwitchSubscription）、`4633`（applySubscriptionExpect 路径）三处 `_ = s.writeProcRulesYAML()` | — | 三处全部命中。 |
| RP-024 | P2 | **仍存在** | `.golangci.yml` 启用 errcheck/staticcheck/unused 等；`ci.yml` 全文无 golangci 步骤 | — | 生产代码 `_ =` 共 73 行，与该配置形成「有检查器但从不跑」的错觉。 |
| RP-025 | P2 | **仍存在（配置事实）** | `ci.yml:60`（repro 无 race）、`101-102`（race 无 repro） | **建议 P3** | 我实测 `go test -race -tags repro ./internal/kernel/ .` 全绿（14.09s/5.72s）→ 当前**无已知失败**，这是「防线缺口」而非「已知风险」。修复仍建议做（一行）。 |
| RP-026 | P2 | **仍存在** | `Boot`（`608-721`）在全部测试中零出现（`grep "\.Boot()"` 仅 `main.go:180`）；`startupRestorePlan` 只在 `service.go:1199` 被调用，测试仅覆盖纯函数（`startup_restore_plan_test.go:7-61`） | — | `afterStart` 有代际测试（`service_generation_test.go:58`），但**没有**「按 plan 真的写注册表」的断言。 |
| RP-027 | P2 | **仍存在** | `update.go:464-477`（白名单）、`584-586`（缺摘要拒绝）、`608-611`（大小不符）、`617-620`（摘要不符）；测试侧 `grep "摘要不匹配\|大小不符\|validateDownloadURL"` = **0 命中** | — | 仅 `upgrade_test.go:149 TestDownloadRejectsMissingDigest` 覆盖了「缺摘要」。三条核心分支零测试，确认。 |
| RP-028 | P3 | **仍存在** | `sysproxy_windows.go:268-275`（`exec.Command`，无 Context/超时），在 `proxyMu` 内被调用（`1718`→`1970`→`269`） | — | 需真机验证 netsh 是否会挂起（W-10）。 |
| RP-029 | P3 | **仍存在** | `service.go:1691/1697/1704/1708` 四处 `_ = s.applyProxySnapshot(bk)` | — | 回滚失败无日志、无 Pending 保留，确认。 |
| RP-030 | P3 | **仍存在** | `sysproxy_windows.go:157-167`（`SetOverride` 无「空=删除」语义，对比 `SetServer:111-114`）；`service.go:1915-1925`（`cur==""` 直接判为我方） | — | 空值 / 不存在无法区分，确认。 |
| RP-031 | P3 | **部分/需修正（主论断不成立）** | `2266` 快照落盘 → `2282` `Disable()` → `2300-2318` `afterDisable` 落盘；启动侧 `2663`（`!prev.Saved \|\| tunOn` 才跳过）、`2576-2579`（无 after 则拒绝并清快照） | — | **复核结论：启动时是有校验的**（缺 `afterDisable` 就拒绝还原），且「启动后 TUN+系统代理双接管」**不可达**——`tunOn=true` 只在 `2436` 之后写入，那时注册表已被 `Disable`；窗口 a（Disable 前崩溃）里注册表若仍是我方端口，`reconcileProxyLocked:2148-2151` 会重新认领，不会双接管。真实残余只有一条：**无判定依据时 `clearTunSnapshot` 会永久丢弃用户原始代理配置**（`2565/2577`），且被 `c5_1_proxy_test.go:306-308` 固化为期望。建议按此改写条目。 |
| RP-032 | P3 | **仍存在** | `main.go:380-389`（`menu.AddCheckbox("系统代理", svc.ProxyEnabled())` 只在初始化取一次）；`391-400` 的 TUN 分支也不刷新 proxyItem | — | 确认。 |
| RP-033 | P3 | **部分/需修正** | `watchdog.go:310`（`time.AfterFunc(delay, func(){ w.fire(seq) })` 无 recover）；`147-215`（`fire` 无 `defer recover`）；`174-176`（`restarting=false` 是普通语句，非 defer） | — | 「restart() panic 终止进程」成立。但同条又说「panic 后 `restarting` 永真会吞掉后续恢复」——**进程已被 panic 带走，该后果不成立**（Go 中 `defer w.mu.Unlock()` 会执行，`restarting=false` 不会，但进程已死）。两句自相矛盾，应删后者。 |
| RP-034 | P3 | **仍存在** | `manager.go:585-591`（`intentional \|\| err == nil` → `StateStopped`）；`600`（`err != nil` 才回调） | — | 确认。 |
| RP-035 | P3 | **仍存在** | `manager.go:620-623`（`(Stopped\|\|Failed) && run==nil` 直接 return） | — | 状态与 `lastErr` 都不动，确认。 |
| RP-036 | P3 | **仍存在** | `manager.go:640-649`（超时置 `Failed`，保留 `run`）→ `585-587`（`intentional` → `Stopped`、`lastErr=""`） | — | 先 Failed 后 Stopped 的覆盖路径成立。 |
| RP-037 | P3 | **仍存在** | `manager.go:540-556`（`cleaned=false` 保留 `m.run`）→ `360-363`（`run != nil` → `ErrAlreadyRunning`） | — | 确认。 |
| RP-038 | P3 | **仍存在（需真机）** | `service.go:679-681`（三个端口只在 Boot 选一次）；`manager.go:732-743`（`checkAddrFree` 建连失败即放行） | — | mihomo 端口冲突时退出还是顺延仍未验证（W-18）。 |
| RP-039 | P3 | **仍存在** | `3464-3483`（`StopKernel`→`InstallCore`→`RestartKernel` 三次独立 `lifeMu`）；`3521-3530`（ResetCore 同理） | — | 确认。 |
| RP-040 | P3 | **仍存在** | `service.go:2940`（`mgr.OnExit = ...` 不持锁写）；`manager.go:593`（`cb := m.OnExit` 持 `m.mu` 读） | — | 确认（窄窗口）。 |
| RP-041 | P3 | **仍存在（风险接受）** | `guard.go:101-103`（允许 `http`）；`4275` `SetSubInsecure` + 前端存在对应开关 → 「显式接受」的语义确有 UI 承载 | — | C6 降 P3 合理。 |
| RP-042 | P3 | **仍存在** | `guard.go:64-78`（13 段 CIDR），缺 `2002::/16`、`2001::/32`、`::/96` | — | `checkPublicIP:135-140` 的 `IsGlobalUnicast()` 对 `::7f00:1` 返回 true，放行成立。 |
| RP-043 | P3 | **仍存在** | `fetch.go:357-361`（`Atoi` 无 clamp）；`service.go:5518`（`time.Duration(m.UpdateHrs)*time.Hour` 溢出）；ticker 10 分钟（`5493`） | — | 溢出为负 → `time.Since < 负值` 恒 false → 每 10 分钟全量重拉，确认。 |
| RP-044 | P3 | **仍存在** | `writeSubscriptionFiles`（`4089-4105`）两次 `writeFileAtomic` 无整体事务 | — | 确认。 |
| RP-045 | P3 | **仍存在** | `guard.go:96-125` 只校验 scheme/host；`:188-207` 端口透传 | — | 确认。 |
| RP-046 | P3 | **仍存在** | `3521-3523`（`_ = s.StopKernel()`；先清标记 `ClearCustomMark` 再 `os.Remove`） | — | 顺序与 C6 描述一致。 |
| RP-047 | P3 | **仍存在** | `4107-4121`（损坏 → `reportConfigProblem` 改名 `.corrupt-*` 后 return，内存为空）→ `4167-4179`（`saveSubs` 直接覆盖） | — | 无 `subsReadonly` 闸门，确认。 |
| RP-048 | P3 | **仍存在** | `3809-3821`（解析失败 `return`，无日志无 `.bak`）→ `3824-3831`（60s 后覆盖） | — | 确认。 |
| RP-049 | P3 | **仍存在** | `568-580`（只按 `Size()` 判断；写失败 `_ =`） | — | 与 `EnsureAux` 的哈希判断（`manager.go:329-336`）确实不一致。 |
| RP-050 | P3 | **仍存在** | `manager.go:326-340`（`os.WriteFile` 非原子写 `wintun.dll`，失败只进 `m.Logs`） | — | 确认。 |
| RP-051 | P3 | **仍存在** | `atomicWriteFile`（`2041-2076`）有 `f.Sync()` 但无父目录 fsync；`installBinary`（`update.go:659-689`）同样 | — | Windows 上目录 fsync 语义本就缺失，属「理论残余」，P3 合理。 |
| RP-052 | P3 | **仍存在** | `3407`（`UpdateCore` 无 `coreUpdateMu`，仅前端 disabled） | — | 确认。 |
| RP-053 | P3 | **仍存在** | `migrateDataDir`（`478-483`）直接用 `os.UserConfigDir()`，绕过 `dataDir()`/override | — | 确认。 |
| RP-054 | P3 | **仍存在** | `frontend/package.json:15`（`"lint": "tsc --noEmit"`，全文无 eslint 依赖） | — | 确认。 |
| RP-055 | P3 | **仍存在** | `App.tsx:950`（`onImportConfig` 无 `window.confirm`，对比 `476/740/889/918` 处都有）；后端 `ImportConfig`（`2760`）无大小上限 | — | 确认。 |
| RP-056 | P3 | **仍存在** | `App.tsx:691-720`（`onSetProc` 只用 `procGuardRef` 乐观锁 4s，不 `setBusy`） | — | 确认。 |
| RP-057 | P3 | **仍存在** | `service.go:3331-3351`（`QuickSelectNode` 不调 `rememberSelection`）；对比 `SelectNode:4778` | — | 确认。 |
| RP-058 | P3 | **仍存在** | `App.tsx:791`、`834`（`setInterval(load, 60_000)` 不随隐藏降频）；`166`/`366`（`targetLocs` 只增不删，无上限） | — | 确认（帧率类需真机）。 |
| RP-059 | P3 | **仍存在** | `3063-3070`（`mb*1024*1024` 可溢出，`mb<0` 才 clamp）；`5448-5452`（`SaveWindowBounds` 无范围校验） | — | 确认。 |
| RP-060 | P3 | **仍存在** | `ExportConfig`（`2730-2757`）把 `s.subs`（含 URL/token）原样序列化 | — | 确认。 |
| RP-061 | P3 | **仍存在** | `frontend/index.html:10`（`style.css?v=1.1.3`）vs `package.json` version 1.6.0 | — | 需真机验证 WebView2 缓存行为。 |
| RP-062 | P3 | **部分/需修正（数字错误）** | `frontend/bindings/routepilot/coreservice.js`：`export function` 实际 **76** 个；Go 导出方法 **77** 个；差集仅 `IsShuttingDown` | — | 缺 `IsShuttingDown` 的结论正确；C6 写「JS 79 函数」有误（应为 76）。按 76 计算，说明 binding 文件比 Go 少 1 个方法且无多余方法。 |
| RP-063 | P3 | **仍存在** | `App.tsx:144`（`testingNode: string \| null` 单值）+ `989`（`if (testingNode) return`）：只能同时测一个节点；`5942-5944` 文案「改完即刻生效」 | — | 确认。 |
| RP-064 | P3 | **仍存在** | `main.go:100-141`（互斥体+端口），`grep` 无任何测试引用 | — | 确认零测试。 |
| RP-065 | P3 | **仍存在** | `c3_persist_test.go:12`（`NewCoreService()`，无 `setDataDirOverride`）；`procgen.go:77` `os.MkdirAll(procGenDir())` 会建真实目录 | — | 因为 `writeFileAtomic` 被注入必失败，实际只留空目录（`procgen.go:104`），与 C6 一致。 |
| RP-066 | P3 | **仍存在（结构性）** | `service.go` 6054 行、77 个导出方法；`grep -c "sync\.\(Mutex\|RWMutex\)" service.go` = 15 处声明（agent-6 计为 13 把锁，口径差异不影响结论） | — | 结构性判断，无法"证伪"。 |
| RP-067 | P3 | **仍存在** | `repro_persist_test.go:17-44`（T10）、`48-103`（T11）、`internal/kernel/repro_concurrency_test.go:161-190`（T18） | — | **已实跑证实**：T10/T18 打印 `FAIL:` 却 `--- PASS`；T11 自己当写入方。见 §4。 |
| RP-068 | P3 | **仍存在（结构性）** | 两套原子写（`service.go:2041`、`update.go` 内 `atomicWriteBytes`）；两套 fake kernel（`lifecycle_test.go` 的 `ROUTEPILOT_FAKE_KERNEL` 与 `repro_concurrency_test.go:15` 的 `NEXUSLINK_FAKE_KERNEL`）；`proxyStillOurs`(1915) 与 `tunRestoreUserChanged`(2617) 空串处理不同 | — | 两套 fake kernel 用不同环境变量，是真实的重复实现风险点。 |
| RP-069 | P3 | **仍存在** | `go list`：`internal/elevate`、`internal/geoip` 各 0 个 `_test.go`；`internal/kernel/api.go` 仅被 `TestStaleAfterStartCannotReadNewInstance`（`service_generation_test.go:74`）间接跑到 `/version`、`/configs` | — | 确认。 |
| RP-070 | P3 | **仍存在** | `3471`（`_ = s.RestartKernel()`）、`3521`（`_ = s.StopKernel()`）、`3523`（`_ = os.Remove(...)`） | — | 确认。 |
| RP-071 | P3 | **仍存在** | `App.tsx:207`（`console.warn("[routepilot]", e)`） | — | 与 RP-017 组合成立。 |
| RP-072 | P3 | **仍存在** | 测试中 `time.Sleep` 共 **31** 处；`lifecycle_test.go:60-71`（`freeAddr` 先 Close 再 Start，TOCTOU）；`449-474`（先 `Sleep(150ms)` 再 listen，靠时序）；`watchdog_r1_test.go:143/172/214/274` 同类 | — | 无 `t.Parallel`（`grep` = 0），故不是「并行污染」，而是「负载下时序漂移」风险。 |
| RP-073 | P3 | **仍存在** | `release.yml` 全文无 `go test`/`go vet`/`signtool`；`ci.yml` 无 `realkernel` 作业 | — | **补强证据**：`assets/mihomo.exe` 本地存在，`go test -tags realkernel ./...` 13.73s 全绿 → 4 个集成测试「能跑、很快、却从不跑」。建议提升关注度（见 §5 A8-07）。 |

**统计：73 条中 69 条维持「仍存在」，3 条需修正表述（RP-031 / RP-033 / RP-062），1 条建议降级（RP-025）。完全误报 0 条。**

---

## 3. 测试有效性抽检（15 个）

方法：只读断言，**不修改任何代码**。判断标准是「把被测实现改成明显错误的版本，这个测试会不会红」。

| # | 测试 | 位置 | 会红？ | 依据（断言行） | 结论/缺口 |
|---|---|---|---|---|---|
| 1 | `TestT01CrashRecoveryRestoresOriginal` | `c1_proxy_test.go:163` | **会红** | `182-190` 逐字段断言 server/enabled/override/pac；`191` 备份必须删除；`194` 意图必须清除；`197` bootErr 为空 | 四字段 + 清理 + 意图全覆盖，质量高。 |
| 2 | `TestT02RestoreFailureKeepsBackupAndRetries` | `c1_proxy_test.go:231` | **会红** | `258` 磁盘 `Pending=true`；`261` 内存 `Saved&&Pending`；`273` 重试后四字段全等；`276` `proxyOn=false` | 强。注意：**没有**断言「删除备份失败时 `proxyOn` 应为 false」（RP-005 就落在这一格，见 #5）。 |
| 3 | `TestT03TUNEnableFailureRollsBackSystemProxy` | `c1_proxy_test.go:281` | **会红** | `301-322`：`tunOn=false`、`proxyOn=true`、注册表回到我方地址、`override=="ours"`、`pac==""`、备份重建为用户原址 | 五处断言，能抓住「回滚少写一个字段」。 |
| 4 | `TestR1RestoreWriteFailuresKeepBackup` | `c1_1_r1_proxy_test.go:37` | **会红** | 四个子用例分别注入 `SetServer/SetOverride/SetAutoConfigURL/ClearAutoConfigURL` 失败（`44-47`）；`67-68` 必须报错；`71-79` 磁盘与内存双 Pending | **这是「恢复少写字段」的最佳守卫**：若 `applyProxySnapshot` 漏写某字段，对应注入点不会被触发 → `err==nil` → 红。 |
| 5 | `TestR1RemoveFailureKeepsMemoryBackup` | `c1_1_r1_proxy_test.go:117` | 会红（但**断言不全**） | `132` 错误文案；`135` 磁盘保留；`141` 内存保留；`144` 注册表已还原 | **明确放过了 RP-005**：完全没断言 `svc.proxyOn`，也没断言「再次开启应被拒」。这条测试把「备份保留」守住了，同时把「内存状态不一致」变成了可接受行为。 |
| 6 | `TestR1BootRetriesPendingRestore` | `c1_1_r1_proxy_test.go:150` | **会红** | `177` 备份删除；`180` 三字段还原；`186` 意图清除 | 强；模拟「重启」用同一目录新建实例（`173`），贴近真实。 |
| 7 | `TestR1StopKernelWaitsForProxyTx` | `c1_1_r1_proxy_test.go:269` | **会红** | `292-296` 断言代理事务未完成前 `StopKernel` 不得返回；`305-313` 最终必须还原且 `proxyOn=false` | 用 `enableHook` 做确定性 barrier（`277-282`），不是 sleep。无 mock 替换被测逻辑（只替换注册表 I/O）。 |
| 8 | `TestR1GenerationInvalidatedWhileWaitingForProxyLock` | `c1_1_r1_proxy_test.go:510` | **会红** | `526` 必须 `errProxyStale`；`532` `enableCalls==0` | 精确覆盖「拿到锁后二次校验」。 |
| 9 | `TestC5TunSnapshotPersistedBeforeDisable` | `c5_tun_proxy_test.go:71` | **会红** | `76-79` 在 `Disable` 的 hook 内**读盘**，断言此刻 `TunPrevRegistry != nil`；`88` 三字段；`95` 前后两份快照；`98` afterDisable 记录已关闭 | **这是本轮质量最高的一条**：把「顺序」变成可观测事实（在 hook 里读盘），顺序反过来必红。 |
| 10 | `TestC51PendingRetryPreservesUserNewProxy` | `c5_1_proxy_test.go:48` | **会红** | 四个字段各一子用例；`125` Pending+txn 落盘；`139` 用户新值必须保留；`146` 快照清理；`150` 未改字段不能被写回旧值 | 强。子用例覆盖 ProxyEnable/Server/Override/PAC 四种「第三种值」。 |
| 11 | `TestC51ReTakeoverPreservesOriginalFourFields` | `c5_1_proxy_test.go:163` | **会红** | `187` 注册表回到我方端口；`195-197` 新备份四字段必须等于用户原始值（尤其 `Enabled` 不能是 false）；`204-206` 关闭后还原到最初配置 | 直接守住 C5.1 P1-2。 |
| 12 | `TestCorruptConfigIsPreservedAndReported` | `c4_config_test.go:11` | **会红** | 7 种损坏各一子用例；`89` 原文件必须被移走；`93-98` 备份数量与内容逐字节一致；`103` bootErr 必须含文件名 | 若 `readConfigJSON` 把损坏当空 → `89` 红。 |
| 13 | `TestProcGenManifestFailureKeepsPrevious` | `c4_procgen_test.go:58` | **会红** | `74-76` 必须报错；`79-85` 旧版本仍可解析（内容必须是 v1 的 `direct`） | 用 `procPublishHook` 精确卡在 manifest 之前，能抓住「先切 current 再写文件」。 |
| 14 | `TestReproT10SubsTruncatedIsOverwritten` | `repro_persist_test.go:17` | **不会红** | `40-42` 只断言「新文件里不含 SECRET」 | **实跑：`PASS` + 打印 `FAIL: …原订阅不可恢复`**。修复前后都会写空文件 → 恒绿。且断言的前提已过时（`reportConfigProblem` 会把原文件改名 `.corrupt-*` 保留）。 |
| 15 | `TestReproT18ReplaceLeavesNoKernel` | `internal/kernel/repro_concurrency_test.go:161` | **不会红** | `181-189` 全是对 `os.Remove`/`os.Rename` 的**标准库**行为断言；`184` 环境允许时 `t.Skip` | **实跑：`PASS` + 打印 `FAIL:`**。不触碰任何产品代码，`installBinary`（`update.go:641-712`）改坏了它也不会红。 |

补充（第 16 个，供参照，不计入 15）：`TestReproT17RedirectToLoopback`（`internal/subscription/repro_t17_test.go:15`）是**真回归测试**——`28` 必须报错、`31` 必须是 `ErrBlockedAddress`。同一个 `repro` 标签下，T17 有判别力、T10/T18 没有，说明问题不在「标签」而在「用例写法」。

### 3.1 汇总

- **会红 13 / 15**，**不会红 2 / 15**（T10、T18），两者都在 `//go:build repro` 下。
- 「只验证 mock 被调用」的测试：**未发现**。`fakeRegistry` 只替换注册表 I/O（`c1_proxy_test.go:47-131`），事务顺序、归属判定、落盘逻辑全部走真实代码。
- 断言过弱（`err==nil` 即通过）的测试：**未发现纯 `err==nil` 用例**；最弱的是 #5（漏断言 `proxyOn`）与 `TestRunWithoutReporterStillRecovers`（`internal/safego/safego_test.go:81`，唯一断言是「进程没崩」）。
- 只 `t.Log` 不断言：**2 处**，即 T10（`repro_persist_test.go:43`）与 T18（`repro_concurrency_test.go:189`）——它们把 `t.Logf("FAIL: …")` 当结论，测试本身仍 PASS。
- 为了通过测试而弱化实现：**未发现**。全仓 `grep testing.Testing()|isTest` 零命中；未发现「仅测试可见的宽松分支」。

---

## 4. `//go:build repro` 测试逐个判定（10 个 Test）

| 文件:行 | 测试 | 到底在测什么 | 有判别力？ | 实跑结果 | 建议 |
|---|---|---|---|---|---|
| `internal/kernel/repro_concurrency_test.go:48` | T05 并发 Start | 10 goroutine `Start`，`success>1` 即失败，并要求最终有 1 个在跑 | **是**（去掉 `opMu` 必红） | PASS（0.81s） | 保留；建议标注「防回归」而非「复现」 |
| `:77` | T06 Start∥Stop | 并发后收尾 `Stop`，断言 `!IsRunning()` | 弱（只测「Stop 有效」） | PASS | 保留，价值低 |
| `:97` | T07 并发 Restart | 5 并发 `Restart`，全部无错且最终 running | 中（串行化退化会红） | PASS | 保留 |
| `:130` | T08 主动 Stop 不误报崩溃 | `OnExit` 计数必须为 0 | 是（`intentional` 逻辑退化会红） | PASS | 保留（依赖 `Sleep(300ms)`，见 RP-072） |
| `:150` | T09 Job 分配失败上报 | `newJobObject().assign(0x7FFFFFF0)` 必须返回 error | 是（恢复「静默返回」必红） | PASS，日志含真实 `OpenProcess` 错误 | 保留；建议补一条「`Start` 因 Job 失败而中止」（`manager.go:406-412` 目前无直接断言） |
| `:161` | T18 内核替换中断 | **什么都没测**：`os.Remove`/`os.Rename` 的标准库行为 | **否** | PASS 且打印 `FAIL:` | **改写或删除**（应改为驱动 `installBinary` + 注入 rename 失败） |
| `repro_persist_test.go:17` | T10 订阅截断 | 断言「保存后不含 SECRET」 | **否**（修复前后都为空文件） | PASS 且打印 `FAIL:` | **改写**：断言 `.corrupt-*` 存在 + `saveSubs` 不得覆盖 + 数据可从备份恢复 |
| `repro_persist_test.go:48` | T11 并发写订阅 | 自己用 `os.WriteFile` 写 `subscription.yaml`，再断言自己写得完整 | **否**（不触产品写入路径） | PASS | **删除**；真正要守的是 `applySubscriptionExpect` 的 `subsMu`（已由 `c4_subscription_test.go:43` 覆盖） |
| `repro_t12_test.go:14` | T12 同名 EXE 按路径区分 | `buildProcessTargetPlan` 必须产出 2 条 `PROCESS-PATH` 且进最终配置 | **是** | PASS（默认 `./...` 不跑，`-tags repro` 跑） | 保留；建议从 `repro` 标签移出（这是纯函数，无需标签） |
| `internal/subscription/repro_t17_test.go:15` | T17 重定向到本机 | 首跳即 `127.0.0.1`，必须 `ErrBlockedAddress` | **是** | PASS | 保留；同样建议移出 `repro` 标签 |

**结论**：`repro` 标签下 **10 个 Test 里 3 个无判别力（T10/T11/T18）**，与 C6 的 RP-067 判定一致，我已独立复现。剩余 7 个是有价值的回归测试，**不应因为标签名叫 repro 就整体视为空转**——C6 的措辞（「repro 系列测试空转」）容易让人误删全部，建议在第二阶段明确区分。

---

## 5. 问题清单（仅测试体系 / CI，不重复 C6）

### A8-01（P2）WinHTTP 与「接管失败回滚」两条分支只有脚手架、没有断言

- 文件：`c1_proxy_test.go:18-19`（`failEnable`/`failDisable`）、`:44`（`winHTTPCalls`）、`:126-129`（`EnableWinHTTP` 计数）
- 事实：`failEnable`、`failDisable` 在**全仓测试中从未被置为 true**；`winHTTPCalls` 只自增、**从未被读取**。`grep -rn "winHTTP" --include=*_test.go` 只有这两处，且 `internal/sysproxy/sysproxy_windows_test.go:173` 只测常量一致性。
- 影响：`setSystemProxyLocked` 的 `1691/1697/1704`（Enable/PAC/代际失败回滚）与 `takeOverWinHTTP` 全部 4 个错误分支**没有一条断言**。给读代码的人「有注入点 = 已覆盖」的错觉，直接支撑了 RP-006/RP-029 长期不被发现。
- 建议：补齐「`Enable` 失败 → 注册表回滚到原值且不落 proxy.json」「`appStateWriter` 失败 → `EnableWinHTTP` 不得被调用」两条用例（后者需要给 `takeOverWinHTTP` 返回值，属 RP-006 的修复项）。
- 置信度：高（`grep` 事实）。
- 等级理由：关键断网路径（WinHTTP 是机器级）零有效断言，属「测试体系失效」，但实现本身正确 → P2。

### A8-02（P2）`app-state` 的字段级往返零覆盖，漏写字段不会被任何测试发现

- 文件：`service.go:5404-5435`（`saveAppStateErr` 组装 20+ 字段）；`5283`（`loadAppState`）
- 事实：`grep -rn "WinHTTPBackup\|WinHTTPPending" --include=*_test.go` = **0 命中**。只有 `TunPrevRegistry`/`TunAfterDisable`/`TunRestoreTxn` 被 `c5_1_proxy_test.go:125/146` 与 `c5_tun_proxy_test.go:95` 间接断言过。
- 影响：`saveAppStateErr` 是「重启后能不能上网」的唯一载体。若有人在此结构体里漏写 `WinHTTPPending` 或新增字段忘了 `loadAppState` 对应项，**全套 263 个测试仍然全绿**——与 RP-011 的「丢更新」叠加后完全不可观测。
- 建议：一条表驱动 round-trip 测试（构造全字段非零的 `appState` → `saveAppStateErr` → `loadAppState` → 逐字段比对），约 30 行即可，且能顺带守住未来新增字段。
- 置信度：高。
- 等级理由：这是「测试无法证明修复」的典型（C6 的 RP-011 修复若只改实现不加此测试，等于没守）。

### A8-03（P3）按「第 N 次写盘」注入故障，实现微调即失准

- 文件：`c5_1_proxy_test.go:218-226`、`249-257`（`if atomic.AddInt32(&calls,1) == 2 { return os.ErrPermission }`，注释写「第 2 次是 afterDisable」）
- 事实：注入点靠**调用序号**定位，而 `saveAppStateErr` 在 `setTUN` 前置段至少有 2 次调用（`2266`、`2304`）。若未来在 `2266` 之前新增一次落盘（例如记录意图），序号整体挪位，注入会打到错误的位置：测试要么因为别的原因仍然通过（假绿），要么以不相关的原因失败（假红）。
- 影响：`TestC51AfterDisablePersistFailureRollsBack` / `...AndRollbackFailureKeepsPending` 这两条守 P1-3 的用例，其「打靶精度」依赖实现细节。
- 建议：给 `appStateWriter` 注入点加「按调用语义」的判定（如把 `appState` 解出来判断 `TunAfterDisable != nil`），而不是靠序号。
- 置信度：高。
- 等级：P3（当前仍能正确命中，只是脆弱）。

### A8-04（P3）唯一一条「原子写」测试只验证「无残留临时文件」

- 文件：`c3_persist_test.go:32-55`
- 事实：断言只有两条——内容正确（`45`）、无 `.tmp-*` 残留（`48-54`）。若把 `writeFileAtomic` 换成 `os.WriteFile`，两条断言**都仍然通过**（无临时文件、内容正确）。真正守住「写失败不破坏旧文件」的只有 `c1_proxy_test.go:385`（且仅针对 `proxy.json`）与 `TestProcGenManifestFailureKeepsPrevious`（针对 manifest）。
- 影响：`subs.json`、`site-rules.json`、`app-state.json`、`traffic-history.json` 共用同一 helper，但只有 `proxy.json` 有「失败保留旧文件」的断言。RP-011/RP-044/RP-047 的修复无法被这条测试证明。
- 建议：给 helper 加一组表驱动：注入 `Write` 失败 / `Sync` 失败 / `Rename` 失败，逐项断言旧文件字节不变 + 无 tmp 残留。
- 置信度：高。
- 等级：P3。

### A8-05（P3）测试把「待修行为」固化为期望：`TestBuildMergesRuleProviders`

- 文件：`internal/configgen/gen_test.go:140-175`
- 事实：该用例显式构造订阅自带 `rule-providers`，并断言 `Build` 后这些 provider **被保留**（`159-161`）。这正是 RP-015 的缺陷面（订阅可指挥内核出站）。`grep "proxy-providers\|geox-url"` 在测试中 0 命中。
- 影响：第二阶段修 RP-015 时，先要让这条测试变红——容易被误判为「修复破坏了既有约定」而回退。同时它给「已测过 rule-providers」的错觉，掩盖了「只测了合并、没测 URL 校验」。
- 建议：修复时把该用例拆成「合法的 `type: file` provider 保留」+「`type: http` 的 url 被清洗」两半。
- 置信度：高。
- 等级：P3。

### A8-06（P3）repro 用例用 `t.Logf("FAIL: …")` 表达结论，与 PASS 冲突

- 文件：`repro_persist_test.go:43`、`internal/kernel/repro_concurrency_test.go:189`（失败场景用 `t.Logf("FAIL: …")` 表达结论，测试仍 PASS）；`:156` 则是正常场景也用 `t.Logf`，同样不参与判定
- 事实：实跑输出为 `repro_persist_test.go:43: FAIL: 损坏的 subs.json 被空数据覆盖…` 紧跟 `--- PASS`。T18 同理。
- 影响：1) CI 日志里出现 "FAIL" 字样但构建全绿，人工巡检会误判；2) 与 RP-067 的「空转」是两个不同问题——即使把断言修好，`t.Logf("FAIL")` 的写法也应改成「实际行为」的中性描述。
- 建议：改用 `t.Logf("实际行为: …")`；有判别力的断言一律 `t.Fatal`。
- 置信度：高（已实跑）。
- 等级：P3。

### A8-07（P3）`realkernel` 集成测试能跑、很快、但 CI 永不执行

- 文件：`ci.yml`（无 realkernel 作业）；`internal/kernel/realkernel_test.go:23`、`realkernel_smart_test.go:16`、`realkernel_procpath_test.go:26`、`realkernel_procgen_test.go`（根）
- 事实（本轮实测）：`go test -count=1 -tags realkernel ./...` → 全 ok，`internal/kernel` 13.73s；单跑 `TestRealKernelLifecycle` 0.23s 即通过（`pid=2736 version=v1.19.33`）。`assets/mihomo.exe` 本地存在（61MB），CI 用 `fetch-assets.py --placeholders` 故没有。
- 影响：这 4 条是本仓**唯一**验证「真实 mihomo 能起来」的用例；RP-073 已指出「永不执行」，但未给出「成本极低」这一关键事实。`release.yml` 本来就会 `fetch-assets.py --download`（含哈希校验），在同一作业里加 3 行即可。
- 建议：release 作业或独立 nightly 作业执行 `go test -tags realkernel ./...`；失败不阻断打包，但必须可见。
- 置信度：高（实测）。
- 等级：P3（若把「发版前从未跑过真实内核」视为发布阻断，可升 P2）。

### A8-08（P3）测试编号与语义已脱节，`T01-T18-REPRODUCTION.md` 不再是事实来源

- 文件：`T01-T18-REPRODUCTION.md:29-46`（汇总表）、`repro_t12_test.go:12`（注释写「T12（已修复）」，函数名仍是「复现」）
- 事实：该文档记录 T05「FAIL 已复现」、T10「FAIL」、T18「FAIL」，但当前 T05/T09/T12/T17 都已是「防回归」语义；T10/T18 仍打印 FAIL。三种状态混在同一份编号体系里。
- 影响：C7/C8 的审计者按文档判断「哪些还坏着」会得出错误结论（我自己就先按文档预期 T05 会红，实跑才确认已修）。
- 建议：把文档改成「编号 = 场景，状态 = 当前断言类型（回归/复现/空转）」，或直接由 `go test -v` 输出生成。
- 置信度：高。
- 等级：P3（文档类）。

---

## 6. 历史整改核对（12 条声称 → 代码 → 是否成立 → 谁守住）

| # | 声称（来源） | 当前代码位置 | 成立？ | 谁守住 |
|---|---|---|---|---|
| 1 | C1 §2.1「备份删除时机：先恢复→回读校验→再删备份」（P1-02） | `service.go:1890`（apply）→`1894`（verify）→`1899`（remove） | **成立** | `TestT02`(c1_proxy:231)、`TestR1RestoreWriteFailuresKeepBackup`(r1:37)、`TestRestoreSuccessRemoveFailureKeepsBackup`(c1_1:72) |
| 2 | C1 §2.2「恢复失败必须上报，且中止 StopKernel」（P1-01） | `1891/1895/1900` 返回带因错误；`StopKernel:1496-1501` 失败即中止停止 | **成立** | `TestT02`、`TestR1BootRetriesPendingRestore` |
| 3 | C1 §2.3「TUN 失败回滚覆盖 PAC/Override/WinHTTP 与快照」（P1-03） | `applyProxySnapshot:1778-1785`（逐字段含空值语义）；`2282-2318` | **成立**（但回滚段在锁外，见 RP-003） | `TestT03`(c1_proxy:281)、`TestT04`(c1_proxy:325) |
| 4 | C1 §2.4「异常退出后靠 Pending 落盘可靠恢复」（P1-07/10） | `1879-1887`（Pending 先落盘）；`1295-1318`（启动优先重试） | **成立** | `TestT01`、`TestR1BootRetriesPendingRestore`、`TestC5TunCrashBeforeCommitRestoresOnBoot` |
| 5 | C1 §2.5「外部修改不得被覆盖」（P1-04） | `proxyStillOurs:1915-1925` + `relinquishProxyLocked:1930-1944`；`reconcileProxyLocked:2140-2145` | **成立**（但 `cur==""` 视为我方，见 RP-030） | `TestT16`、`TestR1ExternalChangeAfterFailedRestoreIsNotOverwritten`、`TestC5TunExternalChangeNotOverwritten` |
| 6 | C1-KERNEL §3.1「Start/Stop/Restart 由 `opMu` 串行化」 | `manager.go:349/613/663` | **成立** | `TestConcurrentStartOnlyOneInstance`(lifecycle:119)、`TestConcurrentRestartAllSucceed`(:249)、`TestReproT05` |
| 7 | C1-KERNEL §3.4「Job Object 失败必须上报并中止启动」 | `job_windows.go` + `manager.go:406-412`（kill+`ErrJobObjectFailed`） | **成立** | `TestJobObjectAssignInvalidPID`(lifecycle:498)、`TestReproT09`；**缺**「Start 因 Job 失败而中止」的直接断言（A8-01 相邻） |
| 8 | C3 §4.1「订阅 SSRF：每跳复检 + 拨号用已校验 IP + 不继承凭据头」 | `guard.go:96-125/152-208/244-269`；`fetch.go:79-113` | **成立**（我复核后确认无绕过路径，与 agent-3 一致） | `guard_test.go`（`TestSSRFRejectsBlockedLiterals` 等）、`redirect_test.go`、`TestReproT17` |
| 9 | C3 §4.2「内核升级原子性：备份→临时文件→重试替换→失败回滚」 | `update.go:641-712`（备份 `652`、tmp+Sync `659-683`、`replaceFileWithRetry:686`、标记失败回滚 `692-700`） | **成立** | `TestInstallBinaryBackupAndRollback`(upgrade:54)、`TestInstallBinaryRenameFailureKeepsOld`(:106)、`TestFailedNewKernelRollsBackToOld`(:179)；**摘要/大小/白名单三条分支仍零测试（RP-027）** |
| 10 | C3 §4.3「配置损坏必须保留原文件并提示，不得当空配置」 | `config_files.go:31-99`（区分 missing/empty/corrupt/unsupported + `preserveCorruptFile` 改名） | **成立** | `TestCorruptConfigIsPreservedAndReported`(c4_config:11)、`TestEmptyConfigIsTreatedAsCorrupt`(:114)、`TestFutureVersionConfigIsRejected`(:136) |
| 11 | C5 §1.3「开 TUN 前快照必须先落盘，失败即中止」（`errTUNSnapshotSaveFailed`） | `2266-2271`（失败清除并返回哨兵）→ `2282` 才 `Disable()`；`2304-2318`（afterDisable 同批） | **成立** | `TestC5TunSnapshotPersistedBeforeDisable`（在 `disableHook` 内读盘）、`TestC5TunAbortsWhenSnapshotCannotPersist`、`TestC51AfterDisablePersistFailureRollsBack` |
| 12 | C5.1 §一~§四「字段级恢复 / 重新接管沿用原始快照 / afterDisable 同批落盘 / 内核未运行禁止开 TUN」四条 P1 全 closed | `tunRestoreUserChanged:2617-2634`；`2469-2474`（`s.backup = prevRegistry`）；`2300-2318`；`2228-2230` | **成立** | `TestC51PendingRetryPreservesUserNewProxy`、`TestC51ReTakeoverPreservesOriginalFourFields`、`TestC51AfterDisablePersistFailureRollsBack`、`TestC51TunRefusedWhenKernelNotRunning` |

### 6.1 额外核对的三条（任务点名）

| 声称 | 代码 | 成立？ | 守住 |
|---|---|---|---|
| 「GBK 解码」（C5 自启三态） | `internal/autostart/autostart_windows.go:61/86`（`CP_ACP` 解码 + GBK 关键字匹配） | **成立** | `c5_taskstate_gbk_test.go:21/51/63/71` 共 6 条，含「英文系统 CP1252 下仍按 936 解」的说明 |
| 「启动恢复矩阵」 | `startupRestorePlan:1248-1256`；调用点唯一 `1199`（在 `afterStart` 内） | **成立（纯函数）**，但「代码是否照做」无断言 | `startup_restore_plan_test.go:7-61`（5 格矩阵）；`service_generation_test.go:58` 只测代际，不测 plan 落地 → RP-026 成立 |
| `C5.1-AUDIT-REPORT.md` 的 4 条 P0/P1 是否真的 closed | 见 #12 | **4 条全部 closed**；但 `P1-3`（afterDisable 落盘）的守护依赖 A8-03 的序号注入 | 同上 |

**结论：12 条声称全部在代码中成立，且有测试守住；其中 2 处的「守住」是弱守护**（#7 缺 Start 路径断言、#9 缺摘要/大小/白名单分支、#12 依赖序号注入）。**没有发现「文档说修了、代码里没修」的情况。**

---

## 7. C6 误报 / 需降级清单

### 7.1 完全误报：**0 条**

73 条全部能落到真实代码位置，无一条是凭空推断。

### 7.2 主论断不成立：**1 条（RP-031）**

| 条目 | C6 的说法 | 复核结论 |
|---|---|---|
| RP-031 | 「TUN 前置段两个崩溃窗口，启动时不校验注册表与 TUN 一致性 → 极端情况下启动后 TUN+系统代理双接管；关 TUN 时 `errTunNoBasis` 后代理留在己方端口」 | **「启动时不校验」不成立**：`retryTunProxyRestore:2663-2673` 会先判 `prev.Saved && !tunOn`，再进 `restoreTunExternalProxyLocked`，后者在 `2576-2579` 因缺 `afterDisable` 明确拒绝还原。<br>**「双接管」不可达**：`tunOn=true` 只在 `2436`（内核重启成功、注册表已 Disable）之后写入；任何崩溃点的 app-state `TUN` 都是 false。<br>**窗口 a（`2266`→`2282` 之间）实际是良性的**：若此前有接管，`proxy.json` 仍在 → `reconcileProxyLocked:2148-2151` 会重新认领；若此前无接管，注册表根本没被改过。<br>**真实残余**：窗口 b 里 `clearTunSnapshot()`（`2577`）会**永久丢弃用户原始代理四字段**，只留一条 bootErr；这被 `c5_1_proxy_test.go:306-308` 固化为期望。建议把 RP-031 改写为「无判定依据时静默丢弃用户原始代理快照（fail-safe 但有数据损失）」，等级维持 P3。 |

### 7.3 子论断 / 数字错误：**2 条**

| 条目 | 错在哪 | 事实 |
|---|---|---|
| RP-033 | 「panic 后 `restarting` 永真会吞掉后续恢复」 | 与同条前半句「panic 会终止整个进程」互斥。`fire:174-176` 的 `defer w.mu.Unlock()` 会在 panic 展开时执行，`w.restarting = false`（`176`，普通语句）不会执行——但进程随即被未捕获 panic 带走，不存在「后续恢复」。**应删去后半句**，保留「无 recover → 进程退出」这一条。 |
| RP-062 | 「Go 77 方法，JS **79** 函数」 | 实测 `grep -c "^export function"` = **76**；`grep -c "^func (s \*CoreService) [A-Z]"` = 77；差集恰为 `IsShuttingDown`。结论（binding 漂移）正确，数字需改为 76/77。 |

### 7.4 建议降级：**1 条**

| 条目 | C6 | 建议 | 依据 |
|---|---|---|---|
| RP-025 | P2（repro 不带 race） | **P3** | 实测 `go test -race -tags repro ./internal/kernel/ .` 全绿（14.09s / 5.72s），说明当前**不存在**被漏掉的竞态。这是「未来防线缺口」，与 RP-024（lint 配了不跑）同性质，建议同级 P3。修复仍应做（一行）。 |

### 7.5 需要「升级关注」但不改等级的：**1 条**

| 条目 | 说明 |
|---|---|
| RP-073 | 其中「realkernel 永不执行」子项，本轮实测**13.73s 全绿**、单条 0.23s，且 `assets/mihomo.exe` 已在 `release.yml` 的 `fetch-assets.py --download` 流程里 → 修复成本远低于 C6 的表述。若团队把「发版前从未用真实内核验证」视作阻断，可升 P2。 |

---

## 8. 待验证项（本轮无法判定）

1. **RP-001 (a) 的毫秒级崩溃窗口**：需真机 hook（W-01）+ 真实注册表；静态只能证明「顺序问题存在」。
2. **RP-006 的 WinHTTP 字节级一致性**：需管理员 + `reg export` 比对（W-04）。
3. **RP-015**：订阅里 `proxy-providers.type: http` 指向 `127.0.0.1` 时，**mihomo 是否真的发起请求**——需本地 `httptest` 靶机（W-49）。
4. **RP-016**：8MiB 深嵌套 YAML 是否必然 `goroutine stack exceeds`——需子进程实测（W-50）；本报告未构造，避免让测试进程陪葬。
5. **RP-038**：mihomo 在 `external-controller` 端口冲突时是退出还是顺延——需真机（W-18）。
6. **RP-021 / RP-022 / RP-058 / RP-061 / RP-063**：均为 GUI/渲染行为，需真机（W-33/W-34/W-43/W-44/W-45/W-46）。
7. **A8-07 的 CI 可行性**：`realkernel` 作业需要 `fetch-assets.py --download`（约 61MB 内核 + geo 数据）与网络；本轮只在本地验证了「测试本身能过」。
8. **`-shuffle=on` 稳定性**：本轮未跑（无 `t.Parallel`，理论上安全），但 31 处 `time.Sleep` 在负载下的抖动率仍未量化。
