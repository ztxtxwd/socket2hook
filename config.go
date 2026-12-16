package main

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// 配置加载、校验与持久化。
//
// 每个应用必填三项：app_id / app_secret / target_url。
// 可选字段：name（日志与界面标签，默认 app_id）、domain（feishu|lark，默认 feishu）、
// headers（转发时附带的额外请求头，如 Authorization）、timeout_ms、retries、retry_delay_ms。

type configError struct{ msg string }

func (e *configError) Error() string { return e.msg }

func configErr(format string, args ...any) error {
	return &configError{msg: fmt.Sprintf(format, args...)}
}

type options struct {
	Verbose      bool
	TimeoutMs    int
	Retries      int
	RetryDelayMs int
}

var defaultOptions = options{Verbose: false, TimeoutMs: 10_000, Retries: 2, RetryDelayMs: 1_000}

// appConfig 是归一化后的应用配置（默认值已填充），也是进程内唯一表示。
type appConfig struct {
	AppID        string            `json:"app_id"`
	AppSecret    string            `json:"app_secret"`
	TargetURL    string            `json:"target_url"`
	Name         string            `json:"name"`
	Domain       string            `json:"domain"`
	Headers      map[string]string `json:"headers,omitempty"`
	TimeoutMs    int               `json:"timeout_ms"`
	Retries      int               `json:"retries"`
	RetryDelayMs int               `json:"retry_delay_ms"`
	// Disabled 为 true 时保留配置但不建立长连接（界面/CLI 的「断开连接」）。
	Disabled bool `json:"disabled,omitempty"`
}

// canonicalKey 用于比较两个归一化配置是否等价（map 键序由 encoding/json 排序，稳定）。
func (a appConfig) canonical() string {
	b, _ := json.Marshal(a)
	return string(b)
}

// rawApp 是配置文件/参数中的原始形态。
type rawApp struct {
	AppID        *string           `json:"app_id"`
	AppSecret    *string           `json:"app_secret"`
	TargetURL    *string           `json:"target_url"`
	Name         *string           `json:"name"`
	Domain       *string           `json:"domain"`
	Headers      map[string]string `json:"headers"`
	TimeoutMs    *int              `json:"timeout_ms"`
	Retries      *int              `json:"retries"`
	RetryDelayMs *int              `json:"retry_delay_ms"`
	Disabled     *bool             `json:"disabled"`
}

var appIDPattern = regexp.MustCompile(`^cli_[0-9a-fA-F]{16}$`)

func strPtrEq(p *string, field string) bool { return p != nil && *p != "" }

func validateIntRange(label string, v *int, min, max int) (int, error) {
	if v == nil {
		return 0, nil
	}
	if *v < min || *v > max {
		return 0, configErr("%s 应为 %d–%d 之间的整数，实际: %d", label, min, max, *v)
	}
	return *v, nil
}

// validateApp 把 rawApp 归一化为 appConfig；base 为全局默认值（0 值字段表示未指定、用内置默认）。
func validateApp(raw rawApp, index int, base options) (appConfig, error) {
	label := fmt.Sprintf("apps[%d]", index)

	missing := []string{}
	if !strPtrEq(raw.AppID, "app_id") {
		missing = append(missing, "app_id")
	}
	if !strPtrEq(raw.AppSecret, "app_secret") {
		missing = append(missing, "app_secret")
	}
	if !strPtrEq(raw.TargetURL, "target_url") {
		missing = append(missing, "target_url")
	}
	if len(missing) > 0 {
		present := []string{}
		if raw.AppID != nil {
			present = append(present, "app_id")
		}
		if raw.AppSecret != nil {
			present = append(present, "app_secret")
		}
		if raw.TargetURL != nil {
			present = append(present, "target_url")
		}
		if raw.Name != nil {
			present = append(present, "name")
		}
		if raw.Domain != nil {
			present = append(present, "domain")
		}
		if raw.Headers != nil {
			present = append(present, "headers")
		}
		if raw.TimeoutMs != nil {
			present = append(present, "timeout_ms")
		}
		if raw.Retries != nil {
			present = append(present, "retries")
		}
		if raw.RetryDelayMs != nil {
			present = append(present, "retry_delay_ms")
		}
		if raw.Disabled != nil {
			present = append(present, "disabled")
		}
		return appConfig{}, configErr("%s 缺少必填字段 %s（已有字段: %s；必填字段为 app_id、app_secret、target_url）",
			label, strings.Join(missing, ", "), orNone(present))
	}

	appID := *raw.AppID
	if !appIDPattern.MatchString(appID) {
		return appConfig{}, configErr("%s.app_id 格式不正确: %s，应为 cli_ 开头跟 16 位十六进制字符，可在飞书开发者后台「凭证与基础信息」中查看",
			label, strconvQuote(appID))
	}
	secret := *raw.AppSecret
	if strings.TrimSpace(secret) == "" {
		return appConfig{}, configErr("%s.app_secret 应为非空字符串", label)
	}

	u, err := url.Parse(*raw.TargetURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return appConfig{}, configErr("%s.target_url 不是合法 URL: %s", label, strconvQuote(*raw.TargetURL))
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return appConfig{}, configErr("%s.target_url 仅支持 http/https，实际协议: %s", label, u.Scheme)
	}

	name := appID
	if raw.Name != nil {
		if strings.TrimSpace(*raw.Name) == "" {
			return appConfig{}, configErr("%s.name 应为非空字符串", label)
		}
		name = *raw.Name
	}

	domain := "feishu"
	if raw.Domain != nil {
		domain = strings.ToLower(strings.TrimSpace(*raw.Domain))
		if domain != "feishu" && domain != "lark" {
			return appConfig{}, configErr("%s.domain 仅支持 feishu 或 lark，实际: %s", label, strconvQuote(*raw.Domain))
		}
	}

	headers := map[string]string{}
	for k, v := range raw.Headers {
		headers[k] = v
	}

	timeoutMs := firstNonZero(base.TimeoutMs, defaultOptions.TimeoutMs)
	if v, err := validateIntRange(label+".timeout_ms", raw.TimeoutMs, 100, 600_000); err != nil {
		return appConfig{}, err
	} else if raw.TimeoutMs != nil {
		timeoutMs = v
	}
	retries := base.Retries
	// base.Retries 的 0 是合法的显式值（如 CLI --retries 0），用指针无法从这里区分，
	// 调用方通过 baseOptionsFromCLI 的哨兵处理（见 cli.go 的 applyCLIOverrides）。
	if v, err := validateIntRange(label+".retries", raw.Retries, 0, 10); err != nil {
		return appConfig{}, err
	} else if raw.Retries != nil {
		retries = v
	}
	retryDelay := firstNonZero(base.RetryDelayMs, defaultOptions.RetryDelayMs)
	if v, err := validateIntRange(label+".retry_delay_ms", raw.RetryDelayMs, 0, 60_000); err != nil {
		return appConfig{}, err
	} else if raw.RetryDelayMs != nil {
		retryDelay = v
	}
	_ = retries

	disabled := false
	if raw.Disabled != nil {
		disabled = *raw.Disabled
	}

	return appConfig{
		AppID:        appID,
		AppSecret:    secret,
		TargetURL:    u.String(),
		Name:         name,
		Domain:       domain,
		Headers:      headers,
		TimeoutMs:    timeoutMs,
		Retries:      retries,
		RetryDelayMs: retryDelay,
		Disabled:     disabled,
	}, nil
}

func firstNonZero(v, fallback int) int {
	if v != 0 {
		return v
	}
	return fallback
}

func orNone(list []string) string {
	if len(list) == 0 {
		return "(无)"
	}
	return strings.Join(list, ", ")
}

func strconvQuote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// normalizeRawApps 校验一组 rawApp 并检查 app_id 不重复。
// allowEmpty 时空列表合法（表示“当前无应用”：GUI/守护进程可运行并等待热添加），
// 严格模式（start 启动校验）仍要求至少一个应用。
func normalizeRawApps(raws []rawApp, base options) ([]appConfig, error) {
	return normalizeRawAppsMode(raws, base, false)
}

func normalizeRawAppsMode(raws []rawApp, base options, allowEmpty bool) ([]appConfig, error) {
	if len(raws) == 0 {
		if allowEmpty {
			return []appConfig{}, nil
		}
		return nil, configErr("至少需要配置一个应用（apps 为空）")
	}
	apps := make([]appConfig, 0, len(raws))
	seen := map[string]string{}
	for i := range raws {
		app, err := validateApp(raws[i], i, base)
		if err != nil {
			return nil, err
		}
		if prev, dup := seen[app.AppID]; dup {
			return nil, configErr("应用 %s 被重复配置（名称: %s、%s）：同一 app_id 不能建立多个长连接，请删除重复项", app.AppID, prev, app.Name)
		}
		seen[app.AppID] = app.Name
		apps = append(apps, app)
	}
	return apps, nil
}

// normalizeConfigJSON 把任意合法形态的配置 JSON 归一化（严格：至少一个应用）。
// 形态：{"apps":[...], 全局选项...} | [...] | 单个应用对象。
func normalizeConfigJSON(data []byte) ([]appConfig, options, error) {
	return normalizeConfigJSONMode(data, false)
}

func normalizeConfigJSONMode(data []byte, allowEmpty bool) ([]appConfig, options, error) {
	opts := defaultOptions

	var top any
	if err := json.Unmarshal(data, &top); err != nil {
		return nil, opts, configErr("不是合法 JSON: %v", err)
	}

	switch v := top.(type) {
	case []any:
		var raws []rawApp
		if err := json.Unmarshal(data, &raws); err != nil {
			return nil, opts, configErr("apps 解析失败: %v", err)
		}
		apps, err := normalizeRawAppsMode(raws, opts, allowEmpty)
		return apps, opts, err
	case map[string]any:
		if appsRaw, ok := v["apps"]; ok {
			if _, isArr := appsRaw.([]any); !isArr {
				return nil, opts, configErr("配置字段 apps 应为数组")
			}
			var doc struct {
				Apps         []rawApp `json:"apps"`
				Verbose      *bool    `json:"verbose"`
				TimeoutMs    *int     `json:"timeout_ms"`
				Retries      *int     `json:"retries"`
				RetryDelayMs *int     `json:"retry_delay_ms"`
			}
			if err := json.Unmarshal(data, &doc); err != nil {
				return nil, opts, configErr("配置解析失败: %v", err)
			}
			if doc.TimeoutMs != nil {
				if _, err := validateIntRange("配置.timeout_ms", doc.TimeoutMs, 100, 600_000); err != nil {
					return nil, opts, err
				}
				opts.TimeoutMs = *doc.TimeoutMs
			}
			if doc.Retries != nil {
				if _, err := validateIntRange("配置.retries", doc.Retries, 0, 10); err != nil {
					return nil, opts, err
				}
				opts.Retries = *doc.Retries
			}
			if doc.RetryDelayMs != nil {
				if _, err := validateIntRange("配置.retry_delay_ms", doc.RetryDelayMs, 0, 60_000); err != nil {
					return nil, opts, err
				}
				opts.RetryDelayMs = *doc.RetryDelayMs
			}
			if doc.Verbose != nil {
				opts.Verbose = *doc.Verbose
			}
			apps, err := normalizeRawAppsMode(doc.Apps, opts, allowEmpty)
			return apps, opts, err
		}
		var raw rawApp
		if err := json.Unmarshal(data, &raw); err != nil {
			return nil, opts, configErr("应用配置解析失败: %v", err)
		}
		apps, err := normalizeRawAppsMode([]rawApp{raw}, opts, allowEmpty)
		return apps, opts, err
	default:
		return nil, opts, configErr("配置文件顶层应为对象或数组")
	}
}

// resolveConfigPath 统一确定配置文件的默认位置（GUI 与 CLI 共用，保证
// “不管有没有界面”看到的是同一份配置）：
// explicit 非空 > 环境变量 SOCKET2HOOK_CONFIG >
// 当前目录 socket2hook.config.json（存在时） >
// ~/.socket2hook/socket2hook.config.json（存在时）。
// 都不存在时返回最后一个路径作为今后创建/保存的位置，exists=false。
func resolveConfigPath(explicit string) (path string, exists bool) {
	if explicit != "" {
		if _, err := os.Stat(explicit); err == nil {
			return explicit, true
		}
		return explicit, false
	}
	if v := os.Getenv("SOCKET2HOOK_CONFIG"); v != "" {
		if _, err := os.Stat(v); err == nil {
			return v, true
		}
		return v, false
	}
	cwd, _ := os.Getwd()
	local := filepath.Join(cwd, "socket2hook.config.json")
	if _, err := os.Stat(local); err == nil {
		return local, true
	}
	home, _ := os.UserHomeDir()
	def := filepath.Join(home, ".socket2hook", "socket2hook.config.json")
	if _, err := os.Stat(def); err == nil {
		return def, true
	}
	return def, false
}

// loadConfigFile 读取并校验配置文件（严格模式：至少一个应用）；错误信息带路径、不含文件内容。
func loadConfigFile(path string) ([]appConfig, options, error) {
	return loadConfigFileMode(path, false)
}

// loadConfigFileMode 读取配置文件；allowEmpty 时空应用列表合法（热重载/CLI 管理用）。
func loadConfigFileMode(path string, allowEmpty bool) ([]appConfig, options, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, defaultOptions, configErr("无法读取配置文件 %s: %v", path, err)
	}
	apps, opts, err := normalizeConfigJSONMode(data, allowEmpty)
	if err != nil {
		if ce, ok := err.(*configError); ok {
			return nil, opts, configErr("%s: %s", path, ce.msg)
		}
		return nil, opts, err
	}
	return apps, opts, nil
}

// ---- 持久化（GUI/headless 写回配置文件） ----

type persistApp struct {
	AppID        string            `json:"app_id"`
	AppSecret    string            `json:"app_secret"`
	TargetURL    string            `json:"target_url"`
	Name         string            `json:"name,omitempty"`
	Domain       string            `json:"domain,omitempty"`
	Headers      map[string]string `json:"headers,omitempty"`
	TimeoutMs    int               `json:"timeout_ms,omitempty"`
	Retries      *int              `json:"retries,omitempty"`
	RetryDelayMs int               `json:"retry_delay_ms,omitempty"`
	Disabled     bool              `json:"disabled,omitempty"`
}

type persistDoc struct {
	Apps         []persistApp `json:"apps"`
	Verbose      *bool        `json:"verbose,omitempty"`
	TimeoutMs    int          `json:"timeout_ms,omitempty"`
	Retries      *int         `json:"retries,omitempty"`
	RetryDelayMs int          `json:"retry_delay_ms,omitempty"`
}

func toPersistApp(a appConfig) persistApp {
	p := persistApp{
		AppID:     a.AppID,
		AppSecret: a.AppSecret,
		TargetURL: a.TargetURL,
		Headers:   a.Headers,
	}
	if a.Name != a.AppID {
		p.Name = a.Name
	}
	if a.Domain != "" && a.Domain != "feishu" {
		p.Domain = a.Domain
	}
	if len(a.Headers) == 0 {
		p.Headers = nil
	}
	if a.TimeoutMs != defaultOptions.TimeoutMs {
		p.TimeoutMs = a.TimeoutMs
	}
	if a.Retries != defaultOptions.Retries {
		r := a.Retries
		p.Retries = &r
	}
	if a.RetryDelayMs != defaultOptions.RetryDelayMs {
		p.RetryDelayMs = a.RetryDelayMs
	}
	if a.Disabled {
		p.Disabled = true
	}
	return p
}

// writeConfigFile 把当前应用列表原子地写回配置文件（临时文件 + rename，权限 0600）。
// 全局选项沿用 store 中记录的、与默认值不同的部分。
func writeConfigFile(path string, apps []appConfig, opts options) error {
	doc := persistDoc{Apps: make([]persistApp, 0, len(apps))}
	for _, a := range apps {
		doc.Apps = append(doc.Apps, toPersistApp(a))
	}
	if opts.Verbose != defaultOptions.Verbose {
		v := opts.Verbose
		doc.Verbose = &v
	}
	if opts.TimeoutMs != defaultOptions.TimeoutMs {
		doc.TimeoutMs = opts.TimeoutMs
	}
	if opts.Retries != defaultOptions.Retries {
		r := opts.Retries
		doc.Retries = &r
	}
	if opts.RetryDelayMs != defaultOptions.RetryDelayMs {
		doc.RetryDelayMs = opts.RetryDelayMs
	}
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.OpenFile(filepath.Join(dir, ".socket2hook-config.tmp"), os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		os.Remove(tmpName)
		return err
	}
	_ = os.Chmod(path, 0o600)
	return nil
}

// appsFromFlagSequence 把命令行重复标志按出现顺序分组：每出现一次 --app-id 开启一个新应用。
// seq 中 key 不含 --（如 "app-id"、"app-secret"、"target-url"、"name"、"domain"）。
func appsFromFlagSequence(seq []flagKV, base options) ([]appConfig, error) {
	groups := []rawApp{}
	var cur *rawApp
	setStr := func(dst **string, key, value string) error {
		if *dst != nil {
			return configErr("同一应用内 --%s 只能出现一次（第二个 --app-id 表示新应用）", key)
		}
		v := value
		*dst = &v
		return nil
	}
	for _, kv := range seq {
		switch kv.Key {
		case "app-id":
			v := kv.Value
			groups = append(groups, rawApp{AppID: &v})
			cur = &groups[len(groups)-1]
		case "app-secret", "target-url", "name", "domain":
			if cur == nil {
				return nil, configErr("--%s 必须出现在 --app-id 之后（每个应用以 --app-id 开头）", kv.Key)
			}
			var err error
			switch kv.Key {
			case "app-secret":
				err = setStr(&cur.AppSecret, kv.Key, kv.Value)
			case "target-url":
				err = setStr(&cur.TargetURL, kv.Key, kv.Value)
			case "name":
				err = setStr(&cur.Name, kv.Key, kv.Value)
			case "domain":
				err = setStr(&cur.Domain, kv.Key, kv.Value)
			}
			if err != nil {
				return nil, err
			}
		default:
			return nil, configErr("未知标志 --%s", kv.Key)
		}
	}
	return normalizeRawApps(groups, base)
}

type flagKV struct {
	Key   string
	Value string
}

// appFromEnv 环境变量单应用：FEISHU_APP_ID / FEISHU_APP_SECRET / FEISHU_TARGET_URL。
// 三者全未设置返回 (nil, nil)；部分设置报错列出缺失项。
func appFromEnv(getenv func(string) string) (*appConfig, error) {
	id := getenv("FEISHU_APP_ID")
	secret := getenv("FEISHU_APP_SECRET")
	target := getenv("FEISHU_TARGET_URL")
	set := map[string]string{"FEISHU_APP_ID": id, "FEISHU_APP_SECRET": secret, "FEISHU_TARGET_URL": target}
	present := 0
	missing := []string{}
	keys := make([]string, 0, 3)
	for k := range set {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if set[k] != "" {
			present++
		} else {
			missing = append(missing, k)
		}
	}
	if present == 0 {
		return nil, nil
	}
	if len(missing) > 0 {
		return nil, configErr("环境变量已设置 FEISHU_APP_ID/FEISHU_APP_SECRET/FEISHU_TARGET_URL 中的部分项，但缺少 %s：单应用环境变量配置需要三者同时提供", strings.Join(missing, ", "))
	}
	app, err := validateApp(rawApp{AppID: &id, AppSecret: &secret, TargetURL: &target}, 0, defaultOptions)
	if err != nil {
		return nil, err
	}
	return &app, nil
}

// deepCopyApp 防止外部修改进程内的配置（Headers 是引用类型）。
func deepCopyApp(a appConfig) appConfig {
	out := a
	if a.Headers != nil {
		out.Headers = make(map[string]string, len(a.Headers))
		for k, v := range a.Headers {
			out.Headers[k] = v
		}
	}
	return out
}
