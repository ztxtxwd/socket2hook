//go:build cli

// 命令行版：Windows 安装包把它放在 bin\ 并加入用户 PATH，使其成为控制台
// 程序（在 cmd/PowerShell 里输出、交互、退出码都正常）。它包含全部 CLI 与
// 配置逻辑，只是没有图形界面；不带参数运行时转发给同一安装目录中的桌面版。

package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

// desktopExeName 是桌面版可执行文件名。
func desktopExeName() string {
	if runtime.GOOS == "windows" {
		return "socket2hook.exe"
	}
	return "socket2hook"
}

// runGUI 打开桌面客户端。命令行版位于 <安装目录>\bin\，桌面版在上一层；
// 找不到时打印用法（命令行版本身没有图形界面）。
func runGUI() int {
	if exe, err := desktopExe(); err == nil {
		if err := exec.Command(exe).Start(); err == nil {
			return 0
		}
	}
	fmt.Fprintf(os.Stderr, "这是 socket2hook 的命令行版本；图形界面请从开始菜单打开。\n\n%s\n", usageText)
	return 2
}

func desktopExe() (string, error) {
	self, err := os.Executable()
	if err != nil {
		return "", err
	}
	if resolved, err := filepath.EvalSymlinks(self); err == nil {
		self = resolved
	}
	exe := filepath.Join(filepath.Dir(filepath.Dir(self)), desktopExeName())
	if strings.EqualFold(filepath.Clean(exe), filepath.Clean(self)) {
		// The layout is not bin\<name>.exe; never restart ourselves.
		return "", fmt.Errorf("desktop executable is the CLI executable")
	}
	if _, err := os.Stat(exe); err != nil {
		return "", err
	}
	return exe, nil
}
