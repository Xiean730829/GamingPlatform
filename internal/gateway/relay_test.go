package gateway_test

import (
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// writeFrame 发一帧二进制音频。
func writeFrame(t *testing.T, conn *websocket.Conn, frame []byte) {
	t.Helper()
	_ = conn.SetWriteDeadline(time.Now().Add(3 * time.Second))
	if err := conn.WriteMessage(websocket.BinaryMessage, frame); err != nil {
		t.Fatalf("发送音频帧失败: %v", err)
	}
}

// readFrame 读一帧二进制音频，超时即失败。
func readFrame(t *testing.T, conn *websocket.Conn) []byte {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	msgType, data, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("读取音频帧失败: %v", err)
	}
	if msgType != websocket.BinaryMessage {
		t.Fatalf("期望二进制帧，实际类型 %d（内容 %s）", msgType, data)
	}
	return data
}

// dialPair 建两台已完成握手的设备。
func dialPair(t *testing.T, baseURL string) (*websocket.Conn, *websocket.Conn) {
	t.Helper()
	a := dialDevice(t, baseURL, "box-a")
	handshake(t, a)
	b := dialDevice(t, baseURL, "box-b")
	handshake(t, b)
	return a, b
}

// TestRelayForwardsLive 验证边说边传：A 只发了一帧、还没说 stop，B 就已经收到这一帧。
// 这是「实时转发」与「整句落盘后再推」的分界线。
func TestRelayForwardsLive(t *testing.T) {
	baseURL, _ := newTestGateway(t, true)
	a, b := dialPair(t, baseURL)

	sendJSON(t, a, map[string]any{"type": "listen", "state": "start", "mode": "manual"})
	if msg := readJSON(t, b); msg["type"] != "tts" || msg["state"] != "start" {
		t.Fatalf("对端应先收到 tts start，实际 %v", msg)
	}

	writeFrame(t, a, []byte(testOpusFrame))
	// 关键断言：A 尚未发 listen stop，B 已经读到帧。
	if got := readFrame(t, b); string(got) != testOpusFrame {
		t.Fatalf("帧内容应原样转发，实际 %q", got)
	}

	sendJSON(t, a, map[string]any{"type": "listen", "state": "stop"})
	if msg := readJSON(t, b); msg["type"] != "tts" || msg["state"] != "stop" {
		t.Fatalf("对端应收到 tts stop，实际 %v", msg)
	}

	// 转发量要能在设备列表里看到，否则验收时无从判断走了哪条路。
	stats := map[string]deviceSnapshot{}
	for _, d := range listDevices(t, baseURL) {
		stats[d.DeviceID] = d
	}
	if stats["box-a"].Relay.FramesSent != 1 {
		t.Fatalf("发起方应记录 1 帧已转发，实际 %+v", stats["box-a"].Relay)
	}
	if stats["box-b"].Relay.FramesRecv != 1 {
		t.Fatalf("接收方应记录 1 帧已收到，实际 %+v", stats["box-b"].Relay)
	}
}

// TestRelayFanOut 验证三人同房：A 说一句，B 和 C 同时收到同一帧。
func TestRelayFanOut(t *testing.T) {
	baseURL, _ := newTestGateway(t, true)
	a, b := dialPair(t, baseURL)
	c := dialDevice(t, baseURL, "box-c")
	handshake(t, c)

	sendJSON(t, a, map[string]any{"type": "listen", "state": "start"})
	for name, conn := range map[string]*websocket.Conn{"box-b": b, "box-c": c} {
		if msg := readJSON(t, conn); msg["state"] != "start" {
			t.Fatalf("%s 应收到 tts start，实际 %v", name, msg)
		}
	}

	writeFrame(t, a, []byte(testOpusFrame))
	for name, conn := range map[string]*websocket.Conn{"box-b": b, "box-c": c} {
		if got := readFrame(t, conn); string(got) != testOpusFrame {
			t.Fatalf("%s 收到的帧应原样一致，实际 %q", name, got)
		}
	}
}

// TestRelayDoesNotEchoToSender 验证发起方收不到自己的帧，否则会形成自激回声。
func TestRelayDoesNotEchoToSender(t *testing.T) {
	baseURL, _ := newTestGateway(t, true)
	a, _ := dialPair(t, baseURL)

	sendJSON(t, a, map[string]any{"type": "listen", "state": "start"})
	writeFrame(t, a, []byte(testOpusFrame))

	_ = a.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	if msgType, data, err := a.ReadMessage(); err == nil {
		t.Fatalf("发起方不应收到自己的帧，实际 type=%d data=%s", msgType, data)
	}
}

// TestRelaySkipsIncompatibleParams 验证两端参数不一致时不转发。
// 原样转发不一致的帧，对端会按自己参数解码成噪声，比没声音更难排查。
func TestRelaySkipsIncompatibleParams(t *testing.T) {
	baseURL, _ := newTestGateway(t, true)
	a := dialDevice(t, baseURL, "box-a")
	handshakeWith(t, a, testOpusParams)
	b := dialDevice(t, baseURL, "box-b")
	handshakeWith(t, b, map[string]any{
		"format":         "pcm",
		"sample_rate":    16000,
		"channels":       1,
		"frame_duration": 60,
	})

	sendJSON(t, a, map[string]any{"type": "listen", "state": "start"})
	writeFrame(t, a, []byte(testOpusFrame))

	_ = b.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	if msgType, data, err := b.ReadMessage(); err == nil {
		t.Fatalf("参数不一致时不应转发，实际 type=%d data=%s", msgType, data)
	}
}

// TestRelayDisabledByDefault 验证未开启 -relay 时行为与最小验证一致：只收不发。
func TestRelayDisabledByDefault(t *testing.T) {
	baseURL, _ := newTestGateway(t, false)
	a, b := dialPair(t, baseURL)

	sendJSON(t, a, map[string]any{"type": "listen", "state": "start"})
	writeFrame(t, a, []byte(testOpusFrame))
	// 给转发逻辑留出执行时间：若被错误启用，这一帧此刻已经到 B。
	time.Sleep(100 * time.Millisecond)

	_ = b.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	if msgType, data, err := b.ReadMessage(); err == nil {
		t.Fatalf("未开启 relay 时不应有下行，实际 type=%d data=%s", msgType, data)
	}
}
