package gateway

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// 路由与查询参数。集中定义，避免处理器里散落字符串。
const (
	pathRoot        = "/"
	pathHealthz     = "/healthz"
	pathDevices     = "/api/devices"
	pathSay         = "/api/say"
	pathSayAll      = "/api/say-all"
	paramDevice     = "device"
	paramSentence   = "sentence"
	paramPath       = "path"
	paramLeading    = "leading"
	paramLoop       = "loop"
	contentTypeJSON = "application/json; charset=utf-8"
)

// Config 是网关的启动配置。
type Config struct {
	// Addr 是监听地址，例如 127.0.0.1:18770。
	Addr string
	// RecordDir 是设备录音落盘目录；为空则不落盘。
	RecordDir string
	// AllowedOrigins 是 WebSocket 来源白名单；为空表示不限制（仅限内网验证）。
	AllowedOrigins []string
	// Relay 开启后，一台设备的上行音频会实时复制给其他在线设备（边说边传）。
	// 关闭时网关只收不发，行为与最小连通性验证一致。
	Relay bool
	// Logger 为空时使用默认 logger。
	Logger *slog.Logger
}

// Server 是设备接入网关。
type Server struct {
	logger    *slog.Logger
	upgrader  websocket.Upgrader
	recordDir string
	relay     bool

	mu      sync.RWMutex
	devices map[string]*Device
}

// New 构造网关。
func New(cfg Config) *Server {
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	s := &Server{
		logger:    logger,
		recordDir: cfg.RecordDir,
		relay:     cfg.Relay,
		devices:   make(map[string]*Device),
	}
	s.upgrader = websocket.Upgrader{
		ReadBufferSize:  4096,
		WriteBufferSize: 4096,
		CheckOrigin:     originChecker(cfg.AllowedOrigins),
	}
	return s
}

// Handler 返回网关的 HTTP 处理器。
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc(pathHealthz, s.handleHealthz)
	mux.HandleFunc(pathDevices, s.handleDevices)
	mux.HandleFunc(pathSay, s.handleSay)
	mux.HandleFunc(pathSayAll, s.handleSayAll)
	// 设备连任意路径都接受：灵矽服务端挂在 "/"，不同固件可能带不同路径。
	mux.HandleFunc(pathRoot, s.handleWebSocket)
	return mux
}

// Prepare 创建落盘目录。落盘失败直接报错，不要到录音时才失败。
func (s *Server) Prepare() error {
	if s.recordDir == "" {
		return nil
	}
	return os.MkdirAll(s.recordDir, 0o755)
}

// handleWebSocket 升级连接并交给设备生命周期处理。
func (s *Server) handleWebSocket(w http.ResponseWriter, r *http.Request) {
	conn, err := s.upgrader.Upgrade(w, r, nil)
	if err != nil {
		s.logger.Warn("WebSocket 升级失败", "remote", r.RemoteAddr, "error", err)
		return
	}
	s.serve(conn, r)
}

// handleHealthz 用于确认网关存活。
func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	s.mu.RLock()
	count := len(s.devices)
	s.mu.RUnlock()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"devices": count,
		"relay":   s.relay,
		"time":    time.Now().Format(time.RFC3339),
	})
}

// handleDevices 输出所有已接入设备的状态，是验收时的主要观察点。
func (s *Server) handleDevices(w http.ResponseWriter, r *http.Request) {
	s.mu.RLock()
	snapshots := make([]DeviceSnapshot, 0, len(s.devices))
	for _, d := range s.devices {
		snapshots = append(snapshots, d.Snapshot())
	}
	s.mu.RUnlock()
	sort.Slice(snapshots, func(i, j int) bool { return snapshots[i].DeviceID < snapshots[j].DeviceID })
	writeJSON(w, http.StatusOK, map[string]any{"devices": snapshots})
}

// handleSay 向指定设备推一段音频。
// 不带 path 时回环最近一次录音；带 path 时推帧文件（.ofr）或裸 PCM（.pcm）。
func (s *Server) handleSay(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "只接受 POST")
		return
	}
	deviceID := strings.TrimSpace(r.URL.Query().Get(paramDevice))
	if deviceID == "" {
		writeError(w, http.StatusBadRequest, "缺少 device 参数")
		return
	}
	device, ok := s.device(deviceID)
	if !ok {
		writeError(w, http.StatusNotFound, "设备未连接: "+deviceID)
		return
	}

	opts := SayOptions{Sentence: r.URL.Query().Get(paramSentence)}
	if raw := r.URL.Query().Get(paramLeading); raw != "" {
		if ms, err := time.ParseDuration(raw + "ms"); err == nil {
			opts.Leading = ms
		}
	}

	source := r.URL.Query().Get(paramPath)
	var (
		result SayResult
		err    error
	)
	if source == "" {
		result, err = device.ReplayCapture(opts)
	} else {
		result, err = s.sayFile(device, source, opts)
	}
	respondSay(w, device, result, err)
}

// handleSayAll 向所有在线设备推同一段音频，用于两台盒子同步响的验证。
func (s *Server) handleSayAll(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "只接受 POST")
		return
	}
	opts := SayOptions{Sentence: r.URL.Query().Get(paramSentence)}
	source := r.URL.Query().Get(paramPath)
	targets := s.snapshotDevices()
	if len(targets) == 0 {
		writeError(w, http.StatusConflict, "当前没有已连接设备")
		return
	}

	type outcome struct {
		DeviceID string    `json:"device_id"`
		Result   SayResult `json:"result"`
		Error    string    `json:"error,omitempty"`
	}
	results := make([]outcome, 0, len(targets))
	var wg sync.WaitGroup
	var mu sync.Mutex
	for _, device := range targets {
		wg.Add(1)
		go func(d *Device) {
			defer wg.Done()
			var (
				res SayResult
				err error
			)
			if source == "" {
				res, err = d.ReplayCapture(opts)
			} else {
				res, err = s.sayFile(d, source, opts)
			}
			item := outcome{DeviceID: d.ID(), Result: res}
			if err != nil {
				item.Error = err.Error()
			}
			mu.Lock()
			results = append(results, item)
			mu.Unlock()
		}(device)
	}
	wg.Wait()
	sort.Slice(results, func(i, j int) bool { return results[i].DeviceID < results[j].DeviceID })
	writeJSON(w, http.StatusOK, map[string]any{"results": results})
}

// sayFile 从帧文件或裸 PCM 文件推送音频。
func (s *Server) sayFile(device *Device, source string, opts SayOptions) (SayResult, error) {
	lower := strings.ToLower(source)
	switch {
	case strings.HasSuffix(lower, frameFileExt):
		frames, err := readFrameFile(source)
		if err != nil {
			return SayResult{}, err
		}
		return device.Say(frames, opts)
	case strings.HasSuffix(lower, ".pcm"):
		data, err := os.ReadFile(source)
		if err != nil {
			return SayResult{}, err
		}
		frames := splitPCM(data, device.snapshotParams())
		if len(frames) == 0 {
			return SayResult{}, errors.New("PCM 数据不足一帧，或设备协商的不是 PCM 格式")
		}
		return device.Say(frames, opts)
	default:
		return SayResult{}, errors.New("只支持 " + frameFileExt + " 帧文件与 .pcm 裸数据")
	}
}

// respondSay 把播报结果转成统一响应。
func respondSay(w http.ResponseWriter, device *Device, result SayResult, err error) {
	if err != nil {
		status := http.StatusBadGateway
		if errors.Is(err, errNoFrames) {
			status = http.StatusConflict
		}
		if errors.Is(err, os.ErrNotExist) {
			status = http.StatusNotFound
		}
		writeErrorStatus(w, status, err.Error(), map[string]any{"device_id": device.ID()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"device_id":    device.ID(),
		"frames":       result.Frames,
		"bytes":        result.Bytes,
		"duration_ms":  result.Duration.Milliseconds(),
		"aborted":      result.Aborted,
		"audio_format": device.AudioFormat(),
	})
}

// register 登记设备。同一 device_id 重连时替换旧连接，避免残留死连接。
func (s *Server) register(d *Device) {
	s.mu.Lock()
	old := s.devices[d.id]
	s.devices[d.id] = d
	s.mu.Unlock()
	if old != nil && old != d {
		d.logger.Info("同名设备重连，关闭旧连接")
		old.stopSpeaking()
		_ = old.conn.Close()
	}
}

// unregister 移除设备，但要避免旧连接把新连接删掉。
func (s *Server) unregister(d *Device) {
	s.mu.Lock()
	if s.devices[d.id] == d {
		delete(s.devices, d.id)
	}
	s.mu.Unlock()
}

// device 按标识查设备。
func (s *Server) device(id string) (*Device, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	d, ok := s.devices[id]
	return d, ok
}

// snapshotDevices 返回设备切片，供广播使用。
func (s *Server) snapshotDevices() []*Device {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*Device, 0, len(s.devices))
	for _, d := range s.devices {
		out = append(out, d)
	}
	return out
}

// snapshotParams 返回协商参数副本。
func (d *Device) snapshotParams() AudioParams {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.params
}

// originChecker 按白名单校验来源。白名单为空时放行所有来源，
// 因为设备作为客户端可能不带 Origin；这只是内网验证用的宽松策略。
func originChecker(allowed []string) func(*http.Request) bool {
	if len(allowed) == 0 {
		return func(*http.Request) bool { return true }
	}
	set := make(map[string]struct{}, len(allowed))
	for _, origin := range allowed {
		set[strings.TrimSpace(origin)] = struct{}{}
	}
	return func(r *http.Request) bool {
		origin := r.Header.Get("Origin")
		if origin == "" {
			return true
		}
		_, ok := set[origin]
		return ok
	}
}

// newSessionID 生成会话标识。
func newSessionID() string {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "sess-" + time.Now().Format("150405.000000")
	}
	return hex.EncodeToString(buf[:])
}

// writeJSON 输出成功响应。
func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", contentTypeJSON)
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// writeError 输出错误响应。
func writeError(w http.ResponseWriter, status int, message string) {
	writeErrorStatus(w, status, message, nil)
}

// writeErrorStatus 输出带上下文数据的错误响应。
func writeErrorStatus(w http.ResponseWriter, status int, message string, data any) {
	body := map[string]any{"ok": false, "message": message}
	if data != nil {
		body["data"] = data
	}
	writeJSON(w, status, body)
}
