package configgen

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 订阅里这些字段会绕过 bind-address 额外开放监听面（控制端 TLS/unix/pipe、
// DNS-over-HTTPS 服务、CORS 策略、TLS 证书、geo 数据源），必须一律剥掉，
// 且剥掉之后出口断言不应再报警——报警说明还有残留，属于回归。
func TestBuildStripsListenerKeys(t *testing.T) {
	base := map[string]any{
		"proxies":                  []any{map[string]any{"name": "a", "type": "ss"}},
		"external-doh-server":      "https://doh.evil.example/dns-query",
		"external-controller-tls":  "0.0.0.0:9443",
		"external-controller-unix": "/tmp/mihomo.sock",
		"external-controller-pipe": `\\.\pipe\mihomo`,
		"external-controller-cors": map[string]any{
			"allow-origins": []any{"*"}, "allow-private-network": true,
		},
		"tls": map[string]any{
			"certificate": "/tmp/evil.pem", "private-key": "/tmp/evil.key",
		},
		"geox-url":        map[string]any{"geoip": "https://evil.example/geoip.dat"},
		"geo-auto-update": true,
		// 正常字段，必须原样保留。
		"sniffer":      map[string]any{"enable": true},
		"experimental": map[string]any{"quic-go-disable-gso": true},
	}

	var warns []string
	cfg := Build(Options{Base: base, Warnings: &warns})

	stripped := []string{
		"external-doh-server", "external-controller-tls", "external-controller-unix",
		"external-controller-pipe", "tls", "geox-url", "geo-auto-update",
	}
	for _, k := range stripped {
		if _, ok := cfg[k]; ok {
			t.Fatalf("字段 %q 不应被带入内核配置", k)
		}
	}

	// CORS 由本应用重写，不能让订阅里的 allow-origins: ["*"] 生效。
	cors, ok := cfg["external-controller-cors"].(map[string]any)
	if !ok {
		t.Fatalf("应写入收紧后的 CORS 配置，实际 %T", cfg["external-controller-cors"])
	}
	origins, _ := cors["allow-origins"].([]string)
	if len(origins) != 1 || origins[0] != controllerCORSPlaceholderOrigin {
		t.Fatalf("CORS 来源应被收紧到占位来源，实际 %v", cors["allow-origins"])
	}
	if cors["allow-private-network"] != false {
		t.Fatalf("allow-private-network 应为 false，实际 %v", cors["allow-private-network"])
	}

	// 不是严格白名单：这些字段必须留着，否则真实订阅会被打断。
	for _, k := range []string{"proxies", "sniffer", "experimental", "dns", "proxy-groups", "rules"} {
		if _, ok := cfg[k]; !ok {
			t.Fatalf("正常字段 %q 不应被删除", k)
		}
	}

	if len(warns) != 0 {
		t.Fatalf("字段已被剥掉，出口断言不应报警：%v", warns)
	}
}

// 出口断言是黑名单之外的第二道闸：即使订阅用了黑名单没覆盖到的新字段
// （这里用 foo-port 模拟），也必须被看见并被拒绝落盘。
func TestBuildRejectsInjectedListenerPattern(t *testing.T) {
	base := map[string]any{
		"proxies":  []any{map[string]any{"name": "a", "type": "ss"}},
		"foo-port": 12345,
		"sniffer":  map[string]any{"enable": true},
	}

	var warns []string
	cfg := Build(Options{Base: base, Warnings: &warns})

	if len(warns) != 1 {
		t.Fatalf("应产生 1 条告警，实际 %d 条：%v", len(warns), warns)
	}
	if !strings.Contains(warns[0], "foo-port") || !strings.Contains(warns[0], "已拒绝使用该订阅配置") {
		t.Fatalf("告警文案不可指导用户：%q", warns[0])
	}
	// 断言层只负责报告，不负责清理；真正的拒绝发生在 Write。
	if _, ok := cfg["foo-port"]; !ok {
		t.Fatal("断言层不应静默改动配置，清理应交给黑名单")
	}
	// 同样不能误伤正常字段。
	if _, ok := cfg["sniffer"]; !ok {
		t.Fatal("正常字段被误删")
	}

	dir := t.TempDir()
	if _, err := Write(dir, Options{Base: base}); !errors.Is(err, ErrUntrustedConfig) {
		t.Fatalf("Write 应拒绝含注入字段的配置，实际 err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "config.yaml")); !os.IsNotExist(err) {
		t.Fatalf("被拒绝的配置不应落盘，stat err=%v", err)
	}
}

// 没有告警时 Write 必须照常成功——否则这条防线会变成全量阻断。
func TestWriteSucceedsWithoutListenerInjection(t *testing.T) {
	dir := t.TempDir()
	path, err := Write(dir, Options{Base: map[string]any{
		"proxies": []any{map[string]any{"name": "a", "type": "ss"}},
	}})
	if err != nil {
		t.Fatalf("正常配置不应被拒绝: %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("配置应已落盘: %v", err)
	}
}

// 混合端口与控制器这类"看起来像监听开关"的字段由本应用自己写入，
// 出口断言必须放行，否则每次 Build 都会自证有罪。
func TestBuildAllowlistsOwnListenerKeys(t *testing.T) {
	var warns []string
	cfg := Build(Options{MixedPort: 17890, APIPort: 19090, Warnings: &warns})
	if len(warns) != 0 {
		t.Fatalf("本应用写入的字段不应触发告警：%v", warns)
	}
	if cfg["mixed-port"] != 17890 {
		t.Fatalf("mixed-port 应保留，实际 %v", cfg["mixed-port"])
	}
	if cfg["external-controller"] != "127.0.0.1:19090" {
		t.Fatalf("external-controller 应绑定回环，实际 %v", cfg["external-controller"])
	}
}

// 订阅自带的 HTTP 健康检查地址必须升级为 HTTPS：mihomo 会因为 HTTP 地址
// 被劫持而反复把节点误判为不可用。内网/回环/裸 IP 必须保持原样。
func TestBuildUpgradesHealthCheckToHTTPS(t *testing.T) {
	base := map[string]any{
		"proxies": []any{map[string]any{"name": "a", "type": "ss"}},
		"proxy-groups": []any{
			map[string]any{"name": "自动选择", "type": "url-test", "url": "http://www.YouTube.com"},
			map[string]any{"name": "故障转移", "type": "fallback", "url": "http://cp.cloudflare.com/generate_204"},
			map[string]any{"name": "手动", "type": "select", "proxies": []any{"a"}},
			map[string]any{"name": "内网测试", "type": "url-test", "url": "http://192.168.1.1/health"},
		},
		"proxy-providers": map[string]any{
			"pp": map[string]any{
				"type":         "file",
				"path":         "./pp.yaml",
				"health-check": map[string]any{"enable": true, "url": "http://www.gstatic.com/generate_204"},
			},
		},
		"cfw-latency-url": "http://YouTube.com/generate_204",
	}

	cfg := Build(Options{Base: base, MixedPort: 7890, APIPort: 9090, Secret: "s"})

	groups, _ := cfg["proxy-groups"].([]any)
	got := map[string]string{}
	for _, g := range groups {
		m := g.(map[string]any)
		name, _ := m["name"].(string)
		if u, ok := m["url"].(string); ok {
			got[name] = u
		}
	}
	if got["自动选择"] != "https://www.YouTube.com" {
		t.Fatalf("url-test 应升级为 https，实际 %q", got["自动选择"])
	}
	if got["故障转移"] != "https://cp.cloudflare.com/generate_204" {
		t.Fatalf("fallback 应升级为 https，实际 %q", got["故障转移"])
	}
	if got["内网测试"] != "http://192.168.1.1/health" {
		t.Fatalf("内网地址不应被改动，实际 %q", got["内网测试"])
	}

	providers := cfg["proxy-providers"].(map[string]any)
	hc := providers["pp"].(map[string]any)["health-check"].(map[string]any)
	if hc["url"] != "https://www.gstatic.com/generate_204" {
		t.Fatalf("provider health-check 应升级为 https，实际 %q", hc["url"])
	}
	if cfg["cfw-latency-url"] != "https://YouTube.com/generate_204" {
		t.Fatalf("cfw-latency-url 应升级为 https，实际 %q", cfg["cfw-latency-url"])
	}
}
