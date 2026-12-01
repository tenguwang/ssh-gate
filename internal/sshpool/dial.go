package sshpool

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"db-tunnel/internal/config"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
)

func (p *Pool) dialChain(ctx context.Context, hops []config.HopSpec, timeout time.Duration) ([]*ssh.Client, error) {
	if len(hops) == 0 {
		return nil, errors.New("SSH 跳板链路为空")
	}

	clients := make([]*ssh.Client, 0, len(hops))
	cleanup := func() {
		for i := len(clients) - 1; i >= 0; i-- {
			_ = clients[i].Close()
		}
	}

	for i, hop := range hops {
		sshCfg, agentConn, err := p.buildClientConfig(hop, timeout)
		if err != nil {
			cleanup()
			return nil, fmt.Errorf("构建跳板 [%s] SSH 配置失败: %w", hop.Alias, err)
		}

		addr := net.JoinHostPort(hop.Host, strconv.Itoa(hop.Port))
		var rawConn net.Conn
		if i == 0 {
			dialer := &net.Dialer{Timeout: timeout, KeepAlive: 30 * time.Second}
			rawConn, err = dialer.DialContext(ctx, "tcp", addr)
		} else {
			rawConn, err = clients[i-1].Dial("tcp", addr)
		}
		if err != nil {
			if agentConn != nil {
				_ = agentConn.Close()
			}
			cleanup()
			return nil, fmt.Errorf("连接跳板 [%s](%s) 失败: %w", hop.Alias, addr, err)
		}

		_ = rawConn.SetDeadline(time.Now().Add(timeout))
		cconn, chans, reqs, err := ssh.NewClientConn(rawConn, addr, sshCfg)
		_ = rawConn.SetDeadline(time.Time{})
		if agentConn != nil {
			_ = agentConn.Close()
		}
		if err != nil {
			_ = rawConn.Close()
			cleanup()
			return nil, fmt.Errorf("SSH 握手/认证跳板 [%s](%s) 失败: %w", hop.Alias, addr, err)
		}

		clients = append(clients, ssh.NewClient(cconn, chans, reqs))
	}

	return clients, nil
}

func (p *Pool) buildClientConfig(hop config.HopSpec, timeout time.Duration) (*ssh.ClientConfig, net.Conn, error) {
	var auths []ssh.AuthMethod
	var agentConn net.Conn

	// 1. 显式指定的私钥文件（支持缓存、环境变量口令、ssh-agent 托管与交互输入）
	if hop.IdentityFile != "" {
		signer, _, err := p.resolveKeySigner(hop.IdentityFile, hop.PassphraseEnv, hop.Passphrase, true)
		if err != nil {
			return nil, nil, err
		}
		if signer != nil {
			auths = append(auths, ssh.PublicKeys(signer))
		}
	}

	// 2. 自动尝试本机 ssh-agent（支持 macOS Keychain 托管密钥，如 ssh-add --apple-load-keychain）
	if sock := os.Getenv("SSH_AUTH_SOCK"); sock != "" {
		if conn, err := net.Dial("unix", sock); err == nil {
			agentConn = conn
			agClient := agent.NewClient(conn)
			auths = append(auths, ssh.PublicKeysCallback(agClient.Signers))
		}
	}

	// 3. 若未显式指定私钥，尝试默认私钥路径 (~/.ssh/id_ed25519, ~/.ssh/id_rsa)
	if hop.IdentityFile == "" {
		if home, err := os.UserHomeDir(); err == nil {
			for _, name := range []string{"id_ed25519", "id_rsa"} {
				keyPath := filepath.Join(home, ".ssh", name)
				if _, err := os.Stat(keyPath); err != nil {
					continue
				}
				if signer, _, err := p.resolveKeySigner(keyPath, hop.PassphraseEnv, hop.Passphrase, false); err == nil && signer != nil {
					auths = append(auths, ssh.PublicKeys(signer))
				}
			}
		}
	}

	// 4. 密码认证（优先从环境变量读取，避免明文落盘）
	pwd := hop.Password
	if hop.PasswordEnv != "" {
		pwd = os.Getenv(hop.PasswordEnv)
	}
	if pwd != "" {
		auths = append(auths,
			ssh.Password(pwd),
			ssh.KeyboardInteractive(func(user, instruction string, questions []string, echos []bool) ([]string, error) {
				answers := make([]string, len(questions))
				for i := range questions {
					answers[i] = pwd
				}
				return answers, nil
			}),
		)
	}

	if len(auths) == 0 {
		return nil, agentConn, errors.New("未找到可用的 SSH 认证方式（请配置 identity_file、启动 ssh-agent 或设置 password_env）")
	}

	hostKeyCB, err := buildHostKeyCallback(hop)
	if err != nil {
		if agentConn != nil {
			_ = agentConn.Close()
		}
		return nil, nil, err
	}

	return &ssh.ClientConfig{
		User:            hop.User,
		Auth:            auths,
		HostKeyCallback: hostKeyCB,
		Timeout:         timeout,
	}, agentConn, nil
}
