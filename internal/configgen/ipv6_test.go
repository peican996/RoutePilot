package configgen

import (
	"bytes"
	"net"
	"testing"
	"time"
)

// 订阅 DNS 的 ipv6 默认是 true；本机 IPv6 出口不可达时必须：
// 1) 规则最前面出现熔断（且排在进程分流之前）；2) DNS 不再下发 AAAA；
// 3) 顶层 ipv6 保持开启，让 TUN 继续接管 IPv6 以便熔断能命中。
func TestBuildIPv6GuardWhenUnreachable(t *testing.T) {
	base := map[string]any{
		"ipv6":  false, // 订阅写成 false 也要被顶回 true（TUN 需接管 IPv6）
		"rules": []any{"DOMAIN-SUFFIX,corp.example,PROXY", "MATCH,PROXY"},
		"dns": map[string]any{
			"enable": true,
			"ipv6":   true,
		},
		"proxy-groups": []any{
			map[string]any{"name": "节点选择", "type": "select", "proxies": []any{"NodeA"}},
		},
	}
	cfg := Build(Options{
		Base:            base,
		Tun:             true,
		ProcessRules:    true,
		IPv6Unreachable: true,
	})

	rules, _ := cfg["rules"].([]any)
	guard := ipv6GuardRules()
	if len(rules) < len(guard)+1 {
		t.Fatalf("规则数量不足: %v", rules)
	}
	for i, want := range guard {
		if got, _ := rules[i].(string); got != want {
			t.Fatalf("第 %d 条应为 IPv6 熔断规则 %q，实际 %q", i, want, got)
		}
	}
	// 熔断必须排在进程分流之前，否则 pp-direct 先把连接放走。
	if got, _ := rules[len(guard)].(string); got != "RULE-SET,pp-direct,DIRECT" {
		t.Fatalf("熔断规则之后应紧跟进程直连规则，实际 %q", got)
	}

	dns, _ := cfg["dns"].(map[string]any)
	if dns["ipv6"] != false {
		t.Fatalf("IPv6 不可达时 DNS 应关闭 AAAA 下发，实际 ipv6=%v", dns["ipv6"])
	}
	if cfg["ipv6"] != true {
		t.Fatalf("TUN 开启且 IPv6 不可达时顶层 ipv6 应为 true，实际 %v", cfg["ipv6"])
	}

	// 不能改到订阅原始配置。
	baseDNS, _ := base["dns"].(map[string]any)
	if baseDNS["ipv6"] != true {
		t.Fatalf("Base 的 dns.ipv6 被改写: %v", baseDNS["ipv6"])
	}
	if base["ipv6"] != false {
		t.Fatalf("Base 的顶层 ipv6 被改写: %v", base["ipv6"])
	}
}

// 探测到 IPv6 可用（或未启用熔断）时不得注入任何 IPv6 规则，订阅字段原样保留。
func TestBuildIPv6GuardOffByDefault(t *testing.T) {
	base := map[string]any{
		"ipv6":  false,
		"rules": []any{"MATCH,PROXY"},
		"dns": map[string]any{
			"enable": true,
			"ipv6":   true,
		},
	}
	cfg := Build(Options{Base: base, Tun: true})

	rules, _ := cfg["rules"].([]any)
	for _, r := range rules {
		if s, ok := r.(string); ok && len(s) >= 11 && s[:11] == "IP-CIDR6,::" {
			t.Fatalf("IPv6 可达时不应注入熔断规则: %s", s)
		}
	}
	dns, _ := cfg["dns"].(map[string]any)
	if dns["ipv6"] != true {
		t.Fatalf("IPv6 可达时不应改动 dns.ipv6，实际 %v", dns["ipv6"])
	}
	if cfg["ipv6"] != false {
		t.Fatalf("IPv6 可达时不应改动顶层 ipv6，实际 %v", cfg["ipv6"])
	}
}

// 没有订阅（Base 为空）走默认 DNS 时也要能熔断：默认 DNS 本就是 ipv6:false。
func TestBuildIPv6GuardWithoutBase(t *testing.T) {
	cfg := Build(Options{Tun: true, IPv6Unreachable: true})

	rules, _ := cfg["rules"].([]any)
	if len(rules) == 0 {
		t.Fatal("应生成默认规则")
	}
	for i, want := range ipv6GuardRules() {
		if got, _ := rules[i].(string); got != want {
			t.Fatalf("默认规则第 %d 条应为 %q，实际 %q", i, want, got)
		}
	}
	dns, _ := cfg["dns"].(map[string]any)
	if dns["ipv6"] != false {
		t.Fatalf("默认 DNS 的 ipv6 应为 false，实际 %v", dns["ipv6"])
	}
	if cfg["ipv6"] != true {
		t.Fatalf("TUN 开启时顶层 ipv6 应为 true，实际 %v", cfg["ipv6"])
	}
}

// 只有 2000::/3 才算公网 IPv6；TUN 的 ULA 地址不能被当成探测目标。
func TestHasGlobalIPv6(t *testing.T) {
	cases := []struct {
		ip   string
		want bool
	}{
		{"2409:8a55:d282:6c40::1", true},
		{"2408:400a:7c1:7804::1", true},
		{"2001:db8::1", true},
		{"fdfe:dcba:9876::1", false}, // TUN ULA
		{"fc00::1", false},
		{"fe80::1", false},
		{"::1", false},
		{"28.0.0.1", false},
		{"2409:8a55::1", true},
	}
	for _, c := range cases {
		ip := net.ParseIP(c.ip)
		if ip == nil {
			t.Fatalf("用例 IP 非法: %s", c.ip)
		}
		if got := hasGlobalIPv6(ip); got != c.want {
			t.Fatalf("hasGlobalIPv6(%s) = %v，期望 %v", c.ip, got, c.want)
		}
	}
	if hasGlobalIPv6(nil) {
		t.Fatal("nil 地址不应判为公网 IPv6")
	}
}

// 探测编排逻辑：TCP/DNS 的短路顺序、多网卡回退、预算耗尽都要确定可控。
func TestProbeIPv6Reachable(t *testing.T) {
	ok := func(int, string, time.Duration) bool { return true }
	no := func(int, string, time.Duration) bool { return false }
	const budget = time.Second
	cands := []ipv6ProbeInterface{{Index: 18, Name: "以太网"}}
	targets := []string{"[2400:3200::1]:443", "[2402:4e00::]:443"}

	t.Run("无候选接口直接不可达", func(t *testing.T) {
		called := false
		got := probeIPv6Reachable(budget, nil, targets, ipv6DNSProbeTarget,
			func(int, string, time.Duration) bool { called = true; return true }, ok)
		if got || called {
			t.Fatalf("无候选接口不应发起探测: got=%v called=%v", got, called)
		}
	})

	t.Run("TCP 首个成功即短路", func(t *testing.T) {
		tcpCalls, dnsCalls := 0, 0
		got := probeIPv6Reachable(budget, cands, targets, ipv6DNSProbeTarget,
			func(_ int, addr string, _ time.Duration) bool { tcpCalls++; return true },
			func(int, string, time.Duration) bool { dnsCalls++; return true })
		if !got || tcpCalls != 1 || dnsCalls != 0 {
			t.Fatalf("期望 TCP 命中一次即返回: got=%v tcp=%d dns=%d", got, tcpCalls, dnsCalls)
		}
	})

	t.Run("TCP 全失败由 DNS 兜底", func(t *testing.T) {
		tcpCalls, dnsCalls := 0, 0
		got := probeIPv6Reachable(budget, cands, targets, ipv6DNSProbeTarget,
			func(int, string, time.Duration) bool { tcpCalls++; return false },
			func(_ int, addr string, _ time.Duration) bool {
				dnsCalls++
				return addr == ipv6DNSProbeTarget
			})
		if !got || tcpCalls != 2 || dnsCalls != 1 {
			t.Fatalf("期望 TCP 两次失败后 DNS 成功: got=%v tcp=%d dns=%d", got, tcpCalls, dnsCalls)
		}
	})

	t.Run("首网卡全失败回退第二张网卡", func(t *testing.T) {
		two := []ipv6ProbeInterface{{Index: 1, Name: "A"}, {Index: 2, Name: "B"}}
		got := probeIPv6Reachable(budget, two, targets, ipv6DNSProbeTarget,
			func(ifIndex int, _ string, _ time.Duration) bool { return ifIndex == 2 },
			no)
		if !got {
			t.Fatal("第二张网卡可用时应判定可达")
		}
	})

	t.Run("全部失败判定不可达", func(t *testing.T) {
		if probeIPv6Reachable(budget, cands, targets, ipv6DNSProbeTarget, no, no) {
			t.Fatal("全部探测失败应为不可达")
		}
	})

	t.Run("预算耗尽不再继续尝试", func(t *testing.T) {
		calls := 0
		got := probeIPv6Reachable(10*time.Millisecond, cands, targets, ipv6DNSProbeTarget,
			func(int, string, time.Duration) bool { calls++; time.Sleep(20 * time.Millisecond); return false },
			ok)
		if got {
			t.Fatal("预算耗尽后不应判定可达")
		}
		if calls != 1 {
			t.Fatalf("预算耗尽后不应再拨号，实际调用了 %d 次", calls)
		}
	})
}

// DNS 探测包必须符合 RFC 1035 的最小查询格式。
func TestBuildDNSQueryA(t *testing.T) {
	got := buildDNSQueryA("www.aliyundrive.com")
	want := []byte{
		0x52, 0x50, // ID
		0x01, 0x00, // RD
		0x00, 0x01, 0, 0, 0, 0, 0, 0, // QDCOUNT=1，其余为 0
		3, 'w', 'w', 'w',
		11, 'a', 'l', 'i', 'y', 'u', 'n', 'd', 'r', 'i', 'v', 'e',
		3, 'c', 'o', 'm',
		0,          // 根标签
		0x00, 0x01, // QTYPE=A
		0x00, 0x01, // QCLASS=IN
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("DNS 查询包不符:\n got=%v\nwant=%v", got, want)
	}
}

// 缓存语义：TTL 内复用上一次结果，过期后重探；探测本身用桩替换避免依赖外网。
func TestIPv6UnreachableCache(t *testing.T) {
	orig := probeHostIPv6
	t.Cleanup(func() {
		probeHostIPv6 = orig
		resetIPv6ProbeCache()
	})
	resetIPv6ProbeCache()

	calls := 0
	reachable := false
	probeHostIPv6 = func(time.Duration) bool {
		calls++
		return reachable
	}

	if !IPv6Unreachable() {
		t.Fatal("探测不可达时应返回 true")
	}
	if !IPv6Unreachable() {
		t.Fatal("缓存期内结果应保持一致")
	}
	if calls != 1 {
		t.Fatalf("缓存期内不应重复探测，实际探测 %d 次", calls)
	}

	// 模拟缓存过期：把时间戳往前拨超过 TTL，并改为可达。
	ipv6ProbeMu.Lock()
	ipv6ProbeAt = time.Now().Add(-ipv6ProbeCacheTTL - time.Second)
	ipv6ProbeMu.Unlock()
	reachable = true
	if IPv6Unreachable() {
		t.Fatal("网络恢复后重新探测应返回可达")
	}
	if calls != 2 {
		t.Fatalf("缓存过期应触发重新探测，实际探测 %d 次", calls)
	}
}
