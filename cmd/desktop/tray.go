//go:build windows

package main

import (
	"context"
	_ "embed"
	"log"
	"os"
	"runtime"
	"sync/atomic"
	"time"

	"fyne.io/systray"
	wailsruntime "github.com/wailsapp/wails/v2/pkg/runtime"
)

//go:embed tray.ico
var trayIcon []byte

type desktopTray struct {
	ready    atomic.Bool
	quitting atomic.Bool
	stop     chan struct{}
	done     chan struct{}
}

func newDesktopTray() *desktopTray {
	return &desktopTray{stop: make(chan struct{}), done: make(chan struct{})}
}

func (t *desktopTray) run(ctx context.Context) {
	defer close(t.done)
	defer t.ready.Store(false)

	// The Windows icon loader needs a file; SetIconFromFilePath reports whether
	// it succeeded, so closing the window is safe even if the icon cannot load.
	file, err := os.CreateTemp("", "audiostream-tray-*.ico")
	if err != nil {
		log.Printf("[Desktop] 无法创建托盘图标文件: %v", err)
		return
	}
	defer os.Remove(file.Name())
	_, writeErr := file.Write(trayIcon)
	closeErr := file.Close()
	if writeErr != nil || closeErr != nil {
		log.Printf("[Desktop] 无法保存托盘图标: %v %v", writeErr, closeErr)
		return
	}

	// Keep the tray window and its message loop on the same OS thread,
	// independent of Wails' own UI thread.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	show := make(chan struct{}, 1)
	systray.SetOnTapped(func() {
		select {
		case show <- struct{}{}:
		default:
		}
	})
	systray.Run(func() {
		if err := systray.SetIconFromFilePath(file.Name()); err != nil {
			log.Printf("[Desktop] 无法设置托盘图标: %v", err)
			systray.Quit()
			return
		}
		systray.SetTooltip("AudioStream")
		open := systray.AddMenuItem("打开 AudioStream", "恢复串流控制窗口")
		systray.AddSeparator()
		exit := systray.AddMenuItem("退出", "停止串流并退出 AudioStream")
		t.ready.Store(true)
		go t.handleActions(ctx, show, open.ClickedCh, exit.ClickedCh)
	}, nil)
}

func (t *desktopTray) handleActions(ctx context.Context, show <-chan struct{}, open, exit <-chan struct{}) {
	restore := func() {
		if !t.quitting.Load() {
			wailsruntime.WindowShow(ctx)
			if wailsruntime.WindowIsMinimised(ctx) {
				wailsruntime.WindowUnminimise(ctx)
			}
		}
	}
	for {
		select {
		case <-show:
			restore()
		case <-open:
			restore()
		case <-exit:
			if t.quitting.CompareAndSwap(false, true) {
				wailsruntime.Quit(ctx)
			}
		case <-t.stop:
			systray.Quit()
			return
		case <-t.done:
			return
		}
	}
}

func (t *desktopTray) beforeClose(ctx context.Context) bool {
	if !t.ready.Load() || t.quitting.Load() {
		return false
	}
	wailsruntime.WindowHide(ctx)
	return true
}

func (t *desktopTray) shutdown() {
	t.quitting.Store(true)
	close(t.stop)
	// Normally the tray loop exits immediately. Don't block the app if Windows
	// failed to initialize the tray or already stopped processing its messages.
	timer := time.NewTimer(500 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-t.done:
	case <-timer.C:
	}
}
