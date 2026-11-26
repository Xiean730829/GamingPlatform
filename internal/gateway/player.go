package gateway

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/gorilla/websocket"
)

// 帧文件格式：8 字节魔数 + 重复的「4 字节大端长度 + 一帧音频」。
// 这是网关私有的容器，只用于把设备上传的原始 Opus 包原样存回来，
// 不做转码，因此回放时与设备协商格式天然一致。
const (
	frameFileMagic   = "OPUSFRM1"
	frameFileExt     = ".ofr"
	frameLengthBytes = 4
)

// SayOptions 控制一次播报。
type SayOptions struct {
	// Sentence 会作为 tts sentence_start 下发给设备，设备可用于显示或缓存。
	Sentence string
	// Interval 覆盖默认的帧间隔，仅用于调试（设为 0 表示按协商值实时推送）。
	Interval time.Duration
	// Leading 是首帧之前的等待，用于给设备留出打开播放通道的时间。
	Leading time.Duration
}

// SayResult 是一次播报的实测结果。
type SayResult struct {
	Frames   int           `json:"frames"`
	Bytes    int           `json:"bytes"`
	Duration time.Duration `json:"duration"`
	Aborted  bool          `json:"aborted"`
}

// Say 把一组音频帧推给设备：tts start → 逐帧二进制 → tts stop。
// 按协商的帧时长实时推送，设备侧缓冲由 play_buffer_duration 决定。
func (d *Device) Say(frames [][]byte, opts SayOptions) (SayResult, error) {
	if len(frames) == 0 {
		return SayResult{}, errNoFrames
	}

	d.mu.Lock()
	d.speakGen++
	gen := d.speakGen
	d.speaking = true
	interval := opts.Interval
	if interval <= 0 {
		interval = d.params.frameInterval()
	}
	leading := opts.Leading
	d.mu.Unlock()

	defer func() {
		d.mu.Lock()
		if d.speakGen == gen {
			d.speaking = false
		}
		d.mu.Unlock()
	}()

	if leading > 0 {
		time.Sleep(leading)
	}

	if err := d.writeJSON(map[string]any{
		"type":  msgTypeTTS,
		"state": ttsStateStart,
	}); err != nil {
		return SayResult{}, err
	}
	if opts.Sentence != "" {
		if err := d.writeJSON(map[string]any{
			"type":  msgTypeTTS,
			"state": ttsStateSentence,
			"text":  opts.Sentence,
		}); err != nil {
			return SayResult{}, err
		}
	}

	start := time.Now()
	result := SayResult{Frames: len(frames)}
	for _, frame := range frames {
		d.mu.Lock()
		stale := d.speakGen != gen
		d.mu.Unlock()
		if stale {
			result.Aborted = true
			break
		}
		if err := d.write(websocket.BinaryMessage, frame); err != nil {
			return result, err
		}
		result.Bytes += len(frame)
		time.Sleep(interval)
	}
	result.Duration = time.Since(start)

	stop := map[string]any{
		"type":  msgTypeTTS,
		"state": ttsStateStop,
	}
	if result.Aborted {
		stop["is_aborted"] = true
	}
	if err := d.writeJSON(stop); err != nil {
		return result, err
	}
	return result, nil
}

// ReplayCapture 把设备最近一次录音原样推回，用于验证下行通道。
// 这是最小验证里最关键的一步：音频是设备自己说的，格式无需协商。
func (d *Device) ReplayCapture(opts SayOptions) (SayResult, error) {
	d.mu.Lock()
	frames := make([][]byte, len(d.frames))
	copy(frames, d.frames)
	d.mu.Unlock()
	if len(frames) == 0 {
		return SayResult{}, errNoFrames
	}
	if opts.Sentence == "" {
		opts.Sentence = "我把你刚才说的话放回来听"
	}
	return d.Say(frames, opts)
}

// stopSpeaking 让当前推送循环在下一帧前退出。设备说 abort 时调用。
func (d *Device) stopSpeaking() {
	d.mu.Lock()
	d.speakGen++
	d.speaking = false
	d.mu.Unlock()
}

// Speaking 报告当前是否在推送音频。
func (d *Device) Speaking() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.speaking
}

// persistCapture 把最近一次录音写成帧文件，便于跨进程回放与人工核对。
// 未配置目录时跳过。
func (d *Device) persistCapture() error {
	if d.server == nil || d.server.recordDir == "" {
		return nil
	}
	d.mu.Lock()
	frames := make([][]byte, len(d.frames))
	copy(frames, d.frames)
	capture := d.capture
	d.mu.Unlock()
	if len(frames) == 0 {
		return nil
	}

	name := fmt.Sprintf("%s-%s%s", sanitizeName(d.id), time.Now().Format("20060102-150405"), frameFileExt)
	path := filepath.Join(d.server.recordDir, name)
	if err := writeFrameFile(path, frames); err != nil {
		return err
	}
	d.logger.Info("录音已落盘",
		"path", path,
		"frames", len(frames),
		"duration_ms", capture.DurationMS,
	)
	return nil
}

// writeFrameFile 按私有容器格式写入帧序列。
func writeFrameFile(path string, frames [][]byte) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()

	if _, err := f.WriteString(frameFileMagic); err != nil {
		return err
	}
	var header [frameLengthBytes]byte
	for _, frame := range frames {
		binary.BigEndian.PutUint32(header[:], uint32(len(frame)))
		if _, err := f.Write(header[:]); err != nil {
			return err
		}
		if _, err := f.Write(frame); err != nil {
			return err
		}
	}
	return f.Close()
}

// readFrameFile 读取帧文件。文件不合法时返回明确错误，不做容错。
func readFrameFile(path string) ([][]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()

	magic := make([]byte, len(frameFileMagic))
	if _, err := io.ReadFull(f, magic); err != nil {
		return nil, fmt.Errorf("读取帧文件头失败: %w", err)
	}
	if string(magic) != frameFileMagic {
		return nil, errors.New("不是网关帧文件（缺少 " + frameFileMagic + " 头）")
	}

	var frames [][]byte
	var header [frameLengthBytes]byte
	for {
		if _, err := io.ReadFull(f, header[:]); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			if errors.Is(err, io.ErrUnexpectedEOF) {
				return nil, errors.New("帧文件被截断")
			}
			return nil, err
		}
		size := binary.BigEndian.Uint32(header[:])
		if size == 0 || size > maxUploadBytes {
			return nil, fmt.Errorf("帧长度异常: %d", size)
		}
		frame := make([]byte, size)
		if _, err := io.ReadFull(f, frame); err != nil {
			return nil, fmt.Errorf("读取帧内容失败: %w", err)
		}
		frames = append(frames, frame)
	}
	return frames, nil
}

// splitPCM 把裸 PCM 数据按协商帧长切片，用于提交人工准备的测试音频。
func splitPCM(data []byte, params AudioParams) [][]byte {
	size := params.bytesPerFrame()
	if size <= 0 {
		return nil
	}
	var frames [][]byte
	for offset := 0; offset+size <= len(data); offset += size {
		frame := make([]byte, size)
		copy(frame, data[offset:offset+size])
		frames = append(frames, frame)
	}
	return frames
}

// sanitizeName 把设备标识里不适合做文件名的字符替换掉。
func sanitizeName(name string) string {
	out := make([]rune, 0, len(name))
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			out = append(out, r)
		default:
			out = append(out, '_')
		}
	}
	if len(out) == 0 {
		return "device"
	}
	return string(out)
}
