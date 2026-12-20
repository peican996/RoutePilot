package configgen

import (
	"net"
	"sync"
	"time"
)

// IPv6 出口探测参数。
//
// 预算 1200ms 是"坏 IPv6 不拖慢内核启动"与"慢速 IPv6 不误判"的折中：
// 真实可用的 IPv6 链路第一包通常 10-100ms 内就能完成握手，1200ms 足够
// 走完 2 个 TCP 探测加 1 个 DNS 探测；全挂时最多也只让首次配置生成多等
// 约 1.2 秒，之后 30 秒内的调用都命中缓存。
const (
	ipv6ProbeTimeout     = 1200 * time.Millisecond
	ipv6ProbeDialTimeout = 500 * time.Millisecond
	ipv6ProbeCacheTTL    = 30 * time.Second
)

// IPv6 探测目标选国内公共 IPv6 服务：探测本身不能依赖代理和境外网络。
//   - AliDNS 2400:3200::1（TCP 443 DoH）
//   - DNSPod 2402:4e00::（TCP 443 DoH）
var ipv6TCPProbeTargets = []string{
	"[2400:3200::1]:443",
	"[2402:4e00::]:443",
}

// 第二路用普通 DNS 查询探测：个别网络封 TCP 443 但放行 53，
// TCP 全灭时靠它避免把可用 IPv6 误判为不可达。
const ipv6DNSProbeTarget = "[2400:3200::1]:53"

// ipv6ProbeInterface 是可能承载公网 IPv6 的本机接口。
type ipv6ProbeInterface struct {
	Index int
	Name  string
}

// ipv6CandidateInterfaces 找出配置了公网 IPv6 的单播接口。
//
// 只认 2000::/3 的全局单播地址：mihomo TUN 网卡（Meta）拿的是 ULA
// （fdfe:dcba:9876::1）与链路本地地址，会被这一步自然排除，探测不会
// 打回内核自己。没有候选接口 = 本机根本没拿到公网 IPv6 = 必然不可达。
func ipv6CandidateInterfaces() []ipv6ProbeInterface {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var out []ipv6ProbeInterface
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			if hasGlobalIPv6(addrIP(a)) {
				out = append(out, ipv6ProbeInterface{Index: iface.Index, Name: iface.Name})
				break
			}
		}
	}
	return out
}

func addrIP(a net.Addr) net.IP {
	switch v := a.(type) {
	case *net.IPNet:
		return v.IP
	case *net.IPAddr:
		return v.IP
	}
	return nil
}

// hasGlobalIPv6 判断地址是否属于公网单播前缀 2000::/3。
//
// 不能直接用 net.IP.IsGlobalUnicast：它把 fc00::/7（ULA）也算作
// global unicast，而 TUN 网卡恰好持有 ULA 地址，混进来会让探测对象失真。
func hasGlobalIPv6(ip net.IP) bool {
	if ip == nil || ip.To4() != nil {
		return false
	}
	return ip[0]&0xe0 == 0x20
}

// probeIPv6Reachable 按候选接口依次尝试，任意一次探测成功即判定可达。
//
// tryTCP / tryDNS 由平台层注入（Windows 下绑定物理接口发起真实连接），
// 抽出来是为了单测能确定性地模拟"超时 / 成功 / 预算耗尽"组合。
func probeIPv6Reachable(
	budget time.Duration,
	candidates []ipv6ProbeInterface,
	tcpTargets []string,
	dnsTarget string,
	tryTCP func(ifIndex int, addr string, timeout time.Duration) bool,
	tryDNS func(ifIndex int, addr string, timeout time.Duration) bool,
) bool {
	deadline := time.Now().Add(budget)
	remaining := func() time.Duration {
		left := time.Until(deadline)
		if left > ipv6ProbeDialTimeout {
			return ipv6ProbeDialTimeout
		}
		return left
	}
	for _, c := range candidates {
		for _, target := range tcpTargets {
			per := remaining()
			if per <= 0 {
				return false
			}
			if tryTCP(c.Index, target, per) {
				return true
			}
		}
		per := remaining()
		if per <= 0 {
			return false
		}
		if tryDNS(c.Index, dnsTarget, per) {
			return true
		}
	}
	return false
}

var (
	ipv6ProbeMu     sync.Mutex
	ipv6ProbeAt     time.Time
	ipv6ProbeResult bool
	// probeHostIPv6 默认走平台实现，单测可替换成确定性桩。
	probeHostIPv6 = probeHostIPv6Reachable
)

// IPv6Unreachable 返回本机 IPv6 公网出口是否不可达，结果缓存 30 秒。
//
// 单飞语义：并发的首次调用会在锁上等待同一轮探测，不会重复发包。
// 网络修好后（插网线/换路由器）缓存过期即自动恢复为"可达"，下一次内核
// 配置生成会撤销熔断；已经下发的配置需要重启内核（或重开应用）才更新。
func IPv6Unreachable() bool {
	ipv6ProbeMu.Lock()
	defer ipv6ProbeMu.Unlock()
	if !ipv6ProbeAt.IsZero() && time.Since(ipv6ProbeAt) < ipv6ProbeCacheTTL {
		return !ipv6ProbeResult
	}
	ok := probeHostIPv6(ipv6ProbeTimeout)
	ipv6ProbeAt = time.Now()
	ipv6ProbeResult = ok
	return !ok
}

// resetIPv6ProbeCache 供测试清空缓存。
func resetIPv6ProbeCache() {
	ipv6ProbeMu.Lock()
	defer ipv6ProbeMu.Unlock()
	ipv6ProbeAt = time.Time{}
	ipv6ProbeResult = false
}
