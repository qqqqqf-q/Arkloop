package main

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// 与 TUI 的 parseFlags 保持一致；其余以 - 开头的参数仍按未知命令处理
var tuiFlags = map[string]struct{}{
	"--resume":    {},
	"--host":      {},
	"--token":     {},
	"--debug-sse": {},
}

func isTUIFlag(arg string) bool {
	name, _, _ := strings.Cut(arg, "=")
	_, ok := tuiFlags[name]
	return ok
}

func cmdTUI(args []string) error {
	path, err := tuiBinaryPath()
	if err != nil {
		return err
	}
	return execTUI(path, args)
}

// TUI 随 ark 一起分发在同一目录；/usr/local/bin/ark 是指向安装包的软链，需要先解开
func tuiBinaryPath() (string, error) {
	self, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("locate ark executable: %w", err)
	}
	self, err = filepath.EvalSymlinks(self)
	if err != nil {
		return "", fmt.Errorf("resolve ark executable: %w", err)
	}
	name := "arkloop-tui"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	path := filepath.Join(filepath.Dir(self), name)
	if _, err := os.Stat(path); err != nil {
		return "", fmt.Errorf("terminal UI not found: %w", err)
	}
	return path, nil
}
