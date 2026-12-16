package main

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type fakeRelay struct {
	app     appConfig
	started bool
	closed  bool
	stats   relayStats
	onFatal func(string, error)
}

func (f *fakeRelay) Start() {
	f.started = true
	if f.stats.State == "" {
		f.stats.State = relayStateConnected
	}
}
func (f *fakeRelay) Close() { f.closed = true }
func (f *fakeRelay) Stats() relayStats {
	if f.stats.State == "" {
		return relayStats{State: relayStateStopped}
	}
	return f.stats
}
func (f *fakeRelay) fail(err error) {
	f.stats.State = relayStateFailed
	f.stats.Fatal = true
	f.stats.LastError = err.Error()
	if f.onFatal != nil {
		f.onFatal(f.app.AppID, err)
	}
}

func newFakeManager(onAllFailed func()) (*relayManager, *[]*fakeRelay) {
	buf := newLogBuffer(100)
	ev := newEventBuffer(50)
	root := newLogger("socket2hook", false, buf)
	m := newRelayManager(root, buf, ev, false, onAllFailed)
	created := []*fakeRelay{}
	m.factory = func(app appConfig, log *logger, evb *eventBuffer, v bool, client *http.Client, onFatal func(string, error)) relayHandle {
		fr := &fakeRelay{app: app, onFatal: onFatal}
		created = append(created, fr)
		return fr
	}
	return m, &created
}

func app(id, target string) appConfig {
	return appConfig{
		AppID: id, AppSecret: "s", TargetURL: target, Name: id, Domain: "feishu",
		TimeoutMs: defaultOptions.TimeoutMs, Retries: defaultOptions.Retries, RetryDelayMs: defaultOptions.RetryDelayMs,
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	waitForTimeout(t, what, 3*time.Second, cond)
}

func waitForTimeout(t *testing.T, what string, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("超时等待: %s", what)
}

func TestManagerSyncAddKeepUpdateRemove(t *testing.T) {
	m, created := newFakeManager(nil)
	a := app("cli_000000000000000a", "http://127.0.0.1:1/a")
	b := app("cli_000000000000000b", "http://127.0.0.1:2/b")

	s := m.Sync([]appConfig{a, b})
	if len(s.Added) != 2 || !(*created)[0].started || !(*created)[1].started {
		t.Fatalf("首次同步应新增 2 个: %+v created=%d", s, len(*created))
	}

	s = m.Sync([]appConfig{a, b})
	if len(s.Kept) != 2 || len(*created) != 2 {
		t.Fatalf("未变化应保持: %+v created=%d", s, len(*created))
	}

	b2 := b
	b2.TargetURL = "http://127.0.0.1:3/b-changed"
	s = m.Sync([]appConfig{a, b2})
	if len(s.Restarted) != 1 || len(*created) != 3 {
		t.Fatalf("配置变化应重启该应用: %+v created=%d", s, len(*created))
	}
	if !(*created)[1].closed {
		t.Error("被替换的旧连接应关闭")
	}

	s = m.Sync([]appConfig{a})
	if len(s.Removed) != 1 || (*created)[2].closed != true {
		t.Fatalf("移除应用应关闭其连接: %+v", s)
	}
	if got := m.Apps(); len(got) != 1 || got[0].AppID != a.AppID {
		t.Errorf("Apps 快照错误: %+v", got)
	}
	m.CloseAll()
}

func TestManagerFailedEntryRestartedOnNextSync(t *testing.T) {
	allFailed := false
	m, created := newFakeManager(func() { allFailed = true })
	a := app("cli_000000000000000a", "http://127.0.0.1:1/a")
	m.Sync([]appConfig{a})

	(*created)[0].fail(errTest)
	waitFor(t, "allFailed 回调", func() bool { return allFailed })

	s := m.Sync([]appConfig{a})
	if len(s.Restarted) != 1 || len(*created) != 2 {
		t.Fatalf("已终止的连接在下次同步时应重启: %+v created=%d", s, len(*created))
	}
	m.CloseAll()
}

var errTest = &testError{"boom"}

type testError struct{ s string }

func (e *testError) Error() string { return e.s }

func TestManagerNotAllFailedWhenOneFails(t *testing.T) {
	allFailed := false
	m, created := newFakeManager(func() { allFailed = true })
	a := app("cli_000000000000000a", "http://127.0.0.1:1/a")
	b := app("cli_000000000000000b", "http://127.0.0.1:2/b")
	m.Sync([]appConfig{a, b})

	(*created)[0].fail(errTest)
	time.Sleep(100 * time.Millisecond)
	if allFailed {
		t.Error("仅一个应用终止时不应触发全部终止")
	}
	(*created)[1].fail(errTest)
	waitFor(t, "全部终止回调", func() bool { return allFailed })
	m.CloseAll()
}

func TestManagerUpsertRemovePersist(t *testing.T) {
	m, _ := newFakeManager(nil)
	path := filepath.Join(t.TempDir(), "socket2hook.config.json")
	m.SetStore(path, defaultOptions)

	a := app("cli_000000000000000a", "http://127.0.0.1:1/a")
	created, err := m.Upsert(a, true)
	if err != nil || !created {
		t.Fatalf("Upsert 新增失败: %v created=%v", err, created)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), a.AppID) {
		t.Errorf("配置文件未包含应用: %s", data)
	}

	created, err = m.Upsert(app("cli_000000000000000a", "http://127.0.0.1:9/changed"), true)
	if err != nil || created {
		t.Fatalf("Upsert 更新应返回 created=false: %v %v", created, err)
	}
	if !m.Remove(a.AppID, true) {
		t.Fatal("Remove 应成功")
	}
	if m.Remove(a.AppID, true) {
		t.Error("重复 Remove 应返回 false")
	}
	data, _ = os.ReadFile(path)
	if strings.Contains(string(data), a.AppID) {
		t.Errorf("删除后配置文件不应再包含该应用: %s", data)
	}
	m.CloseAll()
}

func TestManagerSyncFromFileInvalidKeepsRunning(t *testing.T) {
	m, created := newFakeManager(nil)
	dir := t.TempDir()
	path := filepath.Join(dir, "c.json")
	os.WriteFile(path, []byte(`{"apps":[{"app_id":"cli_000000000000000a","app_secret":"s","target_url":"http://127.0.0.1:1/a"}]}`), 0o600)
	if _, _, err := m.SyncFromFile(path); err != nil {
		t.Fatal(err)
	}
	if len(*created) != 1 {
		t.Fatalf("应拉起 1 个连接，实际 %d", len(*created))
	}

	os.WriteFile(path, []byte(`{broken`), 0o600)
	if _, _, err := m.SyncFromFile(path); err == nil {
		t.Fatal("坏配置文件应返回错误")
	}
	if len(*created) != 1 || (*created)[0].closed {
		t.Error("坏配置不应影响运行中的连接")
	}
	m.CloseAll()
}

func TestManagerRestart(t *testing.T) {
	m, created := newFakeManager(nil)
	a := app("cli_000000000000000a", "http://127.0.0.1:1/a")
	m.Sync([]appConfig{a})
	if !m.Restart(a.AppID) {
		t.Fatal("Restart 应成功")
	}
	if len(*created) != 2 || !(*created)[0].closed {
		t.Errorf("Restart 应关旧起新: created=%d", len(*created))
	}
	if m.Restart("cli_ffffffffffffffff") {
		t.Error("Restart 不存在的应用应返回 false")
	}
	m.CloseAll()
}

func TestManagerDisconnectAndConnect(t *testing.T) {
	allFailed := false
	m, created := newFakeManager(func() { allFailed = true })
	path := filepath.Join(t.TempDir(), "socket2hook.config.json")
	m.SetStore(path, defaultOptions)
	a := app("cli_000000000000000a", "http://127.0.0.1:1/a")
	m.Sync([]appConfig{a})
	if len(*created) != 1 || !(*created)[0].started {
		t.Fatalf("初始应启动 1 条连接: created=%d", len(*created))
	}
	(*created)[0].stats.EventsForwarded = 3
	(*created)[0].stats.LastEventType = "im.message.receive_v1"

	found, err := m.SetDisabled(a.AppID, true, true)
	if err != nil || !found {
		t.Fatalf("SetDisabled(true) 失败: found=%v err=%v", found, err)
	}
	if !(*created)[0].closed {
		t.Error("断开连接应关闭 relay")
	}
	apps := m.Apps()
	if len(apps) != 1 || !apps[0].Disabled {
		t.Fatalf("断开后配置应保留并标记 disabled: %+v", apps)
	}
	snaps := m.Snapshot()
	if len(snaps) != 1 || snaps[0].State != relayStateDisconnected || !snaps[0].Disabled {
		t.Fatalf("断开后快照状态错误: %+v", snaps)
	}
	if snaps[0].EventsForwarded != 3 || snaps[0].LastEventType != "im.message.receive_v1" {
		t.Errorf("断开后应保留累计转发统计，实际 %+v", snaps[0])
	}
	if data, err := os.ReadFile(path); err != nil || !strings.Contains(string(data), `"disabled": true`) {
		t.Errorf("配置文件应写入 disabled=true: %s err=%v", data, err)
	}

	// 旧连接迟到的终止回调不应把已断开的条目标记为失败或触发全部终止。
	(*created)[0].fail(errTest)
	time.Sleep(100 * time.Millisecond)
	if allFailed {
		t.Error("已断开的连接不应触发全部终止")
	}
	if snaps := m.Snapshot(); snaps[0].State != relayStateDisconnected || snaps[0].LastError != "" {
		t.Errorf("断开后不应受旧连接回调影响: %+v", snaps[0])
	}

	// 相同配置再次同步（如外部重写配置文件）应保持断开且不新建连接。
	summary := m.Sync(m.Apps())
	if len(summary.Kept) != 1 || len(summary.Disconnected) != 0 || len(*created) != 1 {
		t.Errorf("已断开应用再次同步应保持不变: %+v created=%d", summary, len(*created))
	}

	// 重新连接：建立新连接并清除 disabled。
	found, err = m.SetDisabled(a.AppID, false, true)
	if err != nil || !found {
		t.Fatalf("SetDisabled(false) 失败: found=%v err=%v", found, err)
	}
	if len(*created) != 2 || !(*created)[1].started {
		t.Fatalf("连接后应启动新 relay: created=%d", len(*created))
	}
	if m.Apps()[0].Disabled {
		t.Error("重新连接后配置不应再标记 disabled")
	}
	if snaps := m.Snapshot(); snaps[0].State != relayStateConnected || snaps[0].Disabled {
		t.Errorf("重新连接后快照状态错误: %+v", snaps[0])
	}
	if data, _ := os.ReadFile(path); strings.Contains(string(data), `"disabled": true`) {
		t.Errorf("重新连接后配置不应保留 disabled: %s", data)
	}
	if found, err := m.SetDisabled("cli_ffffffffffffffff", true, true); found || err != nil {
		t.Errorf("不存在的应用应返回 (false, nil): found=%v err=%v", found, err)
	}
	m.CloseAll()
}

func TestManagerSyncDisabledTransitions(t *testing.T) {
	m, created := newFakeManager(nil)
	a := app("cli_000000000000000a", "http://127.0.0.1:1/a")
	disabled := a
	disabled.Disabled = true

	// 初始即断开：保留条目可见，但不创建连接。
	s := m.Sync([]appConfig{disabled})
	if len(s.Added) != 1 || len(*created) != 0 {
		t.Fatalf("初始断开不应创建连接: %+v created=%d", s, len(*created))
	}
	if snaps := m.Snapshot(); len(snaps) != 1 || snaps[0].State != relayStateDisconnected {
		t.Fatalf("初始断开快照错误: %+v", snaps)
	}
	if m.Restart(a.AppID) {
		t.Error("已断开的应用 Restart 应返回 false")
	}

	// 断开状态下改配置：保持断开，仅更新配置。
	renamed := disabled
	renamed.Name = "新名字"
	s = m.Sync([]appConfig{renamed})
	if len(s.Updated) != 1 || len(*created) != 0 {
		t.Fatalf("断开状态更新配置应保持断开: %+v created=%d", s, len(*created))
	}
	if snaps := m.Snapshot(); snaps[0].Name != "新名字" || snaps[0].State != relayStateDisconnected {
		t.Fatalf("更新后的快照错误: %+v", snaps[0])
	}

	// 配置改为启用：建立连接。
	enabled := a
	enabled.Name = "新名字"
	s = m.Sync([]appConfig{enabled})
	if len(s.Connected) != 1 || len(*created) != 1 || !(*created)[0].started {
		t.Fatalf("启用应建立连接: %+v created=%d", s, len(*created))
	}
	if snaps := m.Snapshot(); snaps[0].State != relayStateConnected {
		t.Fatalf("启用后快照错误: %+v", snaps[0])
	}

	// 运行中改为断开：关闭现有连接但保留条目。
	s = m.Sync([]appConfig{disabled})
	if len(s.Disconnected) != 1 || !(*created)[0].closed || len(m.Apps()) != 1 {
		t.Fatalf("断开应关闭连接并保留条目: %+v closed=%v apps=%d", s, (*created)[0].closed, len(m.Apps()))
	}
	if snaps := m.Snapshot(); snaps[0].State != relayStateDisconnected {
		t.Fatalf("断开后快照错误: %+v", snaps[0])
	}
	m.CloseAll()
}

func TestManagerDisabledEntryPreventsAllFailed(t *testing.T) {
	allFailed := false
	m, created := newFakeManager(func() { allFailed = true })
	a := app("cli_000000000000000a", "http://127.0.0.1:1/a")
	a.Disabled = true
	b := app("cli_000000000000000b", "http://127.0.0.1:2/b")
	m.Sync([]appConfig{a, b})
	if len(*created) != 1 {
		t.Fatalf("仅启用的应用应创建连接，实际 %d", len(*created))
	}
	(*created)[0].fail(errTest)
	time.Sleep(100 * time.Millisecond)
	if allFailed {
		t.Error("存在手动断开的应用时不应触发全部终止")
	}
	m.CloseAll()
}

func TestManagerSnapshotHidesSecret(t *testing.T) {
	m, _ := newFakeManager(nil)
	a := app("cli_000000000000000a", "http://127.0.0.1:1/a")
	a.AppSecret = "topsecret-value"
	m.Sync([]appConfig{a})
	snaps := m.Snapshot()
	if len(snaps) != 1 || !snaps[0].HasSecret {
		t.Fatalf("快照错误: %+v", snaps)
	}
	m.CloseAll()
}
