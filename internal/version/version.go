package version

import "fmt"

// 以下变量通过编译期 -ldflags 注入。
var (
	Version   = "dev"
	Commit    = "none"
	BuildTime = "unknown"
)

// String 返回格式化的版本信息。
func String() string {
	return fmt.Sprintf("db-tunnel %s (commit: %s, built: %s)", Version, Commit, BuildTime)
}
