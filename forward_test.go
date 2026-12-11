package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func testApp(target string) appConfig {
	return appConfig{
		AppID:        "cli_0123456789abcdef",
		AppSecret:    "testsecret",
		TargetURL:    target,
		Name:         "test",
		Domain:       "feishu",
		Headers:      map[string]string{"Authorization": "Bearer token123"},
		TimeoutMs:    1000,
		Retries:      2,
		RetryDelayMs: 1,
	}
}

func instantSleep(delays *[]time.Duration) func(ctx context.Context, d time.Duration) error {
	return func(ctx context.Context, d time.Duration) error {
		if delays != nil {
			*delays = append(*delays, d)
		}
		return nil
	}
}

func TestForwardSuccessPreservesBodyAndHeaders(t *testing.T) {
	var gotBody []byte
	var gotHeader http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotBody, _ = io.ReadAll(r.Body)
		gotHeader = r.Header.Clone()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"echo":true}`)
	}))
	defer srv.Close()

	payload := []byte(`{"schema":"2.0","header":{"event_type":"im.message.receive_v1","event_id":"e1"},"event":{"x":1}}`)
	res, err := forwardEvent(context.Background(), testApp(srv.URL+"/hook"), payload, forwardOpts{sleep: instantSleep(nil)})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != 200 || res.Attempts != 1 || string(res.Data) != `{"echo":true}` {
		t.Errorf("结果错误: %+v data=%s", res, res.Data)
	}
	if string(gotBody) != string(payload) {
		t.Errorf("请求体未原样送达:\n got %s\nwant %s", gotBody, payload)
	}
	if ct := gotHeader.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Errorf("Content-Type 错误: %q", ct)
	}
	if gotHeader.Get("X-Socket2Hook-App-Id") != "cli_0123456789abcdef" {
		t.Errorf("来源标识头缺失: %v", gotHeader)
	}
	if gotHeader.Get("Authorization") != "Bearer token123" {
		t.Errorf("自定义头未送达: %v", gotHeader)
	}
}

func TestForwardPlainTextResponseHasNoData(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "ok")
	}))
	defer srv.Close()
	res, err := forwardEvent(context.Background(), testApp(srv.URL), []byte(`{}`), forwardOpts{sleep: instantSleep(nil)})
	if err != nil || res.Data != nil {
		t.Errorf("纯文本响应 Data 应为 nil，实际 res=%+v err=%v", res, err)
	}
}

func TestForwardRetriesOn5xxWithIdenticalBody(t *testing.T) {
	var mu sync.Mutex
	var bodies []string
	var count atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(b))
		mu.Unlock()
		if count.Add(1) < 3 {
			w.WriteHeader(500)
			fmt.Fprint(w, "boom")
			return
		}
		fmt.Fprint(w, `{"ok":true}`)
	}))
	defer srv.Close()

	var delays []time.Duration
	payload := []byte(`{"event":"same-bytes"}`)
	res, err := forwardEvent(context.Background(), testApp(srv.URL), payload, forwardOpts{sleep: instantSleep(&delays)})
	if err != nil {
		t.Fatal(err)
	}
	if res.Attempts != 3 {
		t.Errorf("应尝试 3 次，实际 %d", res.Attempts)
	}
	for i, b := range bodies {
		if b != string(payload) {
			t.Errorf("第 %d 次请求体不一致: %q", i+1, b)
		}
	}
	if len(delays) != 2 {
		t.Errorf("退避等待应为 2 次，实际 %v", delays)
	}
}

func TestForwardNoRetryOn400(t *testing.T) {
	var count atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count.Add(1)
		w.WriteHeader(400)
		fmt.Fprint(w, "bad request")
	}))
	defer srv.Close()

	_, err := forwardEvent(context.Background(), testApp(srv.URL), []byte(`{}`), forwardOpts{sleep: instantSleep(nil)})
	if err == nil {
		t.Fatal("400 应返回错误")
	}
	if fe, ok := err.(*forwardError); !ok || fe.attempts != 1 || fe.status != 400 {
		t.Errorf("错误应为 attempts=1 status=400，实际: %+v", err)
	}
	if count.Load() != 1 {
		t.Errorf("400 不应重试，实际请求 %d 次", count.Load())
	}
	if strings.Contains(err.Error(), "token123") {
		t.Error("错误信息不应包含自定义 header 值")
	}
}

func TestForwardExhaustsRetries(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(503)
	}))
	defer srv.Close()
	_, err := forwardEvent(context.Background(), testApp(srv.URL), []byte(`{}`), forwardOpts{sleep: instantSleep(nil)})
	fe, ok := err.(*forwardError)
	if !ok || fe.attempts != 3 || fe.status != 503 {
		t.Errorf("应为 attempts=3 status=503，实际: %v", err)
	}
}

func TestForwardTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(300 * time.Millisecond)
		fmt.Fprint(w, "late")
	}))
	defer srv.Close()
	app := testApp(srv.URL)
	app.TimeoutMs = 50
	app.Retries = 0
	_, err := forwardEvent(context.Background(), app, []byte(`{}`), forwardOpts{sleep: instantSleep(nil)})
	if err == nil || !strings.Contains(err.Error(), "超时") {
		t.Errorf("应为超时错误，实际: %v", err)
	}
}

func TestForwardConnectionRefused(t *testing.T) {
	app := testApp("http://127.0.0.1:1/hook")
	app.Retries = 1
	_, err := forwardEvent(context.Background(), app, []byte(`{}`), forwardOpts{sleep: instantSleep(nil)})
	fe, ok := err.(*forwardError)
	if !ok || fe.attempts != 2 {
		t.Errorf("连接拒绝应重试 1 次共 2 次尝试，实际: %v", err)
	}
}
