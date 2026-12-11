package main

import (
	"sync"
	"time"
)

// 最近事件记录（环形缓冲），供 GUI 展示每次转发的结果。

type eventRecord struct {
	Time         time.Time `json:"time"`
	AppName      string    `json:"app_name"`
	AppID        string    `json:"app_id"`
	EventType    string    `json:"event_type"`
	EventID      string    `json:"event_id,omitempty"`
	OK           bool      `json:"ok"`
	Status       int       `json:"status,omitempty"`
	Attempts     int       `json:"attempts"`
	DurationMs   int64     `json:"duration_ms"`
	ErrorMessage string    `json:"error,omitempty"`
}

type eventBuffer struct {
	mu   sync.Mutex
	recs []eventRecord
	cap  int
}

func newEventBuffer(capacity int) *eventBuffer {
	return &eventBuffer{cap: capacity}
}

func (b *eventBuffer) add(r eventRecord) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.recs = append(b.recs, r)
	if len(b.recs) > b.cap {
		b.recs = append([]eventRecord(nil), b.recs[len(b.recs)-b.cap:]...)
	}
}

// recent 返回最近 n 条，按时间升序（最新的在最后）。
func (b *eventBuffer) recent(n int) []eventRecord {
	b.mu.Lock()
	defer b.mu.Unlock()
	if n > len(b.recs) {
		n = len(b.recs)
	}
	if n < 0 {
		n = 0
	}
	out := make([]eventRecord, n)
	copy(out, b.recs[len(b.recs)-n:])
	return out
}
