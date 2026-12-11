package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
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
	r.processEvent(context.Background(), eventFrame("event", "m1", 1, 0, nil), payload)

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
	r.processEvent(context.Background(), eventFrame("event", "m9", 1, 0, nil), payload)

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
	r.processEvent(context.Background(), eventFrame("event", "mt", 1, 0, nil), payload)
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
