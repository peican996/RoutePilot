package main

// 首次启动向导（onboarding wizard）。
//
// 设计原则（见 WIZARD-STATE.md）：
//
//  1. 本文件只做「检测 + 编排」，**不复制任何已有能力**。
//     所有会改变系统状态的动作都调用既有导出方法：
//     StartKernel / SetMode / SetSystemProxy / SetTUN。
//     因此系统代理快照与恢复、TUN 回滚、内核代际失效、看门狗暂停
//     等既有保证全部原样沿用，不存在第二套代理或 TUN 管理器。
//
//  2. 检测结果全部来自真实调用（kubectl 式 no-fake）：
//     订阅走 subscription.Fetch 真实下载解析；TUN 依赖查真实文件；
//     网络连通性真实发 HTTP 请求；节点延迟真实打内核 delay 接口。
//     任何一项失败都如实返回 failed/warning，绝不用默认值冒充成功。
//
//  3. 向导状态只落 phase/step/mode/network 与完成时间。
//     **不落订阅 URL**——订阅凭据在 subs.json 里已经有一份，
//     不在 app-state 里再复制一份明文。前端也不回填 URL 到向导状态。
//
//  4. 并发安全：WizardApply 用 TryLock 拒绝重入，内核启动复用
//     StartKernel 的 lifeMu 与 Manager 的原子状态检查，
//     重复点击不会造成第二个内核进程。

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"routepilot/internal/kernel"
	"routepilot/internal/subscription"
	"routepilot/internal/sysproxy"
)

// 向导主状态。与前端 WizardPhase 一一对应。
const (
	WizardPhaseNotStarted = "not_started"
	WizardPhaseInProgress = "in_progress"
	WizardPhaseApplying   = "applying"
	WizardPhaseVerifying  = "verifying"
	WizardPhaseCompleted  = "completed"
	WizardPhaseSkipped    = "skipped"
	WizardPhaseFailed     = "failed"
)

// 向导步骤。顺序即流程顺序。
const (
	WizardStepSubscribe = "subscribe"
	WizardStepMode      = "mode"
	WizardStepNetwork   = "network"
	WizardStepReview    = "review"
)

// 接管方式。
const (
	WizardNetSystemProxy = "sysproxy"
	WizardNetTUN         = "tun"
	WizardNetNone        = "none"
)

var wizardStepOrder = []string{WizardStepSubscribe, WizardStepMode, WizardStepNetwork, WizardStepReview}

func wizardStepValid(step string) bool {
	for _, s := range wizardStepOrder {
		if s == step {
			return true
		}
	}
	return false
}

// WizardIssue 是给用户看的「原因 / 影响 / 解决 / 能否继续」四元组。
// 每个异常都必须填满，前端按 Code 决定展示样式与可用动作。
type WizardIssue struct {
	Code string `json:"code"`
	// Reason 一句话说清发生了什么。
	Reason string `json:"reason"`
	// Impact 说明对用户的实际影响（不是技术后果）。
	Impact string `json:"impact"`
	// Fix 给出可执行的下一步。
	Fix string `json:"fix"`
	// CanContinue 表示带着这个问题能否继续往下走。
	CanContinue bool `json:"canContinue"`
}

// WizardInfo 是向导的对外视图，前端用它决定「要不要弹、从哪一步接上」。
type WizardInfo struct {
	Needed           bool   `json:"needed"`
	Phase            string `json:"phase"`
	Step             string `json:"step"`
	Mode             string `json:"mode"`
	Network          string `json:"network"`
	HasSubscription  bool   `json:"hasSubscription"`
	SubscriptionName string `json:"subscriptionName"`
	NodeCount        int    `json:"nodeCount"`
	KernelRunning    bool   `json:"kernelRunning"`
	KernelState      string `json:"kernelState"`
	Admin            bool   `json:"admin"`
	CompletedAt      int64  `json:"completedAt"`
}

// SubCheck 是一次订阅体检的结果。只读，不落任何东西。
type SubCheck struct {
	OK bool `json:"ok"`
	// Stage 标记失败发生在哪一层：url / format / fetch / tls / parse / nodes / ok
	Stage     string `json:"stage"`
	Message   string `json:"message"`
	Detail    string `json:"detail"`
	ElapsedMs int64  `json:"elapsedMs"`

	Name            string `json:"name"`
	Nodes           int    `json:"nodes"`
	Groups          int    `json:"groups"`
	Rules           int    `json:"rules"`
	Upload          int64  `json:"upload"`
	Download        int64  `json:"download"`
	Total           int64  `json:"total"`
	Expire          int64  `json:"expire"`
	IsNew           bool   `json:"isNew"`
	Existing        bool   `json:"existing"`
	SuggestInsecure bool   `json:"suggestInsecure"`

	Issue *WizardIssue `json:"issue"`
}

// EnvCheck 是环境体检结果（权限 / 内核 / TUN 依赖 / 系统代理占用）。
type EnvCheck struct {
	Admin             bool          `json:"admin"`
	KernelState       string        `json:"kernelState"`
	KernelRunning     bool          `json:"kernelRunning"`
	KernelVersion     string        `json:"kernelVersion"`
	MixedPort         int           `json:"mixedPort"`
	OursProxyAddr     string        `json:"oursProxyAddr"`
	TUNReady          bool          `json:"tunReady"`
	TUNMissing        []string      `json:"tunMissing"`
	SystemProxyOn     bool          `json:"systemProxyOn"`
	SystemProxyAddr   string        `json:"systemProxyAddr"`
	ForeignProxy      string        `json:"foreignProxy"`
	SubscriptionReady bool          `json:"subscriptionReady"`
	NodeCount         int           `json:"nodeCount"`
	CurrentMode       string        `json:"currentMode"`
	Issues            []WizardIssue `json:"issues"`
}

// ApplyRequest 是前端在「检查配置并启动」按下的那一次请求。
type ApplyRequest struct {
	Mode string `json:"mode"`
	// Network: sysproxy / tun / none
	Network string `json:"network"`
	// ForceSystemProxy 表示用户已知另一个程序在接管系统代理，仍要本程序接管。
	ForceSystemProxy bool `json:"forceSystemProxy"`
}

// ApplyStepResult 是单步执行结果，前端按顺序渲染真实进度。
type ApplyStepResult struct {
	ID        string `json:"id"`
	Status    string `json:"status"` // success / failed / skipped
	Message   string `json:"message"`
	ElapsedMs int64  `json:"elapsedMs"`
}

type ApplyResult struct {
	OK            bool              `json:"ok"`
	KernelStarted bool              `json:"kernelStarted"`
	KernelState   string            `json:"kernelState"`
	Mode          string            `json:"mode"`
	Network       string            `json:"network"`
	SystemProxyOn bool              `json:"systemProxyOn"`
	TUNOn         bool              `json:"tunOn"`
	Steps         []ApplyStepResult `json:"steps"`
	RolledBack    []string          `json:"rolledBack"`
	Issue         *WizardIssue      `json:"issue"`
}

// HealthCheck 是网络连通性验证结果，与「内核启动成功」严格分离。
type HealthCheck struct {
	OK        bool          `json:"ok"`
	CheckedAt int64         `json:"checkedAt"`
	KernelAPI bool          `json:"kernelApi"`
	DirectOK  bool          `json:"directOk"`
	DirectMs  int64         `json:"directMs"`
	DirectErr string        `json:"directErr"`
	ProxyOK   bool          `json:"proxyOk"`
	ProxyMs   int64         `json:"proxyMs"`
	ProxyErr  string        `json:"proxyErr"`
	ProxyAddr string        `json:"proxyAddr"`
	Node      string        `json:"node"`
	NodeDelay int           `json:"nodeDelay"`
	Issues    []WizardIssue `json:"issues"`
}

// ---------- 状态读写 ----------

// GetWizardInfo 返回向导状态，并负责「老用户迁移」。
//
// 迁移规则（硬要求：老用户不能被强制重新初始化）：
//   - 有订阅但没有向导记录 → 视为已完成，静默落盘，绝不弹窗；
//   - 有向导记录且为 completed / skipped → 不再弹；
//   - 其余（not_started / 中断在中间步骤）→ 需要展示（中断的从原步骤接上）。
func (s *CoreService) GetWizardInfo() WizardInfo {
	s.mu.RLock()
	phase := s.wizardPhase
	step := s.wizardStep
	mode := s.wizardMode
	netw := s.wizardNet
	done := s.wizardDone
	hasSub := s.subInfo.URL != "" || len(s.subs) > 0
	subName := s.subInfo.Name
	if subName == "" && hasSub {
		subName = subHostOf(s.subInfo.URL)
	}
	nodes := s.subInfo.Nodes
	s.mu.RUnlock()

	if phase == "" {
		if hasSub {
			// 老用户升级：静默标记完成。
			s.mu.Lock()
			s.wizardPhase = WizardPhaseCompleted
			s.wizardStep = WizardStepReview
			if s.wizardMode == "" {
				s.wizardMode = "rule"
			}
			s.wizardDone = time.Now().Unix()
			done = s.wizardDone
			mode = s.wizardMode
			s.mu.Unlock()
			s.saveAppState()
			phase, step = WizardPhaseCompleted, WizardStepReview
		} else {
			phase = WizardPhaseNotStarted
		}
	}
	if !wizardStepValid(step) {
		step = WizardStepSubscribe
	}
	// 订阅已就绪却还停在第一步：说明用户是加完订阅后中断的，直接推进到模式选择，
	// 避免让用户重新填一遍已经生效的订阅链接。
	if hasSub && phase == WizardPhaseInProgress && step == WizardStepSubscribe {
		step = WizardStepMode
	}

	info := WizardInfo{
		Needed:           phase != WizardPhaseCompleted && phase != WizardPhaseSkipped,
		Phase:            phase,
		Step:             step,
		Mode:             mode,
		Network:          netw,
		HasSubscription:  hasSub,
		SubscriptionName: subName,
		NodeCount:        nodes,
		Admin:            s.admin(),
		CompletedAt:      done,
	}
	if s.mgr != nil {
		st := s.mgr.Status()
		info.KernelState = string(st.State)
		info.KernelRunning = st.State == kernel.StateRunning
	}
	return info
}

// WizardStart 开始（或重新开始）向导。
func (s *CoreService) WizardStart() error {
	s.mu.Lock()
	s.wizardPhase = WizardPhaseInProgress
	if !wizardStepValid(s.wizardStep) {
		s.wizardStep = WizardStepSubscribe
	}
	s.mu.Unlock()
	s.saveAppState()
	return nil
}

// WizardSetStep 记录当前步骤，供中断后恢复。
func (s *CoreService) WizardSetStep(phase, step string) error {
	switch phase {
	case WizardPhaseInProgress, WizardPhaseApplying, WizardPhaseVerifying, WizardPhaseFailed:
	default:
		return fmt.Errorf("非法的向导阶段: %s", phase)
	}
	if !wizardStepValid(step) {
		return fmt.Errorf("非法的向导步骤: %s", step)
	}
	s.mu.Lock()
	s.wizardPhase = phase
	s.wizardStep = step
	s.mu.Unlock()
	s.saveAppState()
	return nil
}

// WizardSaveChoice 记录用户在步骤里的选择（模式 / 接管方式）。
func (s *CoreService) WizardSaveChoice(mode, network string) error {
	switch mode {
	case "", "rule", "global", "direct":
	default:
		return fmt.Errorf("非法的代理模式: %s", mode)
	}
	switch network {
	case "", WizardNetSystemProxy, WizardNetTUN, WizardNetNone:
	default:
		return fmt.Errorf("非法的接管方式: %s", network)
	}
	s.mu.Lock()
	if mode != "" {
		s.wizardMode = mode
	}
	if network != "" {
		s.wizardNet = network
	}
	s.mu.Unlock()
	s.saveAppState()
	return nil
}

// WizardComplete 标记向导完成。之后不再自动弹出。
func (s *CoreService) WizardComplete() error {
	s.mu.Lock()
	s.wizardPhase = WizardPhaseCompleted
	s.wizardStep = WizardStepReview
	s.wizardDone = time.Now().Unix()
	s.mu.Unlock()
	s.saveAppState()
	return nil
}

// WizardSkip 用户主动跳过。与完成等价（不再弹），但保留「重新配置」入口。
func (s *CoreService) WizardSkip() error {
	s.mu.Lock()
	s.wizardPhase = WizardPhaseSkipped
	s.wizardDone = time.Now().Unix()
	s.mu.Unlock()
	s.saveAppState()
	return nil
}

// WizardReset 允许老用户重新走一遍向导（设置页入口）。
// 只重置向导进度，**不碰订阅、规则、代理状态**。
func (s *CoreService) WizardReset() error {
	s.mu.Lock()
	s.wizardPhase = WizardPhaseNotStarted
	s.wizardStep = ""
	s.wizardMode = ""
	s.wizardNet = ""
	s.wizardDone = 0
	s.mu.Unlock()
	s.saveAppState()
	return nil
}

// ---------- 第一步：订阅体检 ----------

// WizardCheckSubscription 真实拉取并解析订阅，返回结构化结论。
//
// 只读：不落盘、不切换激活订阅、不重启内核。真正应用仍然走 Subscribe(),
// 保证「验证」和「应用」是两条路径——避免用验证结果冒充已生效。
func (s *CoreService) WizardCheckSubscription(rawURL string, insecure bool) SubCheck {
	start := time.Now()
	out := SubCheck{Stage: "url"}
	finish := func() SubCheck {
		out.ElapsedMs = time.Since(start).Milliseconds()
		return out
	}

	raw := strings.TrimSpace(rawURL)
	if raw == "" {
		out.Message = "订阅地址为空"
		out.Issue = &WizardIssue{
			Code: "sub_empty", Reason: "还没有填写订阅地址",
			Impact: "无法获取任何节点，代理无法工作",
			Fix:    "从机场/自建面板复制订阅链接后粘贴进来", CanContinue: true,
		}
		return finish()
	}

	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		out.Stage = "format"
		out.Message = "订阅地址格式不正确"
		out.Issue = &WizardIssue{
			Code: "sub_format", Reason: "这不像一个订阅链接（需要以 http:// 或 https:// 开头）",
			Impact: "无法发起下载", Fix: "回到机场面板重新复制「Clash 订阅」链接，注意不要复制到网页地址", CanContinue: true,
		}
		return finish()
	}

	// 已经是现有订阅：直接复用已落盘的元信息，不重复下载、不覆盖用户配置。
	s.mu.RLock()
	var existing *subMeta
	for i := range s.subs {
		if strings.EqualFold(strings.TrimSpace(s.subs[i].URL), raw) {
			m := s.subs[i]
			existing = &m
			break
		}
	}
	// 节点/组/规则数由内核侧统计，和订阅列表一起在同一把锁内取，
	// 避免与 3 秒轮询的写入构成数据竞争。
	curNodes, curGroups, curRules := s.subInfo.Nodes, s.subInfo.Groups, s.subInfo.Rules
	s.mu.RUnlock()
	if existing != nil {
		out.OK = true
		out.Stage = "ok"
		out.Existing = true
		out.Name = existing.Name
		if out.Name == "" {
			out.Name = subHostOf(raw)
		}
		out.Nodes = curNodes
		out.Groups = curGroups
		out.Rules = curRules
		out.Upload, out.Download, out.Total, out.Expire = existing.Upload, existing.Download, existing.Total, existing.Expire
		out.Message = "这个订阅已经添加过了，直接沿用现有配置"
		return finish()
	}

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	// insecure 只在用户显式勾选"忽略证书校验"后为 true；
	// 默认严格校验，避免把校验失败当成正常路径。
	res, err := subscription.Fetch(ctx, raw, insecure)
	if err != nil {
		// 不打印 URL（可能含 token）；只记录阶段与错误本身。
		s.dbg("wizard: 订阅校验失败 host=%s err=%v", maskSubURL(raw), err)
		msg := err.Error()
		lower := strings.ToLower(msg)
		if errors.Is(err, context.DeadlineExceeded) || strings.Contains(lower, "timeout") || strings.Contains(msg, "超时") {
			out.Stage = "fetch"
			out.Message = "下载超时"
			out.Issue = &WizardIssue{
				Code: "sub_timeout", Reason: "订阅服务器在 45 秒内没有返回内容",
				Impact: "拿不到节点，本次配置无法继续",
				Fix:    "检查本机网络是否正常；若机场域名被墙，可先换网络或稍后重试", CanContinue: true,
			}
			return finish()
		}
		if strings.Contains(msg, "证书") || strings.Contains(lower, "x509") || strings.Contains(lower, "certificate") {
			out.Stage = "tls"
			out.Message = "订阅证书校验失败"
			out.SuggestInsecure = true
			out.Issue = &WizardIssue{
				Code: "sub_tls", Reason: "订阅服务器使用了自签名或不受信任的证书",
				Impact: "无法安全地下载订阅内容",
				Fix:    "确认这是你自己的自建面板后，可勾选「忽略证书校验」后重试；公共机场不要勾选", CanContinue: true,
			}
			return finish()
		}
		out.Stage = "fetch"
		out.Message = "下载订阅失败"
		out.Detail = msg
		out.Issue = &WizardIssue{
			Code: "sub_fetch", Reason: msg,
			Impact: "拿不到节点列表",
			Fix:    "确认链接没有过期、没有多复制字符；仍有问题请联系机场", CanContinue: true,
		}
		return finish()
	}

	if len(res.Nodes) == 0 {
		out.Stage = "nodes"
		out.Message = "订阅里没有可用节点"
		out.Detail = fmt.Sprintf("解析格式 %s，节点 0 个", res.Format)
		out.Issue = &WizardIssue{
			Code: "sub_no_nodes", Reason: "订阅内容解析成功，但里面没有任何代理节点",
			Impact: "没有可用出口，开了代理也上不了外网",
			Fix:    "确认订阅套餐没有过期、复制的是 Clash 格式订阅而非普通网页链接", CanContinue: true,
		}
		return finish()
	}

	out.OK = true
	out.Stage = "ok"
	out.IsNew = true
	out.Nodes = len(res.Nodes)
	out.Groups = len(res.Groups)
	out.Rules = res.Rules
	out.Upload, out.Download, out.Total, out.Expire = res.Upload, res.Download, res.Total, res.Expire
	out.Name = res.Name
	if out.Name == "" {
		out.Name = subHostOf(raw)
	}
	out.Message = fmt.Sprintf("订阅可用，解析到 %d 个节点", out.Nodes)
	return finish()
}

// WizardSubscribe 应用订阅（新订阅专用，支持"忽略证书校验"）。
//
// 刻意不复制 subscribe() 的业务逻辑：这里只复用它的两半
// （fetchSubscription + applySubscriptionExpect），落盘、内核重载、
// 多订阅列表维护等行为完全一致。已有的 subscribe() 一行未改。
func (s *CoreService) WizardSubscribe(rawURL string, insecure bool) error {
	raw := strings.TrimSpace(rawURL)
	if raw == "" {
		return fmt.Errorf("订阅地址为空")
	}
	if u, err := url.Parse(raw); err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return fmt.Errorf("订阅地址格式不正确")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	res, err := fetchSubscription(ctx, raw, insecure)
	if err != nil {
		s.mu.Lock()
		s.subInfo.Error = err.Error()
		s.mu.Unlock()
		return err
	}
	// expectActive 为空：向导场景是"新增并激活"，不存在中途被切换到别的订阅。
	return s.applySubscriptionExpect(raw, res, "")
}

// ---------- 第三步：环境体检 ----------

// WizardEnvironment 汇总接管前必须知道的环境事实。
func (s *CoreService) WizardEnvironment() EnvCheck {
	s.mu.RLock()
	mixed := s.mixedPort
	hasSub := s.subInfo.URL != "" || len(s.subs) > 0
	nodes := s.subInfo.Nodes
	mode := s.mode
	s.mu.RUnlock()

	env := EnvCheck{
		Admin:             s.admin(),
		MixedPort:         mixed,
		OursProxyAddr:     fmt.Sprintf("127.0.0.1:%d", mixed),
		SubscriptionReady: hasSub && nodes > 0,
		NodeCount:         nodes,
		CurrentMode:       mode,
	}
	if s.mgr != nil {
		st := s.mgr.Status()
		env.KernelState = string(st.State)
		env.KernelRunning = st.State == kernel.StateRunning
	}
	if env.KernelRunning {
		env.KernelVersion = s.cachedVersion()
	}

	addr, on := sysproxy.Current()
	env.SystemProxyOn = on
	env.SystemProxyAddr = addr
	if on && !sameProxyAddr(addr, env.OursProxyAddr) {
		env.ForeignProxy = addr
	}

	// TUN 依赖：wintun.dll 必须已经释放到数据目录（Boot 时 EnsureAux 写入）。
	var missing []string
	for _, name := range []string{"wintun.dll"} {
		if !fileExists(filepath.Join(dataDir(), name)) && !fileExists(filepath.Join(dataDir(), "bin", name)) {
			missing = append(missing, name)
		}
	}
	env.TUNMissing = missing
	env.TUNReady = env.Admin && len(missing) == 0

	// 逐项生成提示。顺序即用户最可能踩坑的顺序。
	if !env.Admin {
		env.Issues = append(env.Issues, WizardIssue{
			Code: "no_admin", Reason: "当前不是管理员权限",
			Impact: "TUN 模式（接管所有程序）不可用，只能用系统代理",
			Fix:    "继续用系统代理即可；确实需要 TUN 时点「以管理员重启」", CanContinue: true,
		})
	} else if len(missing) > 0 {
		env.Issues = append(env.Issues, WizardIssue{
			Code: "tun_dep_missing", Reason: "缺少 TUN 驱动文件：" + strings.Join(missing, "、"),
			Impact: "TUN 模式无法创建虚拟网卡",
			Fix:    "重新启动一次程序会释放驱动；仍失败请检查数据目录是否可写", CanContinue: true,
		})
	}
	if env.ForeignProxy != "" {
		env.Issues = append(env.Issues, WizardIssue{
			Code: "foreign_proxy", Reason: "系统代理已被另一个程序接管（" + env.ForeignProxy + "）",
			Impact: "继续接管会覆盖它的设置；本程序退出时会尽量还原",
			Fix:    "先退出那个代理软件，或明确选择「覆盖接管」", CanContinue: true,
		})
	}
	if !env.SubscriptionReady {
		env.Issues = append(env.Issues, WizardIssue{
			Code: "no_subscription", Reason: "还没有可用的订阅",
			Impact: "没有出口节点，接管后仍然无法访问外网",
			Fix:    "返回第一步添加订阅", CanContinue: true,
		})
	}
	return env
}

// ---------- 第四步：应用配置 ----------

// WizardApply 把用户选择一次性落到系统上。
//
// 顺序：确保内核运行 → 设置代理模式 → 建立网络接管。
// 每一步都记录真实结果；失败时不谎报成功，并把「本次自己做的改动」回滚。
// 网络连通性不在这里判定（由 WizardVerify 单独做）——避免
// 「内核起来了」被当成「网络通了」。
func (s *CoreService) WizardApply(req ApplyRequest) (ApplyResult, error) {
	res := ApplyResult{Mode: req.Mode, Network: req.Network}

	// 拒绝重入：重复点击「开始配置」不会产生第二个并发启动流程。
	if !s.wizardApplyMu.TryLock() {
		return res, fmt.Errorf("配置正在应用中，请稍候")
	}
	defer s.wizardApplyMu.Unlock()

	switch req.Mode {
	case "rule", "global":
	default:
		return res, fmt.Errorf("非法的代理模式: %s", req.Mode)
	}
	switch req.Network {
	case WizardNetSystemProxy, WizardNetTUN, WizardNetNone:
	default:
		return res, fmt.Errorf("非法的接管方式: %s", req.Network)
	}

	step := func(id, status, msg string, started time.Time) {
		res.Steps = append(res.Steps, ApplyStepResult{
			ID: id, Status: status, Message: msg,
			ElapsedMs: time.Since(started).Milliseconds(),
		})
	}

	// ---- 1. 内核 ----
	t := time.Now()
	startedByUs := false
	if s.mgr == nil {
		step("kernel", "failed", "内核管理器未初始化", t)
		res.Issue = &WizardIssue{
			Code: "kernel_unavailable", Reason: "内核组件尚未初始化完成",
			Impact: "任何代理功能都不可用", Fix: "重启程序后重试；若反复出现请查看日志页", CanContinue: false,
		}
		return res, nil
	}
	st := s.mgr.Status()
	switch st.State {
	case kernel.StateRunning:
		step("kernel", "success", "内核已在运行（未重复启动）", t)
	case kernel.StateStarting:
		// 等它自己起来，不要插一次启动。
		if err := s.waitKernelState(kernel.StateRunning, 30*time.Second); err != nil {
			step("kernel", "failed", "内核启动超时："+err.Error(), t)
			res.Issue = &WizardIssue{
				Code: "kernel_starting_timeout", Reason: "内核进程存在但控制接口在 30 秒内没有就绪",
				Impact: "无法继续配置代理", Fix: "点「重试」；仍失败请在日志页查看内核报错", CanContinue: false,
			}
			res.KernelState = string(s.mgr.Status().State)
			return res, nil
		}
		step("kernel", "success", "内核已就绪", t)
	case kernel.StateStopping:
		step("kernel", "failed", "内核正在停止", t)
		res.Issue = &WizardIssue{
			Code: "kernel_busy", Reason: "内核正在停止过程中",
			Impact: "此时启动会与停止流程冲突", Fix: "等 2 秒后点「重试」", CanContinue: false,
		}
		res.KernelState = string(st.State)
		return res, nil
	default:
		if err := s.StartKernel(); err != nil {
			if errors.Is(err, kernel.ErrAlreadyRunning) {
				step("kernel", "success", "内核已在运行（未重复启动）", t)
			} else {
				step("kernel", "failed", "内核启动失败："+err.Error(), t)
				res.Issue = &WizardIssue{
					Code: "kernel_start_failed", Reason: err.Error(),
					Impact: "代理未生效，系统仍处于未接管状态",
					Fix:    "点「重试」；若持续失败请到日志页查看内核输出，或检查安全软件是否拦截", CanContinue: false,
				}
				res.KernelState = string(s.mgr.Status().State)
				return res, nil
			}
		} else {
			startedByUs = true
			step("kernel", "success", "内核已启动", t)
		}
	}
	res.KernelStarted = startedByUs
	res.KernelState = string(s.mgr.Status().State)
	if res.KernelState != string(kernel.StateRunning) {
		res.Issue = &WizardIssue{
			Code: "kernel_not_running", Reason: "内核未能进入运行状态（" + res.KernelState + "）",
			Impact: "后续代理设置不会生效", Fix: "点「重试」", CanContinue: false,
		}
		return res, nil
	}

	// ---- 2. 代理模式 ----
	t = time.Now()
	s.mu.RLock()
	curMode := s.mode
	s.mu.RUnlock()
	if curMode == req.Mode {
		step("mode", "success", "已是"+wizardModeLabel(req.Mode)+"（未改动）", t)
	} else if err := s.SetMode(req.Mode); err != nil {
		step("mode", "failed", "切换模式失败："+err.Error(), t)
		res.Issue = &WizardIssue{
			Code: "mode_failed", Reason: err.Error(),
			Impact: "流量仍按原模式分发", Fix: "点「重试」，或稍后在「节点」页手动切换", CanContinue: true,
		}
		res.Mode = curMode
		return res, nil
	} else {
		step("mode", "success", "已切换为"+wizardModeLabel(req.Mode), t)
	}

	// ---- 3. 网络接管 ----
	t = time.Now()
	// 接管目标的地址只在这里算一次：中间可能因为内核重启而换端口，
	// 但校验和提示必须用同一个值，否则会出现"提示 A 校验 B"。
	oursAddr := fmt.Sprintf("127.0.0.1:%d", s.currentMixedPort())
	switch req.Network {
	case WizardNetNone:
		step("network", "skipped", "按选择跳过接管，完成后需在设置页手动开启", t)
		res.Network = WizardNetNone

	case WizardNetSystemProxy:
		s.mu.RLock()
		tunOn := s.tunOn
		s.mu.RUnlock()
		if tunOn {
			step("network", "failed", "TUN 正在接管，系统代理不可用", t)
			res.Issue = &WizardIssue{
				Code: "tun_conflict", Reason: "当前 TUN 已接管全部流量",
				Impact: "同时开系统代理会导致流量被代理两遍",
				Fix:    "先在设置页关闭 TUN，或改选 TUN 方式", CanContinue: false,
			}
			return res, nil
		}
		cur, on := sysproxy.Current()
		// 已经指向本程序：直接认为接管完成，不重复调用 SetSystemProxy(true)。
		// 重复开启会再写一次注册表；本程序对"原始配置快照"的语义很敏感
		// （快照只在首次接管时采集），能不动就不动。
		if on && sameProxyAddr(cur, oursAddr) {
			res.SystemProxyOn = true
			step("network", "success", "系统代理已指向本程序（未重复设置）", t)
			break
		}
		if on && !req.ForceSystemProxy {
			step("network", "failed", "系统代理被其他程序占用："+cur, t)
			res.Issue = &WizardIssue{
				Code: "foreign_proxy", Reason: "系统代理正指向另一个程序（" + cur + "）",
				Impact: "继续会覆盖那个程序的设置（本程序退出时会尝试还原）",
				Fix:    "先退出那个代理软件；或勾选「覆盖接管」再试", CanContinue: true,
			}
			return res, nil
		}
		if err := s.SetSystemProxy(true); err != nil {
			step("network", "failed", "设置系统代理失败："+err.Error(), t)
			res.Issue = &WizardIssue{
				Code: "sysproxy_failed", Reason: err.Error(),
				Impact: "浏览器等程序不会走代理",
				Fix:    "点「重试」；若被安全软件拦截请先放行", CanContinue: true,
			}
			return res, nil
		}
		// 校验真实结果，而不是相信调用没报错。
		// 端口以"当前实际端口"为准：内核启动后可能做过端口校正，
		// 用启动前算出的固定值会把正常情况误判成失败。
		ok, matched := s.waitSystemProxy(3 * time.Second)
		res.SystemProxyOn = ok
		if !ok {
			// 回滚：本次是向导开的，必须关掉，不能留下"显示开着实际不通"的状态。
			_ = s.SetSystemProxy(false)
			res.RolledBack = append(res.RolledBack, "系统代理")
			step("network", "failed", "系统代理未生效（注册表未指向本程序端口）", t)
			res.Issue = &WizardIssue{
				Code: "sysproxy_verify_failed", Reason: fmt.Sprintf("设置已提交，但系统代理没有指向 127.0.0.1:%d", s.currentMixedPort()),
				Impact: "看起来开着代理，实际流量没走代理",
				Fix:    "已自动回滚。请点「重试」，或检查是否有安全软件改写了代理设置", CanContinue: true,
			}
			return res, nil
		}
		step("network", "success", "系统代理已接管（"+matched+"）", t)

	case WizardNetTUN:
		if !s.admin() {
			step("network", "failed", "缺少管理员权限", t)
			res.Issue = &WizardIssue{
				Code: "tun_no_admin", Reason: "TUN 需要创建虚拟网卡，必须管理员权限",
				Impact: "无法接管所有程序，只能用系统代理",
				Fix:    "改用系统代理；或点「以管理员重启」后重新走这一步", CanContinue: true,
			}
			return res, nil
		}
		missing := missingTunDeps()
		if len(missing) > 0 {
			step("network", "failed", "TUN 依赖缺失："+strings.Join(missing, "、"), t)
			res.Issue = &WizardIssue{
				Code: "tun_dep_missing", Reason: "缺少 TUN 驱动文件：" + strings.Join(missing, "、"),
				Impact: "无法创建虚拟网卡，TUN 启动会失败",
				Fix:    "重启程序以重新释放驱动；或改用系统代理", CanContinue: true,
			}
			return res, nil
		}
		if err := s.SetTUN(true); err != nil {
			// SetTUN 内部已有完整回滚；这里再做一次兜底确认，绝不留下半开状态。
			if s.TUNState() {
				_ = s.SetTUN(false)
				res.RolledBack = append(res.RolledBack, "TUN")
			}
			step("network", "failed", "TUN 启动失败："+err.Error(), t)
			res.Issue = &WizardIssue{
				Code: "tun_failed", Reason: err.Error(),
				Impact: "本次未接管流量；系统代理已恢复到配置前的状态",
				Fix:    "点「重试」；若反复失败请改用系统代理，或检查安全软件是否拦截虚拟网卡", CanContinue: true,
			}
			res.SystemProxyOn = s.SystemProxyState()
			res.TUNOn = s.TUNState()
			return res, nil
		}
		if !s.TUNState() {
			step("network", "failed", "TUN 状态未生效", t)
			res.Issue = &WizardIssue{
				Code: "tun_verify_failed", Reason: "TUN 调用返回成功，但状态仍为关闭",
				Impact: "流量没有被接管",
				Fix:    "点「重试」；仍失败请改用系统代理", CanContinue: true,
			}
			return res, nil
		}
		step("network", "success", "TUN 已接管全部流量", t)
	}

	res.SystemProxyOn = s.SystemProxyState()
	res.TUNOn = s.TUNState()
	res.OK = true
	return res, nil
}

// ---------- 网络验证 ----------

// WizardVerify 真实发起网络请求，判断「能不能上网」。
//
// 刻意与 WizardApply 分离：内核进程活着只说明配置被接受，
// 不代表代理链路通。这里做三件事：
//  1. 打内核控制接口（API 是否可用）
//  2. 直连基线（排除"本机根本没网"）
//  3. 走本地代理端口发请求（真正的代理链路）
func (s *CoreService) WizardVerify() HealthCheck {
	h := HealthCheck{CheckedAt: time.Now().Unix()}
	h.ProxyAddr = fmt.Sprintf("127.0.0.1:%d", s.currentMixedPort())

	if s.api != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		_, err := s.api.Version(ctx)
		cancel()
		h.KernelAPI = err == nil
	}
	if !h.KernelAPI {
		h.Issues = append(h.Issues, WizardIssue{
			Code: "kernel_api_down", Reason: "内核控制接口无响应",
			Impact: "无法确认代理是否在工作",
			Fix:    "在顶栏重新启动内核后重试", CanContinue: false,
		})
	}

	// 直连基线：不经任何代理。
	h.DirectOK, h.DirectMs, h.DirectErr = probeConnectivity(nil, 4*time.Second)

	// 代理链路：显式走本地混合端口。
	px, err := url.Parse("http://" + h.ProxyAddr)
	if err != nil {
		h.ProxyErr = err.Error()
	} else {
		h.ProxyOK, h.ProxyMs, h.ProxyErr = probeConnectivity(px, 7*time.Second)
	}

	if h.DirectOK && !h.ProxyOK {
		h.Issues = append(h.Issues, WizardIssue{
			Code: "proxy_path_failed", Reason: "本机可以上网，但走代理不通（" + firstNonEmpty(h.ProxyErr, "连接被拒绝") + "）",
			Impact: "开了代理的程序会打不开网页",
			Fix:    "在「节点」页测速并换一个节点；或检查订阅是否过期", CanContinue: true,
		})
	} else if !h.DirectOK && !h.ProxyOK {
		h.Issues = append(h.Issues, WizardIssue{
			Code: "offline", Reason: "直连和代理都不通",
			Impact: "本机网络本身可能有问题",
			Fix:    "先确认没开代理时能否上网（Wi-Fi/网线、需不需要登录认证）", CanContinue: true,
		})
	}

	// 当前出口节点延迟（真实打内核 delay 接口）。取不到就如实留空。
	if names, active := s.QuickNodes(1); active != "" {
		h.Node = active
		if len(names) > 0 {
			h.NodeDelay = s.TestNode(active)
		}
	}

	h.OK = h.KernelAPI && h.ProxyOK
	if h.OK && h.NodeDelay <= 0 && h.Node != "" {
		h.Issues = append(h.Issues, WizardIssue{
			Code: "node_delay_unknown", Reason: "当前节点 " + h.Node + " 延迟测试未通过",
			Impact: "能连通但速度可能不稳定",
			Fix:    "在「节点」页测速后挑一个延迟低的", CanContinue: true,
		})
	}
	return h
}

// ---------- 内部工具 ----------

var probeURLs = []string{
	"http://connect.rom.miui.com/generate_204",
	"http://www.baidu.com/",
}

// probeConnectivity 依次尝试探测地址，任一成功即返回。
// proxy 为 nil 表示直连（不读取系统代理环境变量）。
func probeConnectivity(proxy *url.URL, timeout time.Duration) (bool, int64, string) {
	tr := &http.Transport{
		Proxy:             nil,
		DisableKeepAlives: true,
		DialContext:       (&net.Dialer{Timeout: 3 * time.Second}).DialContext,
	}
	if proxy != nil {
		tr.Proxy = http.ProxyURL(proxy)
	}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: timeout, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}

	var lastErr string
	start := time.Now()
	for _, u := range probeURLs {
		req, err := http.NewRequest(http.MethodGet, u, nil)
		if err != nil {
			lastErr = err.Error()
			continue
		}
		req.Header.Set("User-Agent", "RoutePilot/wizard")
		resp, err := client.Do(req)
		if err != nil {
			lastErr = err.Error()
			continue
		}
		_ = resp.Body.Close()
		if resp.StatusCode >= 200 && resp.StatusCode < 400 {
			return true, time.Since(start).Milliseconds(), ""
		}
		lastErr = fmt.Sprintf("%s 返回 HTTP %d", u, resp.StatusCode)
	}
	if lastErr == "" {
		lastErr = "无可用探测地址"
	}
	return false, time.Since(start).Milliseconds(), lastErr
}

// waitKernelState 轮询等待内核进入目标状态。
func (s *CoreService) waitKernelState(target kernel.State, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if s.mgr == nil {
			return fmt.Errorf("内核管理器不可用")
		}
		if s.mgr.Status().State == target {
			return nil
		}
		time.Sleep(200 * time.Millisecond)
	}
	return fmt.Errorf("等待 %s 超时", target)
}

// waitSystemProxy 轮询确认注册表真的指向本程序端口。
// 每轮都重新读当前端口：内核启动后的端口校正可能改变它，
// 用一个固定的旧值校验会把正常情况误判成失败。
func (s *CoreService) waitSystemProxy(timeout time.Duration) (bool, string) {
	deadline := time.Now().Add(timeout)
	for {
		expect := fmt.Sprintf("127.0.0.1:%d", s.currentMixedPort())
		addr, on := sysproxy.Current()
		if on && expect != "127.0.0.1:0" && sameProxyAddr(addr, expect) {
			return true, addr
		}
		if time.Now().After(deadline) {
			return false, ""
		}
		time.Sleep(150 * time.Millisecond)
	}
}

func (s *CoreService) currentMixedPort() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.mixedPort
}

// sameProxyAddr 比较代理地址，忽略大小写与首尾空白。
func sameProxyAddr(a, b string) bool {
	return strings.EqualFold(strings.TrimSpace(a), strings.TrimSpace(b))
}

func fileExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && !st.IsDir()
}

func missingTunDeps() []string {
	var missing []string
	for _, name := range []string{"wintun.dll"} {
		if !fileExists(filepath.Join(dataDir(), name)) && !fileExists(filepath.Join(dataDir(), "bin", name)) {
			missing = append(missing, name)
		}
	}
	return missing
}

func wizardModeLabel(mode string) string {
	switch mode {
	case "global":
		return "全局模式"
	case "direct":
		return "直连模式"
	default:
		return "规则模式"
	}
}

func firstNonEmpty(list ...string) string {
	for _, s := range list {
		if strings.TrimSpace(s) != "" {
			return s
		}
	}
	return ""
}

// maskSubURL 把订阅地址里的凭据替换掉，任何日志/错误详情都只能用它。
// 保留 scheme://host，便于定位是哪个机场；path 与 query 一律打码。
func maskSubURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return "invalid-url"
	}
	return u.Scheme + "://" + u.Host + "/***"
}

// subHostOf 取订阅主机名，用于展示（不含 path/token）。
func subHostOf(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return ""
	}
	return u.Host
}
