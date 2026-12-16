//go:build !cli

// 桌面客户端。`-tags cli` 构建命令行版时排除本文件（见 gui_cli.go），
// 这样 Windows 安装包里的 bin\socket2hook.exe 是控制台程序，
// 在 cmd/PowerShell 里能正常输出、交互并返回退出码。

package main

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/egoist/mygo"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

//go:embed resources/icon.png
var appIconPNG []byte

// 桌面客户端（MyGo 原生 UI）：窗口里管理全部飞书应用——增删改、断开/连接、
// 重启连接、查看连接状态与运行日志；配置自动保存在配置文件中，手动编辑该文件也会热重载。
// 关闭窗口只是隐藏到托盘，应用继续在后台中继；从托盘菜单或点击图标可重新打开。

type appDraft struct {
	existing *appConfig // nil 表示新增
}

type guiApp struct {
	manager   *relayManager
	rootLog   *logger
	logBuf    *logBuffer
	events    *eventBuffer
	opts      options
	storePath string

	win        *mygo.Window
	tray       *mygo.Tray
	ctx        *ui.Context
	trayStatus *mygo.MenuItem
	stopWatch  func()
	stopKeep   func()
	stopStatus func()
	logFile    *os.File
	tickerOnce sync.Once
	// quitting 在真正退出（托盘菜单、Cmd+Q、系统会话结束）期间为 true：
	// 窗口 OnClose 据此放行，否则 PreventDefault 会把整个退出流程取消。
	quitting bool

	appsSig    *ui.Signal[[]appSnapshot]
	selectedID *ui.Signal[string]
	editing    *ui.Signal[*appDraft]
	startupErr string
}

func stateColor(state string) s.Color {
	switch state {
	case relayStateConnected:
		return s.RGBA(22, 163, 74, 1)
	case relayStateConnecting, relayStateReconnecting:
		return s.RGBA(217, 119, 6, 1)
	case relayStateFailed:
		return s.RGBA(220, 38, 38, 1)
	case relayStateDisconnected:
		return s.Palette.TextMuted
	default:
		return s.Palette.TextMuted
	}
}

func formatTime(t *time.Time) string {
	if t == nil {
		return "—"
	}
	return t.Format("01-02 15:04:05")
}

// refresh 把管理器最新状态推到界面信号（须在主线程/处理器/Post 内调用）。
func (g *guiApp) refresh() {
	if g.manager == nil {
		return
	}
	snaps := g.manager.Snapshot()
	g.appsSig.Set(snaps)
	if g.trayStatus != nil {
		connected := 0
		for _, sn := range snaps {
			if sn.State == relayStateConnected {
				connected++
			}
		}
		g.trayStatus.SetLabel(fmt.Sprintf("状态：%d/%d 已连接", connected, len(snaps)))
	}
}

// refreshFromAnyThread 供任意 goroutine 调用：投递到窗口主线程后刷新。
func (g *guiApp) refreshFromAnyThread() {
	if g.ctx != nil {
		g.ctx.Post(func() { g.refresh() })
	}
}

func (g *guiApp) toast(msg string) {
	if g.ctx != nil {
		g.ctx.Toast(msg)
	}
}

func (g *guiApp) summaryText() string {
	snaps := g.appsSig.Get()
	connected := 0
	disconnected := 0
	failed := 0
	for _, sn := range snaps {
		switch sn.State {
		case relayStateConnected:
			connected++
		case relayStateDisconnected:
			disconnected++
		case relayStateFailed:
			failed++
		}
	}
	out := fmt.Sprintf("%d 个应用 · %d 已连接", len(snaps), connected)
	if disconnected > 0 {
		out += fmt.Sprintf(" · %d 已断开", disconnected)
	}
	if failed > 0 {
		out += fmt.Sprintf(" · %d 已终止", failed)
	}
	return out
}

func (g *guiApp) findSnapshot(id string) *appSnapshot {
	for _, sn := range g.appsSig.Peek() {
		if sn.AppID == id {
			s := sn
			return &s
		}
	}
	return nil
}

func (g *guiApp) view() {
	c := ui.Current()
	g.ctx = c

	g.tickerOnce.Do(func() {
		go func() {
			t := time.NewTicker(time.Second)
			defer t.Stop()
			for range t.C {
				if g.ctx != nil {
					g.ctx.Post(func() { g.refresh() })
				}
			}
		}()
	})

	muted := s.TextColor(s.Palette.TextMuted)
	danger := s.TextColor(s.Palette.Danger)

	ui.Column().Style(s.Width(s.Fill), s.Height(s.Fill), s.Padding(18), s.Gap(12)).Children(func() {
		// 顶栏
		ui.Row().Style(s.Gap(12), s.Align(s.Center)).Children(func() {
			ui.Text("socket2hook").Style(s.FontSize(22), s.FontWeight(s.Bold))
			ui.Text("飞书长连接 → Webhook 中继").Style(muted)
			ui.Box().Style(s.Grow(1))
			ui.Text(g.summaryText).Style(muted)
			ui.PrimaryButton("＋ 添加应用").OnClick(func() {
				g.editing.Set(&appDraft{})
			})
		})

		if g.startupErr != "" {
			ui.Text(g.startupErr).Style(danger)
		}
		ui.Text("配置文件："+g.storePath+"（可直接编辑该文件，应用会在秒级内热重载）").Style(muted, s.FontSize(12))

		ui.Box().Style(s.Height(1), s.Background(s.Palette.Border))

		// 主体：左应用列表，右详情
		ui.Row().Style(s.Grow(1), s.Gap(16)).Children(func() {
			ui.Column().Style(s.Width(300), s.Gap(8)).Children(func() {
				ui.Text("应用列表").Style(s.FontWeight(s.Bold))
				ui.ScrollView().Style(s.Grow(1)).Children(func() {
					ui.For(g.appsSig, func(sn appSnapshot) string { return sn.AppID }, func(sn appSnapshot) {
						id := sn.AppID
						selectedStyle := s.Dynamic(func() s.Attr {
							if g.selectedID.Get() == id {
								return s.Background(s.Palette.Surface)
							}
							return s.Attr{}
						})
						ui.Row().Style(s.Gap(10), s.Align(s.Center), s.Padding(10), s.Radius(8), selectedStyle).OnClick(func() {
							g.selectedID.Set(id)
						}).Children(func() {
							ui.Text("●").Style(s.TextColor(stateColor(sn.State)), s.FontSize(14))
							ui.Column().Style(s.Gap(2)).Children(func() {
								ui.Text(sn.Name).Style(s.FontWeight(s.Bold))
								ui.Text(sn.AppID+" · "+maskURL(sn.TargetURL)).Style(muted, s.FontSize(12))
							})
						})
					})
					ui.Text(func() string {
						if len(g.appsSig.Get()) == 0 {
							return "还没有应用。点击「＋ 添加应用」，填写 app_id、app_secret 与目标 Webhook 地址即可开始中继。"
						}
						return ""
					}).Style(muted, s.FontSize(13))
				})
			})

			ui.Column().Style(s.Grow(1), s.Gap(12)).Children(func() {
				ui.Dynamic(func() {
					_ = g.appsSig.Get() // 跟随状态刷新
					id := g.selectedID.Get()
					sn := g.findSnapshot(id)
					if sn == nil {
						ui.Text("从左侧选择一个应用查看详情，或点击「＋ 添加应用」新增。").Style(muted)
						return
					}
					domainLabel := "飞书（open.feishu.cn）"
					if sn.Domain == "lark" {
						domainLabel = "Lark（open.larksuite.com）"
					}
					ui.Column().Style(s.Gap(8)).Children(func() {
						ui.Row().Style(s.Gap(10), s.Align(s.Center)).Children(func() {
							ui.Text(sn.Name).Style(s.FontSize(18), s.FontWeight(s.Bold))
							ui.Text("● " + stateLabel(sn.State)).Style(s.TextColor(stateColor(sn.State)))
						})
						ui.Text("App ID：" + sn.AppID)
						ui.Text("转发目标：" + sn.TargetURL)
						ui.Text("开放平台：" + domainLabel)
						ui.Text(fmt.Sprintf("连接时间：%s", formatTime(sn.ConnectedAt)))
						last := "暂无转发记录"
						if sn.LastEventAt != nil {
							last = fmt.Sprintf("%s · %s", formatTime(sn.LastEventAt), sn.LastEventType)
						}
						ui.Text(fmt.Sprintf("累计转发：%d 次 · 最近一次：%s", sn.EventsForwarded, last))
						if len(sn.Headers) > 0 {
							keys := make([]string, 0, len(sn.Headers))
							for k := range sn.Headers {
								keys = append(keys, k)
							}
							ui.Text("自定义请求头：" + strings.Join(keys, ", ")).Style(muted)
						}
						if sn.LastError != "" {
							ui.Text("最近错误：" + sn.LastError).Style(danger)
						}
						ui.Row().Style(s.Gap(10)).Children(func() {
							ui.PrimaryButton("编辑").OnClick(func() { g.openEditor(sn.AppID) })
							if sn.State == relayStateDisconnected {
								ui.PrimaryButton("连接").OnClick(func() {
									if _, err := g.manager.SetDisabled(sn.AppID, false, true); err != nil {
										g.toast("连接失败: " + err.Error())
										return
									}
									g.refresh()
									g.toast("已连接 " + sn.Name)
								})
							} else {
								ui.Button("断开连接").OnClick(func() {
									if _, err := g.manager.SetDisabled(sn.AppID, true, true); err != nil {
										g.toast("断开失败: " + err.Error())
										return
									}
									g.refresh()
									g.toast("已断开 " + sn.Name + " 的连接")
								})
								ui.Button("重启连接").OnClick(func() {
									if g.manager.Restart(sn.AppID) {
										g.refresh()
										g.toast("已重启 " + sn.Name + " 的连接")
									}
								})
							}
							ui.Button("删除").OnClick(func() { g.confirmDelete(*sn) })
						})
					})
				})
			})
		})

		ui.Box().Style(s.Height(1), s.Background(s.Palette.Border))

		// 日志
		ui.Column().Style(s.Gap(6), s.Height(178)).Children(func() {
			ui.Text("运行日志").Style(s.FontWeight(s.Bold))
			ui.ScrollView().Children(func() {
				ui.Text(func() string {
					_ = g.appsSig.Get()
					lines := g.logBuf.linesTail(300)
					if len(lines) == 0 {
						return "（暂无日志）"
					}
					return strings.Join(lines, "\n")
				}).Style(s.FontSize(12))
			})
		})

		ui.DialogFor(g.editing, g.editDialog)
	})
}

func (g *guiApp) openEditor(appID string) {
	for _, a := range g.manager.Apps() {
		if a.AppID == appID {
			cp := deepCopyApp(a)
			g.editing.Set(&appDraft{existing: &cp})
			return
		}
	}
}

func (g *guiApp) confirmDelete(sn appSnapshot) {
	win := g.win
	go func() {
		res, err := mygo.Dialog.Message(mygo.MessageOptions{
			Parent:             win,
			Type:               mygo.MessageWarning,
			Message:            fmt.Sprintf("删除应用 %s？", sn.Name),
			Detail:             "将断开它的长连接，并从配置文件中移除。此操作无法在界面内撤销（可直接编辑配置文件恢复）。",
			Buttons:            []string{"取消", "删除"},
			DestructiveButtons: []int{1},
		})
		if err != nil || res.Button != 1 {
			return
		}
		if g.ctx != nil {
			g.ctx.Post(func() {
				if g.manager.Remove(sn.AppID, true) {
					if g.selectedID.Peek() == sn.AppID {
						g.selectedID.Set("")
					}
					g.refresh()
					g.toast("已删除 " + sn.Name)
				}
			})
		}
	}()
}

func (g *guiApp) editDialog(d *appDraft, panel ui.Element) {
	isNew := d.existing == nil
	manager := g.manager

	// 信号在创建时即赋初值（视图体内写信号会被框架报告为问题）。
	initName, initAppID, initTarget := "", "", ""
	initDomain := "feishu"
	initTimeout, initRetries, initHeaders := "", "", ""
	if !isNew {
		// validateApp 把 name 缺省填充为 app_id；与 app_id 相同则留空，
		// 避免把默认标签固化进配置文件。
		if d.existing.Name != d.existing.AppID {
			initName = d.existing.Name
		}
		initAppID = d.existing.AppID
		initTarget = d.existing.TargetURL
		initDomain = d.existing.Domain
		if d.existing.TimeoutMs != defaultOptions.TimeoutMs {
			initTimeout = strconv.Itoa(d.existing.TimeoutMs)
		}
		if d.existing.Retries != defaultOptions.Retries {
			initRetries = strconv.Itoa(d.existing.Retries)
		}
		if len(d.existing.Headers) > 0 {
			b, _ := json.MarshalIndent(d.existing.Headers, "", "  ")
			initHeaders = string(b)
		}
	}

	name := ui.NewSignal(initName)
	appID := ui.NewSignal(initAppID)
	secret := ui.NewSignal("")
	target := ui.NewSignal(initTarget)
	domain := ui.NewSignal(initDomain)
	timeout := ui.NewSignal(initTimeout)
	retries := ui.NewSignal(initRetries)
	headers := ui.NewSignal(initHeaders)
	errText := ui.NewSignal("")

	secretPlaceholder := "在飞书开发者后台「凭证与基础信息」中获取"
	if !isNew {
		secretPlaceholder = "已配置（留空表示不修改）"
	}

	save := func() {
		var hdrs map[string]string
		if txt := strings.TrimSpace(headers.Peek()); txt != "" {
			if err := json.Unmarshal([]byte(txt), &hdrs); err != nil {
				errText.Set("自定义请求头应为 JSON 对象: " + err.Error())
				return
			}
		}
		var timeoutPtr, retriesPtr *int
		if txt := strings.TrimSpace(timeout.Peek()); txt != "" {
			n, err := strconv.Atoi(txt)
			if err != nil {
				errText.Set("超时毫秒应为整数")
				return
			}
			timeoutPtr = &n
		}
		if txt := strings.TrimSpace(retries.Peek()); txt != "" {
			n, err := strconv.Atoi(txt)
			if err != nil {
				errText.Set("重试次数应为整数")
				return
			}
			retriesPtr = &n
		}
		idVal := appID.Peek()
		secretVal := secret.Peek()
		if secretVal == "" && !isNew {
			secretVal = d.existing.AppSecret
		}
		nameVal := name.Peek()
		targetVal := target.Peek()
		domainVal := domain.Peek()
		disabledVal := false
		if !isNew {
			// 编辑不应改变该应用当前的断开/连接状态。
			disabledVal = d.existing.Disabled
		}
		raw := rawApp{
			AppID:        &idVal,
			AppSecret:    &secretVal,
			TargetURL:    &targetVal,
			Domain:       &domainVal,
			Headers:      hdrs,
			TimeoutMs:    timeoutPtr,
			Retries:      retriesPtr,
			RetryDelayMs: nil,
			Disabled:     &disabledVal,
		}
		if strings.TrimSpace(nameVal) != "" {
			raw.Name = &nameVal
		}
		app, verr := validateApp(raw, 0, g.opts)
		if verr != nil {
			errText.Set(verr.Error())
			return
		}
		if isNew {
			for _, a := range manager.Apps() {
				if a.AppID == app.AppID {
					errText.Set("该 App ID 已在列表中，请直接选中它进行编辑")
					return
				}
			}
		}
		if _, uerr := manager.Upsert(app, true); uerr != nil {
			errText.Set(uerr.Error())
			return
		}
		g.editing.Set(nil)
		g.refresh()
		g.toast("已保存")
	}

	title := "编辑飞书应用"
	if isNew {
		title = "添加飞书应用"
	}
	panel.Label(title)
	panel.Style(s.Width(500))
	ui.Column().Style(s.Gap(10)).Children(func() {
		ui.Text(title).Style(s.FontSize(16), s.FontWeight(s.Bold))
		ui.TextInput(name).Placeholder("例如：客服机器人").Label("名称（可选，缺省为 App ID）").Style(s.Width(s.Fill))
		ui.TextInput(appID).Placeholder("cli_xxxxxxxxxxxxxxxx").Disabled(!isNew).Label("App ID").Style(s.Width(s.Fill))
		ui.TextInput(secret).Placeholder(secretPlaceholder).Password(ui.NewSignal(true)).Label("App Secret").Style(s.Width(s.Fill))
		ui.TextInput(target).Placeholder("http://127.0.0.1:8080/feishu/webhook").Label("目标 Webhook URL").Style(s.Width(s.Fill))
		ui.Row().Style(s.Gap(10), s.Align(s.Center)).Children(func() {
			ui.Text("开放平台").Style(s.TextColor(s.Palette.TextMuted))
			ui.Select(domain, []string{"feishu", "lark"})
			ui.TextInput(timeout).Placeholder("默认 10000").Label("超时毫秒（可选）").Style(s.Width(170))
			ui.TextInput(retries).Placeholder("默认 2").Label("失败重试次数（可选）").Style(s.Width(170))
		})
		ui.Text("自定义请求头（JSON 对象，可选，例如 Authorization）").Style(s.TextColor(s.Palette.TextMuted), s.FontSize(12))
		ui.TextArea(headers).Placeholder(`{"Authorization": "Bearer ..."}`).Label("自定义请求头").Style(s.Width(s.Fill), s.Height(64))
		ui.Text(errText).Style(s.TextColor(s.Palette.Danger))
		ui.Row().Style(s.Gap(10), s.Justify(s.End)).Children(func() {
			ui.Button("取消").OnClick(func() { g.editing.Set(nil) })
			ui.PrimaryButton("保存").OnClick(save)
		})
	})
}

func (g *guiApp) showMain() {
	if g.win == nil {
		g.openWindow()
		return
	}
	g.win.Restore()
	g.win.Show()
	g.win.Focus()
}

func (g *guiApp) openWindow() {
	win := mygo.NewWindow(mygo.WindowOptions{
		Title:     "socket2hook",
		Width:     1040,
		Height:    700,
		MinWidth:  780,
		MinHeight: 540,
		StateKey:  "main",
		Content:   ui.View(g.view),
	})
	g.win = win
	win.OnClose(func(e *mygo.CloseEvent) {
		// 真正退出时（托盘「退出」、Cmd+Q、系统注销/关机）必须放行，
		// 否则 PreventDefault 会取消 App.Quit() 的整个退出流程。
		if g.quitting {
			return
		}
		e.PreventDefault()
		win.Hide()
	})
}

// resolveGUIConfig 确定桌面客户端的配置文件位置（与终端 CLI 共用同一规则，见 resolveConfigPath）：
// 环境变量 SOCKET2HOOK_CONFIG > 当前目录 socket2hook.config.json >
// ~/.socket2hook/socket2hook.config.json；都不存在时用最后一个作为今后保存的位置。
func resolveGUIConfig() (path string, found bool) {
	return resolveConfigPath("")
}

func runGUI() int {
	logBuf := newLogBuffer(500)
	events := newEventBuffer(200)
	rootLog := newLogger("socket2hook", false, logBuf)

	g := &guiApp{
		rootLog: rootLog,
		logBuf:  logBuf,
		events:  events,
		opts:    defaultOptions,
	}
	g.appsSig = ui.NewSignalFunc([]appSnapshot{}, nil)
	g.selectedID = ui.NewSignal("")
	g.editing = ui.NewSignal[*appDraft](nil)

	mygo.App.OnSecondInstance(func(args []string, workingDir string) {
		rootLog.Info("检测到再次启动，已将已有窗口切到前台")
		g.showMain()
	})
	if !mygo.App.RequestSingleInstanceLock() {
		return 0
	}

	// 配置文件（可能尚不存在，首次保存时创建）
	storePath, found := resolveGUIConfig()
	g.storePath = storePath
	var apps []appConfig
	if found {
		loaded, opts, err := loadConfigFileMode(storePath, true)
		if err != nil {
			g.startupErr = "配置文件加载失败：" + err.Error() + "。已暂不启动任何应用；在下方修复该文件会被自动重载，或在界面中添加应用并保存（将覆盖该文件）。"
			rootLog.Error(g.startupErr)
		} else {
			apps = loaded
			g.opts = opts
		}
	}

	paths := resolveStatePaths("", "", "")
	g.manager = newRelayManager(rootLog, logBuf, events, g.opts.Verbose, nil)
	g.manager.SetStore(storePath, g.opts)

	// GUI 日志同时镜像到日志文件，使终端 `logs` 在桌面模式下也能使用
	// （双击启动的桌面客户端没有终端输出，日志文件是唯一的终端可见日志来源）。
	if f, err := openAppendLogFile(paths.Logfile); err == nil {
		g.logFile = f
		logBuf.setMirror(f)
	} else {
		rootLog.Warn("打开日志文件镜像失败（终端 logs 命令将不可用）: " + err.Error())
	}

	if err := claimPidfile(paths.Pidfile); err != nil {
		g.startupErr = err.Error() + "。已暂不启动任何应用。"
		rootLog.Error(g.startupErr)
	} else {
		deferWatcherStop := func() { removePidfileIfOwn(paths.Pidfile, os.Getpid()) }
		_ = deferWatcherStop
		// 实时状态文件供终端 status/apps 读取（与无界面模式共用）。
		g.stopStatus = startLiveStatusWriter(paths.Statusfile, "gui", storePath, g.manager.Snapshot)
		g.manager.Sync(apps)
		rootLog.Info(fmt.Sprintf("socket2hook v%s 启动，共 %d 个应用", appVersion, len(apps)))
		if found && g.startupErr == "" {
			g.stopWatch = watchConfigFile(storePath, time.Second, 300*time.Millisecond, func() {
				s, _, err := g.manager.SyncFromFile(storePath)
				if err != nil {
					rootLog.Error(fmt.Sprintf("配置文件更新无效，继续使用当前配置: %v", err))
					return
				}
				rootLog.Info("检测到配置变更：" + s.describe())
				g.refreshFromAnyThread()
			})
		} else {
			// 配置文件尚不存在或加载失败时也监听：文件一旦被创建/修复即接管。
			g.stopWatch = watchConfigFile(storePath, time.Second, 300*time.Millisecond, func() {
				s, _, err := g.manager.SyncFromFile(storePath)
				if err != nil {
					return // 触发文件尚不合法：保持现状，等下一次合法写入
				}
				rootLog.Info("配置文件已就绪，应用已同步：" + s.describe())
				g.refreshFromAnyThread()
			})
		}
	}

	g.refresh()

	mygo.App.OnWindowAllClosed(func() {})
	mygo.App.OnActivate(func(hasVisibleWindows bool) {
		if !hasVisibleWindows {
			g.showMain()
		}
	})
	// 退出流程一开始就置位，窗口 OnClose 才会放行；若退出被别处取消则复位。
	mygo.App.OnBeforeQuit(func(e *mygo.QuitEvent) { g.quitting = true })
	mygo.App.OnQuitCanceled(func() { g.quitting = false })
	mygo.App.OnQuit(func() {
		if g.stopWatch != nil {
			g.stopWatch()
		}
		if g.stopStatus != nil {
			g.stopStatus()
		}
		if g.logFile != nil {
			_ = g.logFile.Close()
		}
		if g.stopKeep != nil {
			g.stopKeep()
		}
		g.manager.CloseAll()
		removePidfileIfOwn(paths.Pidfile, os.Getpid())
	})

	mygo.App.WhenReady(func() {
		g.stopKeep = mygo.Power.KeepRunning("保持飞书长连接在后台运行")
		g.openWindow()

		g.trayStatus = &mygo.MenuItem{Label: "状态：…"}
		menu := mygo.NewMenu([]*mygo.MenuItem{
			{Label: "打开 socket2hook", Click: func(item *mygo.MenuItem, win *mygo.Window) { g.showMain() }},
			g.trayStatus,
			mygo.Separator(),
			{Label: "添加应用…", Click: func(item *mygo.MenuItem, win *mygo.Window) {
				g.showMain()
				g.editing.Set(&appDraft{})
			}},
			{ID: "open-at-login", Label: "开机自动启动", Type: mygo.MenuItemCheckbox, Checked: mygo.App.OpenAtLogin(), Click: func(item *mygo.MenuItem, win *mygo.Window) {
				want := !mygo.App.OpenAtLogin()
				if err := mygo.App.SetOpenAtLogin(want); err != nil {
					rootLog.Warn("设置开机自动启动失败: " + err.Error())
					item.SetChecked(!want)
					return
				}
				item.SetChecked(want)
				g.toast("开机自动启动已" + map[bool]string{true: "开启", false: "关闭"}[want])
			}},
			mygo.Separator(),
			{Label: "退出 socket2hook", Click: func(item *mygo.MenuItem, win *mygo.Window) { mygo.App.Quit() }},
		})
		tray, err := mygo.NewTray(mygo.TrayOptions{
			ID:      "main",
			Icon:    appIconPNG,
			ToolTip: "socket2hook — 飞书长连接中继",
			Menu:    menu,
		})
		if err != nil {
			rootLog.Warn("创建托盘图标失败: " + err.Error())
		} else {
			g.tray = tray
			_ = g.tray
			g.refresh()
		}
	})

	if err := mygo.App.Run(); err != nil {
		fmt.Fprintf(os.Stderr, "桌面客户端运行失败: %v\n", err)
		return 1
	}
	return 0
}
