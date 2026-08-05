package webplayer

import (
	"math"
	"testing"

	"audiostream/internal/capture"
)

func TestPresetFromBitrateKeepsStereo(t *testing.T) {
	tests := []struct {
		bitrate int
		rate    int
		bits    int
		actual  int
	}{
		{3072, 96000, 16, 3072},
		{2048, 64000, 16, 2048},
		{1536, 48000, 16, 1536},
		{1024, 32000, 16, 1024},
		{768, 24000, 16, 768},
		{512, 16000, 16, 512},
		{384, 12000, 16, 384},
		{256, 8000, 16, 256},
		{192, 12000, 8, 192},
		{128, 8000, 8, 128},
		{96, 6000, 8, 96},
		{64, 4000, 8, 64},
		{1, 4000, 8, 64},
	}

	for _, tt := range tests {
		got := presetFromBitrate(tt.bitrate)
		if got.SampleRate != tt.rate || got.Channels != 2 || got.BitsPerSample != tt.bits {
			t.Fatalf("presetFromBitrate(%d) = %v, want %dHz 2ch %dbit",
				tt.bitrate, got, tt.rate, tt.bits)
		}
		actual := got.SampleRate * got.Channels * got.BitsPerSample / 1000
		if actual != tt.actual {
			t.Fatalf("presetFromBitrate(%d) actual bitrate = %d, want %d",
				tt.bitrate, actual, tt.actual)
		}
	}
}

func TestResamplerPreservesFrameCount(t *testing.T) {
	// 降采样 48k→32k：6 帧应产出约 6*32/48=4 帧（线性插值，允许 ±1 帧边界差）。
	down := newResampler(48000, 32000, 1)
	got := len(down.process(frames(0, 1, 2, 3, 4, 5))) / 2
	if got < 3 || got > 5 {
		t.Fatalf("down 48k→32k frames = %d, want ~4", got)
	}

	// 升采样 32k→48k：4 帧应产出约 6 帧。
	up := newResampler(32000, 48000, 1)
	got = len(up.process(frames(0, 1, 2, 3))) / 2
	if got < 5 || got > 7 {
		t.Fatalf("up 32k→48k frames = %d, want ~6", got)
	}
}

func TestAudioPacketSizeIsTenMilliseconds(t *testing.T) {
	format := capture.Format{SampleRate: 48000, Channels: 2, BitsPerSample: 16}
	// 48000 * 4 bytes/frame * 10ms / 1000 = 1920
	if got, want := audioPacketSize(format), 1920; got != want {
		t.Fatalf("audioPacketSize() = %d, want %d", got, want)
	}
}

func TestEnqueueAudioDropsOldestPacket(t *testing.T) {
	hub := &Hub{}
	client := &clientConnection{
		audio: make(chan audioFrame, 2),
		done:  make(chan struct{}),
	}

	hub.enqueueAudio(client, audioFrame{data: []byte{1}})
	hub.enqueueAudio(client, audioFrame{data: []byte{2}})
	hub.enqueueAudio(client, audioFrame{data: []byte{3}})

	if got := (<-client.audio).data[0]; got != 2 {
		t.Fatalf("first queued packet = %d, want 2", got)
	}
	if got := (<-client.audio).data[0]; got != 3 {
		t.Fatalf("second queued packet = %d, want 3", got)
	}
	if dropped := hub.lat.clientDropped.Load(); dropped != 1 {
		t.Fatalf("clientDropped = %d, want 1", dropped)
	}
}

// TestResamplerRejectsAliasing 验证降采样前的抗混叠低通：高于目标奈奎斯特的频率被
// 大幅衰减（否则会折叠成电音），通带内低频基本无损。
func TestResamplerRejectsAliasing(t *testing.T) {
	const srcRate, dstRate = 48000, 12000 // 目标奈奎斯特 6kHz
	const amp = 10000.0
	const n = 9600 // 0.2s，足够滤波器稳定

	// 通带低频 500Hz：应基本保留。
	lowOut := newResampler(srcRate, dstRate, 1).process(genSine(srcRate, 500, n, amp))
	lowRMS := rms16LatterHalf(lowOut)

	// 混叠频率 15kHz（> 6kHz 奈奎斯特）：应被强烈衰减。
	highOut := newResampler(srcRate, dstRate, 1).process(genSine(srcRate, 15000, n, amp))
	highRMS := rms16LatterHalf(highOut)

	idealRMS := amp / math.Sqrt2
	if lowRMS < idealRMS*0.7 {
		t.Fatalf("通带 500Hz 被过度衰减: RMS=%.0f, 期望 > %.0f", lowRMS, idealRMS*0.7)
	}
	if highRMS > lowRMS*0.3 {
		t.Fatalf("混叠 15kHz 未被充分抑制: highRMS=%.0f lowRMS=%.0f (期望 high < 0.3×low)", highRMS, lowRMS)
	}
}

// genSine 生成单声道 16-bit PCM 正弦。
func genSine(rate, freq, samples int, amp float64) []byte {
	data := make([]byte, samples*2)
	for i := 0; i < samples; i++ {
		v := int16(amp * math.Sin(2*math.Pi*float64(freq)*float64(i)/float64(rate)))
		data[i*2] = byte(uint16(v))
		data[i*2+1] = byte(uint16(v) >> 8)
	}
	return data
}

// rms16LatterHalf 计算 16-bit 单声道 PCM 后半段的 RMS（跳过滤波器起始暂态）。
func rms16LatterHalf(data []byte) float64 {
	n := len(data) / 2
	if n == 0 {
		return 0
	}
	start := n / 2
	var sum float64
	for i := start; i < n; i++ {
		s := float64(int16(uint16(data[i*2]) | uint16(data[i*2+1])<<8))
		sum += s * s
	}
	count := n - start
	if count == 0 {
		return 0
	}
	return math.Sqrt(sum / float64(count))
}

func frames(values ...byte) []byte {
	data := make([]byte, len(values)*2)
	for i, v := range values {
		data[i*2] = v
		data[i*2+1] = v
	}
	return data
}
