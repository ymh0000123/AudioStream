// AudioStream Server - 音频流发送端
// 捕获系统音频输出并通过 WebSocket 传输到浏览器播放
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strings"
	"syscall"

	qr "github.com/skip2/go-qrcode"

	"audiostream/internal/capture"
	"audiostream/internal/logx"
	"audiostream/internal/stream"
	"audiostream/internal/update"
	"audiostream/internal/webplayer"
)

var (
	// 版本信息（通过 -ldflags "-X main.version=... -X main.commit=... -X main.buildDate=..." 注入）
	version   = "dev"
	commit    = "none"
	buildDate = "unknown"

	webAddr  = flag.String("web", ":8080", "Web 播放器监听地址 (设为空禁用, 默认 :8080)")
	captureM = flag.String("capture", "wasapi", "音频捕获后端: wasapi 或 ffmpeg (默认 wasapi)")
	device   = flag.String("device", "", "FFmpeg 音频设备名 (留空自动检测)")
	listDev  = flag.Bool("list-devices", false, "列出 FFmpeg 可用音频设备后退出")
	bufSize  = flag.Int("buf", 65536, "音频缓冲区大小 (默认 65536)")
	showLog  = flag.String("log", "", "显示详细调试日志 (可选: all,wasapi,ffmpeg,webplayer,media,capture,latency,逗号组合)")
	logNorm  = flag.Bool("log-normal", false, "启用 -log 时一并输出软件正常日志 (默认 debug 模式只输出调试日志)")
	smtcOn   = flag.Bool("smtc", false, "启用 SMTC 媒体状态查询 (默认关闭：SMTC 由 explorer.exe 承载，会冻结资源管理器)")
)

func main() {
	flag.Parse()

	webplayer.SmtcEnabled = *smtcOn // SMTC 默认关闭，-smtc 显式开启

	// 两路日志统一由 logx 配置：一旦启用 -log 即进入 debug 模式，
	// 软件正常日志默认静音、只留 [DEBUG] 行，除非额外携带 -log-normal。
	logx.Init(logx.Config{
		Categories: *showLog,
		ShowNormal: *logNorm,
		Prefix:     "[AudioStream Server] ",
		Flags:      log.Ldate | log.Ltime | log.Lmsgprefix,
	})

	fmt.Printf(`
  ╔══════════════════════════════════════════╗
  ║       AudioStream Server %-16s ║
  ║   跨平台电脑音频传输工具 - 发送端         ║
  ╚══════════════════════════════════════════╝
`, version)

	// ========== 异步检查更新 ==========
	updateChan := make(chan *update.CheckResult, 1)
	go update.CheckForUpdate(version, updateChan)

	// ========== 列出 FFmpeg 设备（如果请求）==========
	if *listDev {
		listFFmpegDevices()
		return
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	err := stream.Run(ctx, stream.Config{
		Backend: strings.ToLower(*captureM), Device: *device,
		ListenAddr: *webAddr, BufferSize: *bufSize,
	}, func(session *stream.Session) {
		if session.LANURL != "" {
			fmt.Print("\n📱 扫码打开 Web 播放器:\n\n")
			if code, err := qr.New(session.LANURL, qr.Low); err == nil {
				fmt.Print(code.ToSmallString(false))
			}
			fmt.Printf("\n   %s\n\n", session.LANURL)
		}
		select {
		case result := <-updateChan:
			if result != nil && result.HasUpdate {
				fmt.Println("\n═══════════════════════════════════════")
				fmt.Printf("  发现新版本: %s (当前: %s)\n", result.Latest, result.Current)
				fmt.Printf("  下载地址: %s\n", result.DownloadURL)
				fmt.Printf("  更新说明: %s\n", result.ReleaseURL)
				fmt.Println("═══════════════════════════════════════")
			}
		default:
		}
		log.Println("▶️  采集已启动 (按 Ctrl+C 停止)")
	})
	webplayer.CloseSmtcDLL()
	if err != nil {
		logx.Fatalf("❌ %v", err)
	}
	log.Println("👋 服务端已关闭")
}

// listFFmpegDevices 列出可用的 FFmpeg 音频设备
func listFFmpegDevices() {
	if !capture.FFmpegAvailable() {
		logx.Fatalf("❌ %v", capture.ErrFFmpegNotFound)
	}

	log.Println("正在扫描 FFmpeg 可用音频设备...")
	devices, err := capture.ListFFmpegDevices()
	if err != nil {
		logx.Fatalf("扫描失败: %v", err)
	}

	fmt.Println()
	fmt.Println("═══════════════════════════════════════")
	fmt.Println("  FFmpeg 可用的音频输入设备:")
	fmt.Println("═══════════════════════════════════════")
	for i, dev := range devices {
		fmt.Printf("  %2d. %s\n", i+1, dev)
	}
	fmt.Println("═══════════════════════════════════════")
	fmt.Println()
	fmt.Println("使用示例: server.exe -capture ffmpeg -device \"立体声混音 (Realtek High Definition Audio)\"")
	fmt.Println()
}
