# C7 W1-A 修复报告（安全边界：自定义内核 / 附属文件 / 计划任务 / API 上限）

范围：仅改动 `internal/kernel/{trust_windows.go,update.go,manager.go,api.go}`、`internal/autostart/autostart_windows.go`
及自建测试文件。未触碰 `service.go` / `main.go` / `configgen` / `subscription`。

## A-1 可写目录判定 + 自定义内核降级

**新增 `internal/kernel/trust_windows.go:38` `DirWritableByNonAdmin(dir) (bool, error)`**
- 取 `GetNamedSecurityInfo(dir, SE_FILE_OBJECT, DACL|OWNER)`；遍历非 `INHERIT_ONLY_ACE` 的 `ACCESS_ALLOWED_ACE`。
- 命中 `WinWorldSid` / `WinAuthenticatedUserSid` / `WinBuiltinUsersSid` / 当前进程用户 SID，且 mask 含
  `FILE_WRITE_DATA|FILE_APPEND_DATA(=FILE_ADD_SUBDIRECTORY)|GENERIC_WRITE|GENERIC_ALL` → true。
- 属主命中上述主体一律 true（属主天然有 WRITE_DAC）；DACL 为 NULL 视为全开 → true；
  任何解析错误返回 `(true, err)`（保守）。
- 实测：`C:\Program Files` / `C:\Windows\System32` → false；`%APPDATA%` 与 `t.TempDir()` → true。
- 坑：`CreateWellKnownSid` 的 SID 分配在 Go 堆，**不能** `FreeSid`，否则 `STATUS_HEAP_CORRUPTION`（首版踩到，已移除）。

**`update.go:916` 新增 `(*Manager).customCoreTrusted`，`update.go:942` 在 `EnsureBinary` 内使用**
- 改前：只要 `bin/.core_custom` 存在且 `validatePE` 过（68 字节可伪造）就采用磁盘内核。
- 改后：`isElevated()==false` → 沿用原逻辑（不提权就没有提权风险）；
  `true` 且目录可写/判定出错 → **回退内置内核**：删标记（`ClearCustomMark`，失败忽略）、
  `Logs.Add("自定义内核位于可被普通用户改写的目录，已回退内置内核")`、继续走原来的"重建 bin/mihomo.exe"分支。
- 仍返回 `(string, error)`，**不返回 error**：`Boot` 见 error 会 `failBoot`，软件直接打不开。
- `isElevated` 为包级变量（`trust_windows.go:17`），生产指向 `elevate.IsElevated`，测试可注入。

## A-2 `EnsureAux` fail-closed

- `manager.go:285` 新增 `auxErr error`（受 `mu` 保护）；`EnsureAux`（`manager.go:344`）任一目录写失败时
  保留原日志并记录首个错误 `附属文件写入失败: <path>: <err>`（`manager.go:356`）；全部成功则清空。
- `startLocked`（`manager.go:389`）在 `opMu` 内、`cmd.Start()` 之前检查 `auxErr`，非空则直接返回
  `<err>，拒绝启动内核（请检查数据目录权限或关闭占用该文件的进程）`，**不改状态**（保持 stopped/failed，可重试）。
- 启动成功（`manager.go:500`）清空 `auxErr`。签名、调用方均未变。

## A-3 计划任务加固

- `autostart_windows.go:279` `CanUseElevatedAutostart(exe) error`：复用 `kernel.DirWritableByNonAdmin(filepath.Dir(exe))`；
  可写 → `程序位于可被普通用户改写的目录，不能创建管理员自启，请安装到 Program Files`；判定出错同样拒绝。
- `Set(enable=true, elevated=true)`（`autostart_windows.go:172`）建任务前调用它；失败则**不建任务**，
  写 HKCU Run（原回退逻辑）并返回带原因 error（"…，已回退为普通自启"）。
- `UpgradeIfElevated`（`autostart_windows.go:210`）加了同一道闸：它是开机时提权自动升级的路径，
  不拦就等于绕开 Set 的限制。拦下时提前 return，**不会**删掉已有 Run 项，自启功能不被打断。
  （这是任务书未点名的同文件同类缺口，属补齐而非扩面，如认为越界可单独回退这 6 行。）
- `createTask`（`autostart_windows.go:310`）：
  - 改前：XML 写 `%TEMP%\routepilot-task-*.xml`，关闭句柄后才交给提权后的 `schtasks /XML`，同用户可替换。
  - 改后：目录 `os.UserConfigDir()/RoutePilot/autostart-xml/`（`MkdirAll 0700`），文件名 `task-<16hex>.xml`（crypto/rand）。
  - 偏离任务书一处：**没有**"写完再 `CreateFile` 重开"，而是直接 `CreateFile(GENERIC_READ|GENERIC_WRITE, FILE_SHARE_READ, CREATE_NEW)`
    建文件、经 `os.NewFile` 写入，**同一句柄一直持有到 `schtasks` 退出**才关闭+删除。
    共享位只有 `FILE_SHARE_READ`，别人无法写/删；同时消除了"关闭→重开"之间的替换窗口（任务书方案仍有该 TOCTOU）。
    `schtasks` 只需读，不受影响。

## A-4 内核 API 响应上限

- `api.go:43` `maxResponseBytes = 8<<20`；`api.go:71` 改 `io.LimitReader(resp.Body, maxResponseBytes+1)`，
  `len(data) > maxResponseBytes` 时返回 `内核响应过大（超过 8388608 字节），已拒绝处理`（`api.go:76`）。
- 用 +1 而不是 `==8<<20` 判定：正好 8MB 的合法响应不会被误杀。

## 新增测试与"何时变红"

kernel（`trust_windows_test.go`、`api_limit_test.go`）：
1. `TestDirWritableByNonAdminOnUserTempDir` — DACL 判定退化成"恒 false"（例如漏看当前用户 SID）时红。
2. `TestEnsureBinaryRejectsCustomCoreInWritableDir` — 提权且目录可写时仍采用自定义内核 / 标记未删 / 未覆盖成内置 / 未留日志 → 红；
   若 `EnsureBinary` 改成返回 error 也红（断言 err==nil，防止把可恢复降级变成 `failBoot`）。
3. `TestEnsureBinaryKeepsCustomCoreWhenNotElevated` — 修复扩大成"任何情况都不信自定义内核"时红（防止误伤低权限正常用法）。
4. `TestStartRefusedWhenAuxWriteFails` — `EnsureAux` 写失败仍能启动（fail-open 回归）→ 红；同时断言状态仍是 stopped。
5. `TestStartClearsAuxErrorAfterSuccessfulEnsure` — 修好目录后仍被历史错误永久挡住 → 红。
6. `TestAPIClientRejectsOversizedResponse` — 去掉限流/把阈值调大 → 红（9MB 响应被接受）。
7. `TestAPIClientAcceptsNormalResponse` — 阈值写死成过小值/误判 → 红。

autostart（`autostart_guard_test.go`）：
8. `TestCanUseElevatedAutostartRejectsWritableDir` — 判定失效（用户目录被当成可信）→ 红。
9. `TestSetElevatedFallsBackWhenInstallDirWritable` — `Set(true,true)` 在可写安装目录仍去建计划任务、或没回退写 Run → 红。
   （测试二进制在用户可写目录下运行；若在可信目录则 t.Skip。）
10. `TestTaskXMLDirNotInPublicTemp` — XML 目录被改回 `%TEMP%` 或移出用户配置目录 → 红。

## 验证

- `go build ./...` 通过（无我文件导致的错误）。
- `go vet ./internal/kernel/... ./internal/autostart/...` 通过。
- `go test -count=1 ./internal/kernel/... ./internal/autostart/...` 通过（kernel 11.3s / autostart 0.8s）。
- 根包（`service.go`）未跑：不在我的范围，且其他 Agent 正在改。
- `gofmt -l internal/kernel internal/autostart` 只报出 `manager_test.go`、`autostart_test.go`（既有文件，非我新增，未动）。

## 未做 / 做不到

- 没有校验自定义内核的数字签名（mihomo 无稳定签名），仍只靠 `validatePE` + 目录信任；MZ 伪造问题在"目录不可写"分支里依旧存在。
- `%APPDATA%` 本身对当前用户可写这件事无法在本层解决：正式修复要靠安装到 Program Files（安装器已是 `$PROGRAMFILES64` + admin）。
- `createTask` 的新目录 `%APPDATA%\RoutePilot\autostart-xml` 仍是当前用户可写；文件名的随机性 + 独占句柄是唯一防线，
  目录本身未被加固（需要 ACL 收紧，属安装器范围）。
- 便携版（zip 解压到用户目录）从此拿不到管理员自启，只能普通自启——这是有意的行为变更，UI 文案可能需要配合（在 `service.go`，不属我范围）。
- 附带发现（未改，越界）：`service.go:666` 调 `EnsureAux` 后不看结果，失败只会在下次 `Start` 时才暴露；建议后续在 boot 阶段就把错误上报到 `appendBootErr`。

## 越界依赖

- `internal/kernel` 新增依赖 `internal/elevate`（无环：elevate 只依赖 x/sys/windows）。
- `internal/autostart` 新增依赖 `internal/kernel`（kernel 不反向依赖 autostart，无环）。若日后 kernel 想引用 autostart 必须改为把判定下沉到独立小包。

## 结论：这条路还在不在？

**在。** 只要攻击者仍以当前用户身份运行，`%APPDATA%\RoutePilot\bin` 依旧是当前用户可写的目录：他可以在 `EnsureBinary`
跑完之后、`Start` 之前的任意时刻把 `mihomo.exe` 换成自己的程序，或重新写回 `.core_custom` 标记（标记就在同一个可写目录里，
我们删了也只是下一次启动再"回退"一次），提权进程照旧会执行它。本批改动的实际效果是：**去掉了"标记 + 伪造 PE"这条稳定、
免竞态、每次开机都生效的持久化路径，并把提权计划任务从"任意用户可替换的 XML"收回到独占句柄**；但它没有、也不可能消除
"提权进程执行用户可写目录里的二进制"这个根因。真正的关闭方式是把内核放到管理员/TrustedInstaller 拥有的目录，或让内核以
低权限账户运行——两者都在本文件集之外。
