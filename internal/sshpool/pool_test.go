package sshpool

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"net"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
)

func createEncryptedTestKey(t *testing.T, passphrase string) (string, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("生成测试密钥失败: %v", err)
	}
	block, err := ssh.MarshalPrivateKeyWithPassphrase(priv, "test-key", []byte(passphrase))
	if err != nil {
		t.Fatalf("加密测试密钥失败: %v", err)
	}
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "id_ed25519")
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(block), 0600); err != nil {
		t.Fatalf("写入私钥失败: %v", err)
	}
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatalf("生成公钥失败: %v", err)
	}
	if err := os.WriteFile(keyPath+".pub", ssh.MarshalAuthorizedKey(sshPub), 0644); err != nil {
		t.Fatalf("写入公钥失败: %v", err)
	}
	return keyPath, priv
}

func TestEncryptedKeyPassphraseEnvAndPromptCache(t *testing.T) {
	keyPath, _ := createEncryptedTestKey(t, "my-secret-pass")

	// 1. 通过环境变量解密
	t.Setenv("TEST_SSH_KEY_PASS", "my-secret-pass")
	pool1 := New(Options{}, nil)
	signer, usedAgent, err := pool1.resolveKeySigner(keyPath, "TEST_SSH_KEY_PASS", "", false)
	if err != nil || signer == nil || usedAgent {
		t.Fatalf("环境变量解密失败: signer=%v usedAgent=%v err=%v", signer, usedAgent, err)
	}

	// 2. 通过交互式 Prompter（首次输错，第二次输对）并验证缓存只问一次
	t.Setenv("SSH_AUTH_SOCK", "")
	prompts := 0
	pool2 := New(Options{
		PassphrasePrompter: func(path string) (string, error) {
			prompts++
			if prompts == 1 {
				return "wrong-pass", nil
			}
			return "my-secret-pass", nil
		},
	}, nil)

	signer2, usedAgent2, err := pool2.resolveKeySigner(keyPath, "", "", true)
	if err != nil || signer2 == nil || usedAgent2 {
		t.Fatalf("交互式解密失败: signer=%v usedAgent=%v err=%v", signer2, usedAgent2, err)
	}
	if prompts != 2 {
		t.Fatalf("期望询问 2 次（1 次错误 + 1 次正确），实际 %d 次", prompts)
	}

	// 再次读取同一路径私钥，应直接命中缓存，不再触发 prompter
	signer3, _, err := pool2.resolveKeySigner(keyPath, "", "", true)
	if err != nil || signer3 == nil {
		t.Fatalf("命中缓存失败: %v", err)
	}
	if prompts != 2 {
		t.Fatalf("命中缓存后不应再询问口令，实际询问次数=%d", prompts)
	}
}

func TestEncryptedKeyFallbackToSSHAgent(t *testing.T) {
	keyPath, priv := createEncryptedTestKey(t, "agent-secret-pass")

	// 启动本地测试 ssh-agent 并把私钥加进去（macOS unix socket 路径上限 104 字节，使用短路径）
	sockDir, err := os.MkdirTemp("/tmp", "agt-*")
	if err != nil {
		t.Fatalf("创建临时 socket 目录失败: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "a.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("监听测试 agent socket 失败: %v", err)
	}
	defer ln.Close()

	kr := agent.NewKeyring()
	if err := kr.Add(agent.AddedKey{PrivateKey: priv}); err != nil {
		t.Fatalf("向测试 agent 添加密钥失败: %v", err)
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_ = agent.ServeAgent(kr, conn)
			}(c)
		}
	}()

	t.Setenv("SSH_AUTH_SOCK", sockPath)
	pool := New(Options{}, nil)
	signer, usedAgent, err := pool.resolveKeySigner(keyPath, "", "", false)
	if err != nil {
		t.Fatalf("ssh-agent 托管加密私钥不应报错: %v", err)
	}
	if !usedAgent || signer != nil {
		t.Fatalf("期望交由 ssh-agent 处理: signer=%v usedAgent=%v", signer, usedAgent)
	}
}
