package stream

import (
	"testing"
	"time"
)

// pad 返回本次真正会发出去的通知毫秒数（攒够一条消息的粒度才发，其余留在 pending）。
func pad(t *testing.T, tl *streamTimeline, now time.Time) int64 {
	t.Helper()
	return tl.padTo(now, 5*time.Second)
}

// TestStreamTimelinePad 校验补静音的语义：落后的时间只补一次，超出上限截断，
// 新建的时间轴不从历史算起（首次调用只对齐基准，不注入）。
func TestStreamTimelinePad(t *testing.T) {
	base := time.Now()
	tl := &streamTimeline{contentEnd: base}

	if ms := pad(t, tl, base.Add(30*time.Millisecond)); ms != 30 {
		t.Fatalf("首次空档应为 30ms，得到 %d", ms)
	}
	if ms := pad(t, tl, base.Add(30*time.Millisecond)); ms != 0 {
		t.Fatalf("同一时刻不应重复补，得到 %d", ms)
	}

	// 长时间空闲按上限截断，避免异常时钟导致超大注入
	if ms := tl.padTo(base.Add(60*time.Second), 100*time.Millisecond); ms != 100 {
		t.Fatalf("应被上限截断为 100ms，得到 %d", ms)
	}

	fresh := &streamTimeline{}
	if ms := pad(t, fresh, base); ms != 0 {
		t.Fatalf("新建时间轴不应补历史，得到 %d", ms)
	}
	if ms := pad(t, fresh, base.Add(30*time.Millisecond)); ms != 30 {
		t.Fatalf("对齐基准后应正常补 30ms，得到 %d", ms)
	}
}

// TestStreamTimelinePadKeepsFraction 校验不足 1ms 的余数不会被丢掉：
// 每秒几十次截断会累计成几十毫秒的时间轴流失，客户端缓冲照样被慢慢抽干。
func TestStreamTimelinePadKeepsFraction(t *testing.T) {
	base := time.Now()
	tl := &streamTimeline{contentEnd: base}

	// 每次补 0.4ms，200 次共 80ms；凑够 20ms 发一条，应正好 4 条
	var total int64
	var chunks int
	for i := 1; i <= 200; i++ {
		if ms := pad(t, tl, base.Add(time.Duration(i)*400*time.Microsecond)); ms > 0 {
			total += ms
			chunks++
		}
	}
	if total != 80 {
		t.Fatalf("200 次 0.4ms 应累计补 80ms，得到 %d", total)
	}
	if chunks != 4 {
		t.Fatalf("应分 4 条 20ms 通知，得到 %d 条", chunks)
	}
}

// TestStreamTimelineCoalescesNotify 校验通知会攒到 20ms 一条，而不是每个采集块
// 都发一条（100 条/秒的控制消息会把队列塞满、丢掉静音补偿）。
func TestStreamTimelineCoalescesNotify(t *testing.T) {
	base := time.Now()
	tl := &streamTimeline{contentEnd: base}

	// 每块补 10ms：第一块不发，第二块凑够 20ms 才发
	if ms := pad(t, tl, base.Add(10*time.Millisecond)); ms != 0 {
		t.Fatalf("10ms 不应单独发一条，得到 %d", ms)
	}
	if ms := pad(t, tl, base.Add(20*time.Millisecond)); ms != 20 {
		t.Fatalf("凑够 20ms 应发一条 20ms，得到 %d", ms)
	}
}

// TestStreamTimelineStallDoesNotInflate 是「莫名其妙静一下」的回归用例：
// 读停顿 300ms 后 WASAPI 一次性吐出一块 300ms 的积压内容，时间轴只能前进 300ms。
// 若按读取时刻锚定（旧实现），同一段时间会被算成 600ms，客户端缓冲被撑高一倍，
// 到上限就被硬切。
func TestStreamTimelineStallDoesNotInflate(t *testing.T) {
	base := time.Now()
	tl := &streamTimeline{contentEnd: base}

	tl.advance(300 * time.Millisecond) // 积压块：内容 300ms
	now := base.Add(300 * time.Millisecond)
	if ms := pad(t, tl, now); ms != 0 {
		t.Fatalf("积压块已覆盖整段时间，不应再补，得到 %d", ms)
	}
	// 时间轴没有被算成 600ms：再过 0ms 仍不补
	if ms := pad(t, tl, now); ms != 0 {
		t.Fatalf("时间轴虚高，得到 %d", ms)
	}
}

// TestStreamTimelineStallPadsLostTime 校验「停顿期间音频被系统丢掉」的情况：
// WASAPI 只还回一块 10ms 的新音频，剩下的 290ms 必须补静音，否则客户端时间轴
// 会永久落后，缓冲一路往下掉。
func TestStreamTimelineStallPadsLostTime(t *testing.T) {
	base := time.Now()
	tl := &streamTimeline{contentEnd: base}

	tl.advance(10 * time.Millisecond) // 只还回 10ms
	now := base.Add(300 * time.Millisecond)
	if ms := pad(t, tl, now); ms != 290 {
		t.Fatalf("应补 290ms，得到 %d", ms)
	}
}

// TestStreamTimelineAdvanceThenPad 校验真实音频块会推进时间轴，
// 之后同一段时间不会再被补一次静音（否则客户端的缓冲会被撑高）；
// 音频恢复前要把攒着的静音余额刷出去，避免顺序错乱。
func TestStreamTimelineAdvanceThenPad(t *testing.T) {
	base := time.Now()
	tl := &streamTimeline{contentEnd: base}

	// 一块 10ms 音频送到 base+10ms
	tl.advance(10 * time.Millisecond)
	if ms := pad(t, tl, base.Add(10*time.Millisecond)); ms != 0 {
		t.Fatalf("刚送过音频不应补静音，得到 %d", ms)
	}
	// 再往后 5ms 没有音频 → 攒 5ms（不足一条，先不发）
	if ms := pad(t, tl, base.Add(15*time.Millisecond)); ms != 0 {
		t.Fatalf("5ms 不足一条通知粒度，得到 %d", ms)
	}
	if ms := tl.flushPending(); ms != 5 {
		t.Fatalf("音频恢复前应把 5ms 余额刷出去，得到 %d", ms)
	}
	if ms := tl.flushPending(); ms != 0 {
		t.Fatalf("重复刷应为 0，得到 %d", ms)
	}

	// 迟到的音频块把时间轴推到块尾，后续从块尾继续算
	tl.advance(10 * time.Millisecond) // 时间轴 → base+25ms
	if ms := pad(t, tl, base.Add(25*time.Millisecond)); ms != 0 {
		t.Fatalf("块尾处不应补，得到 %d", ms)
	}
	if ms := pad(t, tl, base.Add(45*time.Millisecond)); ms != 20 {
		t.Fatalf("块尾之后 20ms 应补 20ms，得到 %d", ms)
	}
}
