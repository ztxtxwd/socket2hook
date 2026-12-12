//go:build windows

package main

import (
	"fmt"
	"os"
	"syscall"

	"golang.org/x/sys/windows"
)

// Windows 下不支持守护进程拉起与 Unix 信号：请直接运行二进制（GUI 或命令行常驻窗口）。

const stillActive = 259 // STILL_ACTIVE

func pidAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return false
	}
	defer windows.CloseHandle(h)
	var code uint32
	if err := windows.GetExitCodeProcess(h, &code); err != nil {
		return false
	}
	return code == stillActive
}

func killPid(pid int, sig syscall.Signal) error {
	proc, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	return proc.Signal(sig)
}

func registerReloadSignal(ch chan<- os.Signal) {}

// sendReloadSignal Windows 无 SIGHUP；配置文件变更由监视自动热重载，无需信号。
func sendReloadSignal(pid int) error {
	return fmt.Errorf("当前平台不支持 SIGHUP 重载信号；直接编辑配置文件即可热重载")
}

// defaultEditorName 终端 `config edit` 未设置 EDITOR 时的默认编辑器。
func defaultEditorName() string { return "notepad.exe" }

func startDaemon(selfExe string, childArgv []string, paths statePaths) (int, error) {
	return 0, fmt.Errorf("当前平台不支持守护进程模式，请直接运行 `socket2hook`（桌面客户端）或 `socket2hook start`（命令行常驻）")
}

func stopService(paths statePaths) (string, error) {
	return "", fmt.Errorf("当前平台不支持守护进程停止命令，请直接关闭运行中的进程")
}
