package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func testAppConfig(id, secret, target string) appConfig {
	a, err := validateApp(rawApp{
		AppID: strPtr(id), AppSecret: strPtr(secret), TargetURL: strPtr(target),
	}, 0, defaultOptions)
	if err != nil {
		panic(err)
	}
	return a
}

func TestParseManageFlags(t *testing.T) {
	mf, err := parseManageFlags(
		[]string{"--config", "/tmp/c.json", "--json", "--name=客服", "--header", "A=1", "--header=B=2", "-y", "pos1", "--", "--notflag"},
		[]string{"config", "name", "header"}, []string{"json", "y"})
	if err != nil {
		t.Fatal(err)
	}
	if v, _ := mf.get("config"); v != "/tmp/c.json" {
		t.Errorf("config=%q", v)
	}
	if !mf.getBool("json", "y") {
		t.Error("bool flags 未识别")
	}
	if hs := mf.getAll("header"); len(hs) != 2 || hs[1] != "B=2" {
		t.Errorf("header=%v", hs)
	}
	if len(mf.args) != 2 || mf.args[1] != "--notflag" {
		t.Errorf("args=%v", mf.args)
	}
	if _, err := parseManageFlags([]string{"--bogus"}, nil, nil); err == nil {
		t.Error("未知标志应报错")
	}
	if _, err := parseManageFlags([]string{"--config"}, []string{"config"}, nil); err == nil {
		t.Error("缺少取值应报错")
	}
	if _, err := parseManageFlags([]string{"--json=x"}, nil, []string{"json"}); err == nil {
		t.Error("bool 带取值应报错")
	}
}

func TestFindCLIAppIndexSelectors(t *testing.T) {
	apps := []appConfig{
		testAppConfig("cli_0123456789abcdef", "s", "http://127.0.0.1:1/a"),
		testAppConfig("cli_fedcba9876543210", "s", "http://127.0.0.1:2/b"),
	}
	apps[0].Name = "客服"
	apps[1].Name = "客服" // 同名：按名称选择应报错，按 id 前缀仍可选中
	if idx, err := findCLIAppIndex(apps, "cli_fedcba9876543210"); err != nil || idx != 1 {
		t.Errorf("按 id: idx=%d err=%v", idx, err)
	}
	if idx, err := findCLIAppIndex(apps, "cli_0123"); err != nil || idx != 0 {
		t.Errorf("按唯一前缀: idx=%d err=%v", idx, err)
	}
	if _, err := findCLIAppIndex(apps, "客服"); err == nil || !strings.Contains(err.Error(), "多个应用") {
		t.Errorf("同名按名称应报错，实际: %v", err)
	}
	if _, err := findCLIAppIndex(apps, "cli_9999999999999999"); err == nil || !strings.Contains(err.Error(), "未找到应用") {
		t.Errorf("不存在应报错，实际: %v", err)
	}
	apps[1].Name = "第二个"
	if idx, err := findCLIAppIndex(apps, "第二个"); err != nil || idx != 1 {
		t.Errorf("按唯一名称: idx=%d err=%v", idx, err)
	}
}

func TestAppsAddEditRemoveLifecycle(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "socket2hook.config.json")

	a := testAppConfig("cli_0123456789abcdef", "s3cr3t", "http://127.0.0.1:8080/hook")
	a.Name = "客服机器人"
	a.Headers = map[string]string{"Authorization": "Bearer token1", "X-Old": "1"}
	cfg, err := addCLIAppAt(path, a)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Apps) != 1 {
		t.Fatalf("add 后应有 1 个应用: %+v", cfg.Apps)
	}
	if runtime.GOOS != "windows" {
		if st, err := os.Stat(path); err == nil && st.Mode().Perm() != 0o600 {
			t.Errorf("配置文件应为 0600，实际 %o", st.Mode().Perm())
		}
	}
	if _, err := addCLIAppAt(path, a); err == nil || !strings.Contains(err.Error(), "已存在") {
		t.Errorf("重复 add 应报错，实际: %v", err)
	}

	// 编辑：改地址+超时（密钥不变）、给已有头改值并删一个头。
	newTarget := "http://127.0.0.1:9090/new"
	newTimeout := 3000
	before, after, changed, _, err := editCLIAppAt(path, "客服机器人", appEdit{
		TargetURL:     &newTarget,
		TimeoutMs:     &newTimeout,
		HeadersSet:    map[string]string{"Authorization": "Bearer token2"},
		HeadersRemove: []string{"X-Old"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if after.AppSecret != "s3cr3t" || before.AppSecret != after.AppSecret {
		t.Error("未给新密钥时应保留原密钥")
	}
	if len(changed) == 0 {
		t.Error("应报告变更")
	}
	if after.Headers["Authorization"] != "Bearer token2" || len(after.Headers) != 1 {
		t.Errorf("headers 应用错误: %+v", after.Headers)
	}

	// 编辑：清空名称回默认；再以空操作编辑应无变化。
	empty := ""
	_, after2, _, _, err := editCLIAppAt(path, a.AppID, appEdit{Name: &empty})
	if err != nil {
		t.Fatal(err)
	}
	if after2.Name != after2.AppID {
		t.Errorf("清空名称应回默认 app_id，实际 %q", after2.Name)
	}
	sameTarget := after2.TargetURL
	_, _, changed3, _, err := editCLIAppAt(path, a.AppID, appEdit{TargetURL: &sameTarget})
	if err != nil {
		t.Fatal(err)
	}
	if len(changed3) != 0 {
		t.Errorf("同值编辑应无变化，实际: %v", changed3)
	}

	// 删除最后一个：配置文件保留空列表，托管视图为 0，严格校验则报错。
	removed, cfg2, err := removeCLIAppsAt(path, []string{a.AppID})
	if err != nil {
		t.Fatal(err)
	}
	if len(removed) != 1 || len(cfg2.Apps) != 0 {
		t.Fatalf("remove 结果错误: removed=%v remaining=%d", removed, len(cfg2.Apps))
	}
	mc, err := loadManagedConfigAt(path)
	if err != nil || len(mc.Apps) != 0 || !mc.Exists {
		t.Errorf("删光后托管加载应为空列表: %+v err=%v", mc, err)
	}
	if _, _, err := loadConfigFileMode(path, false); err == nil || !strings.Contains(err.Error(), "至少需要配置一个应用") {
		t.Errorf("严格校验空配置应报错，实际: %v", err)
	}
	// 任一选择器不存在时整体不删除。
	_ = saveManagedApps(path, []appConfig{testAppConfig("cli_0123456789abcdef", "s", "http://127.0.0.1:1/a")}, defaultOptions)
	if _, _, err := removeCLIAppsAt(path, []string{"cli_0123456789abcdef", "cli_0000000000000000"}); err == nil {
		t.Error("含不存在选择器时应整体报错")
	}
	mc2, _ := loadManagedConfigAt(path)
	if len(mc2.Apps) != 1 {
		t.Errorf("报错时不应删除任何应用，实际剩余 %d", len(mc2.Apps))
	}
}

func TestAppViewNeverLeaksSecretOrHeaderValues(t *testing.T) {
	a := testAppConfig("cli_0123456789abcdef", "s3cr3t-value", "http://127.0.0.1:8080/hook?token=abc123")
	a.Headers = map[string]string{"Authorization": "Bearer secrettoken"}
	view := viewFromApp(a, nil)
	data, err := json.Marshal(view)
	if err != nil {
		t.Fatal(err)
	}
	for _, leak := range []string{"s3cr3t-value", "Bearer secrettoken", "abc123"} {
		if strings.Contains(string(data), leak) {
			t.Errorf("CLI 视图泄漏了 %q: %s", leak, data)
		}
	}
	if !strings.Contains(string(data), `"***"`) {
		t.Errorf("请求头值应打码: %s", data)
	}
}

func TestCLISetDisabledAndEditPreserves(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "socket2hook.config.json")
	a := testAppConfig("cli_0123456789abcdef", "s", "http://127.0.0.1:1/a")
	a.Name = "客服"
	b := testAppConfig("cli_fedcba9876543210", "s", "http://127.0.0.1:2/b")
	if _, err := addCLIAppAt(path, a); err != nil {
		t.Fatal(err)
	}
	if _, err := addCLIAppAt(path, b); err != nil {
		t.Fatal(err)
	}

	changed, cfg, err := setCLIAppsDisabledAt(path, []string{"客服"}, false, true)
	if err != nil || len(changed) != 1 || !changed[0].Disabled || changed[0].AppID != a.AppID {
		t.Fatalf("单应用断开失败: changed=%+v cfg=%+v err=%v", changed, cfg, err)
	}
	if changed, _, err = setCLIAppsDisabledAt(path, []string{a.AppID}, false, true); err != nil || len(changed) != 0 {
		t.Fatalf("重复断开应无变化: %+v err=%v", changed, err)
	}
	// 编辑其他字段不应清除已断开状态。
	newTarget := "http://127.0.0.1:9/new"
	_, after, _, _, err := editCLIAppAt(path, a.AppID, appEdit{TargetURL: &newTarget})
	if err != nil || !after.Disabled {
		t.Fatalf("edit 应保留 disabled 状态: after=%+v err=%v", after, err)
	}
	// --all 断开：只变更尚未断开的应用。
	changed, _, err = setCLIAppsDisabledAt(path, nil, true, true)
	if err != nil || len(changed) != 1 || changed[0].AppID != b.AppID {
		t.Fatalf("--all 断开应只变更 b: %+v err=%v", changed, err)
	}
	mc, err := loadManagedConfigAt(path)
	if err != nil || len(mc.Apps) != 2 || !mc.Apps[0].Disabled || !mc.Apps[1].Disabled {
		t.Fatalf("磁盘配置应全部标记 disabled: %+v err=%v", mc.Apps, err)
	}
	// 含无效选择器时整体报错且不改动配置。
	if changed, _, err = setCLIAppsDisabledAt(path, []string{a.AppID, "cli_9999999999999999"}, false, false); err == nil || len(changed) != 0 {
		t.Fatalf("含无效选择器应报错且不修改: changed=%+v err=%v", changed, err)
	}
	mc2, _ := loadManagedConfigAt(path)
	if !mc2.Apps[0].Disabled || !mc2.Apps[1].Disabled {
		t.Errorf("报错后配置不应被修改: %+v", mc2.Apps)
	}
	// --all 恢复。
	changed, _, err = setCLIAppsDisabledAt(path, nil, true, false)
	if err != nil || len(changed) != 2 {
		t.Fatalf("--all 恢复失败: %+v err=%v", changed, err)
	}
	if _, _, err = setCLIAppsDisabledAt(path, []string{a.AppID}, true, false); err == nil {
		t.Error("--all 与选择器同时指定应报错")
	}
	if _, _, err = setCLIAppsDisabledAt(path, nil, false, true); err == nil {
		t.Error("缺少选择器应报错")
	}
	// 未运行实例时，断开应用的视图也应显示已断开。
	view := viewFromApp(mc2.Apps[0], nil)
	if view.State != relayStateDisconnected || view.StateLabel != "已断开" || !view.Disabled {
		t.Errorf("未运行实例的断开应用视图错误: %+v", view)
	}
}

func TestSyncFromFileEmptyAppsDisconnectsAll(t *testing.T) {
	m, created := newFakeManager(nil)
	a := testAppConfig("cli_0123456789abcdef", "s", "http://127.0.0.1:1/a")
	m.Sync([]appConfig{a})
	path := filepath.Join(t.TempDir(), "socket2hook.config.json")
	if err := os.WriteFile(path, []byte(`{"apps":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := m.SyncFromFile(path); err != nil {
		t.Fatalf("空 apps 同步不应报错: %v", err)
	}
	if len(m.Apps()) != 0 {
		t.Errorf("同步空配置后应断开全部应用，实际 %d", len(m.Apps()))
	}
	if len(*created) != 1 || !(*created)[0].closed {
		t.Errorf("原连接应已关闭: %+v", *created)
	}
}

func TestPromptInitAppAndSecretStdin(t *testing.T) {
	app1, err := promptInitApp(strings.NewReader("cli_0123456789abcdef\ns3cr3t\nhttp://127.0.0.1:8080/hook\n客服机器人\nlark\n"), &strings.Builder{})
	if err != nil {
		t.Fatal(err)
	}
	if app1.Name != "客服机器人" || app1.Domain != "lark" || app1.AppSecret != "s3cr3t" {
		t.Errorf("交互构建结果错误: %+v", app1)
	}
	if _, err := promptInitApp(strings.NewReader(""), &strings.Builder{}); err == nil {
		t.Error("EOF 无输入应报错取消")
	}
	secret, err := readSecretFromStdin(strings.NewReader("  my-secret \n后面的行应被忽略\n"))
	if err != nil || secret != "my-secret" {
		t.Errorf("stdin 密钥读取: %q err=%v", secret, err)
	}
	if _, err := readSecretFromStdin(strings.NewReader("\n")); err == nil {
		t.Error("空密钥应报错")
	}
}

func TestHotReloadNoteAndRestartGuards(t *testing.T) {
	info := instanceInfo{Running: true, PID: 4242, Live: &liveStatus{PID: 4242, Mode: "daemon", ConfigPath: "/tmp/a/socket2hook.config.json"}}
	if note := hotReloadNote(info, "/tmp/a/socket2hook.config.json"); !strings.Contains(note, "热重载") || strings.Contains(note, "警告") {
		t.Errorf("同路径应提示热重载: %s", note)
	}
	if note := hotReloadNote(info, "/tmp/b/other.json"); !strings.Contains(note, "警告") {
		t.Errorf("不同路径应警告: %s", note)
	}
	notRunning := instanceInfo{}
	if note := hotReloadNote(notRunning, "/tmp/a/x.json"); !strings.Contains(note, "未在运行") {
		t.Errorf("未运行应提示下次生效: %s", note)
	}
	paths := resolveStatePaths(filepath.Join(t.TempDir(), "socket2hook.pid"), "", "")
	if err := restartCLIAppLive(paths, "/tmp/a/socket2hook.config.json", "cli_0123456789abcdef", time.Second, nil); err == nil || !strings.Contains(err.Error(), "未在运行") {
		t.Errorf("未运行时 restart 应报错，实际: %v", err)
	}
}

func TestResolveManageAndInitConfigPaths(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("UserHomeDir 在 Windows 取决于 USERPROFILE，本用例按 POSIX HOME 语义")
	}
	home := t.TempDir()
	work := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("SOCKET2HOOK_CONFIG", "")
	t.Chdir(work)

	// 无任何配置文件：CLI 管理默认落家目录，config init 新建时默认落当前目录。
	if p := resolveManageConfig(""); p != filepath.Join(home, ".socket2hook", "socket2hook.config.json") {
		t.Errorf("管理默认路径错误: %s", p)
	}
	if p := initConfigPath(""); p != filepath.Join(work, "socket2hook.config.json") {
		t.Errorf("init 默认路径错误: %s", p)
	}
	// 当前目录存在配置时两者都收敛到它。
	if err := os.WriteFile(filepath.Join(work, "socket2hook.config.json"), []byte(`{"apps":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if p := resolveManageConfig(""); p != filepath.Join(work, "socket2hook.config.json") {
		t.Errorf("已有当前目录配置时应优先它: %s", p)
	}
	// 显式路径优先。
	if p := resolveManageConfig("/tmp/explicit.json"); p != "/tmp/explicit.json" {
		t.Errorf("显式路径应优先: %s", p)
	}
}
