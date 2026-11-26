// device-sim 是设备的命令行模拟器，用于在没有真盒子时验证网关链路。
//
// 它按灵矽设备协议连接网关：hello 握手、listen 起止、二进制音频帧收发。
// 音频内容不解析也不编码，只验证「帧能否上行、网关能否下行」。
//
// 用法：
//
//	device-sim -url ws://127.0.0.1:18770 -device sim-01 -frames 25 -loop
//
// -frames 指定上行发送的音频帧数；-loop 表示发完后请求网关回环播放并接收下行帧。
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"

	"github.com/gorilla/websocket"
)

const (
	headerDeviceID = "Device-Id"
	headerClientID = "Client-Id"

	// 模拟帧内容：真实 Opus 帧的典型长度在 40-200 字节之间。
	frameSize = 80
	// 帧间隔与 60ms 帧长对齐。
	frameInterval = 60 * time.Millisecond
	ioTimeout     = 5 * time.Second
)

func main() {
	url := flag.String("url", "ws://127.0.0.1:18770", "网关 WebSocket 地址")
	deviceID := flag.String("device", "sim-01", "模拟设备标识")
	frames := flag.Int("frames", 25, "上行发送的音频帧数")
	loop := flag.Bool("loop", false, "发完后请求网关回环播放并接收下行帧")
	listen := flag.Duration("listen", 0, "只听模式：只接收下行音频，收到 tts stop 或超时结束；与 -frames 一起用会先发后听")
	apiBase := flag.String("api", "http://127.0.0.1:18770", "网关 HTTP 地址")
	flag.Parse()

	header := map[string][]string{
		headerDeviceID: {*deviceID},
		headerClientID: {"device-sim"},
	}
	conn, resp, err := websocket.DefaultDialer.Dial(*url, header)
	if err != nil {
		status := 0
		if resp != nil {
			status = resp.StatusCode
		}
		fail("连接网关失败: %v (status=%d)", err, status)
	}
	defer func() { _ = conn.Close() }()

	if err := hello(conn); err != nil {
		fail("握手失败: %v", err)
	}

	if *frames > 0 {
		if err := sendAudio(conn, *frames); err != nil {
			fail("发送音频失败: %v", err)
		}
	}

	if *loop {
		if err := receiveReplay(conn, *apiBase, *deviceID); err != nil {
			fail("接收回环失败: %v", err)
		}
	}

	if *listen > 0 {
		if err := receiveOnly(conn, *listen); err != nil {
			fail("接收下行失败: %v", err)
		}
	}

	fmt.Println("模拟设备退出")
}

// hello 完成握手并打印协商结果。
func hello(conn *websocket.Conn) error {
	payload := map[string]any{
		"type":      "hello",
		"version":   1,
		"transport": "websocket",
		"audio_params": map[string]any{
			"format":         "opus",
			"sample_rate":    16000,
			"channels":       1,
			"frame_duration": 60,
		},
		"features": map[string]any{"mcp": true},
	}
	if err := writeJSON(conn, payload); err != nil {
		return err
	}
	msg, err := readJSON(conn)
	if err != nil {
		return err
	}
	if msg["type"] != "hello" {
		return fmt.Errorf("期望 hello 响应，实际 %v", msg["type"])
	}
	params, _ := msg["audio_params"].(map[string]any)
	fmt.Printf("握手成功 session=%v 音频格式=%v 采样率=%v 帧长=%vms\n",
		msg["session_id"], params["format"], params["sample_rate"], params["frame_duration"])
	return nil
}

// sendAudio 模拟一轮说话：listen start → N 帧 → listen stop。
func sendAudio(conn *websocket.Conn, frames int) error {
	if err := writeJSON(conn, map[string]any{"type": "listen", "state": "start", "mode": "manual"}); err != nil {
		return err
	}
	frame := make([]byte, frameSize)
	for i := range frame {
		frame[i] = byte(i)
	}
	for i := 0; i < frames; i++ {
		_ = conn.SetWriteDeadline(time.Now().Add(ioTimeout))
		if err := conn.WriteMessage(websocket.BinaryMessage, frame); err != nil {
			return err
		}
		time.Sleep(frameInterval)
	}
	if err := writeJSON(conn, map[string]any{"type": "listen", "state": "stop", "text": "模拟设备说了一句话"}); err != nil {
		return err
	}
	fmt.Printf("已上行 %d 帧（%d 字节，约 %dms）\n", frames, frames*frameSize, frames*60)
	return nil
}

// receiveReplay 请求网关回环播放，并统计收到的下行帧。
func receiveReplay(conn *websocket.Conn, apiBase, deviceID string) error {
	// 给网关一点时间把 listen stop 处理完（落盘是异步的）。
	time.Sleep(200 * time.Millisecond)
	if err := post(fmt.Sprintf("%s/api/say?device=%s", apiBase, deviceID)); err != nil {
		return err
	}

	deadline := time.Now().Add(10 * time.Second)
	var (
		frames int
		bytes  int
	)
	for time.Now().Before(deadline) {
		_ = conn.SetReadDeadline(time.Now().Add(ioTimeout))
		msgType, data, err := conn.ReadMessage()
		if err != nil {
			return err
		}
		if msgType == websocket.BinaryMessage {
			frames++
			bytes += len(data)
			continue
		}
		var msg map[string]any
		if err := json.Unmarshal(data, &msg); err != nil {
			continue
		}
		if msg["type"] == "tts" && msg["state"] == "stop" {
			fmt.Printf("回环完成：收到 %d 帧 / %d 字节，aborted=%v\n", frames, bytes, msg["is_aborted"])
			if frames == 0 {
				return fmt.Errorf("下行没有任何音频帧")
			}
			return nil
		}
	}
	return fmt.Errorf("等待下行超时，已收到 %d 帧", frames)
}

// receiveOnly 只听不说：接收窗口内到达的下行音频，收到 tts stop 立即结束。
// 用于扮演「另一个孩子」，验证 A 说完后 B 能否即时听到。
func receiveOnly(conn *websocket.Conn, window time.Duration) error {
	_ = conn.SetReadDeadline(time.Now().Add(window))
	var (
		frames int
		bytes  int
		start  time.Time
	)
	for {
		msgType, data, err := conn.ReadMessage()
		if err != nil {
			break
		}
		if msgType == websocket.BinaryMessage {
			if frames == 0 {
				start = time.Now()
			}
			frames++
			bytes += len(data)
			continue
		}
		var msg map[string]any
		if err := json.Unmarshal(data, &msg); err != nil || msg["type"] != "tts" {
			continue
		}
		fmt.Printf("下行 tts %v\n", msg["state"])
		if msg["state"] == "stop" && frames > 0 {
			break
		}
	}
	if frames == 0 {
		return fmt.Errorf("只听 %.0fs 内没有收到任何音频帧", window.Seconds())
	}
	fmt.Printf("只听模式结束：收到 %d 帧 / %d 字节，首帧到结束约 %dms\n",
		frames, bytes, time.Since(start).Milliseconds())
	return nil
}

// post 发起一次空的 POST 请求，用于触发网关播报。
func post(url string) error {
	req, err := http.NewRequest(http.MethodPost, url, nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("播报接口返回 %d: %s", resp.StatusCode, body)
	}
	return nil
}

// writeJSON 发一条文本帧。
func writeJSON(conn *websocket.Conn, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_ = conn.SetWriteDeadline(time.Now().Add(ioTimeout))
	return conn.WriteMessage(websocket.TextMessage, data)
}

// readJSON 读一条文本帧。
func readJSON(conn *websocket.Conn) (map[string]any, error) {
	_ = conn.SetReadDeadline(time.Now().Add(ioTimeout))
	msgType, data, err := conn.ReadMessage()
	if err != nil {
		return nil, err
	}
	if msgType != websocket.TextMessage {
		return nil, fmt.Errorf("期望文本帧，实际类型 %d", msgType)
	}
	var msg map[string]any
	if err := json.Unmarshal(data, &msg); err != nil {
		return nil, err
	}
	return msg, nil
}

// fail 打印错误并退出。
func fail(format string, args ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", args...)
	os.Exit(1)
}
