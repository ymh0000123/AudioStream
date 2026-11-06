// AudioStream Server - 音频流发送端
// 捕获系统音频输出并通过 WebSocket 传输到浏览器播放
package main

import (
	"flag"
	"fmt"
	"log"
	"math"
	"net"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/grandcat/zeroconf"
	qr "github.com/skip2/go-qrcode"

	"audiostream/internal/capture"
	"audiostream/internal/logx"
	"audiostream/internal/silence"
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

// silenceDiscardAfter 是静音门控的单向滞回：连续这么多静音块（约 500ms）才真正开始丢弃。
// 500ms 以内的静音段（歌曲间隙、gapless 转场、换气停顿）整段照发——客户端缓冲天然覆盖，
// 不依赖客户端是否支持静音注入；更长的真实停顿才丢弃并通知客户端注入补齐。
// 声音恢复时立即恢复发送，避免弱音段落被切断导致浏览器缓冲耗尽、听感「跳过」。
const silenceDiscardAfter = 50

// dbfs 把线性峰值格式化为 dBFS 字符串，用于静音段诊断。
func dbfs(peak float64) string {
	if peak <= 0 {
		return "-inf"
	}
	return fmt.Sprintf("%.1f", 20*math.Log10(peak))
}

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

	// ========== 初始化音频捕获 ==========
	captureType := strings.ToLower(*captureM)
	var cap capture.Capture
	var err error

	switch captureType {
	case "ffmpeg":
		if !capture.FFmpegAvailable() {
			logx.Fatalf("❌ %v", capture.ErrFFmpegNotFound)
		}
		logx.Debugf("ffmpeg", "FFmpeg 捕获模式, 设备参数: %q", *device)
		log.Printf("正在初始化 FFmpeg 音频捕获 (设备: %s)...",
			func() string {
				if *device == "" {
					return "自动检测"
				}
				return *device
			}())
		cap, err = capture.NewFFmpeg(*device)
		if err != nil {
			logx.Fatalf("FFmpeg 音频捕获初始化失败: %v", err)
		}
		log.Println("✅ FFmpeg 音频捕获已初始化")

	case "wasapi":
		fallthrough
	default:
		log.Println("正在初始化 WASAPI Loopback 音频捕获...")
		cap, err = capture.NewLoopback()
		if err != nil {
			logx.Fatalf("WASAPI 音频捕获初始化失败: %v", err)
		}
	}

	// ========== 初始化 Web 播放器（如果启用）==========
	// 注意：Web播放器初始化将在捕获goroutine中完成，因为需要音频格式信息
	var webHub *webplayer.Hub

	// ========== 设置信号处理 ==========
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	// ========== 音频捕获循环 ==========
	done := make(chan struct{})
	sentBytes := int64(0)
	packets := int64(0)
	var wg sync.WaitGroup

	wg.Add(1)
	go func() {
		defer wg.Done()

		// 启动捕获（对于WASAPI，这会初始化COM并锁定OS线程）
		if err := cap.Start(); err != nil {
			logx.Fatalf("音频捕获启动失败: %v", err)
		}
		defer func() {
			if err := cap.Stop(); err != nil {
				log.Printf("停止音频捕获失败: %v", err)
			}
			if err := cap.Close(); err != nil {
				log.Printf("关闭音频捕获失败: %v", err)
			}
		}()
		log.Println("✅ 音频捕获已启动")

		// 获取音频格式（Start之后才能获取有效格式）
		audioFormat := cap.Format()
		log.Printf("音频格式: %s", audioFormat)
		logx.Debugf("capture", "音频格式详情: SampleRate=%d, Channels=%d, BitsPerSample=%d, BytesPerFrame=%d",
			audioFormat.SampleRate, audioFormat.Channels, audioFormat.BitsPerSample, audioFormat.BytesPerFrame())

		// 初始化 Web 播放器（如果启用）
		if *webAddr != "" {
			webHub = webplayer.NewHub(audioFormat)
			webHub.StartMediaStatePoller(webHub.Ctx())
			go func() {
				if err := webHub.StartHTTPServer(*webAddr); err != nil {
					log.Printf("[WebPlayer] ❌ HTTP 服务启动失败: %v", err)
				}
			}()
		}

		// 注册 mDNS 服务
		if *webAddr != "" {
			_, webPort, _ := net.SplitHostPort(*webAddr)
			logx.Debugf("webplayer", "mDNS 注册准备: webPort=%s, hostname=%s", webPort, func() string { h, _ := os.Hostname(); return h }())
			if webPort == "" {
				webPort = "8080"
			}
			hostname, _ := os.Hostname()
			if hostname == "" {
				hostname = "AudioStream"
			}
			txtRecords := []string{
				fmt.Sprintf("sample_rate=%d", audioFormat.SampleRate),
				fmt.Sprintf("channels=%d", audioFormat.Channels),
				fmt.Sprintf("bits=%d", audioFormat.BitsPerSample),
			}
			mdnsServer, mdnsErr := zeroconf.Register(
				hostname,
				"_audiostream._tcp",
				"local.",
				portInt(webPort),
				txtRecords,
				nil,
			)
			if mdnsErr != nil {
				log.Printf("⚠️  mDNS 注册失败: %v (不影响正常功能)", mdnsErr)
			} else {
				log.Printf("🔍 mDNS 服务已注册: %s._audiostream._tcp", hostname)
				defer mdnsServer.Shutdown()
			}
		}

		// 显示二维码
		if *webAddr != "" {
			_, port, _ := net.SplitHostPort(*webAddr)
			if port == "" {
				port = "8080"
			}
			ip := localIP()
			if ip != "" {
				webURL := fmt.Sprintf("http://%s:%s", ip, port)
				fmt.Println()
				fmt.Println("📱 扫码打开 Web 播放器:")
				fmt.Println()
				png, _ := qr.New(webURL, qr.Low)
				fmt.Print(png.ToSmallString(false))
				fmt.Println()
				fmt.Printf("   %s\n", webURL)
				fmt.Println()
			}
		}

		// 检查更新结果（非阻塞）
		select {
		case result := <-updateChan:
			if result != nil && result.HasUpdate {
				fmt.Println()
				fmt.Println("═══════════════════════════════════════")
				fmt.Printf("  发现新版本: %s (当前: %s)\n", result.Latest, result.Current)
				fmt.Printf("  下载地址: %s\n", result.DownloadURL)
				fmt.Printf("  更新说明: %s\n", result.ReleaseURL)
				fmt.Println("═══════════════════════════════════════")
				fmt.Println()
			}
		default:
			// 检查还没完成，不阻塞启动
		}

		log.Println("▶️  Web 播放模式已启动 (按 Ctrl+C 停止)")
		fmt.Println()

		buf := make([]byte, *bufSize)
		readCount := 0
		detectedSilentCount := 0
		discardedSilentCount := 0
		silentRuns := 0 // 连续静音块计数（滞回）
		wasSilent := true
		// 丢弃中的静音按 100ms 一块实时通知客户端（silence_skipped），
		// 浏览器向播放缓冲注入等量静音：时间线连续、缓冲不塌陷，
		// 静音结束音频无缝衔接，不再触发欠载重蓄水（可听「跳过」的来源）。
		// 分块必须明显小于浏览器缓冲（默认 120ms）：按 500ms 一块时，静音一开始
		// 浏览器要空等 500ms 才收到第一批注入，缓冲先被抽干（欠载重蓄水、听感「断
		// 一下」）；随后又一次性塞进 500ms 静音，缓冲涨到 620ms，恢复播放时被积压
		// 回同步硬切回目标水位，切点正好落在音乐起始处。
		notifyChunkFrames := int64(audioFormat.SampleRate) / 10
		var pendingSilentFrames int64
		notifySilence := func() {
			if pendingSilentFrames == 0 || webHub == nil || audioFormat.SampleRate <= 0 {
				return
			}
			webHub.NotifySilenceSkipped(pendingSilentFrames * 1000 / int64(audioFormat.SampleRate))
			pendingSilentFrames = 0
		}
		// 诊断计量：心跳窗口峰值电平 + 静音段（段内/前块/后块峰值），
		// 用于区分「真数字静音」与「低于阈值的弱音内容」。
		// 静音段日志只在段内发生过丢弃时输出，避免频繁短静音段刷屏。
		windowPeak := 0.0
		runPeak := 0.0
		runFrames := int64(0)
		runDiscarded := false
		lastLoudPeak := 0.0
		flushOnSilence := func() {
			if wasSilent {
				return
			}
			if webHub != nil {
				webHub.Flush()
			}
			wasSilent = true
		}
		for {
			select {
			case <-done:
				return
			default:
			}

			n, err := cap.Read(buf)
			if err != nil {
				log.Printf("读取音频数据失败: %v", err)
				continue
			}
			if n == 0 {
				// 当前没有可读包不等于音频内容静音，不能推进静音滞回状态。
				logx.DebugfEvery("capture.read0", 2*time.Second, "capture", "Read 返回 0 字节 (暂无可读包)")
				continue
			}

			readCount++

			peak := silence.Peak(buf[:n], audioFormat.BitsPerSample)
			if peak > windowPeak {
				windowPeak = peak
			}

			// 静音检测：带单向滞回。连续 silenceDiscardAfter 个静音块（约 500ms）
			// 才开始丢弃；之前弱音/短静音段落照常发送，浏览器缓冲不耗尽、不跳过。
			if silence.IsSilent(buf[:n], audioFormat.BitsPerSample) {
				detectedSilentCount++
				silentRuns++
				runFrames += int64(n) / int64(audioFormat.BytesPerFrame())
				if peak > runPeak {
					runPeak = peak
				}
				if silentRuns >= silenceDiscardAfter {
					discardedSilentCount++
					runDiscarded = true
					flushOnSilence()
					pendingSilentFrames += int64(n) / int64(audioFormat.BytesPerFrame())
					if pendingSilentFrames >= notifyChunkFrames {
						notifySilence()
					}
				} else {
					// 滞回窗口内：照常交给处理线程，避免切断即将恢复的音频
					if webHub != nil {
						webHub.Submit(buf[:n])
					}
					sentBytes += int64(n)
					packets++
				}
			} else {
				if runDiscarded {
					// 静音段结束且段内发生过丢弃：段内峰值接近阈值说明是弱音内容而非数字静音
					runMs := runFrames * 1000 / int64(audioFormat.SampleRate)
					logx.Debugf("capture", "静音段结束(有丢弃): 时长 %dms, 段内峰值 %s dBFS, 前块峰值 %s dBFS, 后块峰值 %s dBFS",
						runMs, dbfs(runPeak), dbfs(lastLoudPeak), dbfs(peak))
				}
				silentRuns = 0
				runFrames = 0
				runPeak = 0
				runDiscarded = false
				lastLoudPeak = peak
				wasSilent = false
				// 先把静音尾巴通知出去，再提交恢复的音频包：控制消息先于音频入队，
				// 保证浏览器先注入静音、后播恢复的音频，时间线不乱序。
				notifySilence()
				// 交给处理线程做转换与广播（Submit 内部拷贝到池化 buffer，非阻塞）。
				// 捕获线程只保留 Read + 静音检测 + 入队，避免转换 CPU/GC 拖慢 WASAPI 读取。
				if webHub != nil {
					webHub.Submit(buf[:n])
				}
				sentBytes += int64(n)
				packets++
			}

			// 打印心跳日志（每 300 次读取约 3 秒）
			if webHub != nil && readCount%300 == 0 {
				log.Printf("🎵 音频捕获中: 已读取 %d 包 (检测静音 %d, 实际跳过 %d, 峰值 %s dBFS), Web 客户端: %d",
					readCount, detectedSilentCount, discardedSilentCount, dbfs(windowPeak), webHub.ClientCount())
				detectedSilentCount = 0
				discardedSilentCount = 0
				windowPeak = 0
			}
		}
	}()

	// ========== 等待停止信号 ==========
	<-sigCh
	log.Println("收到停止信号")

	// ========== 清理 ==========
	log.Println()
	log.Println("正在停止...")
	close(done)
	wg.Wait() // 等待捕获goroutine退出（此后不再有 Submit）

	if webHub != nil {
		// Stop 内部会让处理线程排空 ingest 队列并刷出累积尾部，再关闭连接。
		webHub.Stop()
		webplayer.CloseSmtcDLL()
	}

	log.Printf("📊 统计: 共发送 %d 包 / %.2f MB", packets, float64(sentBytes)/1024/1024)
	log.Println("👋 服务端已关闭")
}

// localIP 获取本机局域网 IPv4 地址，优先选择常见内网网段
func localIP() string {
	var fallback string
	ifaces, err := net.Interfaces()
	if err != nil {
		return ""
	}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			ipNet, ok := addr.(*net.IPNet)
			if !ok || ipNet.IP.To4() == nil {
				continue
			}
			ip := ipNet.IP.To4()
			// 优先 192.168.x.x
			if ip[0] == 192 && ip[1] == 168 {
				return ip.String()
			}
			// 其次 10.x.x.x
			if ip[0] == 10 {
				if fallback == "" {
					fallback = ip.String()
				}
			}
			// 再次 172.16-31.x.x
			if ip[0] == 172 && ip[1] >= 16 && ip[1] <= 31 {
				if fallback == "" {
					fallback = ip.String()
				}
			}
			// 其他地址作为兜底
			if fallback == "" {
				fallback = ip.String()
			}
		}
	}
	return fallback
}

// portInt 将端口字符串转换为整数
func portInt(port string) int {
	var n int
	fmt.Sscanf(port, "%d", &n)
	return n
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
