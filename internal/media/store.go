// Package media 保存原声的私有副本。本阶段落本地目录，
// 正式接入时替换为私有对象存储，接口保持不变。
package media

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// 支持的音频格式。首版按单声道 Opus 为正式格式，WAV/PCM 供本地测试。
const (
	FormatWAV  = "wav"
	FormatPCM  = "pcm16"
	FormatOpus = "opus"
)

// ErrUnreadable 表示音频文件不存在、为空或头部不符合声明的格式。
var ErrUnreadable = errors.New("音频不可读")

// Store 是私有音频目录。
type Store struct {
	root string
}

// Open 准备私有目录。
func Open(root string) (*Store, error) {
	if err := os.MkdirAll(root, 0o750); err != nil {
		return nil, fmt.Errorf("创建音频目录 %s: %w", root, err)
	}
	return &Store{root: root}, nil
}

// Path 返回对象引用的本地绝对路径。
func (s *Store) Path(ref string) string {
	return filepath.Join(s.root, filepath.Base(ref))
}

// Put 把服务端本地文件复制为私有副本，返回大小与摘要。
func (s *Store) Put(ref, srcPath string) (int64, string, error) {
	src, err := os.Open(srcPath)
	if err != nil {
		return 0, "", fmt.Errorf("%w: 打开 %s: %w", ErrUnreadable, srcPath, err)
	}
	defer src.Close()
	dst, err := os.OpenFile(s.Path(ref), os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o640)
	if err != nil {
		return 0, "", fmt.Errorf("写入音频副本 %s: %w", ref, err)
	}
	hash := sha256.New()
	size, err := io.Copy(io.MultiWriter(dst, hash), src)
	if closeErr := dst.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return 0, "", fmt.Errorf("写入音频副本 %s: %w", ref, err)
	}
	if size == 0 {
		return 0, "", fmt.Errorf("%w: %s 是空文件", ErrUnreadable, srcPath)
	}
	return size, hex.EncodeToString(hash.Sum(nil)), nil
}

// Probe 确认副本存在、非空且头部与声明格式一致。
func (s *Store) Probe(ref, format string) (int64, error) {
	path := s.Path(ref)
	info, err := os.Stat(path)
	if err != nil {
		return 0, fmt.Errorf("%w: %s: %w", ErrUnreadable, ref, err)
	}
	if info.Size() == 0 {
		return 0, fmt.Errorf("%w: %s 是空文件", ErrUnreadable, ref)
	}
	head := make([]byte, 44)
	file, err := os.Open(path)
	if err != nil {
		return 0, fmt.Errorf("%w: %s: %w", ErrUnreadable, ref, err)
	}
	defer file.Close()
	read, err := io.ReadFull(file, head)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) {
		return 0, fmt.Errorf("%w: %s: %w", ErrUnreadable, ref, err)
	}
	head = head[:read]
	switch format {
	case FormatWAV:
		if len(head) < 12 || string(head[0:4]) != "RIFF" || string(head[8:12]) != "WAVE" {
			return 0, fmt.Errorf("%w: %s 不是 WAV", ErrUnreadable, ref)
		}
	case FormatPCM:
		if len(head)%2 != 0 {
			return 0, fmt.Errorf("%w: %s 不是 16 位单声道 PCM", ErrUnreadable, ref)
		}
	case FormatOpus:
		if !strings.HasPrefix(string(head[:min(len(head), 4)]), "OggS") && !strings.HasPrefix(string(head[:min(len(head), 4)]), "Opus") {
			return 0, fmt.Errorf("%w: %s 不是 Ogg/Opus 容器", ErrUnreadable, ref)
		}
	default:
		return 0, fmt.Errorf("%w: 未知格式 %q", ErrUnreadable, format)
	}
	return info.Size(), nil
}

// OpenFile 打开副本供播放读取，调用方负责关闭。
func (s *Store) OpenFile(ref string) (*os.File, error) {
	file, err := os.Open(s.Path(ref))
	if err != nil {
		return nil, fmt.Errorf("%w: %s: %w", ErrUnreadable, ref, err)
	}
	return file, nil
}

// Remove 删除副本，供撤回后清理。
func (s *Store) Remove(ref string) error {
	if err := os.Remove(s.Path(ref)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("删除音频副本 %s: %w", ref, err)
	}
	return nil
}

// DurationMS 按 PCM16 单声道 16kHz 估算时长，供测试与体检使用。
func DurationMS(pcm []byte) int {
	if len(pcm) < 2 {
		return 0
	}
	samples := len(pcm) / 2
	return samples * 1000 / 16000
}

// WAVHeader 生成最小 16kHz 单声道 16 位 WAV 头，测试与本地样本用。
func WAVHeader(pcmBytes int) []byte {
	header := make([]byte, 44)
	copy(header[0:4], "RIFF")
	binary.LittleEndian.PutUint32(header[4:8], uint32(36+pcmBytes))
	copy(header[8:12], "WAVE")
	copy(header[12:16], "fmt ")
	binary.LittleEndian.PutUint32(header[16:20], 16)
	binary.LittleEndian.PutUint16(header[20:22], 1)
	binary.LittleEndian.PutUint16(header[22:24], 1)
	binary.LittleEndian.PutUint32(header[24:28], 16000)
	binary.LittleEndian.PutUint32(header[28:32], 32000)
	binary.LittleEndian.PutUint16(header[32:34], 2)
	binary.LittleEndian.PutUint16(header[34:36], 16)
	copy(header[36:40], "data")
	binary.LittleEndian.PutUint32(header[40:44], uint32(pcmBytes))
	return header
}
