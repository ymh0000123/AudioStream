package webplayer

import (
	"testing"

	"github.com/gorilla/websocket"

	"audiostream/internal/capture"
)

// 服务端丢弃静音时必须向每个客户端发送 silence_skipped 控制消息，
// 浏览器据此向播放缓冲注入等量静音，保持时间线连续、缓冲不塌陷。
func TestNotifySilenceSkippedSendsControlMessage(t *testing.T) {
	format := capture.Format{SampleRate: 48000, Channels: 2, BitsPerSample: 16}
	hub := &Hub{
		clients:       make(map[*websocket.Conn]*clientConnection),
		clientFormats: make(map[*websocket.Conn]capture.Format),
		format:        format,
		webFormat:     format,
	}
	client := &clientConnection{
		control: make(chan outboundMessage, clientControlQueueSize),
		done:    make(chan struct{}),
	}
	var conn *websocket.Conn
	hub.clients[conn] = client

	hub.NotifySilenceSkipped(500)

	select {
	case msg := <-client.control:
		if msg.messageType != websocket.TextMessage {
			t.Fatalf("消息类型 = %v, want TextMessage", msg.messageType)
		}
		if string(msg.data) != `{"type":"silence_skipped","ms":500}` {
			t.Fatalf("消息内容 = %s", msg.data)
		}
	default:
		t.Fatal("未收到 silence_skipped 通知")
	}

	// 非正数不应产生消息
	hub.NotifySilenceSkipped(0)
	hub.NotifySilenceSkipped(-10)
	select {
	case msg := <-client.control:
		t.Fatalf("ms=%q 不应发送通知", msg.data)
	default:
	}
}
