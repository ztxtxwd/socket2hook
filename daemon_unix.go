//go:build !windows

package main

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// 平台相关小工具（Unix）。

func pidAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || err == syscall.EPERM
}

func killPid(pid int, sig syscall.Signal) error {
	return syscall.Kill(pid, sig)
}

// registerReloadSignal 把 SIGHUP 注册到同一信号通道（重载配置）。
func registerReloadSignal(ch chan<- os.Signal) {
	signal.Notify(ch, syscall.SIGHUP)
}

// sendReloadSignal 向进程发送 SIGHUP 请求重载配置（仅无界面模式注册了处理器；
// 调用方须先确认目标不是桌面客户端 GUI——GUI 靠配置文件监视热重载，不应发信号）。
func sendReloadSignal(pid int) error {
	return killPid(pid, syscall.SIGHUP)
}

// defaultEditorName 终端 `config edit` 未设置 EDITOR 时的默认编辑器。
func defaultEditorName() string { return "vi" }

// startDaemon 把自身以守护进程方式拉起：新会话、输出重定向到日志文件，
// 并等待子进程通过 fd=3 回报就绪（配置合法且连接流程已启动）。
func startDaemon(selfExe string, childArgv []string, paths statePaths) (int, error) {
	if pid, exists, valid := readPidfile(paths.Pidfile); exists && valid && pidAlive(pid) {
		return 0, fmt.Errorf("socket2hook 已在运行 (pid=%d)，请先执行 `socket2hook stop` 或直接在界面中增删应用", pid)
	}
	if err := os.MkdirAll(filepath.Dir(paths.Logfile), 0o755); err != nil {
		return 0, fmt.Errorf("创建日志目录失败: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(paths.Pidfile), 0o755); err != nil {
		return 0, fmt.Errorf("创建状态目录失败: %w", err)
	}
	logFile, err := os.OpenFile(paths.Logfile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return 0, fmt.Errorf("打开日志文件 %s 失败: %w", paths.Logfile, err)
	}
	defer logFile.Close()

	readyR, readyW, err := os.Pipe()
	if err != nil {
		return 0, fmt.Errorf("创建就绪管道失败: %w", err)
	}
	defer readyR.Close()

	cmd := exec.Command(selfExe, childArgv...)
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.Env = append(os.Environ(), "SOCKET2HOOK_DAEMON_CHILD=1")
	cmd.ExtraFiles = []*os.File{readyW}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		readyW.Close()
		return 0, fmt.Errorf("启动守护进程失败: %w", err)
	}
	readyW.Close()
	pid := cmd.Process.Pid

	readyCh := make(chan string, 1)
	go func() {
		line, _ := bufio.NewReader(readyR).ReadString('\n')
		readyCh <- strings.TrimSpace(line)
	}()

	select {
	case line := <-readyCh:
		if line != "READY" {
			// 子进程在就绪前退出（管道 EOF），等其真正结束并报告。
			_ = cmd.Wait()
			return 0, fmt.Errorf("守护进程启动失败，请查看日志: %s", paths.Logfile)
		}
		_ = cmd.Process.Release()
		return pid, nil
	case <-time.After(15 * time.Second):
		// 子进程可能只是较慢，仍在启动；分离它并提示查看状态。
		_ = cmd.Process.Release()
		return 0, fmt.Errorf("等待守护进程就绪超时（进程 pid=%d 可能仍在启动），请用 `socket2hook status` 确认并查看日志: %s", pid, paths.Logfile)
	}
}

// stopService 停止 pidfile 指向的守护进程（SIGTERM，超时后 SIGKILL）。
func stopService(paths statePaths) (string, error) {
	pid, exists, valid := readPidfile(paths.Pidfile)
	if !exists {
		return "", fmt.Errorf("socket2hook 未在运行（未找到 pidfile: %s）", paths.Pidfile)
	}
	if !valid {
		return "", fmt.Errorf("pidfile 内容损坏: %s", paths.Pidfile)
	}
	if !pidAlive(pid) {
		removePidfileIfOwn(paths.Pidfile, pid)
		return "", fmt.Errorf("socket2hook 未在运行（pidfile 已过期并已清理: %s）", paths.Pidfile)
	}
	if belongs, known := processBelongsToSocket2hook(pid, readPidfileExe(paths.Pidfile)); known && !belongs {
		return "", fmt.Errorf("pidfile 指向的进程 %d 不是 socket2hook，未发送停止信号", pid)
	}

	if err := killPid(pid, syscall.SIGTERM); err != nil {
		return "", fmt.Errorf("发送 SIGTERM 失败: %w", err)
	}
	for i := 0; i < 50; i++ {
		time.Sleep(100 * time.Millisecond)
		if !pidAlive(pid) {
			removePidfileIfOwn(paths.Pidfile, pid)
			return fmt.Sprintf("已停止 (pid=%d)", pid), nil
		}
	}
	_ = killPid(pid, syscall.SIGKILL)
	for i := 0; i < 20; i++ {
		time.Sleep(100 * time.Millisecond)
		if !pidAlive(pid) {
			removePidfileIfOwn(paths.Pidfile, pid)
			return fmt.Sprintf("进程未响应 SIGTERM，已强制终止 (pid=%d)", pid), nil
		}
	}
	return "", fmt.Errorf("停止失败：进程 %d 仍在运行", pid)
}
