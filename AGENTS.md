# AGENTS.md — AudioStream

Real-time PC audio streaming tool. Captures system audio output (speaker) on one machine and transmits it over the network for playback on another machine or browser.

## Build / Test / Lint

```powershell
# Build the Windows CLI without a C compiler (no embedded SMTC DLL)
$env:CGO_ENABLED='0'
go build -ldflags='-s -w' -o server.exe ./cmd/server

# Windows convenience script
.\build.ps1

# Windows Wails desktop sender (WebView2 runtime required to run)
.\build-desktop.ps1

# Tests
go test ./...
# Lint equivalent:
go vet ./...
```

Windows WASAPI and the Wails desktop sender support pure Go builds. The existing `build.ps1` also handles the optional native SMTC DLL; the desktop build does not bundle or enable SMTC.

## Architecture

```
┌─ cmd/server ─────────────────────────────┐
│  capture goroutine  ─── WebSocket Hub    │
│  (WASAPI / FFmpeg)         │             │
└──────────────────────────────────────────┘
                          │
                     HTTP :8080
                          │
┌── Browser ──────────────────────────────┐
│  AudioContext + WebSocket               │
└─────────────────────────────────────────┘
```

Data flow: **system audio → Capture interface → WebSocket → Browser AudioContext**

## Module Tree

| Path | Responsibility |
|------|---------------|
| `cmd/server/main.go` | CLI entry: flags, terminal QR code, signal handling |
| `cmd/desktop/` | Windows Wails sender control panel and embedded frontend |
| `internal/stream/` | Capture and web streaming lifecycle shared by CLI and desktop |
| `internal/capture/` | `Capture` interface + 3 implementations |
| `internal/capture/capture.go` | `Capture` interface (`Format`, `Start`, `Read`, `Stop`, `Close`), `Format` struct, `NewLoopback()` factory |
| `internal/capture/wasapi.go` | Windows WASAPI loopback via go-wca. **Requires `runtime.LockOSThread()`** for COM thread affinity |
| `internal/capture/ffmpeg.go` | FFmpeg subprocess capture. Lists devices, auto-detects Stereo Mix. Build tag: `!stub` |
| `internal/capture/capture_stub.go` | Non-Windows stub returning `ErrUnsupportedPlatform`. Build tag: `!windows` |
| `internal/webplayer/webplayer.go` | HTTP/WebSocket server. Broadcasts 16-bit PCM to browser clients. Converts 32-bit float → 16-bit int on the fly |
| `internal/webplayer/player.html` | Embedded web UI (embed.FS). Uses AudioContext + scheduled BufferSource for gap-free playback |
| `build.ps1` | Windows build script (sets CGO_ENABLED, builds server binary) |

## Key Files & Conventions

### Build constraints
- `capture_stub.go`: `//go:build !windows`
- `wasapi.go`: `//go:build windows`
- `ffmpeg.go`: `//go:build !stub` — always included unless explicitly excluded

### Capture interface pattern
```go
type Capture interface {
    Format() Format
    Start() error
    Read(data []byte) (int, error)
    Stop() error
    Close() error
}
```

### Error handling
- Error wrapping with `%w` throughout
- Chinese log prefix convention (e.g. `[AudioStream Server]`, `[WebPlayer]`)
- Server uses `log.Fatalf` for startup errors, `log.Printf` for runtime errors

### COM thread affinity (critical)
Functions in `wasapi.go` **must** call `runtime.LockOSThread()` before `ole.CoInitializeEx()` and `runtime.UnlockOSThread()` before `Close()` returns. All COM operations (`GetDefaultAudioEndpoint`, `Activate`, `GetMixFormat`, `Initialize`, `GetBufferSize`, `GetService`, `Start`, `Stop`, `Read`, `Release`) must execute on the same OS thread. `internal/stream.Run` keeps capture startup, reads, and cleanup on the same goroutine.

### Drain all pending packets per `Read` (critical)
`Read` returns **every packet currently queued**, not one packet (`drainPackets`). WASAPI wakeups follow the *engine* period while packets are cut at the *device* period; when the device period is shorter (another app opened a low-latency stream — measured 7.3ms vs 10ms), consuming one packet per wakeup falls permanently behind and the engine silently overwrites the backlog. Symptom: capture real-time factor pinned at 0.73x in the heartbeat, audible periodic drop-outs. Never return a partial packet — if it does not fit, leave it queued for the next call.

### WebSocket protocol
1. Server sends JSON format: `{"type":"format","sample_rate":...,"channels":...,"bits_per_sample":16}`
2. Server sends binary 16-bit PCM frames (one `Read` — one or more WASAPI packets; ~7–30ms typical, bounded by the read buffer) shipped immediately — no fixed-size packetization wait
3. Server pushes media state JSON (500ms poll): `{"type":"state","playing":...,"muted":...}` — `muted` 为默认渲染端点静音状态
4. Server keeps a **real-time timeline** and pushes silence for every moment it has no audio: `{"type":"silence_skipped","ms":N}`. Two sources of "no audio" are covered by the same mechanism — 静音门控丢弃静音块，以及**引擎空闲**（系统完全不出声时 WASAPI 的 `Read` 直接返回 0 字节，一个包都不产生）。**时间轴只按内容时长前进**（`streamTimeline.advance(dur)` 累加，绝不以「读取时刻」为锚点）：读停滞后 WASAPI 会把积压内容一次性吐出来，那段数据的读取时刻已经是 now，锚定 now 等于把同一段时间算两遍，客户端缓冲被撑高（实测 120ms → 793ms）到上限硬切，听感「莫名其妙静一下」。时间轴落后真实时间的部分才补静音（`streamTimeline.padTo`）：静音块被门控丢弃时每块都补，读不到数据时由 20ms 看门狗在超过 80ms 无读入后接管；补的通知攒够 20ms 发一条（否则 100 条/秒的控制消息会把队列塞满、丢掉补偿）。客户端收到后向播放缓冲注入等量静音（见 `internal/webplayer/player.html` 的 `feedSilence`）。**补静音的分块必须远小于浏览器缓冲（默认 120ms）**：500ms 一块时客户端要空等 500ms 才收到第一批注入，缓冲先被抽干；随后一次性塞入 500ms 静音，水位涨到 ~1s，恢复播放时被 `trimBacklog` 硬切回目标——切点落在音乐起始处，听感就是「跳过」。实测口径：`cmd/server` 下的探针式验证看「音频ms + 静音ms ≈ 墙钟」，正常应稳定在 ±10ms 以内；缺口持续变大就是这条时间轴出问题了
5. Client text commands: `{"type":"command","action":"play_pause|previous|next|seek_to|set_volume|get_state|set_bitrate|set_mute",...}`；`set_mute` 携带 `"mute":true|false`，静音电脑扬声器（loopback 采集在端点静音之前，串流不受影响，见 `internal/webplayer/endpointmute.go`）
6. Client periodically reports playback-side metrics: `{"type":"client_stats","buffered_ms":..,"target_ms":..,"underruns":..,"resync_ms":..,"output_ms":..,"engine":"worklet|fallback"}` — 浏览器端缓冲水位与欠载次数只有浏览器自己知道，`/stats` 的 `browser` 段就是这些数据的快照（`age_ms` 为距上次上报的毫秒数）。服务端指标全绿但听感卡顿时，先看这里

## CLI Flags

| Flag | Default | Description |
|------|---------|-------------|
| `-web` | `:8080` | Web player address (empty = disable) |
| `-capture` | `wasapi` | `wasapi` or `ffmpeg` |
| `-device` | `""` | FFmpeg device name (auto-detect if empty) |
| `-list-devices` | `false` | List FFmpeg audio devices and exit |
| `-buf` | `65536` | Audio buffer size (bytes) |
| `-log` | `""` | Debug log categories: `all` or a comma list of `wasapi,ffmpeg,webplayer,media,capture,latency` |
| `-log-normal` | `false` | Keep normal logs visible while `-log` is on |
| `-smtc` | `false` | Enable SMTC media-state queries. **Off by default**: SMTC is hosted by `explorer.exe`; any SMTC interaction (session-manager creation, session enumeration, async metadata) can freeze Explorer on affected systems, regardless of frequency. When off, `querySMTCState` returns nil and playback state falls back to WASAPI audio-energy detection; media-control commands (SendInput virtual keys) are unaffected. SMTC tests skip unless `AUDIOSTREAM_SMTC=1` is set |

## Logging (two streams)

`internal/logx` owns both streams; `main` no longer calls `log.SetPrefix/SetFlags` directly — it passes them via `logx.Config`.

- **Debug** — `logx.Debugf(category, ...)`, gated per category by `-log`, always written to stderr.
- **Normal** — plain `log.Printf` / `log.Println` anywhere in the tree. Enabling any `-log` category puts the process in debug mode and points the std logger at `io.Discard`, so normal logs (ours *and* third-party libs') vanish unless `-log-normal` is passed. Non-fatal error logs follow this same gate.
- **Fatal** — use `logx.Fatalf`, never `log.Fatalf`: it bypasses the gate so a startup failure in debug mode can't become a silent `exit 1`.

Banner / QR code / update notice / device list go through `fmt.Print*` to stdout and are unaffected by either switch — they are program UI, not logs.

## Internal latency (`-log latency`)

`internal/webplayer/latency.go` instruments the server-side pipeline. Every 2s window it aggregates avg/max per stage and prints one line when the `latency` category is on; the same snapshot is served as the `latency` field of `GET /stats`.

Stages, in pipeline order: `capture_block` (audio duration of one `Read` block — the inherent device-buffer cost) → `ingest_queue` (capture → process goroutine) → `convert` (silence check + 32→16 bit + append) → `packetize` (block → send-packet handoff; ≈0 since each capture block is shipped whole — WASAPI block length is not exactly 10ms, and accumulating to a fixed packet size used to add ~10ms of waiting per packet) → `client_queue` → `socket_write`. `total` is measured end to end per packet (device → `WriteMessage` returned) via a timestamp carried in `ingestItem.at` → `Hub.accumOriginNano` → `audioFrame.originNano`, so it is not the sum of the stage averages. `ingest_dropped` / `client_dropped` count packets dropped by the drop-oldest backpressure.

Browser-side playback buffering is **not** included — that is the page's 「缓冲」 readout (worklet ring-buffer depth; target = BUF slider, default 120ms). The page also shows 「输出延迟」 (`AudioContext.baseLatency + outputLatency`, device-dependent, typically 40–60ms on Windows) — not reducible from JS. Backlog handling: the worklet skips back to target when buffered exceeds target+400ms (`resyncMs`), digests smaller excess at ≤4%/s, so latency recovers in seconds after a stall instead of tens of seconds. The same numbers are mirrored into `/stats` → `browser[]` via the client's `client_stats` report (buffer, target, underruns, engine, `age_ms`), so a "sounds bad but server metrics are green" case can be diagnosed without touching the page.

Client-side stutter triage lives in the same panel:
- 「断音」 = worklet underrun count (ring buffer drained → fade out + re-prime). It is the decisive signal: if it grows, the target buffer is too shallow for the link/jank; if it stays 0 while dropouts are audible, the cause is upstream (capture / source app), not the player. A counter that climbs right after playback starts usually means the buffer was starved while the source was silent — check `/stats` `browser[].buffered_ms` at that moment.
- 「播放引擎」 = actual path. `AudioWorklet` is the ring-buffer path; anything else means the page silently fell back to per-packet `BufferSource` scheduling, which is far more glitch-prone. **`AudioWorklet` only exists in a secure context**: `http://192.168.x.x:8080`（局域网/手机访问的唯一形态）拿不到 `audioContext.audioWorklet`，页面必然走回退引擎；只有 `http://127.0.0.1` / `localhost` 才有 worklet。所以回退路径不是「兜底」而是常态：它的目标缓冲抬高到 `max(240, 滑块)`（`playbackTargetMs()`），并且用独立的 `fallbackUnderruns` 计数上报「断音」（否则界面永远显示 0，把引擎差异误当成服务端卡顿）。
- Adaptive target: repeated underruns within 8s raise an extra margin (first repeat +60ms, then +20ms each, cap 200ms) on top of the slider; 30s clean decays it back in 20ms steps (one 20ms step per 5s). A single isolated stall never moves it. Baseline latency stays at the slider value. The +60ms first step exists because a link jittering near the buffer depth otherwise loses 5–6 frames before it stabilizes.
- Re-prime depth is 90ms (not 60ms): on a link that just starved once, 60ms re-primes straight back into the same jitter and produces a burst of consecutive underruns.
- Main-thread discipline: `receivePCM` runs ~100×/s. Stats DOM writes are throttled to 5Hz and the waveform canvas is only resized when its CSS size changes — assigning `canvas.width` every frame reallocates the bitmap and forces synchronous layout 60×/s, which delays WebSocket message handling enough to starve the audio thread.

## Git Workflow
- No git repository detected. The project is a standalone working directory.

## Tips for AI Agents

1. **WASAPI captures at system mixer format** — often 96kHz 32-bit float, not the 48kHz 16-bit mentioned in the README. The webplayer hub auto-converts 32→16 bit.

2. **Capture lifecycle is testable** — the `Capture` interface is mockable directly; `internal/stream/service_test.go` covers startup and shutdown.

3. **Dependencies are version-pinned** in `go.mod`. Update via `go get -u` and commit `go.sum`.

4. **`gorilla/websocket` is an indirect dep** — listed under `// indirect` in `go.mod` but actively used by `internal/webplayer`. This is a quirk of how it was added; don't let `go mod tidy` remove it.

5. **FFmpeg backend** requires FFmpeg on PATH. `server.exe -list-devices` shows available audio inputs. On this system, "立体声混音 (Realtek High Definition Audio)" works for system audio loopback.
