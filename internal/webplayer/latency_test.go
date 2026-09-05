package webplayer

import (
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"audiostream/internal/capture"
)

func TestStageStatDrainReportsAvgAndMax(t *testing.T) {
	var stat stageStat
	stat.observe(10 * time.Millisecond)
	stat.observe(30 * time.Millisecond)
	stat.observe(-5 * time.Millisecond) // 负样本按 0 计入

	got := stat.drain()
	if got.Count != 3 {
		t.Fatalf("Count = %d, want 3", got.Count)
	}
	if want := 40.0 / 3.0; got.AvgMs < want-0.01 || got.AvgMs > want+0.01 {
		t.Fatalf("AvgMs = %.3f, want ~%.3f", got.AvgMs, want)
	}
	if got.MaxMs != 30 {
		t.Fatalf("MaxMs = %.3f, want 30", got.MaxMs)
	}

	if empty := stat.drain(); empty.Count != 0 || empty.AvgMs != 0 || empty.MaxMs != 0 {
		t.Fatalf("drain() 未清零窗口: %+v", empty)
	}
}

func TestBlockDurationMatchesPacketSize(t *testing.T) {
	format := capture.Format{SampleRate: 48000, Channels: 2, BitsPerSample: 16}
	if got, want := blockDuration(audioPacketSize(format), format), audioPacketMilliseconds*time.Millisecond; got != want {
		t.Fatalf("blockDuration(一个包) = %v, want %v", got, want)
	}
	if got := blockDuration(0, format); got != 0 {
		t.Fatalf("blockDuration(0) = %v, want 0", got)
	}
	if got := blockDuration(1024, capture.Format{}); got != 0 {
		t.Fatalf("blockDuration(空格式) = %v, want 0", got)
	}
}

func TestRecordWriteAccountsQueueAndTotal(t *testing.T) {
	var lat latencyTracker
	writeStart := time.Now()
	frame := audioFrame{
		originNano:   writeStart.Add(-30 * time.Millisecond).UnixNano(),
		enqueuedNano: writeStart.Add(-5 * time.Millisecond).UnixNano(),
	}

	lat.recordWrite(frame, writeStart, writeStart.Add(2*time.Millisecond))

	snap := lat.drain(latencyWindow)
	if got := snap.ClientQueue.AvgMs; got < 4.9 || got > 5.1 {
		t.Fatalf("ClientQueue.AvgMs = %.3f, want ~5", got)
	}
	if got := snap.SocketWrite.AvgMs; got < 1.9 || got > 2.1 {
		t.Fatalf("SocketWrite.AvgMs = %.3f, want ~2", got)
	}
	if got := snap.Total.AvgMs; got < 31.9 || got > 32.1 {
		t.Fatalf("Total.AvgMs = %.3f, want ~32", got)
	}
}

func TestLatencySnapshotStringHandlesEmptyWindow(t *testing.T) {
	var snap *LatencySnapshot
	if got := snap.String(); got == "" {
		t.Fatal("nil 快照的 String() 不应为空")
	}
	if got := (&LatencySnapshot{}).String(); got != "内部延迟: 窗口内无音频样本" {
		t.Fatalf("空窗口摘要 = %q", got)
	}
}

// TestBroadcastCarriesOriginToClientQueue 验证时间戳能从捕获提交穿过
// 累积缓冲传到客户端队列，且各阶段被计入统计。
func TestBroadcastCarriesOriginToClientQueue(t *testing.T) {
	format := capture.Format{SampleRate: 48000, Channels: 2, BitsPerSample: 16}
	hub := &Hub{
		clients:       make(map[*websocket.Conn]*clientConnection),
		clientFormats: make(map[*websocket.Conn]capture.Format),
		format:        format,
		webFormat:     format,
	}
	client := &clientConnection{
		audio: make(chan audioFrame, 4),
		done:  make(chan struct{}),
	}
	var conn *websocket.Conn // broadcastPCM 只用 conn 查格式，nil 键可用于测试
	hub.clients[conn] = client

	// 正好一个 10ms 包，且幅度高于静音阈值。
	packetSize := audioPacketSize(format)
	data := make([]byte, packetSize)
	for i := 0; i+1 < len(data); i += 2 {
		data[i+1] = 0x20 // int16 ≈ 8192，远高于静音阈值
	}

	submitAt := time.Now().Add(-5 * time.Millisecond).UnixNano()
	hub.broadcast(data, submitAt)

	var frame audioFrame
	select {
	case frame = <-client.audio:
	default:
		t.Fatal("broadcast 未向客户端队列投递音频包")
	}

	// 首个采样离开声卡 ≈ 提交时刻 - 一个包的时长。
	wantOrigin := submitAt - int64(audioPacketMilliseconds*time.Millisecond)
	if diff := frame.originNano - wantOrigin; diff < -int64(time.Millisecond) || diff > int64(time.Millisecond) {
		t.Fatalf("originNano 偏差 %v, 期望在 ±1ms 内", time.Duration(diff))
	}
	if frame.enqueuedNano < submitAt {
		t.Fatalf("enqueuedNano=%d 应晚于 submitAt=%d", frame.enqueuedNano, submitAt)
	}

	snap := hub.lat.drain(latencyWindow)
	if got := snap.CaptureBlock.AvgMs; got < 9.9 || got > 10.1 {
		t.Fatalf("CaptureBlock.AvgMs = %.3f, want ~10", got)
	}
	if got := snap.IngestQueue.AvgMs; got < 4.9 {
		t.Fatalf("IngestQueue.AvgMs = %.3f, want >=~5", got)
	}
	if snap.Convert.Count != 1 || snap.Packetize.Count != 1 {
		t.Fatalf("Convert/Packetize 样本数 = %d/%d, want 1/1", snap.Convert.Count, snap.Packetize.Count)
	}
	// 整包发完后累积缓冲应清空，时间戳一并复位。
	if hub.accumReadyNano != 0 || hub.accumOriginNano != 0 {
		t.Fatalf("累积缓冲清空后时间戳未复位: ready=%d origin=%d", hub.accumReadyNano, hub.accumOriginNano)
	}
}

func TestBroadcastKeepsSilentPacketWithoutMarkingAudioActive(t *testing.T) {
	format := capture.Format{SampleRate: 48000, Channels: 2, BitsPerSample: 16}
	hub := &Hub{
		clients:       make(map[*websocket.Conn]*clientConnection),
		clientFormats: make(map[*websocket.Conn]capture.Format),
		format:        format,
		webFormat:     format,
	}
	client := &clientConnection{
		audio: make(chan audioFrame, 1),
		done:  make(chan struct{}),
	}
	var conn *websocket.Conn
	hub.clients[conn] = client

	hub.broadcast(make([]byte, audioPacketSize(format)), time.Now().UnixNano())

	select {
	case frame := <-client.audio:
		if len(frame.data) != audioPacketSize(format) {
			t.Fatalf("静音包长度 = %d, want %d", len(frame.data), audioPacketSize(format))
		}
	default:
		t.Fatal("通过上游滞回窗口的静音包不应被 WebPlayer 二次丢弃")
	}
	if got := hub.lastNonSilentUnixNano.Load(); got != 0 {
		t.Fatalf("静音包不应刷新音频活动时间，got %d", got)
	}
}
