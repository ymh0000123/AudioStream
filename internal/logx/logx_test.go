package logx

import (
	"bytes"
	"log"
	"os"
	"strings"
	"testing"
)

// setup 把两路日志重定向到缓冲区，并在用例结束后复原全局状态。
func setup(t *testing.T, cfg Config) *bytes.Buffer {
	t.Helper()
	buf := &bytes.Buffer{}
	errStream = buf
	t.Cleanup(func() {
		errStream = os.Stderr
		alwaysLog = nil
		normalSuppressed = false
		clear(categories)
		log.SetOutput(os.Stderr)
		log.SetPrefix("")
		log.SetFlags(log.LstdFlags)
	})
	Init(cfg)
	return buf
}

func TestDebugModeSilencesNormalLogs(t *testing.T) {
	buf := setup(t, Config{Categories: "latency"})

	if !DebugMode() || !NormalSuppressed() {
		t.Fatalf("DebugMode=%v NormalSuppressed=%v, want true/true", DebugMode(), NormalSuppressed())
	}

	log.Printf("正常行NORMAL")
	Debugf("latency", "内部延迟 %dms", 20)
	Debugf("wasapi", "未启用的类别")

	out := buf.String()
	if strings.Contains(out, "正常行NORMAL") {
		t.Fatalf("debug 模式下正常日志未被静音: %q", out)
	}
	if !strings.Contains(out, "[DEBUG][latency] 内部延迟 20ms") {
		t.Fatalf("调试日志缺失: %q", out)
	}
	if strings.Contains(out, "未启用的类别") {
		t.Fatalf("未启用类别的调试日志被输出: %q", out)
	}
	if !strings.Contains(out, "-log-normal") {
		t.Fatalf("缺少静音提示: %q", out)
	}
}

func TestLogNormalKeepsBothStreams(t *testing.T) {
	buf := setup(t, Config{Categories: "latency", ShowNormal: true})

	if NormalSuppressed() {
		t.Fatal("携带 -log-normal 时不应静音正常日志")
	}

	log.Printf("正常行NORMAL")
	Debugf("latency", "调试日志")

	out := buf.String()
	if !strings.Contains(out, "正常行NORMAL") || !strings.Contains(out, "[DEBUG][latency] 调试日志") {
		t.Fatalf("两路日志应同时输出: %q", out)
	}
}

func TestWithoutDebugNormalLogsStay(t *testing.T) {
	buf := setup(t, Config{})

	if DebugMode() || NormalSuppressed() {
		t.Fatalf("未启用 -log 时 DebugMode=%v NormalSuppressed=%v, want false/false", DebugMode(), NormalSuppressed())
	}

	log.Printf("正常行NORMAL")
	Debugf("latency", "不该出现")

	out := buf.String()
	if !strings.Contains(out, "正常行NORMAL") {
		t.Fatalf("未启用 -log 时正常日志应照常输出: %q", out)
	}
	if strings.Contains(out, "不该出现") {
		t.Fatalf("未启用 -log 时不应输出调试日志: %q", out)
	}
}

func TestInitAppliesPrefixAndResetsCategories(t *testing.T) {
	buf := setup(t, Config{Categories: "all", Prefix: "[AudioStream Server] ", Flags: log.Lmsgprefix})

	for _, c := range ListCategories() {
		if !Enabled(c) {
			t.Fatalf("all 应启用类别 %q", c)
		}
	}
	Debugf("media", "媒体状态")
	if out := buf.String(); !strings.Contains(out, "[AudioStream Server] [DEBUG][media] 媒体状态") {
		t.Fatalf("调试日志前缀不符: %q", out)
	}

	// 再次 Init 应重置类别，而不是叠加。
	Init(Config{Categories: "latency"})
	if Enabled("media") {
		t.Fatal("重新 Init 后旧类别应被清除")
	}
	if !Enabled("latency") {
		t.Fatal("重新 Init 后新类别应生效")
	}
}
