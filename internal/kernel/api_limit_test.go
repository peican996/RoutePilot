package kernel

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// 内核 API 只监听本机，但端口可能被别的进程抢占，或内核被换成了
// 会喷无限响应的二进制；8MB 上限必须挡住，不能读进内存再判断。
func TestAPIClientRejectsOversizedResponse(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(bytes.Repeat([]byte("a"), 9<<20))
	}))
	defer srv.Close()

	c := NewClient(strings.TrimPrefix(srv.URL, "http://"), "")
	_, err := c.Version(context.Background())
	if err == nil {
		t.Fatal("9MB 响应必须被拒绝")
	}
	if !strings.Contains(err.Error(), "内核响应过大") {
		t.Fatalf("错误信息应指出响应过大，实际: %v", err)
	}
}

// 正常大小的响应不能被上限误伤。
func TestAPIClientAcceptsNormalResponse(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"version":"v1.19.0","meta":true}`))
	}))
	defer srv.Close()

	c := NewClient(strings.TrimPrefix(srv.URL, "http://"), "")
	v, err := c.Version(context.Background())
	if err != nil {
		t.Fatalf("正常响应不应报错: %v", err)
	}
	if v.Version != "v1.19.0" {
		t.Fatalf("解析结果不符: %+v", v)
	}
}
