package sshpool

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"sync"
	"time"

	"db-tunnel/internal/config"

	"golang.org/x/crypto/ssh"
)

// Options 控制 SSH 连接池的超时、心跳和重连参数。
type Options struct {
	DialTimeout         time.Duration
	KeepAliveInterval   time.Duration
	ServerAliveCountMax int
	ReconnectDelay      time.Duration
	// PassphrasePrompter 可自定义加密私钥口令读取函数（默认在交互式终端无回显读取）。
	PassphrasePrompter func(keyPath string) (string, error)
}

// Pool 维护按链路复用的多跳 SSH 连接池。
type Pool struct {
	mu     sync.Mutex
	opts   Options
	logger *slog.Logger
	chains map[string]*chainEntry
	closed bool

	keyMu       sync.Mutex
	signerCache map[string]ssh.Signer // keyPath -> 已解锁的 ssh.Signer
}

type chainEntry struct {
	key  string
	hops []config.HopSpec

	mu          sync.Mutex
	clients     []*ssh.Client // 从第一跳到最后一跳，关闭时逆序释放
	stopKA      chan struct{}
	closed      bool
	lastConnect time.Time
}

// New 创建新的 SSH 链路连接池。
func New(opts Options, logger *slog.Logger) *Pool {
	if opts.DialTimeout <= 0 {
		opts.DialTimeout = 10 * time.Second
	}
	if opts.KeepAliveInterval <= 0 {
		opts.KeepAliveInterval = 30 * time.Second
	}
	if opts.ServerAliveCountMax <= 0 {
		opts.ServerAliveCountMax = 3
	}
	if opts.ReconnectDelay <= 0 {
		opts.ReconnectDelay = 3 * time.Second
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Pool{
		opts:        opts,
		logger:      logger,
		chains:      make(map[string]*chainEntry),
		signerCache: make(map[string]ssh.Signer),
	}
}

// UpdateOptions 在热重载时更新默认超时与心跳参数。
func (p *Pool) UpdateOptions(opts Options) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if opts.DialTimeout > 0 {
		p.opts.DialTimeout = opts.DialTimeout
	}
	if opts.KeepAliveInterval > 0 {
		p.opts.KeepAliveInterval = opts.KeepAliveInterval
	}
	if opts.ServerAliveCountMax > 0 {
		p.opts.ServerAliveCountMax = opts.ServerAliveCountMax
	}
	if opts.ReconnectDelay > 0 {
		p.opts.ReconnectDelay = opts.ReconnectDelay
	}
}

// Warmup 预热指定 SSH 链路（异步或启动校验时调用）。
func (p *Pool) Warmup(ctx context.Context, chainKey string, hops []config.HopSpec) error {
	_, err := p.getClient(ctx, chainKey, hops)
	return err
}

// Dial 通过指定的多跳 SSH 链路连接远端目标地址（如内网 RDS 域名:端口）。
// 若复用中的 SSH 链路已意外断开，会自动重连并重试一次。
func (p *Pool) Dial(ctx context.Context, chainKey string, hops []config.HopSpec, network, addr string) (net.Conn, error) {
	entry, err := p.getOrCreateEntry(chainKey, hops)
	if err != nil {
		return nil, err
	}

	for attempt := 0; attempt < 2; attempt++ {
		client, err := p.ensureConnected(ctx, entry)
		if err != nil {
			return nil, err
		}

		type dialRes struct {
			conn net.Conn
			err  error
		}
		ch := make(chan dialRes, 1)
		go func() {
			c, derr := client.Dial(network, addr)
			ch <- dialRes{conn: c, err: derr}
		}()

		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case res := <-ch:
			if res.err == nil {
				return res.conn, nil
			}
			if attempt == 0 && !isClientAlive(client, 2*time.Second) {
				p.logger.Warn("检测到 SSH 链路已失效，正在自动重连",
					"chain", chainDisplay(hops),
					"target", addr,
					"err", res.err,
				)
				entry.resetIfMatch(client)
				continue
			}
			return nil, fmt.Errorf("通过链路 [%s] 连接目标 %s 失败: %w", chainDisplay(hops), addr, res.err)
		}
	}
	return nil, fmt.Errorf("通过链路 [%s] 连接目标 %s 失败（重连后仍不可用）", chainDisplay(hops), addr)
}

// Prune 关闭不再被任何配置引用的旧链路。
func (p *Pool) Prune(activeKeys map[string]struct{}) {
	p.mu.Lock()
	var toClose []*chainEntry
	for k, e := range p.chains {
		if _, ok := activeKeys[k]; !ok {
			toClose = append(toClose, e)
			delete(p.chains, k)
		}
	}
	p.mu.Unlock()

	for _, e := range toClose {
		p.logger.Info("回收未使用的 SSH 链路", "chain", chainDisplay(e.hops))
		e.close()
	}
}

// CloseAll 关闭连接池中所有 SSH 链路。
func (p *Pool) CloseAll() {
	p.mu.Lock()
	p.closed = true
	entries := make([]*chainEntry, 0, len(p.chains))
	for k, e := range p.chains {
		entries = append(entries, e)
		delete(p.chains, k)
	}
	p.mu.Unlock()

	for _, e := range entries {
		e.close()
	}
}

func (p *Pool) getClient(ctx context.Context, chainKey string, hops []config.HopSpec) (*ssh.Client, error) {
	entry, err := p.getOrCreateEntry(chainKey, hops)
	if err != nil {
		return nil, err
	}
	return p.ensureConnected(ctx, entry)
}

func (p *Pool) getOrCreateEntry(chainKey string, hops []config.HopSpec) (*chainEntry, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil, errors.New("SSH 连接池已关闭")
	}
	if e, ok := p.chains[chainKey]; ok {
		return e, nil
	}
	copied := make([]config.HopSpec, len(hops))
	copy(copied, hops)
	e := &chainEntry{
		key:  chainKey,
		hops: copied,
	}
	p.chains[chainKey] = e
	return e, nil
}

func (p *Pool) ensureConnected(ctx context.Context, entry *chainEntry) (*ssh.Client, error) {
	entry.mu.Lock()
	defer entry.mu.Unlock()

	if entry.closed {
		return nil, errors.New("SSH 链路已关闭")
	}
	if len(entry.clients) > 0 {
		return entry.clients[len(entry.clients)-1], nil
	}

	p.mu.Lock()
	opts := p.opts
	p.mu.Unlock()

	p.logger.Info("正在建立 SSH 跳板链路", "chain", chainDisplay(entry.hops))
	clients, err := p.dialChain(ctx, entry.hops, opts.DialTimeout)
	if err != nil {
		return nil, err
	}

	entry.clients = clients
	entry.lastConnect = time.Now()
	stopKA := make(chan struct{})
	entry.stopKA = stopKA

	lastClient := clients[len(clients)-1]
	go p.keepAliveLoop(entry, lastClient, stopKA, opts)

	p.logger.Info("SSH 跳板链路建立成功", "chain", chainDisplay(entry.hops))
	return lastClient, nil
}

func (p *Pool) keepAliveLoop(entry *chainEntry, client *ssh.Client, stopCh <-chan struct{}, opts Options) {
	ticker := time.NewTicker(opts.KeepAliveInterval)
	defer ticker.Stop()

	failCount := 0
	for {
		select {
		case <-stopCh:
			return
		case <-ticker.C:
			if isClientAlive(client, 5*time.Second) {
				failCount = 0
				continue
			}
			failCount++
			p.logger.Warn("SSH 链路心跳超时",
				"chain", chainDisplay(entry.hops),
				"fail_count", failCount,
				"max", opts.ServerAliveCountMax,
			)
			if failCount >= opts.ServerAliveCountMax {
				p.logger.Error("SSH 链路心跳连续失败，断开等待重连", "chain", chainDisplay(entry.hops))
				entry.resetIfMatch(client)
				return
			}
		}
	}
}

func (e *chainEntry) resetIfMatch(target *ssh.Client) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.clients) == 0 || e.clients[len(e.clients)-1] != target {
		return
	}
	e.closeClientsLocked()
}

func (e *chainEntry) close() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.closed = true
	e.closeClientsLocked()
}

func (e *chainEntry) closeClientsLocked() {
	if e.stopKA != nil {
		close(e.stopKA)
		e.stopKA = nil
	}
	for i := len(e.clients) - 1; i >= 0; i-- {
		_ = e.clients[i].Close()
	}
	e.clients = nil
}

func isClientAlive(client *ssh.Client, timeout time.Duration) bool {
	done := make(chan error, 1)
	go func() {
		_, _, err := client.SendRequest("keepalive@openssh.com", true, nil)
		done <- err
	}()
	select {
	case err := <-done:
		return err == nil
	case <-time.After(timeout):
		return false
	}
}

func chainDisplay(hops []config.HopSpec) string {
	parts := make([]string, len(hops))
	for i, h := range hops {
		parts[i] = fmt.Sprintf("%s(%s:%d)", h.Alias, h.Host, h.Port)
	}
	return strings.Join(parts, " -> ")
}
