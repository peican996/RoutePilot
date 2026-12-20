package configgen

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Options 是生成内核配置所需的全部输入。
type Options struct {
	MixedPort int    // HTTP/SOCKS 混合入站端口
	APIPort   int    // 外部控制 API 端口
	DNSListen int    // 内置 DNS 监听端口
	Secret    string // API 密钥，防止本机其他程序乱调
	Mode      string // rule / global / direct

	// Tun 开启后内核创建虚拟网卡，在 IP 层接管全部流量。
	// 这是代理"所有程序"（含不读系统代理设置的软件）的唯一办法。
	Tun bool

	// ProcessRules 开启按程序分流的 rule-provider。
	// 规则内容由上层动态写文件，改完通过 API 热刷新，不重载整个配置。
	ProcessRules bool

	// ProcessProxyPath / ProcessDirectPath 是进程规则 provider 的文件路径。
	// 上层用 generation 目录发布时传入版本化路径；为空时回退旧版平铺文件。
	ProcessProxyPath  string
	ProcessDirectPath string

	// ProcessCustomRules 是"进程 → 指定节点/策略组"的直接规则，例如
	// PROCESS-NAME,chrome.exe,nx-pp-xxxx。改这部分需要重载配置，
	// 但不需要重启内核进程。
	ProcessCustomRules []string

	// ProcessGroups 是这些自定义规则指向的隐藏 select 组。
	// 组名统一带 nx-pp- 前缀，界面上不作为普通策略组展示。
	ProcessGroups []map[string]any

	// SiteRules 是用户自定义的网站分流规则（已带出口），例如
	// DOMAIN-SUFFIX,example.com,DIRECT。它们排在进程规则之后、
	// 智能分流与订阅规则之前，网站级别的选择优先。
	SiteRules []string

	// SmartRouting 开启内置国内外分流：国内域名/IP 直连，
	// 其余流量继续交给订阅规则决定出口。
	SmartRouting bool

	// IPv6Unreachable 表示本机 IPv6 出口实测不可达（拿到 RA 地址但公网
	// IPv6 全部超时是国内宽带的常见形态）。此时 Build 会：
	//  1. 在规则最前面对 IPv6 做熔断（本机/局域网 v6 仍直连，其余 REJECT）；
	//  2. 关闭内核 DNS 的 AAAA 下发；
	//  3. TUN 开启时强制保持内核 IPv6 接管，保证熔断规则能看到 IPv6 流量。
	// 不处理的话，优先拨 IPv6 的应用（阿里云盘、系统服务等）会卡在
	// i/o timeout，表现为"无法连接网络"而不是快速回退 IPv4。
	// 探测由上层做并传入，Build 本身不发起任何网络 IO。
	IPv6Unreachable bool

	// Base 是订阅解析出来的原始配置。为空时退化为一份最小可用的直连配置。
	Base map[string]any

	// Warnings 收集 Build 过程中发现的可疑配置项（人类可读的完整文案）。
	// 非 nil 时才会写入；Write 用它来决定是否拒绝落盘，其他调用方可以忽略。
	// 用指针是为了在不改 Build 签名的前提下让调用方拿到"发现了什么"。
	Warnings *[]string
}

func (o *Options) applyDefaults() {
	if o.MixedPort == 0 {
		o.MixedPort = 7890
	}
	if o.APIPort == 0 {
		o.APIPort = 9090
	}
	if o.DNSListen == 0 {
		o.DNSListen = 1053
	}
	if o.Mode == "" {
		o.Mode = "rule"
	}
}

// ProcessGroupPrefix 是进程自定义出口的隐藏策略组前缀。
// 这类组是内部实现，不应出现在普通策略组列表里。
const ProcessGroupPrefix = "nx-pp-"

// defaultGroups 在没有订阅时提供最小可用的策略组，
// 避免内核因为找不到引用的 proxy group 而拒绝启动。
func defaultGroups() []map[string]any {
	return []map[string]any{
		{
			"name":    "PROXY",
			"type":    "select",
			"proxies": []string{"DIRECT"},
		},
	}
}

// defaultRulesFor 生成以指定策略组兜底的默认规则。
// base64 订阅的策略组不叫 PROXY，兜底规则必须指向真实存在的组，
// 否则内核会因引用不存在的策略组拒绝启动。
func defaultRulesFor(group string) []string {
	if group == "" {
		group = "PROXY"
	}
	return []string{
		"DOMAIN-SUFFIX,local,DIRECT",
		"IP-CIDR,127.0.0.0/8,DIRECT,no-resolve",
		"IP-CIDR,10.0.0.0/8,DIRECT,no-resolve",
		"IP-CIDR,172.16.0.0/12,DIRECT,no-resolve",
		"IP-CIDR,192.168.0.0/16,DIRECT,no-resolve",
		"GEOIP,LAN,DIRECT,no-resolve",
		"GEOIP,CN,DIRECT",
		"MATCH," + group,
	}
}

// ipv6GuardRules 是 IPv6 出口不可达时插到所有规则最前面的熔断规则。
//
// 前三条让本机回环、局域网 ULA 与链路本地保持直连（不经过内核慢路径），
// 最后一条把其余 IPv6 流量立刻 REJECT：应用收到连接失败后立即回退 IPv4，
// 而不是等 SYN 超时。必须用 REJECT 而不是 DIRECT/不写规则——本机 IPv6
// 出口本身就是坏的，放出去只会让连接悬着。
func ipv6GuardRules() []string {
	return []string{
		"IP-CIDR6,::1/128,DIRECT,no-resolve",
		"IP-CIDR6,fc00::/7,DIRECT,no-resolve",
		"IP-CIDR6,fe80::/10,DIRECT,no-resolve",
		"IP-CIDR6,::/0,REJECT,no-resolve",
	}
}

func defaultDNS(port int) map[string]any {
	return map[string]any{
		"enable":         true,
		"ipv6":           false,
		"listen":         fmt.Sprintf("127.0.0.1:%d", port),
		"enhanced-mode":  "fake-ip",
		"fake-ip-range":  "198.18.0.1/16",
		"fake-ip-filter": []string{"*.lan", "*.local", "localhost.ptlogin2.qq.com"},
		"default-nameserver": []string{
			"223.5.5.5",
			"119.29.29.29",
		},
		"nameserver": []string{
			"https://dns.alidns.com/dns-query",
			"https://doh.pub/dns-query",
		},
		"fallback": []string{
			"https://1.1.1.1/dns-query",
			"https://dns.google/dns-query",
		},
	}
}

// deepCopy 递归复制 map / slice。
// Build 会往配置里插入端口、规则等字段，如果不拷贝就会直接改到调用方持有的
// 订阅配置上——每重启一次内核就多插一遍 RULE-SET，规则越叠越多。
func deepCopy(v any) any {
	switch t := v.(type) {
	case map[string]any:
		m := make(map[string]any, len(t))
		for k, val := range t {
			m[k] = deepCopy(val)
		}
		return m
	case []any:
		s := make([]any, len(t))
		for i, val := range t {
			s[i] = deepCopy(val)
		}
		return s
	default:
		return v
	}
}

// strippedSubscriptionKeys 是订阅里即使出现也必须移除的字段。
//
// 这些字段要么会额外开放入站端口（listeners / tunnels / port / socks-port /
// redir-port / tproxy-port），要么会把控制面板或认证逻辑塞进内核
// （external-ui / authentication），要么会改写内核对外暴露的方式
// （external-controller-tls / -unix / -pipe / -cors、external-doh-server）、
// 要么能注入外部地址或证书（geox-url / geo-auto-update / tls），
// 要么可能引入脚本执行（script）。
// 注意：mihomo 里 bind-address 只约束 mixed-port 这类普通入站，
// 并不约束 external-controller-* 与 listeners，所以这些必须显式删掉。
// 本应用只负责一个监听在 127.0.0.1 的混合端口，其余一律不应由订阅决定。
var strippedSubscriptionKeys = []string{
	"listeners",
	"tunnels",
	"authentication",
	"port",
	"socks-port",
	"redir-port",
	"tproxy-port",
	"external-ui",
	"external-ui-url",
	"external-ui-name",
	"external-controller-tls",
	"external-controller-unix",
	"external-controller-pipe",
	"external-controller-cors",
	"external-doh-server",
	"tls",
	"geox-url",
	"geo-auto-update",
	"script",
}

func sanitizeSubscriptionConfig(cfg map[string]any) {
	for _, k := range strippedSubscriptionKeys {
		delete(cfg, k)
	}
}

// normalizeHealthCheckURLs 把订阅自带的 HTTP 探测地址升级为 HTTPS。
//
// 只处理三类真正参与测速的字段：url-test / fallback / load-balance 组的
// url，以及 proxy-providers 的 health-check.url。localhost、裸 IP（含内网
// 网段）和 .local/.lan/.internal 等内网域名保持原样——这些地址常常只提供
// HTTP，盲目升级反而会把可用配置改坏。
func normalizeHealthCheckURLs(cfg map[string]any) {
	switch groups := cfg["proxy-groups"].(type) {
	case []any:
		for _, g := range groups {
			if m, ok := g.(map[string]any); ok {
				upgradeGroupTestURL(m)
			}
		}
	case []map[string]any:
		for _, m := range groups {
			upgradeGroupTestURL(m)
		}
	}

	if providers, ok := cfg["proxy-providers"].(map[string]any); ok {
		for _, p := range providers {
			if m, ok := p.(map[string]any); ok {
				if hc, ok := m["health-check"].(map[string]any); ok {
					upgradeURLField(hc, "url")
				}
			}
		}
	}

	// CFW 遗留字段，mihomo 不读，但保持配置口径一致，避免误导。
	if v, ok := cfg["cfw-latency-url"].(string); ok {
		cfg["cfw-latency-url"] = upgradeHTTPURL(v)
	}
}

func upgradeGroupTestURL(g map[string]any) {
	switch t, _ := g["type"].(string); t {
	case "url-test", "fallback", "load-balance":
		upgradeURLField(g, "url")
	}
}

func upgradeURLField(m map[string]any, key string) {
	if v, ok := m[key].(string); ok {
		m[key] = upgradeHTTPURL(v)
	}
}

// upgradeHTTPURL 仅把公网 HTTP 地址升级为 HTTPS，其余原样返回。
func upgradeHTTPURL(raw string) string {
	if !strings.HasPrefix(strings.ToLower(raw), "http://") {
		return raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return raw
	}
	host := strings.ToLower(u.Hostname())
	if host == "localhost" || net.ParseIP(host) != nil {
		return raw
	}
	for _, suffix := range []string{".local", ".lan", ".internal", ".home.arpa"} {
		if strings.HasSuffix(host, suffix) {
			return raw
		}
	}
	u.Scheme = "https"
	return u.String()
}

// ErrUntrustedConfig 表示订阅里出现了本应用无法安全接管的字段，
// 本次配置被整体拒绝。上层可以用 errors.Is 识别并提示用户换订阅。
var ErrUntrustedConfig = errors.New("订阅配置不可信")

// listenerKeyAllowlist 是本应用自己写入的、名字看起来像监听开关的字段。
// 出口断言只对这几个放行，其余同形字段一律视为订阅注入。
var listenerKeyAllowlist = map[string]bool{
	"mixed-port":               true, // 本应用写入
	"external-controller":      true, // 本应用写入，且固定绑定 127.0.0.1
	"external-controller-cors": true, // 本应用写入，来源已收紧到不可匹配
}

// looksLikeListenerKey 判断一个顶层字段是否会扩大内核的监听面。
//
// 不改成严格白名单：机场配置里 proxies / proxy-groups / rules /
// rule-providers / proxy-providers / sniffer / experimental / dns 等字段
// 必须原样保留，白名单会直接打断真实订阅。这里只盯"会多开一个口子"的形状。
func looksLikeListenerKey(k string) bool {
	if listenerKeyAllowlist[k] {
		return false
	}
	switch k {
	case "listeners", "tunnels", "authentication", "tls":
		return true
	}
	return strings.HasPrefix(k, "external-") || strings.HasSuffix(k, "-port")
}

// assertNoListenerSurface 是清洗之后的最后一道闸。
// 黑名单难免漏掉新版本 mihomo 新增的字段，一旦真有漏网的，这里必须能被看见：
// 命中即记入告警，由 Write 拒绝落盘，而不是让内核悄悄多监听一个端口。
func assertNoListenerSurface(cfg map[string]any, out *[]string) {
	if out == nil {
		return
	}
	keys := make([]string, 0, len(cfg))
	for k := range cfg {
		keys = append(keys, k)
	}
	// 排序只为让告警文案（以及测试断言）稳定，map 遍历顺序是随机的。
	sort.Strings(keys)
	for _, k := range keys {
		if looksLikeListenerKey(k) {
			*out = append(*out, fmt.Sprintf(
				"订阅包含会额外开放监听的字段 %q，已拒绝使用该订阅配置", k))
		}
	}
}

// enableControllerCORS 控制是否向内核显式写入收紧后的 CORS 策略。
// 改成 false 即可一行回滚到"不写该字段"的行为。
const enableControllerCORS = true

// controllerCORSPlaceholderOrigin 是一个永远不可能匹配浏览器 Origin 的占位来源。
//
// 为什么不直接写空数组：mihomo 的 allow-origins 在部分版本里会把"空列表"
// 当成未配置而回落到默认的 "*"（全放行）。写一个 .invalid 域名（RFC 2606
// 保留 TLD，永远不会被注册）既能保证列表非空、绕开这层默认值，又同样
// 不会放行任何真实站点。
const controllerCORSPlaceholderOrigin = "https://routepilot.invalid"

// Build 组装最终的配置对象。
//
// 有 Base（订阅配置）时以它为骨架，节点、代理组、规则全部保留机场原样，
// 只覆盖本应用必须掌控的几个字段——端口、控制 API、密钥、进程识别。
// 没有 Base 时生成一份最小可用的直连配置。
func Build(o Options) map[string]any {
	o.applyDefaults()

	var cfg map[string]any
	if o.Base != nil {
		cfg, _ = deepCopy(o.Base).(map[string]any)
	}
	if cfg == nil {
		cfg = map[string]any{}
	}

	// 订阅内容不可全信：入站监听、隧道、外部 UI 等字段会以管理员权限
	// 在内核里生效，必须由本应用白名单式接管或直接剥掉。
	sanitizeSubscriptionConfig(cfg)

	// 健康检查地址统一升级到 HTTPS。mihomo 明确警告：HTTP 测试地址会被
	// 部分机场劫持、不兼容重复 HEAD，导致节点被反复误判为不可用。
	normalizeHealthCheckURLs(cfg)

	// 以下字段无论订阅里怎么写都必须由本应用决定，否则端口会撞车、
	// 控制 API 会被订阅里的设置顶掉。
	cfg["mixed-port"] = o.MixedPort
	cfg["allow-lan"] = false
	cfg["bind-address"] = "127.0.0.1"
	cfg["mode"] = o.Mode
	cfg["log-level"] = "info"
	cfg["external-controller"] = fmt.Sprintf("127.0.0.1:%d", o.APIPort)
	// 控制 API 只给本应用自己用。默认的 CORS 允许任意来源，等于把本机
	// 浏览器里的任意网页变成 API 客户端；显式收紧到不可匹配的占位来源。
	// 必须在 sanitizeSubscriptionConfig 之后写，否则会被订阅里的同名字段顶掉。
	if enableControllerCORS {
		cfg["external-controller-cors"] = map[string]any{
			"allow-origins":         []string{controllerCORSPlaceholderOrigin},
			"allow-private-network": false,
		}
	}
	cfg["secret"] = o.Secret

	// 整个项目的地基：打开它，/connections 返回的每条连接才会带 processPath，
	// 按程序分流才有可能实现。
	cfg["find-process-mode"] = "always"

	// 记住用户手动选的节点，重启内核后不会重置。
	profile, ok := cfg["profile"].(map[string]any)
	if !ok || profile == nil {
		profile = map[string]any{}
	}
	profile["store-selected"] = true
	profile["store-fake-ip"] = true
	cfg["profile"] = profile

	if _, ok := cfg["proxies"]; !ok {
		cfg["proxies"] = []map[string]any{}
	}
	if _, ok := cfg["proxy-groups"]; !ok {
		cfg["proxy-groups"] = defaultGroups()
	}
	// 进程自定义出口的隐藏组追加在订阅组之后。
	if len(o.ProcessGroups) > 0 {
		groups, _ := cfg["proxy-groups"].([]any)
		if groups == nil {
			if typed, ok := cfg["proxy-groups"].([]map[string]any); ok {
				for _, g := range typed {
					groups = append(groups, g)
				}
			}
		}
		for _, g := range o.ProcessGroups {
			groups = append(groups, g)
		}
		cfg["proxy-groups"] = groups
	}

	// 规则统一成 []any，方便在后面插入进程分流规则。
	var rules []any
	switch v := cfg["rules"].(type) {
	case []any:
		rules = v
	case []string:
		for _, s := range v {
			rules = append(rules, s)
		}
	}
	if rules == nil {
		// 没有订阅规则时用默认规则，兜底组要跟随实际的主策略组：
		// base64 订阅的组叫「节点选择」，写死 MATCH,PROXY 内核会拒绝启动。
		for _, s := range defaultRulesFor(MainProxyGroup(cfg)) {
			rules = append(rules, s)
		}
	}

	// 按程序/按网站的规则由本应用动态维护，必须排在所有订阅规则之前，
	// 否则机场自己的 DOMAIN-SUFFIX 规则会先命中，用户的选择就失效了。
	//
	// 关键约束：mihomo 的 classical rule-provider 里**不能自带策略**，
	// payload 只写匹配条件，出口由外层 RULE-SET 的第二个参数决定。
	// 所以按策略拆成两个 provider，而不是把出口写进规则里。
	var prepend []any
	// IPv6 熔断必须排在最前（含进程分流之前）：已指定 DIRECT 的进程
	// （如阿里云盘）如果先命中 pp-direct 再走 IPv6，就会绕过熔断直拨坏掉的
	// IPv6 出口并卡在超时，等于没修。
	if o.IPv6Unreachable {
		for _, rule := range ipv6GuardRules() {
			prepend = append(prepend, rule)
		}
	}
	if o.ProcessRules {
		directPath := o.ProcessDirectPath
		if directPath == "" {
			directPath = "./process-direct.yaml"
		}
		proxyPath := o.ProcessProxyPath
		if proxyPath == "" {
			proxyPath = "./process-proxy.yaml"
		}
		providers := map[string]any{
			"pp-direct": map[string]any{
				"type": "file", "behavior": "classical", "path": directPath,
			},
		}
		prepend = append(prepend, "RULE-SET,pp-direct,DIRECT")

		if group := MainProxyGroup(cfg); group != "" {
			providers["pp-proxy"] = map[string]any{
				"type": "file", "behavior": "classical", "path": proxyPath,
			}
			prepend = append(prepend, fmt.Sprintf("RULE-SET,pp-proxy,%s", group))
		}

		// "进程 → 指定节点/组"的直接规则必须排在自己的 direct/proxy
		// 规则之后、订阅规则之前；每条自带策略，不需要额外 provider。
		for _, rule := range o.ProcessCustomRules {
			prepend = append(prepend, rule)
		}

		// 合并而不是覆盖。订阅规则里经常有 RULE-SET 引用它自己的 rule-provider，
		// 整体替换会让这些引用指向不存在的 provider，内核直接拒绝启动。
		merged := map[string]any{}
		if exist, ok := cfg["rule-providers"].(map[string]any); ok {
			for k, v := range exist {
				merged[k] = v
			}
		}
		for k, v := range providers {
			merged[k] = v
		}
		cfg["rule-providers"] = merged
	}

	// 网站级自定义规则优先于智能分流与订阅规则。
	for _, rule := range o.SiteRules {
		if strings.TrimSpace(rule) != "" {
			prepend = append(prepend, rule)
		}
	}
	// 国内直连、其余交给订阅规则（通常是主策略组或机场自己的兜底）。
	if o.SmartRouting {
		prepend = append(prepend,
			"GEOSITE,cn,DIRECT",
			"GEOIP,CN,DIRECT",
		)
	}
	if len(prepend) > 0 {
		rules = append(prepend, rules...)
	}
	cfg["rules"] = rules

	// DNS 保留订阅自己的策略（fake-ip 过滤表通常很全），只把监听端口换成我们挑的，
	// 避免和系统里其他代理软件撞端口。
	if dns, ok := cfg["dns"].(map[string]any); ok {
		dns["enable"] = true
		dns["listen"] = fmt.Sprintf("127.0.0.1:%d", o.DNSListen)
		if o.IPv6Unreachable {
			// 不再下发 AAAA：依赖内核 DNS 的应用直接拿不到 IPv6 地址，
			// 从源头避免发往坏出口的 IPv6 连接。
			dns["ipv6"] = false
		}
		cfg["dns"] = dns
	} else {
		cfg["dns"] = defaultDNS(o.DNSListen)
	}

	// TUN 段由本应用独占控制，订阅里就算有也一律覆盖。
	if o.Tun {
		if o.IPv6Unreachable {
			// 保持内核接管 IPv6，熔断规则才有机会命中并快速 REJECT。
			// 若订阅把全局 ipv6 写成 false，TUN 不再劫持 IPv6，流量会直接
			// 走坏掉的物理出口，熔断规则形同虚设。
			cfg["ipv6"] = true
		}
		cfg["tun"] = map[string]any{
			"enable": true,
			// mixed = system + gvisor 混合。Windows 上纯 system 栈兼容性差，
			// 纯 gvisor 吞吐略低，mixed 是折中最优。
			"stack": "mixed",
			// 把发往 53 端口的 DNS 查询全部劫持进内核，配合 fake-ip 使用。
			"dns-hijack": []string{"any:53"},
			// 自动添加/撤销路由表，把默认流量引到虚拟网卡。
			"auto-route":            true,
			"auto-detect-interface": true,
			"mtu":                   9000,
		}
	} else {
		delete(cfg, "tun")
	}

	// 出口断言放在最后：此时配置已经是我们真正要交给内核的那一份，
	// 扫到的任何"像监听开关"的顶层字段都只能来自订阅。
	assertNoListenerSurface(cfg, o.Warnings)

	return cfg
}

var builtinGroups = map[string]bool{
	"GLOBAL": true, "DIRECT": true, "REJECT": true, "REJECT-DROP": true,
	"COMPATIBLE": true, "PASS": true, "PASS-RULE": true, "PROXY": true,
}

// MainProxyGroup 从配置里找出用户真正在用的策略组。
// 机场的组名五花八门（"节点选择" / "Proxy" / "手动切换"），唯一稳定的特征是
// 「成员最多的 Selector」——url-test 那类是自动选路，往里面塞节点不生效。
func MainProxyGroup(cfg map[string]any) string {
	if cfg == nil {
		return ""
	}
	groups, _ := cfg["proxy-groups"].([]any)
	best, bestCount := "", 0
	for _, g := range groups {
		m, ok := g.(map[string]any)
		if !ok {
			continue
		}
		typ, _ := m["type"].(string)
		if typ != "select" && typ != "Selector" {
			continue
		}
		name, _ := m["name"].(string)
		if name == "" || builtinGroups[name] || strings.HasPrefix(name, ProcessGroupPrefix) {
			continue
		}
		// 组名会被拼进逗号分隔的内核规则（RULE-SET,pp-proxy,<组名> / MATCH,<组名>）。
		// 订阅内容不可信：组名里带逗号/换行等字符会破坏规则语法，让内核
		// 拒绝加载整个配置。这类组名直接跳过，回退到下一个合法的 selector。
		if strings.ContainsAny(name, ",\n\r\t\x00") {
			continue
		}
		proxies, _ := m["proxies"].([]any)
		members := len(proxies)
		// base64 订阅走 proxy-provider，组里只有 use 没有 proxies；
		// 不把 use 算进成员数，这类订阅会被误判成"没有可用策略组"。
		if use, ok := m["use"].([]any); ok {
			members += len(use)
		}
		if members > bestCount {
			bestCount = members
			best = name
		}
	}
	return best
}

// Write 把配置写到 dataDir/config.yaml 并返回路径。
//
// 出口断言命中时直接失败：订阅想多开监听口子，宁可这次启不了内核，
// 也不能把控制面暴露在非预期端口上。
func Write(dataDir string, o Options) (string, error) {
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return "", fmt.Errorf("创建数据目录失败: %w", err)
	}
	var warnings []string
	o.Warnings = &warnings
	cfg := Build(o)
	if len(warnings) > 0 {
		return "", fmt.Errorf("%w：%s", ErrUntrustedConfig, strings.Join(warnings, "；"))
	}
	data, err := yaml.Marshal(cfg)
	if err != nil {
		return "", fmt.Errorf("序列化配置失败: %w", err)
	}
	path := filepath.Join(dataDir, "config.yaml")
	// config.yaml 里有 API secret，权限收紧到仅本人可读。
	if err := writeFileAtomic(path, data, 0o600); err != nil {
		return "", fmt.Errorf("写入配置失败: %w", err)
	}
	return path, nil
}

// writeFileAtomic 先写同目录临时文件并 Sync，再原子替换。
// 写一半崩溃时磁盘上仍是上一份完整配置，内核不会读到截断的 YAML。
func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	done := false
	defer func() {
		_ = f.Close()
		if !done {
			_ = os.Remove(tmp)
		}
	}()
	if err := f.Chmod(perm); err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := renameWithRetry(tmp, path); err != nil {
		return err
	}
	done = true
	return nil
}

// renameWithRetry 用 Rename 原子替换目标文件。
// Windows 上目标文件可能被杀毒/索引程序短暂占用，Rename 会返回
// ERROR_SHARING_VIOLATION；做几次短重试即可跨过这个窗口
// （与 internal/kernel/update.go 的 replaceFileWithRetry 同策略）。
func renameWithRetry(src, dst string) error {
	delays := [...]time.Duration{
		50 * time.Millisecond,
		100 * time.Millisecond,
		200 * time.Millisecond,
	}
	var err error
	for i := 0; ; i++ {
		if err = os.Rename(src, dst); err == nil {
			return nil
		}
		if i >= len(delays) {
			return err
		}
		time.Sleep(delays[i])
	}
}
