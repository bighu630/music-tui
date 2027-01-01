//go:build !linux

package main

import (
	"errors"
	"strings"

	"os"
)

// runPlatform 非 Linux 保持进程内单实例现状（不拆分 daemon）。
func runPlatform() error {
	for _, a := range os.Args[1:] {
		if a == "--daemon" || strings.HasPrefix(a, "--owner-fd") {
			return errors.New("后台 daemon 模式仅支持 Linux；请直接运行 TUI")
		}
	}
	return runLocal()
}
