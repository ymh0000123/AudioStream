package webplayer

import (
	"fmt"
	"sync/atomic"
	"time"

	"audiostream/internal/capture"
	"audiostream/internal/logx"
)

// latencyWindow 是内部延迟的聚合窗口：每个窗口结束时汇总一次，
// 供 -log latency 打印，并作为 /stats 的 latency 字段。
const latencyWindow = 2 * time.Second

// stageStat 累计单个阶段的延迟样本（纳秒）。
// 全部走原子操作，捕获线程 / 处理线程 / 每个客户端写线程都可无锁上报。
type stageStat struct {
	count atomic.Int64
	sum   atomic.Int64
	max   atomic.Int64
}

// observe 记录一个延迟样本，负值按 0 处理（时钟回拨或跨窗口残留）。
func (s *stageStat) observe(d time.Duration) {
	if d < 0 {
		d = 0
	}
	n := int64(d)
	s.count.Add(1)
	s.sum.Add(n)
	for {
		old := s.max.Load()
		if n <= old || s.max.CompareAndSwap(old, n) {
			return
		}
	}
}

// drain 取出并清零当前窗口的统计。
// 三个字段分别 Swap，极端并发下可能把同一样本的分量切到相邻窗口；
// 这里只作诊断用途，不追求窗口边界的严格一致。
func (s *stageStat) drain() StageSummary {
	count := s.count.Swap(0)
	sum := s.sum.Swap(0)
	max := s.max.Swap(0)
	summary := StageSummary{Count: count, MaxMs: msOf(max)}
	if count > 0 {
		summary.AvgMs = msOf(sum / count)
	}
	return summary
}

// msOf 把纳秒换算为毫秒。
func msOf(nanos int64) float64 {
	return float64(nanos) / float64(time.Millisecond)
}

// StageSummary 是一个统计窗口内某个阶段的延迟汇总（毫秒）。
type StageSummary struct {
	Count int64   `json:"count"`
	AvgMs float64 `json:"avg_ms"`
	MaxMs float64 `json:"max_ms"`
}

// LatencySnapshot 是一个统计窗口内的服务端内部延迟快照。
// 各阶段首尾相接，Total = 「采样离开声卡 → WebSocket 写出完成」的服务端全程耗时，
// 不含浏览器 AudioContext 的播放缓冲（那部分见页面「缓冲」读数）。
type LatencySnapshot struct {
	WindowMs      float64      `json:"window_ms"`
	CaptureBlock  StageSummary `json:"capture_block"`  // 单次捕获块的音频时长（声卡缓冲带来的固有延迟）
	ReadInterval  StageSummary `json:"read_interval"`  // 相邻两次捕获提交的间隔（抖动观察，仅统计非静音包）
	IngestQueue   StageSummary `json:"ingest_queue"`   // 捕获线程 → 处理线程的排队等待
	Convert       StageSummary `json:"convert"`        // 静音检测 + 位深转换 + 入累积缓冲
	Packetize     StageSummary `json:"packetize"`      // 攒包等待（按捕获块整块即发后 ≈0，保留用于验证）
	ClientQueue   StageSummary `json:"client_queue"`   // 客户端发送队列排队
	SocketWrite   StageSummary `json:"socket_write"`   // WebSocket WriteMessage 耗时
	Total         StageSummary `json:"total"`          // 服务端内部总延迟
	IngestDropped int64        `json:"ingest_dropped"` // 处理线程落后而丢弃的捕获包
	ClientDropped int64        `json:"client_dropped"` // 客户端落后而丢弃的音频包
}

// String 输出单行可读摘要，数字均为 avg/max 毫秒。
func (s *LatencySnapshot) String() string {
	if s == nil || s.Total.Count == 0 {
		return "内部延迟: 窗口内无音频样本"
	}
	return fmt.Sprintf(
		"内部延迟 avg/max(ms): 总 %.1f/%.1f | 采集块 %.1f/%.1f | 入队 %.2f/%.2f | 转换 %.2f/%.2f | 分包 %.1f/%.1f | 客户端队列 %.2f/%.2f | 写出 %.2f/%.2f | 读取间隔 %.1f/%.1f | 丢包 ingest=%d client=%d | 样本 %d/%.0fms",
		s.Total.AvgMs, s.Total.MaxMs,
		s.CaptureBlock.AvgMs, s.CaptureBlock.MaxMs,
		s.IngestQueue.AvgMs, s.IngestQueue.MaxMs,
		s.Convert.AvgMs, s.Convert.MaxMs,
		s.Packetize.AvgMs, s.Packetize.MaxMs,
		s.ClientQueue.AvgMs, s.ClientQueue.MaxMs,
		s.SocketWrite.AvgMs, s.SocketWrite.MaxMs,
		s.ReadInterval.AvgMs, s.ReadInterval.MaxMs,
		s.IngestDropped, s.ClientDropped,
		s.Total.Count, s.WindowMs,
	)
}

// latencyTracker 汇总管线各阶段的延迟样本。
// 上报点分散在捕获提交、处理线程与客户端写线程中，聚合由 latencyReportLoop 完成。
type latencyTracker struct {
	captureBlock stageStat
	readInterval stageStat
	ingestQueue  stageStat
	convert      stageStat
	packetize    stageStat
	clientQueue  stageStat
	socketWrite  stageStat
	total        stageStat

	lastSubmitNano atomic.Int64
	ingestDropped  atomic.Int64
	clientDropped  atomic.Int64

	window atomic.Pointer[LatencySnapshot] // 最近一个完整窗口的快照
}

// noteSubmit 记录一次捕获提交时刻，并累计与上一次提交的间隔。
func (l *latencyTracker) noteSubmit(nowNano int64) {
	prev := l.lastSubmitNano.Swap(nowNano)
	if prev > 0 && nowNano > prev {
		l.readInterval.observe(time.Duration(nowNano - prev))
	}
}

// recordWrite 结算一个音频包的客户端队列等待、socket 写入耗时与内部总延迟。
func (l *latencyTracker) recordWrite(frame audioFrame, writeStart, writeEnd time.Time) {
	if frame.enqueuedNano > 0 {
		l.clientQueue.observe(writeStart.Sub(time.Unix(0, frame.enqueuedNano)))
	}
	l.socketWrite.observe(writeEnd.Sub(writeStart))
	if frame.originNano > 0 {
		l.total.observe(writeEnd.Sub(time.Unix(0, frame.originNano)))
	}
}

// drain 汇总并清零当前窗口。
func (l *latencyTracker) drain(window time.Duration) *LatencySnapshot {
	return &LatencySnapshot{
		WindowMs:      msOf(int64(window)),
		CaptureBlock:  l.captureBlock.drain(),
		ReadInterval:  l.readInterval.drain(),
		IngestQueue:   l.ingestQueue.drain(),
		Convert:       l.convert.drain(),
		Packetize:     l.packetize.drain(),
		ClientQueue:   l.clientQueue.drain(),
		SocketWrite:   l.socketWrite.drain(),
		Total:         l.total.drain(),
		IngestDropped: l.ingestDropped.Swap(0),
		ClientDropped: l.clientDropped.Swap(0),
	}
}

// Latency 返回最近一个统计窗口的内部延迟快照（尚无窗口时返回零值）。
func (h *Hub) Latency() LatencySnapshot {
	if s := h.lat.window.Load(); s != nil {
		return *s
	}
	return LatencySnapshot{WindowMs: msOf(int64(latencyWindow))}
}

// latencyReportLoop 每个窗口聚合一次内部延迟：存快照给 /stats，
// 并在 -log latency 启用时打印一行摘要。ctx 取消即退出。
func (h *Hub) latencyReportLoop() {
	ticker := time.NewTicker(latencyWindow)
	defer ticker.Stop()
	for {
		select {
		case <-h.ctx.Done():
			return
		case <-ticker.C:
			snap := h.lat.drain(latencyWindow)
			h.lat.window.Store(snap)
			if snap.Total.Count > 0 {
				logx.Debugf("latency", "%s", snap)
			}
		}
	}
}

// blockDuration 返回 n 字节 PCM 在给定格式下的音频时长。
func blockDuration(n int, format capture.Format) time.Duration {
	bytesPerSecond := format.SampleRate * format.BytesPerFrame()
	if n <= 0 || bytesPerSecond <= 0 {
		return 0
	}
	return time.Duration(int64(n) * int64(time.Second) / int64(bytesPerSecond))
}
