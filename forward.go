package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// 把一条事件的原始字节原封不动地 POST 到应用的 target_url。
//
// 语义：
//   - 请求体就是长连接推送的原始 JSON 字节，一字不改（重试之间亦然）；
//   - 2xx 视为成功；响应体若为 JSON 对象则原样保留为回包字节，供卡片回调等
//     需要响应的事件经长连接回传（普通事件下飞书会忽略回包数据）；
//   - 网络错误、请求超时、408/429/5xx 可重试（指数退避），其余状态确定性失败不重试；
//   - 全部失败后返回 ForwardError，调用方据此向飞书回失败码，飞书择时重投递，
//     因此目标方应按 header.event_id 做幂等去重（至少一次投递语义）。

type forwardError struct {
	msg      string
	attempts int
	status   int // 0 表示无 HTTP 状态（网络错误/超时）
}

func (e *forwardError) Error() string { return e.msg }

type forwardResult struct {
	Status     int
	Data       []byte // JSON 对象回包字节，非 JSON 对象时为 nil
	Attempts   int
	DurationMs int64
}

type forwardOpts struct {
	client       *http.Client
	sleep        func(ctx context.Context, d time.Duration) error
	timeoutMs    int
	retries      int
	retryDelayMs int
}

// sleepContext 是可被 ctx 取消的默认退避睡眠。
func sleepContext(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func retryableStatus(status int) bool {
	return status == 408 || status == 429 || (status >= 500 && status <= 599)
}

func buildForwardHeaders(app appConfig) http.Header {
	h := make(http.Header)
	for k, v := range app.Headers {
		h.Set(k, v)
	}
	// 强制头在后写入，保证类型与来源标识不被自定义头误改。
	h.Set("Content-Type", "application/json; charset=utf-8")
	h.Set("User-Agent", "socket2hook/"+appVersion)
	h.Set("X-Socket2Hook-App-Id", app.AppID)
	return h
}

// forwardEvent 转发 payload 原始字节；opts 中零值字段回退到 app 的配置。
func forwardEvent(ctx context.Context, app appConfig, payload []byte, opts forwardOpts) (forwardResult, error) {
	client := opts.client
	if client == nil {
		client = http.DefaultClient
	}
	sleep := opts.sleep
	if sleep == nil {
		sleep = sleepContext
	}
	timeoutMs := opts.timeoutMs
	if timeoutMs == 0 {
		timeoutMs = app.TimeoutMs
	}
	retries := opts.retries
	if retries == 0 && app.Retries != 0 {
		retries = app.Retries
	}
	// 注意：opts.retries 显式为 0 与未设置无法区分，调用方需要 0 次重试时直接在 app 上配置。
	retryDelayMs := opts.retryDelayMs
	if retryDelayMs == 0 {
		retryDelayMs = app.RetryDelayMs
	}

	headers := buildForwardHeaders(app)
	started := time.Now()
	var lastErr *forwardError

	for attempt := 1; attempt <= retries+1; attempt++ {
		if attempt > 1 {
			delay := time.Duration(retryDelayMs) * time.Millisecond << (attempt - 2)
			if delay > 30*time.Second {
				delay = 30 * time.Second
			}
			if err := sleep(ctx, delay); err != nil {
				return forwardResult{}, &forwardError{
					msg:      fmt.Sprintf("转发被中断（已尝试 %d 次）: %v", attempt-1, err),
					attempts: attempt - 1,
				}
			}
		}

		attemptCtx, cancel := context.WithTimeout(ctx, time.Duration(timeoutMs)*time.Millisecond)
		req, err := http.NewRequestWithContext(attemptCtx, http.MethodPost, app.TargetURL, bytes.NewReader(payload))
		if err != nil {
			cancel()
			return forwardResult{}, &forwardError{msg: fmt.Sprintf("构造请求失败: %v", err), attempts: attempt}
		}
		req.Header = headers

		res, err := client.Do(req)
		if err != nil {
			timedOut := attemptCtx.Err() != nil && ctx.Err() == nil
			cancel()
			if ctx.Err() != nil {
				return forwardResult{}, &forwardError{msg: fmt.Sprintf("转发被中断（已尝试 %d 次）", attempt), attempts: attempt}
			}
			msg := err.Error()
			if timedOut {
				msg = fmt.Sprintf("请求超时（>%dms）", timeoutMs)
			}
			lastErr = &forwardError{msg: msg, attempts: attempt}
			continue
		}

		body, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
		res.Body.Close()
		cancel()

		if res.StatusCode >= 200 && res.StatusCode < 300 {
			var data []byte
			trimmed := bytes.TrimSpace(body)
			if len(trimmed) > 0 && trimmed[0] == '{' && json.Valid(trimmed) {
				data = trimmed
			}
			return forwardResult{
				Status:     res.StatusCode,
				Data:       data,
				Attempts:   attempt,
				DurationMs: time.Since(started).Milliseconds(),
			}, nil
		}

		detail := strings.TrimSpace(string(body))
		if len(detail) > 200 {
			detail = detail[:200]
		}
		msg := fmt.Sprintf("目标返回 HTTP %d", res.StatusCode)
		if detail != "" {
			msg += ": " + detail
		}
		lastErr = &forwardError{msg: msg, attempts: attempt, status: res.StatusCode}
		if !retryableStatus(res.StatusCode) {
			break
		}
	}

	return forwardResult{}, &forwardError{
		msg:      fmt.Sprintf("转发到 %s 失败（共 %d 次尝试）: %s", maskURL(app.TargetURL), lastErr.attempts, lastErr.msg),
		attempts: lastErr.attempts,
		status:   lastErr.status,
	}
}
