package webplayer

import "math"

// resampler 是有状态的抗混叠重采样器：降采样前用 4 阶 Butterworth 低通抑制混叠，
// 再线性插值重采样。所有状态（滤波器历史、插值相位、前一源样本）跨 process 调用保持，
// 因此逐包处理不会在包边界产生不连续。仅由 processLoop 单线程访问，无需加锁。
//
// 输入/输出均为 16-bit 交织 PCM，声道数不变（声道混合与位深转换由后续步骤处理）。
type resampler struct {
	srcRate, dstRate, channels int
	ratio                      float64         // srcRate/dstRate：每输出一个样本，读取位置前进的源样本数
	downsample                 bool            // 目标采样率更低时启用抗混叠低通
	coefs                      []biquadCoef    // 级联低通（4 阶 = 2 级）；仅降采样时非空
	states                     [][]biquadState // [channel][stage] 每声道独立滤波状态
	prev                       []float64       // 每声道上一个（滤波后）源样本，跨包保持
	pos                        float64         // 当前输出点相对 prev 的距离(源样本)，跨包保持
	primed                     bool
}

// biquadCoef 是二阶 IIR 滤波器的归一化系数（已除以 a0）。
type biquadCoef struct{ b0, b1, b2, a1, a2 float64 }

// biquadState 是单声道的二阶滤波器历史（直接 I 型）。
type biquadState struct{ x1, x2, y1, y2 float64 }

func (c *biquadCoef) process(s *biquadState, x float64) float64 {
	y := c.b0*x + c.b1*s.x1 + c.b2*s.x2 - c.a1*s.y1 - c.a2*s.y2
	s.x2, s.x1 = s.x1, x
	s.y2, s.y1 = s.y1, y
	return y
}

// lowpassButterworth 返回 4 阶 Butterworth 低通的两级 biquad 系数（截止 fc，采样率 fs）。
// 系数用 RBJ audio-EQ-cookbook 低通公式，两级取 4 阶 Butterworth 的品质因数。
func lowpassButterworth(fc, fs float64) []biquadCoef {
	qs := [...]float64{0.54119610, 1.30656296} // 4 阶 Butterworth 两级 Q
	w0 := 2 * math.Pi * fc / fs
	cosw0, sinw0 := math.Cos(w0), math.Sin(w0)
	coefs := make([]biquadCoef, 0, len(qs))
	for _, q := range qs {
		alpha := sinw0 / (2 * q)
		a0 := 1 + alpha
		coefs = append(coefs, biquadCoef{
			b0: (1 - cosw0) / 2 / a0,
			b1: (1 - cosw0) / a0,
			b2: (1 - cosw0) / 2 / a0,
			a1: (-2 * cosw0) / a0,
			a2: (1 - alpha) / a0,
		})
	}
	return coefs
}

// newResampler 按源/目标采样率与声道数创建重采样器。降采样时装配抗混叠低通。
func newResampler(srcRate, dstRate, channels int) *resampler {
	if channels < 1 {
		channels = 1
	}
	r := &resampler{
		srcRate:  srcRate,
		dstRate:  dstRate,
		channels: channels,
		ratio:    float64(srcRate) / float64(dstRate),
		prev:     make([]float64, channels),
	}
	if dstRate < srcRate { // 仅降采样需要抗混叠低通（升采样不产生混叠）
		r.downsample = true
		fc := float64(dstRate) * 0.45 // = 0.9×目标奈奎斯特，留 10% 过渡带
		r.coefs = lowpassButterworth(fc, float64(srcRate))
		r.states = make([][]biquadState, channels)
		for c := range r.states {
			r.states[c] = make([]biquadState, len(r.coefs))
		}
	}
	return r
}

// matches 报告该重采样器是否已按给定 src/dst/channels 配置（否则上层需重建）。
func (r *resampler) matches(srcRate, dstRate, channels int) bool {
	return r.srcRate == srcRate && r.dstRate == dstRate && r.channels == channels
}

// process 对 16-bit 交织 PCM 做抗混叠重采样，返回新的 16-bit 交织 PCM。
func (r *resampler) process(data []byte) []byte {
	ch := r.channels
	frameBytes := ch * 2
	if frameBytes <= 0 {
		return data
	}
	srcFrames := len(data) / frameBytes
	if srcFrames == 0 {
		return nil
	}
	// 输出容量预估：srcFrames/ratio 上取整再留 2 帧余量。
	outCap := (int(float64(srcFrames)/r.ratio) + 2) * frameBytes
	out := make([]byte, 0, outCap)

	sample := make([]float64, ch) // 当前源帧滤波后的各声道值
	for f := 0; f < srcFrames; f++ {
		base := f * frameBytes
		for c := 0; c < ch; c++ {
			v := float64(int16(uint16(data[base+c*2]) | uint16(data[base+c*2+1])<<8))
			if r.downsample {
				for s := range r.coefs {
					v = r.coefs[s].process(&r.states[c][s], v)
				}
			}
			sample[c] = v
		}
		if !r.primed {
			copy(r.prev, sample)
			r.primed = true
			r.pos = 0
		}
		// 线性插值重采样：输出点位于 prev 与 sample 之间 pos∈[0,1) 处；
		// 每输出一个样本 pos += ratio，pos 跨过 1 即消费当前源帧、前进到下一帧。
		for r.pos < 1.0 {
			frac := r.pos
			for c := 0; c < ch; c++ {
				out = appendInt16Clamped(out, r.prev[c]*(1-frac)+sample[c]*frac)
			}
			r.pos += r.ratio
		}
		r.pos -= 1.0
		copy(r.prev, sample)
	}
	return out
}

// appendInt16Clamped 把 float 样本钳制到 int16 范围并以小端追加到 dst。
func appendInt16Clamped(dst []byte, v float64) []byte {
	if v > 32767 {
		v = 32767
	} else if v < -32768 {
		v = -32768
	}
	s := uint16(int16(math.Round(v)))
	return append(dst, byte(s), byte(s>>8))
}
