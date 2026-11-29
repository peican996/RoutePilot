package main

// 首次启动向导的自动化测试。
//
// 这里只测「不需要真实内核/注册表」的部分：状态机迁移、持久化、
// 参数校验、并发守卫、脱敏、以及无网络依赖的订阅校验前置分支。
// 真实订阅下载、系统代理写入、TUN 启动属于需要真机环境的行为，
// 由 WIZARD-TEST-REPORT.md 的手工矩阵覆盖，本文不做伪造。

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func wizardTestService(t *testing.T) *CoreService {
	t.Helper()
	old := getDataDirOverride()
	setDataDirOverride(t.TempDir())
	t.Cleanup(func() { setDataDirOverride(old) })
	return NewCoreService()
}

// readAppStateFile 读回落盘的 app-state.json，验证"真的持久化了"。
func readAppStateFile(t *testing.T) appState {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dataDir(), appStateFile))
	if err != nil {
		t.Fatalf("读取 app-state 失败: %v", err)
	}
	var st appState
	if err := json.Unmarshal(b, &st); err != nil {
		t.Fatalf("app-state 不是合法 JSON: %v", err)
	}
	return st
}

// 全新安装（无订阅、无向导记录）必须弹向导。
func TestWizardNeededOnFreshInstall(t *testing.T) {
	s := wizardTestService(t)

	info := s.GetWizardInfo()
	if !info.Needed {
		t.Fatal("全新安装必须需要向导")
	}
	if info.Phase != WizardPhaseNotStarted {
		t.Fatalf("全新安装阶段应为 not_started，实际 %q", info.Phase)
	}
	if info.Step != WizardStepSubscribe {
		t.Fatalf("全新安装应从订阅步骤开始，实际 %q", info.Step)
	}
	if info.HasSubscription {
		t.Fatal("全新安装不应有订阅")
	}
}

// 老用户（有订阅、无向导记录）必须被静默视为已完成，且不碰订阅数据。
func TestWizardMigrationForExistingUser(t *testing.T) {
	s := wizardTestService(t)
	s.mu.Lock()
	s.subs = []subMeta{{URL: "https://airport.example/api/v1/client/subscribe?token=SECRET123", Name: "我的机场"}}
	s.subInfo.Nodes = 42
	s.mu.Unlock()

	info := s.GetWizardInfo()
	if info.Needed {
		t.Fatal("有订阅的老用户不能被强制重新初始化")
	}
	if info.Phase != WizardPhaseCompleted {
		t.Fatalf("迁移后阶段应为 completed，实际 %q", info.Phase)
	}
	if info.Mode != "rule" {
		t.Fatalf("迁移后模式应补为 rule，实际 %q", info.Mode)
	}

	// 订阅列表必须原样保留（迁移只写向导字段）。
	s.mu.RLock()
	n := len(s.subs)
	url := s.subs[0].URL
	s.mu.RUnlock()
	if n != 1 || url == "" {
		t.Fatal("迁移不得修改用户已有订阅")
	}

	st := readAppStateFile(t)
	if st.WizardPhase != WizardPhaseCompleted {
		t.Fatalf("完成状态必须落盘，实际 %q", st.WizardPhase)
	}
	if st.WizardDoneAt == 0 {
		t.Fatal("完成时间必须落盘")
	}
}

// 向导视图里不能出现订阅凭据（只允许主机名）。
func TestWizardInfoDoesNotLeakToken(t *testing.T) {
	s := wizardTestService(t)
	s.mu.Lock()
	s.subInfo.URL = "https://airport.example/api/v1/client/subscribe?token=SECRET123"
	s.subInfo.Name = ""
	s.mu.Unlock()

	info := s.GetWizardInfo()
	if strings.Contains(info.SubscriptionName, "SECRET123") {
		t.Fatalf("向导信息泄漏了订阅 token: %q", info.SubscriptionName)
	}
	if strings.Contains(info.SubscriptionName, "/api/") {
		t.Fatalf("向导信息泄漏了订阅路径: %q", info.SubscriptionName)
	}
	if info.SubscriptionName != "airport.example" {
		t.Fatalf("应只展示主机名，实际 %q", info.SubscriptionName)
	}
}

// 中断在中间步骤：重启后从原步骤接上，不重头再来。
func TestWizardResumeFromSavedStep(t *testing.T) {
	s := wizardTestService(t)
	s.mu.Lock()
	s.subs = []subMeta{{URL: "https://a.example/s", Name: "A"}}
	s.wizardPhase = WizardPhaseInProgress
	s.wizardStep = WizardStepNetwork
	s.wizardMode = "rule"
	s.wizardNet = WizardNetSystemProxy
	s.mu.Unlock()

	info := s.GetWizardInfo()
	if !info.Needed {
		t.Fatal("中断在中间步骤时必须继续引导")
	}
	if info.Step != WizardStepNetwork {
		t.Fatalf("应从 network 步骤恢复，实际 %q", info.Step)
	}
	if info.Mode != "rule" || info.Network != WizardNetSystemProxy {
		t.Fatalf("用户已做的选择必须原样恢复，实际 mode=%q net=%q", info.Mode, info.Network)
	}
}

// 订阅已生效却停在第一步：自动推进到模式选择，避免让用户重填订阅。
func TestWizardAdvanceWhenSubscriptionAlreadyApplied(t *testing.T) {
	s := wizardTestService(t)
	s.mu.Lock()
	s.subs = []subMeta{{URL: "https://a.example/s", Name: "A"}}
	// 模拟"加完订阅后立刻关掉程序"：状态机停在订阅步骤。
	s.wizardPhase = WizardPhaseInProgress
	s.wizardStep = WizardStepSubscribe
	s.mu.Unlock()

	info := s.GetWizardInfo()
	if info.Step != WizardStepMode {
		t.Fatalf("已有订阅时应推进到 mode，实际 %q", info.Step)
	}
}

// 跳过 / 重置：跳过不再弹；重置只清向导，不动订阅与规则。
func TestWizardSkipThenReset(t *testing.T) {
	s := wizardTestService(t)
	s.mu.Lock()
	s.subs = []subMeta{{URL: "https://a.example/s", Name: "A"}}
	s.wizardPhase = WizardPhaseInProgress
	s.wizardStep = WizardStepMode
	s.mu.Unlock()

	if err := s.WizardSkip(); err != nil {
		t.Fatalf("跳过失败: %v", err)
	}
	info := s.GetWizardInfo()
	if info.Needed {
		t.Fatal("跳过后不应再弹向导")
	}
	if info.Phase != WizardPhaseSkipped {
		t.Fatalf("阶段应为 skipped，实际 %q", info.Phase)
	}

	// 重置后重新需要向导（老用户的"重新配置"入口）
	if err := s.WizardReset(); err != nil {
		t.Fatalf("重置失败: %v", err)
	}
	if info := s.GetWizardInfo(); !info.Needed {
		t.Fatal("重置后应重新需要向导")
	}
	s.mu.RLock()
	keep := len(s.subs)
	s.mu.RUnlock()
	if keep != 1 {
		t.Fatal("重置向导不得清空订阅")
	}
}

// 步骤写入必须校验取值，非法值不能落盘（否则下次启动会卡在未知步骤）。
func TestWizardSetStepValidation(t *testing.T) {
	s := wizardTestService(t)

	if err := s.WizardSetStep(WizardPhaseInProgress, "totally-unknown"); err == nil {
		t.Fatal("非法步骤必须报错")
	}
	if err := s.WizardSetStep("bogus-phase", WizardStepMode); err == nil {
		t.Fatal("非法阶段必须报错")
	}
	if err := s.WizardSetStep(WizardPhaseInProgress, WizardStepMode); err != nil {
		t.Fatalf("合法步骤写入失败: %v", err)
	}
	st := readAppStateFile(t)
	if st.WizardPhase != WizardPhaseInProgress || st.WizardStep != WizardStepMode {
		t.Fatalf("步骤未落盘: phase=%q step=%q", st.WizardPhase, st.WizardStep)
	}
}

func TestWizardSaveChoiceValidation(t *testing.T) {
	s := wizardTestService(t)
	if err := s.WizardSaveChoice("banana", ""); err == nil {
		t.Fatal("非法模式必须报错")
	}
	if err := s.WizardSaveChoice("rule", "carrier-pigeon"); err == nil {
		t.Fatal("非法接管方式必须报错")
	}
	if err := s.WizardSaveChoice("global", WizardNetTUN); err != nil {
		t.Fatalf("合法选择写入失败: %v", err)
	}
	st := readAppStateFile(t)
	if st.WizardMode != "global" || st.WizardNet != WizardNetTUN {
		t.Fatalf("选择未落盘: mode=%q net=%q", st.WizardMode, st.WizardNet)
	}
}

// 重复触发不能并发进入应用流程：第二个调用必须立刻被拒绝而不是排队。
func TestWizardApplyRejectsConcurrentApply(t *testing.T) {
	s := wizardTestService(t)
	s.wizardApplyMu.Lock()
	defer s.wizardApplyMu.Unlock()

	_, err := s.WizardApply(ApplyRequest{Mode: "rule", Network: WizardNetNone})
	if err == nil {
		t.Fatal("并发进入应用流程必须被拒绝")
	}
	if !strings.Contains(err.Error(), "正在应用") {
		t.Fatalf("错误信息应说明正在应用，实际 %v", err)
	}
}

func TestWizardApplyRejectsInvalidRequest(t *testing.T) {
	s := wizardTestService(t)
	if _, err := s.WizardApply(ApplyRequest{Mode: "chaos", Network: WizardNetNone}); err == nil {
		t.Fatal("非法模式必须报错")
	}
	if _, err := s.WizardApply(ApplyRequest{Mode: "rule", Network: "vpn-magic"}); err == nil {
		t.Fatal("非法接管方式必须报错")
	}
}

// 内核管理器缺失时，必须返回结构化问题而不是谎报成功。
func TestWizardApplyReportsMissingKernel(t *testing.T) {
	s := wizardTestService(t)
	res, err := s.WizardApply(ApplyRequest{Mode: "rule", Network: WizardNetNone})
	if err != nil {
		t.Fatalf("应返回结构化结果而非裸错误: %v", err)
	}
	if res.OK {
		t.Fatal("内核不可用时绝不能报告成功")
	}
	if res.Issue == nil || res.Issue.Code != "kernel_unavailable" {
		t.Fatalf("应给出 kernel_unavailable 问题，实际 %+v", res.Issue)
	}
	if res.Issue.CanContinue {
		t.Fatal("内核不可用时不允许继续")
	}
}

// 订阅校验的前置分支不需要网络，必须给出可执行的结论。
func TestWizardCheckSubscriptionPreflight(t *testing.T) {
	s := wizardTestService(t)

	empty := s.WizardCheckSubscription("   ", false)
	if empty.OK || empty.Issue == nil || empty.Issue.Code != "sub_empty" {
		t.Fatalf("空地址应返回 sub_empty，实际 %+v", empty)
	}
	if empty.Issue.Reason == "" || empty.Issue.Impact == "" || empty.Issue.Fix == "" {
		t.Fatal("每个异常都必须填满 原因/影响/解决")
	}

	for _, bad := range []string{"airport.example/sub", "ftp://a.example/x", "https://"} {
		got := s.WizardCheckSubscription(bad, false)
		if got.OK {
			t.Fatalf("%q 不应通过校验", bad)
		}
		if got.Issue == nil || got.Issue.Code != "sub_format" {
			t.Fatalf("%q 应返回 sub_format，实际 %+v", bad, got.Issue)
		}
	}
}

// 已存在的订阅不重复下载、不覆盖用户配置，直接复用元信息。
func TestWizardCheckSubscriptionReusesExisting(t *testing.T) {
	s := wizardTestService(t)
	const u = "https://airport.example/api/v1/client/subscribe?token=SECRET"
	s.mu.Lock()
	s.subs = []subMeta{{URL: u, Name: "我的机场", Total: 100 << 30, Expire: 1893456000}}
	s.subInfo.Nodes = 37
	s.mu.Unlock()

	got := s.WizardCheckSubscription(u, false)
	if !got.OK || !got.Existing {
		t.Fatalf("已存在的订阅应直接复用，实际 %+v", got)
	}
	if got.Nodes != 37 || got.Name != "我的机场" {
		t.Fatalf("应复用已落盘的元信息，实际 nodes=%d name=%q", got.Nodes, got.Name)
	}
	if got.Total != 100<<30 {
		t.Fatalf("应复用流量元信息，实际 %d", got.Total)
	}
}

// 脱敏函数是日志安全的第一道闸门。
func TestMaskSubURL(t *testing.T) {
	cases := map[string]string{
		"https://airport.example/api/v1/client/subscribe?token=SECRET123": "https://airport.example/***",
		"http://1.2.3.4:8080/sub?key=abc":                                 "http://1.2.3.4:8080/***",
		"not a url":                                                       "invalid-url",
		"":                                                                "invalid-url",
	}
	for in, want := range cases {
		got := maskSubURL(in)
		if got != want {
			t.Fatalf("maskSubURL(%q) = %q，期望 %q", in, got, want)
		}
		if strings.Contains(got, "SECRET") || strings.Contains(got, "abc") {
			t.Fatalf("脱敏后仍含凭据: %q", got)
		}
	}
}

func TestSameProxyAddr(t *testing.T) {
	if !sameProxyAddr(" 127.0.0.1:7897 ", "127.0.0.1:7897") {
		t.Fatal("首尾空白应被视为同一地址")
	}
	if sameProxyAddr("127.0.0.1:7897", "127.0.0.1:7898") {
		t.Fatal("不同端口不能视为同一地址")
	}
}

// 环境体检必须如实反映权限与依赖，不允许"看起来都正常"。
func TestWizardEnvironmentReportsFacts(t *testing.T) {
	s := wizardTestService(t)
	env := s.WizardEnvironment()

	if env.OursProxyAddr == "" || !strings.HasPrefix(env.OursProxyAddr, "127.0.0.1:") {
		t.Fatalf("本程序代理地址异常: %q", env.OursProxyAddr)
	}
	if env.TUNReady && !env.Admin {
		t.Fatal("非管理员不能报告 TUN 可用")
	}
	if !env.SubscriptionReady {
		found := false
		for _, is := range env.Issues {
			if is.Code == "no_subscription" {
				found = true
			}
		}
		if !found {
			t.Fatal("没有订阅时必须给出 no_subscription 提示")
		}
	}
	for _, is := range env.Issues {
		if is.Reason == "" || is.Impact == "" || is.Fix == "" {
			t.Fatalf("环境提示字段不完整: %+v", is)
		}
	}
}
