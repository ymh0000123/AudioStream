package webplayer

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"audiostream/internal/logx"
)

type MediaState struct {
	Type       string `json:"type"`
	Playing    bool   `json:"playing"`
	Title      string `json:"title"`
	Artist     string `json:"artist"`
	Album      string `json:"album"`
	PositionMs int64  `json:"position"`
	DurationMs int64  `json:"duration"`
	Muted      bool   `json:"muted"`
}

var (
	mediaStateMu sync.Mutex
	mediaState   *MediaState
)

// smtcState 是通过 SystemMediaTransportControls (C++/WinRT DLL) 查询到的权威播放状态。
type smtcState struct {
	HasSession bool   `json:"has_session"`
	Playing    bool   `json:"playing"`
	Title      string `json:"title"`
	Artist     string `json:"artist"`
	Album      string `json:"album"`
	PositionMs int64  `json:"position"`
	DurationMs int64  `json:"duration"`
}

// SmtcEnabled 控制是否启用 SMTC（SystemMediaTransportControls）状态查询。
// 默认关闭：SMTC 由 explorer.exe 承载，任何 SMTC 交互（创建 session manager、
// 枚举会话、异步拉取元数据）都可能冻结资源管理器（尤其系统 SMTC 组件已异常时），
// 与查询频率无关。启用方式：运行服务器时加 -smtc 标志。
// 关闭时 querySMTCState 直接返回 nil，播放状态走音频能量检测回退（WASAPI，
// 不涉及 shell）；媒体控制命令走 SendInput 虚拟键，与 SMTC 无关，不受影响。
var SmtcEnabled bool

// querySMTCState 通过 C++/WinRT DLL 查询 SMTC 播放状态。
func querySMTCState() *smtcState {
	if !SmtcEnabled {
		return nil
	}
	return querySmtcViaDLL()
}

// queryCombinedState combines the authoritative SMTC playback state with audio stream detection
// and manual pause state. The SMTC state (reported by the media app itself) is the source of truth
// for playing/paused — it reflects in-app and physical-key pauses instantly, unlike the 5s audio
// energy window which lags behind actual playback state.
// 另附带端点静音状态（muted）：500ms 轮询让手机端与本机手动静音保持同步。
func (h *Hub) queryCombinedState() *MediaState {
	state := h.queryPlaybackState()
	if m, ok := QueryEndpointMute(); ok {
		state.Muted = m
	}
	return state
}

func (h *Hub) queryPlaybackState() *MediaState {
	// 手动暂停优先：仅当浏览器端发起暂停且尚无音频恢复时认定暂停。
	// 若 SMTC 已恢复播放，则用户在别处按下了播放，自动清除手动暂停。
	if h.manuallyPaused.Load() {
		if s := querySMTCState(); s != nil && s.Playing {
			logx.Debugf("media", "[MediaState] 手动暂停中检测到 SMTC 已播放, 清除手动暂停")
			h.manuallyPaused.Store(false)
		} else if h.IsStreamingAudio() {
			// 非 SMTC 音频源恢复（如游戏/系统声音），也视为恢复
			logx.Debugf("media", "[MediaState] 手动暂停中检测到音频流, 清除手动暂停")
			h.manuallyPaused.Store(false)
		} else {
			logx.Debugf("media", "[MediaState] 手动暂停, 无音频流")
			return &MediaState{Type: "state", Playing: false}
		}
	}

	// SMTC 是播放/暂停状态的权威来源（无延迟，覆盖应用内与物理键暂停）。
	if s := querySMTCState(); s != nil {
		logx.Debugf("media", "[MediaState] SMTC: playing=%v, title=%q, pos=%d/%d", s.Playing, s.Title, s.PositionMs, s.DurationMs)
		return &MediaState{
			Type:       "state",
			Playing:    s.Playing,
			Title:      s.Title,
			Artist:     s.Artist,
			Album:      s.Album,
			PositionMs: s.PositionMs,
			DurationMs: s.DurationMs,
		}
	}

	// 回退：无 SMTC 会话（游戏/系统声音等非媒体音频源），用音频能量检测。
	if h.IsStreamingAudio() {
		name, _, ok := QueryActiveAudioSessions()
		title := "AudioStream - 系统音频"
		if ok && name != "" {
			title = name
		}
		logx.Debugf("media", "[MediaState] 无 SMTC, 流活跃, 会话: %s", title)
		return &MediaState{Type: "state", Playing: true, Title: title}
	}
	logx.Debugf("media", "[MediaState] 无 SMTC, 无音频流")
	return &MediaState{Type: "state", Playing: false}
}

func GetCachedMediaState() *MediaState {
	mediaStateMu.Lock()
	defer mediaStateMu.Unlock()
	return mediaState
}

func (h *Hub) BroadcastState(state *MediaState) {
	data, err := json.Marshal(state)
	if err != nil {
		return
	}
	logx.Debugf("media", "[MediaState] 广播状态: playing=%v, title=%q", state.Playing, state.Title)
	mediaStateMu.Lock()
	mediaState = state
	mediaStateMu.Unlock()
	for _, client := range h.snapshotClients() {
		h.enqueueControl(client, websocket.TextMessage, data)
	}
}

// StartMediaStatePoller starts periodic media state polling.
// 使用 C++/WinRT DLL 后单次查询开销极低（~几 ms），间隔 1000ms。
// 无 Web 客户端时不查询（SMTC/WASAPI 都是系统级操作，轮询空转会让
// explorer.exe 等系统组件持续承压，甚至卡死）；客户端连接时会立即
// 主动查询一次，因此首个客户端看到的仍是实时状态。
// ctx 用于控制轮询goroutine的退出。
func (h *Hub) StartMediaStatePoller(ctx context.Context) {
	go func() {
		time.Sleep(2 * time.Second)
		ticker := time.NewTicker(1000 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if h.ClientCount() == 0 {
					continue // 无客户端：不打扰系统 SMTC/WASAPI
				}
				h.BroadcastState(h.queryCombinedState())
			}
		}
	}()
}
