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
