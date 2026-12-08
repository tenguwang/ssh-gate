package config

import (
	"strings"
	"testing"
)

func TestParseValidConfigAndShorthands(t *testing.T) {
	raw := `
defaults:
  bind_host: 127.0.0.1
hosts:
  bastion:
    host: 192.168.10.12
    port: 10022
    user: ops
  cloud_ecs:
    host: 203.0.113.51
    port: 10022
    user: root
tunnels:
  - name: pg-main
    local_port: 15432
    via: [bastion, cloud_ecs]
    type: pg
    remote_host: pg-prod.internal.example.com
  - name: mysql-one-line
    local_port: 13306
    via: [bastion, cloud_ecs]
    remote: db2.internal.example.com:3306
  - name: pg-host-with-port
    local_port: 15499
    via: [bastion, cloud_ecs]
    type: pg
    remote_host: pg-prod.internal.example.com:5499
socks5:
  - name: cloud-socks
    local_port: 10801
    via: [bastion, cloud_ecs]
http_proxies:
  - name: nacos-web
    local_port: 18848
    via: [bastion, cloud_ecs]
    target: http://nacos.internal.example.com:8848
    insecure_skip_verify: true
`
	cfg, err := Parse([]byte(raw))
	if err != nil {
		t.Fatalf("Parse 失败: %v", err)
	}
	if len(cfg.Tunnels) != 3 {
		t.Fatalf("期望 3 条 tunnel，实际 %d", len(cfg.Tunnels))
	}
	if got := cfg.Tunnels[0].ResolvedRemoteAddr; got != "pg-prod.internal.example.com:5432" {
		t.Fatalf("PG 默认端口解析错误: %s", got)
	}
	if got := cfg.Tunnels[1].ResolvedRemoteAddr; got != "db2.internal.example.com:3306" {
		t.Fatalf("remote 单行解析错误: %s", got)
	}
	if got := cfg.Tunnels[2].ResolvedRemoteAddr; got != "pg-prod.internal.example.com:5499" {
		t.Fatalf("remote_host 带端口兼容解析错误: %s", got)
	}
	if cfg.Tunnels[0].ChainKey != cfg.Tunnels[1].ChainKey {
		t.Fatalf("相同 via 链路应共享 ChainKey: %s vs %s", cfg.Tunnels[0].ChainKey, cfg.Tunnels[1].ChainKey)
	}
	if cfg.Tunnels[0].ChainKey != cfg.Socks5[0].ChainKey {
		t.Fatalf("SOCKS5 与 TCP 相同 via 应共享 ChainKey")
	}
	if len(cfg.HTTPProxies) != 1 || cfg.HTTPProxies[0].ResolvedTarget != "http://nacos.internal.example.com:8848" {
		t.Fatalf("HTTPProxy 解析失败: %+v", cfg.HTTPProxies)
	}
	if cfg.Tunnels[0].ChainKey != cfg.HTTPProxies[0].ChainKey {
		t.Fatalf("HTTPProxy 与 TCP 相同 via 应共享 ChainKey")
	}
}

func TestParsePortConflict(t *testing.T) {
	raw := `
hosts:
  h1:
    host: 10.0.0.1
    user: root
tunnels:
  - name: t1
    local_port: 15432
    via: [h1]
    remote: db1:5432
socks5:
  - name: s1
    local_port: 15432
    via: [h1]
`
	_, err := Parse([]byte(raw))
	if err == nil || !strings.Contains(err.Error(), "监听地址冲突") {
		t.Fatalf("期望报监听地址冲突，实际: %v", err)
	}
}

func TestParseUnknownHostAlias(t *testing.T) {
	raw := `
hosts:
  h1:
    host: 10.0.0.1
    user: root
tunnels:
  - name: t1
    local_port: 15432
    via: [missing_host]
    remote: db1:5432
`
	_, err := Parse([]byte(raw))
	if err == nil || !strings.Contains(err.Error(), "missing_host") {
		t.Fatalf("期望报未找到别名，实际: %v", err)
	}
}
