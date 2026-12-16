package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// 守护进程生命周期集成测试：构建真实二进制，
// 用本地伪造的发现端点服务让子进程保持重连中（可确定性存活），
// 验证 start --daemon → status → 编辑配置热重载 → stop 的完整链路。
func TestDaemonLifecycle(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("守护进程模式仅 Unix（Windows 用 GUI 或前台模式常驻）")
	}
	if testing.Short() {
		t.Skip("short 模式跳过")
	}
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("无 go 工具链")
	}

	tmp := t.TempDir()
	bin := filepath.Join(tmp, "relay-daemon")
	build := exec.Command(goBin, "build", "-o", bin, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("构建失败: %v\n%s", err, out)
	}

	discovery := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// internal_error：可重试，子进程会持续重连而保持存活
		_, _ = w.Write([]byte(`{"code":1000040343,"msg":"internal error"}`))
	}))
	defer discovery.Close()

	configPath := filepath.Join(tmp, "socket2hook.config.json")
	writeCfg := func(second bool) {
		apps := `{"app_id":"cli_0123456789abcdef","app_secret":"testsecret","target_url":"http://127.0.0.1:9/hook"}`
		if second {
			apps += `,{"app_id":"cli_fedcba9876543210","app_secret":"testsecret2","target_url":"http://127.0.0.1:10/hook"}`
		}
		content := `{"apps":[` + apps + `]}`
		if err := os.WriteFile(configPath, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeCfg(false)

	pidfile := filepath.Join(tmp, "state", "socket2hook.pid")
	logfile := filepath.Join(tmp, "state", "socket2hook.log")

	run := func(args ...string) (string, int) {
		cmd := exec.Command(bin, args...)
		cmd.Env = append(os.Environ(), "SOCKET2HOOK_FEISHU_ENDPOINT="+discovery.URL)
		out, err := cmd.CombinedOutput()
		code := 0
		if err != nil {
			if ee, ok := err.(*exec.ExitError); ok {
				code = ee.ExitCode()
			} else {
				t.Fatalf("执行 %v 失败: %v\n%s", args, err, out)
			}
		}
		return string(out), code
	}

	out, code := run("start", "--daemon", "--config", configPath, "--pidfile", pidfile, "--logfile", logfile)
	if code != 0 || !strings.Contains(out, "已在后台启动") {
		t.Fatalf("daemon 启动失败 code=%d out=%s", code, out)
	}
	// 无论测试如何收尾都要停掉子进程
	defer func() { _, _ = run("stop", "--pidfile", pidfile, "--logfile", logfile) }()

	waitForTimeout(t, "status 显示运行中", 15*time.Second, func() bool {
		o, c := run("status", "--pidfile", pidfile, "--logfile", logfile)
		return c == 0 && strings.Contains(o, "运行中")
	})

	// 热重载：编辑配置文件新增第二个应用，日志应出现同步记录且进程不重启（pid 不变）
	pidBefore, _, _ := readPidfile(pidfile)
	writeCfg(true)
	waitForTimeout(t, "日志出现新增应用同步记录", 15*time.Second, func() bool {
		data, err := os.ReadFile(logfile)
		// 必须等到第二个应用真正同步完成：启动日志里已有第一个应用的“新增”，
		// 只匹配“新增”会提前放行，导致随后的 apps restart 与本次热重载竞争。
		return err == nil && strings.Contains(string(data), "新增 cli_fedcba9876543210")
	})
	pidAfter, _, _ := readPidfile(pidfile)
	if pidBefore != pidAfter {
		t.Errorf("热重载不应重启进程: pid %d -> %d", pidBefore, pidAfter)
	}

	// 终端 CLI（不管有没有界面都可用）：list 不泄漏密钥、status --json 实时状态。
	out, code = run("apps", "list", "--config", configPath, "--pidfile", pidfile, "--logfile", logfile)
	if code != 0 || !strings.Contains(out, "cli_fedcba9876543210") {
		t.Fatalf("apps list 失败 code=%d out=%s", code, out)
	}
	if strings.Contains(out, "testsecret") || strings.Contains(out, "testsecret2") {
		t.Fatalf("apps list 泄漏了 app_secret: %s", out)
	}
	out, code = run("status", "--json", "--pidfile", pidfile, "--logfile", logfile)
	if code != 0 || !strings.Contains(out, `"running": true`) || !strings.Contains(out, "cli_0123456789abcdef") {
		t.Fatalf("status --json 失败 code=%d out=%s", code, out)
	}

	// apps restart：经配置文件切换重启单个应用连接，进程 pid 不变。
	out, code = run("apps", "restart", "cli_0123456789abcdef", "--config", configPath, "--pidfile", pidfile, "--logfile", logfile)
	if code != 0 {
		t.Fatalf("apps restart 失败 code=%d out=%s", code, out)
	}
	// 热重载经 1s 轮询+防抖触发，日志断言给足时间避免负载下误报超时。
	{
		deadline := time.Now().Add(15 * time.Second)
		var last string
		ok := false
		for time.Now().Before(deadline) {
			if data, err := os.ReadFile(logfile); err == nil {
				last = string(data)
				if strings.Contains(last, "移除 cli_0123456789abcdef") && strings.Contains(last, "新增 cli_0123456789abcdef") {
					ok = true
					break
				}
			}
			time.Sleep(50 * time.Millisecond)
		}
		if !ok {
			lines := strings.Split(strings.TrimRight(last, "\n"), "\n")
			if len(lines) > 40 {
				lines = lines[len(lines)-40:]
			}
			t.Fatalf("日志出现单应用重启的移除/新增记录: 超时\n--- 日志末尾 ---\n%s", strings.Join(lines, "\n"))
		}
	}
	if pidNow, _, _ := readPidfile(pidfile); pidNow != pidAfter {
		t.Errorf("apps restart 不应重启进程: pid %d -> %d", pidAfter, pidNow)
	}

	// apps disconnect / connect：经配置文件热重载断开与恢复连接，进程 pid 不变。
	out, code = run("apps", "disconnect", "cli_0123456789abcdef", "--config", configPath, "--pidfile", pidfile, "--logfile", logfile)
	if code != 0 {
		t.Fatalf("apps disconnect 失败 code=%d out=%s", code, out)
	}
	waitForTimeout(t, "日志出现断开记录", 15*time.Second, func() bool {
		data, err := os.ReadFile(logfile)
		return err == nil && strings.Contains(string(data), "断开 cli_0123456789abcdef")
	})
	waitForTimeout(t, "status --json 显示已断开", 15*time.Second, func() bool {
		o, c := run("status", "--json", "--pidfile", pidfile, "--logfile", logfile)
		return c == 0 && strings.Contains(o, `"state": "disconnected"`)
	})
	out, code = run("apps", "connect", "cli_0123456789abcdef", "--config", configPath, "--pidfile", pidfile, "--logfile", logfile)
	if code != 0 {
		t.Fatalf("apps connect 失败 code=%d out=%s", code, out)
	}
	waitForTimeout(t, "日志出现连接记录", 15*time.Second, func() bool {
		data, err := os.ReadFile(logfile)
		return err == nil && strings.Contains(string(data), "连接 cli_0123456789abcdef")
	})
	if pidNow, _, _ := readPidfile(pidfile); pidNow != pidAfter {
		t.Errorf("断开/连接不应重启进程: pid %d -> %d", pidAfter, pidNow)
	}

	// apps remove：删除第二个应用后经热重载断开，进程不退出。
	out, code = run("apps", "remove", "cli_fedcba9876543210", "--yes", "--config", configPath, "--pidfile", pidfile, "--logfile", logfile)
	if code != 0 {
		t.Fatalf("apps remove 失败 code=%d out=%s", code, out)
	}
	waitForTimeout(t, "日志出现移除记录", 15*time.Second, func() bool {
		data, err := os.ReadFile(logfile)
		return err == nil && strings.Contains(string(data), "移除 cli_fedcba9876543210")
	})

	out, code = run("stop", "--pidfile", pidfile, "--logfile", logfile)
	if code != 0 {
		t.Fatalf("stop 失败 code=%d out=%s", code, out)
	}
	waitForTimeout(t, "status 显示未运行", 15*time.Second, func() bool {
		_, c := run("status", "--pidfile", pidfile, "--logfile", logfile)
		return c == 1
	})
	if pidAlive(pidAfter) {
		t.Errorf("stop 后进程 %d 仍存活", pidAfter)
	}
}

// 回归测试：`start --daemon` 不带任何其他参数时，守护子进程也必须进入无界面模式。
// 曾经子进程的 argv 被过滤为空，裸执行落到桌面客户端入口，在无显示环境下启动失败。
func TestDaemonStartWithoutExtraFlags(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("守护进程模式仅 Unix（Windows 用 GUI 或前台模式常驻）")
	}
	if testing.Short() {
		t.Skip("short 模式跳过")
	}
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("无 go 工具链")
	}

	tmp := t.TempDir()
	bin := filepath.Join(tmp, "relay-daemon")
	build := exec.Command(goBin, "build", "-o", bin, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("构建失败: %v\n%s", err, out)
	}

	discovery := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// internal_error：可重试，子进程保持重连中而存活。
		_, _ = w.Write([]byte(`{"code":1000040343,"msg":"internal error"}`))
	}))
	defer discovery.Close()

	configPath := filepath.Join(tmp, "socket2hook.config.json")
	content := `{"apps":[{"app_id":"cli_0123456789abcdef","app_secret":"testsecret","target_url":"http://127.0.0.1:9/hook"}]}`
	if err := os.WriteFile(configPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	// 配置走当前目录（cmd.Dir=tmp），状态文件用环境变量指到临时目录。
	env := append(os.Environ(),
		"SOCKET2HOOK_FEISHU_ENDPOINT="+discovery.URL,
		"SOCKET2HOOK_STATE_DIR="+filepath.Join(tmp, "state"),
	)
	run := func(args ...string) (string, int) {
		cmd := exec.Command(bin, args...)
		cmd.Dir = tmp
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		code := 0
		if err != nil {
			if ee, ok := err.(*exec.ExitError); ok {
				code = ee.ExitCode()
			} else {
				t.Fatalf("执行 %v 失败: %v\n%s", args, err, out)
			}
		}
		return string(out), code
	}

	// 关键点：除 --daemon 外不传任何参数。
	out, code := run("start", "--daemon")
	if code != 0 || !strings.Contains(out, "已在后台启动") {
		t.Fatalf("daemon 启动失败 code=%d out=%s", code, out)
	}
	defer func() { _, _ = run("stop") }()

	waitForTimeout(t, "status 显示运行中", 15*time.Second, func() bool {
		o, c := run("status")
		return c == 0 && strings.Contains(o, "运行中")
	})

	out, code = run("stop")
	if code != 0 {
		t.Fatalf("stop 失败 code=%d out=%s", code, out)
	}
	waitForTimeout(t, "status 显示未运行", 15*time.Second, func() bool {
		_, c := run("status")
		return c == 1
	})
}
