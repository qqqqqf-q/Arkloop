//go:build !windows

package main

import (
	"fmt"
	"os"
	"syscall"
)

// 直接替换进程，终端控制权和退出码都交给 TUI
func execTUI(path string, args []string) error {
	if err := syscall.Exec(path, append([]string{path}, args...), os.Environ()); err != nil {
		return fmt.Errorf("exec terminal UI: %w", err)
	}
	return nil
}
