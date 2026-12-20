//go:build windows

package configgen

import (
	"encoding/binary"
	"net"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
)

// ipv6UnicastIf 是 Winsock 的 IPV6_UNICAST_IF 套接字选项（ws2ipdef.h）。
//
// 探测必须把套接字绑定到物理网卡：TUN 开启时系统 ::/0 路由指向 mihomo，
// 不绑接口的探测包会被内核接管，测到的是"内核是否接管 IPv6"而不是
// "物理出口是否通"——而我们要判断的恰恰是后者。
const ipv6UnicastIf = 31

// probeHostIPv6Reachable 经物理接口实测 IPv6 公网连通性。
func probeHostIPv6Reachable(budget time.Duration) bool {
	return probeIPv6Reachable(
		budget,
		ipv6CandidateInterfaces(),
		ipv6TCPProbeTargets,
		ipv6DNSProbeTarget,
		dialV6Bound,
		probeDNSv6Bound,
	)
}

// dialWithV6Interface 建立绑定到指定接口的套接字连接。
//
// Control 在 connect 之前拿到原始句柄，用 IPV6_UNICAST_IF 指定出站接口，
// 这样流量从物理网卡出去，不会落进 mihomo TUN。
func dialWithV6Interface(ifIndex int, network, addr string, timeout time.Duration) (net.Conn, error) {
	d := net.Dialer{
		Timeout: timeout,
		Control: func(network, address string, c syscall.RawConn) error {
			var sockErr error
			if err := c.Control(func(fd uintptr) {
				sockErr = windows.SetsockoptInt(windows.Handle(fd), windows.IPPROTO_IPV6, ipv6UnicastIf, ifIndex)
			}); err != nil {
				return err
			}
			return sockErr
		},
	}
	return d.Dial(network, addr)
}

// dialV6Bound 绑定物理接口后对 IPv6 目标做一次 TCP 握手。
func dialV6Bound(ifIndex int, addr string, timeout time.Duration) bool {
	conn, err := dialWithV6Interface(ifIndex, "tcp6", addr, timeout)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// probeDNSv6Bound 经物理接口向 IPv6 DNS 发一次真实的 A 记录查询。
// UDP 53 被放行的网络比 TCP 443 更普遍，给 TCP 探测兜底。
func probeDNSv6Bound(ifIndex int, addr string, timeout time.Duration) bool {
	conn, err := dialWithV6Interface(ifIndex, "udp6", addr, timeout)
	if err != nil {
		return false
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(timeout)); err != nil {
		return false
	}
	query := buildDNSQueryA("www.aliyundrive.com")
	if _, err := conn.Write(query); err != nil {
		return false
	}
	buf := make([]byte, 512)
	n, err := conn.Read(buf)
	if err != nil || n < 12 {
		return false
	}
	// 只认同 ID 且 QR=1 的应答，避免把杂包当成可用的 DNS。
	return binary.BigEndian.Uint16(buf[0:2]) == binary.BigEndian.Uint16(query[0:2]) && buf[2]&0x80 != 0
}

// buildDNSQueryA 构造一个最小的 A 记录标准查询。
func buildDNSQueryA(domain string) []byte {
	msg := make([]byte, 12, 12+len(domain)+6)
	binary.BigEndian.PutUint16(msg[0:2], 0x5250) // ID
	binary.BigEndian.PutUint16(msg[2:4], 0x0100) // RD
	binary.BigEndian.PutUint16(msg[4:6], 1)      // QDCOUNT
	msg = append(msg, encodeDNSName(domain)...)
	msg = append(msg, 0, 1, 0, 1) // QTYPE=A, QCLASS=IN
	return msg
}

func encodeDNSName(domain string) []byte {
	var out []byte
	start := 0
	for i := 0; i < len(domain); i++ {
		if domain[i] != '.' {
			continue
		}
		if i > start {
			out = append(out, byte(i-start))
			out = append(out, domain[start:i]...)
		}
		start = i + 1
	}
	if start < len(domain) {
		out = append(out, byte(len(domain)-start))
		out = append(out, domain[start:]...)
	}
	return append(out, 0)
}
