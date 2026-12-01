package socks5

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"db-tunnel/internal/netutil"
)

const (
	version5       = 0x05
	authNone       = 0x00
	authUserPass   = 0x02
	authNoAccept   = 0xFF
	cmdConnect     = 0x01
	atypIPv4       = 0x01
	atypDomainName = 0x03
	atypIPv6       = 0x04

	repSuccess          = 0x00
	repGeneralFailure   = 0x01
	repHostUnreachable  = 0x04
	repCmdNotSupported  = 0x07
	repAtypNotSupported = 0x08
)

// DialFunc 定义 SOCKS5 出口拨号函数（例如通过 SSH 跳板链路连接远端内网域名）。
type DialFunc func(ctx context.Context, network, addr string) (net.Conn, error)

// Server 为轻量高性能 SOCKS5（RFC 1928 / RFC 1929）代理服务端。
// 仅实现 TCP CONNECT，并将域名原样透传给远端 SSH 节点解析，适合数据库客户端动态代理。
type Server struct {
	Name       string
	ListenAddr string
	Username   string
	Password   string
	Dial       DialFunc
	Logger     *slog.Logger

	ln     net.Listener
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	activeConns atomic.Int64
	totalConns  atomic.Int64
}

// Start 启动 SOCKS5 监听循环。
func (s *Server) Start(parent context.Context) error {
	if s.Logger == nil {
		s.Logger = slog.Default()
	}
	ln, err := net.Listen("tcp", s.ListenAddr)
	if err != nil {
		return fmt.Errorf("SOCKS5 [%s] 监听 %s 失败: %w", s.Name, s.ListenAddr, err)
	}
	s.ln = ln
	s.ctx, s.cancel = context.WithCancel(parent)

	s.wg.Add(1)
	go s.acceptLoop()
	return nil
}

// Addr 返回实际监听地址（测试时若监听 :0 可获取随机端口）。
func (s *Server) Addr() string {
	if s.ln == nil {
		return s.ListenAddr
	}
	return s.ln.Addr().String()
}

// Stats 返回当前活跃连接数与累计连接数。
func (s *Server) Stats() (active, total int64) {
	return s.activeConns.Load(), s.totalConns.Load()
}

// Close 停止接收新连接（已建立的连接会随 context 取消或自然结束）。
func (s *Server) Close() error {
	if s.cancel != nil {
		s.cancel()
	}
	if s.ln != nil {
		return s.ln.Close()
	}
	return nil
}

func (s *Server) acceptLoop() {
	defer s.wg.Done()
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			select {
			case <-s.ctx.Done():
				return
			default:
				if errors.Is(err, net.ErrClosed) {
					return
				}
				s.Logger.Warn("SOCKS5 accept 异常", "name", s.Name, "err", err)
				time.Sleep(100 * time.Millisecond)
				continue
			}
		}
		netutil.TuneTCPConn(conn)
		go s.handleConn(conn)
	}
}

func (s *Server) handleConn(client net.Conn) {
	defer client.Close()
	s.activeConns.Add(1)
	s.totalConns.Add(1)
	defer s.activeConns.Add(-1)

	// 握手阶段设置 15 秒超时，防止慢连接占用协程
	_ = client.SetDeadline(time.Now().Add(15 * time.Second))
	if err := s.negotiateAuth(client); err != nil {
		s.Logger.Debug("SOCKS5 认证失败", "name", s.Name, "client", client.RemoteAddr(), "err", err)
		return
	}

	targetAddr, err := s.readRequest(client)
	if err != nil {
		s.Logger.Debug("SOCKS5 请求解析失败", "name", s.Name, "client", client.RemoteAddr(), "err", err)
		return
	}
	_ = client.SetDeadline(time.Time{})

	dialCtx, cancel := context.WithTimeout(s.ctx, 20*time.Second)
	remote, err := s.Dial(dialCtx, "tcp", targetAddr)
	cancel()
	if err != nil {
		_ = writeReply(client, repHostUnreachable)
		s.Logger.Warn("SOCKS5 转发拨号失败", "name", s.Name, "target", targetAddr, "err", err)
		return
	}
	defer remote.Close()

	if err := writeReply(client, repSuccess); err != nil {
		return
	}

	netutil.Relay(client, remote)
}

func (s *Server) negotiateAuth(conn net.Conn) error {
	header := make([]byte, 2)
	if _, err := io.ReadFull(conn, header); err != nil {
		return err
	}
	if header[0] != version5 {
		return fmt.Errorf("不支持的 SOCKS 版本: %d", header[0])
	}
	methods := make([]byte, header[1])
	if _, err := io.ReadFull(conn, methods); err != nil {
		return err
	}

	needAuth := s.Username != "" || s.Password != ""
	var chosen byte = authNoAccept
	for _, m := range methods {
		if needAuth && m == authUserPass {
			chosen = authUserPass
			break
		}
		if !needAuth && m == authNone {
			chosen = authNone
			break
		}
	}

	if _, err := conn.Write([]byte{version5, chosen}); err != nil {
		return err
	}
	if chosen == authNoAccept {
		return errors.New("客户端未提供可接受的认证方式")
	}
	if chosen == authUserPass {
		return s.verifyUserPass(conn)
	}
	return nil
}

func (s *Server) verifyUserPass(conn net.Conn) error {
	verLen := make([]byte, 2)
	if _, err := io.ReadFull(conn, verLen); err != nil {
		return err
	}
	if verLen[0] != 0x01 {
		return fmt.Errorf("无效的子协商版本: %d", verLen[0])
	}
	userBuf := make([]byte, verLen[1])
	if _, err := io.ReadFull(conn, userBuf); err != nil {
		return err
	}
	plen := make([]byte, 1)
	if _, err := io.ReadFull(conn, plen); err != nil {
		return err
	}
	passBuf := make([]byte, plen[0])
	if _, err := io.ReadFull(conn, passBuf); err != nil {
		return err
	}

	if string(userBuf) != s.Username || string(passBuf) != s.Password {
		_, _ = conn.Write([]byte{0x01, 0x01})
		return errors.New("SOCKS5 用户名或密码错误")
	}
	_, err := conn.Write([]byte{0x01, 0x00})
	return err
}

func (s *Server) readRequest(conn net.Conn) (string, error) {
	hdr := make([]byte, 4)
	if _, err := io.ReadFull(conn, hdr); err != nil {
		return "", err
	}
	if hdr[0] != version5 {
		return "", fmt.Errorf("无效版本: %d", hdr[0])
	}
	if hdr[1] != cmdConnect {
		_ = writeReply(conn, repCmdNotSupported)
		return "", fmt.Errorf("仅支持 CONNECT 命令，收到: %d", hdr[1])
	}

	var host string
	switch hdr[3] {
	case atypIPv4:
		ip := make([]byte, 4)
		if _, err := io.ReadFull(conn, ip); err != nil {
			return "", err
		}
		host = net.IP(ip).String()
	case atypIPv6:
		ip := make([]byte, 16)
		if _, err := io.ReadFull(conn, ip); err != nil {
			return "", err
		}
		host = net.IP(ip).String()
	case atypDomainName:
		lenBuf := make([]byte, 1)
		if _, err := io.ReadFull(conn, lenBuf); err != nil {
			return "", err
		}
		dom := make([]byte, lenBuf[0])
		if _, err := io.ReadFull(conn, dom); err != nil {
			return "", err
		}
		host = string(dom)
	default:
		_ = writeReply(conn, repAtypNotSupported)
		return "", fmt.Errorf("不支持的地址类型: %d", hdr[3])
	}

	portBuf := make([]byte, 2)
	if _, err := io.ReadFull(conn, portBuf); err != nil {
		return "", err
	}
	port := binary.BigEndian.Uint16(portBuf)
	return net.JoinHostPort(host, strconv.Itoa(int(port))), nil
}

func writeReply(conn net.Conn, rep byte) error {
	// VER=5, REP=rep, RSV=0, ATYP=IPv4, BND.ADDR=0.0.0.0, BND.PORT=0
	_, err := conn.Write([]byte{version5, rep, 0x00, atypIPv4, 0, 0, 0, 0, 0, 0})
	return err
}
