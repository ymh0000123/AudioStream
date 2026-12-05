// Package stream runs the audio capture and browser streaming service shared by both entry points.
package stream

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/grandcat/zeroconf"

	"audiostream/internal/capture"
	"audiostream/internal/webplayer"
)

type Config struct {
	Backend, Device string
	ListenAddr      string // 空字符串时不启用 Web 播放器。
	BufferSize      int
}

type Session struct {
	Format           capture.Format
	LocalURL, LANURL string
	hub              *webplayer.Hub
}

func (s *Session) ClientCount() int {
	if s.hub == nil {
		return 0
	}
	return s.hub.ClientCount()
}

// Run blocks until canceled or a fatal error occurs. Call from a dedicated
// goroutine in the desktop app: WASAPI Start, Read, Stop and Close must all
// run on the same OS thread. ready is called after capture and listener setup.
func Run(ctx context.Context, cfg Config, ready func(*Session)) error {
	return run(ctx, cfg, openCapture, ready)
}

func openCapture(ctx context.Context, cfg Config) (capture.Capture, error) {
	switch cfg.Backend {
	case "ffmpeg":
		return capture.NewFFmpegContext(ctx, cfg.Device)
	case "wasapi", "":
		return capture.NewLoopback()
	default:
		return nil, fmt.Errorf("未知的音频捕获后端: %s", cfg.Backend)
	}
}

func run(ctx context.Context, cfg Config, open func(context.Context, Config) (capture.Capture, error), ready func(*Session)) (runErr error) {
	if ctx.Err() != nil {
		return nil
	}
	if cfg.BufferSize <= 0 {
		return errors.New("音频缓冲区大小必须大于 0")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	var listener net.Listener
	if cfg.ListenAddr != "" {
		var err error
		listener, err = (&net.ListenConfig{}).Listen(ctx, "tcp", cfg.ListenAddr)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("监听 %s 失败: %w", cfg.ListenAddr, err)
		}
		defer listener.Close()
	}

	cap, err := open(ctx, cfg)
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return fmt.Errorf("音频捕获初始化失败: %w", err)
	}
	if err := cap.Start(); err != nil {
		// WASAPI 在 Start 失败时已经在当前线程回收 COM；不能再 Close。
		if cfg.Backend == "ffmpeg" {
			cap.Close()
		}
		if ctx.Err() != nil {
			return nil
		}
		return fmt.Errorf("音频捕获启动失败: %w", err)
	}
	defer func() {
		if err := cap.Stop(); err != nil {
			log.Printf("停止音频捕获失败: %v", err)
		}
		if err := cap.Close(); err != nil {
			log.Printf("关闭音频捕获失败: %v", err)
		}
	}()

	format := cap.Format()
	if format.SampleRate <= 0 || format.BytesPerFrame() <= 0 || cfg.BufferSize < format.BytesPerFrame() {
		return fmt.Errorf("音频格式或缓冲区大小无效: %s / %d 字节", format, cfg.BufferSize)
	}
	log.Printf("✅ 音频捕获已启动: %s", format)
	session := &Session{Format: format}
	if listener != nil {
		addr := listener.Addr().(*net.TCPAddr)
		session.LocalURL, session.LANURL = playerURLs(addr, cfg.ListenAddr)
		session.hub = webplayer.NewHub(format)
		defer session.hub.Stop()
		session.hub.StartMediaStatePoller(session.hub.Ctx())

		server := &http.Server{Handler: session.hub.Handler(), ReadHeaderTimeout: 5 * time.Second}
		httpDone := make(chan error, 1)
		go func() {
			httpDone <- server.Serve(listener)
			cancel()
		}()
		defer func() {
			server.Close() // 先停止接受新连接，再由 Hub 关闭已升级的连接。
			if err := <-httpDone; err != nil && !errors.Is(err, http.ErrServerClosed) && runErr == nil {
				runErr = fmt.Errorf("Web 服务退出: %w", err)
			}
		}()
		log.Printf("[WebPlayer] 🌐 Web 播放器已启动: %s", session.LocalURL)
		if addr.IP.IsUnspecified() && session.LANURL != "" {
			if mdns := advertise(addr.Port, format); mdns != nil {
				defer mdns.Shutdown()
			}
		}
	}
	if ctx.Err() == nil && ready != nil {
		ready(session)
	}
	return captureLoop(ctx, cap, format, session.hub, cfg.BufferSize, cfg.Backend == "ffmpeg")
}

func advertise(port int, format capture.Format) *zeroconf.Server {
	hostname, _ := os.Hostname()
	if hostname == "" {
		hostname = "AudioStream"
	}
	txtRecords := []string{
		fmt.Sprintf("sample_rate=%d", format.SampleRate),
		fmt.Sprintf("channels=%d", format.Channels),
		fmt.Sprintf("bits=%d", format.BitsPerSample),
	}
	server, err := zeroconf.Register(hostname, "_audiostream._tcp", "local.", port, txtRecords, nil)
	if err != nil {
		log.Printf("⚠️  mDNS 注册失败: %v (不影响正常功能)", err)
		return nil
	}
	log.Printf("🔍 mDNS 服务已注册: %s._audiostream._tcp", hostname)
	return server
}
