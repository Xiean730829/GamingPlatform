// Package gateway 实现「设备接入网关」的最小连通性验证：
// 复刻灵矽设备侧的 WebSocket 协议（hello / listen / tts + 二进制音频帧），
// 用来回答三个问题：盒子能否连上我们、我们能否收到盒子的音频、我们推音频盒子能否出声。
//
// 本包只做验证，不含房间、匹配与业务规则；冒烟通过后再演进成正式接入层。
package gateway

import "time"

// 设备与网关之间的消息类型。取值与灵矽设备协议一致，不能随意改动。
const (
	msgTypeHello   = "hello"
	msgTypeListen  = "listen"
	msgTypeState   = "state"
	msgTypeTTS     = "tts"
	msgTypeSTT     = "stt"
	msgTypeMCP     = "mcp"
	msgTypeAbort   = "abort"
	msgTypeGoodbye = "goodbye"
)

// listen 消息的 state 取值。
const (
	listenStateStart  = "start"
	listenStateStop   = "stop"
	listenStateDetect = "detect"
)

// tts 消息的 state 取值。
const (
	ttsStateStart    = "start"
	ttsStateStop     = "stop"
	ttsStateSentence = "sentence_start"
)

// 音频默认参数。设备 hello 会带上自己的请求值，网关只接受协议允许的取值，
// 非法或缺失时回落到这里的默认值。
const (
	defaultSampleRate    = 16000
	defaultChannels      = 1
	defaultFrameDuration = 60
	defaultBitsPerSample = 16
	defaultAudioFormat   = "opus"
)

// 网关内部限制。
const (
	// helloTimeout 是连接升级后等待 hello 的上限，与灵矽服务端一致。
	helloTimeout = 30 * time.Second
	// readIdleTimeout 读超时；设备会定期 ping，超时视为掉线。
	readIdleTimeout = 90 * time.Second
	// writeTimeout 单次写入上限。
	writeTimeout = 10 * time.Second
	// maxCaptureFrames 单次录音最多保留的帧数，防止异常设备把内存打满。
	// 按 60ms 一帧计算，600 帧约 36 秒。
	maxCaptureFrames = 600
	// maxUploadBytes 单次录音累计字节上限，约 8MB。
	maxUploadBytes = 8 << 20
)

// AudioParams 是协商后的音频参数，字段名与设备协议一致。
type AudioParams struct {
	Format             string `json:"format"`
	SampleRate         int    `json:"sample_rate"`
	Channels           int    `json:"channels"`
	FrameDuration      int    `json:"frame_duration"`
	BitsPerSample      int    `json:"bits_per_sample,omitempty"`
	PlayBufferDuration int    `json:"play_buffer_duration,omitempty"`
}

// defaultAudioParams 返回与灵矽服务端一致的默认参数。
func defaultAudioParams() AudioParams {
	return AudioParams{
		Format:             defaultAudioFormat,
		SampleRate:         defaultSampleRate,
		Channels:           defaultChannels,
		FrameDuration:      defaultFrameDuration,
		BitsPerSample:      defaultBitsPerSample,
		PlayBufferDuration: 600,
	}
}

// bytesPerFrame 返回 PCM 下一帧的字节数；opus 不适用，返回 0。
func (p AudioParams) bytesPerFrame() int {
	if p.Format != "pcm" {
		return 0
	}
	bits := p.BitsPerSample
	if bits == 0 {
		bits = defaultBitsPerSample
	}
	return p.SampleRate * p.FrameDuration / 1000 * p.Channels * bits / 8
}

// frameInterval 返回单帧时长。
func (p AudioParams) frameInterval() time.Duration {
	ms := p.FrameDuration
	if ms <= 0 {
		ms = defaultFrameDuration
	}
	return time.Duration(ms) * time.Millisecond
}

// captureState 记录一次录音的统计，验收时直接看这些数字。
type captureState struct {
	// Recording 表示当前是否处于 listen start 与 stop 之间。
	Recording bool `json:"recording"`
	// Frames 已收到的音频帧数。
	Frames int `json:"frames"`
	// Bytes 已收到的音频字节数。
	Bytes int64 `json:"bytes"`
	// FirstFrameAt 首帧到达时间。
	FirstFrameAt *time.Time `json:"first_frame_at,omitempty"`
	// LastFrameAt 末帧到达时间。
	LastFrameAt *time.Time `json:"last_frame_at,omitempty"`
	// DurationMS 首末帧覆盖的时长，是设备真实说了多久的实测值。
	DurationMS int64 `json:"duration_ms"`
	// Truncated 表示因超出上限被丢弃的帧数。
	Truncated int `json:"truncated"`
}
