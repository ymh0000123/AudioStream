package capture

import (
	"context"
	"os/exec"
	"syscall"
)

func ffmpegCommand(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "ffmpeg", args...)
	// CREATE_NO_WINDOW：从图形界面启动 FFmpeg 时不要弹出控制台。
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: 0x08000000}
	return cmd
}
