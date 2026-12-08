package config

import (
	"os"
	"time"
)

// DefaultPorts 常见数据库/Web/中间件服务的默认端口映射，便于配置简写。
var DefaultPorts = map[string]int{
	"pg":         5432,
	"postgres":   5432,
	"postgresql": 5432,
	"mysql":      3306,
	"mariadb":    3306,
	"redis":      6379,
	"mssql":      1433,
	"sqlserver":  1433,
	"oracle":     1521,
	"mongo":      27017,
	"mongodb":    27017,
	"clickhouse": 9000,
	"ssh":        22,
	"http":       80,
	"https":      443,
	"nacos":      8848,
	"grafana":    3000,
	"kibana":     5601,
}

// Config 为顶层配置文件结构。
type Config struct {
	Defaults    DefaultsConfig        `yaml:"defaults"`
	Hosts       map[string]HostConfig `yaml:"hosts"`
	Tunnels     []TunnelConfig        `yaml:"tunnels"`
	Socks5      []Socks5Config        `yaml:"socks5"`
	HTTPProxies []HTTPProxyConfig     `yaml:"http_proxies"`
}

// DefaultsConfig 定义全局默认参数。
type DefaultsConfig struct {
	BindHost              string `yaml:"bind_host"`
	DialTimeoutSec        int    `yaml:"dial_timeout"`
	ServerAliveInterval   int    `yaml:"server_alive_interval"`
	ServerAliveCountMax   int    `yaml:"server_alive_count_max"`
	ReconnectDelay        int    `yaml:"reconnect_delay"`
	KnownHostsFile        string `yaml:"known_hosts_file"`
	InsecureIgnoreHostKey *bool  `yaml:"insecure_ignore_host_key"`
}

// HostConfig 定义可复用的跳板机/线上 SSH 主机。
type HostConfig struct {
	Host                  string `yaml:"host" json:"host"`
	Port                  int    `yaml:"port" json:"port"`
	User                  string `yaml:"user" json:"user"`
	IdentityFile          string `yaml:"identity_file" json:"identity_file"`
	PassphraseEnv         string `yaml:"passphrase_env" json:"passphrase_env"`
	Passphrase            string `yaml:"passphrase" json:"-"` // 仅兜底兼容，推荐优先用 ssh-agent、终端交互输入或 passphrase_env
	PasswordEnv           string `yaml:"password_env" json:"password_env"`
	Password              string `yaml:"password" json:"-"` // 仅兜底兼容，推荐优先使用私钥或 password_env
	KnownHostsFile        string `yaml:"known_hosts_file" json:"known_hosts_file"`
	InsecureIgnoreHostKey *bool  `yaml:"insecure_ignore_host_key" json:"insecure_ignore_host_key"`
}

// TunnelConfig 定义一条静态 TCP 端口转发通道。
type TunnelConfig struct {
	Name       string   `yaml:"name"`
	Enabled    *bool    `yaml:"enabled"`
	BindHost   string   `yaml:"bind_host"`
	LocalPort  int      `yaml:"local_port"`
	Via        []string `yaml:"via"`
	Type       string   `yaml:"type"`
	Remote     string   `yaml:"remote"`
	RemoteHost string   `yaml:"remote_host"`
	RemotePort int      `yaml:"remote_port"`

	// 以下为规范化后的解析字段（不序列化到 YAML）。
	ResolvedBindAddr   string    `yaml:"-"`
	ResolvedRemoteAddr string    `yaml:"-"`
	ResolvedHops       []HopSpec `yaml:"-"`
	ChainKey           string    `yaml:"-"`
	Fingerprint        string    `yaml:"-"`
}

// Socks5Config 定义一个经由指定 SSH 链路出口的动态 SOCKS5 代理端口。
type Socks5Config struct {
	Name        string   `yaml:"name"`
	Enabled     *bool    `yaml:"enabled"`
	BindHost    string   `yaml:"bind_host"`
	LocalPort   int      `yaml:"local_port"`
	Via         []string `yaml:"via"`
	Username    string   `yaml:"username"`
	PasswordEnv string   `yaml:"password_env"`
	Password    string   `yaml:"password"`

	// 以下为规范化后的解析字段。
	ResolvedBindAddr string    `yaml:"-"`
	ResolvedHops     []HopSpec `yaml:"-"`
	ChainKey         string    `yaml:"-"`
	Fingerprint      string    `yaml:"-"`
}

// HopSpec 表示单跳 SSH 节点的完整运行参数（含别名）。
type HopSpec struct {
	Alias                 string `json:"alias"`
	Host                  string `json:"host"`
	Port                  int    `json:"port"`
	User                  string `json:"user"`
	IdentityFile          string `json:"identity_file"`
	PassphraseEnv         string `json:"passphrase_env"`
	Passphrase            string `json:"passphrase"`
	PasswordEnv           string `json:"password_env"`
	Password              string `json:"password"`
	KnownHostsFile        string `json:"known_hosts_file"`
	InsecureIgnoreHostKey bool   `json:"insecure_ignore_host_key"`
}

// HTTPProxyConfig 定义一个经由指定 SSH 链路出口的七层 HTTP/HTTPS 反向代理端口。
// 适用于 Nacos、Grafana、Kibana 等云上内网 Web 控制台（支持自动改写 Host 头与跳过自签证书校验）。
type HTTPProxyConfig struct {
	Name               string   `yaml:"name"`
	Enabled            *bool    `yaml:"enabled"`
	BindHost           string   `yaml:"bind_host"`
	LocalPort          int      `yaml:"local_port"`
	Via                []string `yaml:"via"`
	Target             string   `yaml:"target"`
	HostHeader         string   `yaml:"host_header"`
	InsecureSkipVerify bool     `yaml:"insecure_skip_verify"`

	// 以下为规范化后的解析字段。
	ResolvedBindAddr string    `yaml:"-"`
	ResolvedTarget   string    `yaml:"-"`
	ResolvedHops     []HopSpec `yaml:"-"`
	ChainKey         string    `yaml:"-"`
	Fingerprint      string    `yaml:"-"`
}

// IsEnabled 返回通道是否启用（未配置时默认 true）。
func (t TunnelConfig) IsEnabled() bool {
	return t.Enabled == nil || *t.Enabled
}

// IsEnabled 返回 SOCKS5 通道是否启用（未配置时默认 true）。
func (s Socks5Config) IsEnabled() bool {
	return s.Enabled == nil || *s.Enabled
}

// IsEnabled 返回 HTTP 反向代理通道是否启用（未配置时默认 true）。
func (h HTTPProxyConfig) IsEnabled() bool {
	return h.Enabled == nil || *h.Enabled
}

// ResolvedPassword 读取 SOCKS5 代理鉴权密码（优先环境变量）。
func (s Socks5Config) ResolvedPassword() string {
	if s.PasswordEnv != "" {
		return os.Getenv(s.PasswordEnv)
	}
	return s.Password
}

// DialTimeout 返回连接建立超时时间。
func (d DefaultsConfig) DialTimeout() time.Duration {
	return time.Duration(d.DialTimeoutSec) * time.Second
}

// KeepAliveInterval 返回 SSH 心跳周期。
func (d DefaultsConfig) KeepAliveInterval() time.Duration {
	return time.Duration(d.ServerAliveInterval) * time.Second
}

// ReconnectWait 返回断线重连基础等待时间。
func (d DefaultsConfig) ReconnectWait() time.Duration {
	return time.Duration(d.ReconnectDelay) * time.Second
}
