package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

// 命令行入口：start（常驻，可 --daemon 后台）、stop、status、restart、logs、reload，
// 以及与运行模式无关的 apps/config 终端管理命令（见 manage.go）。
// 无参数（或 gui）启动走桌面客户端（见 app.go）；服务器场景用这里的无界面模式常驻，
// 例如配合 systemd 或 `socket2hook start --daemon --config ...`。

type usageError struct{ msg string }

func (e *usageError) Error() string { return e.msg }

const usageText = `socket2hook — 飞书 WebSocket 长连接 → Webhook 中继

把飞书长连接推送的事件原封不动地 POST 到每个应用配置的 target_url，
使内网服务无需公网地址也能处理飞书事件，支持同时中继多个应用。
每个应用必填 app_id、app_secret、target_url 三项。

不管运行的是桌面客户端还是无界面守护进程，都可以用本 CLI 在终端里完成
全部操作：apps/config 修改同一份配置文件即热重载，status 查看实时状态。

用法：

  socket2hook                        启动桌面客户端（等同 gui）
  socket2hook gui                      启动桌面客户端
  socket2hook start [选项]           无界面常驻运行（服务器/systemd 场景）
  socket2hook start --daemon [选项]  在后台以守护进程运行
  socket2hook stop [--pidfile <path>] [--json]
  socket2hook status [--json]        查看运行状态（含每个应用的实时连接状态）
  socket2hook restart [选项]         重启后台守护进程
  socket2hook logs [-f] [-n 行数]      查看日志（-f 跟随；GUI 与守护进程共用日志文件）
  socket2hook reload                 请求运行中的无界面实例立即重载配置文件
  socket2hook apps [list] [--config <path>] [--json]
                                             列出应用（名称/id/目标/实时状态；不显示密钥）
  socket2hook apps add --app-id <id> --app-secret <secret> --target-url <url> [--name ..] [--domain feishu|lark]
                                             [--timeout-ms ..] [--retries ..] [--retry-delay-ms ..]
                                             [--header <K=V>]... [--app-secret-stdin] [--config <path>]
  socket2hook apps edit <app_id|名称> [--name ..] [--app-secret ..|--app-secret-stdin]
                                             [--target-url ..] [--domain ..] [--timeout-ms ..] [--retries ..]
                                             [--header <K=V>]... [--remove-header <K>]... [--clear-headers]
  socket2hook apps remove <app_id|名称> [...] [--yes] [--config <path>]
  socket2hook apps show <app_id|名称> [--json]
  socket2hook apps restart <app_id|名称>  重启运行中实例的该应用连接（经配置文件热重载完成）
  socket2hook apps disconnect <app_id|名称> [...] | --all [--config <path>] [--json]
                                            断开连接但保留配置（不再建立长连接）
  socket2hook apps connect <app_id|名称> [...] | --all [--config <path>] [--json]
                                            重新连接已断开的应用
  socket2hook config init [--config <path>] [--app-id .. --app-secret .. --target-url ..] [--force]
                                             创建配置文件（不带标志时交互式询问）
  socket2hook config validate [--config <path>] [--json]
                                             校验配置文件（不启动服务即可发现错误）
  socket2hook config path              打印实际使用的配置文件路径
  socket2hook config edit              用 $EDITOR 打开配置文件并在保存后校验
  socket2hook help [命令]              显示帮助（或 <命令> --help）
  socket2hook version                  显示版本号（同 --version）

退出码：0 成功；1 运行/配置错误（未运行、配置无效、应用不存在、重复添加等）；2 用法错误。

配置来源（start，三选一）：

  1) 配置文件（--config 指定 > 环境变量 SOCKET2HOOK_CONFIG >
     当前目录 socket2hook.config.json > ~/.socket2hook/socket2hook.config.json，桌面与无界面共用）
  2) 命令行三标志（重复出现 --app-id 可叠加多个应用）:
       socket2hook start --app-id cli_xxx --app-secret xxx --target-url http://localhost:8080/webhook
  3) 环境变量（单个应用）:
       FEISHU_APP_ID=cli_xxx FEISHU_APP_SECRET=xxx FEISHU_TARGET_URL=http://localhost:8080/webhook socket2hook start

选项（start/restart）:
  --config <path>          配置文件路径
  --app-id <id>            飞书应用 app_id（cli_ 开头）；重复出现表示新应用
  --app-secret <secret>    飞书应用 app_secret（跟随其上一个 --app-id）
  --target-url <url>       该应用的转发目标，如 http://127.0.0.1:8080/feishu/webhook
  --name <name>            该应用的日志标签（可选，默认 app_id）
  --domain <feishu|lark>   该应用的开放平台域（可选，默认 feishu）
  --timeout-ms <n>         单次转发的超时（毫秒，默认 10000）
  --retries <n>            转发失败重试次数（默认 2，指数退避）
  --verbose                输出调试日志（含每个事件的完整内容）
  -d, --daemon             后台守护进程方式运行（仅 Unix；状态文件默认在 ~/.socket2hook/）
  --pidfile <path>         pid 文件路径（默认 ~/.socket2hook/socket2hook.pid）
  --logfile <path>         日志文件路径（默认 ~/.socket2hook/socket2hook.log）
  --statusfile <path>      实时状态文件路径（默认随 pidfile 推导：socket2hook.status.json）
  --version, -V            显示版本号
  --help, -h               显示本帮助

配置文件示例见仓库中的 socket2hook.config.example.json。`

const startUsageText = `用法: socket2hook start [选项]        前台常驻运行（Ctrl+C 优雅退出）
      socket2hook start --daemon [选项] 后台守护运行（仅 Unix）

配置来源（三选一）：--config/环境变量 SOCKET2HOOK_CONFIG/当前目录或 ~/.socket2hook/ 下的
socket2hook.config.json；或 --app-id/--app-secret/--target-url 三标志（--app-id 重复可叠加多应用）；
或环境变量 FEISHU_APP_ID/FEISHU_APP_SECRET/FEISHU_TARGET_URL。

选项:
  --config <path>          配置文件路径
  --app-id <id>            app_id（cli_ 开头）；重复出现表示新应用
  --app-secret <secret>    跟随其上一个 --app-id
  --target-url <url>       转发目标，如 http://127.0.0.1:8080/feishu/webhook
  --name <name>            日志标签（可选，默认 app_id）
  --domain <feishu|lark>   开放平台域（默认 feishu）
  --timeout-ms <n>         单次转发超时毫秒（默认 10000）
  --retries <n>            失败重试次数（默认 2）
  --verbose                调试日志
  -d, --daemon             后台守护（仅 Unix）
  --pidfile <path>         默认 ~/.socket2hook/socket2hook.pid
  --logfile <path>         默认 ~/.socket2hook/socket2hook.log
  --statusfile <path>      默认随 pidfile 推导
  --help, -h               显示本帮助；另可用 apps/config 在终端管理应用与配置`

const stopUsageText = `用法: socket2hook stop [--pidfile <path>] [--logfile <path>] [--statusfile <path>] [--json]
停止 pidfile 指向的运行实例（桌面客户端或守护进程均可，先 SIGTERM 后强制）。`

const statusUsageText = `用法: socket2hook status [--pidfile <path>] [--logfile <path>] [--statusfile <path>] [--json]
显示运行实例的 pid、模式、配置文件与每个应用的实时连接状态（已连接/重连中/已终止、
累计转发次数、最近错误）。--json 输出结构化结果供脚本使用。
未在运行时退出码为 1，运行中为 0。`

const restartUsageText = `用法: socket2hook restart [选项]  先停止已运行实例再以守护方式重新启动；选项同 start --help。
重启单个应用连接请用: socket2hook apps restart <app_id>`

const logsUsageText = `用法: socket2hook logs [-f|--follow] [-n 行数|--lines 行数] [--logfile <path>]
输出日志文件最近行数（默认 100）；桌面客户端与守护进程共用同一日志文件。`

const reloadUsageText = `用法: socket2hook reload [--pidfile <path>] [--statusfile <path>]
向运行中的无界面实例（前台/守护进程）发送 SIGHUP，立即重载配置文件。
桌面客户端与无界面实例都会自动监视配置文件并在保存后热重载，通常无需本命令；
GUI 进程不接受 SIGHUP，本命令不会向 GUI 发送信号。`

const guiUsageText = `用法: socket2hook gui        启动桌面客户端（与不带任何参数等价）
在另一终端可用 apps/config 命令管理同一份配置与查看状态。`

const versionUsageText = `用法: socket2hook version（同 --version / -V），仅输出版本号。`

const helpUsageText = `用法: socket2hook help [命令]
命令: gui start stop status restart logs reload apps config version help。
不带参数显示总帮助；也可用 <命令> --help 查看单命令帮助。`

func commandUsageText(cmd string) (string, bool) {
	switch cmd {
	case "gui", "ui":
		return guiUsageText, true
	case "start":
		return startUsageText, true
	case "stop":
		return stopUsageText, true
	case "status":
		return statusUsageText, true
	case "restart":
		return restartUsageText, true
	case "logs":
		return logsUsageText, true
	case "reload":
		return reloadUsageText, true
	case "apps", "app":
		return appsUsageText, true
	case "config":
		return configUsageText, true
	case "version":
		return versionUsageText, true
	case "help":
		return helpUsageText, true
	}
	return "", false
}

type startArgs struct {
	Verbose       bool
	ConfigPath    *string
	CliTimeoutMs  *int
	CliRetries    *int
	AppSeq        []flagKV
	Daemon        bool
	PidfileOpt    string
	LogfileOpt    string
	StatusfileOpt string
}

func parseStartArgs(argv []string) (startArgs, error) {
	var out startArgs
	takeValue := func(flag, inline string, i int) (string, int, error) {
		if inline != "" || strings.Contains(argv[i], "=") {
			return inline, i, nil
		}
		if i+1 >= len(argv) || strings.HasPrefix(argv[i+1], "--") {
			return "", i, &usageError{msg: fmt.Sprintf("标志 %s 缺少取值", flag)}
		}
		return argv[i+1], i + 1, nil
	}
	for i := 0; i < len(argv); i++ {
		arg := argv[i]
		if arg == "-" || !strings.HasPrefix(arg, "-") {
			return out, &usageError{msg: fmt.Sprintf("无法识别的参数: %s", arg)}
		}
		flag := arg
		inline := ""
		hasInline := false
		if eq := strings.Index(arg, "="); eq >= 0 {
			flag = arg[:eq]
			inline = arg[eq+1:]
			hasInline = true
		}
		_ = hasInline
		switch flag {
		case "--verbose":
			out.Verbose = true
		case "-d", "--daemon":
			out.Daemon = true
		case "--config":
			v, n, err := takeValue(flag, inline, i)
			if err != nil {
				return out, err
			}
			out.ConfigPath = &v
			i = n
		case "--pidfile":
			v, n, err := takeValue(flag, inline, i)
			if err != nil {
				return out, err
			}
			out.PidfileOpt = v
			i = n
		case "--logfile":
			v, n, err := takeValue(flag, inline, i)
			if err != nil {
				return out, err
			}
			out.LogfileOpt = v
			i = n
		case "--statusfile":
			v, n, err := takeValue(flag, inline, i)
			if err != nil {
				return out, err
			}
			out.StatusfileOpt = v
			i = n
		case "--timeout-ms":
			v, n, err := takeValue(flag, inline, i)
			if err != nil {
				return out, err
			}
			num, convErr := strconv.Atoi(v)
			if convErr != nil || num < 100 || num > 600_000 {
				return out, &usageError{msg: fmt.Sprintf("--timeout-ms 应为 100–600000 之间的整数，实际: %s", v)}
			}
			out.CliTimeoutMs = &num
			i = n
		case "--retries":
			v, n, err := takeValue(flag, inline, i)
			if err != nil {
				return out, err
			}
			num, convErr := strconv.Atoi(v)
			if convErr != nil || num < 0 || num > 10 {
				return out, &usageError{msg: fmt.Sprintf("--retries 应为 0–10 之间的整数，实际: %s", v)}
			}
			out.CliRetries = &num
			i = n
		case "--app-id", "--app-secret", "--target-url", "--name", "--domain":
			v, n, err := takeValue(flag, inline, i)
			if err != nil {
				return out, err
			}
			out.AppSeq = append(out.AppSeq, flagKV{Key: strings.TrimPrefix(flag, "--"), Value: v})
			i = n
		default:
			return out, &usageError{msg: fmt.Sprintf("未知标志 %s", flag)}
		}
	}
	return out, nil
}

func hasHelpOrVersion(argv []string) (help, version bool) {
	for _, a := range argv {
		if a == "--help" || a == "-h" {
			help = true
		}
		if a == "--version" || a == "-V" {
			version = true
		}
	}
	return
}

// resolveStartConfig 按优先级解析应用列表、全局选项与配置来源文件。
func resolveStartConfig(args startArgs) (apps []appConfig, opts options, configPath string, err error) {
	opts = defaultOptions
	if args.CliTimeoutMs != nil {
		opts.TimeoutMs = *args.CliTimeoutMs
	}
	if args.CliRetries != nil {
		opts.Retries = *args.CliRetries
	}
	if args.Verbose {
		opts.Verbose = true
	}

	// 1) 命令行三标志
	if len(args.AppSeq) > 0 {
		if args.ConfigPath != nil {
			return nil, opts, "", configErr("--config 与 --app-id/--app-secret/--target-url 不能同时使用，请二选一")
		}
		apps, err := appsFromFlagSequence(args.AppSeq, opts)
		return apps, opts, "", err
	}

	// 2) 配置文件
	cwd, _ := os.Getwd()
	defaultPath := filepath.Join(cwd, "socket2hook.config.json")
	resolved := ""
	if args.ConfigPath != nil {
		resolved = *args.ConfigPath
	} else if v := os.Getenv("SOCKET2HOOK_CONFIG"); v != "" {
		resolved = v
	} else if _, statErr := os.Stat(defaultPath); statErr == nil {
		resolved = defaultPath
	} else if home, herr := os.UserHomeDir(); herr == nil {
		// 与桌面客户端共用 ~/.socket2hook/socket2hook.config.json（模式无关，同一份配置）。
		homePath := filepath.Join(home, ".socket2hook", "socket2hook.config.json")
		if _, statErr := os.Stat(homePath); statErr == nil {
			resolved = homePath
		}
	}
	if resolved != "" {
		fileApps, fileOpts, lerr := loadConfigFile(resolved)
		if lerr != nil {
			return nil, opts, "", lerr
		}
		opts = fileOpts
		if args.Verbose {
			opts.Verbose = true
		}
		if args.CliTimeoutMs != nil {
			opts.TimeoutMs = *args.CliTimeoutMs
			for i := range fileApps {
				fileApps[i].TimeoutMs = *args.CliTimeoutMs
			}
		}
		if args.CliRetries != nil {
			opts.Retries = *args.CliRetries
			for i := range fileApps {
				fileApps[i].Retries = *args.CliRetries
			}
		}
		return fileApps, opts, resolved, nil
	}

	// 3) 环境变量单应用
	envApp, err := appFromEnv(os.Getenv)
	if err != nil {
		return nil, opts, "", err
	}
	if envApp != nil {
		if args.CliTimeoutMs != nil {
			envApp.TimeoutMs = *args.CliTimeoutMs
		}
		if args.CliRetries != nil {
			envApp.Retries = *args.CliRetries
		}
		return []appConfig{*envApp}, opts, "", nil
	}

	return nil, opts, "", configErr("未找到配置：请使用 --app-id/--app-secret/--target-url，或提供 %s（可用 --config 指定路径），或设置环境变量 FEISHU_APP_ID / FEISHU_APP_SECRET / FEISHU_TARGET_URL。运行 `socket2hook --help` 查看说明", defaultPath)
}

func filterDaemonFlags(argv []string) []string {
	out := make([]string, 0, len(argv))
	for _, a := range argv {
		if a == "--daemon" || a == "-d" {
			continue
		}
		out = append(out, a)
	}
	return out
}

func launchDaemonAndReport(args startArgs, childArgv []string) int {
	paths := resolveStatePaths(args.PidfileOpt, args.LogfileOpt, args.StatusfileOpt)
	self, err := os.Executable()
	if err != nil {
		fmt.Fprintf(os.Stderr, "错误: 无法定位自身可执行文件: %v\n", err)
		return 1
	}
	pid, err := startDaemon(self, childArgv, paths)
	if err != nil {
		fmt.Fprintf(os.Stderr, "错误: %v\n", err)
		return 1
	}
	fmt.Printf("socket2hook 已在后台启动 (pid=%d)\n", pid)
	fmt.Printf("  日志文件: %s\n", paths.Logfile)
	fmt.Printf("  进程文件: %s\n", paths.Pidfile)
	fmt.Printf("  查看状态: socket2hook status\n")
	fmt.Printf("  停止服务: socket2hook stop\n")
	fmt.Printf("  提示：编辑配置文件或在桌面客户端中增删应用即可热生效，无需重启\n")
	return 0
}

// runStart 执行无界面常驻（--daemon 时先拉起守护子进程后退出）。
// rawArgv 是去掉 "start" 子命令后的原始参数（拉起守护进程时复用）。
func runStart(args startArgs, rawArgv []string) int {
	paths := resolveStatePaths(args.PidfileOpt, args.LogfileOpt, args.StatusfileOpt)

	if args.Daemon && os.Getenv("SOCKET2HOOK_DAEMON_CHILD") == "" {
		// 子进程必须带显式 start 子命令：rawArgv 已去掉 "start"，若其余标志也为空，
		// 裸执行会走桌面客户端入口，在无显示环境下启动失败。
		childArgv := append([]string{"start"}, filterDaemonFlags(rawArgv)...)
		return launchDaemonAndReport(args, childArgv)
	}

	apps, opts, configPath, err := resolveStartConfig(args)
	if err != nil {
		fmt.Fprintf(os.Stderr, "配置错误: %v\n", err)
		return 1
	}

	logBuf := newLogBuffer(500)
	events := newEventBuffer(200)
	rootLog := newLogger("socket2hook", opts.Verbose, logBuf)

	if err := claimPidfile(paths.Pidfile); err != nil {
		rootLog.Error(err.Error())
		return 1
	}
	defer removePidfileIfOwn(paths.Pidfile, os.Getpid())

	exitCh := make(chan int, 1)
	var exited atomic.Bool
	requestExit := func(code int) {
		if exited.CompareAndSwap(false, true) {
			select {
			case exitCh <- code:
			default:
			}
		}
	}

	manager := newRelayManager(rootLog, logBuf, events, opts.Verbose, func() {
		rootLog.Error("所有应用的长连接均已终止，进程退出")
		requestExit(1)
	})
	if configPath != "" {
		manager.SetStore(configPath, opts)
	}

	// 实时状态文件供终端 status/apps 读取（GUI 与无界面模式共用）。
	statusMode := "headless"
	if os.Getenv("SOCKET2HOOK_DAEMON_CHILD") == "1" {
		statusMode = "daemon"
	}
	stopStatus := startLiveStatusWriter(paths.Statusfile, statusMode, configPath, manager.Snapshot)
	defer stopStatus()

	rootLog.Info(fmt.Sprintf("socket2hook v%s 启动，共 %d 个应用", appVersion, len(apps)))
	for _, app := range apps {
		line := fmt.Sprintf("  - %s (%s) -> %s [%s]", app.Name, app.AppID, maskURL(app.TargetURL), app.Domain)
		if app.Retries != defaultOptions.Retries || app.TimeoutMs != defaultOptions.TimeoutMs {
			line += fmt.Sprintf(" timeout=%dms retries=%d", app.TimeoutMs, app.Retries)
		}
		rootLog.Info(line)
	}

	summary := manager.Sync(apps)
	logSyncSummary(rootLog, manager, summary, true)

	var stopWatch func()
	if configPath != "" {
		stopWatch = watchConfigFile(configPath, time.Second, 300*time.Millisecond, func() {
			s, _, err := manager.SyncFromFile(configPath)
			if err != nil {
				rootLog.Error(fmt.Sprintf("配置文件更新无效，继续使用当前配置: %v", err))
				return
			}
			logSyncSummary(rootLog, manager, s, false)
		})
		defer stopWatch()
	} else {
		rootLog.Info("提示：未使用配置文件，如需随时增删应用并热重载，请用 --config 指定配置文件（或使用桌面客户端管理）")
	}

	// 信号：INT/TERM 优雅退出，HUP 重载配置（Unix）。
	sigCh := make(chan os.Signal, 4)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	registerReloadSignal(sigCh)
	var shuttingDown atomic.Bool
	go func() {
		for sig := range sigCh {
			if sig == syscall.SIGHUP {
				if configPath != "" {
					s, _, err := manager.SyncFromFile(configPath)
					if err != nil {
						rootLog.Error(fmt.Sprintf("重载配置失败，继续使用当前配置: %v", err))
					} else {
						rootLog.Info("收到 SIGHUP，已重载配置: " + s.describe())
					}
				}
				continue
			}
			if shuttingDown.CompareAndSwap(false, true) {
				rootLog.Info(fmt.Sprintf("收到 %s，正在关闭所有长连接…", sig.String()))
				requestExit(0)
			} else {
				os.Exit(130)
			}
		}
	}()
	defer signal.Stop(sigCh)

	// 守护子进程就绪回报（fd=3）。
	if os.Getenv("SOCKET2HOOK_DAEMON_CHILD") == "1" {
		f := os.NewFile(3, "ready")
		_, _ = f.WriteString("READY\n")
		_ = f.Close()
	}

	code := <-exitCh
	manager.CloseAll()
	return code
}

func logSyncSummary(log *logger, m *relayManager, s syncSummary, initial bool) {
	if len(s.Added) == 0 && len(s.Removed) == 0 && len(s.Restarted) == 0 &&
		len(s.Disconnected) == 0 && len(s.Connected) == 0 && len(s.Updated) == 0 {
		return
	}
	names := map[string]string{}
	for _, a := range m.Apps() {
		names[a.AppID] = a.Name
	}
	nameOf := func(id string) string {
		if n, ok := names[id]; ok {
			return n
		}
		return id
	}
	joinNames := func(ids []string) string {
		parts := make([]string, len(ids))
		for i, id := range ids {
			parts[i] = nameOf(id)
		}
		return strings.Join(parts, ", ")
	}
	parts := []string{}
	if len(s.Added) > 0 {
		parts = append(parts, "新增 "+joinNames(s.Added))
	}
	if len(s.Removed) > 0 {
		parts = append(parts, "移除 "+joinNames(s.Removed))
	}
	if len(s.Disconnected) > 0 {
		parts = append(parts, "断开 "+joinNames(s.Disconnected))
	}
	if len(s.Connected) > 0 {
		parts = append(parts, "连接 "+joinNames(s.Connected))
	}
	if len(s.Updated) > 0 {
		parts = append(parts, "更新（保持断开） "+joinNames(s.Updated))
	}
	if len(s.Restarted) > 0 {
		parts = append(parts, "重启 "+joinNames(s.Restarted))
	}
	prefix := "应用已同步"
	if initial {
		prefix = "应用已启动"
	}
	log.Info(prefix + "：" + strings.Join(parts, "；"))
}

// ---- stop / status / restart / logs / reload ----

type pidfileFlags struct {
	PidfileOpt    string
	LogfileOpt    string
	StatusfileOpt string
	JSON          bool
}

func (f pidfileFlags) paths() statePaths {
	return resolveStatePaths(f.PidfileOpt, f.LogfileOpt, f.StatusfileOpt)
}

func parsePidfileFlags(argv []string, allowJSON bool) (pidfileFlags, error) {
	var out pidfileFlags
	for i := 0; i < len(argv); i++ {
		a := argv[i]
		flag := a
		inline := ""
		if eq := strings.Index(a, "="); eq >= 0 {
			flag = a[:eq]
			inline = a[eq+1:]
		}
		switch flag {
		case "--pidfile", "--logfile", "--statusfile":
			v := inline
			if v == "" {
				if strings.Contains(a, "=") {
					// --pidfile= 形式取值为空，下方按缺少取值处理
				} else if i+1 >= len(argv) {
					return out, &usageError{msg: fmt.Sprintf("标志 %s 缺少取值", flag)}
				} else {
					v = argv[i+1]
					i++
				}
			}
			if v == "" {
				return out, &usageError{msg: fmt.Sprintf("标志 %s 缺少取值", flag)}
			}
			switch flag {
			case "--pidfile":
				out.PidfileOpt = v
			case "--logfile":
				out.LogfileOpt = v
			case "--statusfile":
				out.StatusfileOpt = v
			}
		case "--json":
			if !allowJSON {
				return out, &usageError{msg: fmt.Sprintf("未知标志 %s", flag)}
			}
			out.JSON = true
		default:
			return out, &usageError{msg: fmt.Sprintf("未知标志 %s", flag)}
		}
	}
	return out, nil
}

func printJSON(v any) int {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		fmt.Fprintf(os.Stderr, "错误: %v\n", err)
		return 1
	}
	fmt.Println(string(data))
	return 0
}

func runStop(argv []string) int {
	if h, _ := hasHelpOrVersion(argv); h {
		fmt.Fprint(os.Stdout, stopUsageText+"\n")
		return 0
	}
	fl, err := parsePidfileFlags(argv, true)
	if err != nil {
		fmt.Fprintf(os.Stderr, "错误: %v\n", err)
		return 2
	}
	paths := fl.paths()
	report, err := stopService(paths)
	if err != nil {
		if fl.JSON {
			_ = printJSON(map[string]any{"stopped": false, "pidfile": paths.Pidfile, "error": err.Error()})
			return 1
		}
		fmt.Fprintf(os.Stderr, "%v\n", err)
		return 1
	}
	if fl.JSON {
		_ = printJSON(map[string]any{"stopped": true, "pid": statusPID(paths), "report": report, "pidfile": paths.Pidfile})
		return 0
	}
	fmt.Println(report)
	return 0
}

func statusPID(paths statePaths) int {
	pid, _, _ := readPidfile(paths.Pidfile)
	return pid
}

// statusReport 是 status 命令的结构化结果（--json 输出与人类可读输出共用）。
type statusReport struct {
	Running    bool       `json:"running"`
	PID        int        `json:"pid,omitempty"`
	Reason     string     `json:"reason,omitempty"`
	Pidfile    string     `json:"pidfile"`
	Logfile    string     `json:"logfile"`
	Statusfile string     `json:"statusfile"`
	Mode       string     `json:"mode,omitempty"`
	ModeLabel  string     `json:"mode_label,omitempty"`
	Version    string     `json:"version,omitempty"`
	ConfigPath string     `json:"config_path,omitempty"`
	StartedAt  *time.Time `json:"started_at,omitempty"`
	UpdatedAt  *time.Time `json:"updated_at,omitempty"`
	Apps       []appView  `json:"apps,omitempty"`
}

// computeStatus 汇总 pidfile + 实时状态文件 + 配置文件，得到运行状态报告。
// 实时状态文件仅在 pid 一致且新鲜时视为有效实时状态；否则只展示配置中的应用。
func computeStatus(paths statePaths) statusReport {
	rep := statusReport{Pidfile: paths.Pidfile, Logfile: paths.Logfile, Statusfile: paths.Statusfile}
	pid, exists, valid := readPidfile(paths.Pidfile)
	switch {
	case !exists:
		rep.Reason = fmt.Sprintf("socket2hook 未在运行（未找到 pidfile: %s）", paths.Pidfile)
		return rep
	case !valid:
		rep.Reason = fmt.Sprintf("socket2hook 状态未知（pidfile 内容损坏: %s）", paths.Pidfile)
		return rep
	case !pidAlive(pid):
		rep.Reason = fmt.Sprintf("socket2hook 未在运行（pid=%d 已不存在，pidfile: %s）", pid, paths.Pidfile)
		return rep
	}
	rep.Running = true
	rep.PID = pid

	live := freshLiveStatus(paths.Statusfile, pid)
	cfgPath := resolveConfigPathMustExist()
	if live != nil {
		rep.Mode = live.Mode
		rep.ModeLabel = modeLabel(live.Mode)
		rep.Version = live.Version
		rep.ConfigPath = live.ConfigPath
		started := live.StartedAt
		rep.StartedAt = &started
		updated := live.UpdatedAt
		rep.UpdatedAt = &updated
		if live.ConfigPath != "" {
			cfgPath = live.ConfigPath
		}
	}
	if cfgPath != "" {
		if apps, _, err := loadConfigFileMode(cfgPath, true); err == nil {
			rep.Apps = buildAppViews(apps, live)
		}
	}
	if live != nil && len(rep.Apps) == 0 && len(live.Apps) > 0 {
		// 配置文件不可读但实时状态可用时，直接用实时快照展示。
		rep.Apps = buildAppViews(nil, live)
	}
	if rep.ConfigPath == "" {
		rep.ConfigPath = cfgPath
	}
	return rep
}

// resolveConfigPathMustExist 返回已存在的配置文件路径，不存在时返回空串。
func resolveConfigPathMustExist() string {
	p, exists := resolveConfigPath("")
	if !exists {
		return ""
	}
	return p
}

func formatStatusHuman(rep statusReport) string {
	if !rep.Running {
		return rep.Reason
	}
	var b strings.Builder
	fmt.Fprintf(&b, "socket2hook 运行中 (pid=%d)\n", rep.PID)
	if rep.Mode != "" {
		fmt.Fprintf(&b, "  模式: %s\n", rep.ModeLabel)
	}
	if rep.Version != "" {
		fmt.Fprintf(&b, "  版本: %s\n", rep.Version)
	}
	fmt.Fprintf(&b, "  进程文件: %s\n", rep.Pidfile)
	fmt.Fprintf(&b, "  日志文件: %s\n", rep.Logfile)
	if rep.ConfigPath != "" {
		fmt.Fprintf(&b, "  配置文件: %s\n", rep.ConfigPath)
	}
	if rep.StartedAt != nil {
		fmt.Fprintf(&b, "  启动时间: %s\n", rep.StartedAt.Format("2006-01-02 15:04:05"))
	}
	if len(rep.Apps) > 0 {
		fmt.Fprintf(&b, "  应用（共 %d 个）:\n", len(rep.Apps))
		for _, av := range rep.Apps {
			line := fmt.Sprintf("    - %s (%s) %s", av.Name, av.AppID, av.StateLabel)
			if av.Live {
				line += fmt.Sprintf(" · 已转发 %d 次", av.EventsForwarded)
			}
			b.WriteString(line + "\n")
			if av.LastError != "" {
				fmt.Fprintf(&b, "      最近错误: %s\n", av.LastError)
			}
		}
	} else if rep.Mode != "" {
		b.WriteString("  应用: 实时状态暂不可用（实例刚启动或配置不可读），可用 `socket2hook apps list` 查看配置中的应用\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

func runStatus(argv []string) int {
	if h, _ := hasHelpOrVersion(argv); h {
		fmt.Fprint(os.Stdout, statusUsageText+"\n")
		return 0
	}
	fl, err := parsePidfileFlags(argv, true)
	if err != nil {
		fmt.Fprintf(os.Stderr, "错误: %v\n", err)
		return 2
	}
	rep := computeStatus(fl.paths())
	if fl.JSON {
		code := 0
		if !rep.Running {
			code = 1
		}
		_ = printJSON(rep)
		return code
	}
	fmt.Println(formatStatusHuman(rep))
	if !rep.Running {
		return 1
	}
	return 0
}

// runReload 向运行中的无界面实例发送 SIGHUP 立即重载配置。
// 安全约束：必须能通过实时状态文件确认对端不是桌面客户端 GUI（GUI 不注册
// SIGHUP 处理器，误发信号会杀死进程；GUI 本就自动监视配置文件，无需本命令）。
func runReload(argv []string) int {
	if h, _ := hasHelpOrVersion(argv); h {
		fmt.Fprint(os.Stdout, reloadUsageText+"\n")
		return 0
	}
	fl, err := parsePidfileFlags(argv, false)
	if err != nil {
		fmt.Fprintf(os.Stderr, "错误: %v\n", err)
		return 2
	}
	paths := fl.paths()
	rep := computeStatus(paths)
	if !rep.Running {
		fmt.Fprintf(os.Stderr, "%s\n", rep.Reason)
		return 1
	}
	if rep.Mode == "gui" {
		fmt.Printf("桌面客户端正在运行 (pid=%d)，它会自动监视配置文件并热重载，未发送信号\n", rep.PID)
		fmt.Println("直接编辑配置文件或用 `socket2hook apps ...` 修改即可在数秒内生效。")
		return 0
	}
	if rep.Mode == "" {
		fmt.Fprintf(os.Stderr, "无法确认运行实例 (pid=%d) 的模式（实时状态文件不可用，旧版本实例？），未发送 SIGHUP。\n", rep.PID)
		fmt.Fprintln(os.Stderr, "编辑配置文件即可触发自动热重载；或先用 `socket2hook status` 确认模式。")
		return 1
	}
	if err := sendReloadSignal(rep.PID); err != nil {
		fmt.Fprintf(os.Stderr, "错误: 发送重载信号失败: %v\n", err)
		return 1
	}
	fmt.Printf("已请求重载配置 (pid=%d, 模式: %s)\n", rep.PID, rep.ModeLabel)
	if rep.ConfigPath != "" {
		fmt.Printf("  配置文件: %s（保存变更也会自动热重载）\n", rep.ConfigPath)
	}
	return 0
}

func runRestart(argv []string) int {
	if h, _ := hasHelpOrVersion(argv); h {
		fmt.Fprint(os.Stdout, restartUsageText+"\n")
		return 0
	}
	args, err := parseStartArgs(argv)
	if err != nil {
		if ue, ok := err.(*usageError); ok {
			fmt.Fprintf(os.Stderr, "错误: %v\n\n%s\n", ue.msg, restartUsageText)
			return 2
		}
		fmt.Fprintf(os.Stderr, "错误: %v\n", err)
		return 2
	}
	paths := resolveStatePaths(args.PidfileOpt, args.LogfileOpt, args.StatusfileOpt)
	if pid, exists, valid := readPidfile(paths.Pidfile); exists && valid && pidAlive(pid) {
		report, err := stopService(paths)
		if err != nil {
			fmt.Fprintf(os.Stderr, "错误: %v\n", err)
			return 1
		}
		fmt.Println(report)
	}
	// 同 runStart：显式带上 start 子命令，避免参数被过滤为空后子进程误入 GUI 模式。
	childArgv := append([]string{"start"}, filterDaemonFlags(argv)...)
	if !args.Daemon {
		childArgv = append(childArgv, "--daemon")
	}
	return launchDaemonAndReport(args, childArgv)
}

func runLogs(argv []string) int {
	lines := 100
	follow := false
	var logfileOpt string
	for i := 0; i < len(argv); i++ {
		a := argv[i]
		switch {
		case a == "-f" || a == "--follow":
			follow = true
		case a == "-n" || a == "--lines":
			if i+1 >= len(argv) {
				fmt.Fprintln(os.Stderr, "错误: 标志 -n 缺少取值")
				return 2
			}
			n, err := strconv.Atoi(argv[i+1])
			if err != nil || n < 0 {
				fmt.Fprintf(os.Stderr, "错误: -n 应为非负整数，实际: %s\n", argv[i+1])
				return 2
			}
			lines = n
			i++
		case strings.HasPrefix(a, "--logfile="):
			logfileOpt = strings.TrimPrefix(a, "--logfile=")
		case a == "--logfile":
			if i+1 >= len(argv) {
				fmt.Fprintln(os.Stderr, "错误: 标志 --logfile 缺少取值")
				return 2
			}
			logfileOpt = argv[i+1]
			i++
		case a == "--help" || a == "-h":
			fmt.Fprint(os.Stdout, logsUsageText+"\n")
			return 0
		default:
			fmt.Fprintf(os.Stderr, "错误: 未知标志 %s\n", a)
			return 2
		}
	}

	paths := resolveStatePaths("", logfileOpt, "")
	data, err := os.ReadFile(paths.Logfile)
	if err != nil {
		// 桌面客户端运行中但日志文件尚不可用（已镜像写的版本通常不会走到这里）。
		if rep := computeStatus(paths); rep.Running && rep.Mode == "gui" {
			fmt.Fprintf(os.Stderr, "桌面客户端正在运行 (pid=%d)，但日志文件不存在: %s\n", rep.PID, paths.Logfile)
			fmt.Fprintln(os.Stderr, "请在客户端窗口底部查看运行日志；重启客户端后日志将同时写入该文件。")
			return 1
		}
		fmt.Fprintf(os.Stderr, "日志文件不存在: %s（服务未运行或未写过日志？先运行 `socket2hook start --daemon` 或桌面客户端）\n", paths.Logfile)
		return 1
	}
	all := strings.Split(string(data), "\n")
	// 末尾换行产生空元素，去掉最后一个空元素
	if len(all) > 0 && all[len(all)-1] == "" {
		all = all[:len(all)-1]
	}
	tail := all
	if len(tail) > lines {
		tail = tail[len(tail)-lines:]
	}
	for _, l := range tail {
		fmt.Println(l)
	}
	if !follow {
		return 0
	}
	offset := int64(len(data))
	for {
		time.Sleep(250 * time.Millisecond)
		f, err := os.Open(paths.Logfile)
		if err != nil {
			continue
		}
		st, _ := f.Stat()
		if st != nil && st.Size() < offset {
			offset = 0 // 文件被截断/轮转
		}
		if st != nil && st.Size() > offset {
			buf := make([]byte, st.Size()-offset)
			if _, err := f.ReadAt(buf, offset); err == nil && len(buf) > 0 {
				fmt.Print(string(buf))
			}
			offset = st.Size()
		}
		f.Close()
	}
}

func runStartCmd(argv []string) int {
	if h, v := hasHelpOrVersion(argv); h {
		fmt.Fprint(os.Stdout, startUsageText+"\n")
		return 0
	} else if v {
		fmt.Println(appVersion)
		return 0
	}
	args, err := parseStartArgs(argv)
	if err != nil {
		if ue, ok := err.(*usageError); ok {
			fmt.Fprintf(os.Stderr, "错误: %v\n\n%s\n", ue.msg, startUsageText)
			return 2
		}
		fmt.Fprintf(os.Stderr, "错误: %v\n", err)
		return 2
	}
	return runStart(args, argv)
}
