package socks5

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net"
	"testing"
)

func TestServerDomainConnectAndRelay(t *testing.T) {
	// 启动本地回显服务器模拟远端数据库
	echoLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("启动 echo 服务失败: %v", err)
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

	var dialedTarget string
	srv := &Server{
		Name:       "test-socks5",
		ListenAddr: "127.0.0.1:0",
		Username:   "admin",
		Password:   "secret123",
		Dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
			dialedTarget = addr
			return net.Dial(network, echoLn.Addr().String())
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := srv.Start(ctx); err != nil {
		t.Fatalf("启动 SOCKS5 失败: %v", err)
	}
	defer srv.Close()

	conn, err := net.Dial("tcp", srv.Addr())
	if err != nil {
		t.Fatalf("连接 SOCKS5 失败: %v", err)
	}
	defer conn.Close()

	// 1. 认证方式协商（账号密码）
	_, _ = conn.Write([]byte{0x05, 0x01, 0x02})
	resp := make([]byte, 2)
	if _, err := io.ReadFull(conn, resp); err != nil || resp[0] != 0x05 || resp[1] != 0x02 {
		t.Fatalf("认证协商失败: %v %x", err, resp)
	}

	// 2. 发送用户名/密码
	authBuf := bytes.NewBuffer([]byte{0x01})
	authBuf.WriteByte(byte(len("admin")))
	authBuf.WriteString("admin")
	authBuf.WriteByte(byte(len("secret123")))
	authBuf.WriteString("secret123")
	_, _ = conn.Write(authBuf.Bytes())

	if _, err := io.ReadFull(conn, resp); err != nil || resp[0] != 0x01 || resp[1] != 0x00 {
		t.Fatalf("账密认证失败: %v %x", err, resp)
	}

	// 3. 发送 CONNECT 域名请求（验证内网域名原样透传）
	domain := "pg-prod.internal.example.com"
	req := bytes.NewBuffer([]byte{0x05, 0x01, 0x00, 0x03, byte(len(domain))})
	req.WriteString(domain)
	portBytes := make([]byte, 2)
	binary.BigEndian.PutUint16(portBytes, 5432)
	req.Write(portBytes)
	_, _ = conn.Write(req.Bytes())

	reply := make([]byte, 10)
	if _, err := io.ReadFull(conn, reply); err != nil || reply[1] != 0x00 {
		t.Fatalf("CONNECT 响应失败: %v %x", err, reply)
	}

	// 4. 验证数据双向转发
	payload := []byte("SELECT 1; -- postgresql wire test")
	if _, err := conn.Write(payload); err != nil {
		t.Fatalf("写入数据失败: %v", err)
	}
	got := make([]byte, len(payload))
	if _, err := io.ReadFull(conn, got); err != nil {
		t.Fatalf("读取回显失败: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("回显不一致: got=%q want=%q", got, payload)
	}
	if dialedTarget != domain+":5432" {
		t.Fatalf("透传域名不匹配: got=%q", dialedTarget)
	}
}
