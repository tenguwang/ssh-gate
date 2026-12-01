package main

import (
	"flag"
	"fmt"
	"os"

	"db-tunnel/internal/app"
	"db-tunnel/internal/version"
)

func main() {
	var (
		opts    app.Options
		showVer bool
	)

	flag.StringVar(&opts.ConfigPath, "c", "tunnels.yaml", "配置文件路径 (YAML)")
	flag.StringVar(&opts.ConfigPath, "config", "tunnels.yaml", "配置文件路径 (YAML)")
	flag.BoolVar(&opts.CheckOnly, "check", false, "仅校验配置文件并打印解析结果后退出")
	flag.BoolVar(&opts.Warmup, "warmup", true, "启动或重载后在后台异步预热 SSH 链路")
	flag.StringVar(&opts.LogLevel, "log-level", "info", "日志级别: debug, info, warn, error")
	flag.BoolVar(&showVer, "version", false, "显示版本信息")
	flag.Parse()

	if showVer {
		fmt.Println(version.String())
		return
	}

	if err := app.Run(opts); err != nil {
		fmt.Fprintf(os.Stderr, "启动失败: %v\n", err)
		os.Exit(1)
	}
}
