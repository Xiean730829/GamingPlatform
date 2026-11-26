package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Xiean730829/GamingPlatform/internal/api"
	"github.com/Xiean730829/GamingPlatform/internal/media"
	"github.com/Xiean730829/GamingPlatform/internal/pool"
)

type response struct {
	Code int             `json:"code"`
	Msg  string          `json:"msg"`
	Data json.RawMessage `json:"data"`
}

type harness struct {
	handler http.Handler
	dir     string
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	dir := t.TempDir()
	mediaStore, err := media.Open(filepath.Join(dir, "objects"))
	if err != nil {
		t.Fatalf("准备音频目录: %v", err)
	}
	store, err := pool.Open(context.Background(), filepath.Join(dir, "index.db"))
	if err != nil {
		t.Fatalf("打开索引库: %v", err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("关闭索引库: %v", err)
		}
	})
	server := api.New(pool.New(store, mediaStore), mediaStore, newTestLogger())
	return &harness{handler: server.Handler(), dir: dir}
}

func (h *harness) do(t *testing.T, method, path string, body any) (int, response) {
	t.Helper()
	var reader *bytes.Reader
	if body == nil {
		reader = bytes.NewReader(nil)
	} else {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("编码请求: %v", err)
		}
		reader = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, path, reader)
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)
	if strings.HasPrefix(rec.Header().Get("Content-Type"), "application/json") {
		var parsed response
		if err := json.Unmarshal(rec.Body.Bytes(), &parsed); err != nil {
			t.Fatalf("解析响应 %s: %v", rec.Body.String(), err)
		}
		return rec.Code, parsed
	}
	return rec.Code, response{Code: 0, Msg: rec.Header().Get("Content-Type"), Data: rec.Body.Bytes()}
}

// newTestLogger 丢弃测试期间的日志输出。
func newTestLogger() *slog.Logger {
	return slog.New(slog.DiscardHandler)
}

func (h *harness) sample(t *testing.T) string {
	t.Helper()
	path := filepath.Join(h.dir, "line.wav")
	if err := os.WriteFile(path, append(media.WAVHeader(3200), make([]byte, 3200)...), 0o600); err != nil {
		t.Fatalf("写入样本: %v", err)
	}
	return path
}

func TestVoicePoolFlow(t *testing.T) {
	h := newHarness(t)

	status, published := h.do(t, http.MethodPost, "/v1/voice/publish", map[string]any{
		"request_id": "pub-1", "game_id": "story-relay", "owner_id": "kid-a", "owner_name": "小A",
		"topic": "森林冒险", "position": pool.PositionMiddle, "tags": []string{"回答树洞"},
		"source_match_id": "match-a", "duration_ms": 100, "audio_path": h.sample(t),
	})
	if status != http.StatusOK || published.Code != 0 {
		t.Fatalf("发布失败: %d %+v", status, published)
	}
	var publishData struct {
		Clip    pool.Clip `json:"clip"`
		Existed bool      `json:"existed"`
	}
	if err := json.Unmarshal(published.Data, &publishData); err != nil {
		t.Fatalf("解析发布结果: %v", err)
	}
	if publishData.Clip.Status != pool.StatusAvailable || publishData.Existed {
		t.Fatalf("发布结果异常: %+v", publishData)
	}

	_, found := h.do(t, http.MethodPost, "/v1/voice/search", map[string]any{
		"game_id": "story-relay", "match_id": "match-b", "recipient_id": "kid-b",
		"topic": "森林冒险", "tags": []string{"回答树洞"},
	})
	var searchData struct {
		Candidates []pool.Candidate `json:"candidates"`
	}
	if err := json.Unmarshal(found.Data, &searchData); err != nil {
		t.Fatalf("解析检索结果: %v", err)
	}
	if len(searchData.Candidates) != 1 {
		t.Fatalf("候选数 = %d, 期望 1", len(searchData.Candidates))
	}

	_, resolved := h.do(t, http.MethodPost, "/v1/voice/resolve", map[string]any{
		"request_id": "use-1", "clip_id": publishData.Clip.ClipID,
		"match_id": "match-b", "recipient_id": "kid-b", "turn_id": "turn-2",
	})
	var resolveData struct {
		Grant pool.Grant `json:"grant"`
	}
	if err := json.Unmarshal(resolved.Data, &resolveData); err != nil {
		t.Fatalf("解析取用结果: %v", err)
	}
	if resolveData.Grant.GrantID == "" || resolveData.Grant.ObjectRef == "" {
		t.Fatalf("授权结果缺少字段: %+v", resolveData.Grant)
	}

	status, audio := h.do(t, http.MethodGet, "/v1/voice/audio/"+resolveData.Grant.GrantID, nil)
	if status != http.StatusOK || len(audio.Data) == 0 {
		t.Fatalf("下载音频失败: %d %d bytes", status, len(audio.Data))
	}

	_, revoked := h.do(t, http.MethodPost, "/v1/voice/revoke", map[string]any{"clip_id": publishData.Clip.ClipID})
	if revoked.Code != 0 {
		t.Fatalf("撤回失败: %+v", revoked)
	}
	_, blocked := h.do(t, http.MethodGet, "/v1/voice/audio/"+resolveData.Grant.GrantID, nil)
	if blocked.Code != 40301 {
		t.Fatalf("撤回后播放应被拒绝, got %+v", blocked)
	}
}

func TestPublishRejectsBadBody(t *testing.T) {
	h := newHarness(t)
	req := httptest.NewRequest(http.MethodPost, "/v1/voice/publish", bytes.NewReader([]byte("{")))
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)
	var parsed response
	if err := json.Unmarshal(rec.Body.Bytes(), &parsed); err != nil {
		t.Fatalf("解析响应: %v", err)
	}
	if parsed.Code != 40001 {
		t.Fatalf("非法 JSON 应返回 40001, got %d", parsed.Code)
	}
}
