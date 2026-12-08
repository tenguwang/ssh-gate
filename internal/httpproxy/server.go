package httpproxy

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync/atomic"
	"time"
)

// DialFunc 定义出口拨号函数（经由多跳 SSH 链路连接云上内网 Web 服务）。
type DialFunc func(ctx context.Context, network, addr string) (net.Conn, error)

// Server 为基于 Go 标准库 httputil.ReverseProxy 的七层 HTTP/HTTPS 反向代理。
// 适用于代理云上内网 Nacos、Grafana、Kibana 等 Web 页面。
type Server struct {
	Name               string
	ListenAddr         string
	TargetURL          string
	HostHeader         string
	InsecureSkipVerify bool
	Dial               DialFunc
	Logger             *slog.Logger

	ln     net.Listener
	httpSv *http.Server

	activeReqs atomic.Int64
	totalReqs  atomic.Int64
}

// Start 启动 HTTP 反向代理监听。
func (s *Server) Start(parent context.Context) error {
	if s.Logger == nil {
		s.Logger = slog.Default()
	}
	target, err := url.Parse(s.TargetURL)
	if err != nil {
		return fmt.Errorf("HTTP 代理 [%s] 解析 target 失败: %w", s.Name, err)
	}

	ln, err := net.Listen("tcp", s.ListenAddr)
	if err != nil {
		return fmt.Errorf("HTTP 代理 [%s] 监听 %s 失败: %w", s.Name, s.ListenAddr, err)
	}
	s.ln = ln

	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return s.Dial(ctx, network, addr)
		},
		TLSClientConfig: &tls.Config{
			InsecureSkipVerify: s.InsecureSkipVerify,
		},
		MaxIdleConns:          64,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}

	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.Transport = transport
	origDirector := proxy.Director
	hostOverride := strings.TrimSpace(s.HostHeader)
	if hostOverride == "" {
		hostOverride = target.Host
	}
	proxy.Director = func(req *http.Request) {
		origDirector(req)
		req.Host = hostOverride
	}
	proxy.ModifyResponse = func(resp *http.Response) error {
		// 若远端返回 301/302 重定向到自身内网地址（如 http://nacos.internal:8848/nacos/），
		// 改写为相对路径，避免浏览器跳转到不可达的云上内网地址。
		loc := resp.Header.Get("Location")
		if loc == "" {
			return nil
		}
		u, err := url.Parse(loc)
		if err != nil {
			return nil
		}
		if u.Host != "" && (strings.EqualFold(u.Host, target.Host) || strings.EqualFold(u.Host, hostOverride)) {
			u.Scheme = ""
			u.Host = ""
			resp.Header.Set("Location", u.String())
		}
		return nil
	}
	proxy.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
		s.Logger.Warn("HTTP 反向代理转发失败",
			"name", s.Name,
			"method", r.Method,
			"path", r.URL.Path,
			"target", s.TargetURL,
			"err", err,
		)
		http.Error(w, "Bad Gateway: "+err.Error(), http.StatusBadGateway)
	}

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.activeReqs.Add(1)
		s.totalReqs.Add(1)
		defer s.activeReqs.Add(-1)
		proxy.ServeHTTP(w, r)
	})

	s.httpSv = &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 15 * time.Second,
	}

	go func() {
		if err := s.httpSv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.Logger.Warn("HTTP 反向代理退出异常", "name", s.Name, "err", err)
		}
	}()

	go func() {
		<-parent.Done()
		_ = s.Close()
	}()

	return nil
}

// Addr 返回实际监听地址（支持 :0 随机端口测试）。
func (s *Server) Addr() string {
	if s.ln == nil {
		return s.ListenAddr
	}
	return s.ln.Addr().String()
}

// Stats 返回当前活跃请求数与累计请求数。
func (s *Server) Stats() (active, total int64) {
	return s.activeReqs.Load(), s.totalReqs.Load()
}

// Close 优雅停止 HTTP 反向代理。
func (s *Server) Close() error {
	if s.httpSv != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		return s.httpSv.Shutdown(ctx)
	}
	if s.ln != nil {
		return s.ln.Close()
	}
	return nil
}
