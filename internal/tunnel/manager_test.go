package tunnel

import (
	"bytes"
	"context"
	"io"
	"net"
	"strconv"
	"sync"
	"testing"

	"db-tunnel/internal/config"
)

type mockDialer struct {
	mu           sync.Mutex
	targetAddr   string
	prunedActive map[string]struct{}
}

func (m *mockDialer) Dial(ctx context.Context, chainKey string, hops []config.HopSpec, network, addr string) (net.Conn, error) {
	return net.Dial(network, m.targetAddr)
}

func (m *mockDialer) Prune(activeKeys map[string]struct{}) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.prunedActive = activeKeys
}

func getFreePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("获取空闲端口失败: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

func TestManagerForwardAndIncrementalReload(t *testing.T) {
	// 启动模拟远端数据库回显服务
	echoLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("启动 echo 失败: %v", err)
	}
	defer echoLn.Close()
	go func() {
		for {
			c, err := echoLn.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
			}(c)
		}
	}()

	dialer := &mockDialer{targetAddr: echoLn.Addr().String()}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	mgr := NewManager(ctx, dialer, nil)
	defer mgr.Close()

	p1 := getFreePort(t)
	p2 := getFreePort(t)

	parsed1, err := config.Parse([]byte(
		"hosts:\n  h1:\n    host: 10.0.0.1\n    user: root\ntunnels:\n  - name: t1\n    local_port: " +
			strconv.Itoa(p1) + "\n    via: [h1]\n    remote: db1.internal:5432\n",
	))
	if err != nil {
		t.Fatalf("解析 cfg1 失败: %v", err)
	}

	if err := mgr.Apply(parsed1); err != nil {
		t.Fatalf("首次 Apply 失败: %v", err)
	}

	// 建立一条长连接并在热重载期间保持不中断
	conn1, err := net.Dial("tcp", parsed1.Tunnels[0].ResolvedBindAddr)
	if err != nil {
		t.Fatalf("连接 t1 失败: %v", err)
	}
	defer conn1.Close()

	// 增量热重载：保留 t1 不变，新增 t2
	parsed2, err := config.Parse([]byte(
		"hosts:\n  h1:\n    host: 10.0.0.1\n    user: root\ntunnels:\n" +
			"  - name: t1\n    local_port: " + strconv.Itoa(p1) + "\n    via: [h1]\n    remote: db1.internal:5432\n" +
			"  - name: t2\n    local_port: " + strconv.Itoa(p2) + "\n    via: [h1]\n    remote: db2.internal:3306\n",
	))
	if err != nil {
		t.Fatalf("解析 cfg2 失败: %v", err)
	}
	if err := mgr.Apply(parsed2); err != nil {
		t.Fatalf("热重载 Apply 失败: %v", err)
	}

	// 验证热重载后，旧连接 conn1 依然可用
	msg := []byte("keepalive-after-reload")
	if _, err := conn1.Write(msg); err != nil {
		t.Fatalf("热重载后旧连接写入失败: %v", err)
	}
	buf := make([]byte, len(msg))
	if _, err := io.ReadFull(conn1, buf); err != nil || !bytes.Equal(buf, msg) {
		t.Fatalf("热重载后旧连接读取失败: %v %q", err, buf)
	}

	// 验证新通道 t2 已就绪
	conn2, err := net.Dial("tcp", parsed2.Tunnels[1].ResolvedBindAddr)
	if err != nil {
		t.Fatalf("连接新增通道 t2 失败: %v", err)
	}
	_ = conn2.Close()

	if len(mgr.Status()) != 2 {
		t.Fatalf("期望 2 条活跃通道，实际 %d", len(mgr.Status()))
	}
}
