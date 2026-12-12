package main

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestResolveStatePathsEnv(t *testing.T) {
	stateDir := filepath.Join(os.TempDir(), "s2h-state-test")
	t.Setenv("SOCKET2HOOK_STATE_DIR", stateDir)
	t.Setenv("SOCKET2HOOK_PIDFILE", "")
	t.Setenv("SOCKET2HOOK_LOGFILE", "")
	t.Setenv("SOCKET2HOOK_STATUSFILE", "")
	p := resolveStatePaths("", "", "")
	if p.Pidfile != filepath.Join(stateDir, "socket2hook.pid") || p.Logfile != filepath.Join(stateDir, "socket2hook.log") ||
		p.Statusfile != filepath.Join(stateDir, "socket2hook.status.json") {
		t.Errorf("默认路径错误: %+v", p)
	}
	p = resolveStatePaths("/custom/p.pid", "/custom/l.log", "")
	if p.Pidfile != "/custom/p.pid" || p.Logfile != "/custom/l.log" || p.Statusfile != "/custom/p.status.json" {
		t.Errorf("显式路径未优先/statusfile 未随 pidfile 推导: %+v", p)
	}
	p = resolveStatePaths("/custom/p.pid", "/custom/l.log", "/custom/s.json")
	if p.Statusfile != "/custom/s.json" {
		t.Errorf("显式 statusfile 未优先: %+v", p)
	}
}

func TestPidfileLifecycle(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "socket2hook.pid")
	self := os.Getpid()
	if err := writePidfile(path, self, "/tmp/fake-exe"); err != nil {
		t.Fatal(err)
	}
	pid, exists, valid := readPidfile(path)
	if !exists || !valid || pid != self {
		t.Fatalf("读取 pidfile 失败: pid=%d exists=%v valid=%v", pid, exists, valid)
	}
	if got := readPidfileExe(path); got != "/tmp/fake-exe" {
		t.Errorf("pidfile 记录的 exe 路径读取错误: %q", got)
	}
	// 内容为他人 pid 时 removeIfOwn 不应删除
	other := self + 1
	_ = writePidfile(path, other, "")
	removePidfileIfOwn(path, self)
	if _, exists, _ := readPidfile(path); !exists {
		t.Error("removeIfOwn 不应删除他人的 pidfile")
	}
	removePidfileIfOwn(path, other)
	if _, exists, _ := readPidfile(path); exists {
		t.Error("removeIfOwn 应删除自己的 pidfile")
	}
	if !pidAlive(self) {
		t.Error("自身 pid 应存活")
	}
	if pidAlive(999_999_999) {
		t.Error("不存在的 pid 不应存活")
	}
}

func TestClaimPidfileConflict(t *testing.T) {
	path := filepath.Join(t.TempDir(), "socket2hook.pid")
	parent := os.Getppid()
	if parent <= 0 || parent == os.Getpid() {
		t.Skip("无可用父进程 pid")
	}
	if err := writePidfile(path, parent, ""); err != nil {
		t.Fatal(err)
	}
	if err := claimPidfile(path); err == nil {
		t.Error("已有存活实例时 claim 应失败")
	}
}

func TestWatchConfigFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	os.WriteFile(path, []byte(`{}`), 0o600)

	changed := make(chan struct{}, 1)
	stop := watchConfigFile(path, 50*time.Millisecond, 50*time.Millisecond, func() {
		select {
		case changed <- struct{}{}:
		default:
		}
	})
	defer stop()

	time.Sleep(150 * time.Millisecond)
	os.WriteFile(path, []byte(`{"apps":[]}  `), 0o600)

	select {
	case <-changed:
	case <-time.After(5 * time.Second):
		t.Fatal("配置文件变更未被感知")
	}
}

func TestProcessBelongsUnknownPlatforms(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("仅 Linux 有 /proc")
	}
	// 测试二进制的路径通常含 socket2hook（如 socket2hook.test），belongs 可能为 true，
	// 这里只断言 Linux 上能读到 /proc（known），不断言其归属判定结果。
	exe, _ := os.Executable()
	belongs, known := processBelongsToSocket2hook(os.Getpid(), exe)
	if !known {
		t.Fatal("Linux 上应能读取 /proc（known=true）")
	}
	if !belongs {
		t.Error("按 pidfile 记录的 exe 路径应识别为自家进程（改名场合）")
	}
}
