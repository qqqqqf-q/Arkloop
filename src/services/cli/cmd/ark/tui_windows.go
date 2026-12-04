//go:build windows

package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
)

// Windows 没有 exec 替换进程，只能作为子进程运行并透传退出码
func execTUI(path string, args []string) error {
	cmd := exec.Command(path, args...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return &exitError{exitErr.ExitCode()}
		}
		return fmt.Errorf("run terminal UI: %w", err)
	}
	return nil
}
