# 音频卡顿修复说明

## 问题诊断

**症状**：间歇性短时间高频率"一顿一顿"

**根本原因**：
1. **静音检测阈值过低**：`thresholdInt16 = 100`（约 -48dB）将轻音乐、人声间隙误判为静音
2. **累积缓冲状态切换**：检测到静音时直接跳过广播，`accumBuf` 中未满 10ms 的尾部未发送
3. **缓冲深度跳变**：音乐恢复时浏览器端缓冲深度突然变化
4. **漂移修正触发**：浏览器端检测到偏差后调整播放速率，听感上出现卡顿

**典型场景**：
- 钢琴独奏弱音段落
- 人声间的呼吸间隙
- 交响乐 ppp → fff 过渡
- 任何动态范围大的音乐

---

## 修复内容

### 1. 提高静音检测阈值（主要修复）

**文件**：`internal/silence/silence.go`

**变更**：
```go
// 旧值
thresholdInt16   = 100   // ~-48dB
thresholdFloat32 = 0.001

// 新值
thresholdInt16   = 800   // ~-32dB，只过滤真正的数字静音
thresholdFloat32 = 0.008 // 对应 16-bit 800 的浮点等效值
```

**理由**：
- 新阈值只过滤真正的数字静音（话筒未插、播放器停止）
- -32dB 对应 16-bit PCM 约 2.4% 满幅
- 人耳可闻的最轻音乐通常超过此值
- 不会误判轻音乐段落

### 2. 添加诊断日志

**文件**：`internal/webplayer/webplayer.go`

**新增日志点**（使用 `-log webplayer` 查看）：

#### 静音跳过
```go
if silence.IsSilent(data, h.format.BitsPerSample) {
    h.accMu.Lock()
    pending := len(h.accumBuf)
    h.accMu.Unlock()
    logx.Debugf("webplayer", "WebPlayer: 静音跳过 %d 字节，当前累积 %d 字节", len(data), pending)
    return
}
```

#### 处理队列满
```go
h.lat.ingestDropped.Add(1)
logx.Debugf("webplayer", "WebPlayer: 处理队列满，丢弃最旧捕获包")
h.putBuf(old.buf)
```

#### 客户端队列满
```go
h.lat.clientDropped.Add(1)
logx.Debugf("webplayer", "WebPlayer: 客户端 %p 队列满，丢弃最旧音频包", client.conn)
```

---

## 使用方法

### 启动调试模式

```powershell
.\server.exe -log webplayer -capture wasapi
```

### 观察日志输出

#### 正常流式
应该看到连续的"累积缓冲 X/Y 字节"日志，无或很少"静音跳过"

#### 真正静音时
系统音频停止后应出现"静音跳过"，恢复时不应有"丢弃最旧包"

#### 卡顿复现时
检查是否有连续的"丢弃最旧包" + "静音跳过"交替

### 浏览器端验证

打开 Web 播放器（http://localhost:8080），查看「缓冲」指标：
- **稳定播放**：应稳定在 100-150ms
- **卡顿时**：会看到缓冲深度突然跳变（如 120ms → 300ms → 80ms）

---

## 预期效果

### 主要改进
1. 轻音乐、人声间隙不再被误判为静音
2. 音频流连续性显著提升
3. 浏览器端缓冲深度更稳定
4. 卡顿现象大幅减少

### 副作用
- 带宽略微增加（< 5%）：原本被跳过的低电平段落现在会发送
- 真正静音时的带宽节省减少

### 延迟不变
- 10ms 分包 + 120ms 目标缓冲保持不变
- 内部管道延迟不受影响

---

## 调试建议

### 测试场景

1. **钢琴独奏**：肖邦夜曲，观察弱音段落是否流畅
2. **人声 A cappella**：清唱，检查呼吸间隙是否卡顿
3. **动态音乐**：交响乐，验证 ppp → fff 过渡是否平滑
4. **长时间静音**：系统音频停止 10 秒后恢复，检查是否有爆音或丢帧

### 阈值调整

如果新阈值过高导致真正静音时仍发送数据：

1. **中间值**：`thresholdInt16 = 400`（约 -38dB）
2. **完全禁用**：注释掉 `broadcast()` 中的 `if silence.IsSilent(...)` 分支

如果新阈值仍过低导致轻音乐被误判：

1. **更高值**：`thresholdInt16 = 1000`（约 -30dB）
2. **监控日志**：用 `-log webplayer` 观察实际静音判定频率

---

## 技术细节

### 静音检测算法
```go
func isSilentInt16(data []byte) bool {
    sampleCount := len(data) / 2
    for i := 0; i < sampleCount; i++ {
        sample := int16(data[i*2]) | int16(data[i*2+1])<<8
        if sample < 0 {
            sample = -sample
        }
        if sample > thresholdInt16 {  // 逐样本检查
            return false
        }
    }
    return true  // 所有样本都低于阈值才算静音
}
```

### 浏览器端漂移修正
```javascript
const drift = (nextPlayTime - now) - targetBufferSeconds;
if (Math.abs(drift) > driftCorrectDeadbandSeconds) {
    rate = 1 + Math.max(-driftCorrectMaxRate, 
                       Math.min(driftCorrectMaxRate, drift * driftCorrectGain));
}
```

- `targetBufferSeconds = 0.12`（120ms）
- `driftCorrectDeadbandSeconds = 0.02`（20ms）
- `driftCorrectMaxRate = 0.01`（±1% 速率调整）
- `driftCorrectGain = 0.05`（修正增益）

### 累积缓冲机制
- 服务端按 10ms 分包（`audioPacketMilliseconds = 10`）
- 与 WASAPI 共享模式 10ms 周期对齐
- 每块到达即发送，消除分包等待
- 未满 10ms 的尾部在静音/停止时通过 `Flush()` 发送

---

## 回滚方案

如果修复后出现新问题：

```bash
git diff HEAD^ HEAD -- internal/silence/silence.go internal/webplayer/webplayer.go
git revert HEAD
```

或手动恢复：

```go
// internal/silence/silence.go
const (
    thresholdInt16   = 100
    thresholdFloat32 = 0.001
)
```

删除新增的三处 `logx.Debugf` 调用。

---

## 已知限制

1. **日志仅在 `-log webplayer` 开启时输出**，不影响生产性能
2. **阈值选择为经验值**，可根据实际效果在 500-1000 间调整
3. **不修改浏览器端参数**，保持 120ms 目标缓冲和 20ms 死区

---

## 修改历史

- 2025-01-XX: 初始修复 - 提高静音阈值并添加诊断日志

---

## 2026-08-06 后续修复：消除「音乐正常的跳过」

初始修复把阈值提到 800(-32dB) 反而更激进：钢琴弱音、人声间隙、淡入淡出、
歌曲间停顿等**可闻弱段落**被整块丢弃，浏览器 120ms 缓冲耗尽后欠载重蓄水，
听感就是「音乐正常播放但莫名其妙跳过/断一下」。

### 变更

1. **阈值回落到只过滤真正的数字静音**（`internal/silence/silence.go`）：
   `thresholdInt16 800→32`（约 -60dB），`thresholdFloat32 0.008→0.001`。
   可闻弱段落不再被丢弃。
2. **单向滞回**（`cmd/server/main.go`）：连续 20 个静音块（约 200ms）才真正
   开始丢弃；声音恢复的**第一个非静音块立即发送**，绝不错过恢复瞬间。
   滞回窗口内的弱音照常 `Submit`，浏览器缓冲不耗尽。
3. **加大缓冲吸收抖动**：
   - 浏览器目标缓冲 `targetBufferSeconds 0.12→0.25`（250ms）
   - 欠载恢复快速蓄水 `reprimeMs: 60`：恢复间隙从 250ms 缩到 60ms
   - 服务端客户端队列 `clientAudioQueueSize 32→64`（640ms 网络抖动吸收）

### 效果

- 正常音乐（含弱音段落）全程连续，不再出现「跳过」
- 真正的数字静音（暂停/停止）仍被丢弃，带宽节省保留
- 网络抖动 ≤ ~890ms 不再造成断音或向前跳

### 验证

```powershell
go test ./...   # 全部通过
go vet ./...    # 无告警
gofmt -l .      # 无格式问题
```

---

## 2026-11-06 修复：「刚开始播放就断音」

**现象**：页面「断音」计数在开始播放的头几秒连续上涨（实测 3 秒内 +6），「缓冲」
从 115ms 掉到 13ms，自适应目标被抬到 260ms 才稳住；听感就是开头连续「断」。

**定位（全部来自实测，不是推测）**：

1. 无头 Chrome 复现不了——它的音频设备是空的。换成真实 Chromium + 真实输出设备，
   连续音频流下 20 秒 0 断音、缓冲稳定，说明问题只出现在「这一瞬间没有音频块」的时刻。
2. 用 mock 服务按 100ms 节奏只发 `silence_skipped`：0 断音 —— 静音门控通知本身没问题。
3. 在页面里人为制造 300ms 主线程停顿：**每次停顿 +1 断音**，自适应目标每次 +20ms ——
   证明浏览器交付延迟会直接吃掉缓冲，且按 20ms 一级爬升时开场要连掉 5~6 次才稳。
4. 抓到真实现场：系统音频时有时无时，服务端读到的是**没有数据**而不是静音块——
   WASAPI loopback 在系统完全不出声时 `Read` 直接返回 0 字节，一个包都不产生。
   这段空档服务端既不补时间也不通知，浏览器只能把 120ms 缓冲耗干。

**修复**：

1. **服务端时间轴**（`cmd/server/main.go` 的 `streamTimeline`）：每发出一块音频就把
   时间轴前移块长；任何「没有音频可发」的时刻（引擎空闲、静音门控丢弃）都按经过的
   真实时间补 `silence_skipped`。两条路径从此共用一条时间轴，不再各自为政。
2. **20ms 看门狗 + 80ms 门槛**：正常出流时几乎不触发（链路抖动交给浏览器缓冲吸收，
   抢着补会把迟到的音频挤掉、缓冲被推高再回落）；只有超过 80ms 没读到数据才接管，
   按 20ms 分块补，远小于浏览器缓冲。
3. **欠载恢复蓄水 60ms → 90ms**：60ms 在抖动 ~90ms 的链路上会刚出声就二次欠载。
4. **自适应目标首次跳 +60ms**（之后仍 +20ms）：抖动明显大于设定水位时，按 20ms
   爬升要掉 5~6 次才稳得住，开场就是连续断音。
5. **浏览器指标回传**：页面每秒上报 `client_stats`，`/stats` 的 `browser` 段给出
   缓冲水位 / 目标 / 断音次数 / 播放引擎 / 距上次上报时长。服务端指标全绿但听感
   卡顿时，这是唯一能看到浏览器侧状态的入口。
6. 读数改由 500ms 定时器驱动：静音门控期间没有音频包，只靠 `receivePCM` 触发会让
   界面数字冻住（表现为「缓冲 --」）。

**验证**（真实 Chromium、真实音频设备、同一台机器）：

| 场景 | 修复前 | 修复后 |
|---|---|---|
| 系统完全不出声（引擎空闲）20 秒 | 6 次断音，缓冲 115→13ms | **0 次断音**，缓冲稳定 99–118ms |
| 连续音频 20 秒 | 0 次断音 | 0 次断音 |

`go test ./cmd/server -run TestStreamTimeline` 覆盖时间轴的补静音/推进/上限语义。

---

## 2026-09-05 后续修复：端到端延迟

实测（`-log latency` + 浏览器复测，96kHz/2ch 源）：固定 10ms 攒包与 WASAPI 实际
块长（~9.9ms）不齐，几乎每个包都要多等一个采集周期才能凑满——分包等待 9.1ms、
服务端内部总延迟 avg 39.2ms，其中 ~20ms 是纯等待；且 origin 时间戳按「包长×包数」
顺延，统计随块长漂移失真。

### 变更

1. **服务端按捕获块整块即发**（`internal/webplayer/webplayer.go`）：移除固定 10ms
   攒包（`audioPacketSize`/`audioPacketMilliseconds`），每块到达立即整块发出。
   浏览器端是环形缓冲连续播放，包长可变无影响。分包等待归零，服务端总延迟
   39ms → ~10ms（≈采集块固有耗时）。
2. **浏览器积压回同步**（`player.html` worklet）：网络/标签页卡顿后缓冲突发涨大，
   原先只能按 2%/s 消化，涨上去几十秒下不来。现在缓冲超过「目标 +400ms」直接
   丢弃积压跳回目标水位（8ms 淡入遮拼接），并在页面提示已跳过的积压量。
3. **消化上限 2%→4%**：400ms 以内的超额缓冲按最高 4%/s 收回，卡顿后延迟恢复
   时间从 ~30s 缩到 ~10s 内；稳态无速率调整，音高不受影响。
4. **连接详情新增「输出延迟」**：展示 `baseLatency + outputLatency`（Windows 典型
   40–60ms），让端到端延迟构成可见：采集 ~10ms + 服务端 ~10ms + 缓冲(滑块) +
   输出延迟。

### 效果

- 服务端内部总延迟 avg 39.2ms → ~10ms
- 卡顿后端到端延迟秒级恢复到滑块设定值，不再长期居高不下
- 默认 120ms 缓冲 + 输出延迟不变，端到端 ≈ 采集 10ms + 服务端 10ms + 缓冲 120ms
  + 输出 ~52ms ≈ 190ms（ buffering 滑块可再降）
