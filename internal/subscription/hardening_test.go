package subscription

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// wideProviderYAML 构造一个 proxies 合法、但 proxy-providers 下键数爆炸的文档。
// 这是 O(n²) 唯一键检查的输入形态：yaml.v3 会拿每个新键跟已见过的键逐个比。
func wideProviderYAML(keys int) []byte {
	var b strings.Builder
	b.Grow(keys*56 + 64)
	b.WriteString("proxies:\n  - name: a\n    type: ss\n")
	b.WriteString("proxy-providers:\n")
	for i := 0; i < keys; i++ {
		fmt.Fprintf(&b, "  p%d:\n    type: http\n    url: https://example.com/%d\n", i, i)
	}
	return []byte(b.String())
}

// 结构预算必须在反序列化成 map 之前挡住超宽映射。
//
// 时间上限说明：修复前 10 万键走的是 O(n²) 唯一键检查（16 万键实测 95.9s，
// 10 万键按平方折算约 37s）；修复后只剩一次线性 Node 解析（约 0.3s）。
// 这里取 2s 作为硬上限：既留足慢机器余量，又比错误路径快一个数量级以上。
func TestParseRejectsWideMapping(t *testing.T) {
	cases := []struct {
		name string
		keys int
	}{
		// 2 万键：节点总数仍在预算内，专门验证"单个 mapping 键数"这条规则。
		{"单个映射键数超限", 20000},
		// 10 万键：验证巨型文档整体被拒。
		{"十万键巨型文档", 100000},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			body := wideProviderYAML(c.keys)
			if int64(len(body)) > maxSubscriptionBytes {
				t.Fatalf("测试输入 %d 字节超过了订阅体积上限", len(body))
			}
			start := time.Now()
			cfg, ok := parseClashConfig(body)
			elapsed := time.Since(start)
			if ok || cfg != nil {
				t.Fatalf("%d 键的文档不应被当成 Clash 配置", c.keys)
			}
			// 上限放宽到 10s：只用于区分"预算生效（百毫秒~秒级）"与
			// "仍走 O(n²)（10 万键分钟级）"，不当作性能基线。
			// -race 插桩会把 Node 解析拖慢 ~10 倍（实测 100k 键 3.9s），
			// 2s 这类紧上限会在 CI 的 race 作业里假失败。
			if elapsed > 10*time.Second {
				t.Fatalf("%d 键耗时 %v，说明仍在走 O(n²) 反序列化", c.keys, elapsed)
			}
			t.Logf("%d 键文档被拒用时 %v", c.keys, elapsed)
		})
	}
}

// 预算不能收得太紧：接近上限但仍在范围内的真实配置必须照常解析，
// 否则机场的大型 provider 表会把正常订阅判成"不是 Clash 配置"。
func TestParseAcceptsMappingNearBudget(t *testing.T) {
	body := wideProviderYAML(9000)
	if err := yamlDepthWithinForTest(body); err != nil {
		t.Fatalf("前置检查失败: %v", err)
	}
	start := time.Now()
	cfg, ok := parseClashConfig(body)
	if !ok || cfg == nil {
		t.Fatalf("9000 键（低于 %d 上限）应被正常解析", maxMappingKeys)
	}
	t.Logf("9000 键文档解析用时 %v", time.Since(start))
}

// yamlDepthWithinForTest 是给上面那条测试用的前置断言，
// 防止将来有人调低阈值后测试失败得莫名其妙。
func yamlDepthWithinForTest(body []byte) error {
	if !yamlWithinBudget(body) {
		return errors.New("9000 键文档被结构预算拒绝，阈值可能被调得过低")
	}
	return nil
}

// 相对 Location 会继承 base 的 userinfo，这是解析器的正常行为而不是攻击。
// 修复前这种订阅（带 basic auth 的面板）会在续期跳转时整单失败。
func TestRelativeRedirectWithSameUserInfoAllowed(t *testing.T) {
	prev, err := url.Parse("https://user:pass@public.test/sub?token=T")
	if err != nil {
		t.Fatal(err)
	}
	next, err := prev.Parse("/sub-next")
	if err != nil {
		t.Fatal(err)
	}
	// 前置假设：ResolveReference 确实继承了 userinfo，否则本测试没有意义。
	if next.User == nil {
		t.Fatal("前置假设不成立：相对 Location 没有继承 userinfo")
	}
	if err := redirectAllowed(prev, next); err != nil {
		t.Fatalf("凭据未变化的相对跳转应放行，实际 %v", err)
	}
}

// 端点级验证：带 basic auth 的订阅在相对跳转后仍能拿到内容。
func TestRelativeRedirectKeepsUserInfoSubscriptionWorking(t *testing.T) {
	const content = "proxies:\n  - name: n1\n    type: ss\n"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/start":
			http.Redirect(w, r, "/final", http.StatusFound)
		case "/final":
			_, _ = io.WriteString(w, content)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	deps := testDeps(t, srv, nil)
	subURL := fmt.Sprintf("http://user:pass@public.test:%d/start", localPort(t, srv))
	body, _, err := doWithDeps(context.Background(), subURL, false, deps)
	if err != nil {
		t.Fatalf("带 userinfo 的订阅相对跳转不应失败: %v", err)
	}
	if string(body) != content {
		t.Fatalf("应拿到最终订阅内容，实际 %q", body)
	}
}

// 目标新引入或替换了凭据：仍然必须拒绝，这条防线不能因为放宽相对跳转而失效。
func TestRedirectWithChangedUserInfoRejected(t *testing.T) {
	cases := []struct{ prev, next string }{
		{"https://public.test/sub", "https://user:pass@public.test/sub"},
		{"https://a:b@public.test/sub", "https://c:d@public.test/sub"},
		{"https://user:pass@public.test/sub", "https://public.test/sub"},
	}
	for _, c := range cases {
		prev, err := url.Parse(c.prev)
		if err != nil {
			t.Fatal(err)
		}
		next, err := url.Parse(c.next)
		if err != nil {
			t.Fatal(err)
		}
		if err := redirectAllowed(prev, next); !errors.Is(err, ErrBlockedAddress) {
			t.Fatalf("%s → %s 应被拒绝，实际 err=%v", c.prev, c.next, err)
		}
	}
}
