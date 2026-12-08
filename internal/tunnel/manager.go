package tunnel

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"ssh-gate/internal/config"
	"ssh-gate/internal/httpproxy"
	"ssh-gate/internal/netutil"
	"ssh-gate/internal/socks5"
)

// Dialer 抽象 SSH 链路连接池的拨号与清理能力，便于解耦与测试。
type Dialer interface {
	Dial(ctx context.Context, chainKey string, hops []config.HopSpec, network, addr string) (net.Conn, error)
	Prune(activeKeys map[string]struct{})
}

// EntryStatus 用于展示每条运行中通道的状态摘要。
type EntryStatus struct {
	Kind        string // "TCP" 或 "SOCKS5"
	Name        string
	ListenAddr  string
	Target      string
	Via         string
	ActiveConns int64
	TotalConns  int64
}

type runningTunnel struct {
	cfg    config.TunnelConfig
	ln     net.Listener
	cancel context.CancelFunc

	activeConns atomic.Int64
	totalConns  atomic.Int64
}

type runningSocks5 struct {
	cfg config.Socks5Config
	srv *socks5.Server
}

type runningHTTPProxy struct {
	cfg config.HTTPProxyConfig
	srv *httpproxy.Server
}

// Manager 统一管理所有 TCP 端口转发通道、SOCKS5 动态代理与 HTTP 反向代理，支持增量热重载。
type Manager struct {
	mu      sync.Mutex
	dialer  Dialer
	logger  *slog.Logger
	ctx     context.Context
	cancel  context.CancelFunc
	tunnels map[string]*runningTunnel    // key = ResolvedBindAddr
	socks   map[string]*runningSocks5    // key = ResolvedBindAddr
	https   map[string]*runningHTTPProxy // key = ResolvedBindAddr
}

// NewManager 创建转发管理器。
func NewManager(parent context.Context, dialer Dialer, logger *slog.Logger) *Manager {
	if logger == nil {
		logger = slog.Default()
	}
	ctx, cancel := context.WithCancel(parent)
	return &Manager{
		dialer:  dialer,
		logger:  logger,
		ctx:     ctx,
		cancel:  cancel,
		tunnels: make(map[string]*runningTunnel),
		socks:   make(map[string]*runningSocks5),
		https:   make(map[string]*runningHTTPProxy),
	}
}

// Apply 按目标配置执行增量收敛：
// 未变更的通道保持监听与活跃连接不中断；新增通道立即启动；移除或变更的通道先停后启。
func (m *Manager) Apply(cfg *config.Config) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	desiredTunnels := make(map[string]config.TunnelConfig)
	for _, t := range cfg.Tunnels {
		if t.IsEnabled() {
			desiredTunnels[t.ResolvedBindAddr] = t
		}
	}
	desiredSocks := make(map[string]config.Socks5Config)
	for _, s := range cfg.Socks5 {
		if s.IsEnabled() {
			desiredSocks[s.ResolvedBindAddr] = s
		}
	}
	desiredHTTP := make(map[string]config.HTTPProxyConfig)
	for _, hp := range cfg.HTTPProxies {
		if hp.IsEnabled() {
			desiredHTTP[hp.ResolvedBindAddr] = hp
		}
	}

	// 1. 先停掉已删除、禁用或指纹发生变化的通道（释放旧端口）
	for addr, rt := range m.tunnels {
		next, exists := desiredTunnels[addr]
		if !exists || next.Fingerprint != rt.cfg.Fingerprint {
			m.logger.Info("停止 TCP 通道", "name", rt.cfg.Name, "listen", addr)
			rt.stop()
			delete(m.tunnels, addr)
		}
	}
	for addr, rs := range m.socks {
		next, exists := desiredSocks[addr]
		if !exists || next.Fingerprint != rs.cfg.Fingerprint {
			m.logger.Info("停止 SOCKS5 代理", "name", rs.cfg.Name, "listen", addr)
			_ = rs.srv.Close()
			delete(m.socks, addr)
		}
	}
	for addr, rh := range m.https {
		next, exists := desiredHTTP[addr]
		if !exists || next.Fingerprint != rh.cfg.Fingerprint {
			m.logger.Info("停止 HTTP 反向代理", "name", rh.cfg.Name, "listen", addr)
			_ = rh.srv.Close()
			delete(m.https, addr)
		}
	}

	// 2. 启动新增或已变更的 TCP 通道
	var errs []error
	for addr, tc := range desiredTunnels {
		if _, running := m.tunnels[addr]; running {
			continue
		}
		rt, err := m.startTunnel(tc)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		m.tunnels[addr] = rt
		m.logger.Info("TCP 通道已就绪",
			"name", tc.Name,
			"listen", tc.ResolvedBindAddr,
			"remote", tc.ResolvedRemoteAddr,
			"via", strings.Join(tc.Via, " -> "),
		)
	}

	// 3. 启动新增或已变更的 SOCKS5 代理
	for addr, sc := range desiredSocks {
		if _, running := m.socks[addr]; running {
			continue
		}
		rs, err := m.startSocks5(sc)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		m.socks[addr] = rs
		m.logger.Info("SOCKS5 代理已就绪",
			"name", sc.Name,
			"listen", sc.ResolvedBindAddr,
			"via", strings.Join(sc.Via, " -> "),
		)
	}

	// 4. 启动新增或已变更的 HTTP 反向代理
	for addr, hc := range desiredHTTP {
		if _, running := m.https[addr]; running {
			continue
		}
		rh, err := m.startHTTPProxy(hc)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		m.https[addr] = rh
		m.logger.Info("HTTP 反向代理已就绪",
			"name", hc.Name,
			"listen", hc.ResolvedBindAddr,
			"target", hc.ResolvedTarget,
			"via", strings.Join(hc.Via, " -> "),
		)
	}

	// 5. 回收不再被任何活跃通道引用的 SSH 链路
	activeChains := make(map[string]struct{})
	for _, rt := range m.tunnels {
		activeChains[rt.cfg.ChainKey] = struct{}{}
	}
	for _, rs := range m.socks {
		activeChains[rs.cfg.ChainKey] = struct{}{}
	}
	for _, rh := range m.https {
		activeChains[rh.cfg.ChainKey] = struct{}{}
	}
	m.dialer.Prune(activeChains)

	return errors.Join(errs...)
}

// Status 返回所有运行中通道的有序状态快照。
func (m *Manager) Status() []EntryStatus {
	m.mu.Lock()
	defer m.mu.Unlock()

	list := make([]EntryStatus, 0, len(m.tunnels)+len(m.socks)+len(m.https))
	for _, rt := range m.tunnels {
		list = append(list, EntryStatus{
			Kind:        "TCP",
			Name:        rt.cfg.Name,
			ListenAddr:  rt.cfg.ResolvedBindAddr,
			Target:      rt.cfg.ResolvedRemoteAddr,
			Via:         strings.Join(rt.cfg.Via, " -> "),
			ActiveConns: rt.activeConns.Load(),
			TotalConns:  rt.totalConns.Load(),
		})
	}
	for _, rs := range m.socks {
		active, total := rs.srv.Stats()
		list = append(list, EntryStatus{
			Kind:        "SOCKS5",
			Name:        rs.cfg.Name,
			ListenAddr:  rs.cfg.ResolvedBindAddr,
			Target:      "动态目标（由远端解析）",
			Via:         strings.Join(rs.cfg.Via, " -> "),
			ActiveConns: active,
			TotalConns:  total,
		})
	}
	for _, rh := range m.https {
		active, total := rh.srv.Stats()
		list = append(list, EntryStatus{
			Kind:        "HTTP",
			Name:        rh.cfg.Name,
			ListenAddr:  rh.cfg.ResolvedBindAddr,
			Target:      rh.cfg.ResolvedTarget,
			Via:         strings.Join(rh.cfg.Via, " -> "),
			ActiveConns: active,
			TotalConns:  total,
		})
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].Kind != list[j].Kind {
			return list[i].Kind < list[j].Kind
		}
		return list[i].ListenAddr < list[j].ListenAddr
	})
	return list
}

// Close 停止全部监听并取消上下文。
func (m *Manager) Close() {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.cancel()
	for addr, rt := range m.tunnels {
		rt.stop()
		delete(m.tunnels, addr)
	}
	for addr, rs := range m.socks {
		_ = rs.srv.Close()
		delete(m.socks, addr)
	}
	for addr, rh := range m.https {
		_ = rh.srv.Close()
		delete(m.https, addr)
	}
}

func (m *Manager) startTunnel(tc config.TunnelConfig) (*runningTunnel, error) {
	ln, err := net.Listen("tcp", tc.ResolvedBindAddr)
	if err != nil {
		return nil, fmt.Errorf("通道 [%s] 监听 %s 失败: %w", tc.Name, tc.ResolvedBindAddr, err)
	}
	tctx, cancel := context.WithCancel(m.ctx)
	rt := &runningTunnel{
		cfg:    tc,
		ln:     ln,
		cancel: cancel,
	}

	go m.acceptLoop(tctx, rt)
	return rt, nil
}

func (m *Manager) startSocks5(sc config.Socks5Config) (*runningSocks5, error) {
	chainKey := sc.ChainKey
	hops := sc.ResolvedHops
	srv := &socks5.Server{
		Name:       sc.Name,
		ListenAddr: sc.ResolvedBindAddr,
		Username:   sc.Username,
		Password:   sc.ResolvedPassword(),
		Logger:     m.logger,
		Dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return m.dialer.Dial(ctx, chainKey, hops, network, addr)
		},
	}
	if err := srv.Start(m.ctx); err != nil {
		return nil, err
	}
	return &runningSocks5{cfg: sc, srv: srv}, nil
}

func (m *Manager) startHTTPProxy(hc config.HTTPProxyConfig) (*runningHTTPProxy, error) {
	chainKey := hc.ChainKey
	hops := hc.ResolvedHops
	srv := &httpproxy.Server{
		Name:               hc.Name,
		ListenAddr:         hc.ResolvedBindAddr,
		TargetURL:          hc.ResolvedTarget,
		HostHeader:         hc.HostHeader,
		InsecureSkipVerify: hc.InsecureSkipVerify,
		Logger:             m.logger,
		Dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return m.dialer.Dial(ctx, chainKey, hops, network, addr)
		},
	}
	if err := srv.Start(m.ctx); err != nil {
		return nil, err
	}
	return &runningHTTPProxy{cfg: hc, srv: srv}, nil
}

func (m *Manager) acceptLoop(ctx context.Context, rt *runningTunnel) {
	for {
		conn, err := rt.ln.Accept()
		if err != nil {
			select {
			case <-ctx.Done():
				return
			default:
				if errors.Is(err, net.ErrClosed) {
					return
				}
				m.logger.Warn("TCP accept 异常", "name", rt.cfg.Name, "err", err)
				time.Sleep(100 * time.Millisecond)
				continue
			}
		}
		netutil.TuneTCPConn(conn)
		go m.handleConn(ctx, rt, conn)
	}
}

func (m *Manager) handleConn(ctx context.Context, rt *runningTunnel, local net.Conn) {
	defer local.Close()
	rt.activeConns.Add(1)
	rt.totalConns.Add(1)
	defer rt.activeConns.Add(-1)

	dialCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	remote, err := m.dialer.Dial(dialCtx, rt.cfg.ChainKey, rt.cfg.ResolvedHops, "tcp", rt.cfg.ResolvedRemoteAddr)
	cancel()
	if err != nil {
		m.logger.Warn("转发连接远端失败",
			"name", rt.cfg.Name,
			"client", local.RemoteAddr().String(),
			"remote", rt.cfg.ResolvedRemoteAddr,
			"err", err,
		)
		return
	}
	defer remote.Close()

	netutil.Relay(local, remote)
}

func (rt *runningTunnel) stop() {
	if rt.cancel != nil {
		rt.cancel()
	}
	if rt.ln != nil {
		_ = rt.ln.Close()
	}
}
