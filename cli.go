package main

import (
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

// 无界面模式的命令行：start（常驻，可 --daemon 后台）、stop、status、restart、logs。
// 无参数启动走桌面客户端（见 app.go）；服务器场景用这里的无界面模式常驻，
// 例如配合 systemd 或 `socket2hook start --daemon --config ...`。

type usageError struct{ msg string }

func (e *usageError) Error() string { return e.msg }

const usageText = `socket2hook — 飞书 WebSocket 长连接 → Webhook 中继

把飞书长连接推送的事件原封不动地 POST 到每个应用配置的 target_url，
使内网服务无需公网地址也能处理飞书事件，支持同时中继多个应用。
每个应用必填 app_id、app_secret、target_url 三项。

用法：

  socket2hook                        启动桌面客户端（MyGo 原生界面）
  socket2hook start [选项]           无界面常驻运行（服务器/systemd 场景）
  socket2hook start --daemon [选项]  在后台以守护进程运行
  socket2hook stop                   停止后台守护进程
  socket2hook status                 查看后台守护进程状态
  socket2hook restart [选项]         重启后台守护进程
  socket2hook logs [-f] [-n 行数]      查看守护进程日志（-f 跟随）

配置来源（三选一）：

  1) 配置文件（--config 指定，或当前目录默认 socket2hook.config.json，
     或环境变量 SOCKET2HOOK_CONFIG）：可随时编辑增删应用并热重载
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
  --pidfile <path>         守护进程 pid 文件路径（默认 ~/.socket2hook/socket2hook.pid）
  --logfile <path>         守护进程日志文件路径（默认 ~/.socket2hook/socket2hook.log）
  --version, -V            显示版本号
  --help, -h               显示本帮助

配置文件示例见仓库中的 socket2hook.config.example.json。`

type startArgs struct {
	Verbose      bool
	ConfigPath   *string
	CliTimeoutMs *int
	CliRetries   *int
	AppSeq       []flagKV
	Daemon       bool
	PidfileOpt   string
	LogfileOpt   string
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
	paths := resolveStatePaths(args.PidfileOpt, args.LogfileOpt)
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
	paths := resolveStatePaths(args.PidfileOpt, args.LogfileOpt)

	if args.Daemon && os.Getenv("SOCKET2HOOK_DAEMON_CHILD") == "" {
		return launchDaemonAndReport(args, filterDaemonFlags(rawArgv))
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
	if len(s.Added) == 0 && len(s.Removed) == 0 && len(s.Restarted) == 0 {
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
	if len(s.Restarted) > 0 {
		parts = append(parts, "重启 "+joinNames(s.Restarted))
	}
	prefix := "应用已同步"
	if initial {
		prefix = "应用已启动"
	}
	log.Info(prefix + "：" + strings.Join(parts, "；"))
}

// ---- stop / status / restart / logs ----

func parsePidfileFlag(argv []string) (pidfileOpt string, logfileOpt string, err error) {
	for i := 0; i < len(argv); i++ {
		a := argv[i]
		flag := a
		inline := ""
		if eq := strings.Index(a, "="); eq >= 0 {
			flag = a[:eq]
			inline = a[eq+1:]
		}
		switch flag {
		case "--pidfile", "--logfile":
			v := inline
			if v == "" {
				if i+1 >= len(argv) {
					return "", "", &usageError{msg: fmt.Sprintf("标志 %s 缺少取值", flag)}
				}
				v = argv[i+1]
				i++
			}
			if flag == "--pidfile" {
				pidfileOpt = v
			} else {
				logfileOpt = v
			}
		default:
			return "", "", &usageError{msg: fmt.Sprintf("未知标志 %s", flag)}
		}
	}
	return pidfileOpt, logfileOpt, nil
}

func runStop(argv []string) int {
	if h, _ := hasHelpOrVersion(argv); h {
		fmt.Println(usageText)
		return 0
	}
	pidfileOpt, logfileOpt, err := parsePidfileFlag(argv)
	if err != nil {
		fmt.Fprintf(os.Stderr, "错误: %v\n", err)
		return 2
	}
	paths := resolveStatePaths(pidfileOpt, logfileOpt)
	report, err := stopService(paths)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		return 1
	}
	fmt.Println(report)
	return 0
}

func runStatus(argv []string) int {
	if h, _ := hasHelpOrVersion(argv); h {
		fmt.Println(usageText)
		return 0
	}
	pidfileOpt, logfileOpt, err := parsePidfileFlag(argv)
	if err != nil {
		fmt.Fprintf(os.Stderr, "错误: %v\n", err)
		return 2
	}
	paths := resolveStatePaths(pidfileOpt, logfileOpt)
	pid, exists, valid := readPidfile(paths.Pidfile)
	switch {
	case !exists:
		fmt.Printf("socket2hook 未在运行（未找到 pidfile: %s）\n", paths.Pidfile)
		return 1
	case !valid:
		fmt.Printf("socket2hook 状态未知（pidfile 内容损坏: %s）\n", paths.Pidfile)
		return 1
	case !pidAlive(pid):
		fmt.Printf("socket2hook 未在运行（pid=%d 已不存在，pidfile: %s）\n", pid, paths.Pidfile)
		return 1
	default:
		fmt.Printf("socket2hook 运行中 (pid=%d)\n", pid)
		fmt.Printf("  进程文件: %s\n", paths.Pidfile)
		fmt.Printf("  日志文件: %s\n", paths.Logfile)
		return 0
	}
}

func runRestart(argv []string) int {
	if h, _ := hasHelpOrVersion(argv); h {
		fmt.Println(usageText)
		return 0
	}
	args, err := parseStartArgs(argv)
	if err != nil {
		if ue, ok := err.(*usageError); ok {
			fmt.Fprintf(os.Stderr, "错误: %v\n\n%s\n", ue.msg, usageText)
			return 2
		}
		fmt.Fprintf(os.Stderr, "错误: %v\n", err)
		return 2
	}
	paths := resolveStatePaths(args.PidfileOpt, args.LogfileOpt)
	if pid, exists, valid := readPidfile(paths.Pidfile); exists && valid && pidAlive(pid) {
		report, err := stopService(paths)
		if err != nil {
			fmt.Fprintf(os.Stderr, "错误: %v\n", err)
			return 1
		}
		fmt.Println(report)
	}
	childArgv := filterDaemonFlags(argv)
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
			fmt.Println(usageText)
			return 0
		default:
			fmt.Fprintf(os.Stderr, "错误: 未知标志 %s\n", a)
			return 2
		}
	}

	paths := resolveStatePaths("", logfileOpt)
	data, err := os.ReadFile(paths.Logfile)
	if err != nil {
		fmt.Fprintf(os.Stderr, "日志文件不存在: %s（服务未以守护方式运行过？）\n", paths.Logfile)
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
		fmt.Println(usageText)
		return 0
	} else if v {
		fmt.Println(appVersion)
		return 0
	}
	args, err := parseStartArgs(argv)
	if err != nil {
		if ue, ok := err.(*usageError); ok {
			fmt.Fprintf(os.Stderr, "错误: %v\n\n%s\n", ue.msg, usageText)
			return 2
		}
		fmt.Fprintf(os.Stderr, "错误: %v\n", err)
		return 2
	}
	return runStart(args, argv)
}
