//go:build !cli

package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"
)

func newTestGUI(t *testing.T, m *relayManager) *guiApp {
	t.Helper()
	buf := newLogBuffer(100)
	ev := newEventBuffer(50)
	// 用调用方给的 manager 时以其 rootLog 为准
	_ = buf
	_ = ev
	g := &guiApp{
		manager:   m,
		rootLog:   m.rootLog,
		logBuf:    m.logBuf,
		events:    m.events,
		opts:      defaultOptions,
		storePath: filepath.Join(t.TempDir(), "socket2hook.config.json"),
	}
	m.SetStore(g.storePath, g.opts)
	g.appsSig = ui.NewSignalFunc([]appSnapshot{}, nil)
	g.selectedID = ui.NewSignal("")
	g.editing = ui.NewSignal[*appDraft](nil)
	g.refresh()
	return g
}

func TestGUIEmptyStateAndAddDialogValidation(t *testing.T) {
	m, _ := newFakeManager(nil)
	g := newTestGUI(t, m)

	tt := ui.NewTester(g.view, 1040, 700)
	if !tt.HasText("socket2hook") {
		t.Fatalf("界面应有标题，文本: %q", tt.Texts())
	}
	if !tt.HasText("还没有应用") {
		t.Fatalf("空状态提示缺失，文本: %q", tt.Texts())
	}

	if err := tt.Click("＋ 添加应用"); err != nil {
		t.Fatal(err)
	}
	// 直接点保存：缺少必填字段应留在对话框并展示错误
	if err := tt.Click("保存"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	foundErr := false
	for _, txt := range tt.Texts() {
		if strings.Contains(txt, "缺少必填字段") {
			foundErr = true
		}
	}
	if !foundErr {
		t.Fatalf("校验错误未展示，文本: %q", tt.Texts())
	}
	if len(m.Apps()) != 0 {
		t.Fatalf("校验失败不应新增应用，实际 %d", len(m.Apps()))
	}
}

func TestGUIDisconnectAndConnect(t *testing.T) {
	m, created := newFakeManager(nil)
	a := app("cli_0123456789abcdef", "http://127.0.0.1:1/a")
	a.Name = "客服机器人"
	m.Sync([]appConfig{a})
	g := newTestGUI(t, m)

	tt := ui.NewTester(g.view, 1040, 700)
	if err := tt.Click("客服机器人"); err != nil {
		t.Fatalf("选中应用失败: %v（文本: %q）", err, tt.Texts())
	}
	tt.Frame()
	if !tt.HasText("断开连接") {
		t.Fatalf("应显示断开连接按钮，文本: %q", tt.Texts())
	}
	if err := tt.Click("断开连接"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if apps := m.Apps(); len(apps) != 1 || !apps[0].Disabled {
		t.Fatalf("点击断开连接后应用应标记 disabled: %+v", apps)
	}
	if len(*created) != 1 || !(*created)[0].closed {
		t.Fatalf("点击断开连接后连接应关闭: created=%d", len(*created))
	}
	if !tt.HasText("已断开") {
		t.Errorf("界面应显示已断开，文本: %q", tt.Texts())
	}
	if err := tt.Click("连接"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if apps := m.Apps(); len(apps) != 1 || apps[0].Disabled {
		t.Fatalf("点击连接后应清除 disabled: %+v", apps)
	}
	if len(*created) != 2 || !(*created)[1].started {
		t.Fatalf("点击连接后应启动新连接: created=%d", len(*created))
	}
	if !tt.HasText("已连接") {
		t.Errorf("界面应显示已连接，文本: %q", tt.Texts())
	}
}

func TestGUIAddAppFlow(t *testing.T) {
	m, created := newFakeManager(nil)
	g := newTestGUI(t, m)

	tt := ui.NewTester(g.view, 1040, 700)
	if err := tt.Click("＋ 添加应用"); err != nil {
		t.Fatal(err)
	}
	if err := tt.Click("App ID"); err != nil {
		t.Fatal(err)
	}
	tt.Type("cli_0123456789abcdef")
	if err := tt.Click("App Secret"); err != nil {
		t.Fatal(err)
	}
	tt.Type("secret123")
	if err := tt.Click("目标 Webhook URL"); err != nil {
		t.Fatal(err)
	}
	tt.Type("http://127.0.0.1:8080/feishu/webhook")
	if err := tt.Click("保存"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()

	apps := m.Apps()
	if len(apps) != 1 {
		t.Fatalf("保存后应有 1 个应用，实际 %d（文本 %q）", len(apps), tt.Texts())
	}
	if apps[0].AppID != "cli_0123456789abcdef" || apps[0].AppSecret != "secret123" {
		t.Errorf("应用内容错误: %+v", apps[0])
	}
	if len(*created) != 1 || !(*created)[0].started {
		t.Errorf("保存后应拉起连接，实际 created=%d", len(*created))
	}
	if !tt.HasText("cli_0123456789abcdef") {
		t.Errorf("列表应显示新应用，文本: %q", tt.Texts())
	}
}
