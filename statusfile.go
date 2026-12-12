package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// 实时状态文件：运行中的实例（桌面客户端 / 前台 / 守护进程）周期性把每个应用的
// 连接状态写到 socket2hook.status.json，终端命令（status / apps list/show/restart）
// 据此展示实时状态并确认“改配置是否会被热重载”。文件型通道跨平台一致，
// 无需额外监听端口。状态文件写失败不影响中继主流程。
//
// 安全：快照里的自定义请求头值（可能是凭据）落盘前打码为 ***，app_secret 从不写入。

const liveStatusFreshWindow = 15 * time.Second

type liveStatus struct {
	PID        int           `json:"pid"`
	Version    string        `json:"version"`
	Mode       string        `json:"mode"` // gui | headless | daemon
	StartedAt  time.Time     `json:"started_at"`
	UpdatedAt  time.Time     `json:"updated_at"`
	ConfigPath string        `json:"config_path,omitempty"`
	Apps       []appSnapshot `json:"apps"`
}

func modeLabel(mode string) string {
	switch mode {
	case "gui":
		return "桌面客户端"
	case "daemon":
		return "守护进程（后台）"
	case "headless":
		return "前台运行"
	default:
		return mode
	}
}

// redactSnapshots 返回请求头值已打码的快照副本（落盘/CLI 输出共用）。
func redactSnapshots(snaps []appSnapshot) []appSnapshot {
	out := make([]appSnapshot, len(snaps))
	for i, sn := range snaps {
		cp := sn
		if len(sn.Headers) > 0 {
			h := make(map[string]string, len(sn.Headers))
			for k := range sn.Headers {
				h[k] = "***"
			}
			cp.Headers = h
		}
		out[i] = cp
	}
	if out == nil {
		out = []appSnapshot{}
	}
	return out
}

func writeLiveStatus(path string, st liveStatus) error {
	st.Apps = redactSnapshots(st.Apps)
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp := filepath.Join(dir, ".socket2hook-status.tmp")
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}

func readLiveStatus(path string) (*liveStatus, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var st liveStatus
	if err := json.Unmarshal(data, &st); err != nil {
		return nil, err
	}
	return &st, nil
}

func removeLiveStatusIfOwn(path string, pid int) {
	if st, err := readLiveStatus(path); err == nil && st.PID == pid {
		_ = os.Remove(path)
	}
}

// freshLiveStatus 读取状态文件并校验属于 pid 且足够新鲜（写入方至少每 5 秒心跳一次）。
func freshLiveStatus(path string, pid int) *liveStatus {
	st, err := readLiveStatus(path)
	if err != nil || st.PID != pid {
		return nil
	}
	age := time.Since(st.UpdatedAt)
	if age < -time.Minute || age > liveStatusFreshWindow {
		return nil
	}
	return st
}

// startLiveStatusWriter 启动周期写状态文件的 goroutine：内容变化即写，
// 无变化时至少每 5 秒心跳。返回的 stop 函数等待 goroutine 退出并删掉属于本进程的状态文件。
func startLiveStatusWriter(path, mode, configPath string, snapshot func() []appSnapshot) func() {
	if abs, err := filepath.Abs(configPath); err == nil && configPath != "" {
		configPath = abs
	}
	pid := os.Getpid()
	started := time.Now()
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		var lastJSON string
		var lastWrite time.Time
		write := func(force bool) {
			st := liveStatus{
				PID:        pid,
				Version:    appVersion,
				Mode:       mode,
				StartedAt:  started,
				UpdatedAt:  time.Now(),
				ConfigPath: configPath,
				Apps:       snapshot(),
			}
			// 变化判定不含 UpdatedAt，避免每秒无谓落盘（另有 5 秒心跳兜底）。
			keySt := st
			keySt.UpdatedAt = time.Time{}
			b, err := json.Marshal(keySt)
			if err != nil {
				return
			}
			if !force && string(b) == lastJSON && time.Since(lastWrite) < 5*time.Second {
				return
			}
			if err := writeLiveStatus(path, st); err == nil {
				lastJSON = string(b)
				lastWrite = time.Now()
			}
		}
		write(true)
		t := time.NewTicker(time.Second)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				write(false)
			}
		}
	}()
	var once sync.Once
	return func() {
		once.Do(func() {
			close(done)
			wg.Wait()
			removeLiveStatusIfOwn(path, pid)
		})
	}
}
