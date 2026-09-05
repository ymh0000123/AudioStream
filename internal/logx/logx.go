// Package logx 提供两路日志：
//   - 调试日志（Debugf）：按 -log 类别开关，始终写 stderr
//   - 正常日志（标准库 log.Printf/Println）：一旦进入 debug 模式即被静音，
//     需额外携带 -log-normal 才与调试日志一同输出
package logx

import (
	"io"
	"log"
	"os"
	"strings"
	"sync"
	"time"
)

var (
	categories = map[string]bool{}

	// errStream 是两路日志的目的地，测试中可替换。
	errStream io.Writer = os.Stderr

	// alwaysLog 绕过正常日志开关，供调试日志与致命错误使用。
	alwaysLog *log.Logger

	// normalSuppressed 记录正常日志当前是否被静音。
	normalSuppressed bool
)

// Config 配置日志行为
type Config struct {
	Categories string // -log 的值：类别列表或 "all"
	ShowNormal bool   // -log-normal：debug 模式下仍输出软件正常日志
	Prefix     string // 两路日志共用的行前缀
	Flags      int    // 两路日志共用的 log 标志位
}

// Init 解析 -log 参数并配置两路日志。
// 未启用任何调试类别时正常日志照常输出；一旦进入 debug 模式，
// 正常日志默认静音，只有 ShowNormal 为真时才保留。
func Init(cfg Config) {
	parseCategories(cfg.Categories)

	alwaysLog = log.New(errStream, cfg.Prefix, cfg.Flags)
	log.SetPrefix(cfg.Prefix)
	log.SetFlags(cfg.Flags)

	normalSuppressed = DebugMode() && !cfg.ShowNormal
	if normalSuppressed {
		// 丢弃标准库 log 的全部输出：覆盖本项目与第三方库的正常日志，
		// 致命错误请走 logx.Fatalf（不受此开关影响）。
		log.SetOutput(io.Discard)
		alwaysLog.Print("[DEBUG] 仅输出调试日志，软件正常日志已静音（加 -log-normal 可一并显示）")
		return
	}
	log.SetOutput(errStream)
}

// parseCategories 解析类别列表，空串或 "all" 之外按逗号分隔。
func parseCategories(flagVal string) {
	clear(categories)
	flagVal = strings.TrimSpace(flagVal)
	if flagVal == "all" {
		for _, c := range ListCategories() {
			categories[c] = true
		}
		return
	}
	for _, c := range strings.Split(flagVal, ",") {
		if c = strings.TrimSpace(c); c != "" {
			categories[c] = true
		}
	}
}

// DebugMode 返回是否启用了任一调试类别
func DebugMode() bool {
	return len(categories) > 0
}

// NormalSuppressed 返回软件正常日志当前是否被静音
func NormalSuppressed() bool {
	return normalSuppressed
}

// Enabled 返回指定类别是否启用
func Enabled(category string) bool {
	return categories[category]
}

// ListCategories 返回所有支持的类别名
func ListCategories() []string {
	return []string{"wasapi", "ffmpeg", "webplayer", "media", "capture", "latency"}
}

// Debugf 在类别启用时输出调试日志，不受正常日志开关影响
func Debugf(category, format string, args ...interface{}) {
	if !categories[category] {
		return
	}
	logger().Printf("[DEBUG][%s] "+format, append([]interface{}{category}, args...)...)
}

// rateLimits 记录每个 key 上次 DebugfEvery 放行的时间（单调时钟）。
var rateLimits sync.Map

// DebugfEvery 是带限频的 Debugf：同一 key 在 minInterval 内只输出第一条，
// 之后静默直到间隔期满。用于热路径（每音频包一次）的调试行，
// 避免开启 -log 后刷屏；key 建议用 "类别.位置" 命名。
func DebugfEvery(key string, minInterval time.Duration, category, format string, args ...interface{}) {
	if !categories[category] {
		return
	}
	now := time.Now()
	if v, ok := rateLimits.Load(key); ok {
		if last, ok := v.(time.Time); ok && now.Sub(last) < minInterval {
			return
		}
	}
	rateLimits.Store(key, now)
	Debugf(category, format, args...)
}

// Fatalf 输出致命错误并退出：即便正常日志被静音也始终可见，
// 避免 debug 模式下启动失败变成静默退出。
func Fatalf(format string, args ...interface{}) {
	logger().Printf(format, args...)
	os.Exit(1)
}

// logger 返回始终可输出的 logger，Init 未调用时退化为默认配置。
func logger() *log.Logger {
	if alwaysLog == nil {
		alwaysLog = log.New(errStream, log.Prefix(), log.Flags())
	}
	return alwaysLog
}
