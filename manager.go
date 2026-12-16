package main

import (
	"fmt"
	"net/http"
	"sync"
	"time"
)

// RelayManager 管理全部应用的中继连接，支持随时增删：
// 以 app_id 为键对期望配置与现运行连接做差分——未变化的保持，
// 变化的重启，新增的拉起，消失的关闭。所有入口（配置文件热重载、
// GUI/CLI 的增删改）都汇聚到 Sync，保证行为一致。
//
// 判定「全部应用均终止」时触发 onAllFailed（无界面模式据此退出进程；
// GUI 模式仅记录状态，不退出）。

type managerEntry struct {
	app    appConfig
	relay  relayHandle
	failed bool
	// pausedStats 保留断开连接前的累计转发等统计，供界面在“已断开”状态继续展示。
	pausedStats relayStats
	// gen 标记当前 relay 实例，避免已关闭连接的异步 onFatal 回调误伤重连后的新连接。
	gen int
}

type syncSummary struct {
	Added        []string
	Removed      []string
	Restarted    []string
	Kept         []string
	Disconnected []string
	Connected    []string
	Updated      []string
}

func (s syncSummary) describe() string {
	parts := []string{}
	if len(s.Added) > 0 {
		parts = append(parts, fmt.Sprintf("新增 %v", s.Added))
	}
	if len(s.Removed) > 0 {
		parts = append(parts, fmt.Sprintf("移除 %v", s.Removed))
	}
	if len(s.Disconnected) > 0 {
		parts = append(parts, fmt.Sprintf("断开 %v", s.Disconnected))
	}
	if len(s.Connected) > 0 {
		parts = append(parts, fmt.Sprintf("连接 %v", s.Connected))
	}
	if len(s.Updated) > 0 {
		parts = append(parts, fmt.Sprintf("更新（保持断开） %v", s.Updated))
	}
	if len(s.Restarted) > 0 {
		parts = append(parts, fmt.Sprintf("重启 %v", s.Restarted))
	}
	if len(s.Kept) > 0 {
		parts = append(parts, fmt.Sprintf("保持 %d 个不变", len(s.Kept)))
	}
	if len(parts) == 0 {
		return "配置未变化"
	}
	out := ""
	for i, p := range parts {
		if i > 0 {
			out += "；"
		}
		out += p
	}
	return out
}

type relayFactory func(app appConfig, log *logger, events *eventBuffer, verbose bool, client *http.Client, onFatal func(string, error)) relayHandle

type relayManager struct {
	mu          sync.Mutex
	entries     map[string]*managerEntry
	order       []string // app_id 插入顺序，仅用于状态展示的稳定排序
	verbose     bool
	baseVerbose bool
	rootLog     *logger
	logBuf      *logBuffer
	events      *eventBuffer
	httpClient  *http.Client
	factory     relayFactory
	onAllFailed func()

	// store 为配置文件持久化句柄（path 为空表示未关联文件、仅内存）。
	storePath string
	storeOpts options
}

func newRelayManager(rootLog *logger, logBuf *logBuffer, events *eventBuffer, verbose bool, onAllFailed func()) *relayManager {
	m := &relayManager{
		entries:     map[string]*managerEntry{},
		rootLog:     rootLog,
		logBuf:      logBuf,
		events:      events,
		verbose:     verbose,
		baseVerbose: verbose,
		httpClient:  &http.Client{},
		onAllFailed: onAllFailed,
	}
	m.factory = func(app appConfig, log *logger, ev *eventBuffer, v bool, client *http.Client, onFatal func(string, error)) relayHandle {
		return newRelay(app, log, ev, v, client, onFatal)
	}
	return m
}

func (m *relayManager) appLogger(app appConfig) *logger {
	return newLogger(app.Name, m.verbose, m.logBuf)
}

func (m *relayManager) startEntry(app appConfig) *managerEntry {
	entry := &managerEntry{app: deepCopyApp(app)}
	m.entries[app.AppID] = entry
	m.order = append(m.order, app.AppID)
	if app.Disabled {
		entry.pausedStats = relayStats{State: relayStateDisconnected}
		return entry
	}
	m.launchEntryRelay(entry)
	return entry
}

// launchEntryRelay 为已登记的 entry 创建并启动一条新连接（调用方持有 m.mu）。
func (m *relayManager) launchEntryRelay(entry *managerEntry) {
	entry.gen++
	gen := entry.gen
	// onFatal 异步处理：relay 的运行 goroutine 不应阻塞在管理器锁上
	// （Sync/Close 持锁调用 relay.Close() 等待其退出时可能互等。）
	onFatal := func(_ string, _ error) {
		go m.handleFatalEntry(entry, gen)
	}
	relay := m.factory(deepCopyApp(entry.app), m.appLogger(entry.app), m.events, m.verbose, m.httpClient, onFatal)
	entry.relay = relay
	relay.Start()
}

// pauseEntry 关闭连接但保留 entry（应用配置仍在，状态显示“已断开”）。
func (m *relayManager) pauseEntry(entry *managerEntry) {
	if entry.relay != nil {
		st := entry.relay.Stats()
		entry.relay.Close()
		entry.relay = nil
		entry.pausedStats = relayStats{
			State:           relayStateDisconnected,
			EventsForwarded: st.EventsForwarded,
			LastEventAt:     st.LastEventAt,
			LastEventType:   st.LastEventType,
		}
	} else {
		entry.pausedStats.State = relayStateDisconnected
	}
	entry.failed = false
}

func (m *relayManager) removeEntry(appID string, closeRelay bool) {
	entry, ok := m.entries[appID]
	if !ok {
		return
	}
	delete(m.entries, appID)
	for i, id := range m.order {
		if id == appID {
			m.order = append(m.order[:i], m.order[i+1:]...)
			break
		}
	}
	if closeRelay && entry.relay != nil {
		entry.relay.Close()
	}
}

// handleFatalEntry 仅当终止的连接仍是当前连接（且应用未断开）时才标记失败，
// 并在全部应用均终止（含被手动断开的应用不视为终止）时触发 onAllFailed。
func (m *relayManager) handleFatalEntry(entry *managerEntry, gen int) {
	m.mu.Lock()
	current, ok := m.entries[entry.app.AppID]
	if !ok || current != entry || entry.gen != gen || entry.app.Disabled {
		m.mu.Unlock()
		return
	}
	entry.failed = true
	allFailed := true
	for _, e := range m.entries {
		if e.app.Disabled || !e.failed {
			allFailed = false
			break
		}
	}
	cb := m.onAllFailed
	m.mu.Unlock()
	if allFailed && cb != nil {
		cb()
	}
}

// Sync 按期望配置差分同步运行中的连接。
func (m *relayManager) Sync(apps []appConfig) syncSummary {
	m.mu.Lock()
	defer m.mu.Unlock()

	summary := syncSummary{}
	desired := map[string]appConfig{}
	for _, a := range apps {
		desired[a.AppID] = a
	}

	// 移除已不在期望列表中的应用（先收集再删，避免迭代中修改）
	for _, id := range append([]string(nil), m.order...) {
		if _, want := desired[id]; !want {
			m.removeEntry(id, true)
			summary.Removed = append(summary.Removed, id)
		}
	}

	for _, a := range apps {
		existing, ok := m.entries[a.AppID]
		if !ok {
			m.startEntry(a)
			summary.Added = append(summary.Added, a.AppID)
			continue
		}
		wasDisabled := existing.app.Disabled
		sameConfig := existing.app.canonical() == a.canonical()
		switch {
		case wasDisabled && a.Disabled:
			// 保持断开：仅更新配置（如名称/目标地址），不建立连接。
			if sameConfig {
				summary.Kept = append(summary.Kept, a.AppID)
			} else {
				existing.app = deepCopyApp(a)
				summary.Updated = append(summary.Updated, a.AppID)
			}
		case wasDisabled && !a.Disabled:
			// 从“已断开”恢复连接。
			existing.app = deepCopyApp(a)
			existing.failed = false
			existing.pausedStats = relayStats{}
			m.launchEntryRelay(existing)
			summary.Connected = append(summary.Connected, a.AppID)
		case !wasDisabled && a.Disabled:
			// 主动断开：关闭当前连接但保留应用条目与配置。
			existing.app = deepCopyApp(a)
			m.pauseEntry(existing)
			summary.Disconnected = append(summary.Disconnected, a.AppID)
		default:
			if !existing.failed && sameConfig {
				summary.Kept = append(summary.Kept, a.AppID)
				continue
			}
			m.removeEntry(a.AppID, true)
			m.startEntry(a)
			summary.Restarted = append(summary.Restarted, a.AppID)
		}
	}
	return summary
}

// SyncFromFile 从配置文件重新加载并同步；文件不合法时返回错误且不改动运行状态。
// 空应用列表合法：表示当前无应用（全部断开但进程继续监视文件等待热添加）。
func (m *relayManager) SyncFromFile(path string) (syncSummary, options, error) {
	apps, opts, err := loadConfigFileMode(path, true)
	if err != nil {
		return syncSummary{}, defaultOptions, err
	}
	m.mu.Lock()
	m.verbose = m.baseVerbose || opts.Verbose
	m.storePath = path
	m.storeOpts = opts
	m.mu.Unlock()
	summary := m.Sync(apps)
	return summary, opts, nil
}

// SetStore 记录配置文件路径与全局选项（启动时从文件加载后调用）。
func (m *relayManager) SetStore(path string, opts options) {
	m.mu.Lock()
	m.storePath = path
	m.storeOpts = opts
	m.mu.Unlock()
}

func (m *relayManager) storeInfo() (path string, opts options) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.storePath, m.storeOpts
}

// persist 把当前期望配置写回配置文件（未关联文件时为 no-op 并返回 nil）。
func (m *relayManager) persist() error {
	path, opts := m.storeInfo()
	if path == "" {
		return nil
	}
	apps := m.Apps()
	return writeConfigFile(path, apps, opts)
}

// Apps 返回当前期望配置的快照（按插入顺序）。
func (m *relayManager) Apps() []appConfig {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]appConfig, 0, len(m.order))
	for _, id := range m.order {
		if e, ok := m.entries[id]; ok {
			out = append(out, deepCopyApp(e.app))
		}
	}
	return out
}

// Upsert 新增或更新一个应用并同步连接；persistIt 为 true 时写回配置文件。
func (m *relayManager) Upsert(app appConfig, persistIt bool) (created bool, err error) {
	m.mu.Lock()
	_, exists := m.entries[app.AppID]
	m.mu.Unlock()

	apps := m.Apps()
	replaced := false
	for i := range apps {
		if apps[i].AppID == app.AppID {
			apps[i] = deepCopyApp(app)
			replaced = true
			break
		}
	}
	if !replaced {
		apps = append(apps, deepCopyApp(app))
	}
	m.Sync(apps)
	if persistIt {
		if err := m.persist(); err != nil {
			return !exists, fmt.Errorf("已生效但写入配置文件失败: %w", err)
		}
	}
	return !exists, nil
}

// Remove 删除一个应用；不存在返回 false。
func (m *relayManager) Remove(appID string, persistIt bool) bool {
	apps := m.Apps()
	found := false
	filtered := apps[:0]
	// 注意复用底层数组前先复制期望列表不可变性问题：Apps 已返回深拷贝，可原地过滤。
	filtered = filtered[:0]
	for _, a := range apps {
		if a.AppID == appID {
			found = true
			continue
		}
		filtered = append(filtered, a)
	}
	if !found {
		return false
	}
	m.Sync(filtered)
	if persistIt {
		_ = m.persist()
	}
	return true
}

// Restart 强制重启指定应用的连接；应用处于“已断开”状态时不重启并返回 false。
func (m *relayManager) Restart(appID string) bool {
	m.mu.Lock()
	entry, ok := m.entries[appID]
	if !ok || entry.app.Disabled {
		m.mu.Unlock()
		return false
	}
	app := deepCopyApp(entry.app)
	m.removeEntry(appID, true)
	m.startEntry(app)
	m.mu.Unlock()
	return true
}

// SetDisabled 断开（disabled=true）或重新连接（disabled=false）指定应用，
// 保留其配置不变；persistIt 为 true 时同步写回配置文件。
// 应用不存在时返回 (false, nil)。
func (m *relayManager) SetDisabled(appID string, disabled bool, persistIt bool) (bool, error) {
	m.mu.Lock()
	entry, ok := m.entries[appID]
	if !ok {
		m.mu.Unlock()
		return false, nil
	}
	app := deepCopyApp(entry.app)
	m.mu.Unlock()
	if app.Disabled == disabled {
		return true, nil
	}
	app.Disabled = disabled
	if _, err := m.Upsert(app, persistIt); err != nil {
		return true, err
	}
	return true, nil
}

func (m *relayManager) CloseAll() {
	m.mu.Lock()
	ids := append([]string(nil), m.order...)
	m.mu.Unlock()
	for _, id := range ids {
		m.mu.Lock()
		m.removeEntry(id, true)
		m.mu.Unlock()
	}
}

// appSnapshot 是对外（GUI 状态区）展示的单个应用状态，不含 app_secret。
type appSnapshot struct {
	Name            string            `json:"name"`
	AppID           string            `json:"app_id"`
	TargetURL       string            `json:"target_url"`
	Domain          string            `json:"domain"`
	Headers         map[string]string `json:"headers,omitempty"`
	HasSecret       bool              `json:"has_secret"`
	Disabled        bool              `json:"disabled,omitempty"`
	State           string            `json:"state"`
	ConnectedAt     *time.Time        `json:"connected_at,omitempty"`
	LastError       string            `json:"last_error,omitempty"`
	EventsForwarded int64             `json:"events_forwarded"`
	LastEventAt     *time.Time        `json:"last_event_at,omitempty"`
	LastEventType   string            `json:"last_event_type,omitempty"`
}

func (m *relayManager) Snapshot() []appSnapshot {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []appSnapshot{}
	for _, id := range m.order {
		e, ok := m.entries[id]
		if !ok {
			continue
		}
		snap := appSnapshot{
			Name:      e.app.Name,
			AppID:     e.app.AppID,
			TargetURL: e.app.TargetURL,
			Domain:    e.app.Domain,
			HasSecret: e.app.AppSecret != "",
			Disabled:  e.app.Disabled,
			State:     relayStateStopped,
		}
		if len(e.app.Headers) > 0 {
			snap.Headers = e.app.Headers
		}
		if e.app.Disabled {
			st := e.pausedStats
			snap.State = relayStateDisconnected
			snap.EventsForwarded = st.EventsForwarded
			snap.LastEventType = st.LastEventType
			if !st.LastEventAt.IsZero() {
				t := st.LastEventAt
				snap.LastEventAt = &t
			}
		} else if e.relay != nil {
			st := e.relay.Stats()
			snap.State = st.State
			snap.LastError = st.LastError
			snap.EventsForwarded = st.EventsForwarded
			snap.LastEventType = st.LastEventType
			if !st.ConnectedAt.IsZero() {
				t := st.ConnectedAt
				snap.ConnectedAt = &t
			}
			if !st.LastEventAt.IsZero() {
				t := st.LastEventAt
				snap.LastEventAt = &t
			}
			if e.failed && snap.LastError == "" {
				snap.LastError = "连接已终止"
			}
		}
		out = append(out, snap)
	}
	return out
}
