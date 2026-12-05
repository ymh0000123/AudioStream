//go:build !windows

package capture

import (
	"context"
	"os/exec"
)

func ffmpegCommand(ctx context.Context, args ...string) *exec.Cmd {
	return exec.CommandContext(ctx, "ffmpeg", args...)
}
