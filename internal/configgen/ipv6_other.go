//go:build !windows

package configgen

import "time"

// 非 Windows 平台不做 IPv6 熔断：RoutePilot 当前只面向 Windows，
// 这里直接报告可达，保持配置生成逻辑与之前一致。
func probeHostIPv6Reachable(time.Duration) bool { return true }
