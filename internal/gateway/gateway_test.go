package gateway_test

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/Xiean730829/GamingPlatform/internal/gateway"
)

// 测试用固定常量。
const (
	testDeviceID     = "test-box-01"
	testOpusFrame    = "\xfc\x01\x02\x03\x04" // 任意非空字节，网关不解析 Opus
	testFrameCount   = 5
	testPollInterval = 20 * time.Millisecond
	testPollTimeout  = 3 * time.Second
)

// newTestGateway 启动一个测试网关并返回 base URL。
func newTestGateway(t *testing.T, relay bool) (string, string) {
	t.Helper()
	recordDir := t.TempDir()
	srv := gateway.New(gateway.Config{
		Addr:      "127.0.0.1:0",
		RecordDir: recordDir,
		Relay:     relay,
		Logger:    slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelWarn})),
	})
	if err := srv.Prepare(); err != nil {
		t.Fatalf("准备落盘目录: %v", err)
	}
	httpServer := httptest.NewServer(srv.Handler())
	t.Cleanup(httpServer.Close)
	return httpServer.URL, recordDir
}

// dialDevice 以设备身份连接网关。
func dialDevice(t *testing.T, baseURL, deviceID string) *websocket.Conn {
	t.Helper()
	wsURL := "ws" + strings.TrimPrefix(baseURL, "http")
	header := http.Header{}
	header.Set("Device-Id", deviceID)
	header.Set("Client-Id", "test-client")
	conn, resp, err := websocket.DefaultDialer.Dial(wsURL, header)
	if err != nil {
		status := 0
		if resp != nil {
			status = resp.StatusCode
		}
		t.Fatalf("连接网关失败: %v (status=%d)", err, status)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// readJSON 读一条文本帧并解析。
func readJSON(t *testing.T, conn *websocket.Conn) map[string]any {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	msgType, data, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("读取消息失败: %v", err)
	}
	if msgType != websocket.TextMessage {
		t.Fatalf("期望文本帧，实际类型 %d", msgType)
	}
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("解析消息失败: %v (raw=%s)", err, data)
	}
	return out
}

// sendJSON 发一条文本帧。
func sendJSON(t *testing.T, conn *websocket.Conn, body map[string]any) {
	t.Helper()
	data, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("序列化消息失败: %v", err)
	}
	_ = conn.SetWriteDeadline(time.Now().Add(3 * time.Second))
	if err := conn.WriteMessage(websocket.TextMessage, data); err != nil {
		t.Fatalf("发送消息失败: %v", err)
	}
}

// testOpusParams 是测试默认协商的音频参数。
var testOpusParams = map[string]any{
	"format":         "opus",
	"sample_rate":    16000,
	"channels":       1,
	"frame_duration": 60,
}

// handshake 完成 hello 握手并返回 welcome。
func handshake(t *testing.T, conn *websocket.Conn) map[string]any {
	t.Helper()
	return handshakeWith(t, conn, testOpusParams)
}

// handshakeWith 用指定音频参数握手，用于验证参数不一致时的转发行径。
func handshakeWith(t *testing.T, conn *websocket.Conn, audioParams map[string]any) map[string]any {
	t.Helper()
	sendJSON(t, conn, map[string]any{
		"type":         "hello",
		"version":      1,
		"transport":    "websocket",
		"audio_params": audioParams,
		"features":     map[string]any{"mcp": true},
	})
	welcome := readJSON(t, conn)
	if welcome["type"] != "hello" {
		t.Fatalf("期望 hello 响应，实际 %v", welcome["type"])
	}
	if welcome["session_id"] == "" || welcome["session_id"] == nil {
		t.Fatalf("welcome 缺少 session_id: %v", welcome)
	}
	return welcome
}

// deviceSnapshot 是 /api/devices 的响应结构，只取测试关心的部分。
type deviceSnapshot struct {
	DeviceID    string `json:"device_id"`
	AudioParams struct {
		Format        string `json:"format"`
		SampleRate    int    `json:"sample_rate"`
		FrameDuration int    `json:"frame_duration"`
	} `json:"audio_params"`
	Capture struct {
		Recording bool  `json:"recording"`
		Frames    int   `json:"frames"`
		Bytes     int64 `json:"bytes"`
		Duration  int64 `json:"duration_ms"`
	} `json:"capture"`
	FramesHeld int `json:"frames_held"`
	Relay      struct {
		FramesSent int64 `json:"frames_sent"`
		FramesRecv int64 `json:"frames_recv"`
	} `json:"relay"`
}

// listDevices 拉取设备列表。
func listDevices(t *testing.T, baseURL string) []deviceSnapshot {
	t.Helper()
	resp, err := http.Get(baseURL + "/api/devices")
	if err != nil {
		t.Fatalf("请求设备列表失败: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	var body struct {
		Devices []deviceSnapshot `json:"devices"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("解析设备列表失败: %v", err)
	}
	return body.Devices
}

// waitFrames 轮询直到设备录到期望的帧数。读循环是异步的，必须等它落地。
func waitFrames(t *testing.T, baseURL string, want int) deviceSnapshot {
	t.Helper()
	deadline := time.Now().Add(testPollTimeout)
	for time.Now().Before(deadline) {
		for _, d := range listDevices(t, baseURL) {
			if d.DeviceID == testDeviceID && d.Capture.Frames == want {
				return d
			}
		}
		time.Sleep(testPollInterval)
	}
	devices := listDevices(t, baseURL)
	t.Fatalf("等待 %d 帧超时，当前设备状态: %+v", want, devices)
	return deviceSnapshot{}
}

// TestHandshakeAndWelcome 验证第一件事：设备能连上并拿到 welcome。
func TestHandshakeAndWelcome(t *testing.T) {
	baseURL, _ := newTestGateway(t, false)
	conn := dialDevice(t, baseURL, testDeviceID)
	welcome := handshake(t, conn)

	params, ok := welcome["audio_params"].(map[string]any)
	if !ok {
		t.Fatalf("welcome 缺少 audio_params: %v", welcome)
	}
	if params["format"] != "opus" || params["sample_rate"].(float64) != 16000 ||
		params["frame_duration"].(float64) != 60 {
		t.Fatalf("音频参数未按 hello 协商: %v", params)
	}

	devices := listDevices(t, baseURL)
	if len(devices) != 1 || devices[0].DeviceID != testDeviceID {
		t.Fatalf("设备未登记: %+v", devices)
	}
}

// TestUplinkAudioCapture 验证第二件事：设备的音频帧能被收到并统计。
func TestUplinkAudioCapture(t *testing.T) {
	baseURL, recordDir := newTestGateway(t, false)
	conn := dialDevice(t, baseURL, testDeviceID)
	handshake(t, conn)

	sendJSON(t, conn, map[string]any{"type": "listen", "state": "start", "mode": "manual"})
	for i := 0; i < testFrameCount; i++ {
		_ = conn.SetWriteDeadline(time.Now().Add(3 * time.Second))
		if err := conn.WriteMessage(websocket.BinaryMessage, []byte(testOpusFrame)); err != nil {
			t.Fatalf("发送音频帧失败: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	sendJSON(t, conn, map[string]any{"type": "listen", "state": "stop", "text": "你好"})

	snap := waitFrames(t, baseURL, testFrameCount)
	if snap.Capture.Bytes != int64(testFrameCount*len(testOpusFrame)) {
		t.Fatalf("字节统计不对: %+v", snap.Capture)
	}
	if snap.FramesHeld != testFrameCount {
		t.Fatalf("保留帧数不对: %d", snap.FramesHeld)
	}

	// listen stop 后应落盘一个帧文件。
	deadline := time.Now().Add(testPollTimeout)
	var files []string
	for time.Now().Before(deadline) {
		entries, err := os.ReadDir(recordDir)
		if err != nil {
			t.Fatalf("读取落盘目录失败: %v", err)
		}
		files = nil
		for _, entry := range entries {
			files = append(files, entry.Name())
		}
		if len(files) > 0 {
			break
		}
		time.Sleep(testPollInterval)
	}
	if len(files) != 1 || filepath.Ext(files[0]) != ".ofr" {
		t.Fatalf("录音未落盘: %v", files)
	}
}

// TestDownlinkReplay 验证第三件事：网关推音频，设备按顺序收到 tts 帧与音频。
func TestDownlinkReplay(t *testing.T) {
	baseURL, _ := newTestGateway(t, false)
	conn := dialDevice(t, baseURL, testDeviceID)
	handshake(t, conn)

	// 先录一段，才有东西可回放。
	sendJSON(t, conn, map[string]any{"type": "listen", "state": "start"})
	for i := 0; i < testFrameCount; i++ {
		_ = conn.SetWriteDeadline(time.Now().Add(3 * time.Second))
		if err := conn.WriteMessage(websocket.BinaryMessage, []byte(testOpusFrame)); err != nil {
			t.Fatalf("发送音频帧失败: %v", err)
		}
	}
	sendJSON(t, conn, map[string]any{"type": "listen", "state": "stop"})
	waitFrames(t, baseURL, testFrameCount)

	resp, err := http.Post(baseURL+"/api/say?device="+testDeviceID, "application/json", nil)
	if err != nil {
		t.Fatalf("请求播报失败: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("播报接口返回 %d", resp.StatusCode)
	}

	// 顺序必须是 tts start → 音频帧 × N → tts stop。
	start := readJSON(t, conn)
	if start["type"] != "tts" || start["state"] != "start" {
		t.Fatalf("期望 tts start，实际 %v", start)
	}
	// 首帧之前可能有一条 sentence_start，协议允许且设备用于显示，消费掉。
	msgType, data, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("读取首帧失败: %v", err)
	}
	if msgType == websocket.TextMessage {
		var sentence map[string]any
		if err := json.Unmarshal(data, &sentence); err != nil || sentence["state"] != "sentence_start" {
			t.Fatalf("首帧之前只允许 sentence_start，实际 %s", data)
		}
		msgType, data, err = conn.ReadMessage()
		if err != nil {
			t.Fatalf("读取首帧失败: %v", err)
		}
	}
	for i := 0; i < testFrameCount; i++ {
		if i > 0 {
			msgType, data, err = conn.ReadMessage()
			if err != nil {
				t.Fatalf("读取第 %d 帧失败: %v", i+1, err)
			}
		}
		if msgType != websocket.BinaryMessage {
			t.Fatalf("第 %d 帧应为二进制，实际类型 %d", i+1, msgType)
		}
		if string(data) != testOpusFrame {
			t.Fatalf("第 %d 帧内容与录制不一致: %q", i+1, data)
		}
	}
	stop := readJSON(t, conn)
	if stop["type"] != "tts" || stop["state"] != "stop" {
		t.Fatalf("期望 tts stop，实际 %v", stop)
	}
	if stop["is_aborted"] == true {
		t.Fatalf("正常播完不应标记 aborted: %v", stop)
	}
}

// TestAbortStopsPlayback 验证设备打断能终止推送。
func TestAbortStopsPlayback(t *testing.T) {
	baseURL, _ := newTestGateway(t, false)
	conn := dialDevice(t, baseURL, testDeviceID)
	handshake(t, conn)

	// 录一段较长的音频：120 帧 × 60ms = 7.2 秒，足够中途打断。
	const longFrames = 120
	sendJSON(t, conn, map[string]any{"type": "listen", "state": "start"})
	for i := 0; i < longFrames; i++ {
		_ = conn.SetWriteDeadline(time.Now().Add(3 * time.Second))
		if err := conn.WriteMessage(websocket.BinaryMessage, []byte(testOpusFrame)); err != nil {
			t.Fatalf("发送音频帧失败: %v", err)
		}
	}
	sendJSON(t, conn, map[string]any{"type": "listen", "state": "stop"})
	waitFrames(t, baseURL, longFrames)

	done := make(chan struct{})
	go func() {
		defer close(done)
		resp, err := http.Post(baseURL+"/api/say?device="+testDeviceID, "application/json", nil)
		if err == nil {
			_ = resp.Body.Close()
		}
	}()

	// 等播报真正开始，再发 abort。
	start := readJSON(t, conn)
	if start["state"] != "start" {
		t.Fatalf("播报未开始: %v", start)
	}
	for i := 0; i < 3; i++ {
		if _, _, err := conn.ReadMessage(); err != nil {
			t.Fatalf("读取播报帧失败: %v", err)
		}
	}
	sendJSON(t, conn, map[string]any{"type": "abort"})

	// 之后必须收到带 is_aborted 的 tts stop，且在超时内结束。
	deadline := time.Now().Add(3 * time.Second)
	for {
		if time.Now().After(deadline) {
			t.Fatalf("打断后未收到 tts stop")
		}
		msgType, data, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("打断过程中连接出错: %v", err)
		}
		if msgType != websocket.TextMessage {
			continue
		}
		var msg map[string]any
		if err := json.Unmarshal(data, &msg); err != nil {
			continue
		}
		if msg["type"] == "tts" && msg["state"] == "stop" {
			if msg["is_aborted"] != true {
				t.Fatalf("打断后应带 is_aborted=true: %v", msg)
			}
			break
		}
	}

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatalf("打断后播报请求未返回")
	}
}

// TestSayWithoutCapture 验证没有录音时给出明确错误，而不是静默成功。
func TestSayWithoutCapture(t *testing.T) {
	baseURL, _ := newTestGateway(t, false)
	conn := dialDevice(t, baseURL, testDeviceID)
	handshake(t, conn)

	resp, err := http.Post(baseURL+"/api/say?device="+testDeviceID, "application/json", nil)
	if err != nil {
		t.Fatalf("请求播报失败: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("没有录音时应返回 409，实际 %d", resp.StatusCode)
	}
}

// TestMCPToolsList 验证设备的工具发现请求能得到响应，不会卡住。
func TestMCPToolsList(t *testing.T) {
	baseURL, _ := newTestGateway(t, false)
	conn := dialDevice(t, baseURL, testDeviceID)
	handshake(t, conn)

	sendJSON(t, conn, map[string]any{
		"type": "mcp",
		"payload": map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/list",
		},
	})
	resp := readJSON(t, conn)
	if resp["type"] != "mcp" {
		t.Fatalf("期望 mcp 响应，实际 %v", resp)
	}
	payload, ok := resp["payload"].(map[string]any)
	if !ok {
		t.Fatalf("mcp 响应缺少 payload: %v", resp)
	}
	if payload["jsonrpc"] != "2.0" {
		t.Fatalf("jsonrpc 版本不对: %v", payload)
	}
	result, ok := payload["result"].(map[string]any)
	if !ok {
		t.Fatalf("mcp 响应缺少 result: %v", payload)
	}
	if _, ok := result["tools"]; !ok {
		t.Fatalf("tools/list 应返回 tools 字段: %v", result)
	}
}

// TestMissingDeviceID 验证缺少设备标识时连接被拒绝，不会留下无名连接。
func TestMissingDeviceID(t *testing.T) {
	baseURL, _ := newTestGateway(t, false)
	wsURL := "ws" + strings.TrimPrefix(baseURL, "http")
	conn, resp, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		// 被 HTTP 层拒绝也算通过。
		if resp == nil {
			t.Fatalf("连接失败但没有响应: %v", err)
		}
		return
	}
	defer func() { _ = conn.Close() }()

	// 连接被接受时应立即收到错误消息并被关闭。
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	msgType, data, err := conn.ReadMessage()
	if err == nil && msgType == websocket.TextMessage {
		var msg map[string]any
		if json.Unmarshal(data, &msg) == nil && msg["type"] == "error" {
			return
		}
	}
	t.Fatalf("缺少 Device-Id 时未收到明确错误: type=%d data=%s", msgType, data)
}
