package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func eventFrame(typ, msgID string, sum, seq int, payload []byte) *frame {
	return &frame{
		SeqID:   9,
		LogID:   3,
		Service: 77,
		Method:  frameMethodData,
		Headers: []frameHeader{
			{Key: "type", Value: typ},
			{Key: "message_id", Value: msgID},
			{Key: "sum", Value: strconv.Itoa(sum)},
			{Key: "seq", Value: strconv.Itoa(seq)},
			{Key: "trace_id", Value: "t1"},
		},
		Payload: payload,
	}
}

func newTestRelay(target string) *relay {
	a := testApp(target)
	buf := newLogBuffer(100)
	return newRelay(a, newLogger("test", true, buf), newEventBuffer(50), true, http.DefaultClient, nil)
}

func TestMergeFragments(t *testing.T) {
	r := newTestRelay("http://127.0.0.1:1")
	f1 := eventFrame("event", "m1", 2, 1, []byte(`,"event":{}}`))
	f0 := eventFrame("event", "m1", 2, 0, []byte(`{"schema":"2.0"`))
	if got := r.mergeFragments(f1); got != nil {
		t.Fatalf("分片未齐应返回 nil，实际 %s", got)
	}
	got := r.mergeFragments(f0)
	if string(got) != `{"schema":"2.0","event":{}}` {
		t.Fatalf("合并结果错误: %s", got)
	}
	if bad := r.mergeFragments(eventFrame("event", "m2", 0, 0, []byte(`{}`))); bad != nil {
		t.Errorf("非法 sum 应丢弃，实际 %s", bad)
	}
	if bad := r.mergeFragments(eventFrame("ping", "m3", 1, 0, []byte(`{}`))); bad != nil {
		t.Errorf("非 event/card 帧应忽略，实际 %s", bad)
	}
}

func TestProcessEventForwardsAndAcks(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		fmt.Fprint(w, `{"card":"updated"}`)
	}))
	defer srv.Close()

	r := newTestRelay(srv.URL + "/hook")
	var ackBytes []byte
	r.writeFrameFn = func(b []byte) error {
		ackBytes = append([]byte(nil), b...)
		return nil
	}

	payload := []byte(`{"schema":"2.0","header":{"event_type":"card.action.trigger","event_id":"ev1"},"event":{"action":{"value":{}}}}`)
	r.processEvent(context.Background(), nil, eventFrame("event", "m1", 1, 0, nil), payload)

	if hits.Load() != 1 {
		t.Fatalf("目标应被转发 1 次，实际 %d", hits.Load())
	}
	ack, err := decodeFrame(ackBytes)
	if err != nil {
		t.Fatal(err)
	}
	var body struct {
		Code int    `json:"code"`
		Data string `json:"data,omitempty"`
	}
	if err := json.Unmarshal(ack.Payload, &body); err != nil {
		t.Fatal(err)
	}
	if body.Code != 200 {
		t.Errorf("ack code 应为 200，实际 %d", body.Code)
	}
	decoded, _ := base64.StdEncoding.DecodeString(body.Data)
	if string(decoded) != `{"card":"updated"}` {
		t.Errorf("ack data 应为目标响应体的 base64，实际解码为 %s", decoded)
	}
	if ack.header("biz_rt") == "" {
		t.Error("ack 应带 biz_rt 头")
	}
	if st := r.Stats(); st.EventsForwarded != 1 || st.LastEventType != "card.action.trigger" {
		t.Errorf("统计错误: %+v", st)
	}
}

func TestProcessEventFailureAcks500(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(500)
	}))
	defer srv.Close()

	r := newTestRelay(srv.URL)
	r.app.Retries = 0
	var ackBytes []byte
	r.writeFrameFn = func(b []byte) error { ackBytes = append([]byte(nil), b...); return nil }

	payload := []byte(`{"schema":"2.0","header":{"event_type":"im.message.receive_v1","event_id":"ev9"},"event":{}}`)
	r.processEvent(context.Background(), nil, eventFrame("event", "m9", 1, 0, nil), payload)

	ack, err := decodeFrame(ackBytes)
	if err != nil {
		t.Fatal(err)
	}
	var body struct {
		Code int `json:"code"`
	}
	_ = json.Unmarshal(ack.Payload, &body)
	if body.Code != 500 {
		t.Errorf("转发失败时 ack code 应为 500，实际 %d", body.Code)
	}
	if st := r.Stats(); st.EventsForwarded != 0 {
		t.Errorf("失败不应计数，实际 %d", st.EventsForwarded)
	}
}

func TestProcessEventSkipsAppTicket(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
	}))
	defer srv.Close()

	r := newTestRelay(srv.URL)
	var ackBytes []byte
	r.writeFrameFn = func(b []byte) error { ackBytes = append([]byte(nil), b...); return nil }

	payload := []byte(`{"schema":"2.0","header":{"event_type":"app_ticket","event_id":"t1"},"event":{"app_ticket":"x"}}`)
	r.processEvent(context.Background(), nil, eventFrame("event", "mt", 1, 0, nil), payload)
	if hits.Load() != 0 {
		t.Errorf("app_ticket 不应转发，目标命中 %d 次", hits.Load())
	}
	ack, _ := decodeFrame(ackBytes)
	var body struct {
		Code int `json:"code"`
	}
	_ = json.Unmarshal(ack.Payload, &body)
	if body.Code != 200 {
		t.Errorf("app_ticket ack 应为 200，实际 %d", body.Code)
	}
}

func TestHandleControlPongUpdatesConfig(t *testing.T) {
	r := newTestRelay("http://127.0.0.1:1")
	f := &frame{
		Method:  frameMethodControl,
		Headers: []frameHeader{{Key: "type", Value: "pong"}},
		Payload: []byte(`{"PingInterval":30,"ReconnectCount":5,"ReconnectInterval":7,"ReconnectNonce":2}`),
	}
	r.handleControl(f)
	r.mu.Lock()
	cfg := r.wsCfg
	r.mu.Unlock()
	if cfg.pingInterval.Seconds() != 30 || cfg.reconnectCount != 5 || cfg.reconnectInterval.Seconds() != 7 || !cfg.serverSeen {
		t.Errorf("pong 参数未生效: %+v", cfg)
	}
}

// 首次重连只做极短抖动立即进行，之后按 ReconnectInterval 退避；
// 否则短暂断网也要等几十秒才能恢复。
func TestNextReconnectDelayFirstAttemptIsFast(t *testing.T) {
	r := newTestRelay("http://127.0.0.1:1")
	r.mu.Lock()
	r.wsCfg = wsConfigState{
		pingInterval:      120 * time.Second,
		reconnectCount:    -1,
		reconnectInterval: 120 * time.Second,
		reconnectNonce:    30 * time.Second,
		serverSeen:        true,
	}
	r.mu.Unlock()

	attempts := 0
	if d := r.nextReconnectDelay(&attempts); d < 0 || d > firstReconnectJitter {
		t.Fatalf("首次重连应只等待 0..%v 抖动，实际 %v", firstReconnectJitter, d)
	}
	if d := r.nextReconnectDelay(&attempts); d < 120*time.Second || d > 120*time.Second+maxReconnectNonce {
		t.Fatalf("后续重连应按 ReconnectInterval 退避，实际 %v", d)
	}
}

// 服务端下发的 ReconnectCount 只作提示，任何次数都不应让重连永久终止。
func TestNextReconnectDelayNeverExhausts(t *testing.T) {
	r := newTestRelay("http://127.0.0.1:1")
	r.mu.Lock()
	r.wsCfg = wsConfigState{
		reconnectCount:    1,
		reconnectInterval: time.Second,
		reconnectNonce:    0,
		serverSeen:        true,
	}
	r.mu.Unlock()

	attempts := 0
	for i := 0; i < 20; i++ {
		if d := r.nextReconnectDelay(&attempts); d < 0 {
			t.Fatalf("第 %d 次重连的等待时长不应为负，实际 %v", i+1, d)
		}
	}
}

// 服务端若下发异常大的重连间隔，应被兜底限制，避免界面长时间停在“重连中”。
func TestNextReconnectDelayCapsHugeInterval(t *testing.T) {
	r := newTestRelay("http://127.0.0.1:1")
	r.mu.Lock()
	r.wsCfg = wsConfigState{
		reconnectCount:    -1,
		reconnectInterval: 24 * time.Hour,
		reconnectNonce:    0,
		serverSeen:        true,
	}
	r.mu.Unlock()

	attempts := 1 // 让下一次调用走 interval 分支
	if d := r.nextReconnectDelay(&attempts); d > maxReconnectInterval {
		t.Fatalf("重连间隔应限制在 %v 内，实际 %v", maxReconnectInterval, d)
	}
}

// 断网/休眠后连接可能半开：服务端不读不写，ReadMessage 原本会永久阻塞。
// 读取期限必须让 serveConn 在 2*PingInterval+5s 内退出。
func TestServeConnTimesOutHalfOpenConnection(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, req, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		<-release // 保持 TCP 打开，但完全不读不写
	}))
	defer func() {
		close(release)
		srv.Close()
	}()

	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	oldPongTimeout := pongTimeout
	pongTimeout = time.Second
	defer func() { pongTimeout = oldPongTimeout }()

	r := newTestRelay("http://127.0.0.1:1")
	r.mu.Lock()
	r.wsCfg.pingInterval = time.Second // 读取期限 = 1s + 1s
	r.mu.Unlock()

	done := make(chan error, 1)
	go func() { done <- r.serveConn(context.Background(), conn, 0) }()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("半开连接应以读取超时错误退出")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("半开连接未在读取期限后退出（ReadMessage 永久阻塞）")
	}
}

// 短暂断网后应自愈：即使服务端下发的 ReconnectCount 很小、断网持续时间
// 超过一次重连预算，也必须继续重试并在网络恢复后重新连上。
func TestRelayReconnectsAfterOutage(t *testing.T) {
	var (
		mu    sync.Mutex
		down  bool
		conns []*websocket.Conn
	)

	wsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, req, nil)
		if err != nil {
			return
		}
		mu.Lock()
		conns = append(conns, conn)
		mu.Unlock()
		for {
			_, msg, err := conn.ReadMessage()
			if err != nil {
				return
			}
			f, derr := decodeFrame(msg)
			if derr != nil || f.header("type") != "ping" {
				continue
			}
			pong := &frame{
				Service: f.Service,
				Method:  frameMethodControl,
				Headers: []frameHeader{{Key: "type", Value: "pong"}},
				Payload: []byte(`{"PingInterval":1,"ReconnectCount":1,"ReconnectInterval":1,"ReconnectNonce":1}`),
			}
			_ = conn.WriteMessage(websocket.BinaryMessage, encodeFrame(pong))
		}
	}))
	defer wsSrv.Close()
	wsURL := "ws" + strings.TrimPrefix(wsSrv.URL, "http")

	disc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		mu.Lock()
		isDown := down
		mu.Unlock()
		if isDown {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"URL": wsURL,
				"ClientConfig": map[string]any{
					"PingInterval":      1,
					"ReconnectCount":    1,
					"ReconnectInterval": 1,
					"ReconnectNonce":    1,
				},
			},
		})
	}))
	defer disc.Close()

	r := newTestRelay("http://127.0.0.1:1")
	r.endpointBase = func(appConfig) string { return disc.URL }
	r.Start()
	defer r.Close()

	waitRelayState(t, r, relayStateConnected, 5*time.Second)

	// 模拟断网：断开现有连接，并让地址发现接口持续失败。
	mu.Lock()
	down = true
	for _, c := range conns {
		_ = c.Close()
	}
	conns = nil
	mu.Unlock()

	waitRelayState(t, r, relayStateReconnecting, 5*time.Second)

	// 断网时长超过 ReconnectCount(=1) 的预算：旧实现会在这里永久终止。
	time.Sleep(2500 * time.Millisecond)
	if st := r.Stats(); st.Fatal || st.State == relayStateFailed {
		t.Fatalf("瞬时断网不应终止连接: %+v", st)
	}

	mu.Lock()
	down = false
	mu.Unlock()

	waitRelayState(t, r, relayStateConnected, 10*time.Second)
	if st := r.Stats(); st.LastError != "" {
		t.Errorf("重连成功后应清空最近错误，实际 %q", st.LastError)
	}
}

func waitRelayState(t *testing.T, r *relay, want string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if r.Stats().State == want {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("等待连接状态 %q 超时，当前状态: %+v", want, r.Stats())
}
