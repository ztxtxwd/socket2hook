package main

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// 常驻运行（无界面模式）的状态文件路径解析与维护。
//
// 默认状态目录：环境变量 SOCKET2HOOK_STATE_DIR 或 ~/.socket2hook/，
// 其中 socket2hook.pid 记录进程 pid，socket2hook.log 收集全部输出。
// 可用 --pidfile / --logfile 或环境变量 SOCKET2HOOK_PIDFILE /
// SOCKET2HOOK_LOGFILE 显式指定（优先级：命令行 > 环境变量 > 默认）。

type statePaths struct {
	StateDir   string
	Pidfile    string
	Logfile    string
	Statusfile string
}

func resolveStatePaths(pidfileOpt, logfileOpt, statusfileOpt string) statePaths {
	stateDir := os.Getenv("SOCKET2HOOK_STATE_DIR")
	if stateDir == "" {
		home, _ := os.UserHomeDir()
		stateDir = filepath.Join(home, ".socket2hook")
	}
	pidfile := firstNonEmpty(pidfileOpt, os.Getenv("SOCKET2HOOK_PIDFILE"), filepath.Join(stateDir, "socket2hook.pid"))
	logfile := firstNonEmpty(logfileOpt, os.Getenv("SOCKET2HOOK_LOGFILE"), filepath.Join(stateDir, "socket2hook.log"))
	statusfile := statusfileOpt
	if statusfile == "" {
		statusfile = os.Getenv("SOCKET2HOOK_STATUSFILE")
	}
	if statusfile == "" {
		// 默认与 pidfile 同目录：socket2hook.pid -> socket2hook.status.json
		if strings.HasSuffix(pidfile, ".pid") {
			statusfile = strings.TrimSuffix(pidfile, ".pid") + ".status.json"
		} else {
			statusfile = pidfile + ".status.json"
		}
	}
	return statePaths{StateDir: stateDir, Pidfile: pidfile, Logfile: logfile, Statusfile: statusfile}
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func readPidfile(path string) (pid int, exists bool, valid bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, false, false
	}
	firstLine := strings.TrimSpace(strings.SplitN(string(data), "\n", 2)[0])
	n, err := strconv.Atoi(firstLine)
	if err != nil || n <= 0 {
		return 0, true, false
	}
	return n, true, true
}

// readPidfileExe 读取 pidfile 第二行记录的可执行文件路径（旧格式 pidfile 无此行时返回 ""）。
func readPidfileExe(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	parts := strings.SplitN(string(data), "\n", 3)
	if len(parts) < 2 {
		return ""
	}
	return strings.TrimSpace(parts[1])
}

func writePidfile(path string, pid int, exe string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	content := strconv.Itoa(pid) + "\n"
	if exe != "" {
		content += exe + "\n"
	}
	return os.WriteFile(path, []byte(content), 0o644)
}

// openAppendLogFile 以追加模式打开日志文件（供 GUI 日志镜像与守护进程输出共用）。
func openAppendLogFile(path string) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	return os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
}

// removePidfileIfOwn 仅当 pidfile 内容仍是自己的 pid 时删除它。
func removePidfileIfOwn(path string, pid int) {
	if cur, exists, valid := readPidfile(path); exists && valid && cur == pid {
		_ = os.Remove(path)
	}
}

// processBelongsToSocket2hook 确认 pid 是否属于 socket2hook 进程。
// 校验顺序：/proc/<pid>/exe 与 pidfile 记录的可执行路径一致、
// exe 基名含 socket2hook、cmdline 含 socket2hook/cli.js/main.go 任一命中即为自家进程
// （二进制改名后仍能正确停止）。返回 (属于, 已知)；无 /proc 时为 (false, false)。
func processBelongsToSocket2hook(pid int, expectedExe string) (bool, bool) {
	known := false
	if exeLink, err := os.Readlink("/proc/" + strconv.Itoa(pid) + "/exe"); err == nil {
		known = true
		exeLink = strings.TrimSuffix(exeLink, " (deleted)")
		if expectedExe != "" && exeLink == expectedExe {
			return true, true
		}
		if strings.Contains(filepath.Base(exeLink), "socket2hook") {
			return true, true
		}
	}
	if data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/cmdline"); err == nil {
		known = true
		joined := strings.ReplaceAll(string(data), "\x00", " ")
		if strings.Contains(joined, "socket2hook") || strings.Contains(joined, "cli.js") || strings.Contains(joined, "main.go") {
			return true, true
		}
	}
	return false, known
}

// claimPidfile 在进程启动时写入自身 pid 与可执行路径；已有存活实例时返回错误。
func claimPidfile(path string) error {
	if pid, exists, valid := readPidfile(path); exists && valid && pid != os.Getpid() && pidAlive(pid) {
		return configErr("已有一个 socket2hook 实例正在运行 (pid=%d, pidfile: %s)；如需多实例请用 --pidfile 指定不同路径，或先执行 `socket2hook stop`", pid, path)
	}
	exe, _ := os.Executable()
	return writePidfile(path, os.Getpid(), exe)
}
