package silence

import (
	"encoding/binary"
	"math"
	"testing"
)

// 阈值语义回归：只过滤真正的数字静音（≈ -60dB）。
// 阈值抬高会把弱音段落整块丢弃，浏览器缓冲耗尽后欠载重蓄水，听感「跳过」。

func int16Bytes(samples ...int16) []byte {
	data := make([]byte, len(samples)*2)
	for i, s := range samples {
		binary.LittleEndian.PutUint16(data[i*2:], uint16(s))
	}
	return data
}

func float32Bytes(samples ...float32) []byte {
	data := make([]byte, len(samples)*4)
	for i, s := range samples {
		binary.LittleEndian.PutUint32(data[i*4:], math.Float32bits(s))
	}
	return data
}

func TestIsSilentInt16(t *testing.T) {
	cases := []struct {
		name string
		data []byte
		want bool
	}{
		{"全零", int16Bytes(0, 0, 0, 0), true},
		{"全部低于阈值(≤32)", int16Bytes(32, -32, 10, -10), true},
		{"含一个超阈值样本", int16Bytes(0, 0, 33, 0), false},
		{"负向超阈值", int16Bytes(0, -100, 0), false},
		{"空数据", nil, true},
		{"奇数长度按整样本判断", []byte{32, 0, 0xFF}, true}, // 仅一个完整样本 32
	}
	for _, c := range cases {
		if got := IsSilent(c.data, 16); got != c.want {
			t.Errorf("%s: IsSilent = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestIsSilentFloat32(t *testing.T) {
	cases := []struct {
		name string
		data []byte
		want bool
	}{
		{"全零", float32Bytes(0, 0, 0), true},
		{"全部低于阈值(≤0.001)", float32Bytes(0.001, -0.0005, 0), true},
		{"含一个超阈值样本", float32Bytes(0, 0.002, 0), false},
		{"负向超阈值", float32Bytes(-0.5), false},
		{"空数据", nil, true},
	}
	for _, c := range cases {
		if got := IsSilent(c.data, 32); got != c.want {
			t.Errorf("%s: IsSilent = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestIsSilentUnknownBitDepth(t *testing.T) {
	// 未知位深必须保守地视为非静音（宁可多发也不丢可听内容）
	if IsSilent(int16Bytes(0), 24) {
		t.Error("未知位深应返回 false（非静音）")
	}
}

func TestPeak(t *testing.T) {
	if got := Peak(int16Bytes(0, -16384, 100), 16); got != 0.5 {
		t.Errorf("int16 峰值 = %v, want 0.5", got)
	}
	if got := Peak(float32Bytes(0.25, -0.5), 32); got != 0.5 {
		t.Errorf("float32 峰值 = %v, want 0.5", got)
	}
	if got := Peak(nil, 16); got != 0 {
		t.Errorf("空数据峰值 = %v, want 0", got)
	}
	if got := Peak(int16Bytes(0), 24); got != 0 {
		t.Errorf("未知位深峰值 = %v, want 0", got)
	}
}
