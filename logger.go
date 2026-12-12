package main

import (
	"fmt"
	"io"
	"net/url"
	"os"
	"sync"
	"time"
)

// 轻量日志：每行带时间戳与应用标签，写 stdout（error 写 stderr），
// 同时写入内存环形缓冲供 GUI 日志面板/无界面模式查询。
// 永不打印 app_secret、自定义 header 的值或完整事件内容（verbose 除外）。

type logBuffer struct {
	mu     sync.Mutex
	lines  []string
	cap    int
	mirror io.Writer // 可选：桌面客户端把日志同时镜像到日志文件，使终端 `logs` 命令在 GUI 下也可用
}

// setMirror 设置日志镜像输出（nil 表示不镜像）。
func (b *logBuffer) setMirror(w io.Writer) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.mirror = w
}

func newLogBuffer(capacity int) *logBuffer {
	return &logBuffer{cap: capacity}
}

func (b *logBuffer) add(line string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.lines = append(b.lines, line)
	if len(b.lines) > b.cap {
		b.lines = append([]string(nil), b.lines[len(b.lines)-b.cap:]...)
	}
	if b.mirror != nil {
		_, _ = io.WriteString(b.mirror, line+"\n")
	}
}

func (b *logBuffer) linesTail(n int) []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if n > len(b.lines) {
		n = len(b.lines)
	}
	if n < 0 {
		n = 0
	}
	out := make([]string, n)
	copy(out, b.lines[len(b.lines)-n:])
	return out
}

type logger struct {
	label   string
	verbose bool
	buf     *logBuffer
	out     io.Writer // 默认 os.Stdout
	errOut  io.Writer // 默认 os.Stderr
	mu      sync.Mutex
}

func newLogger(label string, verbose bool, buf *logBuffer) *logger {
	return &logger{label: label, verbose: verbose, buf: buf, out: os.Stdout, errOut: os.Stderr}
}

func (l *logger) line(level, msg string) {
	text := fmt.Sprintf("[%s] [%s] %s", time.Now().Format("2006-01-02T15:04:05.000Z07:00"), l.label, msg)
	l.mu.Lock()
	if level == "ERROR" {
		fmt.Fprintln(l.errOut, text)
	} else {
		fmt.Fprintln(l.out, text)
	}
	l.mu.Unlock()
	if l.buf != nil {
		l.buf.add(text)
	}
}

func (l *logger) Info(msg string)  { l.line("INFO", msg) }
func (l *logger) Warn(msg string)  { l.line("WARN", msg) }
func (l *logger) Error(msg string) { l.line("ERROR", msg) }
func (l *logger) Debug(msg string) {
	if l.verbose {
		l.line("DEBUG", msg)
	}
}

// maskURL 打码输出 URL：保留协议、主机与路径，查询串（可能含 token）用 ?… 代替。
func maskURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "(无效的 URL)"
	}
	s := u.Scheme + "://" + u.Host + u.Path
	if u.RawQuery != "" {
		s += "?…"
	}
	return s
}

func maskTargetForLog(raw string) string { return maskURL(raw) }
