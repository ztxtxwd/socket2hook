package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

const validAppJSON = `{"app_id":"cli_0123456789abcdef","app_secret":"s3cr3t","target_url":"http://127.0.0.1:8080/hook"}`

func TestNormalizeConfigShapes(t *testing.T) {
	cases := map[string]string{
		"apps object": `{"apps":[` + validAppJSON + `]}`,
		"array":       `[` + validAppJSON + `]`,
		"single":      validAppJSON,
	}
	for name, doc := range cases {
		apps, opts, err := normalizeConfigJSON([]byte(doc))
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if len(apps) != 1 || apps[0].AppID != "cli_0123456789abcdef" {
			t.Errorf("%s: apps=%+v", name, apps)
		}
		if apps[0].Name != apps[0].AppID || apps[0].Domain != "feishu" {
			t.Errorf("%s: 默认 name/domain 错误: %+v", name, apps[0])
		}
		if opts.TimeoutMs != defaultOptions.TimeoutMs || opts.Retries != defaultOptions.Retries {
			t.Errorf("%s: 默认 options 错误: %+v", name, opts)
		}
	}
}

func TestNormalizeConfigGlobalOptions(t *testing.T) {
	doc := `{"apps":[` + validAppJSON + `],"timeout_ms":3000,"retries":0,"verbose":true}`
	apps, opts, err := normalizeConfigJSON([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	if opts.TimeoutMs != 3000 || opts.Retries != 0 || !opts.Verbose {
		t.Errorf("全局选项未生效: %+v", opts)
	}
	if apps[0].TimeoutMs != 3000 || apps[0].Retries != 0 {
		t.Errorf("应用级选项未继承全局: %+v", apps[0])
	}
}

func TestNormalizeConfigErrors(t *testing.T) {
	cases := []struct {
		name string
		doc  string
		want string
	}{
		{"missing secret", `{"apps":[{"app_id":"cli_0123456789abcdef","target_url":"http://127.0.0.1:1/x"}]}`, "缺少必填字段 app_secret"},
		{"missing all", `{"apps":[{}]}`, "缺少必填字段 app_id, app_secret, target_url"},
		{"bad app id", `{"apps":[{"app_id":"cli_xyz","app_secret":"s","target_url":"http://127.0.0.1:1/x"}]}`, "app_id 格式不正确"},
		{"bad url", `{"apps":[{"app_id":"cli_0123456789abcdef","app_secret":"s","target_url":"not a url"}]}`, "target_url 不是合法 URL"},
		{"ftp url", `{"apps":[{"app_id":"cli_0123456789abcdef","app_secret":"s","target_url":"ftp://example.com/x"}]}`, "仅支持 http/https"},
		{"empty apps", `{"apps":[]}`, "至少需要配置一个应用"},
		{"duplicate", `{"apps":[` + validAppJSON + `,` + validAppJSON + `]}`, "被重复配置"},
		{"bad domain", `{"apps":[{"app_id":"cli_0123456789abcdef","app_secret":"s","target_url":"http://127.0.0.1:1/x","domain":"eu"}]}`, "仅支持 feishu 或 lark"},
		{"bad retries", `{"apps":[{"app_id":"cli_0123456789abcdef","app_secret":"s","target_url":"http://127.0.0.1:1/x","retries":99}]}`, "retries 应为"},
		{"not json", `{oops`, "不是合法 JSON"},
		{"top scalar", `42`, "顶层应为对象或数组"},
	}
	for _, tc := range cases {
		_, _, err := normalizeConfigJSON([]byte(tc.doc))
		if err == nil {
			t.Errorf("%s: 期望错误，未得到", tc.name)
			continue
		}
		if !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: 错误 %q 不包含 %q", tc.name, err.Error(), tc.want)
		}
		// 错误信息不得泄漏 secret
		if strings.Contains(err.Error(), "s3cr3t") {
			t.Errorf("%s: 错误信息泄漏了 app_secret", tc.name)
		}
	}
}

func TestLoadAndWriteConfigFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "socket2hook.config.json")
	apps, _, err := normalizeConfigJSON([]byte(`{"apps":[` + validAppJSON + `]}`))
	if err != nil {
		t.Fatal(err)
	}
	apps[0].Name = "客服机器人"
	apps[0].TimeoutMs = 4321
	if err := writeConfigFile(path, apps, defaultOptions); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		if st, err := os.Stat(path); err != nil {
			t.Fatal(err)
		} else if st.Mode().Perm() != 0o600 {
			t.Errorf("配置文件权限应为 0600，实际 %o（Windows 无 POSIX 权限位）", st.Mode().Perm())
		}
	}
	loaded, _, err := loadConfigFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded) != 1 || loaded[0].canonical() != apps[0].canonical() {
		t.Errorf("写回后不一致:\n got %+v\nwant %+v", loaded, apps[0])
	}

	bad := filepath.Join(dir, "bad.json")
	os.WriteFile(bad, []byte("{oops"), 0o600)
	if _, _, err := loadConfigFile(bad); err == nil || !strings.Contains(err.Error(), bad) {
		t.Errorf("坏文件错误应带路径，实际: %v", err)
	}
	if _, _, err := loadConfigFile(filepath.Join(dir, "missing.json")); err == nil {
		t.Error("不存在的文件应报错")
	}
}

func TestDisabledFieldParseAndPersist(t *testing.T) {
	doc := `[{"app_id":"cli_0123456789abcdef","app_secret":"s3cr3t","target_url":"http://127.0.0.1:8080/hook","disabled":true}]`
	apps, _, err := normalizeConfigJSON([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	if !apps[0].Disabled {
		t.Errorf("disabled=true 未解析: %+v", apps[0])
	}
	path := filepath.Join(t.TempDir(), "cfg.json")
	if err := writeConfigFile(path, apps, defaultOptions); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"disabled": true`) {
		t.Errorf("落盘应包含 disabled: true: %s", data)
	}
	loaded, _, err := loadConfigFile(path)
	if err != nil || !loaded[0].Disabled || loaded[0].canonical() != apps[0].canonical() {
		t.Errorf("disabled 写回后不一致: %+v err=%v", loaded, err)
	}
	// 默认 false 不写入配置。
	apps[0].Disabled = false
	if err := writeConfigFile(path, apps, defaultOptions); err != nil {
		t.Fatal(err)
	}
	data, _ = os.ReadFile(path)
	if strings.Contains(string(data), `"disabled"`) {
		t.Errorf("disabled=false 不应落盘: %s", data)
	}
}

func TestAppsFromFlagSequence(t *testing.T) {
	seq := []flagKV{
		{Key: "app-id", Value: "cli_0123456789abcdef"},
		{Key: "app-secret", Value: "s1"},
		{Key: "target-url", Value: "http://127.0.0.1:1/a"},
		{Key: "app-id", Value: "cli_fedcba9876543210"},
		{Key: "app-secret", Value: "s2"},
		{Key: "target-url", Value: "http://127.0.0.1:2/b"},
		{Key: "name", Value: "第二个"},
	}
	apps, err := appsFromFlagSequence(seq, defaultOptions)
	if err != nil {
		t.Fatal(err)
	}
	if len(apps) != 2 || apps[1].Name != "第二个" {
		t.Errorf("分组结果错误: %+v", apps)
	}

	if _, err := appsFromFlagSequence([]flagKV{{Key: "app-secret", Value: "x"}}, defaultOptions); err == nil {
		t.Error("--app-secret 在 --app-id 之前应报错")
	}
	if _, err := appsFromFlagSequence([]flagKV{
		{Key: "app-id", Value: "cli_0123456789abcdef"},
		{Key: "app-secret", Value: "x"},
	}, defaultOptions); err == nil || !strings.Contains(err.Error(), "target_url") {
		t.Errorf("缺 target 应报错并点名，实际: %v", err)
	}
}

func TestAppFromEnv(t *testing.T) {
	get := func(m map[string]string) func(string) string {
		return func(k string) string { return m[k] }
	}
	if app, err := appFromEnv(get(map[string]string{})); app != nil || err != nil {
		t.Errorf("全未设置应返回 (nil,nil)，实际 %v %v", app, err)
	}
	if _, err := appFromEnv(get(map[string]string{"FEISHU_APP_ID": "cli_0123456789abcdef"})); err == nil ||
		!strings.Contains(err.Error(), "FEISHU_APP_SECRET") {
		t.Errorf("部分设置应报错列出缺失项，实际: %v", err)
	}
	app, err := appFromEnv(get(map[string]string{
		"FEISHU_APP_ID": "cli_0123456789abcdef", "FEISHU_APP_SECRET": "s", "FEISHU_TARGET_URL": "http://127.0.0.1:1/x",
	}))
	if err != nil || app == nil || app.AppID != "cli_0123456789abcdef" {
		t.Errorf("完整环境变量解析失败: %v %+v", err, app)
	}
}

func TestResolveStartConfigEnvAndMissing(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("HOME", t.TempDir()) // 屏蔽真实 ~/.socket2hook 配置对“无配置”断言的影响
	t.Setenv("FEISHU_APP_ID", "")
	t.Setenv("FEISHU_APP_SECRET", "")
	t.Setenv("FEISHU_TARGET_URL", "")
	t.Setenv("SOCKET2HOOK_CONFIG", "")
	if _, _, _, err := resolveStartConfig(startArgs{}); err == nil || !strings.Contains(err.Error(), "未找到配置") {
		t.Errorf("无配置应报错，实际: %v", err)
	}

	t.Setenv("FEISHU_APP_ID", "cli_0123456789abcdef")
	t.Setenv("FEISHU_APP_SECRET", "envsecret")
	if _, _, _, err := resolveStartConfig(startArgs{}); err == nil || !strings.Contains(err.Error(), "缺少") {
		t.Errorf("部分环境变量应报错，实际: %v", err)
	}

	t.Setenv("FEISHU_TARGET_URL", "http://127.0.0.1:3/hook")
	apps, _, cfgPath, err := resolveStartConfig(startArgs{})
	if err != nil || len(apps) != 1 || cfgPath != "" {
		t.Errorf("环境变量单应用解析失败: %v %+v cfg=%q", err, apps, cfgPath)
	}

	if _, _, _, err := resolveStartConfig(startArgs{
		ConfigPath: strPtr("x.json"),
		AppSeq:     []flagKV{{Key: "app-id", Value: "cli_0123456789abcdef"}},
	}); err == nil || !strings.Contains(err.Error(), "不能同时使用") {
		t.Errorf("--config 与三标志并用应报错，实际: %v", err)
	}
}

func strPtr(s string) *string { return &s }
