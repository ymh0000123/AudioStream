//go:build windows

package main

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"
)

func TestAppReportsPortConflict(t *testing.T) {
	listener, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	app := &App{status: Snapshot{State: "idle"}}
	app.startup(context.Background())
	defer app.shutdown(context.Background())
	port := listener.Addr().(*net.TCPAddr).Port
	for i := 0; i < 2; i++ {
		if err := app.Start("wasapi", "", port); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(2 * time.Second)
		for {
			status := app.Status()
			if status.State == "error" {
				if !strings.Contains(status.Error, "监听") || status.LocalURL != "" || status.LANURL != "" {
					t.Fatalf("invalid error status: %+v", status)
				}
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("timeout waiting for port error: %+v", status)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
}

func TestAppRequiresExplicitFFmpegDevice(t *testing.T) {
	app := &App{}
	app.startup(context.Background())
	defer app.shutdown(context.Background())
	if err := app.Start("ffmpeg", "   ", 8080); err == nil {
		t.Fatal("desktop should not auto-select an input device")
	}
}
