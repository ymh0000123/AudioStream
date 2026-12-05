//go:build !stub

package capture

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestFFmpegProcess(t *testing.T) {
	switch os.Getenv("AUDIOSTREAM_FFMPEG_TEST") {
	case "exit":
		os.Stdout.Write([]byte{1, 2, 3, 4})
		fmt.Fprintln(os.Stderr, "mock invalid input device")
		os.Exit(1)
	case "wait":
		os.Stdout.Write([]byte{1, 2, 3, 4})
		time.Sleep(10 * time.Second)
		os.Exit(0)
	}

	for _, mode := range []string{"exit", "wait"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestFFmpegProcess$")
			cmd.Env = append(os.Environ(), "AUDIOSTREAM_FFMPEG_TEST="+mode)
			fc := &ffmpegCapture{ctx: ctx, cmd: cmd, doneCh: make(chan struct{})}
			if err := fc.Start(); err != nil {
				t.Fatal(err)
			}
			defer fc.Close()
			data := make([]byte, 4)
			if _, err := io.ReadFull(fc, data); err != nil || string(data) != "\x01\x02\x03\x04" {
				t.Fatalf("PCM tail: %v, %v", data, err)
			}
			if mode == "exit" {
				if _, err := fc.Read(data); err == nil || !strings.Contains(err.Error(), "mock invalid input device") {
					t.Fatalf("expected FFmpeg exit diagnostics, got %v", err)
				}
				return
			}
			finished := make(chan error, 1)
			go func() { _, err := fc.Read(data); finished <- err }()
			cancel()
			select {
			case err := <-finished:
				if err == nil {
					t.Fatal("expected canceled read to fail")
				}
			case <-time.After(2 * time.Second):
				t.Fatal("reader still blocked after cancellation")
			}
		})
	}
}
