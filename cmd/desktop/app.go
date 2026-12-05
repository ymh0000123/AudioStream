//go:build windows

package main

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	qr "github.com/skip2/go-qrcode"
	"github.com/wailsapp/wails/v2/pkg/runtime"

	"audiostream/internal/stream"
)

type Snapshot struct {
	State    string `json:"state"`
	Error    string `json:"error"`
	Format   string `json:"format"`
	LocalURL string `json:"localURL"`
	LANURL   string `json:"lanURL"`
	QRCode   string `json:"qrCode"`
	Clients  int    `json:"clients"`
}

type App struct {
	mu      sync.Mutex
	ctx     context.Context
	closing bool
	cancel  context.CancelFunc
	done    chan struct{}
	session *stream.Session
	status  Snapshot
}

func (a *App) startup(ctx context.Context) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.ctx = ctx
}

func (a *App) shutdown(context.Context) {
	a.mu.Lock()
	a.closing = true
	a.stopLocked()
	done := a.done
	a.mu.Unlock()
	if done != nil {
		timer := time.NewTimer(4 * time.Second)
		defer timer.Stop()
		select {
		case <-done:
		case <-timer.C:
		}
	}
}

func (a *App) Start(backend, device string, port int) error {
	if backend != "wasapi" && backend != "ffmpeg" {
		return errors.New("请选择有效的采集后端")
	}
	device = strings.TrimSpace(device)
	if backend == "ffmpeg" && device == "" {
		return errors.New("请填写要串流的 FFmpeg 输入设备名")
	}
	if port < 1 || port > 65535 {
		return errors.New("监听端口必须在 1–65535 之间")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.ctx == nil || a.closing {
		return errors.New("桌面窗口当前无法启动串流")
	}
	if a.done != nil {
		return errors.New("串流正在运行或正在停止")
	}
	ctx, cancel := context.WithCancel(a.ctx)
	a.cancel = cancel
	a.done = make(chan struct{})
	a.status = Snapshot{State: "starting"}
	go a.run(ctx, stream.Config{
		Backend: backend, Device: device, ListenAddr: fmt.Sprintf(":%d", port), BufferSize: 65536,
	})
	return nil
}

func (a *App) run(ctx context.Context, cfg stream.Config) {
	err := stream.Run(ctx, cfg, func(session *stream.Session) {
		status := Snapshot{State: "running", Format: session.Format.String(), LocalURL: session.LocalURL, LANURL: session.LANURL}
		if session.LANURL != "" {
			if png, err := qr.Encode(session.LANURL, qr.Medium, 192); err == nil {
				status.QRCode = "data:image/png;base64," + base64.StdEncoding.EncodeToString(png)
			}
		}
		a.mu.Lock()
		defer a.mu.Unlock()
		if ctx.Err() == nil {
			a.session = session
			a.status = status
		}
	})

	a.mu.Lock()
	defer a.mu.Unlock()
	a.status = Snapshot{State: "idle"}
	if err != nil && ctx.Err() == nil {
		a.status = Snapshot{State: "error", Error: err.Error()}
	}
	a.session = nil
	a.cancel()
	a.cancel = nil
	close(a.done)
	a.done = nil
}

func (a *App) stopLocked() {
	if a.cancel != nil {
		a.status = Snapshot{State: "stopping"}
		a.cancel()
	}
}

func (a *App) Stop() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.stopLocked()
}

func (a *App) Status() Snapshot {
	a.mu.Lock()
	defer a.mu.Unlock()
	status := a.status
	if status.State == "running" {
		status.Clients = a.session.ClientCount()
	}
	return status
}

func (a *App) OpenPlayer() error {
	a.mu.Lock()
	ctx, url := a.ctx, a.status.LocalURL
	a.mu.Unlock()
	if url == "" {
		return errors.New("请先启动串流")
	}
	runtime.BrowserOpenURL(ctx, url)
	return nil
}

func (a *App) CopyAddress() error {
	a.mu.Lock()
	ctx, url := a.ctx, a.status.LANURL
	a.mu.Unlock()
	if url == "" {
		return errors.New("未找到局域网播放地址")
	}
	return runtime.ClipboardSetText(ctx, url)
}
