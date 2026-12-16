package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"
)

// 终端管理命令（与运行模式无关）：apps / config。
//
// 设计要点：
//   - 配置文件是 GUI 与无界面模式共用的唯一事实来源。本文件的所有修改都通过
//     原子写回同一份配置文件（0600），运行中实例既有的监视逻辑即刻热重载，
//     因此终端操作与界面操作效果完全一致，无需进程间 RPC。
//   - 实时状态来自实例周期写入的状态文件（statusfile.go）；不可用时降级为
//     仅展示配置中的应用，并明确标注“已配置”。
//   - app_secret 永不输出到终端/JSON；自定义请求头的值一律打码。
//   - 退出码：0 成功；1 运行/配置错误；2 用法错误。

const appsUsageText = `用法: socket2hook apps [list] [--config <path>] [--pidfile <path>] [--json]
      socket2hook apps add [--config <path>] --app-id <id> --app-secret <secret> --target-url <url>
             [--name <名称>] [--domain feishu|lark] [--timeout-ms <n>] [--retries <n>]
             [--retry-delay-ms <n>] [--header <K=V>]... [--app-secret-stdin] [--json]
      socket2hook apps edit <app_id|名称> [--config <path>] [--name <名称>] [--target-url <url>]
             [--app-secret <secret>|--app-secret-stdin] [--domain feishu|lark]
             [--timeout-ms <n>] [--retries <n>] [--retry-delay-ms <n>]
             [--header <K=V>]... [--remove-header <K>]... [--clear-headers] [--json]
      socket2hook apps remove <app_id|名称> [...] [--config <path>] [--yes] [--json]
      socket2hook apps show <app_id|名称> [--config <path>] [--json]
      socket2hook apps restart <app_id|名称> [--config <path>]
      socket2hook apps disconnect <app_id|名称> [...] | --all [--config <path>] [--json]
      socket2hook apps connect <app_id|名称> [...] | --all [--config <path>] [--json]

说明：
  选择器可用 app_id、名称（精确）或唯一命中的 app_id 前缀。
  disconnect 断开指定应用的长连接但保留其配置（配置中 disabled=true），
  connect 重新建立连接；修改在输出中注明运行实例是否会热重载。
  删到最后一个应用时配置文件保留空列表，运行中实例断开全部连接但继续运行并监视文件。
  密钥：列表/详情永不显示 app_secret。推荐用管道避免进入 shell 历史：
    echo "$FEISHU_SECRET" | socket2hook apps add --app-id cli_xxx --target-url http://127.0.0.1:8080/hook --app-secret-stdin`

const configUsageText = `用法: socket2hook config init [--config <path>] [--app-id .. --app-secret .. --target-url ..]
             [--name ..] [--domain feishu|lark] [--timeout-ms ..] [--retries ..]
             [--retry-delay-ms ..] [--header K=V]... [--app-secret-stdin] [--force] [--json]
      socket2hook config validate [--config <path>] [--json]   校验配置（别名 check）
      socket2hook config path [--config <path>] [--json]      打印实际配置文件路径
      socket2hook config edit [--config <path>]               用 $EDITOR 编辑并保存后校验
      socket2hook config show [--config <path>] [--json]      同 apps list

默认路径优先级：--config > SOCKET2HOOK_CONFIG > 当前目录 socket2hook.config.json（存在时）
> ~/.socket2hook/socket2hook.config.json。config init 未指定路径且尚无配置时
在当前目录创建。`

// ---------- 通用标志解析 ----------

type manageFlags struct {
	values map[string][]string
	bools  map[string]bool
	args   []string
}

func parseManageFlags(argv []string, valueFlags, boolFlags []string) (manageFlags, error) {
	mf := manageFlags{values: map[string][]string{}, bools: map[string]bool{}}
	valueSet := map[string]bool{}
	for _, n := range valueFlags {
		valueSet[n] = true
	}
	boolSet := map[string]bool{}
	for _, n := range boolFlags {
		boolSet[n] = true
	}
	for i := 0; i < len(argv); i++ {
		tok := argv[i]
		if tok == "--" {
			mf.args = append(mf.args, argv[i+1:]...)
			break
		}
		if strings.HasPrefix(tok, "--") {
			name := tok[2:]
			inline := ""
			hasInline := false
			if eq := strings.Index(name, "="); eq >= 0 {
				inline = name[eq+1:]
				name = name[:eq]
				hasInline = true
			}
			if boolSet[name] {
				if hasInline {
					return mf, &usageError{msg: fmt.Sprintf("标志 --%s 不接受取值", name)}
				}
				mf.bools[name] = true
				continue
			}
			if valueSet[name] {
				var v string
				if hasInline {
					v = inline
				} else {
					if i+1 >= len(argv) || strings.HasPrefix(argv[i+1], "--") {
						return mf, &usageError{msg: fmt.Sprintf("标志 --%s 缺少取值", name)}
					}
					v = argv[i+1]
					i++
				}
				mf.values[name] = append(mf.values[name], v)
				continue
			}
			return mf, &usageError{msg: fmt.Sprintf("未知标志 --%s", name)}
		}
		if strings.HasPrefix(tok, "-") && tok != "-" {
			for _, ch := range tok[1:] {
				name := string(ch)
				if !boolSet[name] {
					return mf, &usageError{msg: fmt.Sprintf("未知标志 -%s", name)}
				}
				mf.bools[name] = true
			}
			continue
		}
		mf.args = append(mf.args, tok)
	}
	return mf, nil
}

func (f manageFlags) get(name string) (string, bool) {
	vs := f.values[name]
	if len(vs) == 0 {
		return "", false
	}
	return vs[len(vs)-1], true
}

func (f manageFlags) getOr(name, def string) string {
	if v, ok := f.get(name); ok {
		return v
	}
	return def
}

func (f manageFlags) getAll(name string) []string { return f.values[name] }

func (f manageFlags) has(name string) bool { _, ok := f.values[name]; return ok || f.bools[name] }

func (f manageFlags) getBool(names ...string) bool {
	for _, n := range names {
		if f.bools[n] {
			return true
		}
	}
	return false
}

func (f manageFlags) intValue(name string) (*int, error) {
	v, ok := f.get(name)
	if !ok {
		return nil, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return nil, &usageError{msg: fmt.Sprintf("--%s 应为整数，实际: %s", name, v)}
	}
	return &n, nil
}

func hasAnyHelp(argv []string) bool {
	for _, a := range argv {
		if a == "--help" || a == "-h" {
			return true
		}
	}
	return false
}

// manageErr 统一错误出口：用法错误打印帮助并返回 2，其余返回 1。
func manageErr(err error, usage string) int {
	if ue, ok := err.(*usageError); ok {
		fmt.Fprintf(os.Stderr, "错误: %v\n\n%s\n", ue.msg, usage)
		return 2
	}
	fmt.Fprintf(os.Stderr, "错误: %v\n", err)
	return 1
}

// ---------- 运行实例与配置文件上下文 ----------

type instanceInfo struct {
	Running bool
	PID     int
	Live    *liveStatus // 新鲜的实时状态（可为 nil：旧实例或状态文件不可用）
	Paths   statePaths
}

func lookupInstance(paths statePaths) instanceInfo {
	info := instanceInfo{Paths: paths}
	pid, exists, valid := readPidfile(paths.Pidfile)
	if !exists || !valid || !pidAlive(pid) {
		return info
	}
	info.Running = true
	info.PID = pid
	info.Live = freshLiveStatus(paths.Statusfile, pid)
	return info
}

func (in instanceInfo) mode() string {
	if in.Live != nil {
		return in.Live.Mode
	}
	return ""
}

func sameAbsPath(a, b string) bool {
	aa, err1 := filepath.Abs(a)
	bb, err2 := filepath.Abs(b)
	if err1 != nil || err2 != nil {
		return filepath.Clean(a) == filepath.Clean(b)
	}
	return aa == bb
}

// hotReloadNote 说明本次配置修改对运行实例是否生效。
func hotReloadNote(info instanceInfo, cfgPath string) string {
	if !info.Running {
		return "提示：socket2hook 未在运行，本次修改将在下次启动时生效"
	}
	if info.Live != nil && info.Live.ConfigPath != "" {
		if sameAbsPath(info.Live.ConfigPath, cfgPath) {
			return fmt.Sprintf("运行中的实例 (pid=%d, %s) 将在数秒内自动热重载", info.PID, modeLabel(info.Live.Mode))
		}
		return fmt.Sprintf("警告：运行中实例使用配置文件 %s，与本次修改的 %s 不一致，本次修改不会热生效；请用 --config 指定与实例相同的配置文件，或重启服务", info.Live.ConfigPath, cfgPath)
	}
	return fmt.Sprintf("检测到运行中实例 (pid=%d)，若它使用该配置文件将在数秒内热重载（无法确认其配置来源，可用 `socket2hook status` 查看）", info.PID)
}

// resolveManageConfig 返回管理的配置文件绝对路径（显式 > 环境变量 > 当前目录 > 家目录）。
func resolveManageConfig(explicit string) string {
	p, _ := resolveConfigPath(explicit)
	if abs, err := filepath.Abs(p); err == nil {
		return abs
	}
	return p
}

type managedConfig struct {
	Path   string
	Exists bool
	Apps   []appConfig
	Opts   options
}

func loadManagedConfigAt(path string) (managedConfig, error) {
	mc := managedConfig{Path: path, Apps: []appConfig{}, Opts: defaultOptions}
	if _, err := os.Stat(path); err != nil {
		if os.IsNotExist(err) {
			return mc, nil
		}
		return mc, configErr("无法读取配置文件 %s: %v", path, err)
	}
	apps, opts, err := loadConfigFileMode(path, true)
	if err != nil {
		return mc, err
	}
	mc.Exists = true
	mc.Apps = apps
	mc.Opts = opts
	return mc, nil
}

func saveManagedApps(path string, apps []appConfig, opts options) error {
	if apps == nil {
		apps = []appConfig{}
	}
	return writeConfigFile(path, apps, opts)
}

type manageContext struct {
	ConfigPath string
	Paths      statePaths
	Info       instanceInfo
	Cfg        managedConfig
}

func loadManageContext(mf manageFlags) (manageContext, error) {
	ctx := manageContext{}
	ctx.ConfigPath = resolveManageConfig(mf.getOr("config", ""))
	ctx.Paths = resolveStatePaths(mf.getOr("pidfile", ""), mf.getOr("logfile", ""), mf.getOr("statusfile", ""))
	ctx.Info = lookupInstance(ctx.Paths)
	cfg, err := loadManagedConfigAt(ctx.ConfigPath)
	if err != nil {
		return ctx, err
	}
	ctx.Cfg = cfg
	return ctx, nil
}

var manageValueFlags = []string{"config", "pidfile", "logfile", "statusfile"}
var manageBoolFlags = []string{"json", "force", "f", "yes", "y"}

// ---------- 失败即避免部分修改的配置变更核心 ----------

// findCLIAppIndex 按 app_id（精确或唯一前缀）或名称（精确、须唯一）定位应用。
func findCLIAppIndex(apps []appConfig, selector string) (int, error) {
	if strings.TrimSpace(selector) == "" {
		return -1, &usageError{msg: "缺少应用选择器（app_id 或名称），可用 `socket2hook apps list` 查看"}
	}
	for i, a := range apps {
		if a.AppID == selector {
			return i, nil
		}
	}
	var byName []int
	for i, a := range apps {
		if a.Name == selector {
			byName = append(byName, i)
		}
	}
	if len(byName) == 1 {
		return byName[0], nil
	}
	if len(byName) > 1 {
		ids := make([]string, len(byName))
		for j, idx := range byName {
			ids[j] = apps[idx].AppID
		}
		return -1, configErr("名称 %q 对应多个应用（%s），请用 app_id 选择", selector, strings.Join(ids, ", "))
	}
	var byPrefix []int
	for i, a := range apps {
		if strings.HasPrefix(a.AppID, selector) {
			byPrefix = append(byPrefix, i)
		}
	}
	if len(byPrefix) == 1 {
		return byPrefix[0], nil
	}
	if len(byPrefix) > 1 {
		ids := make([]string, len(byPrefix))
		for j, idx := range byPrefix {
			ids[j] = apps[idx].AppID
		}
		return -1, configErr("选择器 %q 匹配多个应用（%s），请用完整的 app_id", selector, strings.Join(ids, ", "))
	}
	return -1, configErr("未找到应用 %q（可用 `socket2hook apps list` 查看已配置的应用）", selector)
}

func addCLIAppAt(path string, app appConfig) (managedConfig, error) {
	cfg, err := loadManagedConfigAt(path)
	if err != nil {
		return cfg, err
	}
	for _, a := range cfg.Apps {
		if a.AppID == app.AppID {
			return cfg, configErr("应用 %s 已存在（名称: %s），如需修改请用 `socket2hook apps edit %s ...`", app.AppID, a.Name, app.AppID)
		}
	}
	next := append(append([]appConfig(nil), cfg.Apps...), deepCopyApp(app))
	if err := saveManagedApps(path, next, cfg.Opts); err != nil {
		return cfg, fmt.Errorf("写入配置文件失败: %w", err)
	}
	cfg.Apps = next
	cfg.Exists = true
	return cfg, nil
}

// insertCLIAppAt 在指定下标插入应用（apps restart 恢复顺序用）。
func insertCLIAppAt(path string, idx int, app appConfig) error {
	cfg, err := loadManagedConfigAt(path)
	if err != nil {
		return err
	}
	for _, a := range cfg.Apps {
		if a.AppID == app.AppID {
			return configErr("应用 %s 已在配置中", app.AppID)
		}
	}
	if idx < 0 {
		idx = 0
	}
	if idx > len(cfg.Apps) {
		idx = len(cfg.Apps)
	}
	next := make([]appConfig, 0, len(cfg.Apps)+1)
	next = append(next, cfg.Apps[:idx]...)
	next = append(next, deepCopyApp(app))
	next = append(next, cfg.Apps[idx:]...)
	return saveManagedApps(path, next, cfg.Opts)
}

type appEdit struct {
	Name          *string
	TargetURL     *string
	Domain        *string
	AppSecret     *string
	TimeoutMs     *int
	Retries       *int
	RetryDelayMs  *int
	HeadersSet    map[string]string
	HeadersRemove []string
	ClearHeaders  bool
}

// buildEditedApp 把编辑应用到既有配置上并重新校验；Name 指向空串表示清空名称（回默认 app_id）。
func buildEditedApp(existing appConfig, edits appEdit, base options) (appConfig, error) {
	id := existing.AppID
	secret := existing.AppSecret
	if edits.AppSecret != nil {
		secret = *edits.AppSecret
	}
	target := existing.TargetURL
	if edits.TargetURL != nil {
		target = *edits.TargetURL
	}
	domain := existing.Domain
	if edits.Domain != nil {
		domain = *edits.Domain
	}
	var nameP *string
	switch {
	case edits.Name != nil:
		if strings.TrimSpace(*edits.Name) != "" {
			v := *edits.Name
			nameP = &v
		}
	case existing.Name != existing.AppID:
		v := existing.Name
		nameP = &v
	}
	headers := map[string]string{}
	if !edits.ClearHeaders {
		for k, v := range existing.Headers {
			headers[k] = v
		}
	}
	for _, k := range edits.HeadersRemove {
		delete(headers, k)
	}
	for k, v := range edits.HeadersSet {
		headers[k] = v
	}
	timeout := existing.TimeoutMs
	if edits.TimeoutMs != nil {
		timeout = *edits.TimeoutMs
	}
	retries := existing.Retries
	if edits.Retries != nil {
		retries = *edits.Retries
	}
	retryDelay := existing.RetryDelayMs
	if edits.RetryDelayMs != nil {
		retryDelay = *edits.RetryDelayMs
	}
	disabled := existing.Disabled
	return validateApp(rawApp{
		AppID:        &id,
		AppSecret:    &secret,
		TargetURL:    &target,
		Name:         nameP,
		Domain:       &domain,
		Headers:      headers,
		TimeoutMs:    &timeout,
		Retries:      &retries,
		RetryDelayMs: &retryDelay,
		Disabled:     &disabled,
	}, 0, base)
}

func describeAppChanges(before, after appConfig) []string {
	var out []string
	if before.Name != after.Name {
		out = append(out, fmt.Sprintf("name: %s -> %s", before.Name, after.Name))
	}
	if before.TargetURL != after.TargetURL {
		out = append(out, fmt.Sprintf("target_url: %s -> %s", maskURL(before.TargetURL), maskURL(after.TargetURL)))
	}
	if before.Domain != after.Domain {
		out = append(out, fmt.Sprintf("domain: %s -> %s", before.Domain, after.Domain))
	}
	if before.AppSecret != after.AppSecret {
		out = append(out, "app_secret: 已更新（不显示）")
	}
	if before.TimeoutMs != after.TimeoutMs {
		out = append(out, fmt.Sprintf("timeout_ms: %d -> %d", before.TimeoutMs, after.TimeoutMs))
	}
	if before.Retries != after.Retries {
		out = append(out, fmt.Sprintf("retries: %d -> %d", before.Retries, after.Retries))
	}
	if before.RetryDelayMs != after.RetryDelayMs {
		out = append(out, fmt.Sprintf("retry_delay_ms: %d -> %d", before.RetryDelayMs, after.RetryDelayMs))
	}
	if before.Disabled != after.Disabled {
		out = append(out, fmt.Sprintf("disabled: %v -> %v", before.Disabled, after.Disabled))
	}
	if !headersEqual(before.Headers, after.Headers) {
		keys := make([]string, 0, len(after.Headers))
		for k := range after.Headers {
			keys = append(keys, k)
		}
		// 按键排序保证输出稳定
		for i := 1; i < len(keys); i++ {
			for j := i; j > 0 && keys[j] < keys[j-1]; j-- {
				keys[j], keys[j-1] = keys[j-1], keys[j]
			}
		}
		if len(keys) == 0 {
			out = append(out, "headers: 已清空")
		} else {
			out = append(out, "headers: 已更新（键: "+strings.Join(keys, ", ")+"）")
		}
	}
	return out
}

func headersEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

// editCLIAppAt 定位并更新一个应用；无实际变化时不写文件。
func editCLIAppAt(path, selector string, edits appEdit) (before, after appConfig, changed []string, cfg managedConfig, err error) {
	cfg, err = loadManagedConfigAt(path)
	if err != nil {
		return before, after, nil, cfg, err
	}
	idx, ferr := findCLIAppIndex(cfg.Apps, selector)
	if ferr != nil {
		return before, after, nil, cfg, ferr
	}
	before = deepCopyApp(cfg.Apps[idx])
	after, verr := buildEditedApp(before, edits, cfg.Opts)
	if verr != nil {
		return before, after, nil, cfg, verr
	}
	changed = describeAppChanges(before, after)
	if before.canonical() == after.canonical() {
		return before, after, changed, cfg, nil
	}
	next := append([]appConfig(nil), cfg.Apps...)
	next[idx] = deepCopyApp(after)
	if serr := saveManagedApps(path, next, cfg.Opts); serr != nil {
		return before, after, changed, cfg, fmt.Errorf("写入配置文件失败: %w", serr)
	}
	cfg.Apps = next
	cfg.Exists = true
	return before, after, changed, cfg, nil
}

// removeCLIAppsAt 先解析全部选择器（任一不存在则整体报错、不写文件），再统一删除并写回。
func removeCLIAppsAt(path string, selectors []string) (removed []appConfig, cfg managedConfig, err error) {
	cfg, err = loadManagedConfigAt(path)
	if err != nil {
		return nil, cfg, err
	}
	removeIDs := map[string]bool{}
	for _, sel := range selectors {
		idx, ferr := findCLIAppIndex(cfg.Apps, sel)
		if ferr != nil {
			return nil, cfg, ferr
		}
		id := cfg.Apps[idx].AppID
		if !removeIDs[id] {
			removeIDs[id] = true
			removed = append(removed, deepCopyApp(cfg.Apps[idx]))
		}
	}
	next := make([]appConfig, 0, len(cfg.Apps))
	for _, a := range cfg.Apps {
		if !removeIDs[a.AppID] {
			next = append(next, a)
		}
	}
	if serr := saveManagedApps(path, next, cfg.Opts); serr != nil {
		return nil, cfg, fmt.Errorf("写入配置文件失败: %w", serr)
	}
	cfg.Apps = next
	cfg.Exists = true
	return removed, cfg, nil
}

// ---------- 视图（永不含密钥，请求头值打码） ----------

type appView struct {
	Name            string            `json:"name"`
	AppID           string            `json:"app_id"`
	TargetURL       string            `json:"target_url"`
	Domain          string            `json:"domain"`
	TimeoutMs       int               `json:"timeout_ms"`
	Retries         int               `json:"retries"`
	RetryDelayMs    int               `json:"retry_delay_ms"`
	Headers         map[string]string `json:"headers,omitempty"`
	HasSecret       bool              `json:"has_secret"`
	Disabled        bool              `json:"disabled,omitempty"`
	Live            bool              `json:"live"`
	State           string            `json:"state"`
	StateLabel      string            `json:"state_label"`
	ConnectedAt     *time.Time        `json:"connected_at,omitempty"`
	EventsForwarded int64             `json:"events_forwarded"`
	LastEventAt     *time.Time        `json:"last_event_at,omitempty"`
	LastEventType   string            `json:"last_event_type,omitempty"`
	LastError       string            `json:"last_error,omitempty"`
}

func redactedHeaderKeys(h map[string]string) map[string]string {
	if len(h) == 0 {
		return nil
	}
	out := make(map[string]string, len(h))
	for k := range h {
		out[k] = "***"
	}
	return out
}

func viewFromApp(a appConfig, snap *appSnapshot) appView {
	v := appView{
		Name:         a.Name,
		AppID:        a.AppID,
		TargetURL:    maskURL(a.TargetURL),
		Domain:       a.Domain,
		TimeoutMs:    a.TimeoutMs,
		Retries:      a.Retries,
		RetryDelayMs: a.RetryDelayMs,
		Headers:      redactedHeaderKeys(a.Headers),
		HasSecret:    a.AppSecret != "",
		Disabled:     a.Disabled,
		State:        "configured",
		StateLabel:   "已配置",
	}
	if a.Disabled && snap == nil {
		v.State = relayStateDisconnected
		v.StateLabel = stateLabel(relayStateDisconnected)
	}
	applySnapshotToView(&v, snap)
	return v
}

func viewFromSnapshot(sn appSnapshot) appView {
	v := appView{
		Name:       sn.Name,
		AppID:      sn.AppID,
		TargetURL:  maskURL(sn.TargetURL),
		Domain:     sn.Domain,
		Headers:    redactedHeaderKeys(sn.Headers),
		HasSecret:  sn.HasSecret,
		State:      "configured",
		StateLabel: "已配置",
	}
	applySnapshotToView(&v, &sn)
	return v
}

func applySnapshotToView(v *appView, sn *appSnapshot) {
	if sn == nil {
		return
	}
	v.Live = true
	if sn.Disabled {
		v.Disabled = true
	}
	v.State = sn.State
	v.StateLabel = stateLabel(sn.State)
	v.ConnectedAt = sn.ConnectedAt
	v.EventsForwarded = sn.EventsForwarded
	v.LastEventAt = sn.LastEventAt
	v.LastEventType = sn.LastEventType
	v.LastError = sn.LastError
	if v.Headers == nil {
		v.Headers = redactedHeaderKeys(sn.Headers)
	}
}

// buildAppViews 合并配置中的应用与实时快照；快照中多出的应用（配置文件被外部改动
// 尚未被本进程读取的瞬间）也会附在末尾展示。
func buildAppViews(apps []appConfig, live *liveStatus) []appView {
	byID := map[string]*appSnapshot{}
	if live != nil {
		for i := range live.Apps {
			sn := live.Apps[i]
			byID[sn.AppID] = &sn
		}
	}
	out := make([]appView, 0, len(apps))
	seen := map[string]bool{}
	for _, a := range apps {
		seen[a.AppID] = true
		out = append(out, viewFromApp(a, byID[a.AppID]))
	}
	if live != nil {
		for i := range live.Apps {
			if !seen[live.Apps[i].AppID] {
				out = append(out, viewFromSnapshot(live.Apps[i]))
			}
		}
	}
	return out
}

// ---------- 终端输入辅助 ----------

func readLineFrom(r *bufio.Reader) (string, error) {
	line, err := r.ReadString('\n')
	line = strings.TrimRight(line, "\r\n")
	if err != nil && line == "" {
		return "", err
	}
	return line, nil
}

// readSecretFromStdin 读取第一行作为密钥（去首尾空白与换行）。管道传入时无回显问题；
// 终端直输会回显，文档中推荐管道方式。
func readSecretFromStdin(r io.Reader) (string, error) {
	br := bufio.NewReader(r)
	line, err := readLineFrom(br)
	if err != nil && line == "" {
		return "", fmt.Errorf("从标准输入读取 app_secret 失败: %w（请确认已通过管道传入密钥）", err)
	}
	secret := strings.TrimSpace(line)
	if secret == "" {
		return "", configErr("从标准输入读取的 app_secret 为空")
	}
	return secret, nil
}

func stdinIsTerminal(r io.Reader) bool {
	f, ok := r.(*os.File)
	if !ok {
		return false
	}
	st, err := f.Stat()
	return err == nil && st.Mode()&os.ModeCharDevice != 0
}

// confirmAction 在交互终端上询问 y/N。
func confirmAction(r io.Reader, w io.Writer, prompt string) bool {
	fmt.Fprint(w, prompt)
	br := bufio.NewReader(r)
	line, err := readLineFrom(br)
	if err != nil && line == "" {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "y", "yes", "是", "好":
		return true
	}
	return false
}

var headerNamePattern = regexp.MustCompile(`^[!#$%&'*+\-.^_` + "`" + `|~0-9A-Za-z]+$`)

// parseHeaderFlags 解析 --headers-json 与重复的 --header K=V（后者后盖前者同名键）。
func parseHeaderFlags(mf manageFlags) (map[string]string, error) {
	out := map[string]string{}
	if v, ok := mf.get("headers-json"); ok {
		if err := json.Unmarshal([]byte(v), &out); err != nil {
			return nil, &usageError{msg: "--headers-json 应为 JSON 对象: " + err.Error()}
		}
		if out == nil {
			out = map[string]string{}
		}
	}
	for _, hv := range mf.getAll("header") {
		eq := strings.Index(hv, "=")
		if eq <= 0 {
			return nil, &usageError{msg: fmt.Sprintf("--header 应为 <名称>=<值> 形式，实际: %s", hv)}
		}
		name := hv[:eq]
		if !headerNamePattern.MatchString(name) {
			return nil, &usageError{msg: fmt.Sprintf("--header 名称不合法: %s", name)}
		}
		out[name] = hv[eq+1:]
	}
	return out, nil
}

// resolveSecretFlag 在 --app-secret 与 --app-secret-stdin 间二选一解析密钥。
func resolveSecretFlag(mf manageFlags, stdin io.Reader) (string, bool, error) {
	useStdin := mf.getBool("app-secret-stdin")
	flagVal, hasFlag := mf.get("app-secret")
	switch {
	case useStdin && hasFlag:
		return "", false, &usageError{msg: "--app-secret 与 --app-secret-stdin 不能同时使用"}
	case useStdin:
		s, err := readSecretFromStdin(stdin)
		return s, true, err
	case hasFlag:
		return flagVal, true, nil
	}
	return "", false, nil
}

func appIntsFromFlags(mf manageFlags) (timeout, retries, retryDelay *int, err error) {
	if timeout, err = mf.intValue("timeout-ms"); err != nil {
		return nil, nil, nil, err
	}
	if retries, err = mf.intValue("retries"); err != nil {
		return nil, nil, nil, err
	}
	if retryDelay, err = mf.intValue("retry-delay-ms"); err != nil {
		return nil, nil, nil, err
	}
	return timeout, retries, retryDelay, nil
}

// ---------- apps 子命令 ----------

func runApps(argv []string) int {
	return runAppsWithIO(argv, os.Stdin)
}

func runAppsWithIO(argv []string, stdin io.Reader) int {
	if len(argv) == 0 {
		return runAppsList(argv, stdin)
	}
	sub := argv[0]
	if strings.HasPrefix(sub, "-") {
		if hasAnyHelp(argv) {
			fmt.Fprint(os.Stdout, appsUsageText+"\n")
			return 0
		}
		return runAppsList(argv, stdin)
	}
	switch sub {
	case "list", "ls":
		return runAppsList(argv[1:], stdin)
	case "add", "create":
		return runAppsAdd(argv[1:], stdin)
	case "edit", "update", "set":
		return runAppsEdit(argv[1:], stdin)
	case "remove", "rm", "del", "delete":
		return runAppsRemove(argv[1:], stdin)
	case "show", "get":
		return runAppsShow(argv[1:], stdin)
	case "restart":
		return runAppsRestart(argv[1:], stdin)
	case "disconnect", "pause", "disable", "off":
		return runAppsSetDisabled(argv[1:], stdin, true)
	case "connect", "resume", "enable", "on":
		return runAppsSetDisabled(argv[1:], stdin, false)
	case "--help", "-h", "help":
		fmt.Fprint(os.Stdout, appsUsageText+"\n")
		return 0
	default:
		fmt.Fprintf(os.Stderr, "错误: 未知 apps 子命令 %q\n\n%s\n", sub, appsUsageText)
		return 2
	}
}

func parseAppsFlags(argv []string, extraValues, extraBools []string) (manageFlags, error) {
	values := append(append([]string{}, manageValueFlags...), extraValues...)
	bools := append(append([]string{}, manageBoolFlags...), extraBools...)
	return parseManageFlags(argv, values, bools)
}

func selectorFrom(mf manageFlags) (string, error) {
	if len(mf.args) > 0 {
		return mf.args[0], nil
	}
	if v, ok := mf.get("app-id"); ok {
		return v, nil
	}
	return "", &usageError{msg: "缺少应用选择器（app_id 或名称）"}
}

func runAppsList(argv []string, _ io.Reader) int {
	if hasAnyHelp(argv) {
		fmt.Fprint(os.Stdout, appsUsageText+"\n")
		return 0
	}
	mf, err := parseAppsFlags(argv, nil, nil)
	if err != nil {
		return manageErr(err, appsUsageText)
	}
	if len(mf.args) > 0 {
		return manageErr(&usageError{msg: fmt.Sprintf("apps list 不接受位置参数: %s", strings.Join(mf.args, " "))}, appsUsageText)
	}
	ctx, err := loadManageContext(mf)
	if err != nil {
		return manageErr(err, appsUsageText)
	}
	views := buildAppViews(ctx.Cfg.Apps, ctx.Info.Live)
	if mf.getBool("json") {
		payload := map[string]any{
			"config_path":   ctx.ConfigPath,
			"config_exists": ctx.Cfg.Exists,
			"running":       ctx.Info.Running,
			"pid":           ctx.Info.PID,
			"mode":          ctx.Info.mode(),
			"apps":          views,
		}
		_ = printJSON(payload)
		return 0
	}
	if !ctx.Cfg.Exists {
		fmt.Printf("尚未配置任何应用（配置文件不存在: %s）\n", ctx.ConfigPath)
		fmt.Println("添加第一个应用: socket2hook apps add --app-id cli_xxx --app-secret <secret> --target-url http://127.0.0.1:8080/hook")
		if ctx.Info.Running {
			fmt.Println(hotReloadNote(ctx.Info, ctx.ConfigPath))
		}
		return 0
	}
	fmt.Printf("配置文件: %s（%d 个应用）\n", ctx.ConfigPath, len(views))
	if len(views) == 0 {
		fmt.Println("暂无应用。用 `socket2hook apps add ...` 添加，或在桌面客户端中添加。")
		if ctx.Info.Running {
			fmt.Println(hotReloadNote(ctx.Info, ctx.ConfigPath))
		}
		return 0
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(w, "名称\tApp ID\t转发目标\t域\t状态\t已转发\t密钥")
	for _, v := range views {
		secretMark := "未配置"
		if v.HasSecret {
			secretMark = "已配置"
		}
		forwarded := "—"
		if v.Live {
			forwarded = strconv.FormatInt(v.EventsForwarded, 10)
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", v.Name, v.AppID, v.TargetURL, v.Domain, v.StateLabel, forwarded, secretMark)
	}
	_ = w.Flush()
	for _, v := range views {
		if v.LastError != "" {
			fmt.Printf("  %s 最近错误: %s\n", v.AppID, v.LastError)
		}
	}
	if ctx.Info.Running {
		fmt.Println(hotReloadNote(ctx.Info, ctx.ConfigPath))
	}
	return 0
}

func runAppsShow(argv []string, _ io.Reader) int {
	if hasAnyHelp(argv) {
		fmt.Fprint(os.Stdout, appsUsageText+"\n")
		return 0
	}
	mf, err := parseAppsFlags(argv, []string{"app-id"}, nil)
	if err != nil {
		return manageErr(err, appsUsageText)
	}
	sel, err := selectorFrom(mf)
	if err != nil {
		return manageErr(err, appsUsageText)
	}
	if len(mf.args) > 1 {
		return manageErr(&usageError{msg: "apps show 只接受一个应用选择器"}, appsUsageText)
	}
	ctx, err := loadManageContext(mf)
	if err != nil {
		return manageErr(err, appsUsageText)
	}
	idx, err := findCLIAppIndex(ctx.Cfg.Apps, sel)
	if err != nil {
		return manageErr(err, appsUsageText)
	}
	app := ctx.Cfg.Apps[idx]
	var snap *appSnapshot
	if ctx.Info.Live != nil {
		for i := range ctx.Info.Live.Apps {
			if ctx.Info.Live.Apps[i].AppID == app.AppID {
				s := ctx.Info.Live.Apps[i]
				snap = &s
				break
			}
		}
	}
	view := viewFromApp(app, snap)
	if mf.getBool("json") {
		_ = printJSON(map[string]any{"config_path": ctx.ConfigPath, "app": view})
		return 0
	}
	fmt.Printf("名称: %s\n", view.Name)
	fmt.Printf("App ID: %s\n", view.AppID)
	fmt.Println("App Secret: 已配置（永不显示；用 `socket2hook apps edit ... --app-secret-stdin` 修改）")
	fmt.Printf("转发目标: %s\n", view.TargetURL)
	domainLabel := "feishu（open.feishu.cn）"
	if view.Domain == "lark" {
		domainLabel = "lark（open.larksuite.com）"
	}
	fmt.Printf("开放平台: %s\n", domainLabel)
	fmt.Printf("超时/重试: timeout_ms=%d retries=%d retry_delay_ms=%d\n", view.TimeoutMs, view.Retries, view.RetryDelayMs)
	if len(view.Headers) > 0 {
		keys := make([]string, 0, len(view.Headers))
		for k := range view.Headers {
			keys = append(keys, k)
		}
		sortStrings(keys)
		fmt.Printf("自定义请求头: %s（值不显示）\n", strings.Join(keys, ", "))
	} else {
		fmt.Println("自定义请求头: 无")
	}
	if view.Live {
		fmt.Printf("状态: %s\n", view.StateLabel)
		if view.ConnectedAt != nil {
			fmt.Printf("连接时间: %s\n", view.ConnectedAt.Format("2006-01-02 15:04:05"))
		}
		fmt.Printf("累计转发: %d 次\n", view.EventsForwarded)
		if view.LastEventAt != nil {
			fmt.Printf("最近事件: %s %s\n", view.LastEventAt.Format("2006-01-02 15:04:05"), view.LastEventType)
		}
	} else if view.Disabled {
		fmt.Println("状态: 已断开（配置中 disabled=true，不建立长连接）")
	} else {
		fmt.Println("状态: 已配置（无运行中实例的实时状态）")
	}
	if view.LastError != "" {
		fmt.Printf("最近错误: %s\n", view.LastError)
	}
	return 0
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}

func runAppsAdd(argv []string, stdin io.Reader) int {
	if hasAnyHelp(argv) {
		fmt.Fprint(os.Stdout, appsUsageText+"\n")
		return 0
	}
	mf, err := parseAppsFlags(argv,
		[]string{"app-id", "app-secret", "target-url", "name", "domain", "timeout-ms", "retries", "retry-delay-ms", "header", "headers-json"},
		[]string{"app-secret-stdin"})
	if err != nil {
		return manageErr(err, appsUsageText)
	}
	ctx, err := loadManageContext(mf)
	if err != nil {
		return manageErr(err, appsUsageText)
	}
	appID, hasID := mf.get("app-id")
	if !hasID && len(mf.args) > 0 {
		appID = mf.args[0]
		hasID = true
	}
	target, hasTarget := mf.get("target-url")
	if !hasID || !hasTarget {
		missing := []string{}
		if !hasID {
			missing = append(missing, "--app-id")
		}
		if !hasTarget {
			missing = append(missing, "--target-url")
		}
		return manageErr(&usageError{msg: fmt.Sprintf("缺少必填标志 %s（app_secret 可用 --app-secret-stdin 从管道读取）", strings.Join(missing, ", "))}, appsUsageText)
	}
	secret, hasSecret, err := resolveSecretFlag(mf, stdin)
	if err != nil {
		return manageErr(err, appsUsageText)
	}
	if !hasSecret {
		return manageErr(&usageError{msg: "缺少 --app-secret（或 --app-secret-stdin 从管道读取）"}, appsUsageText)
	}
	timeout, retries, retryDelay, err := appIntsFromFlags(mf)
	if err != nil {
		return manageErr(err, appsUsageText)
	}
	headers, err := parseHeaderFlags(mf)
	if err != nil {
		return manageErr(err, appsUsageText)
	}
	raw := rawApp{AppID: &appID, AppSecret: &secret, TargetURL: &target, Headers: headers, TimeoutMs: timeout, Retries: retries, RetryDelayMs: retryDelay}
	if v, ok := mf.get("name"); ok {
		raw.Name = &v
	}
	if v, ok := mf.get("domain"); ok {
		raw.Domain = &v
	}
	app, verr := validateApp(raw, len(ctx.Cfg.Apps), ctx.Cfg.Opts)
	if verr != nil {
		return manageErr(verr, appsUsageText)
	}
	afterCfg, err := addCLIAppAt(ctx.ConfigPath, app)
	if err != nil {
		return manageErr(err, appsUsageText)
	}
	view := viewFromApp(app, nil)
	if mf.getBool("json") {
		_ = printJSON(map[string]any{
			"action": "add", "config_path": ctx.ConfigPath, "app": view,
			"running": ctx.Info.Running, "note": hotReloadNote(ctx.Info, ctx.ConfigPath),
		})
		return 0
	}
	fmt.Printf("已添加应用 %s (%s) -> %s [%s]\n", app.Name, app.AppID, maskURL(app.TargetURL), app.Domain)
	fmt.Printf("配置文件: %s（共 %d 个应用）\n", ctx.ConfigPath, len(afterCfg.Apps))
	fmt.Println(hotReloadNote(ctx.Info, ctx.ConfigPath))
	return 0
}

func runAppsEdit(argv []string, stdin io.Reader) int {
	if hasAnyHelp(argv) {
		fmt.Fprint(os.Stdout, appsUsageText+"\n")
		return 0
	}
	mf, err := parseAppsFlags(argv,
		[]string{"app-id", "app-secret", "target-url", "name", "domain", "timeout-ms", "retries", "retry-delay-ms", "header", "headers-json", "remove-header"},
		[]string{"app-secret-stdin", "clear-headers"})
	if err != nil {
		return manageErr(err, appsUsageText)
	}
	sel, err := selectorFrom(mf)
	if err != nil {
		return manageErr(err, appsUsageText)
	}
	specified := mf.has("name") || mf.has("app-secret") || mf.getBool("app-secret-stdin") ||
		mf.has("target-url") || mf.has("domain") || mf.has("timeout-ms") || mf.has("retries") ||
		mf.has("retry-delay-ms") || mf.has("header") || mf.has("headers-json") ||
		mf.has("remove-header") || mf.getBool("clear-headers")
	if !specified {
		return manageErr(&usageError{msg: "未指定要修改的字段（至少给出 --name/--target-url/--app-secret/--domain/--timeout-ms/--retries/--header 等之一）"}, appsUsageText)
	}
	timeout, retries, retryDelay, err := appIntsFromFlags(mf)
	if err != nil {
		return manageErr(err, appsUsageText)
	}
	headersSet, err := parseHeaderFlags(mf)
	if err != nil {
		return manageErr(err, appsUsageText)
	}
	secret, hasSecret, err := resolveSecretFlag(mf, stdin)
	if err != nil {
		return manageErr(err, appsUsageText)
	}
	var edits appEdit
	if v, ok := mf.get("name"); ok {
		edits.Name = &v
	}
	if v, ok := mf.get("target-url"); ok {
		edits.TargetURL = &v
	}
	if v, ok := mf.get("domain"); ok {
		edits.Domain = &v
	}
	if hasSecret {
		edits.AppSecret = &secret
	}
	edits.TimeoutMs = timeout
	edits.Retries = retries
	edits.RetryDelayMs = retryDelay
	edits.HeadersSet = headersSet
	edits.HeadersRemove = mf.getAll("remove-header")
	edits.ClearHeaders = mf.getBool("clear-headers")

	ctx, err := loadManageContext(mf)
	if err != nil {
		return manageErr(err, appsUsageText)
	}
	_, after, changed, _, err := editCLIAppAt(ctx.ConfigPath, sel, edits)
	if err != nil {
		return manageErr(err, appsUsageText)
	}
	view := viewFromApp(after, nil)
	if mf.getBool("json") {
		_ = printJSON(map[string]any{
			"action": "edit", "config_path": ctx.ConfigPath, "app": view,
			"changed": changed, "running": ctx.Info.Running,
			"note": hotReloadNote(ctx.Info, ctx.ConfigPath),
		})
		return 0
	}
	if len(changed) == 0 {
		fmt.Printf("应用 %s (%s) 无变化（给定值与现值相同，未写文件）\n", after.Name, after.AppID)
		return 0
	}
	fmt.Printf("已更新应用 %s (%s):\n", after.Name, after.AppID)
	for _, c := range changed {
		fmt.Printf("  %s\n", c)
	}
	fmt.Printf("配置文件: %s\n", ctx.ConfigPath)
	fmt.Println(hotReloadNote(ctx.Info, ctx.ConfigPath))
	return 0
}

func runAppsRemove(argv []string, stdin io.Reader) int {
	if hasAnyHelp(argv) {
		fmt.Fprint(os.Stdout, appsUsageText+"\n")
		return 0
	}
	mf, err := parseAppsFlags(argv, nil, nil)
	if err != nil {
		return manageErr(err, appsUsageText)
	}
	if len(mf.args) == 0 {
		return manageErr(&usageError{msg: "缺少要删除的应用选择器（app_id 或名称，可多个）"}, appsUsageText)
	}
	ctx, err := loadManageContext(mf)
	if err != nil {
		return manageErr(err, appsUsageText)
	}
	// 先解析全部选择器，确认都存在再询问/删除（避免删一半）。
	var names []string
	for _, sel := range mf.args {
		idx, ferr := findCLIAppIndex(ctx.Cfg.Apps, sel)
		if ferr != nil {
			return manageErr(ferr, appsUsageText)
		}
		names = append(names, fmt.Sprintf("%s (%s)", ctx.Cfg.Apps[idx].Name, ctx.Cfg.Apps[idx].AppID))
	}
	if !mf.getBool("yes", "y", "force", "f") && stdinIsTerminal(stdin) {
		prompt := fmt.Sprintf("确认删除以下 %d 个应用？删除后将断开其长连接并从配置文件移除，无法在终端内撤销 [y/N]: ", len(names))
		if !confirmAction(stdin, os.Stderr, prompt) {
			fmt.Fprintln(os.Stderr, "已取消，未做任何修改")
			return 1
		}
	}
	removed, afterCfg, err := removeCLIAppsAt(ctx.ConfigPath, mf.args)
	if err != nil {
		return manageErr(err, appsUsageText)
	}
	if mf.getBool("json") {
		views := make([]appView, 0, len(removed))
		for _, a := range removed {
			views = append(views, viewFromApp(a, nil))
		}
		_ = printJSON(map[string]any{
			"action": "remove", "config_path": ctx.ConfigPath, "removed": views,
			"remaining": len(afterCfg.Apps), "running": ctx.Info.Running,
			"note": hotReloadNote(ctx.Info, ctx.ConfigPath),
		})
		return 0
	}
	for _, a := range removed {
		fmt.Printf("已删除应用 %s (%s)\n", a.Name, a.AppID)
	}
	fmt.Printf("配置文件: %s（剩余 %d 个应用）\n", ctx.ConfigPath, len(afterCfg.Apps))
	if len(afterCfg.Apps) == 0 {
		fmt.Println("配置中暂无应用：运行中实例将断开全部连接但继续运行并监视配置文件，可随时用 apps add 热添加。")
	}
	fmt.Println(hotReloadNote(ctx.Info, ctx.ConfigPath))
	return 0
}

// restartCLIAppLive 经“移出配置 → 等待断开 → 按原位写回 → 等待重连”完成单应用重启，
// 复用既有文件监视热重载通道，全程以实时状态文件确认效果。失败时尽力恢复原配置。
func restartCLIAppLive(paths statePaths, cfgPath, selector string, timeout time.Duration, progress func(string)) error {
	info := lookupInstance(paths)
	if !info.Running {
		return configErr("socket2hook 未在运行，无法重启单个应用连接；可用 `socket2hook apps edit %s --target-url <新地址>` 修改配置，或先启动服务", selector)
	}
	if info.Live == nil || info.Live.ConfigPath == "" {
		return configErr("无法确认运行实例 (pid=%d) 的实时状态/配置来源，拒绝以文件切换方式重启；请用 `socket2hook status` 检查，或用 `socket2hook restart` 重启整个服务", info.PID)
	}
	if !sameAbsPath(info.Live.ConfigPath, cfgPath) {
		return configErr("运行中实例使用配置文件 %s，与 %s 不一致，文件切换不会热生效；请用 --config 指定与实例相同的配置文件，或用 `socket2hook restart` 重启整个服务", info.Live.ConfigPath, cfgPath)
	}
	cfg, err := loadManagedConfigAt(cfgPath)
	if err != nil {
		return err
	}
	idx, err := findCLIAppIndex(cfg.Apps, selector)
	if err != nil {
		return err
	}
	orig := deepCopyApp(cfg.Apps[idx])
	if orig.Disabled {
		return configErr("应用 %s (%s) 当前已断开（disabled=true），不会建立长连接；如需恢复请用 `socket2hook apps connect %s`", orig.Name, orig.AppID, orig.AppID)
	}
	pid := info.PID
	waitPresent := func(want bool) bool {
		deadline := time.Now().Add(timeout)
		for time.Now().Before(deadline) {
			if live := freshLiveStatus(paths.Statusfile, pid); live != nil {
				present := false
				for _, sn := range live.Apps {
					if sn.AppID == orig.AppID {
						present = true
						break
					}
				}
				if present == want {
					return true
				}
			}
			time.Sleep(200 * time.Millisecond)
		}
		return false
	}
	if progress != nil {
		progress(fmt.Sprintf("正在断开 %s (%s) 的连接（经配置文件热重载）…", orig.Name, orig.AppID))
	}
	if _, _, err := removeCLIAppsAt(cfgPath, []string{orig.AppID}); err != nil {
		return err
	}
	if !waitPresent(false) {
		_ = insertCLIAppAt(cfgPath, idx, orig)
		return configErr("等待断开连接超时，已把应用恢复到配置文件；请用 `socket2hook status` 查看状态，或用 `socket2hook restart` 重启整个服务")
	}
	if progress != nil {
		progress("已断开，正在重新连接…")
	}
	if err := insertCLIAppAt(cfgPath, idx, orig); err != nil {
		return fmt.Errorf("写回应用配置失败: %w（请用 `socket2hook apps add ...` 手动恢复）", err)
	}
	if !waitPresent(true) {
		return configErr("应用已写回配置文件，但等待重新连接超时；请用 `socket2hook status` 和 `socket2hook logs` 查看")
	}
	if progress != nil {
		progress(fmt.Sprintf("已重启 %s (%s) 的连接", orig.Name, orig.AppID))
	}
	return nil
}

func runAppsRestart(argv []string, _ io.Reader) int {
	if hasAnyHelp(argv) {
		fmt.Fprint(os.Stdout, appsUsageText+"\n")
		return 0
	}
	mf, err := parseAppsFlags(argv, []string{"app-id"}, nil)
	if err != nil {
		return manageErr(err, appsUsageText)
	}
	sel, err := selectorFrom(mf)
	if err != nil {
		return manageErr(err, appsUsageText)
	}
	if len(mf.args) > 1 {
		return manageErr(&usageError{msg: "apps restart 只接受一个应用选择器"}, appsUsageText)
	}
	ctxPaths := resolveStatePaths(mf.getOr("pidfile", ""), mf.getOr("logfile", ""), mf.getOr("statusfile", ""))
	cfgPath := resolveManageConfig(mf.getOr("config", ""))
	progress := func(msg string) {
		if mf.getBool("json") {
			fmt.Fprintln(os.Stderr, msg)
		} else {
			fmt.Println(msg)
		}
	}
	if err := restartCLIAppLive(ctxPaths, cfgPath, sel, 12*time.Second, progress); err != nil {
		return manageErr(err, appsUsageText)
	}
	if mf.getBool("json") {
		_ = printJSON(map[string]any{"action": "restart", "selector": sel, "config_path": cfgPath})
	}
	return 0
}

// setCLIAppsDisabledAt 把指定应用（或全部应用）的 disabled 状态写回配置文件。
// 选择器全部解析成功才写入；已是目标状态的应用不重复写入，changed 仅含实际变更的应用。
func setCLIAppsDisabledAt(path string, selectors []string, all bool, disabled bool) (changed []appConfig, cfg managedConfig, err error) {
	cfg, err = loadManagedConfigAt(path)
	if err != nil {
		return nil, cfg, err
	}
	if all && len(selectors) > 0 {
		return nil, cfg, &usageError{msg: "不能同时指定 --all 与应用选择器"}
	}
	if !all && len(selectors) == 0 {
		return nil, cfg, &usageError{msg: "缺少应用选择器（app_id 或名称），可用 `socket2hook apps list` 查看"}
	}
	targetIDs := map[string]bool{}
	if !all {
		for _, sel := range selectors {
			idx, ferr := findCLIAppIndex(cfg.Apps, sel)
			if ferr != nil {
				return nil, cfg, ferr
			}
			targetIDs[cfg.Apps[idx].AppID] = true
		}
	}
	next := append([]appConfig(nil), cfg.Apps...)
	for i := range next {
		if !all && !targetIDs[next[i].AppID] {
			continue
		}
		if next[i].Disabled == disabled {
			continue
		}
		next[i] = deepCopyApp(next[i])
		next[i].Disabled = disabled
		changed = append(changed, deepCopyApp(next[i]))
	}
	if len(changed) == 0 {
		return nil, cfg, nil
	}
	if serr := saveManagedApps(path, next, cfg.Opts); serr != nil {
		return nil, cfg, fmt.Errorf("写入配置文件失败: %w", serr)
	}
	cfg.Apps = next
	cfg.Exists = true
	return changed, cfg, nil
}

func runAppsSetDisabled(argv []string, _ io.Reader, disabled bool) int {
	if hasAnyHelp(argv) {
		fmt.Fprint(os.Stdout, appsUsageText+"\n")
		return 0
	}
	mf, err := parseAppsFlags(argv, []string{"app-id"}, []string{"all"})
	if err != nil {
		return manageErr(err, appsUsageText)
	}
	all := mf.getBool("all")
	selectors := append([]string(nil), mf.args...)
	if v, ok := mf.get("app-id"); ok {
		selectors = append(selectors, v)
	}
	action := "connect"
	verb := "连接"
	if disabled {
		action = "disconnect"
		verb = "断开"
	}
	if all && len(selectors) > 0 {
		return manageErr(&usageError{msg: "不能同时指定 --all 与应用选择器"}, appsUsageText)
	}
	if !all && len(selectors) == 0 {
		return manageErr(&usageError{msg: fmt.Sprintf("缺少应用选择器（app_id 或名称）；也可用 --all 对所有应用执行%s", verb)}, appsUsageText)
	}
	ctx, err := loadManageContext(mf)
	if err != nil {
		return manageErr(err, appsUsageText)
	}
	changed, afterCfg, err := setCLIAppsDisabledAt(ctx.ConfigPath, selectors, all, disabled)
	if err != nil {
		return manageErr(err, appsUsageText)
	}
	if mf.getBool("json") {
		views := make([]appView, 0, len(changed))
		for _, a := range changed {
			views = append(views, viewFromApp(a, nil))
		}
		payload := map[string]any{
			"action": action, "config_path": ctx.ConfigPath, "running": ctx.Info.Running,
			"apps": views, "note": hotReloadNote(ctx.Info, ctx.ConfigPath),
		}
		if all {
			payload["all"] = true
		}
		_ = printJSON(payload)
		return 0
	}
	if len(changed) == 0 {
		if len(ctx.Cfg.Apps) == 0 {
			fmt.Println("配置中没有应用，无需操作")
			return 0
		}
		if disabled {
			fmt.Println("所选应用都已处于断开状态（未写文件）")
		} else {
			fmt.Println("所选应用都已处于启用状态（未写文件）")
		}
		return 0
	}
	for _, a := range changed {
		if disabled {
			fmt.Printf("已断开应用 %s (%s)（保留配置，不再建立长连接）\n", a.Name, a.AppID)
		} else {
			fmt.Printf("已连接应用 %s (%s)（将重新建立长连接）\n", a.Name, a.AppID)
		}
	}
	fmt.Printf("配置文件: %s（共 %d 个应用）\n", ctx.ConfigPath, len(afterCfg.Apps))
	fmt.Println(hotReloadNote(ctx.Info, ctx.ConfigPath))
	return 0
}

// ---------- config 子命令 ----------

func runConfig(argv []string) int {
	return runConfigWithIO(argv, os.Stdin)
}

func runConfigWithIO(argv []string, stdin io.Reader) int {
	if len(argv) == 0 {
		fmt.Fprint(os.Stdout, configUsageText+"\n")
		return 0
	}
	sub := argv[0]
	if strings.HasPrefix(sub, "-") && hasAnyHelp(argv) {
		fmt.Fprint(os.Stdout, configUsageText+"\n")
		return 0
	}
	switch sub {
	case "path":
		return runConfigPath(argv[1:], stdin)
	case "validate", "check":
		return runConfigValidate(argv[1:], stdin)
	case "init":
		return runConfigInit(argv[1:], stdin)
	case "edit":
		return runConfigEdit(argv[1:], stdin)
	case "show", "list":
		return runAppsList(argv[1:], stdin)
	case "--help", "-h", "help":
		fmt.Fprint(os.Stdout, configUsageText+"\n")
		return 0
	default:
		fmt.Fprintf(os.Stderr, "错误: 未知 config 子命令 %q\n\n%s\n", sub, configUsageText)
		return 2
	}
}

func runConfigPath(argv []string, _ io.Reader) int {
	if hasAnyHelp(argv) {
		fmt.Fprint(os.Stdout, configUsageText+"\n")
		return 0
	}
	mf, err := parseManageFlags(argv, []string{"config"}, []string{"json"})
	if err != nil {
		return manageErr(err, configUsageText)
	}
	if len(mf.args) > 0 {
		return manageErr(&usageError{msg: "config path 不接受位置参数"}, configUsageText)
	}
	p := resolveManageConfig(mf.getOr("config", ""))
	if mf.getBool("json") {
		_, exists := resolveConfigPath(mf.getOr("config", ""))
		_ = printJSON(map[string]any{"config_path": p, "exists": exists})
		return 0
	}
	fmt.Println(p)
	return 0
}

func runConfigValidate(argv []string, _ io.Reader) int {
	if hasAnyHelp(argv) {
		fmt.Fprint(os.Stdout, configUsageText+"\n")
		return 0
	}
	mf, err := parseManageFlags(argv, []string{"config"}, []string{"json"})
	if err != nil {
		return manageErr(err, configUsageText)
	}
	if len(mf.args) > 1 {
		return manageErr(&usageError{msg: "config validate 只接受至多一个配置文件路径"}, configUsageText)
	}
	explicit := mf.getOr("config", "")
	if len(mf.args) == 1 && explicit == "" {
		explicit = mf.args[0]
	}
	path := resolveManageConfig(explicit)
	apps, _, err := loadConfigFileMode(path, false)
	if err != nil {
		if mf.getBool("json") {
			_ = printJSON(map[string]any{"valid": false, "config_path": path, "error": err.Error()})
			return 1
		}
		fmt.Fprintf(os.Stderr, "配置无效: %v\n", err)
		if _, serr := os.Stat(path); serr != nil && os.IsNotExist(serr) {
			fmt.Fprintln(os.Stderr, "提示：可用 `socket2hook config init` 创建配置文件，或 `socket2hook apps add ...` 添加第一个应用")
		}
		return 1
	}
	if mf.getBool("json") {
		_ = printJSON(map[string]any{"valid": true, "config_path": path, "apps": buildAppViews(apps, nil)})
		return 0
	}
	fmt.Printf("配置有效: %s（共 %d 个应用）\n", path, len(apps))
	for _, a := range apps {
		fmt.Printf("  - %s (%s) -> %s [%s]\n", a.Name, a.AppID, maskURL(a.TargetURL), a.Domain)
	}
	return 0
}

// initConfigPath 决定 init 的落盘路径：显式 > 环境变量 > 当前目录（存在配置时优先）
// > 家目录（存在配置时优先）> 当前目录（新建时的默认落点，便于项目内使用）。
func initConfigPath(explicit string) string {
	if explicit != "" {
		if abs, err := filepath.Abs(explicit); err == nil {
			return abs
		}
		return explicit
	}
	if v := os.Getenv("SOCKET2HOOK_CONFIG"); v != "" {
		if abs, err := filepath.Abs(v); err == nil {
			return abs
		}
		return v
	}
	cwd, _ := os.Getwd()
	local := filepath.Join(cwd, "socket2hook.config.json")
	if _, err := os.Stat(local); err == nil {
		return local
	}
	home, _ := os.UserHomeDir()
	homePath := filepath.Join(home, ".socket2hook", "socket2hook.config.json")
	if _, err := os.Stat(homePath); err == nil {
		return homePath
	}
	return local
}

// promptInitApp 交互式询问并构建一个应用（供 config init 无标志模式与测试）。
func promptInitApp(r io.Reader, w io.Writer) (appConfig, error) {
	br := bufio.NewReader(r)
	ask := func(label, def string) (string, error) {
		if def != "" {
			fmt.Fprintf(w, "%s [%s]: ", label, def)
		} else {
			fmt.Fprintf(w, "%s: ", label)
		}
		line, err := readLineFrom(br)
		if err != nil && line == "" {
			return "", fmt.Errorf("已取消（输入结束）")
		}
		line = strings.TrimSpace(line)
		if line == "" {
			return def, nil
		}
		return line, nil
	}
	appID, err := ask("App ID（cli_ 开头）", "")
	if err != nil {
		return appConfig{}, err
	}
	if appID == "" {
		return appConfig{}, configErr("未输入 App ID，已取消创建")
	}
	fmt.Fprintln(w, "App Secret（在飞书开发者后台「凭证与基础信息」中获取；输入时将回显，请注意遮挡）:")
	secret, err := ask("App Secret", "")
	if err != nil {
		return appConfig{}, err
	}
	if secret == "" {
		return appConfig{}, configErr("未输入 App Secret，已取消创建")
	}
	target, err := ask("目标 Webhook URL（如 http://127.0.0.1:8080/feishu/webhook）", "")
	if err != nil {
		return appConfig{}, err
	}
	if target == "" {
		return appConfig{}, configErr("未输入目标 Webhook URL，已取消创建")
	}
	name, err := ask("名称（可选，留空默认为 App ID）", "")
	if err != nil {
		return appConfig{}, err
	}
	domain, err := ask("开放平台域 feishu/lark", "feishu")
	if err != nil {
		return appConfig{}, err
	}
	raw := rawApp{AppID: &appID, AppSecret: &secret, TargetURL: &target, Domain: &domain}
	if name != "" {
		raw.Name = &name
	}
	return validateApp(raw, 0, defaultOptions)
}

func runConfigInit(argv []string, stdin io.Reader) int {
	if hasAnyHelp(argv) {
		fmt.Fprint(os.Stdout, configUsageText+"\n")
		return 0
	}
	mf, err := parseManageFlags(argv,
		[]string{"config", "path", "app-id", "app-secret", "target-url", "name", "domain", "timeout-ms", "retries", "retry-delay-ms", "header", "headers-json", "pidfile", "logfile", "statusfile"},
		[]string{"json", "force", "f", "app-secret-stdin"})
	if err != nil {
		return manageErr(err, configUsageText)
	}
	if len(mf.args) > 0 {
		return manageErr(&usageError{msg: fmt.Sprintf("config init 不接受位置参数: %s", strings.Join(mf.args, " "))}, configUsageText)
	}
	explicit := mf.getOr("config", mf.getOr("path", ""))
	path := initConfigPath(explicit)
	paths := resolveStatePaths(mf.getOr("pidfile", ""), mf.getOr("logfile", ""), mf.getOr("statusfile", ""))
	info := lookupInstance(paths)
	force := mf.getBool("force", "f")
	if _, serr := os.Stat(path); serr == nil && !force {
		if stdinIsTerminal(stdin) {
			if !confirmAction(stdin, os.Stderr, fmt.Sprintf("配置文件已存在: %s，将以单个新应用覆盖它（原内容丢失）。确认？ [y/N]: ", path)) {
				fmt.Fprintln(os.Stderr, "已取消，未做任何修改")
				return 1
			}
		} else {
			return manageErr(configErr("配置文件已存在: %s，如需覆盖请加 --force（覆盖后只含本次创建的应用）", path), configUsageText)
		}
	}
	flagsMode := mf.has("app-id") || mf.has("target-url") || mf.has("app-secret") || mf.getBool("app-secret-stdin") ||
		mf.has("name") || mf.has("domain") || mf.has("timeout-ms") || mf.has("retries") || mf.has("header")
	var app appConfig
	if flagsMode {
		appID, hasID := mf.get("app-id")
		target, hasTarget := mf.get("target-url")
		secret, hasSecret, serr := resolveSecretFlag(mf, stdin)
		if serr != nil {
			return manageErr(serr, configUsageText)
		}
		missing := []string{}
		if !hasID {
			missing = append(missing, "--app-id")
		}
		if !hasSecret {
			missing = append(missing, "--app-secret/--app-secret-stdin")
		}
		if !hasTarget {
			missing = append(missing, "--target-url")
		}
		if len(missing) > 0 {
			return manageErr(&usageError{msg: fmt.Sprintf("config init 带应用标志时三项必填，缺少: %s", strings.Join(missing, ", "))}, configUsageText)
		}
		timeout, retries, retryDelay, ierr := appIntsFromFlags(mf)
		if ierr != nil {
			return manageErr(ierr, configUsageText)
		}
		headers, herr := parseHeaderFlags(mf)
		if herr != nil {
			return manageErr(herr, configUsageText)
		}
		raw := rawApp{AppID: &appID, AppSecret: &secret, TargetURL: &target, Headers: headers, TimeoutMs: timeout, Retries: retries, RetryDelayMs: retryDelay}
		if v, ok := mf.get("name"); ok {
			raw.Name = &v
		}
		if v, ok := mf.get("domain"); ok {
			raw.Domain = &v
		}
		a, verr := validateApp(raw, 0, defaultOptions)
		if verr != nil {
			return manageErr(verr, configUsageText)
		}
		app = a
	} else {
		a, perr := promptInitApp(stdin, os.Stderr)
		if perr != nil {
			return manageErr(perr, configUsageText)
		}
		app = a
	}
	if werr := saveManagedApps(path, []appConfig{app}, defaultOptions); werr != nil {
		return manageErr(fmt.Errorf("写入配置文件失败: %w", werr), configUsageText)
	}
	if mf.getBool("json") {
		_ = printJSON(map[string]any{
			"action": "init", "config_path": path, "app": viewFromApp(app, nil),
			"running": info.Running, "note": hotReloadNote(info, path),
		})
		return 0
	}
	fmt.Printf("已创建配置文件: %s（权限 0600）\n", path)
	fmt.Printf("  应用: %s (%s) -> %s [%s]\n", app.Name, app.AppID, maskURL(app.TargetURL), app.Domain)
	fmt.Println(hotReloadNote(info, path))
	return 0
}

func runConfigEdit(argv []string, _ io.Reader) int {
	if hasAnyHelp(argv) {
		fmt.Fprint(os.Stdout, configUsageText+"\n")
		return 0
	}
	mf, err := parseManageFlags(argv, []string{"config", "pidfile", "logfile", "statusfile", "editor"}, []string{"json"})
	if err != nil {
		return manageErr(err, configUsageText)
	}
	if len(mf.args) > 0 {
		return manageErr(&usageError{msg: "config edit 不接受位置参数"}, configUsageText)
	}
	path := resolveManageConfig(mf.getOr("config", ""))
	if _, serr := os.Stat(path); serr != nil {
		fmt.Fprintf(os.Stderr, "配置文件不存在: %s\n提示：先用 `socket2hook config init` 或 `socket2hook apps add ...` 创建\n", path)
		return 1
	}
	editor := mf.getOr("editor", "")
	if editor == "" {
		editor = os.Getenv("EDITOR")
	}
	if editor == "" {
		editor = os.Getenv("VISUAL")
	}
	if editor == "" {
		editor = defaultEditorName()
	}
	parts := strings.Fields(editor)
	if len(parts) == 0 {
		fmt.Fprintln(os.Stderr, "错误: 编辑器为空（请设置 EDITOR 或用 --editor 指定）")
		return 2
	}
	cmd := exec.Command(parts[0], append(parts[1:], path)...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		fmt.Fprintf(os.Stderr, "编辑器退出失败: %v（配置文件可能未保存完整）\n", err)
		return 1
	}
	apps, _, verr := loadConfigFileMode(path, true)
	if verr != nil {
		fmt.Fprintf(os.Stderr, "警告：保存后的配置无效，运行中实例仍保持原配置: %v\n请用 `socket2hook config validate` 检查并修复后重新编辑\n", verr)
		return 1
	}
	if len(apps) == 0 {
		fmt.Printf("已保存: %s（当前暂无应用，启动前需至少添加一个应用，可用 `socket2hook apps add ...`）\n", path)
		return 0
	}
	paths := resolveStatePaths(mf.getOr("pidfile", ""), mf.getOr("logfile", ""), mf.getOr("statusfile", ""))
	info := lookupInstance(paths)
	fmt.Printf("配置有效: %s（共 %d 个应用）\n", path, len(apps))
	fmt.Println(hotReloadNote(info, path))
	return 0
}

// ---------- gui / version / help 子命令 ----------

func runGUICommand(argv []string) int {
	if hasAnyHelp(argv) {
		fmt.Fprint(os.Stdout, guiUsageText+"\n")
		return 0
	}
	if len(argv) > 0 {
		fmt.Fprintf(os.Stderr, "错误: gui 不接受参数: %s\n\n%s\n", strings.Join(argv, " "), guiUsageText)
		return 2
	}
	return runGUI()
}

func runVersionCommand(argv []string) int {
	if hasAnyHelp(argv) {
		fmt.Fprint(os.Stdout, versionUsageText+"\n")
		return 0
	}
	for _, a := range argv {
		if a == "--version" || a == "-V" {
			continue
		}
		fmt.Fprintf(os.Stderr, "错误: version 不接受参数: %s\n\n%s\n", a, versionUsageText)
		return 2
	}
	fmt.Println(appVersion)
	return 0
}

func runHelpCommand(argv []string) int {
	if len(argv) == 0 {
		fmt.Fprint(os.Stdout, usageText+"\n")
		return 0
	}
	topic := argv[0]
	if topic == "--help" || topic == "-h" || topic == "help" {
		fmt.Fprint(os.Stdout, helpUsageText+"\n")
		return 0
	}
	text, ok := commandUsageText(topic)
	if !ok {
		fmt.Fprintf(os.Stderr, "错误: 未知命令 %q\n\n%s\n", topic, usageText)
		return 2
	}
	fmt.Println(text)
	return 0
}
