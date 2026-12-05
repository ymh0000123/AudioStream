//go:build windows

package main

import (
	"context"
	"embed"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/wailsapp/wails/v2"
	"github.com/wailsapp/wails/v2/pkg/options"
	"github.com/wailsapp/wails/v2/pkg/options/assetserver"
	wailswindows "github.com/wailsapp/wails/v2/pkg/options/windows"
	"golang.org/x/sys/windows"
)

//go:embed frontend/*
var frontend embed.FS

func main() {
	assets, err := fs.Sub(frontend, "frontend")
	if err != nil {
		showStartupError(err)
		return
	}
	var windowsOptions wailswindows.Options
	if cacheDir, err := os.UserCacheDir(); err == nil {
		windowsOptions.WebviewUserDataPath = filepath.Join(cacheDir, "AudioStream", "WebView2")
	}
	app := &App{status: Snapshot{State: "idle"}}
	tray := newDesktopTray()
	if err := wails.Run(&options.App{
		Title: "AudioStream", Width: 920, Height: 680, MinWidth: 550, MinHeight: 580,
		BackgroundColour: options.NewRGB(13, 19, 26),
		AssetServer:      &assetserver.Options{Assets: assets},
		Windows:          &windowsOptions,
		OnStartup: func(ctx context.Context) {
			app.startup(ctx)
			go tray.run(ctx)
		},
		OnBeforeClose: tray.beforeClose,
		OnShutdown: func(ctx context.Context) {
			tray.shutdown()
			app.shutdown(ctx)
		},
		Bind: []any{app},
	}); err != nil {
		showStartupError(err)
	}
}

func showStartupError(err error) {
	message, _ := windows.UTF16PtrFromString(fmt.Sprintf("无法启动 AudioStream 桌面端：\n%v", err))
	title, _ := windows.UTF16PtrFromString("AudioStream")
	windows.MessageBox(0, message, title, windows.MB_OK|windows.MB_ICONERROR)
}
