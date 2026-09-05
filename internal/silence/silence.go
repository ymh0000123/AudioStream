package silence

import (
	"math"
)

const (
	// 只过滤真正的数字静音（约 -60dB）。
	// 旧值 800(-32dB) 会把钢琴弱音、人声间隙、淡入淡出、歌曲间停顿等可闻弱段落
	// 整块丢弃，浏览器端缓冲耗尽后欠载重蓄水，听感就是「音乐莫名其妙的跳过」。
	thresholdInt16   = 32    // ≈ -60dB：仅当整块所有样本都低于此值才视为静音
	thresholdFloat32 = 0.001 // 对应 16-bit 32 的浮点等效值
)

func IsSilent(data []byte, bitsPerSample int) bool {
	if len(data) == 0 {
		return true
	}

	switch bitsPerSample {
	case 16:
		return isSilentInt16(data)
	case 32:
		return isSilentFloat32(data)
	default:
		return false
	}
}

// Peak 返回 PCM 数据的绝对峰值（线性幅值，1.0 对应满幅）。
// 用于诊断：区分「真数字静音」与「仅低于静音阈值的弱音内容」。
// 位深不支持时返回 0。
func Peak(data []byte, bitsPerSample int) float64 {
	switch bitsPerSample {
	case 16:
		return peakInt16(data)
	case 32:
		return peakFloat32(data)
	default:
		return 0
	}
}

func peakInt16(data []byte) float64 {
	sampleCount := len(data) / 2
	max := int16(0)
	for i := 0; i < sampleCount; i++ {
		sample := int16(data[i*2]) | int16(data[i*2+1])<<8
		if sample < 0 {
			sample = -sample
		}
		if sample > max {
			max = sample
		}
	}
	return float64(max) / 32768
}

func peakFloat32(data []byte) float64 {
	sampleCount := len(data) / 4
	var max float32
	for i := 0; i < sampleCount; i++ {
		bits := uint32(data[i*4]) | uint32(data[i*4+1])<<8 |
			uint32(data[i*4+2])<<16 | uint32(data[i*4+3])<<24
		f := math.Float32frombits(bits)
		if f < 0 {
			f = -f
		}
		if f > max {
			max = f
		}
	}
	return float64(max)
}

func isSilentInt16(data []byte) bool {
	sampleCount := len(data) / 2
	for i := 0; i < sampleCount; i++ {
		sample := int16(data[i*2]) | int16(data[i*2+1])<<8
		if sample < 0 {
			sample = -sample
		}
		if sample > thresholdInt16 {
			return false
		}
	}
	return true
}

func isSilentFloat32(data []byte) bool {
	sampleCount := len(data) / 4
	for i := 0; i < sampleCount; i++ {
		bits := uint32(data[i*4]) | uint32(data[i*4+1])<<8 |
			uint32(data[i*4+2])<<16 | uint32(data[i*4+3])<<24
		f := math.Float32frombits(bits)
		if f < 0 {
			f = -f
		}
		if f > thresholdFloat32 {
			return false
		}
	}
	return true
}
