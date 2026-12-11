package main

import (
	"os"
	"time"
)

// watchConfigFile 轮询监听配置文件变化，回调经防抖合并（供热重载）。
// 轮询 mtime 可感知编辑器的「写临时文件再改名替换」式保存；
// 写到一半的坏 JSON 由调用方保留旧配置，等后续触发再重试。
//
// 返回取消函数。
func watchConfigFile(path string, interval, debounce time.Duration, onChange func()) func() {
	done := make(chan struct{})
	go func() {
		var lastMod time.Time
		var lastSize int64
		if st, err := os.Stat(path); err == nil {
			lastMod = st.ModTime()
			lastSize = st.Size()
		}
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		var pending <-chan time.Time
		for {
			select {
			case <-done:
				return
			case <-pending:
				pending = nil
				onChange()
			case <-ticker.C:
				st, err := os.Stat(path)
				if err != nil {
					continue
				}
				if st.ModTime() != lastMod || st.Size() != lastSize {
					lastMod = st.ModTime()
					lastSize = st.Size()
					if pending != nil {
						// 已有待执行的防抖计时器：推迟到最后一次变化后
					}
					t := time.NewTimer(debounce)
					pending = t.C
				}
			}
		}
	}()
	return func() { close(done) }
}
