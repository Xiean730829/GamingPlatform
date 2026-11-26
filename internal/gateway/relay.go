package gateway

import (
	"sync/atomic"

	"github.com/gorilla/websocket"
)

// relayCounters 记录一台设备在转发链路里的收发量，是「边说边传是否成立」的验收依据。
type relayCounters struct {
	// framesSent 本设备说出、并被转发给至少一台对端的帧数。
	framesSent atomic.Int64
	// framesRecv 本设备从对端收到的帧数。
	framesRecv atomic.Int64
}

// RelayStats 是 relayCounters 的可序列化视图。
type RelayStats struct {
	FramesSent int64 `json:"frames_sent"`
	FramesRecv int64 `json:"frames_recv"`
}

func (c *relayCounters) snapshot() RelayStats {
	return RelayStats{
		FramesSent: c.framesSent.Load(),
		FramesRecv: c.framesRecv.Load(),
	}
}

// relayFrame 把一帧上行音频立刻复制给房间内其他在线设备，这就是「边说边传」。
//
// 由发起方的读循环在 handleAudioFrame 之后同步调用：此时发起方的锁已释放，
// 转发耗时不会阻塞它自己的录音统计。帧不做任何解码、混音或转码，原样推送。
func (s *Server) relayFrame(from *Device, data []byte) {
	if !s.relay {
		return
	}
	sent := int64(0)
	for _, target := range s.relayPeers(from) {
		if err := target.write(websocket.BinaryMessage, data); err != nil {
			target.logger.Warn("转发音频帧失败", "from", from.id, "error", err)
			continue
		}
		target.relay.framesRecv.Add(1)
		sent++
	}
	if sent > 0 {
		from.relay.framesSent.Add(1)
	}
}

// relayStart 在发起方开始说话时，通知对端准备接收。
// 设备靠 tts start 进入播报态，没有它，单独收到的二进制帧可能被丢弃。
func (s *Server) relayStart(from *Device) {
	if !s.relay {
		return
	}
	s.notifyPeers(from, map[string]any{
		"type":  msgTypeTTS,
		"state": ttsStateStart,
	})
}

// relayStop 在发起方说完时，通知对端把已缓冲的音频播完。
func (s *Server) relayStop(from *Device) {
	if !s.relay {
		return
	}
	s.notifyPeers(from, map[string]any{
		"type":  msgTypeTTS,
		"state": ttsStateStop,
	})
}

// notifyPeers 给 from 的全部对端发同一条文本消息。
func (s *Server) notifyPeers(from *Device, message map[string]any) {
	for _, target := range s.relayPeers(from) {
		if err := target.writeJSON(message); err != nil {
			target.logger.Warn("通知对端失败", "from", from.id, "error", err)
		}
	}
}

// relayPeers 返回可以接收 from 音频的其他在线设备。
//
// 帧是原样转发的，对端会按自己协商的参数解码；参数不一致时听到的是噪声，
// 所以这里只放行参数一致的设备。不一致的情况在接入时已经告警过，热路径不再重复记录。
func (s *Server) relayPeers(from *Device) []*Device {
	fromParams := from.audioParams()

	s.mu.RLock()
	peers := make([]*Device, 0, len(s.devices))
	for _, d := range s.devices {
		if d.id != from.id {
			peers = append(peers, d)
		}
	}
	s.mu.RUnlock()

	compatible := peers[:0]
	for _, d := range peers {
		if fromParams.relayCompatible(d.audioParams()) {
			compatible = append(compatible, d)
		}
	}
	return compatible
}

// relayCompatible 判断两套音频参数能否直接互通。
// PlayBufferDuration 是设备侧的播放缓冲，不参与判断。
func (p AudioParams) relayCompatible(other AudioParams) bool {
	return p.Format == other.Format &&
		p.SampleRate == other.SampleRate &&
		p.Channels == other.Channels &&
		p.FrameDuration == other.FrameDuration
}

// warnIncompatiblePeers 在设备接入时检查它与已在线设备的音频参数。
// 参数不一致不会报错，只是两端听不到彼此，所以必须在接入时就告警，
// 否则现象是「没声音」，排查成本很高。
func (s *Server) warnIncompatiblePeers(d *Device) {
	if !s.relay {
		return
	}
	params := d.audioParams()
	for _, other := range s.snapshotDevices() {
		if other.id == d.id {
			continue
		}
		if params.relayCompatible(other.audioParams()) {
			continue
		}
		s.logger.Warn("音频参数不一致，两端之间不会互相转发",
			"device", d.id,
			"device_params", params,
			"peer", other.id,
			"peer_params", other.audioParams(),
		)
	}
}
