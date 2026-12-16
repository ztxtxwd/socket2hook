package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// 飞书长连接客户端（每应用一条连接）：
//  1. 向开放平台拉取长连接地址（POST /callback/ws/endpoint，AppID/AppSecret）；
//  2. 用 wss 连接并周期性发送控制帧 ping，处理服务端 pong 更新重连参数；
//  3. 数据帧按 message_id 分片重组为完整事件后转发到 target_url，并回 ack 帧：
//     成功回 code=200（卡片等需要回包的事件把目标响应体 base64 后放进 data），
//     转发失败回 code=500，飞书将择时重投递；
//  4. 断线后首次重连只做 2 秒以内的抖动并立即重连，之后按 ReconnectInterval
//     退避；服务端下发的 ReconnectCount 只作提示，不作为终止条件，
//     避免一次网络抖动把长连接永久停在“重连中”。
//  5. 活性检测：连接建立后立即发首个 ping，此后按 min(服务端 PingInterval, 20s)
//     发送；每读到一帧就把读取期限续到一个 ping 周期 + 10s，超过期限没有任何
//     入站数据即判定连接已死（断网/休眠/切换 Wi-Fi 造成的半开连接由此自愈）。
//     ping 写失败会主动关闭连接，让读循环退出而不是永远挂住。
//
// 鉴权类错误（如 endpoint 返回非可重试错误码）为终止错误，不再重试。
// endpoint 发现页的错误码中仅 1（system_busy）与 1000040343（internal_error）可重试，
// 与官方 SDK 的处理一致。

const relayStateConnecting = "connecting"
const relayStateConnected = "connected"
const relayStateReconnecting = "reconnecting"
const relayStateFailed = "failed"
const relayStateStopped = "stopped"
const relayStateDisconnected = "disconnected"

const (
	// writeTimeout 单次 WebSocket 写（ping/ack）的期限：连接已死但内核缓冲
	// 仍可写时，WriteMessage 可能长期阻塞。
	writeTimeout = 10 * time.Second
	// maxPingInterval 客户端实际发送 ping 间隔的上限。服务端默认下发 120 秒，
	// 但断网后要等一整个心跳周期才能发现连接已死；压到 20 秒可把发现时间
	// 控制在 30 秒左右，帧本身很小，开销可忽略。
	maxPingInterval = 20 * time.Second
	// firstReconnectJitter 断线后首次重连的最大随机抖动。官方 SDK 用
	// ReconnectNonce（默认 30 秒）错开多实例重连；桌面端只有一个实例，
	// 立即重试收益更大，因此只留 2 秒避免惊群。
	firstReconnectJitter = 2 * time.Second
	// maxReconnectInterval 重试间隔上限：服务端若下发异常大的值，桌面端会
	// 长时间停在“重连中”，这里做个兜底（官方默认 120 秒）。
	maxReconnectInterval = 2 * time.Minute
	// maxReconnectNonce 后续重试抖动上限（官方默认 30 秒）。
	maxReconnectNonce = 30 * time.Second
)

// pongTimeout 每次 ping 之后允许的静默时长：读取期限 = 有效 ping 间隔 + 此值。
// 用变量形式便于测试缩短等待。
var pongTimeout = 10 * time.Second

type relayStats struct {
	State           string    `json:"state"`
	ConnectedAt     time.Time `json:"connected_at,omitempty"`
	LastError       string    `json:"last_error,omitempty"`
	EventsForwarded int64     `json:"events_forwarded"`
	LastEventAt     time.Time `json:"last_event_at,omitempty"`
	LastEventType   string    `json:"last_event_type,omitempty"`
	Fatal           bool      `json:"fatal,omitempty"`
}

type relayHandle interface {
	Start()
	Close()
	Stats() relayStats
}

type wsConfigState struct {
	pingInterval      time.Duration
	reconnectCount    int
	reconnectInterval time.Duration
	reconnectNonce    time.Duration
	serverSeen        bool
}

func defaultWSConfig() wsConfigState {
	return wsConfigState{
		pingInterval:      120 * time.Second,
		reconnectCount:    -1,
		reconnectInterval: 120 * time.Second,
		reconnectNonce:    30 * time.Second,
	}
}

type fragEntry struct {
	sum     int
	parts   [][]byte
	created time.Time
}

type eventMeta struct {
	Header *struct {
		EventType string `json:"event_type"`
		EventID   string `json:"event_id"`
	} `json:"header"`
	Event *struct {
		Type string `json:"type"`
	} `json:"event"`
}

type relay struct {
	app     appConfig
	log     *logger
	events  *eventBuffer
	verbose bool

	httpClient     *http.Client
	discoverClient *http.Client
	dialer         *websocket.Dialer

	// onFatal 在连接因鉴权等不可恢复错误而终止时调用一次。
	// 网络抖动、服务端临时故障一律无限重试，不会触发它。
	onFatal func(appID string, err error)

	// 注入点（测试用）
	forwardFn    func(ctx context.Context, app appConfig, payload []byte) (forwardResult, error)
	writeFrameFn func(b []byte) error
	endpointBase func(app appConfig) string

	mu      sync.Mutex
	writeMu sync.Mutex // 串行化 WebSocket 写（ping 与多条事件的 ack 并发发送）
	stats   relayStats
	wsCfg   wsConfigState
	conn    *websocket.Conn
	frags   map[string]*fragEntry
	cancel  context.CancelFunc
	wg      sync.WaitGroup
}

func newRelay(app appConfig, log *logger, events *eventBuffer, verbose bool, httpClient *http.Client, onFatal func(string, error)) *relay {
	r := &relay{
		app:            app,
		log:            log,
		events:         events,
		verbose:        verbose,
		httpClient:     httpClient,
		discoverClient: &http.Client{Timeout: 15 * time.Second},
		dialer: &websocket.Dialer{
			HandshakeTimeout: 15 * time.Second,
			Proxy:            http.ProxyFromEnvironment,
		},
		onFatal:      onFatal,
		wsCfg:        defaultWSConfig(),
		frags:        map[string]*fragEntry{},
		stats:        relayStats{State: relayStateConnecting},
		endpointBase: feishuEndpointBase,
	}
	r.forwardFn = func(ctx context.Context, a appConfig, payload []byte) (forwardResult, error) {
		return forwardEvent(ctx, a, payload, forwardOpts{client: r.httpClient})
	}
	return r
}

// feishuEndpointBase 返回开放平台根地址；环境变量 SOCKET2HOOK_FEISHU_ENDPOINT
// 可覆盖（主要用于本地测试把发现请求指向本地服务）。
func feishuEndpointBase(app appConfig) string {
	if v := strings.TrimSpace(os.Getenv("SOCKET2HOOK_FEISHU_ENDPOINT")); v != "" {
		return strings.TrimSuffix(v, "/")
	}
	if app.Domain == "lark" {
		return "https://open.larksuite.com"
	}
	return "https://open.feishu.cn"
}

func (r *relay) Start() {
	r.mu.Lock()
	if r.cancel != nil {
		r.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	r.cancel = cancel
	r.mu.Unlock()
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		r.run(ctx)
	}()
}

func (r *relay) Close() {
	r.mu.Lock()
	cancel := r.cancel
	conn := r.conn
	r.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if conn != nil {
		_ = conn.Close()
	}
	r.wg.Wait()
}

func (r *relay) Stats() relayStats {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.stats
}

func (r *relay) setState(state string) {
	r.mu.Lock()
	r.stats.State = state
	r.mu.Unlock()
}

// setLastError 记录最近一次连接/转发错误，界面「最近错误」据此展示。
func (r *relay) setLastError(msg string) {
	r.mu.Lock()
	r.stats.LastError = msg
	r.mu.Unlock()
}

func (r *relay) markFatal(err error) {
	r.mu.Lock()
	r.stats.State = relayStateFailed
	r.stats.Fatal = true
	r.stats.LastError = err.Error()
	r.mu.Unlock()
	r.log.Error(fmt.Sprintf("WebSocket 长连接终止: %s（请检查 app_id/app_secret 与飞书后台长连接配置）", err.Error()))
	if r.onFatal != nil {
		r.onFatal(r.app.AppID, err)
	}
}

type discoverResult struct {
	url       string
	serviceID int64
}

type discoverError struct {
	err       error
	retryable bool
}

// discover 拉取长连接地址与服务端重连参数。
func (r *relay) discover(ctx context.Context) (discoverResult, *discoverError) {
	base := r.endpointBase(r.app)
	endpoint := base + "/callback/ws/endpoint"
	body, _ := json.Marshal(map[string]string{"AppID": r.app.AppID, "AppSecret": r.app.AppSecret})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return discoverResult{}, &discoverError{err: err, retryable: false}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("locale", "zh")
	req.Header.Set("User-Agent", "socket2hook/"+appVersion)

	resp, err := r.discoverClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return discoverResult{}, &discoverError{err: ctx.Err(), retryable: true}
		}
		return discoverResult{}, &discoverError{err: fmt.Errorf("拉取长连接地址失败: %w", err), retryable: true}
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))

	var parsed struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Data struct {
			URL          string `json:"URL"`
			ClientConfig struct {
				PingInterval      int64 `json:"PingInterval"`
				ReconnectCount    int   `json:"ReconnectCount"`
				ReconnectInterval int64 `json:"ReconnectInterval"`
				ReconnectNonce    int64 `json:"ReconnectNonce"`
			} `json:"ClientConfig"`
		} `json:"data"`
	}
	if err := json.Unmarshal(data, &parsed); err != nil {
		return discoverResult{}, &discoverError{err: fmt.Errorf("拉取长连接地址返回不可解析的响应 (HTTP %d)", resp.StatusCode), retryable: true}
	}
	if parsed.Code != 0 {
		msg := parsed.Msg
		if parsed.Code == 1 {
			msg = "system busy"
		}
		retryable := parsed.Code == 1 || parsed.Code == 1000040343
		return discoverResult{}, &discoverError{
			err:       fmt.Errorf("拉取长连接地址失败: code=%d, %s", parsed.Code, msg),
			retryable: retryable,
		}
	}

	cc := parsed.Data.ClientConfig
	r.mu.Lock()
	if cc.PingInterval > 0 {
		r.wsCfg.pingInterval = time.Duration(cc.PingInterval) * time.Second
	}
	r.wsCfg.reconnectCount = cc.ReconnectCount
	if cc.ReconnectInterval > 0 {
		r.wsCfg.reconnectInterval = time.Duration(cc.ReconnectInterval) * time.Second
	}
	if cc.ReconnectNonce > 0 {
		r.wsCfg.reconnectNonce = time.Duration(cc.ReconnectNonce) * time.Second
	}
	r.wsCfg.serverSeen = true
	r.mu.Unlock()

	u, err := url.Parse(parsed.Data.URL)
	if err != nil {
		return discoverResult{}, &discoverError{err: fmt.Errorf("拉取长连接地址返回非法 URL"), retryable: false}
	}
	svc, _ := strconv.ParseInt(u.Query().Get("service_id"), 10, 64)
	return discoverResult{url: parsed.Data.URL, serviceID: svc}, nil
}

func (r *relay) run(ctx context.Context) {
	everConnected := false
	reconnectAttempts := 0

	for {
		if ctx.Err() != nil {
			r.setState(relayStateStopped)
			return
		}
		if everConnected {
			r.setState(relayStateReconnecting)
		} else {
			r.setState(relayStateConnecting)
		}

		res, derr := r.discover(ctx)
		if derr != nil {
			if ctx.Err() != nil {
				r.setState(relayStateStopped)
				return
			}
			if !derr.retryable {
				r.markFatal(derr.err)
				return
			}
			r.log.Warn(derr.err.Error())
			r.setLastError(derr.err.Error())
			if sleepErr := sleepContext(ctx, r.nextReconnectDelay(&reconnectAttempts)); sleepErr != nil {
				r.setState(relayStateStopped)
				return
			}
			continue
		}

		dialCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		conn, _, err := r.dialer.DialContext(dialCtx, res.url, nil)
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				r.setState(relayStateStopped)
				return
			}
			msg := fmt.Sprintf("WebSocket 连接失败: %v", err)
			r.log.Warn(msg)
			r.setLastError(msg)
			if sleepErr := sleepContext(ctx, r.nextReconnectDelay(&reconnectAttempts)); sleepErr != nil {
				r.setState(relayStateStopped)
				return
			}
			continue
		}

		r.mu.Lock()
		r.conn = conn
		r.stats.State = relayStateConnected
		r.stats.ConnectedAt = time.Now()
		r.stats.LastError = ""
		r.mu.Unlock()
		if everConnected {
			r.log.Info("WebSocket 已重新连接")
		} else {
			r.log.Info("WebSocket 长连接已建立，等待事件…")
		}
		everConnected = true
		reconnectAttempts = 0

		readErr := r.serveConn(ctx, conn, res.serviceID)

		r.mu.Lock()
		if r.conn == conn {
			r.conn = nil
		}
		r.mu.Unlock()
		_ = conn.Close()

		if ctx.Err() != nil {
			r.setState(relayStateStopped)
			return
		}
		// 先切到“重连中”再等待退避，避免退避期间界面仍显示“已连接”。
		r.setState(relayStateReconnecting)
		if readErr != nil {
			msg := "WebSocket 连接断开: " + readErr.Error()
			r.log.Warn(msg + "，正在重连…")
			r.setLastError(msg)
		} else {
			r.log.Warn("WebSocket 连接断开，正在重连…")
		}
		if sleepErr := sleepContext(ctx, r.nextReconnectDelay(&reconnectAttempts)); sleepErr != nil {
			r.setState(relayStateStopped)
			return
		}
	}
}

// nextReconnectDelay 计算下一次重连前的等待时长。
//
// 断线后的首次尝试只做 2 秒以内的随机抖动并立即重连，之后每次失败按
// ReconnectInterval 退避（服务端 ReconnectNonce 作为后续抖动上限）。
// ReconnectCount 只作为日志提示，不作为终止条件——桌面客户端必须能从断网、
// 休眠等临时故障中自愈，否则一次网络抖动就可能让长连接永久停在“重连中”。
func (r *relay) nextReconnectDelay(attempts *int) time.Duration {
	*attempts++
	r.mu.Lock()
	cfg := r.wsCfg
	r.mu.Unlock()

	if !cfg.serverSeen {
		// 尚未成功拉取过服务端配置（常见于开机后网络还没就绪）：快速重试。
		return 2*time.Second + jitterDuration(time.Second)
	}

	nonce := cfg.reconnectNonce
	if nonce < 0 {
		nonce = 0
	}
	if nonce > maxReconnectNonce {
		nonce = maxReconnectNonce
	}

	if *attempts == 1 {
		// 首次重连立即进行（只留极短抖动），让网络恢复后一两秒内就能连回。
		return jitterDuration(firstReconnectJitter)
	}

	if cfg.reconnectCount > 0 && *attempts == cfg.reconnectCount+1 {
		r.log.Warn(fmt.Sprintf("已达服务端建议的重连次数 (%d)，继续重试（不做永久终止）…", cfg.reconnectCount))
	}

	base := cfg.reconnectInterval
	if base <= 0 {
		base = 2 * time.Minute
	}
	if base > maxReconnectInterval {
		base = maxReconnectInterval
	}
	if base < time.Second {
		base = time.Second
	}
	return base + jitterDuration(nonce)
}

func jitterDuration(max time.Duration) time.Duration {
	if max <= 0 {
		return 0
	}
	return time.Duration(rand.Float64() * float64(max))
}

// serveConn 读取并处理帧，直到连接断开或读取超时。
// 返回 nil 表示调用方取消；否则返回导致退出的错误。
func (r *relay) serveConn(ctx context.Context, conn *websocket.Conn, serviceID int64) error {
	done := make(chan struct{})
	defer close(done)

	go r.pingLoop(ctx, done, conn, serviceID)

	conn.SetReadLimit(16 << 20)
	for {
		// 断网、休眠或切换 Wi-Fi 后 TCP 可能处于半开状态，ReadMessage 不会
		// 返回任何错误。读取期限保证连接在 2*PingInterval+5s 内没有任何
		// 入站帧（包括 pong）时被判死并进入重连。
		_ = conn.SetReadDeadline(time.Now().Add(r.readTimeout()))
		_, msg, err := conn.ReadMessage()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		f, derr := decodeFrame(msg)
		if derr != nil {
			r.log.Warn(fmt.Sprintf("无法解析长连接帧: %v", derr))
			continue
		}
		switch f.Method {
		case frameMethodControl:
			r.handleControl(f)
		case frameMethodData:
			if payload := r.mergeFragments(f); payload != nil {
				go r.processEvent(ctx, conn, f, payload)
			}
		}
	}
}

// effectivePingInterval 返回实际使用的 ping 间隔：尊重服务端配置，
// 但不超过 maxPingInterval，以便断网后尽快发现连接已死。
func (r *relay) effectivePingInterval() time.Duration {
	r.mu.Lock()
	interval := r.wsCfg.pingInterval
	r.mu.Unlock()
	if interval <= 0 {
		interval = 120 * time.Second
	}
	if interval > maxPingInterval {
		interval = maxPingInterval
	}
	if interval < time.Second {
		interval = time.Second
	}
	return interval
}

// readTimeout 是两次入站数据之间允许的最长静默：一个 ping 周期再加
// pongTimeout。健康连接上服务端会回应每个 ping，因此超过它即判定连接已死。
func (r *relay) readTimeout() time.Duration {
	return r.effectivePingInterval() + pongTimeout
}

// pingLoop 在连接建立后立即发送首个 ping（与官方 SDK 一致），之后按
// 服务端下发的 PingInterval 周期发送。写失败说明连接已不可用，主动关闭
// 连接让读循环退出并进入重连——只退出本循环的话，读循环会永远挂在
// 半开连接上，界面也会一直显示“已连接”。
func (r *relay) pingLoop(ctx context.Context, done <-chan struct{}, conn *websocket.Conn, serviceID int64) {
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-done:
			return
		case <-timer.C:
		}
		ping := &frame{
			Service: int32(serviceID),
			Method:  frameMethodControl,
			Headers: []frameHeader{{Key: "type", Value: "ping"}},
		}
		if err := r.writeFrame(conn, encodeFrame(ping)); err != nil {
			_ = conn.Close()
			return
		}
		timer.Reset(r.effectivePingInterval())
	}
}

func (r *relay) handleControl(f *frame) {
	if f.header("type") != "pong" || len(f.Payload) == 0 {
		return
	}
	var pong struct {
		PingInterval      int64 `json:"PingInterval"`
		ReconnectCount    int   `json:"ReconnectCount"`
		ReconnectInterval int64 `json:"ReconnectInterval"`
		ReconnectNonce    int64 `json:"ReconnectNonce"`
	}
	if err := json.Unmarshal(f.Payload, &pong); err != nil {
		r.log.Warn("无法解析 pong 帧负载")
		return
	}
	r.mu.Lock()
	if pong.PingInterval > 0 {
		r.wsCfg.pingInterval = time.Duration(pong.PingInterval) * time.Second
	}
	r.wsCfg.reconnectCount = pong.ReconnectCount
	if pong.ReconnectInterval > 0 {
		r.wsCfg.reconnectInterval = time.Duration(pong.ReconnectInterval) * time.Second
	}
	if pong.ReconnectNonce > 0 {
		r.wsCfg.reconnectNonce = time.Duration(pong.ReconnectNonce) * time.Second
	}
	r.wsCfg.serverSeen = true
	r.mu.Unlock()
}

// writeFrame 向指定连接写入一帧。写操作串行化并带写超时（连接已死但内核
// 缓冲仍可写时 WriteMessage 可能长期阻塞）。writeFrameFn 为测试注入点。
func (r *relay) writeFrame(conn *websocket.Conn, b []byte) error {
	if r.writeFrameFn != nil {
		return r.writeFrameFn(b)
	}
	if conn == nil {
		return fmt.Errorf("连接不存在")
	}
	r.writeMu.Lock()
	defer r.writeMu.Unlock()
	_ = conn.SetWriteDeadline(time.Now().Add(writeTimeout))
	return conn.WriteMessage(websocket.BinaryMessage, b)
}

// mergeFragments 重组分片消息；完整时返回合并后的 payload，否则返回 nil。
func (r *relay) mergeFragments(f *frame) []byte {
	typ := f.header("type")
	if typ != "event" && typ != "card" {
		return nil
	}
	messageID := f.header("message_id")
	sum, err1 := strconv.Atoi(f.header("sum"))
	seq, err2 := strconv.Atoi(f.header("seq"))
	if err1 != nil || err2 != nil || sum <= 0 || seq < 0 || seq >= sum {
		r.log.Warn(fmt.Sprintf("事件分片元数据不合法 (message_id: %s, sum: %s, seq: %s)", messageID, f.header("sum"), f.header("seq")))
		return nil
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	now := time.Now()
	for id, e := range r.frags {
		if now.Sub(e.created) > 10*time.Second {
			delete(r.frags, id)
		}
	}

	entry, ok := r.frags[messageID]
	if !ok {
		entry = &fragEntry{sum: sum, parts: make([][]byte, sum), created: now}
		r.frags[messageID] = entry
	} else if entry.sum != sum {
		r.log.Warn(fmt.Sprintf("事件分片 sum 不一致 (message_id: %s)，丢弃该分片", messageID))
		return nil
	}
	entry.parts[seq] = append([]byte(nil), f.Payload...)

	for _, p := range entry.parts {
		if p == nil {
			return nil
		}
	}
	var buf bytes.Buffer
	for _, p := range entry.parts {
		buf.Write(p)
	}
	delete(r.frags, messageID)
	return buf.Bytes()
}

// processEvent 转发一条完整事件并回 ack。ack 写回收到该事件的同一条连接，
// 避免重连后旧事件的回包落到新连接上。
func (r *relay) processEvent(ctx context.Context, conn *websocket.Conn, f *frame, payload []byte) {
	started := time.Now()

	var meta eventMeta
	_ = json.Unmarshal(payload, &meta)
	eventType := "(未知事件)"
	eventID := ""
	if meta.Header != nil {
		eventID = meta.Header.EventID
		if meta.Header.EventType != "" {
			eventType = meta.Header.EventType
		}
	}
	if eventType == "(未知事件)" && meta.Event != nil && meta.Event.Type != "" {
		eventType = meta.Event.Type
	}

	if eventType == "app_ticket" {
		r.log.Debug("忽略 app_ticket 事件（不转发）")
		r.ack(conn, f, 200, nil, started)
		return
	}

	if r.verbose {
		r.log.Debug("事件内容: " + string(payload))
	}

	label := eventType
	if eventID != "" {
		label = eventType + " " + eventID
	}

	res, ferr := r.forwardFn(ctx, r.app, payload)
	durationMs := time.Since(started).Milliseconds()

	if ferr != nil {
		rec := eventRecord{
			Time:         started,
			AppName:      r.app.Name,
			AppID:        r.app.AppID,
			EventType:    eventType,
			EventID:      eventID,
			OK:           false,
			Attempts:     0,
			DurationMs:   durationMs,
			ErrorMessage: ferr.Error(),
		}
		if fe, ok := ferr.(*forwardError); ok {
			rec.Attempts = fe.attempts
			rec.Status = fe.status
		}
		if r.events != nil {
			r.events.add(rec)
		}
		r.log.Error(fmt.Sprintf("转发事件 %s 失败 -> %s: %s", label, maskURL(r.app.TargetURL), ferr.Error()))
		r.ack(conn, f, 500, nil, started)
		return
	}

	r.mu.Lock()
	r.stats.EventsForwarded++
	r.stats.LastEventAt = started
	r.stats.LastEventType = eventType
	r.mu.Unlock()

	if r.events != nil {
		r.events.add(eventRecord{
			Time:       started,
			AppName:    r.app.Name,
			AppID:      r.app.AppID,
			EventType:  eventType,
			EventID:    eventID,
			OK:         true,
			Status:     res.Status,
			Attempts:   res.Attempts,
			DurationMs: durationMs,
		})
	}
	r.log.Info(fmt.Sprintf("已转发事件 %s -> %s (HTTP %d, %d 次尝试, %dms)",
		label, maskURL(r.app.TargetURL), res.Status, res.Attempts, durationMs))
	r.ack(conn, f, 200, res.Data, started)
}

func (r *relay) ack(conn *websocket.Conn, orig *frame, code int, data []byte, started time.Time) {
	body := struct {
		Code int    `json:"code"`
		Data string `json:"data,omitempty"`
	}{Code: code}
	if data != nil {
		body.Data = base64.StdEncoding.EncodeToString(data)
	}
	payload, _ := json.Marshal(body)

	headers := append([]frameHeader(nil), orig.Headers...)
	headers = append(headers, frameHeader{Key: "biz_rt", Value: strconv.FormatInt(time.Since(started).Milliseconds(), 10)})

	ackFrame := &frame{
		SeqID:           orig.SeqID,
		LogID:           orig.LogID,
		Service:         orig.Service,
		Method:          orig.Method,
		Headers:         headers,
		PayloadEncoding: orig.PayloadEncoding,
		PayloadType:     orig.PayloadType,
		Payload:         payload,
		LogIDNew:        orig.LogIDNew,
	}
	if err := r.writeFrame(conn, encodeFrame(ackFrame)); err != nil {
		r.log.Debug(fmt.Sprintf("发送 ack 失败: %v", err))
	}
}
