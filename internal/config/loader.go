package config

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// Load 从指定 YAML 文件加载、规范化并校验配置。
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("读取配置文件 %s 失败: %w", path, err)
	}
	return Parse(data)
}

// Parse 解析 YAML 字节流并执行完整校验。
func Parse(data []byte) (*Config, error) {
	var cfg Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("解析 YAML 配置失败: %w", err)
	}
	if err := cfg.normalizeAndValidate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

func (c *Config) normalizeAndValidate() error {
	if c.Defaults.BindHost == "" {
		c.Defaults.BindHost = "127.0.0.1"
	}
	if c.Defaults.DialTimeoutSec <= 0 {
		c.Defaults.DialTimeoutSec = 10
	}
	if c.Defaults.ServerAliveInterval <= 0 {
		c.Defaults.ServerAliveInterval = 30
	}
	if c.Defaults.ServerAliveCountMax <= 0 {
		c.Defaults.ServerAliveCountMax = 3
	}
	if c.Defaults.ReconnectDelay <= 0 {
		c.Defaults.ReconnectDelay = 3
	}
	defaultIgnoreHostKey := true
	if c.Defaults.InsecureIgnoreHostKey != nil {
		defaultIgnoreHostKey = *c.Defaults.InsecureIgnoreHostKey
	}
	if c.Defaults.KnownHostsFile != "" {
		c.Defaults.KnownHostsFile = ExpandHome(c.Defaults.KnownHostsFile)
		if c.Defaults.InsecureIgnoreHostKey == nil {
			defaultIgnoreHostKey = false
		}
	}

	for alias, h := range c.Hosts {
		if strings.TrimSpace(h.Host) == "" {
			return fmt.Errorf("hosts.%s 缺少 host 地址", alias)
		}
		if strings.TrimSpace(h.User) == "" {
			return fmt.Errorf("hosts.%s 缺少 user 用户名", alias)
		}
		if h.Port <= 0 {
			h.Port = 22
		}
		if h.IdentityFile != "" {
			h.IdentityFile = ExpandHome(h.IdentityFile)
		}
		if h.KnownHostsFile != "" {
			h.KnownHostsFile = ExpandHome(h.KnownHostsFile)
		}
		c.Hosts[alias] = h
	}

	usedBindAddrs := make(map[string]string)

	for i := range c.Tunnels {
		t := &c.Tunnels[i]
		if strings.TrimSpace(t.Name) == "" {
			t.Name = fmt.Sprintf("tunnel-%d", i+1)
		}
		if !t.IsEnabled() {
			continue
		}
		if t.LocalPort < 1 || t.LocalPort > 65535 {
			return fmt.Errorf("通道 [%s] 的 local_port(%d) 无效，需在 1~65535 之间", t.Name, t.LocalPort)
		}
		bindHost := t.BindHost
		if bindHost == "" {
			bindHost = c.Defaults.BindHost
		}
		t.ResolvedBindAddr = net.JoinHostPort(bindHost, strconv.Itoa(t.LocalPort))
		if prev, exists := usedBindAddrs[t.ResolvedBindAddr]; exists {
			return fmt.Errorf("监听地址冲突：%s 同时被 [%s] 与 [%s] 使用", t.ResolvedBindAddr, prev, t.Name)
		}
		usedBindAddrs[t.ResolvedBindAddr] = t.Name

		remoteAddr, err := resolveRemoteAddr(t.Remote, t.RemoteHost, t.RemotePort, t.Type)
		if err != nil {
			return fmt.Errorf("通道 [%s] 目标地址配置错误: %w", t.Name, err)
		}
		t.ResolvedRemoteAddr = remoteAddr

		hops, chainKey, err := c.resolveVia(t.Via, defaultIgnoreHostKey)
		if err != nil {
			return fmt.Errorf("通道 [%s] 链路配置错误: %w", t.Name, err)
		}
		t.ResolvedHops = hops
		t.ChainKey = chainKey
		t.Fingerprint = hashStruct(struct {
			Bind   string
			Remote string
			Chain  string
		}{t.ResolvedBindAddr, t.ResolvedRemoteAddr, t.ChainKey})
	}

	for i := range c.Socks5 {
		s := &c.Socks5[i]
		if strings.TrimSpace(s.Name) == "" {
			s.Name = fmt.Sprintf("socks5-%d", i+1)
		}
		if !s.IsEnabled() {
			continue
		}
		if s.LocalPort < 1 || s.LocalPort > 65535 {
			return fmt.Errorf("SOCKS5 [%s] 的 local_port(%d) 无效，需在 1~65535 之间", s.Name, s.LocalPort)
		}
		bindHost := s.BindHost
		if bindHost == "" {
			bindHost = c.Defaults.BindHost
		}
		s.ResolvedBindAddr = net.JoinHostPort(bindHost, strconv.Itoa(s.LocalPort))
		if prev, exists := usedBindAddrs[s.ResolvedBindAddr]; exists {
			return fmt.Errorf("监听地址冲突：%s 同时被 [%s] 与 [%s] 使用", s.ResolvedBindAddr, prev, s.Name)
		}
		usedBindAddrs[s.ResolvedBindAddr] = s.Name

		hops, chainKey, err := c.resolveVia(s.Via, defaultIgnoreHostKey)
		if err != nil {
			return fmt.Errorf("SOCKS5 [%s] 链路配置错误: %w", s.Name, err)
		}
		s.ResolvedHops = hops
		s.ChainKey = chainKey

		pwd := s.ResolvedPassword()
		s.Fingerprint = hashStruct(struct {
			Bind  string
			Chain string
			User  string
			Pass  string
		}{s.ResolvedBindAddr, s.ChainKey, s.Username, pwd})
	}

	for i := range c.HTTPProxies {
		hp := &c.HTTPProxies[i]
		if strings.TrimSpace(hp.Name) == "" {
			hp.Name = fmt.Sprintf("http-%d", i+1)
		}
		if !hp.IsEnabled() {
			continue
		}
		if hp.LocalPort < 1 || hp.LocalPort > 65535 {
			return fmt.Errorf("HTTP 代理 [%s] 的 local_port(%d) 无效，需在 1~65535 之间", hp.Name, hp.LocalPort)
		}
		bindHost := hp.BindHost
		if bindHost == "" {
			bindHost = c.Defaults.BindHost
		}
		hp.ResolvedBindAddr = net.JoinHostPort(bindHost, strconv.Itoa(hp.LocalPort))
		if prev, exists := usedBindAddrs[hp.ResolvedBindAddr]; exists {
			return fmt.Errorf("监听地址冲突：%s 同时被 [%s] 与 [%s] 使用", hp.ResolvedBindAddr, prev, hp.Name)
		}
		usedBindAddrs[hp.ResolvedBindAddr] = hp.Name

		targetURL, err := resolveHTTPTarget(hp.Target)
		if err != nil {
			return fmt.Errorf("HTTP 代理 [%s] target 配置错误: %w", hp.Name, err)
		}
		hp.ResolvedTarget = targetURL

		hops, chainKey, err := c.resolveVia(hp.Via, defaultIgnoreHostKey)
		if err != nil {
			return fmt.Errorf("HTTP 代理 [%s] 链路配置错误: %w", hp.Name, err)
		}
		hp.ResolvedHops = hops
		hp.ChainKey = chainKey
		hp.Fingerprint = hashStruct(struct {
			Bind       string
			Target     string
			HostHeader string
			Insecure   bool
			Chain      string
		}{hp.ResolvedBindAddr, hp.ResolvedTarget, hp.HostHeader, hp.InsecureSkipVerify, hp.ChainKey})
	}

	return nil
}

func (c *Config) resolveVia(via []string, defaultIgnoreHostKey bool) ([]HopSpec, string, error) {
	if len(via) == 0 {
		return nil, "", errors.New("via 至少需要指定一个 hosts 中的跳板机别名")
	}
	hops := make([]HopSpec, 0, len(via))
	for _, alias := range via {
		h, ok := c.Hosts[alias]
		if !ok {
			return nil, "", fmt.Errorf("未在 hosts 中找到别名 %q", alias)
		}
		ignoreKey := defaultIgnoreHostKey
		knownHosts := h.KnownHostsFile
		if knownHosts == "" {
			knownHosts = c.Defaults.KnownHostsFile
		}
		if h.InsecureIgnoreHostKey != nil {
			ignoreKey = *h.InsecureIgnoreHostKey
		} else if h.KnownHostsFile != "" {
			ignoreKey = false
		}
		hops = append(hops, HopSpec{
			Alias:                 alias,
			Host:                  h.Host,
			Port:                  h.Port,
			User:                  h.User,
			IdentityFile:          h.IdentityFile,
			PassphraseEnv:         h.PassphraseEnv,
			Passphrase:            h.Passphrase,
			PasswordEnv:           h.PasswordEnv,
			Password:              h.Password,
			KnownHostsFile:        knownHosts,
			InsecureIgnoreHostKey: ignoreKey,
		})
	}
	chainKey := strings.Join(via, "->") + "#" + hashStruct(hops)[:12]
	return hops, chainKey, nil
}

func resolveRemoteAddr(remote, remoteHost string, remotePort int, dbType string) (string, error) {
	remote = strings.TrimSpace(remote)
	remoteHost = strings.TrimSpace(remoteHost)

	if remote != "" {
		if host, portStr, err := net.SplitHostPort(remote); err == nil {
			p, perr := strconv.Atoi(portStr)
			if perr != nil || p < 1 || p > 65535 {
				return "", fmt.Errorf("remote 端口无效: %q", portStr)
			}
			if host == "" {
				return "", errors.New("remote 缺少主机名")
			}
			return net.JoinHostPort(host, portStr), nil
		}
		remoteHost = remote
	}

	if remoteHost == "" {
		return "", errors.New("必须填写 remote 或 remote_host")
	}

	// 兼容防呆：若用户在 remote_host 中误写了 "host:port"（如域名:5499），自动拆分主机与端口，避免拼接出 [host:port]:5432。
	if host, portStr, err := net.SplitHostPort(remoteHost); err == nil {
		p, perr := strconv.Atoi(portStr)
		if perr != nil || p < 1 || p > 65535 {
			return "", fmt.Errorf("remote_host 中的端口无效: %q", portStr)
		}
		if host == "" {
			return "", errors.New("remote_host 缺少主机名")
		}
		remoteHost = host
		if remotePort <= 0 {
			remotePort = p
		}
	}

	port := remotePort
	if port <= 0 && dbType != "" {
		if p, ok := DefaultPorts[strings.ToLower(strings.TrimSpace(dbType))]; ok {
			port = p
		} else {
			return "", fmt.Errorf("未知的 type %q，请显式填写 remote_port 或 remote: host:port", dbType)
		}
	}
	if port < 1 || port > 65535 {
		return "", errors.New("缺少有效的 remote_port（也可通过 type: pg/mysql/redis 等自动补全默认端口）")
	}
	return net.JoinHostPort(remoteHost, strconv.Itoa(port)), nil
}

func resolveHTTPTarget(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", errors.New("必须填写 target（例如 http://127.0.0.1:8848）")
	}
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("无效的 URL %q: %w", raw, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("仅支持 http 或 https 协议，收到: %q", u.Scheme)
	}
	if u.Host == "" {
		return "", fmt.Errorf("target 缺少主机名: %q", raw)
	}
	return u.String(), nil
}

// ExpandHome 将路径开头的 ~ 展开为当前用户的 HOME 目录。
func ExpandHome(p string) string {
	if p == "" || !strings.HasPrefix(p, "~") {
		return p
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return p
	}
	if p == "~" {
		return home
	}
	if strings.HasPrefix(p, "~/") {
		return filepath.Join(home, p[2:])
	}
	return p
}

func hashStruct(v any) string {
	b, _ := json.Marshal(v)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
