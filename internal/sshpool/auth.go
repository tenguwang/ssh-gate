package sshpool

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"os"
	"time"

	"ssh-gate/internal/config"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
	"golang.org/x/crypto/ssh/knownhosts"
	"golang.org/x/term"
)

// PrepareKeys 在启动转发前统一检查并解锁所有已启用通道引用到的加密私钥。
// 这样在终端交互输入口令时不会与并发日志交错，且同一把私钥只询问一次并缓存复用。
func (p *Pool) PrepareKeys(cfg *config.Config) error {
	seen := make(map[string]config.HopSpec)
	collect := func(hops []config.HopSpec) {
		for _, h := range hops {
			if h.IdentityFile != "" {
				if _, ok := seen[h.IdentityFile]; !ok {
					seen[h.IdentityFile] = h
				}
			}
		}
	}
	for _, t := range cfg.Tunnels {
		if t.IsEnabled() {
			collect(t.ResolvedHops)
		}
	}
	for _, s := range cfg.Socks5 {
		if s.IsEnabled() {
			collect(s.ResolvedHops)
		}
	}
	for _, hp := range cfg.HTTPProxies {
		if hp.IsEnabled() {
			collect(hp.ResolvedHops)
		}
	}

	for _, hop := range seen {
		_, usedAgent, err := p.resolveKeySigner(hop.IdentityFile, hop.PassphraseEnv, hop.Passphrase, true)
		if err != nil {
			return fmt.Errorf("准备跳板 [%s] 私钥失败: %w", hop.Alias, err)
		}
		if usedAgent {
			p.logger.Info("检测到加密私钥已托管于 ssh-agent，直接复用", "host", hop.Alias, "key", hop.IdentityFile)
		}
	}
	return nil
}

// resolveKeySigner 解析并缓存指定私钥。
// 返回 (signer, usedAgent, err)：若私钥已由 ssh-agent 托管且未显式提供口令，返回 (nil, true, nil) 交由 ssh-agent 签名。
func (p *Pool) resolveKeySigner(path, passphraseEnv, inlinePassphrase string, allowPrompt bool) (ssh.Signer, bool, error) {
	p.keyMu.Lock()
	defer p.keyMu.Unlock()

	if cached, ok := p.signerCache[path]; ok {
		return cached, false, nil
	}

	keyBytes, err := os.ReadFile(path)
	if err != nil {
		return nil, false, fmt.Errorf("读取私钥文件 %s 失败: %w", path, err)
	}

	// 1. 优先使用显式口令（环境变量优先于配置文件）
	pass := inlinePassphrase
	if passphraseEnv != "" {
		if envVal := os.Getenv(passphraseEnv); envVal != "" {
			pass = envVal
		}
	}
	if pass != "" {
		signer, perr := ssh.ParsePrivateKeyWithPassphrase(keyBytes, []byte(pass))
		if perr != nil {
			return nil, false, fmt.Errorf("使用提供的口令解密私钥 %s 失败: %w", path, perr)
		}
		p.signerCache[path] = signer
		return signer, false, nil
	}

	// 2. 尝试无口令直接解析
	signer, err := ssh.ParsePrivateKey(keyBytes)
	if err == nil {
		p.signerCache[path] = signer
		return signer, false, nil
	}

	var passMissing *ssh.PassphraseMissingError
	if !errors.As(err, &passMissing) {
		return nil, false, fmt.Errorf("解析私钥 %s 失败: %w", path, err)
	}

	// 3. 私钥有密码：先检查本机 ssh-agent（含 macOS Keychain）是否已加载该密钥
	if agentHasKey(path) {
		return nil, true, nil
	}

	// 4. 若允许交互提示，在终端隐藏输入读取私钥口令（最多重试 3 次）并缓存到内存
	if allowPrompt {
		prompter := p.opts.PassphrasePrompter
		if prompter == nil && term.IsTerminal(int(os.Stdin.Fd())) {
			prompter = defaultTerminalPrompter
		}
		if prompter != nil {
			for attempt := 1; attempt <= 3; attempt++ {
				inputPass, perr := prompter(path)
				if perr != nil {
					return nil, false, fmt.Errorf("读取私钥 %s 口令失败: %w", path, perr)
				}
				signer, perr = ssh.ParsePrivateKeyWithPassphrase(keyBytes, []byte(inputPass))
				if perr == nil {
					p.signerCache[path] = signer
					return signer, false, nil
				}
				if attempt < 3 {
					fmt.Fprintf(os.Stderr, "私钥口令不正确，请重试 (%d/3)\n", attempt)
				}
			}
			return nil, false, fmt.Errorf("私钥 %s 口令连续 3 次错误", path)
		}
	}

	return nil, false, fmt.Errorf(
		"私钥 %s 受密码保护：请执行 ssh-add（macOS 可用 ssh-add --apple-load-keychain）、在交互终端启动输入口令，或通过 passphrase_env 环境变量提供",
		path,
	)
}

func defaultTerminalPrompter(keyPath string) (string, error) {
	fmt.Fprintf(os.Stderr, "请输入 SSH 私钥 (%s) 的口令: ", keyPath)
	raw, err := term.ReadPassword(int(os.Stdin.Fd()))
	fmt.Fprintln(os.Stderr)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// agentHasKey 检查当前 SSH_AUTH_SOCK 中的 ssh-agent 是否已加载对应密钥。
func agentHasKey(keyPath string) bool {
	sock := os.Getenv("SSH_AUTH_SOCK")
	if sock == "" {
		return false
	}
	conn, err := net.DialTimeout("unix", sock, 2*time.Second)
	if err != nil {
		return false
	}
	defer conn.Close()

	keys, err := agent.NewClient(conn).List()
	if err != nil || len(keys) == 0 {
		return false
	}

	pubBytes, err := os.ReadFile(keyPath + ".pub")
	if err != nil {
		return true
	}
	pubKey, _, _, _, err := ssh.ParseAuthorizedKey(pubBytes)
	if err != nil {
		return true
	}
	wantMarshal := pubKey.Marshal()
	for _, k := range keys {
		if bytes.Equal(k.Marshal(), wantMarshal) {
			return true
		}
	}
	return false
}

func buildHostKeyCallback(hop config.HopSpec) (ssh.HostKeyCallback, error) {
	if hop.InsecureIgnoreHostKey {
		return ssh.InsecureIgnoreHostKey(), nil
	}
	khFile := hop.KnownHostsFile
	if khFile == "" {
		khFile = config.ExpandHome("~/.ssh/known_hosts")
	}
	cb, err := knownhosts.New(khFile)
	if err != nil {
		return nil, fmt.Errorf("加载 known_hosts(%s) 失败（如需跳过校验可设 insecure_ignore_host_key: true）: %w", khFile, err)
	}
	return cb, nil
}
