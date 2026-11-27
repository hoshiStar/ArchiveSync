//go:build !(windows || darwin)

// archivesync-tray 的非图形平台占位实现（任务卡 P0-1.1 实现要点第 1 条）：
// 托盘 GUI 只在 windows/darwin 编译，其他平台保持 `go build ./...`、
// `go test ./...` 可用，不引入任何 GUI 依赖。
package main

import (
	"fmt"
	"os"
)

func main() {
	fmt.Fprintln(os.Stderr, "archivesync-tray 只支持 Windows 与 macOS 的托盘环境；当前平台请使用 archivesync-agent。")
	os.Exit(2)
}
