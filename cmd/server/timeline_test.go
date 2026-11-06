package main

import (
	"testing"
	"time"
)

// TestStreamTimelineGapAndAdvance 校验时间轴的两个基本语义：
// 落后的时间只补一次；发出的音频块把时间轴前移，且不会重复补同一段时间。
func TestStreamTimelineGapAndAdvance(t *testing.T) {
	base := time.Now()
	tl := &streamTimeline{filledUntil: base}

	if ms := tl.gap(base.Add(30*time.Millisecond), 5000); ms != 30 {
		t.Fatalf("首次空档应为 30ms，得到 %d", ms)
	}
	if ms := tl.gap(base.Add(30*time.Millisecond), 5000); ms != 0 {
		t.Fatalf("同一时刻不应重复补，得到 %d", ms)
	}

	// 发出一块 10ms 音频：时间轴前移到 base+40ms
	tl.advance(base.Add(30*time.Millisecond), 10*time.Millisecond)
	if ms := tl.gap(base.Add(35*time.Millisecond), 5000); ms != 0 {
		t.Fatalf("时间轴领先时不应补，得到 %d", ms)
	}
	if ms := tl.gap(base.Add(50*time.Millisecond), 5000); ms != 10 {
		t.Fatalf("应补 10ms，得到 %d", ms)
	}

	// 长时间空闲按上限截断，避免异常时钟导致超大注入
	if ms := tl.gap(base.Add(60*time.Second), 100); ms != 100 {
		t.Fatalf("应被上限截断为 100ms，得到 %d", ms)
	}
	// 新时间轴从当前时刻起算，不补历史
	fresh := &streamTimeline{}
	if ms := fresh.gap(base, 5000); ms != 0 {
		t.Fatalf("新建时间轴不应补历史，得到 %d", ms)
	}
}
