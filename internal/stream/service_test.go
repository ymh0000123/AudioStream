package stream

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"audiostream/internal/capture"
)

type testCapture struct {
	ctx     context.Context
	started bool
	stopped bool
	closed  bool
}

func (*testCapture) Format() capture.Format {
	return capture.Format{SampleRate: 48000, Channels: 2, BitsPerSample: 16}
}

func (c *testCapture) Start() error { c.started = true; return nil }
func (c *testCapture) Stop() error  { c.stopped = true; return nil }
func (c *testCapture) Close() error { c.closed = true; return nil }
func (c *testCapture) Read([]byte) (int, error) {
	<-c.ctx.Done()
	return 0, c.ctx.Err()
}

func TestRunPortInUseDoesNotStartCapture(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	err = run(context.Background(), Config{ListenAddr: listener.Addr().String(), BufferSize: 4096},
		func(context.Context, Config) (capture.Capture, error) {
			t.Fatal("capture opened despite occupied port")
			return nil, nil
		}, nil)
	if err == nil {
		t.Fatal("expected a bind error")
	}
}

func TestRunStopsCaptureAndClientsAndReleasesPort(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cap := &testCapture{ctx: ctx}
	ready := make(chan *Session, 1)
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, Config{ListenAddr: "127.0.0.1:0", BufferSize: 4096},
			func(context.Context, Config) (capture.Capture, error) { return cap, nil },
			func(s *Session) { ready <- s })
	}()

	var session *Session
	select {
	case session = <-ready:
	case err := <-done:
		t.Fatalf("stream exited during startup: %v", err)
	case <-ctx.Done():
		t.Fatal("stream did not become ready")
	}
	if session.LANURL != "" {
		t.Fatalf("loopback-only listener advertised LAN URL: %s", session.LANURL)
	}
	address := strings.TrimPrefix(session.LocalURL, "http://")
	conn, _, err := websocket.DefaultDialer.DialContext(ctx, "ws://"+address+"/ws", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	deadline, _ := ctx.Deadline()
	conn.SetReadDeadline(deadline)
	var format struct {
		Type       string `json:"type"`
		SampleRate int    `json:"sample_rate"`
	}
	if err := conn.ReadJSON(&format); err != nil || format.Type != "format" || format.SampleRate != 48000 {
		t.Fatalf("format message: %+v, %v", format, err)
	}
	// Wait for the initial state before exercising shutdown.
	var state struct {
		Type string `json:"type"`
	}
	for state.Type != "state" {
		if err := conn.ReadJSON(&state); err != nil {
			t.Fatalf("initial player state: %v", err)
		}
	}
	if session.ClientCount() != 1 {
		t.Fatal("connected player not counted")
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("stream did not stop")
	}
	if !cap.started || !cap.stopped || !cap.closed {
		t.Fatalf("incomplete capture lifecycle: %+v", cap)
	}
	if session.ClientCount() != 0 {
		t.Fatal("stream left a registered player after shutdown")
	}
	for {
		if _, _, err := conn.ReadMessage(); err != nil {
			if timeout, ok := err.(net.Error); ok && timeout.Timeout() {
				t.Fatal("player WebSocket stayed open after shutdown")
			}
			break
		}
	}
	next, err := net.Listen("tcp", address)
	if err != nil {
		t.Fatalf("rebind after shutdown: %v", err)
	}
	next.Close()
}
