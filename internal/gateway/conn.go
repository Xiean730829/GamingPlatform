package gateway

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// 握手与协议层固定字符串。
const (
	headerDeviceID = "Device-Id"
	headerClientID = "Client-Id"

	// 关闭原因：网关侧主动断开时给出可读原因，便于抓包定位。
	closeReasonHelloMissing = "hello missing"
)

// inboundEnvelope 只取网关关心的字段；设备协议里有大量网关不用的字段，
// 不做强类型解码，避免设备固件版本差异导致解码失败。
type inboundEnvelope struct {
	Type         string          `json:"type"`
	SessionID    string          `json:"session_id"`
	Version      int             `json:"version"`
	Transport    string          `json:"transport"`
	State        string          `json:"state"`
	Mode         string          `json:"mode"`
	Text         string          `json:"text"`
	TextResponse string          `json:"text_response"`
	AudioParams  *AudioParams    `json:"audio_params"`
	Features     map[string]any  `json:"features"`
	AgentParams  map[string]any  `json:"agent_params"`
	Payload      json.RawMessage `json:"payload"`
}

// Device 是一台已接入的设备连接。
type Device struct {
	id        string
	clientID  string
	sessionID string
	remote    string
	conn      *websocket.Conn
	logger    *slog.Logger
	server    *Server

	writeMu sync.Mutex

	mu sync.Mutex
	// speakGen 是播报代次；设备 abort 或开始新一轮播报时自增，旧的推送循环据此退出。
	speakGen int
	// speaking 表示当前是否正在推送音频。
	speaking bool
	params   AudioParams
	hello    inboundEnvelope
	capture  captureState
	// frames 保留最近一次录音的音频帧，供回环重放使用。
	frames [][]byte
	// lastListen 记录最近一次 listen 消息，便于核对设备是否按预期开始/结束。
	lastListen inboundEnvelope
	// state 记录最近一次设备上报的 state 消息。
	lastState   inboundEnvelope
	connectedAt time.Time
	// relay 记录本设备在边说边传链路里的收发量。
	relay relayCounters
}

// ID 返回设备标识。
func (d *Device) ID() string { return d.id }

// audioParams 返回协商后的音频参数。
func (d *Device) audioParams() AudioParams {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.params
}

// SessionID 返回本次连接的会话标识。
func (d *Device) SessionID() string { return d.sessionID }

// AudioFormat 返回协商后的音频格式。
func (d *Device) AudioFormat() string {
	return d.audioParams().Format
}

// Snapshot 返回设备当前状态，供 /api/devices 输出。
func (d *Device) Snapshot() DeviceSnapshot {
	d.mu.Lock()
	defer d.mu.Unlock()
	snap := DeviceSnapshot{
		DeviceID:    d.id,
		ClientID:    d.clientID,
		SessionID:   d.sessionID,
		Remote:      d.remote,
		AudioParams: d.params,
		ConnectedAt: d.connectedAt,
		Capture:     d.capture,
		FramesHeld:  len(d.frames),
		LastListen:  d.lastListen.State,
		LastMode:    d.lastListen.Mode,
		LastState:   d.lastState.State,
		Relay:       d.relay.snapshot(),
	}
	return snap
}

// DeviceSnapshot 是设备状态的可序列化视图。
type DeviceSnapshot struct {
	DeviceID    string       `json:"device_id"`
	ClientID    string       `json:"client_id,omitempty"`
	SessionID   string       `json:"session_id"`
	Remote      string       `json:"remote"`
	AudioParams AudioParams  `json:"audio_params"`
	ConnectedAt time.Time    `json:"connected_at"`
	Capture     captureState `json:"capture"`
	FramesHeld  int          `json:"frames_held"`
	LastListen  string       `json:"last_listen_state,omitempty"`
	LastMode    string       `json:"last_listen_mode,omitempty"`
	LastState   string       `json:"last_state,omitempty"`
	Relay       RelayStats   `json:"relay"`
}

// serve 完成一次设备连接的完整生命周期：握手、读循环、清理。
func (s *Server) serve(conn *websocket.Conn, r *http.Request) {
	deviceID := r.Header.Get(headerDeviceID)
	if deviceID == "" {
		deviceID = r.URL.Query().Get("device-id")
	}
	if deviceID == "" {
		s.logger.Warn("拒绝连接：缺少设备标识", "remote", r.RemoteAddr)
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"error","message":"missing device-id"}`))
		_ = conn.Close()
		return
	}

	if err := conn.SetReadDeadline(time.Now().Add(helloTimeout)); err != nil {
		s.logger.Warn("设置读超时失败", "device", deviceID, "error", err)
	}

	d := &Device{
		id:          deviceID,
		clientID:    r.Header.Get(headerClientID),
		remote:      remoteHost(r),
		conn:        conn,
		logger:      s.logger.With("device", deviceID),
		server:      s,
		params:      defaultAudioParams(),
		connectedAt: time.Now(),
	}

	hello, err := waitHello(conn)
	if err != nil {
		d.logger.Warn("hello 握手失败，断开", "error", err)
		writeClose(conn, closeReasonHelloMissing)
		return
	}

	d.sessionID = newSessionID()
	d.hello = hello
	if hello.AudioParams != nil {
		d.params = negotiateAudioParams(*hello.AudioParams)
	}

	if err := d.sendWelcome(); err != nil {
		d.logger.Warn("下发 welcome 失败", "error", err)
		_ = conn.Close()
		return
	}
	d.logger.Info("设备已接入",
		"session_id", d.sessionID,
		"remote", d.remote,
		"audio_format", d.params.Format,
		"sample_rate", d.params.SampleRate,
		"frame_duration", d.params.FrameDuration,
		"transport", hello.Transport,
		"version", hello.Version,
	)

	s.register(d)
	defer s.unregister(d)
	defer func() { _ = conn.Close() }()

	s.warnIncompatiblePeers(d)

	d.readLoop()
	d.logger.Info("设备已断开", "capture_frames", d.Snapshot().Capture.Frames)
}

// waitHello 等待设备的 hello 消息。期间收到的非 hello 文本帧直接丢弃并记录，
// 因为网关还没有会话，无法处理。
func waitHello(conn *websocket.Conn) (inboundEnvelope, error) {
	for {
		msgType, data, err := conn.ReadMessage()
		if err != nil {
			return inboundEnvelope{}, err
		}
		if msgType != websocket.TextMessage {
			continue
		}
		var env inboundEnvelope
		if err := json.Unmarshal(data, &env); err != nil {
			continue
		}
		if env.Type != msgTypeHello {
			continue
		}
		return env, nil
	}
}

// sendWelcome 回 hello 响应。字段与灵矽服务端一致，设备靠它决定音频参数。
func (d *Device) sendWelcome() error {
	d.mu.Lock()
	params := d.params
	d.mu.Unlock()

	welcome := map[string]any{
		"type":         msgTypeHello,
		"version":      1,
		"transport":    "websocket",
		"session_id":   d.sessionID,
		"audio_params": params,
	}
	return d.writeJSON(welcome)
}

// readLoop 持续读取设备消息，文本走协议分发，二进制按音频帧统计。
func (d *Device) readLoop() {
	for {
		_ = d.conn.SetReadDeadline(time.Now().Add(readIdleTimeout))
		msgType, data, err := d.conn.ReadMessage()
		if err != nil {
			if !websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway) {
				d.logger.Info("读循环结束", "error", err)
			}
			return
		}
		switch msgType {
		case websocket.TextMessage:
			d.handleText(data)
		case websocket.BinaryMessage:
			d.handleAudioFrame(data)
			// 边收边转：本帧立即复制给其他在线设备，不等这句话说完。
			d.server.relayFrame(d, data)
		}
	}
}

// handleText 分发设备文本消息。
func (d *Device) handleText(data []byte) {
	var env inboundEnvelope
	if err := json.Unmarshal(data, &env); err != nil {
		d.logger.Warn("无法解析的文本帧", "raw", truncate(data, 200), "error", err)
		return
	}

	switch env.Type {
	case msgTypeListen:
		d.handleListen(env)
	case msgTypeAbort:
		d.logger.Info("设备请求中止当前播放")
		d.stopSpeaking()
	case msgTypeMCP:
		d.handleMCP(env)
	case msgTypeGoodbye:
		d.logger.Info("设备发送 goodbye")
	case msgTypeState:
		d.mu.Lock()
		d.lastState = env
		d.mu.Unlock()
		d.logger.Info("设备状态上报", "state", env.State)
	default:
		d.logger.Info("未处理的消息类型", "type", env.Type, "raw", truncate(data, 200))
	}
}

// handleListen 记录录音的开始与结束。网关不做 ASR，只统计帧数，
// 这些数字就是「盒子能否把音频送到我们」的验收依据。
func (d *Device) handleListen(env inboundEnvelope) {
	d.mu.Lock()
	d.lastListen = env
	wasRecording := d.capture.Recording
	switch env.State {
	case listenStateStart:
		d.capture = captureState{Recording: true}
		d.frames = nil
	case listenStateStop:
		d.capture.Recording = false
	case listenStateDetect:
		// 设备侧唤醒词命中，网关只记录。
	}
	snapshot := d.capture
	frames := len(d.frames)
	d.mu.Unlock()

	d.logger.Info("listen 消息",
		"state", env.State,
		"mode", env.Mode,
		"text", env.Text,
		"text_response", env.TextResponse,
	)

	// 对端靠 tts start/stop 进入和退出播报态，与中间的音频帧构成一段完整的边说边传。
	// 重复的 start（设备未发 stop 又开一轮）不重复通知，避免对端被打断。
	switch env.State {
	case listenStateStart:
		if !wasRecording {
			d.server.relayStart(d)
		}
	case listenStateStop:
		d.server.relayStop(d)
	}

	if env.State == listenStateStop {
		d.logger.Info("本轮录音结束",
			"frames", snapshot.Frames,
			"bytes", snapshot.Bytes,
			"duration_ms", snapshot.DurationMS,
			"held_frames", frames,
			"truncated", snapshot.Truncated,
		)
		if err := d.persistCapture(); err != nil {
			d.logger.Warn("录音落盘失败", "error", err)
		}
	}
}

// handleAudioFrame 统计并保存一帧上行音频。
func (d *Device) handleAudioFrame(data []byte) {
	now := time.Now()
	d.mu.Lock()
	defer d.mu.Unlock()

	c := &d.capture
	if !c.Recording {
		// 设备可能在 listen start 之前就发帧（例如按键即说），仍按帧接收，
		// 但标记为未在录音窗口内，便于排查固件行为差异。
		c.Recording = true
		c.FirstFrameAt = &now
		c.Frames = 0
		c.Bytes = 0
		c.Truncated = 0
	}
	if c.FirstFrameAt == nil {
		c.FirstFrameAt = &now
	}
	c.LastFrameAt = &now
	c.Frames++
	c.Bytes += int64(len(data))
	if c.FirstFrameAt != nil {
		c.DurationMS = now.Sub(*c.FirstFrameAt).Milliseconds()
	}
	if len(d.frames) >= maxCaptureFrames || c.Bytes > maxUploadBytes {
		c.Truncated++
		return
	}
	frame := make([]byte, len(data))
	copy(frame, data)
	d.frames = append(d.frames, frame)
}

// handleMCP 回一个空工具列表。设备在会话开始时会做工具发现，
// 不回会让设备停在等待状态。
func (d *Device) handleMCP(env inboundEnvelope) {
	var req struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
	}
	if err := json.Unmarshal(env.Payload, &req); err != nil {
		d.logger.Info("收到无法解析的 MCP 载荷", "raw", truncate(env.Payload, 200))
		return
	}
	d.logger.Info("MCP 请求", "method", req.Method)
	if req.Method != "tools/list" {
		return
	}
	resp := map[string]any{
		"type": msgTypeMCP,
		"payload": map[string]any{
			"jsonrpc": "2.0",
			"id":      req.ID,
			"result":  map[string]any{"tools": []any{}},
		},
	}
	if err := d.writeJSON(resp); err != nil {
		d.logger.Warn("回 MCP 空工具列表失败", "error", err)
	}
}

// writeJSON 串行写一条文本消息。
func (d *Device) writeJSON(v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return d.write(websocket.TextMessage, data)
}

// write 串行写一条消息，写锁避免多 goroutine 并发写同一连接。
func (d *Device) write(messageType int, data []byte) error {
	d.writeMu.Lock()
	defer d.writeMu.Unlock()
	if err := d.conn.SetWriteDeadline(time.Now().Add(writeTimeout)); err != nil {
		return err
	}
	return d.conn.WriteMessage(messageType, data)
}

// writeClose 尽力发送关闭帧。
func writeClose(conn *websocket.Conn, reason string) {
	msg := websocket.FormatCloseMessage(websocket.CloseNormalClosure, reason)
	_ = conn.WriteControl(websocket.CloseMessage, msg, time.Now().Add(writeTimeout))
	_ = conn.Close()
}

// negotiateAudioParams 只接受协议允许的取值，其余回落默认值。
func negotiateAudioParams(req AudioParams) AudioParams {
	valid := defaultAudioParams()
	switch req.Format {
	case "opus", "pcm":
		valid.Format = req.Format
	}
	if req.SampleRate == 16000 {
		valid.SampleRate = req.SampleRate
	}
	if req.Channels == 1 || req.Channels == 2 {
		valid.Channels = req.Channels
	}
	switch req.FrameDuration {
	case 20, 40, 60, 100:
		valid.FrameDuration = req.FrameDuration
	}
	switch req.BitsPerSample {
	case 16, 24, 32:
		valid.BitsPerSample = req.BitsPerSample
	}
	if req.PlayBufferDuration > 0 {
		valid.PlayBufferDuration = req.PlayBufferDuration
	}
	return valid
}

// remoteHost 取对端地址，去掉端口便于日志阅读。
func remoteHost(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// errNoFrames 表示设备还没有可回放的录音。
var errNoFrames = errors.New("设备还没有录音，先让盒子说一句话")

// truncate 截断过长的原始载荷，避免日志被二进制噪声占满。
func truncate(data []byte, limit int) string {
	if len(data) <= limit {
		return string(data)
	}
	return fmt.Sprintf("%s…(%d bytes)", data[:limit], len(data))
}
