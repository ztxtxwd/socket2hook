package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLiveStatusRoundtripRedactsHeaders(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sub", "socket2hook.status.json")
	st := liveStatus{
		PID:        os.Getpid(),
		Version:    "dev",
		Mode:       "daemon",
		StartedAt:  time.Now(),
		UpdatedAt:  time.Now(),
		ConfigPath: "/tmp/socket2hook.config.json",
		Apps: []appSnapshot{{
			Name: "客服", AppID: "cli_0123456789abcdef", TargetURL: "http://127.0.0.1:1/hook?token=x",
			Domain: "feishu", State: relayStateConnected, EventsForwarded: 3,
			Headers: map[string]string{"Authorization": "Bearer secrettoken"},
		}},
	}
	if err := writeLiveStatus(path, st); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "secrettoken") {
		t.Errorf("状态文件泄漏了请求头凭据: %s", raw)
	}
	got, err := readLiveStatus(path)
	if err != nil {
		t.Fatal(err)
	}
	if got.PID != st.PID || len(got.Apps) != 1 || got.Apps[0].Headers["Authorization"] != "***" {
		t.Errorf("往返不一致: %+v", got)
	}
	if freshLiveStatus(path, st.PID) == nil {
		t.Error("刚写入的状态应是新鲜的")
	}
	if freshLiveStatus(path, st.PID+1) != nil {
		t.Error("pid 不匹配时不应视为新鲜状态")
	}
	// 过期状态应失效。
	st.UpdatedAt = time.Now().Add(-time.Minute)
	if err := writeLiveStatus(path, st); err != nil {
		t.Fatal(err)
	}
	if freshLiveStatus(path, st.PID) != nil {
		t.Error("过期状态不应视为新鲜")
	}
}

func TestLiveStatusWriterLifecycle(t *testing.T) {
	path := filepath.Join(t.TempDir(), "socket2hook.status.json")
	stop := startLiveStatusWriter(path, "headless", "/tmp/socket2hook.config.json", func() []appSnapshot {
		return []appSnapshot{{Name: "a", AppID: "cli_0123456789abcdef", State: relayStateConnecting}}
	})
	waitFor(t, "状态文件出现", func() bool {
		st, err := readLiveStatus(path)
		return err == nil && st.PID == os.Getpid() && len(st.Apps) == 1 && st.Mode == "headless"
	})
	stop()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("stop 后状态文件应已删除，stat err=%v", err)
	}
}

func TestComputeStatusLiveAndNotRunning(t *testing.T) {
	dir := t.TempDir()
	paths := resolveStatePaths(filepath.Join(dir, "socket2hook.pid"), filepath.Join(dir, "socket2hook.log"), "")
	rep := computeStatus(paths)
	if rep.Running || !strings.Contains(rep.Reason, "未找到 pidfile") {
		t.Fatalf("无 pidfile 应为未运行: %+v", rep)
	}
	// pidfile 指向当前测试进程 + 新鲜状态文件 → 实时报告。
	cfgPath := filepath.Join(dir, "socket2hook.config.json")
	if err := saveManagedApps(cfgPath, []appConfig{testAppConfig("cli_0123456789abcdef", "s", "http://127.0.0.1:1/hook")}, defaultOptions); err != nil {
		t.Fatal(err)
	}
	if err := writePidfile(paths.Pidfile, os.Getpid(), ""); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	err := writeLiveStatus(paths.Statusfile, liveStatus{
		PID: os.Getpid(), Version: "dev", Mode: "daemon", StartedAt: now, UpdatedAt: now, ConfigPath: cfgPath,
		Apps: []appSnapshot{{Name: "cli_0123456789abcdef", AppID: "cli_0123456789abcdef", State: relayStateConnected, EventsForwarded: 7}},
	})
	if err != nil {
		t.Fatal(err)
	}
	rep = computeStatus(paths)
	if !rep.Running || rep.Mode != "daemon" || rep.ConfigPath != cfgPath {
		t.Fatalf("实时报告错误: %+v", rep)
	}
	if len(rep.Apps) != 1 || !rep.Apps[0].Live || rep.Apps[0].StateLabel != "已连接" || rep.Apps[0].EventsForwarded != 7 {
		t.Errorf("实时应用状态错误: %+v", rep.Apps)
	}
	if human := formatStatusHuman(rep); !strings.Contains(human, "运行中 (pid=") || !strings.Contains(human, "已转发 7 次") {
		t.Errorf("人类可读状态错误:\n%s", human)
	}
	// pidfile 有 pid 但进程已死 → 未运行。
	dead := paths
	_ = writePidfile(dead.Pidfile, 999_999_999, "")
	rep = computeStatus(dead)
	if rep.Running || !strings.Contains(rep.Reason, "已不存在") {
		t.Errorf("死 pid 应为未运行: %+v", rep)
	}
}

func TestParsePidfileFlagsJSON(t *testing.T) {
	fl, err := parsePidfileFlags([]string{"--json", "--pidfile=/tmp/x.pid", "--statusfile", "/tmp/x.status.json"}, true)
	if err != nil {
		t.Fatal(err)
	}
	if !fl.JSON || fl.PidfileOpt != "/tmp/x.pid" || fl.StatusfileOpt != "/tmp/x.status.json" {
		t.Errorf("解析错误: %+v", fl)
	}
	if _, err := parsePidfileFlags([]string{"--json"}, false); err == nil {
		t.Error("不允许 --json 时应报错")
	}
	if _, err := parsePidfileFlags([]string{"--pidfile"}, true); err == nil {
		t.Error("缺少取值应报错")
	}
}

func TestLogBufferMirror(t *testing.T) {
	buf := newLogBuffer(10)
	var sb strings.Builder
	buf.setMirror(&sb)
	buf.add("第一行")
	buf.add("第二行")
	if sb.String() != "第一行\n第二行\n" {
		t.Errorf("镜像输出错误: %q", sb.String())
	}
}
