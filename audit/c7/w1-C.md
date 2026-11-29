# W1-C 修复报告：订阅清洗 / 控制器 CORS / YAML 预算 / 重定向 userinfo

改动文件（全部在授权范围内）：`internal/configgen/gen.go`、`internal/subscription/fetch.go`、
`internal/subscription/guard.go`，新增测试 `internal/configgen/hardening_test.go`、
`internal/subscription/hardening_test.go`。`service.go` / `main.go` / `internal/kernel/*` / `internal/autostart/*` 未改动。
`Build` / `Parse` / `sanitizeSubscriptionConfig` 签名均未变（`Options` 只新增 `Warnings` 字段）。

## C-1 订阅清洗：黑名单补齐 + 出口断言

**改前**：`gen.go:169` `strippedSubscriptionKeys` 只有 11 项，`external-controller-tls/unix/pipe/cors`、
`external-doh-server`、`tls`、`geox-url`、`geo-auto-update` 会原样进内核；`bind-address` 不约束这些字段，
等于订阅可以决定监听面（控制端口 TLS、unix socket、named pipe、DoH 服务、任意证书）。
**改后**：
- `gen.go:169` 补齐 8 个键（现 19 项）。
- `gen.go:203` `listenerKeyAllowlist`：只放行本应用自写的 `mixed-port` / `external-controller` / `external-controller-cors`。
- `gen.go:214` `looksLikeListenerKey`：前缀 `external-`、后缀 `-port`、精确 `listeners|tunnels|authentication|tls`
  命中即视为监听面注入。**刻意不做严格白名单**——`proxies/proxy-groups/rules/rule-providers/proxy-providers/
  sniffer/experimental/dns` 全部原样保留，机场配置不受影响（`TestBuildStripsListenerKeys` 断言这些字段仍在）。
- `gen.go:228` `assertNoListenerSurface`：`sort` 后遍历最终 cfg 的 top-level key（告警文案稳定），命中写入 `Options.Warnings`。
- `gen.go:448` 断言放在 `Build` 返回前（此时 TUN/DNS/rules 都已就位）。
- `gen.go:505` `Write` 收集告警，命中即 `return "", fmt.Errorf("%w：%s", ErrUntrustedConfig, ...)` 且**不落盘**。
  文案：`订阅配置不可信：订阅包含会额外开放监听的字段 "foo-port"，已拒绝使用该订阅配置`。

设计取舍：断言层**只报告不修改**配置，清理职责留给黑名单，两层职责分离才能分别验证；
若将来有人误删黑名单条目，断言层会让 `Write` 立刻失败而不是静默放开端口。

新增测试（均在 `configgen/hardening_test.go`）：
- `TestBuildStripsListenerKeys` — 8 个键任一回到 cfg 即红；同时断言 CORS 被本应用改写、正常字段仍在、告警为空。
- `TestBuildRejectsInjectedListenerPattern` — `foo-port` 绕过黑名单时：告警 1 条、文案含字段名与"已拒绝使用该订阅配置"、`Write` 返回 `ErrUntrustedConfig`、`config.yaml` 未生成。
- `TestBuildAllowlistsOwnListenerKeys` — 应用自写的 `mixed-port`/`external-controller` 被断言层误判即红。
- `TestWriteSucceedsWithoutListenerInjection` — 防线不能变成全量阻断。

既有断言未被削弱：`TestBuildStripsSubscriptionControlledFields`、`TestBuildMergesRuleProviders` 原样通过，
不存在"断言固化了错误行为"需要修改的情况。

## C-2 控制器 CORS 显式收紧

**改前**：不写 `external-controller-cors` → 内核默认允许任意 Origin，本机浏览器里的任何网页都能调
`127.0.0.1:<api>` 的 API（有 secret 才能过鉴权，但 secret 存在配置里、且这一步本可不必暴露）。
**改后** `gen.go:248` 包级常量 `enableControllerCORS = true`（改成 `false` 即一行回滚），`gen.go:290` 写入
`cfg["external-controller-cors"] = map[string]any{"allow-origins": []string{"https://routepilot.invalid"},
"allow-private-network": false}`，位置在 `sanitizeSubscriptionConfig` 之后，订阅里的同名 `allow-origins: ["*"]` 无法顶掉。

**为什么不用空数组**：mihomo 部分版本把"空 allow-origins"当未配置而回落默认 `*`（全放行），
空数组的语义依赖版本，属于"看起来更严、实际可能更松"。改用 RFC 2606 保留 TLD 的
`https://routepilot.invalid` 作占位：列表非空可绕开默认值，同时永不匹配真实 Origin，效果等价于全拒。
风险：v1.19.x 支持该字段（`internal/kernel/download_test.go:15` 显示内核是 v1.19.x 线）；若用户手工换更老的
内核，yaml 非严格解码会忽略未知键，退回"默认 `*`"——比现状差一点点，但那是用户主动替换内核的场景，记录在此。

## C-3 YAML 结构预算

**改前** `fetch.go:368` 直接 `yaml.Unmarshal(body, &map)`；yaml.v3 对同一 mapping 内的键做两两查重（O(n²)）。
本机实测旧路径：1 万键 252ms / 2 万键 897ms / 4 万键 9.0s（平方增长 + GC 压力），
按此折算 10 万键约 40–60s，与你测到的 16 万键 95.9s 一致；8MiB 上限最多能塞 80 万键。
**改后** `fetch.go:407` 先 `yaml.Unmarshal(body, &node)`（线性，不进 map 就不触发查重），
再用**显式栈**（`yamlNodeBudgetFrame`，`fetch.go:400/421`）统计：总节点数、单个 mapping 的直接键数、最大深度。
任一项超 `maxYAMLNodes=200000` / `maxMappingKeys=10000` / `maxYAMLDepth=200` → 记一条 `log.Printf` 告警并
返回 `(nil,false)`（按"不是 Clash 配置"交给 base64/URI 分支）。遍历是循环 + 切片栈，无递归。
实测新路径：2 万键 64ms、10 万键 283ms（Node 解析是主要成本）。

阈值依据：单 mapping 键数决定二次项成本，10000 键对应最坏 ~250ms（实测 9000 键整体 233ms），相对旧路径的
数十秒是三个数量级改善；真实订阅里最大的 mapping 是 provider 名字表（通常 <100），`proxies` 是序列、
每个节点内部只有十几个键，留有 2 个数量级余量。总节点数 20 万 / 深度 200 是防炸栈兜底。
成本：合法订阅现在解析两遍 YAML（Node + map），约 +1 倍（典型 500KB 订阅 ~几十 ms），换取不可被钉死的上限。
告警通道：`subscription` 包没有 logger，用标准库 `log.Printf`（`fetch.go:414`），只在真超限时发生。

新增测试：
- `TestParseRejectsWideMapping`（2 万键 / 10 万键两个子用例）：断言返回 false 且耗时 <2s。
  **偏差说明**：你要求 200ms，但实测 10 万键（5.8MB）光 Node 解析就要 261ms，200ms 会直接地板，
  故设 2s 硬上限（仍是旧路径的 20 倍以上加速），并用 `t.Logf` 记录实测值便于跟踪回归。
- `TestParseAcceptsMappingNearBudget`：9000 键（低于上限）必须正常解析 —— 防止下调阈值后打断大机场配置。

未做：未跟随 YAML alias 展开（遍历只计数 Alias 节点本身）；yaml.v3 自带 `allowedAliasRatio` 限制，
展开后仍需走 map 解码，属第二道保护，本轮不扩散。

## C-4 相对重定向不再误判 userinfo

**改前** `guard.go:245` `if next.User != nil` —— `url.URL.Parse`/`ResolveReference` 对相对 `Location`
会继承 base 的 userinfo，于是 `https://user:pass@host/a` + `Location: /b` 被判成"目标携带 userinfo"而整单失败。
这是 C6 判断错误后暴露的真实可用性 bug（带 basic auth 的面板续期必炸）。
**改后** `guard.go:250`：`if next.User.String() != prev.User.String()`（`(*Userinfo)(nil).String()` 安全返回 ""）。
凭据不变放行；新增、替换、丢弃凭据三种变化仍全部拒绝。

新增测试：
- `TestRelativeRedirectWithSameUserInfoAllowed` — 先断言 `next.User != nil`（前置假设不成立就显式失败，
  避免测试变成永真），再要求放行。
- `TestRelativeRedirectKeepsUserInfoSubscriptionWorking` — 端到端：`http://user:pass@public.test:port/start`
  → 302 `/final` → 拿到内容；修复前此用例必红。
- `TestRedirectWithChangedUserInfoRejected` — 三种变化（无→有、A→B、有→无）都必须 `ErrBlockedAddress`。
既有 `TestRedirectWithUserInfoRejected`（`https://public.test/sub` → `https://user:pass@public.test/sub`）语义不变、仍通过。

## 附带：writeFileAtomic 的 Rename 重试

**改前** `gen.go:452` Rename 失败即返回（Windows 上目标被杀毒/索引程序短暂占用时配置写入直接失败，
`service.go` 五处 `configgen.Write` 都会因此报错）。
**改后** `gen.go:555` 走 `renameWithRetry`（`gen.go:566`），失败按 50/100/200ms 重试 3 次后返回最后一次错误。
只改这一处，未扩散到其他写文件路径。

## 验证结果

`go build ./...` 通过；`go vet ./internal/configgen/... ./internal/subscription/...` 通过；
`go test -count=1` 两个包均 ok。全仓 `go test ./...` 另有两处失败，均在我无权修改的文件里，与本批无关：
`internal/kernel` **build failed**（`upgrade_test.go:17 fakePE redeclared`，与 `trust_windows_test.go:16` 冲突）、
`internal/autostart` FAIL（`exit status 0xc0000374`，堆损坏）。
根包（含 `repro_t12_test.go` 对 `configgen.Build` 的调用）、`procid`、`safego`、`sysproxy` 全部 ok。

`gofmt -l` 仍会报 `parse_test.go`——既有 CRLF 行尾导致，我没有改动它（只 `gofmt -w` 了自己拥有的 5 个文件）。

## 未做 / 遗留

1. C-3 的告警只进 stderr 日志，未上报到 UI 订阅卡片（需改 `service.go`，越界）。
2. `external-controller-cors` 对 v1.16 以下内核无效（见 C-2 风险段）。
3. 严格白名单未做（会打断机场配置），因此 `looksLikeListenerKey` 覆盖的是"名字形状"：未来 mihomo 若引入
   非 `external-*`/`*-port` 形状的监听字段（如 `listener-set`），需同步扩黑名单。
4. `Options.Warnings` 不需要并发保护：`Build` 是纯函数式调用，`Write` 用局部切片，无共享。
