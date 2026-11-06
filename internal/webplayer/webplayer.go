// Package webplayer 提供 Web 浏览器端的音频播放功能
// 通过 WebSocket 将 PCM 音频推送到浏览器，使用 AudioContext 播放
package webplayer

import (
	"context"
	"embed"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"

	"audiostream/internal/capture"
	"audiostream/internal/logx"
	"audiostream/internal/silence"
)

//go:embed player.html icon.svg
var pageContent embed.FS

const (
	clientAudioQueueSize = 64 // 客户端发送队列：640ms 抖动吸收（网络抖动时丢最旧保实时，抖动越大越不易「跳过」）
	// 静音通知（silence_skipped）走这条队列，静音门控期间约 50~100 条/秒。
	// 队列满时 enqueueControl 会丢最旧的一条，丢掉的是一条静音补偿——客户端
	// 时间轴就少走 10~20ms，累加起来就是把播放缓冲抽干。所以留足够深度。
	clientControlQueueSize = 128
	clientWriteTimeout     = 2 * time.Second
	clientPingInterval     = 60 * time.Second // 服务端 Ping 周期：刷新空闲客户端的读超时（浏览器只自动回 Pong，从不主动 Ping）
	ingestQueueSize        = 256              // 捕获→处理线程的队列深度，满时丢最旧保实时
)

type outboundMessage struct {
	messageType int
	data        []byte
}

// ingestItem 是捕获线程投递给处理线程的一个音频块，
// at 为 Submit 时刻（UnixNano），用于统计入队等待与内部总延迟。
type ingestItem struct {
	buf []byte
	at  int64
}

// audioFrame 是排入客户端发送队列的一个音频包。
// originNano 为该包首个采样离开声卡的估算时刻，enqueuedNano 为入队时刻。
type audioFrame struct {
	data         []byte
	originNano   int64
	enqueuedNano int64
}

type clientConnection struct {
	conn      *websocket.Conn
	audio     chan audioFrame
	control   chan outboundMessage
	done      chan struct{}
	closeOnce sync.Once
	// resampler 为该客户端专属、有状态的抗混叠重采样器（懒创建，码率变化时重建）。
	// 仅由处理线程（processLoop→broadcast→broadcastPCM）访问，无需加锁。
	resampler *resampler
	// 浏览器端自报指标（playback.html 每秒上报一次）：播放缓冲水位、欠载次数、
	// 自适应目标、播放引擎。这些都是浏览器专属状态，服务端看不到——出现
	// 「听起来卡但服务端指标全绿」时，这里就是唯一能定位的证据。
	statsMu      sync.Mutex
	stats        ClientStats
	statsUpdated time.Time
}

// ClientStats 是浏览器上报的播放侧指标。
type ClientStats struct {
	BufferedMs int    `json:"buffered_ms"` // 环形缓冲当前水位
	TargetMs   int    `json:"target_ms"`   // 当前目标水位（含自适应附加）
	Underruns  int    `json:"underruns"`   // 启动以来缓冲被抽干的次数
	ResyncMs   int    `json:"resync_ms"`   // 累计因积压回同步丢弃的毫秒数
	OutputMs   int    `json:"output_ms"`   // 设备输出延迟（baseLatency+outputLatency）
	Engine     string `json:"engine"`      // AudioWorklet / fallback
	AgeMs      int    `json:"age_ms"`      // 距上次上报的时间
}

// Hub 管理 WebSocket 连接并将音频数据广播给所有连接的浏览器
type Hub struct {
	clients   map[*websocket.Conn]*clientConnection
	mu        sync.RWMutex
	format    capture.Format
	webFormat capture.Format // 发送给浏览器的格式（始终为 16-bit）
	upgrader  websocket.Upgrader
	server    *http.Server
	addr      string
	accumBuf  []byte // 累积缓冲区，减少发送频率
	accMu     sync.Mutex
	convBuf   []byte // 格式转换缓冲区

	// 以下两项由 accMu 保护，用于统计分包等待与内部总延迟：
	accumReadyNano  int64 // 累积缓冲首字节可发送的时刻
	accumOriginNano int64 // 累积缓冲首字节离开声卡的估算时刻

	clientFormats map[*websocket.Conn]capture.Format // 每个客户端独立请求的目标格式
	clientFmtMu   sync.RWMutex

	lastNonSilentUnixNano atomic.Int64 // 最近一次非静音数据经过 Broadcast 的时间
	manuallyPaused        atomic.Bool  // 客户端通过浏览器手动暂停，覆盖音频检测
	ctx                   context.Context
	cancel                context.CancelFunc

	ingest   chan ingestItem // 捕获线程 → 处理线程的音频队列
	flushCh  chan struct{}   // 捕获线程 → 处理线程的刷新信号（Flush 异步化，转换只在处理线程执行）
	bufPool  sync.Pool       // 复用 []byte，消除 Submit 的每次分配
	procDone chan struct{}   // 处理 goroutine 退出信号

	lat latencyTracker // 内部各阶段延迟统计（-log latency / /stats）
}

// NewHub 创建新的 Web 播放中心
func NewHub(format capture.Format) *Hub {
	// Web 端始终用 16-bit（浏览器 AudioContext 原生支持良好）
	webFmt := capture.Format{
		SampleRate:    format.SampleRate,
		Channels:      format.Channels,
		BitsPerSample: 16,
	}
	logx.Debugf("webplayer", "WebPlayer: 源格式 %s, 浏览器格式 %s", format, webFmt)

	ctx, cancel := context.WithCancel(context.Background())
	h := &Hub{
		clients:       make(map[*websocket.Conn]*clientConnection),
		clientFormats: make(map[*websocket.Conn]capture.Format),
		format:        format,
		webFormat:     webFmt,
		upgrader: websocket.Upgrader{
			CheckOrigin: func(r *http.Request) bool {
				return true // 允许跨域连接
			},
			ReadBufferSize:  1024,
			WriteBufferSize: 65536,
		},
		addr:     ":8080",
		ctx:      ctx,
		cancel:   cancel,
		ingest:   make(chan ingestItem, ingestQueueSize),
		flushCh:  make(chan struct{}, 1),
		procDone: make(chan struct{}),
	}
	// 启动独立处理 goroutine：所有格式转换与广播都在此线程执行，
	// 与 COM 锁定的捕获线程解耦，避免转换 CPU/GC 停顿拖慢 WASAPI 读取。
	go h.processLoop()
	// 内部延迟聚合：每个窗口输出一次（-log latency）并刷新 /stats 快照。
	go h.latencyReportLoop()
	return h
}

// Ctx 返回用于控制轮询goroutine的context
func (h *Hub) Ctx() context.Context {
	return h.ctx
}

// Submit 由捕获线程调用：把音频拷贝进池化 buffer 并非阻塞入队，交给处理线程。
// 队列满时丢弃最旧一包以保持接近实时，绝不阻塞捕获线程（避免 WASAPI 丢帧）。
func (h *Hub) Submit(src []byte) {
	b := h.getBuf(len(src))
	copy(b, src)

	// 记录提交时刻：既是入队等待的起点，也用于统计相邻两次捕获的间隔。
	now := time.Now().UnixNano()
	h.lat.noteSubmit(now)
	item := ingestItem{buf: b, at: now}

	select {
	case h.ingest <- item:
		return
	default:
	}

	// 处理线程落后：丢弃最旧一包并归还池，再尝试入队。
	select {
	case old := <-h.ingest:
		h.lat.ingestDropped.Add(1)
		logx.Debugf("webplayer", "WebPlayer: 处理队列满，丢弃最旧捕获包")
		h.putBuf(old.buf)
	default:
	}
	select {
	case h.ingest <- item:
	default:
		h.lat.ingestDropped.Add(1)
		h.putBuf(b)
	}
}

// getBuf 从池中取一块容量 >= n 的 buffer，长度截为 n。
func (h *Hub) getBuf(n int) []byte {
	if v := h.bufPool.Get(); v != nil {
		if b := v.([]byte); cap(b) >= n {
			return b[:n]
		}
	}
	return make([]byte, n)
}

// putBuf 归还 buffer 到池（按容量归还，便于后续复用）。
func (h *Hub) putBuf(b []byte) {
	if b == nil {
		return
	}
	h.bufPool.Put(b[:cap(b)]) //nolint:staticcheck // 复用底层数组，无需指针语义
}

// processLoop 是唯一的处理线程：从 ingest 取音频，执行全部转换与广播。
// ctx 取消时排空剩余队列并刷新累积尾部，再退出。
func (h *Hub) processLoop() {
	defer close(h.procDone)
	for {
		select {
		case <-h.ctx.Done():
			// 排空剩余队列，尽量不丢关机前的音频。
			for {
				select {
				case item := <-h.ingest:
					h.broadcast(item.buf, item.at)
					h.putBuf(item.buf)
				default:
					h.flushAccum()
					return
				}
			}
		case item := <-h.ingest:
			h.broadcast(item.buf, item.at)
			h.putBuf(item.buf)
		case <-h.flushCh:
			// 捕获线程请求刷新累积尾部（静音切换时）。此处已在处理线程内，
			// 直接执行，确保 resampler 等有状态转换只被本线程访问。
			h.flushAccum()
		}
	}
}

// Broadcast 向所有连接的 WebSocket 客户端广播音频数据。
// 延迟统计以调用时刻为管线起点；来自捕获线程的数据请走 Submit（起点更准确）。
func (h *Hub) Broadcast(data []byte) {
	h.broadcast(data, time.Now().UnixNano())
}

// broadcast 是广播实现，submitAt 为该数据块离开捕获层的时刻（UnixNano），
// 用于串起「采集 → 入队 → 转换 → 分包 → 写出」的内部延迟统计。
func (h *Hub) broadcast(data []byte, submitAt int64) {
	h.mu.RLock()
	hasClients := len(h.clients) > 0
	h.mu.RUnlock()
	if !hasClients {
		return
	}

	// 静音门控由捕获循环统一负责。这里仅更新活动状态，不能再次丢弃已通过
	// 滞回窗口的静音块，否则短静音仍会被处理线程立即过滤。
	if !silence.IsSilent(data, h.format.BitsPerSample) {
		h.lastNonSilentUnixNano.Store(time.Now().UnixNano())
	}

	// 内部延迟起点：块内首个采样离开声卡的时刻 ≈ 提交时刻 - 该块的音频时长。
	blockDur := blockDuration(len(data), h.format)
	h.lat.captureBlock.observe(blockDur)
	if submitAt > 0 {
		h.lat.ingestQueue.observe(time.Since(time.Unix(0, submitAt)))
	}
	originNano := submitAt - int64(blockDur)
	convStart := time.Now()

	// 如果源数据是 32-bit float，转换为 16-bit int
	if h.format.BitsPerSample == 32 {
		data = h.convert32bitTo16bit(data)
	}

	// 每个捕获块凑齐即整块发出，不再按固定 10ms 包长攒包：WASAPI 的实际块长
	// 并非精确 10ms（实测 ~9.9ms），按固定包长攒包时几乎每个包都要再等下一个
	// 采集块才能凑满，白白多出 ~10ms 固定延迟。浏览器端是环形缓冲连续播放，
	// 包长可变没有影响；累积缓冲保留用于 Flush 路径与字节拼接。
	h.accMu.Lock()
	if len(h.accumBuf) == 0 || h.accumReadyNano == 0 {
		h.accumReadyNano = time.Now().UnixNano()
		h.accumOriginNano = originNano
	}
	h.accumBuf = append(h.accumBuf, data...)
	packet := make([]byte, len(h.accumBuf))
	copy(packet, h.accumBuf)
	packetOrigin := h.accumOriginNano
	holdSince := h.accumReadyNano
	h.accumBuf = h.accumBuf[:0]
	h.accumReadyNano = 0
	h.accumOriginNano = 0
	h.lat.convert.observe(time.Since(convStart))
	h.accMu.Unlock()

	// 攒包等待：块内字节从就绪到拷入发送包的耗时（整块即发后应 ≈0，保留用于验证）。
	if holdSince > 0 {
		h.lat.packetize.observe(time.Since(time.Unix(0, holdSince)))
	}

	h.broadcastPCM(packet, packetOrigin)
}

func (h *Hub) snapshotClients() []*clientConnection {
	h.mu.RLock()
	clients := make([]*clientConnection, 0, len(h.clients))
	for _, client := range h.clients {
		clients = append(clients, client)
	}
	h.mu.RUnlock()
	return clients
}

// broadcastPCM 把一个已分包的 PCM 包按各客户端格式转换后排入其发送队列。
// originNano 为包内首个采样离开声卡的估算时刻，随包传递到写线程结算总延迟。
func (h *Hub) broadcastPCM(data []byte, originNano int64) {
	clients := h.snapshotClients()
	// 每包一条的量级，按 key 限频到 2s 一条，避免 -log webplayer 刷屏
	logx.DebugfEvery("webplayer.broadcast", 2*time.Second, "webplayer", "WebPlayer: 广播 %d 字节到 %d 个客户端", len(data), len(clients))
	for _, client := range clients {
		clientFmt := h.getClientFormat(client.conn)
		clientData := h.convertForClient(client, data, clientFmt)
		h.enqueueAudio(client, audioFrame{
			data:         clientData,
			originNano:   originNano,
			enqueuedNano: time.Now().UnixNano(),
		})
	}
}

func (h *Hub) enqueueAudio(client *clientConnection, frame audioFrame) {
	select {
	case <-client.done:
		return
	default:
	}

	select {
	case client.audio <- frame:
		return
	default:
	}

	// 客户端落后时丢弃最旧音频，保持接近实时而不是继续累积延迟。
	select {
	case <-client.audio:
		h.lat.clientDropped.Add(1)
		logx.Debugf("webplayer", "WebPlayer: 客户端 %p 队列满，丢弃最旧音频包", client.conn)
	default:
	}
	select {
	case client.audio <- frame:
	default:
		h.lat.clientDropped.Add(1)
	}
}

func (h *Hub) enqueueControl(client *clientConnection, messageType int, data []byte) {
	msg := outboundMessage{messageType: messageType, data: data}
	select {
	case <-client.done:
		return
	default:
	}

	select {
	case client.control <- msg:
		return
	default:
	}
	select {
	case <-client.control:
	default:
	}
	select {
	case client.control <- msg:
	default:
	}
}

func (h *Hub) clientWriter(client *clientConnection) {
	for {
		var msg outboundMessage
		var frame audioFrame
		isAudio := false
		select {
		case <-client.done:
			return
		case msg = <-client.control:
		default:
			select {
			case <-client.done:
				return
			case msg = <-client.control:
			case frame = <-client.audio:
				msg = outboundMessage{messageType: websocket.BinaryMessage, data: frame.data}
				isAudio = true
			}
		}

		writeStart := time.Now()
		client.conn.SetWriteDeadline(writeStart.Add(clientWriteTimeout))
		err := client.conn.WriteMessage(msg.messageType, msg.data)
		if isAudio {
			// 音频包写完即结算：客户端队列等待、socket 写入耗时与内部总延迟。
			h.lat.recordWrite(frame, writeStart, time.Now())
		}
		if err != nil {
			log.Printf("[WebPlayer] WebSocket 发送失败: %v", err)
			h.removeClient(client.conn)
			return
		}
	}
}

// pingLoop 周期性发送 WebSocket Ping，让空闲的浏览器客户端不被读超时踢掉。
// 读超时只靠入站帧刷新，而浏览器从不主动发 Ping（只自动回 Pong），用户不点
// 控件时连接 5 分钟后就会被硬关；服务端主动 Ping 后，自动 Pong 会经由
// PongHandler 持续刷新读超时。WriteControl 允许与数据帧并发写入。
func (h *Hub) pingLoop(client *clientConnection) {
	ticker := time.NewTicker(clientPingInterval)
	defer ticker.Stop()
	for {
		select {
		case <-h.ctx.Done():
			return
		case <-client.done:
			return
		case <-ticker.C:
			if err := client.conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(clientWriteTimeout)); err != nil {
				logx.Debugf("webplayer", "WebPlayer: 客户端 %p Ping 失败，断开连接", client.conn)
				h.removeClient(client.conn)
				return
			}
		}
	}
}

// convert32bitTo16bit 将 32-bit float PCM 转换为 16-bit int PCM
// 输入: IEEE 754 float32, 范围 [-1.0, 1.0]
// 输出: signed int16, 范围 [-32768, 32767]
func (h *Hub) convert32bitTo16bit(data []byte) []byte {
	sampleCount := len(data) / 4
	needed := sampleCount * 2
	if cap(h.convBuf) < needed {
		h.convBuf = make([]byte, needed)
	} else {
		h.convBuf = h.convBuf[:needed]
	}

	for i := 0; i < sampleCount; i++ {
		// 读取 float32 (little-endian)
		bits := binary.LittleEndian.Uint32(data[i*4:])
		f := math.Float32frombits(bits)

		// 钳制到 [-1.0, 1.0]
		if f > 1.0 {
			f = 1.0
		} else if f < -1.0 {
			f = -1.0
		}

		// 转换为 int16
		s := int16(f * 32767)

		// 写入 int16 (little-endian)
		h.convBuf[i*2] = byte(s)
		h.convBuf[i*2+1] = byte(s >> 8)
	}

	return h.convBuf
}

// getClientFormat 返回客户端请求的目标格式，未设置时使用 webFormat
func (h *Hub) getClientFormat(conn *websocket.Conn) capture.Format {
	h.clientFmtMu.RLock()
	defer h.clientFmtMu.RUnlock()
	if f, ok := h.clientFormats[conn]; ok {
		return f
	}
	return h.webFormat
}

// presetFromBitrate 将码率请求(kbps)映射为 PCM 格式预设。
// 低码率档位也保留双声道，通过降低采样率/位深控制带宽。
func presetFromBitrate(bitrate int) capture.Format {
	switch {
	case bitrate >= 3072:
		return capture.Format{SampleRate: 96000, Channels: 2, BitsPerSample: 16}
	case bitrate >= 2048:
		return capture.Format{SampleRate: 64000, Channels: 2, BitsPerSample: 16}
	case bitrate >= 1536:
		return capture.Format{SampleRate: 48000, Channels: 2, BitsPerSample: 16}
	case bitrate >= 1024:
		return capture.Format{SampleRate: 32000, Channels: 2, BitsPerSample: 16}
	case bitrate >= 768:
		return capture.Format{SampleRate: 24000, Channels: 2, BitsPerSample: 16}
	case bitrate >= 512:
		return capture.Format{SampleRate: 16000, Channels: 2, BitsPerSample: 16}
	case bitrate >= 384:
		return capture.Format{SampleRate: 12000, Channels: 2, BitsPerSample: 16}
	case bitrate >= 256:
		return capture.Format{SampleRate: 8000, Channels: 2, BitsPerSample: 16}
	case bitrate >= 192:
		return capture.Format{SampleRate: 12000, Channels: 2, BitsPerSample: 8}
	case bitrate >= 128:
		return capture.Format{SampleRate: 8000, Channels: 2, BitsPerSample: 8}
	case bitrate >= 96:
		return capture.Format{SampleRate: 6000, Channels: 2, BitsPerSample: 8}
	default:
		return capture.Format{SampleRate: 4000, Channels: 2, BitsPerSample: 8}
	}
}

// SetClientBitrate 设置指定客户端的码率，并发送 bitrate_changed 确认消息
func (h *Hub) SetClientBitrate(conn *websocket.Conn, bitrate int) {
	target := presetFromBitrate(bitrate)
	// 不做上采样：采集端是 48kHz 时把它重采样到 96kHz，音质一点不涨，却让
	// 重采样、带宽、浏览器解码三份开销同时翻倍——这正是回退引擎（局域网
	// http 页面没有 AudioWorklet）最容易卡死的地方。
	if src := h.webFormat.SampleRate; src > 0 && target.SampleRate > src {
		target.SampleRate = src
	}
	h.clientFmtMu.Lock()
	h.clientFormats[conn] = target
	h.clientFmtMu.Unlock()

	// 计算实际码率(kbps)
	actualKbps := target.SampleRate * target.Channels * target.BitsPerSample / 1000

	msg := fmt.Sprintf(
		`{"type":"bitrate_changed","bitrate":%d,"sample_rate":%d,"channels":%d,"bits_per_sample":%d}`,
		actualKbps, target.SampleRate, target.Channels, target.BitsPerSample,
	)
	h.mu.RLock()
	client := h.clients[conn]
	h.mu.RUnlock()
	if client != nil {
		h.enqueueControl(client, websocket.TextMessage, []byte(msg))
	}

	log.Printf("[WebPlayer] 客户端码率已设置: %dkbps → %s", bitrate, target)
}

// convertForClient 将 webFormat 的 PCM 转换为该客户端的目标格式。
// 采样率转换走客户端专属的有状态抗混叠重采样器（降采样前低通，消除混叠电音），
// 声道/位深转换仍用无状态函数。仅在处理线程调用，client.resampler 无锁访问安全。
func (h *Hub) convertForClient(client *clientConnection, data []byte, dst capture.Format) []byte {
	src := h.webFormat
	if src == dst || len(data) == 0 {
		return data
	}

	result := data
	cur := src

	// 1. 采样率转换（有状态抗混叠重采样，跨包保持滤波器/相位）
	if cur.SampleRate != dst.SampleRate && cur.SampleRate > 0 && dst.SampleRate > 0 {
		if client.resampler == nil || !client.resampler.matches(cur.SampleRate, dst.SampleRate, cur.Channels) {
			client.resampler = newResampler(cur.SampleRate, dst.SampleRate, cur.Channels)
		}
		result = client.resampler.process(result)
		cur.SampleRate = dst.SampleRate
	}

	// 2. 声道混合
	if cur.Channels != dst.Channels {
		result = convertChannels(result, cur.Channels, dst.Channels, cur.BitsPerSample/8)
		cur.Channels = dst.Channels
	}

	// 3. 位深转换
	if cur.BitsPerSample != dst.BitsPerSample {
		result = convertBitDepth(result, cur.BitsPerSample, dst.BitsPerSample)
		cur.BitsPerSample = dst.BitsPerSample
	}

	return result
}

// convertChannels 转换声道数（16-bit 立体声↔单声道）
func convertChannels(data []byte, srcCh, dstCh int, bytesPerSample int) []byte {
	if srcCh == dstCh || bytesPerSample <= 0 {
		return data
	}

	// 立体声→单声道：左右声道取平均（16-bit signed）
	if srcCh == 2 && dstCh == 1 && bytesPerSample == 2 {
		frames := len(data) / 4
		if frames == 0 {
			return nil
		}
		result := make([]byte, frames*2)
		for i := 0; i < frames; i++ {
			l := int16(binary.LittleEndian.Uint16(data[i*4:]))
			r := int16(binary.LittleEndian.Uint16(data[i*4+2:]))
			avg := int16((int32(l) + int32(r)) / 2)
			binary.LittleEndian.PutUint16(result[i*2:], uint16(avg))
		}
		return result
	}

	// 单声道→立体声：复制声道（16-bit）
	if srcCh == 1 && dstCh == 2 && bytesPerSample == 2 {
		samples := len(data) / 2
		if samples == 0 {
			return nil
		}
		result := make([]byte, samples*4)
		for i := 0; i < samples; i++ {
			v0 := data[i*2]
			v1 := data[i*2+1]
			result[i*4] = v0
			result[i*4+1] = v1
			result[i*4+2] = v0
			result[i*4+3] = v1
		}
		return result
	}

	return data
}

// convertBitDepth 转换位深（仅支持 16-bit → 8-bit）
func convertBitDepth(data []byte, srcBits, dstBits int) []byte {
	if srcBits == dstBits || len(data) == 0 {
		return data
	}
	if srcBits == 16 && dstBits == 8 {
		samples := len(data) / 2
		result := make([]byte, samples)
		for i := 0; i < samples; i++ {
			s := int16(binary.LittleEndian.Uint16(data[i*2:]))
			// signed 16-bit [-32768,32767] → unsigned 8-bit [0,255]
			result[i] = byte((int32(s) + 32768) / 256)
		}
		return result
	}
	return data
}

// IsStreamingAudio 返回 AudioStream 当前是否正在传输非静音音频
func (h *Hub) IsStreamingAudio() bool {
	last := h.lastNonSilentUnixNano.Load()
	return last != 0 && time.Since(time.Unix(0, last)) < 5*time.Second
}

// NotifySilenceSkipped 通知客户端：服务端按静音门控丢弃了 ms 毫秒静音。
// 浏览器收到后向播放缓冲注入等量静音——时间线保持连续、缓冲不塌陷，
// 静音结束后音频无缝衔接，不会触发欠载重蓄水（旧机制可听「跳过」的来源）。
// 捕获线程在丢弃过程中按约 500ms 分块调用，注入节奏与真实播放时间对齐。
func (h *Hub) NotifySilenceSkipped(ms int64) {
	if ms <= 0 || h.ClientCount() == 0 {
		return
	}
	data := []byte(fmt.Sprintf(`{"type":"silence_skipped","ms":%d}`, ms))
	for _, client := range h.snapshotClients() {
		h.enqueueControl(client, websocket.TextMessage, data)
	}
	logx.Debugf("webplayer", "WebPlayer: 通知客户端注入静音 %dms", ms)
}

// Flush 请求处理线程刷新剩余的累积数据（异步：仅投递信号，由 processLoop 执行）。
// 捕获线程（main.go 静音切换处）不得直接执行格式转换：convertForClient 会改写客户端
// 专属的有状态 resampler，若与 processLoop 并发调用会造成重采样状态错乱、输出爆音。
func (h *Hub) Flush() {
	select {
	case h.flushCh <- struct{}{}:
	default: // 已有待处理的刷新信号，合并
	}
}

// flushAccum 由处理线程执行：取出并广播累积缓冲的尾部残包（仅 processLoop 调用）。
func (h *Hub) flushAccum() {
	h.accMu.Lock()
	data := h.accumBuf
	origin := h.accumOriginNano
	holdSince := h.accumReadyNano
	h.accumBuf = nil
	h.accumReadyNano = 0
	h.accumOriginNano = 0
	h.accMu.Unlock()

	if len(data) == 0 {
		return
	}

	if holdSince > 0 {
		h.lat.packetize.observe(time.Since(time.Unix(0, holdSince)))
	}

	logx.Debugf("webplayer", "WebPlayer: Flush %d 字节到 %d 个客户端", len(data), h.ClientCount())
	h.broadcastPCM(data, origin)
}

// removeClient 移除并关闭连接
func (h *Hub) removeClient(conn *websocket.Conn) {
	h.mu.Lock()
	if client, ok := h.clients[conn]; ok {
		delete(h.clients, conn)
		h.mu.Unlock()
		h.clientFmtMu.Lock()
		delete(h.clientFormats, conn)
		h.clientFmtMu.Unlock()
		client.closeOnce.Do(func() {
			close(client.done)
			conn.Close()
		})
		return
	}
	h.mu.Unlock()
}

// ClientCount 返回当前连接的客户端数量
func (h *Hub) ClientCount() int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.clients)
}

// ClientStatsSnapshot 汇总所有客户端上报的播放侧指标，附上距上次上报的时长。
// 只读快照，供 /stats 使用；从不阻塞广播路径。
func (h *Hub) ClientStatsSnapshot() []ClientStats {
	h.mu.RLock()
	clients := make([]*clientConnection, 0, len(h.clients))
	for _, c := range h.clients {
		clients = append(clients, c)
	}
	h.mu.RUnlock()

	now := time.Now()
	out := make([]ClientStats, 0, len(clients))
	for _, c := range clients {
		c.statsMu.Lock()
		s := c.stats
		if !c.statsUpdated.IsZero() {
			s.AgeMs = int(now.Sub(c.statsUpdated).Milliseconds())
		} else {
			s.AgeMs = -1 // 还没上报过
		}
		c.statsMu.Unlock()
		out = append(out, s)
	}
	return out
}

// HandleWS 处理 WebSocket 连接升级
func (h *Hub) HandleWS(w http.ResponseWriter, r *http.Request) {
	conn, err := h.upgrader.Upgrade(w, r, nil)
	if err != nil {
		log.Printf("[WebPlayer] WebSocket 升级失败: %v", err)
		return
	}

	// 首先发送音频格式信息（JSON 文本消息）
	// 始终报告 16-bit，因为 Go 端已经做了格式转换
	fmtJSON := fmt.Sprintf(
		`{"type":"format","sample_rate":%d,"channels":%d,"bits_per_sample":16}`,
		h.webFormat.SampleRate, h.webFormat.Channels,
	)
	logx.Debugf("webplayer", "WebPlayer: 发送格式给客户端: %s", fmtJSON)
	conn.SetWriteDeadline(time.Now().Add(clientWriteTimeout))
	if err := conn.WriteMessage(websocket.TextMessage, []byte(fmtJSON)); err != nil {
		conn.Close()
		return
	}

	// 注册客户端
	client := &clientConnection{
		conn:    conn,
		audio:   make(chan audioFrame, clientAudioQueueSize),
		control: make(chan outboundMessage, clientControlQueueSize),
		done:    make(chan struct{}),
	}
	h.mu.Lock()
	h.clients[conn] = client
	count := len(h.clients)
	h.mu.Unlock()
	go h.clientWriter(client)
	go h.pingLoop(client)

	log.Printf("[WebPlayer] 🖥️  Web 客户端已连接 (当前共 %d 个)", count)

	// 立即推送当前播放状态，避免客户端等待轮询
	h.BroadcastState(h.queryCombinedState())

	// 保持读循环以检测断开
	defer func() {
		h.removeClient(conn)
		h.mu.RLock()
		remaining := len(h.clients)
		h.mu.RUnlock()
		log.Printf("[WebPlayer] 🔌 Web 客户端已断开 (剩余 %d 个)", remaining)
	}()

	conn.SetReadDeadline(time.Now().Add(5 * time.Minute))
	conn.SetPongHandler(func(string) error {
		conn.SetReadDeadline(time.Now().Add(5 * time.Minute))
		return nil
	})
	// 客户端(OkHttp pingInterval)发的是 Ping 而非 Pong，默认 PongHandler 不会被触发，
	// 5 分钟读超时无法刷新、到点硬关连接（客户端表现为连接中段 EOFException）。
	// 收到 Ping 即为活性证明，刷新读超时并回 Pong（复刻 gorilla 默认 PingHandler 行为）。
	conn.SetPingHandler(func(appData string) error {
		conn.SetReadDeadline(time.Now().Add(5 * time.Minute))
		return conn.WriteControl(websocket.PongMessage, []byte(appData), time.Now().Add(10*time.Second))
	})

	for {
		msgType, msg, err := conn.ReadMessage()
		if err != nil {
			break
		}
		if msgType == websocket.TextMessage {
			if stats, ok := parseClientStats(msg); ok {
				client.statsMu.Lock()
				client.stats = stats
				client.statsUpdated = time.Now()
				client.statsMu.Unlock()
				continue
			}
			if cmd := ParseCommand(msg); cmd != nil {
				logx.Debugf("webplayer", "WebPlayer: 收到命令 action=%s, position=%d, volume=%d, bitrate=%d", cmd.Action, cmd.Position, cmd.Volume, cmd.Bitrate)
				if cmd.Action == "set_bitrate" {
					h.SetClientBitrate(conn, cmd.Bitrate)
				} else if cmd.Action == "get_state" {
					// 客户端主动请求状态，立即查询并广播
					h.BroadcastState(h.queryCombinedState())
				} else if cmd.Action == "set_mute" {
					// 静音同步执行（内部已含 GetMute 校验），完成即广播新状态，
					// 不走 800ms 延迟——静音状态查询是即时的，无 SendInput 旧状态问题。
					ExecuteMediaCommand(cmd)
					h.BroadcastState(h.queryCombinedState())
				} else if cmd.Action == "play_pause" {
					// play_pause 是切换操作：在异步执行之前主动管理暂停状态。
					// 优先用 SMTC 权威状态判断当前是否播放，避免 5s 音频窗口误判。
					s := querySMTCState()
					if s != nil {
						if s.Playing {
							h.manuallyPaused.Store(true)
						} else {
							h.manuallyPaused.Store(false)
						}
					} else if h.IsStreamingAudio() {
						// 无 SMTC 会话（非媒体音频源）：当前正在播放 → 用户意图暂停
						h.manuallyPaused.Store(true)
					} else if h.manuallyPaused.Load() {
						// 当前是手动暂停 → 用户意图恢复 → 清除标记
						h.manuallyPaused.Store(false)
					}
					// 将最近音频时间置为过去，使 IsStreamingAudio() 立即返回 false
					h.lastNonSilentUnixNano.Store(time.Now().Add(-10 * time.Second).UnixNano())
					ExecuteMediaCommand(cmd)
					// SendInput 是异步的，过早查询会拿到旧状态。
					// 异步延迟查询：不阻塞读循环，给播放器足够时间响应。
					go func() {
						select {
						case <-time.After(800 * time.Millisecond):
							h.BroadcastState(h.queryCombinedState())
						case <-client.done:
							return
						}
					}()
				} else {
					ExecuteMediaCommand(cmd)
					// SendInput 是异步的，过早查询会拿到旧状态。
					// 异步延迟查询：不阻塞读循环，给播放器足够时间响应。
					go func() {
						select {
						case <-time.After(800 * time.Millisecond):
							h.BroadcastState(h.queryCombinedState())
						case <-client.done:
							return
						}
					}()
				}
			}
		}
	}
}

// HandlePage 提供 Web 播放器页面
func (h *Hub) HandlePage(w http.ResponseWriter, r *http.Request) {
	data, err := pageContent.ReadFile("player.html")
	if err != nil {
		http.Error(w, "页面加载失败", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write(data)
}

// HandleIcon provides the AudioStream browser icon.
func (h *Hub) HandleIcon(w http.ResponseWriter, r *http.Request) {
	data, err := pageContent.ReadFile("icon.svg")
	if err != nil {
		http.Error(w, "图标加载失败", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "image/svg+xml")
	w.Write(data)
}

// parseClientStats 解析浏览器上报的播放侧指标（type=client_stats）。
// 与命令帧共用文本通道，靠 type 区分：解析失败或 type 不符时返回 ok=false，
// 交回原有命令解析流程。
func parseClientStats(msg []byte) (ClientStats, bool) {
	var m struct {
		Type       string `json:"type"`
		BufferedMs int    `json:"buffered_ms"`
		TargetMs   int    `json:"target_ms"`
		Underruns  int    `json:"underruns"`
		ResyncMs   int    `json:"resync_ms"`
		OutputMs   int    `json:"output_ms"`
		Engine     string `json:"engine"`
	}
	if err := json.Unmarshal(msg, &m); err != nil || m.Type != "client_stats" {
		return ClientStats{}, false
	}
	return ClientStats{
		BufferedMs: m.BufferedMs, TargetMs: m.TargetMs, Underruns: m.Underruns,
		ResyncMs: m.ResyncMs, OutputMs: m.OutputMs, Engine: m.Engine,
	}, true
}

// HandleStats 返回连接统计信息（JSON），latency 为最近一个窗口的内部延迟快照
func (h *Hub) HandleStats(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	payload := struct {
		Clients int             `json:"clients"`
		Format  string          `json:"format"`
		Latency LatencySnapshot `json:"latency"`
		Browser []ClientStats   `json:"browser,omitempty"` // 每个客户端自报的播放侧指标
	}{
		Clients: h.ClientCount(),
		Format:  h.webFormat.String(),
		Latency: h.Latency(),
		Browser: h.ClientStatsSnapshot(),
	}
	if err := json.NewEncoder(w).Encode(payload); err != nil {
		logx.Debugf("webplayer", "WebPlayer: /stats 编码失败: %v", err)
	}
}

// StartHTTPServer 启动 HTTP 服务器
func (h *Hub) StartHTTPServer(addr string) error {
	if addr != "" {
		h.addr = addr
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/", h.HandlePage)
	mux.HandleFunc("/icon.svg", h.HandleIcon)
	mux.HandleFunc("/ws", h.HandleWS)
	mux.HandleFunc("/stats", h.HandleStats)

	h.server = &http.Server{
		Addr:    h.addr,
		Handler: mux,
	}

	log.Printf("[WebPlayer] 🌐 Web 播放器已启动: http://%s", h.addr)
	log.Printf("[WebPlayer]    连接后打开浏览器访问 http://localhost%s", h.addr)

	if err := h.server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		return err
	}
	return nil
}

// Stop 关闭 HTTP 服务器并取消所有轮询goroutine
func (h *Hub) Stop() error {
	// 取消 context：触发媒体状态轮询与 processLoop 退出。
	h.cancel()

	// 等待处理线程排空 ingest 并刷出累积尾部，避免丢失关机前的音频。
	<-h.procDone

	for _, client := range h.snapshotClients() {
		h.removeClient(client.conn)
	}

	if h.server != nil {
		return h.server.Close()
	}
	return nil
}
