//go:build !stub
// +build !stub

package capture

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"

	"audiostream/internal/logx"
)

// ffmpegCapture 使用 FFmpeg 子进程捕获系统音频
type ffmpegCapture struct {
	ctx      context.Context
	cmd      *exec.Cmd
	stdout   *io.PipeReader
	stopRead func() bool
	format   Format
	devName  string
	started  bool
	closed   bool
	mu       sync.Mutex
	doneCh   chan struct{}
}

// ListFFmpegDevices 列出 FFmpeg 可用的音频输入设备
func ListFFmpegDevices() ([]string, error) {
	return listFFmpegDevices(context.Background())
}

func listFFmpegDevices(ctx context.Context) ([]string, error) {
	// 尝试多种 FFmpeg 输入格式找到可用的音频设备
	var devices []string

	// 1. 尝试 DirectShow (Windows)
	devs, err := listDShowDevices(ctx)
	if err == nil && len(devs) > 0 {
		devices = append(devices, devs...)
	}

	// 2. 尝试 WASAPI (Windows)
	devs, err = listWASAPIDevices(ctx)
	if err == nil && len(devs) > 0 {
		devices = append(devices, devs...)
	}

	// 3. 尝试 PulseAudio (Linux)
	devs, err = listPulseDevices(ctx)
	if err == nil && len(devs) > 0 {
		devices = append(devices, devs...)
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(devices) == 0 {
		return nil, fmt.Errorf("未找到 FFmpeg 可用的音频设备")
	}
	return devices, nil
}

// listDShowDevices 列出 DirectShow 音频设备
func listDShowDevices(ctx context.Context) ([]string, error) {
	cmd := ffmpegCommand(ctx, "-list_devices", "true", "-f", "dshow", "-i", "dummy")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	cmd.Run() // 预期会失败，但 stderr 中有设备列表

	var devices []string
	re := regexp.MustCompile(`"([^"]+)"\s+\(audio\)`)
	matches := re.FindAllStringSubmatch(stderr.String(), -1)
	for _, m := range matches {
		devices = append(devices, m[1])
	}
	return devices, nil
}

// listWASAPIDevices 列出 WASAPI 音频设备
func listWASAPIDevices(ctx context.Context) ([]string, error) {
	cmd := ffmpegCommand(ctx, "-list_devices", "true", "-f", "wasapi", "-i", "dummy")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	cmd.Run() // 预期会失败

	var devices []string
	re := regexp.MustCompile(`"([^"]+)"\s+\(audio\)`)
	matches := re.FindAllStringSubmatch(stderr.String(), -1)
	for _, m := range matches {
		devices = append(devices, m[1])
	}
	return devices, nil
}

// listPulseDevices 列出 PulseAudio 设备
func listPulseDevices(ctx context.Context) ([]string, error) {
	cmd := ffmpegCommand(ctx, "-sources", "pulse", "-f", "pulse", "-i", "dummy")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	cmd.Run()

	var devices []string
	re := regexp.MustCompile(`"([^"]+)"`)
	matches := re.FindAllStringSubmatch(stderr.String(), -1)
	for _, m := range matches {
		devices = append(devices, m[1])
	}
	return devices, nil
}

// findStereoMix 在设备列表中查找立体声混音或扬声器设备
func findStereoMix(devices []string) string {
	// 优先找"立体声混音"、"Stereo Mix"
	preferred := []string{"立体声混音", "Stereo Mix", "stereo", "mix"}
	for _, dev := range devices {
		lower := strings.ToLower(dev)
		for _, pref := range preferred {
			if strings.Contains(lower, strings.ToLower(pref)) {
				return dev
			}
		}
	}
	// 其次找麦克风或输入设备
	if len(devices) > 0 {
		return devices[0]
	}
	return ""
}

// NewFFmpegContext 创建 FFmpeg 捕获实例。取消 ctx 会终止子进程，解阻塞 Read。
// 如果 deviceName 为空，自动查找最佳设备。
func NewFFmpegContext(ctx context.Context, deviceName string) (Capture, error) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		return nil, ErrFFmpegNotFound
	}
	// 如果没有指定设备名，自动检测
	if deviceName == "" {
		devices, err := listFFmpegDevices(ctx)
		if err != nil {
			return nil, fmt.Errorf("FFmpeg 自动检测设备失败: %w", err)
		}
		logx.Debugf("ffmpeg", "FFmpeg: 自动检测到 %d 个设备", len(devices))
		deviceName = findStereoMix(devices)
		if deviceName == "" {
			return nil, fmt.Errorf("未找到可用的音频设备，可用设备: %s", strings.Join(devices, ", "))
		}
		logx.Debugf("ffmpeg", "FFmpeg: 自动选择设备 %q", deviceName)
	}

	// 构建 FFmpeg 命令
	// 输出格式: 16-bit 立体声 PCM, 48000Hz
	args := []string{
		"-hide_banner",
		"-loglevel", "error",
		"-f", "dshow",
		"-i", "audio=" + deviceName,
		"-f", "s16le",
		"-acodec", "pcm_s16le",
		"-ar", "48000",
		"-ac", "2",
		"-",
	}

	cmd := ffmpegCommand(ctx, args...)
	logx.Debugf("ffmpeg", "FFmpeg: 命令行 ffmpeg %s", strings.Join(args, " "))

	return &ffmpegCapture{
		format: Format{
			SampleRate:    48000,
			Channels:      2,
			BitsPerSample: 16,
		},
		ctx:     ctx,
		devName: deviceName,
		cmd:     cmd,
		doneCh:  make(chan struct{}),
	}, nil
}

func (fc *ffmpegCapture) Format() Format {
	return fc.format
}

func (fc *ffmpegCapture) Start() error {
	fc.mu.Lock()
	defer fc.mu.Unlock()

	if fc.closed {
		return fmt.Errorf("捕获器已关闭")
	}
	if fc.started {
		return nil
	}

	// Let cmd copy stdout into a Go pipe. Closing this reader unblocks Read
	// on cancellation even if a descendant inherited the child's pipe handles.
	stdout, writer := io.Pipe()
	stderr := &ffmpegDiagnostics{}
	fc.cmd.Stdout = writer
	fc.cmd.Stderr = stderr
	fc.cmd.WaitDelay = 600 * time.Millisecond
	if err := fc.cmd.Start(); err != nil {
		stdout.Close()
		writer.Close()
		return fmt.Errorf("启动 FFmpeg 失败: %w", err)
	}

	fc.stdout = stdout
	fc.stopRead = context.AfterFunc(fc.ctx, func() { stdout.Close() })
	fc.started = true
	logx.Debugf("ffmpeg", "FFmpeg: 子进程已启动 (PID: %d)", fc.cmd.Process.Pid)
	go func() {
		err := fc.cmd.Wait()
		if err != nil && stderr.buf.Len() != 0 {
			err = fmt.Errorf("%w: %s", err, strings.TrimSpace(stderr.buf.String()))
		}
		writer.CloseWithError(err)
		close(fc.doneCh)
	}()
	return nil
}

func (fc *ffmpegCapture) Read(data []byte) (int, error) {
	fc.mu.Lock()
	started := fc.started
	closed := fc.closed
	fc.mu.Unlock()

	if !started {
		return 0, fmt.Errorf("捕获器未启动")
	}
	if closed {
		return 0, io.EOF
	}

	return fc.stdout.Read(data)
}

func (fc *ffmpegCapture) Stop() error {
	fc.mu.Lock()
	defer fc.mu.Unlock()

	if !fc.started || fc.closed {
		return nil
	}

	fc.stdout.Close()
	// 终止 FFmpeg 进程
	if fc.cmd != nil && fc.cmd.Process != nil {
		logx.Debugf("ffmpeg", "FFmpeg: 终止子进程 (PID: %d)", fc.cmd.Process.Pid)
		fc.cmd.Process.Kill()
	}

	fc.started = false
	return nil
}

func (fc *ffmpegCapture) Close() error {
	fc.mu.Lock()
	defer fc.mu.Unlock()

	if fc.closed {
		return nil
	}
	fc.closed = true

	if fc.cmd != nil && fc.cmd.Process != nil {
		fc.stopRead()
		fc.stdout.Close()
		fc.cmd.Process.Kill()
		// 等待进程结束
		<-fc.doneCh
	}

	return nil
}

// Preserve the first FFmpeg errors without growing memory for a long stream.
type ffmpegDiagnostics struct{ buf bytes.Buffer }

func (d *ffmpegDiagnostics) Write(p []byte) (int, error) {
	const maxBytes = 8192
	if room := maxBytes - d.buf.Len(); room > 0 {
		d.buf.Write(p[:min(room, len(p))])
	}
	return len(p), nil
}

// DeviceName 返回当前使用的音频设备名
func (fc *ffmpegCapture) DeviceName() string {
	return fc.devName
}
