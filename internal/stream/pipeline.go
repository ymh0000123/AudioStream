package stream

import (
	"context"
	"fmt"
	"log"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"audiostream/internal/capture"
	"audiostream/internal/logx"
	"audiostream/internal/silence"
	"audiostream/internal/webplayer"
)

// silenceDiscardAfter 是静音门控的单向滞回：连续静音**累计到这个时长**才真正开始丢弃。
// 按「时长」而不是「块数」计：一次 Read 可能取回 1 个包（7ms）也可能取回一串包（几十 ms），
// 块数阈值会让实际滞回在 350ms~1s 之间漂移。
// 500ms 以内的静音段（歌曲间隙、gapless 转场、换气停顿）整段照发——客户端缓冲天然覆盖，
// 不依赖客户端是否支持静音注入；更长的真实停顿才丢弃并通知客户端注入补齐。
// 声音恢复时立即恢复发送，避免弱音段落被切断导致浏览器缓冲耗尽、听感「跳过」。
const silenceDiscardAfter = 500 * time.Millisecond

// streamTimeline 维护「已经送给浏览器的播放时间轴」。
// 浏览器按真实时间消耗播放缓冲，所以送出去的内容（音频块 + 补的静音）必须与真实
// 时间同速：送少了缓冲被抽干、欠载断音；送多了缓冲被一路撑高，到客户端上限就被
// 硬切（听感「莫名其妙跳一下 / 静一下」）。
// 由捕获循环与看门狗 goroutine 并发访问，用互斥锁保护（都是低频调用）。
type streamTimeline struct {
	mu         sync.Mutex
	contentEnd time.Time     // 已送出内容覆盖到的时刻
	pending    time.Duration // 已补但还没通知出去的时长（不足 1ms 的余数）
	pendingMs  int64         // 攒着待发通知的毫秒数
}

// silenceNotifyChunkMs 是单条静音通知的最小粒度：静音门控期间每个采集块都补
// 一次，若每块都发一条消息就是 100 条/秒，控制队列稍有拥塞就会丢掉其中几条，
// 客户端时间轴随之落后、缓冲被抽干。攒够 20ms 发一条，频率减半且单条补偿更大。
const silenceNotifyChunkMs = 20

// padTo 把时间轴推进到 now：这段跨度没有真实音频，用静音补出去。
// 返回本次应通知客户端的整毫秒数（不足 1ms 的余数留到下次，否则每秒几十次
// 截断会累计成几十毫秒的时间轴流失，客户端缓冲照样被慢慢抽干）。
func (t *streamTimeline) padTo(now time.Time, max time.Duration) int64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.contentEnd.IsZero() {
		t.contentEnd = now
		return 0
	}
	pad := now.Sub(t.contentEnd)
	if pad <= 0 {
		return 0
	}
	if pad > max {
		pad = max
	}
	t.contentEnd = t.contentEnd.Add(pad)
	t.pending += pad
	ms := t.pending.Milliseconds()
	t.pending -= time.Duration(ms) * time.Millisecond
	if ms <= 0 {
		return 0
	}
	t.pendingMs += ms
	if t.pendingMs < silenceNotifyChunkMs {
		return 0
	}
	out := t.pendingMs
	t.pendingMs = 0
	return out
}

// flushPending 取出攒着还没通知的静音（音频恢复发送前必须调用：
// 控制消息排在音频之前，客户端先注入静音、再播恢复的音频，时间线不会乱序）。
func (t *streamTimeline) flushPending() int64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := t.pendingMs
	t.pendingMs = 0
	return out
}

// advance 记录一块真实音频送出去了：时间轴只按「内容时长」前进。
// 关键是不能拿「读取时刻」当锚点。读停滞后 WASAPI 会把积压内容一次性吐出来，
// 那块数据的读取时刻已经是 now，锚定 now 等于把它覆盖的那段时间又算一遍，
// 时间轴虚高、客户端缓冲被一路撑高（实测 120ms → 793ms，到上限就被硬切，
// 听感是「莫名其妙静一下 / 跳一下」）。按内容时长累加则严格等价于
// 「送到客户端的内容总长度」，缺口由 padTo 按真实时间补齐，两边永远对得上。
func (t *streamTimeline) advance(dur time.Duration) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if dur <= 0 {
		return
	}
	t.contentEnd = t.contentEnd.Add(dur)
}

// dbfs 把线性峰值格式化为 dBFS 字符串，用于静音段诊断。
func dbfs(peak float64) string {
	if peak <= 0 {
		return "-inf"
	}
	return fmt.Sprintf("%.1f", 20*math.Log10(peak))
}

// captureReportInterval 是采集心跳的打印周期。心跳按「墙钟时间」而不是
// 「读取块数」触发：块数触发在采集变慢时会把 3 秒的心跳悄悄拉长到十几秒，
// 控制台上只表现为一段没有日志的空白——恰恰把最需要看见的故障藏起来了。
const captureReportInterval = 3 * time.Second

// captureWindow 是一个心跳窗口内的采集读数。
type captureWindow struct {
	blocks     int64   // 读到数据的块数（Read 返回 > 0）
	emptyReads int64   // Read 返回 0 的次数（引擎暂无可读包）
	contentNs  int64   // 这些块覆盖的音频时长（纳秒）
	silent     int64   // 命中静音检测的块数
	skipped    int64   // 因静音滞回真正丢弃的块数
	peak       float64 // 窗口内峰值幅度
	errors     int64   // Read 错误次数
	lastError  string  // 最近一条 Read 错误
}

// captureCounter 由捕获线程写入、心跳线程取出（互斥锁保护，临界区只有几条加法）。
// 采集线程本身绝不打印日志：Windows 控制台处于「快速编辑」模式时，选中文字会
// 冻结所有控制台输出，若日志由采集线程打印，采集线程随之停摆、WASAPI 缓冲区
// 溢出丢数据，听感正是一次「突然卡一下，过一会恢复」。
type captureCounter struct {
	mu sync.Mutex
	w  captureWindow
}

func (c *captureCounter) addBlock(dur time.Duration, peak float64, silent, skipped bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.w.blocks++
	c.w.contentNs += int64(dur)
	if silent {
		c.w.silent++
	}
	if skipped {
		c.w.skipped++
	}
	if peak > c.w.peak {
		c.w.peak = peak
	}
}

func (c *captureCounter) addEmpty() {
	c.mu.Lock()
	c.w.emptyReads++
	c.mu.Unlock()
}

func (c *captureCounter) addError(err error) {
	c.mu.Lock()
	c.w.errors++
	c.w.lastError = err.Error()
	c.mu.Unlock()
}

// takeWindow 取走当前窗口读数并清零（峰值一并取走，故不能靠差值聚合）。
func (c *captureCounter) takeWindow() captureWindow {
	c.mu.Lock()
	defer c.mu.Unlock()
	w := c.w
	c.w = captureWindow{}
	return w
}

// reportCapture 按墙钟周期打印采集心跳，并明确标出「采集跟不上真实时间」的窗口。
// 采集线程只写 captureCounter，控制台 I/O 全部集中在这里：控制台被阻塞
// （Windows 控制台「快速编辑」模式下选中文字即冻结输出）时，停掉的只是这几行
// 日志，音频照常出流；反之如果日志从采集线程打印，采集线程会被一起挂住。
func reportCapture(done <-chan struct{}, stats *captureCounter, hub *webplayer.Hub) {
	ticker := time.NewTicker(captureReportInterval)
	defer ticker.Stop()
	last := time.Now()
	for {
		select {
		case <-done:
			return
		case now := <-ticker.C:
			w := stats.takeWindow()
			elapsed := now.Sub(last)
			last = now
			if elapsed <= 0 {
				continue
			}
			if w.errors > 0 {
				log.Printf("⚠️  读取音频数据失败 %d 次, 最近: %s", w.errors, w.lastError)
			}
			if hub == nil {
				continue
			}
			content := time.Duration(w.contentNs)
			// 实时因子 = 本窗口读到的音频时长 / 墙钟时长，正常应≈1。
			// 明显小于 1 说明声卡交付的音频比真实时间少，缺口只能由客户端补静音。
			ratio := content.Seconds() / elapsed.Seconds()
			avgBlockMs := 0.0
			if w.blocks > 0 {
				avgBlockMs = content.Seconds() * 1000 / float64(w.blocks)
			}
			log.Printf("🎵 音频捕获中: %.1fs 内 %d 包 (实时因子 %.2fx, 平均块长 %.1fms, 空读 %d, 检测静音 %d, 实际跳过 %d, 峰值 %s dBFS), Web 客户端: %d",
				elapsed.Seconds(), w.blocks, ratio, avgBlockMs, w.emptyReads,
				w.silent, w.skipped, dbfs(w.peak), hub.ClientCount())
			// 采集跟不上真实时间即为可听卡顿的根因：这段时间浏览器收到的是补静音。
			// 空读多 ⇒ 声卡引擎本身不出包（设备休眠/被独占/无活动流）；
			// 空读少而实时因子低 ⇒ 交付被拖慢（WASAPI 块变大，或采集线程被抢占/阻塞）。
			if ratio < 0.9 {
				log.Printf("⚠️  采集实时因子 %.2fx: %.1fs 墙钟只读到 %.0fms 音频 (空读 %d 次)",
					ratio, elapsed.Seconds(), content.Seconds()*1000, w.emptyReads)
			}
		}
	}
}

func captureLoop(ctx context.Context, cap capture.Capture, audioFormat capture.Format, webHub *webplayer.Hub, bufSize int, ffmpeg bool) error {
	buf := make([]byte, bufSize)
	var sentBytes, packets int64
	defer func() {
		log.Printf("📊 统计: 共发送 %d 包 / %.2f MB", packets, float64(sentBytes)/1024/1024)
	}()
	background, cancel := context.WithCancel(ctx)
	done := background.Done()
	// 采集读数只写内存、不碰控制台；心跳由独立 goroutine 按墙钟时间打印。
	stats := &captureCounter{}
	go reportCapture(done, stats, webHub)
	silentDur := time.Duration(0) // 连续静音时长（滞回）
	wasSilent := true
	// 客户端时间线：浏览器按真实时间消耗播放缓冲，服务端必须让「送出去的
	// 时间」与真实时间同步。否则任何「这一瞬间没有音频块」的情况——系统不出声
	// 时 WASAPI 直接返回 0 字节（一个包都不产生）、静音门控丢掉静音块——都会
	// 让浏览器缓冲往下掉，掉穿就是一次可听的断音（听感「刚开始播放就断一下」，
	// 界面「断音」计数上涨）。
	// 没发音频的时刻（静音被门控丢弃、引擎空闲不产包）由同一条时间轴按经过的
	// 真实时间补静音，客户端缓冲因此既不塌陷也不虚高。
	tl := &streamTimeline{contentEnd: time.Now()}
	notifySilence := func(ms int64) {
		if ms > 0 && webHub != nil {
			webHub.NotifySilenceSkipped(ms)
		}
	}
	fillTimeline := func(now time.Time) { notifySilence(tl.padTo(now, 5*time.Second)) }
	// 最近一次成功读到音频块的时刻。看门狗只在「真的读不到数据」时接管：
	// 只要有块进来，deliver 末尾就会把缺口按内容时长对齐，不用它插手。
	// 20ms 的补块粒度明显小于浏览器缓冲，客户端不会先被抽干再收到一大段注入。
	var lastReadNano atomic.Int64
	lastReadNano.Store(time.Now().UnixNano())
	const idleFillAfter = 80 * time.Millisecond
	// 看门狗：引擎空闲（系统不出声时 WASAPI 一个包都不产生）时按 20ms 补静音，
	// 让浏览器的时间线继续走；正常出流时几乎不触发。
	watchdogDone := make(chan struct{})
	defer func() {
		cancel()
		<-watchdogDone
	}()
	go func() {
		defer close(watchdogDone)
		t := time.NewTicker(20 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case now := <-t.C:
				if now.Sub(time.Unix(0, lastReadNano.Load())) >= idleFillAfter {
					fillTimeline(now)
				}
			}
		}
	}()
	// 诊断计量：静音段（段内/前块/后块峰值），用于区分「真数字静音」与
	// 「低于阈值的弱音内容」。静音段日志只在段内发生过丢弃时输出，避免频繁
	// 短静音段刷屏。窗口峰值改由 captureCounter 汇总。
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
	// deliver 把一块真实音频按时间轴交给处理线程（Submit 内部拷贝到池化 buffer，
	// 非阻塞）。捕获线程只保留 Read + 静音检测 + 入队，避免转换 CPU/GC 拖慢读取。
	deliver := func(now time.Time, data []byte, dur time.Duration) {
		// 静音段刚结束：先把攒着的静音通知发出去，再送恢复的音频。
		notifySilence(tl.flushPending())
		tl.advance(dur)
		if webHub != nil && len(data) > 0 {
			webHub.Submit(data)
		}
		// 这块之后到「现在」的空档（读停顿丢掉的那段）补成静音，让客户端
		// 的时间轴继续跟着真实时间走。正常出流时这里是 0。
		fillTimeline(now)
	}
	for {
		select {
		case <-done:
			return nil
		default:
		}

		n, err := cap.Read(buf)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			if ffmpeg {
				return fmt.Errorf("FFmpeg 音频读取失败: %w", err)
			}
			// 采集线程不打印：错误累积进心跳窗口，由 reportCapture 统一输出。
			stats.addError(err)
			continue
		}
		if n == 0 {
			// 当前没有可读包不等于音频内容静音，不能推进静音滞回状态。
			stats.addEmpty()
			logx.DebugfEvery("capture.read0", 2*time.Second, "capture", "Read 返回 0 字节 (暂无可读包)")
			continue
		}

		now := time.Now()
		lastReadNano.Store(now.UnixNano())
		blockFrames := int64(n) / int64(audioFormat.BytesPerFrame())
		blockDur := time.Duration(blockFrames) * time.Second / time.Duration(audioFormat.SampleRate)

		peak := silence.Peak(buf[:n], audioFormat.BitsPerSample)

		// 静音检测：带单向滞回。连续静音累计满 silenceDiscardAfter（500ms）
		// 才开始丢弃；之前弱音/短静音段落照常发送，浏览器缓冲不耗尽、不跳过。
		if silence.IsSilent(buf[:n], audioFormat.BitsPerSample) {
			silentDur += blockDur
			runFrames += int64(n) / int64(audioFormat.BytesPerFrame())
			if peak > runPeak {
				runPeak = peak
			}
			if silentDur >= silenceDiscardAfter {
				runDiscarded = true
				stats.addBlock(blockDur, peak, true, true)
				flushOnSilence()
				// 这块不发给浏览器，它覆盖的那段时间必须立刻补成静音通知客户端。
				// 漏掉这一步，暂停/长静音期间客户端没有任何消息可收，缓冲照样
				// 按真实时间往下掉、掉穿就是一次欠载：恢复播放时要重新蓄水，
				// 听感是「莫名其妙的静音」，界面「断音」计数上涨。
				fillTimeline(now)
			} else {
				// 滞回窗口内：照常交给处理线程，避免切断即将恢复的音频
				stats.addBlock(blockDur, peak, true, false)
				deliver(now, buf[:n], blockDur)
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
			silentDur = 0
			runFrames = 0
			runPeak = 0
			runDiscarded = false
			lastLoudPeak = peak
			wasSilent = false
			stats.addBlock(blockDur, peak, false, false)
			deliver(now, buf[:n], blockDur)
			sentBytes += int64(n)
			packets++
		}
	}
}
