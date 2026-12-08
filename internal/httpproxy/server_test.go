package httpproxy

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestHTTPProxyHostRewriteAndRedirect(t *testing.T) {
	// 模拟云上内网 Nacos Web 后端：校验 Host 头并在 / 时 302 跳转到自身绝对 URL
	var receivedHost string
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedHost = r.Host
		if r.URL.Path == "/" {
			http.Redirect(w, r, "http://nacos.internal.example.com:8848/nacos/", http.StatusFound)
			return
		}
		_, _ = w.Write([]byte("nacos-console-ok:" + r.URL.Path))
	}))
	defer backend.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	srv := &Server{
		Name:               "test-nacos",
		ListenAddr:         "127.0.0.1:0",
		TargetURL:          backend.URL,
		HostHeader:         "nacos.internal.example.com:8848",
		InsecureSkipVerify: true,
		Dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, addr)
		},
	}
	if err := srv.Start(ctx); err != nil {
		t.Fatalf("启动 HTTP 代理失败: %v", err)
	}
	defer srv.Close()

	// 1. 测试普通页面请求 + Host 头改写
	resp, err := http.Get("http://" + srv.Addr() + "/nacos/")
	if err != nil {
		t.Fatalf("请求失败: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if string(body) != "nacos-console-ok:/nacos/" {
		t.Fatalf("响应内容不符: %q", string(body))
	}
	if receivedHost != "nacos.internal.example.com:8848" {
		t.Fatalf("Host 头未正确改写: got=%q", receivedHost)
	}

	// 2. 测试 302 内网绝对重定向被改写为相对路径
	client := &http.Client{
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	r2, err := client.Get("http://" + srv.Addr() + "/")
	if err != nil {
		t.Fatalf("重定向测试请求失败: %v", err)
	}
	_ = r2.Body.Close()
	if loc := r2.Header.Get("Location"); loc != "/nacos/" {
		t.Fatalf("内网重定向未改写为相对路径: got=%q", loc)
	}
}
