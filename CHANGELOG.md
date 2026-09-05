# Changelog

本项目的版本更新记录。格式参考 [Keep a Changelog](https://keepachangelog.com/zh-CN/1.1.0/)，版本号遵循[语义化版本](https://semver.org/lang/zh-CN/)。

## [未发布]

### 🐛 修复

- **消除静音门控引发的偶发「跳过/卡顿」**：
  - WebPlayer 处理线程不再对每个包做二次静音丢弃：此前它会绕过捕获循环的滞回，把滞回窗口内的静音块立即丢掉，弱音/短静音段落照样被切
  - WASAPI SILENT 标志改为返回等长零 PCM：这段帧仍占用真实播放时长，时间线保持连续；`Read` 返回 0 字节仅表示暂无可读包，不再推进静音滞回
  - 服务端丢弃静音期间按约 500ms 分块推送 `silence_skipped` 控制消息，浏览器向播放缓冲注入等量静音：缓冲水位不塌陷、时间线连续，静音结束音频无缝衔接，不再触发欠载重蓄水与淡入淡出循环（回退路径同样按静音时长补排空隙）
  - 丢弃滞回 200ms → 500ms：歌曲间隙、gapless 转场、换气停顿等 500ms 内的静音段整段照发（客户端缓冲天然覆盖，不依赖客户端是否支持静音注入），只有真正的长停顿才丢弃并通知注入
  - worklet 欠载重蓄水后的缓冲回补提速：偏低方向修正上限 2% → 5%（偏高方向仍 2%），欠载后数秒的"低缓冲脆弱窗口"从约 9.5s 缩短到约 4s，期间再遇静音丢弃不易二次欠载
  - 心跳日志「已读取 N 包」改为统计全部读取：此前只数非静音包，静音密集时「检测静音」可能大于「已读取」包数
- **诊断增强**：心跳日志新增窗口峰值电平（dBFS）；`-log capture` 下被丢弃的静音段结束时输出段长与段内/前块/后块峰值，可直接区分「真数字静音」与「仅低于阈值的弱音内容」

### ✨ 新增

- **浏览器端延迟大幅降低 + 播放缓冲可调**：
  - 默认播放目标缓冲 250ms → 120ms（局域网下端到端延迟约 300ms → 约 170ms），欠载恢复 60ms 快速蓄水不变
  - 「播放设置」新增「播放缓冲」滑块（60–500ms 实时生效，无需重连；worklet 运行时调整目标水位，多出水由漂移修正温和消化），选择经 localStorage 记忆——听音乐可拉大缓冲求稳，看视频/玩游戏可拉到 60ms 求低延迟

### 🔧 其他

- **调试日志防刷屏**：新增 `logx.DebugfEvery` 按 key 限频输出；移除逐包打印的 `Read`/转换/累积缓冲调试行，`暂无可读包`、`静音缓冲区`、`广播` 限频 2s 一条，静音段诊断只在发生丢弃时输出

- **mediaseek 命令注入模式收敛**（Mimosa 扫描高危，实际数值已强制 `%d` 格式化、不可注入）：脚本文本改纯常量经 stdin 递交（argv 全字面量），进度/音量数值经环境变量传递；音量脚本抽为 `mediavolume.ps1` 嵌入，行为不变

## [v1.3.0] - 2026-08-06

### ✨ 新增

- **SMTC 媒体状态查询增强**（`-smtc`，默认关闭）：固定线程 worker + 懒加载 DLL，单次查询开销降至几毫秒，轮询间隔 1s。SMTC 由 `explorer.exe` 承载，任何交互都可能冻结资源管理器，故默认关闭；关闭时播放状态回退 WASAPI 音频能量检测，媒体控制键（SendInput）不受影响
- **日志系统增强**：调试日志（`-log` 分类）与正常日志分流；新增 `latency` 延迟类别，`GET /stats` 提供服务端管线各阶段延迟快照

### 🐛 修复

- **消除音乐正常播放时的偶发「跳过」**：
  - 静音阈值 800/-32dB → 32/-60dB，只过滤真正的数字静音，弱音前奏、人声间隙、淡入淡出不再被整块丢弃
  - 采集循环加单向滞回：连续 200ms 静音才开始丢弃，声音恢复立即发送
  - 浏览器目标缓冲 120ms → 250ms，欠载恢复快速蓄水（60ms）
  - 客户端发送队列 32 → 64（640ms 网络抖动吸收）
- **消除爆音与混叠**：重采样改有状态抗混叠，Flush 异步化避免 resampler 并发竞争，worklet 欠载/恢复加淡入淡出
- **修复启动断音与服务端分包延迟**

### 🚀 性能

- 引入独立音频处理线程，捕获与广播解耦，提升实时性

## [v1.2.1] - 2026-07-25

### 🐛 修复

- **温和消化时钟漂移，消除长时播放周期性顿挫**：捕获声卡与回放声卡物理时钟存在单向慢漂移，旧逻辑攒到硬阈值后 `clearPlaybackQueue` 一刀切，把缓慢漂移放大成周期性可听断音。现改为每包按缓冲深度偏离量对 `nextPlayTime` 做亚毫秒修正（±2ms、20ms 死区），漂移边累积边消化，不靠 `playbackRate` 因此不变调
- 目标缓冲 0.15s → 0.12s（漂移已持续消化，无需留大余量）；`maxBufferSeconds=2.0` 保留为网络恢复后极端积压兜底
- 客户端发送队列 4 → 32（80ms → 640ms，吸收 WebSocket 写抖动避免丢包）

## [v1.2.0] - 2026-07-17

### ✨ 新增

- **`set_mute` 命令静音电脑扬声器，串流不受影响**：`IAudioEndpointVolume` 端点静音控制（幂等，带 GetMute 校验）；部分驱动（如 Realtek 硬件音量）SetMute 返回「函数不正确」时自动回退 VK_VOLUME_MUTE 媒体键并轮询校验。loopback 采集在端点静音之前，静音扬声器不影响串流
- 媒体状态推送新增 `muted` 字段，随 500ms 轮询广播给所有客户端

## [v1.1.0] - 2026-07-15

### 🚀 架构重构

- **WASAPI 事件驱动捕获**：支持 `AUDCLNT_STREAMFLAGS_EVENTCALLBACK`，回退到低间隔轮询；提取 `initializeAudioClient` / `releaseStartupResources` 消除重复清理代码
- **WebPlayer 异步客户端模型**：每个连接独立 goroutine 写入（clientWriter），管道化 audio/control channel，消除 writeMu 锁争用
- 精确 20ms 音频分包，固定 `audioPacketSize` 计算；`enqueueAudio` 自动丢弃最旧超量包避免累积延迟
- 浏览器端 `clearPlaybackQueue()` 重置调度；`targetBufferSeconds` / `maxBufferSeconds` 防无限堆积
- 静音检测增加 `flushOnSilence`，`wasSilent` 状态追踪确保尾部数据刷出
- `lastNonSilentUnixNano` 改用 `atomic.Int64` 避免 `time.Now()` 竞态；连接关闭改为 `closeOnce` + done channel 信号驱动

## [v1.0.1] - 2026-07-11

### 🐛 修复

- **release workflow 上传失败**：添加 `contents: write` 权限
- **图标脚本颜色变量引用**、圆角绘制优化
- **CI 工作流改用 pwsh** 执行 PowerShell 步骤

### 🔧 其他

- `build.ps1` 补充 `go mod download` / `go mod verify` 步骤，并支持 `git pull` 自动拉取最新代码
- 更新构建工作流与 Web 播放器，添加应用图标资源

## [v1.0.0] - 2026-07-10

### 🎉 首个正式版

- **WebSocket-only 架构**：移除 TCP 传输，改为 WebSocket + mDNS 发现，浏览器可直接播放
- **媒体状态查询改用 C++/WinRT DLL**（`smtc.dll`）并清理废弃代码
- **启动流程重构**：修复 COM 线程问题，新增客户端码率控制
- **扩展码率档位**，改用最近邻重采样
- **启动时自动检测更新**
- CI：GitHub Actions 构建工作流、`.gitattributes` 强制 Go 文件 LF 行尾、README 重写

### 🐛 修复

- WebSocket 读超时挂错 handler 导致连接 5 分钟硬关
- `smtc.dll` 改用 `/std:c++20` 修复 VS2026 构建失败
- CI 跳过依赖真实 SMTC 的测试，避免 WinRT 死锁超时
- `smtc.dll` 构建步骤移到 `go vet` 之前，解决 embed 错误

---

[Unreleased]: https://github.com/ymh0000123/AudioStream/compare/v1.3.0...HEAD
[v1.3.0]: https://github.com/ymh0000123/AudioStream/compare/v1.2.1...v1.3.0
[v1.2.1]: https://github.com/ymh0000123/AudioStream/compare/v1.2.0...v1.2.1
[v1.2.0]: https://github.com/ymh0000123/AudioStream/compare/v1.1.0...v1.2.0
[v1.1.0]: https://github.com/ymh0000123/AudioStream/compare/v1.0.1...v1.1.0
[v1.0.1]: https://github.com/ymh0000123/AudioStream/compare/v1.0.0...v1.0.1
[v1.0.0]: https://github.com/ymh0000123/AudioStream/releases/tag/v1.0.0
