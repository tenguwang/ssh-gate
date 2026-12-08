package app

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"text/tabwriter"

	"ssh-gate/internal/config"
	"ssh-gate/internal/sshpool"
	"ssh-gate/internal/tunnel"
)

// Options 定义应用运行参数。
type Options struct {
	ConfigPath string
	CheckOnly  bool
	Warmup     bool
	LogLevel   string
}

// Run 启动并管理 ssh-gate 完整生命周期。
func Run(opts Options) error {
	logger := newLogger(opts.LogLevel)

	cfg, err := config.Load(opts.ConfigPath)
	if err != nil {
		return fmt.Errorf("加载配置失败 (%s): %w", opts.ConfigPath, err)
	}

	if opts.CheckOnly {
		fmt.Printf("配置文件校验通过: %s\n\n", opts.ConfigPath)
		printConfigSummary(cfg)
		return nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pool := sshpool.New(sshpool.Options{
		DialTimeout:         cfg.Defaults.DialTimeout(),
		KeepAliveInterval:   cfg.Defaults.KeepAliveInterval(),
		ServerAliveCountMax: cfg.Defaults.ServerAliveCountMax,
		ReconnectDelay:      cfg.Defaults.ReconnectWait(),
	}, logger)
	defer pool.CloseAll()

	if err := pool.PrepareKeys(cfg); err != nil {
		return fmt.Errorf("初始化 SSH 私钥失败: %w", err)
	}

	mgr := tunnel.NewManager(ctx, pool, logger)
	defer mgr.Close()

	if err := mgr.Apply(cfg); err != nil {
		logger.Error("部分通道启动失败", "err", err)
		if len(mgr.Status()) == 0 {
			return err
		}
	}

	printStatusTable(mgr.Status())
	if opts.Warmup {
		warmupChains(ctx, pool, cfg, logger)
	}

	logger.Info("ssh-gate 已启动（SIGHUP 热重载 / SIGUSR1 查看状态 / Ctrl+C 退出）",
		"pid", os.Getpid(),
		"config", opts.ConfigPath,
	)

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGUSR1)
	defer signal.Stop(sigCh)

	for sig := range sigCh {
		switch sig {
		case syscall.SIGHUP:
			handleReload(ctx, opts, pool, mgr, logger)
		case syscall.SIGUSR1:
			printStatusTable(mgr.Status())
		case syscall.SIGINT, syscall.SIGTERM:
			logger.Info("收到退出信号，正在优雅关闭所有通道与 SSH 链路", "signal", sig.String())
			cancel()
			mgr.Close()
			pool.CloseAll()
			return nil
		}
	}
	return nil
}

func handleReload(ctx context.Context, opts Options, pool *sshpool.Pool, mgr *tunnel.Manager, logger *slog.Logger) {
	logger.Info("收到 SIGHUP，开始热重载配置", "path", opts.ConfigPath)
	newCfg, err := config.Load(opts.ConfigPath)
	if err != nil {
		logger.Error("热重载失败，保持原有配置不变", "err", err)
		return
	}
	if err := pool.PrepareKeys(newCfg); err != nil {
		logger.Error("热重载初始化新私钥失败，保持原有配置不变", "err", err)
		return
	}
	pool.UpdateOptions(sshpool.Options{
		DialTimeout:         newCfg.Defaults.DialTimeout(),
		KeepAliveInterval:   newCfg.Defaults.KeepAliveInterval(),
		ServerAliveCountMax: newCfg.Defaults.ServerAliveCountMax,
		ReconnectDelay:      newCfg.Defaults.ReconnectWait(),
	})
	if err := mgr.Apply(newCfg); err != nil {
		logger.Error("热重载部分通道应用失败", "err", err)
	}
	printStatusTable(mgr.Status())
	if opts.Warmup {
		warmupChains(ctx, pool, newCfg, logger)
	}
}

func newLogger(levelStr string) *slog.Logger {
	var lvl slog.Level
	switch strings.ToLower(strings.TrimSpace(levelStr)) {
	case "debug":
		lvl = slog.LevelDebug
	case "warn", "warning":
		lvl = slog.LevelWarn
	case "error":
		lvl = slog.LevelError
	default:
		lvl = slog.LevelInfo
	}
	return slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: lvl}))
}

func warmupChains(ctx context.Context, pool *sshpool.Pool, cfg *config.Config, logger *slog.Logger) {
	seen := make(map[string][]config.HopSpec)
	for _, t := range cfg.Tunnels {
		if t.IsEnabled() {
			seen[t.ChainKey] = t.ResolvedHops
		}
	}
	for _, s := range cfg.Socks5 {
		if s.IsEnabled() {
			seen[s.ChainKey] = s.ResolvedHops
		}
	}
	for _, hp := range cfg.HTTPProxies {
		if hp.IsEnabled() {
			seen[hp.ChainKey] = hp.ResolvedHops
		}
	}
	for key, hops := range seen {
		k, h := key, hops
		go func() {
			if err := pool.Warmup(ctx, k, h); err != nil {
				logger.Warn("SSH 链路预热失败（首次访问时将自动重试）", "err", err)
			}
		}()
	}
}

func printConfigSummary(cfg *config.Config) {
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "类型\t名称\t监听地址\t目标地址\t跳板链路")
	for _, t := range cfg.Tunnels {
		if !t.IsEnabled() {
			continue
		}
		fmt.Fprintf(w, "TCP\t%s\t%s\t%s\t%s\n",
			t.Name, t.ResolvedBindAddr, t.ResolvedRemoteAddr, strings.Join(t.Via, " -> "))
	}
	for _, s := range cfg.Socks5 {
		if !s.IsEnabled() {
			continue
		}
		fmt.Fprintf(w, "SOCKS5\t%s\t%s\t%s\t%s\n",
			s.Name, s.ResolvedBindAddr, "动态目标（远端解析）", strings.Join(s.Via, " -> "))
	}
	for _, hp := range cfg.HTTPProxies {
		if !hp.IsEnabled() {
			continue
		}
		fmt.Fprintf(w, "HTTP\t%s\t%s\t%s\t%s\n",
			hp.Name, hp.ResolvedBindAddr, hp.ResolvedTarget, strings.Join(hp.Via, " -> "))
	}
	_ = w.Flush()
}

func printStatusTable(entries []tunnel.EntryStatus) {
	if len(entries) == 0 {
		fmt.Println("当前没有已启用的通道。")
		return
	}
	fmt.Println()
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "类型\t名称\t监听地址\t目标地址\t跳板链路\t活跃/累计连接")
	for _, e := range entries {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%d/%d\n",
			e.Kind, e.Name, e.ListenAddr, e.Target, e.Via, e.ActiveConns, e.TotalConns)
	}
	_ = w.Flush()
	fmt.Println()
}
