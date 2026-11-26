// Package api 把原声池暴露为平台内部 HTTP 接口。
// 身份字段由接入层注入，本阶段由调用方显式传入并只在测试范围内使用。
package api

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/Xiean730829/GamingPlatform/internal/media"
	"github.com/Xiean730829/GamingPlatform/internal/pool"
	"github.com/Xiean730829/GamingPlatform/internal/story"
)

// 统一响应码。HTTP 状态固定 200，业务状态由 code 表达。
const (
	codeOK           = 0
	codeInvalid      = 40001
	codeNotFound     = 40401
	codeUnavailable  = 40901
	codeUnauthorized = 40301
	codeExpired      = 41001
	codeInternal     = 50000
)

// maxBodyBytes 限制单次请求体，音频走本地文件路径而不是请求体。
const maxBodyBytes = 1 << 20

// Server 承载原声池和故事链的 HTTP 路由。
type Server struct {
	pool       *pool.Pool
	media      *media.Store
	storyStore *story.Store
	log        *slog.Logger
}

// New 组装接口层。
func New(p *pool.Pool, mediaStore *media.Store, log *slog.Logger) *Server {
	return &Server{pool: p, media: mediaStore, log: log}
}

// WithStoryStore 添加故事链存储支持（可选）。
func (s *Server) WithStoryStore(st *story.Store) *Server {
	s.storyStore = st
	return s
}

// Handler 返回平台内部路由。
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.health)
	mux.HandleFunc("POST /v1/voice/publish", s.publish)
	mux.HandleFunc("POST /v1/voice/search", s.search)
	mux.HandleFunc("POST /v1/voice/resolve", s.resolve)
	mux.HandleFunc("POST /v1/voice/revoke", s.revoke)
	mux.HandleFunc("GET /v1/voice/clips/{clipID}", s.clip)
	mux.HandleFunc("GET /v1/voice/audio/{grantID}", s.audio)

	// 故事链接口
	mux.HandleFunc("POST /v1/story/themes", s.handleListThemes)
	mux.HandleFunc("POST /v1/story/theme", s.handlePutTheme)
	mux.HandleFunc("POST /v1/story/match", s.handleMatchStory)
	mux.HandleFunc("POST /v1/story/create", s.handleCreateStory)
	mux.HandleFunc("POST /v1/story/append", s.handleAppendSegment)
	mux.HandleFunc("GET /v1/story/{story_id}", s.handleGetStory)
	mux.HandleFunc("POST /v1/story/claim", s.handleClaimStory)
	mux.HandleFunc("POST /v1/story/release", s.handleReleaseStory)

	// 通知接口
	mux.HandleFunc("GET /v1/notifications", s.handleGetNotifications)
	mux.HandleFunc("POST /v1/notifications/{id}/read", s.handleMarkNotificationRead)
	mux.HandleFunc("POST /v1/notifications/read-all", s.handleMarkAllRead)

	return mux
}

type envelope struct {
	Code  int    `json:"code"`
	Msg   string `json:"msg"`
	ReqID string `json:"reqid,omitempty"`
	Data  any    `json:"data,omitempty"`
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, envelope{Code: codeOK, Msg: "ok", Data: map[string]string{"status": "ok"}})
}

func (s *Server) publish(w http.ResponseWriter, r *http.Request) {
	var req pool.PublishRequest
	if !decode(w, r, &req) {
		return
	}
	started := time.Now()
	clip, existed, err := s.pool.Publish(r.Context(), req)
	if err != nil {
		s.fail(w, r, req.RequestID, err, "publish")
		return
	}
	s.log.InfoContext(r.Context(), "原声发布",
		"clip_id", clip.ClipID, "owner", clip.OwnerID, "topic", clip.Topic,
		"status", clip.Status, "existed", existed, "cost_ms", time.Since(started).Milliseconds())
	writeJSON(w, http.StatusOK, envelope{Code: codeOK, Msg: "ok", ReqID: req.RequestID,
		Data: map[string]any{"clip": clip, "existed": existed}})
}

func (s *Server) search(w http.ResponseWriter, r *http.Request) {
	var req pool.SearchRequest
	if !decode(w, r, &req) {
		return
	}
	candidates, err := s.pool.Search(r.Context(), req)
	if err != nil {
		s.fail(w, r, "", err, "search")
		return
	}
	s.log.InfoContext(r.Context(), "原声检索",
		"game", req.GameID, "match", req.MatchID, "recipient", req.RecipientID,
		"topic", req.Topic, "position", req.Position, "candidates", len(candidates))
	writeJSON(w, http.StatusOK, envelope{Code: codeOK, Msg: "ok",
		Data: map[string]any{"candidates": candidates}})
}

func (s *Server) resolve(w http.ResponseWriter, r *http.Request) {
	var req pool.ResolveRequest
	if !decode(w, r, &req) {
		return
	}
	grant, err := s.pool.Resolve(r.Context(), req)
	if err != nil {
		s.fail(w, r, req.RequestID, err, "resolve")
		return
	}
	s.log.InfoContext(r.Context(), "原声取用",
		"grant", grant.GrantID, "clip_id", grant.ClipID, "match", grant.MatchID,
		"recipient", grant.RecipientID, "expires_at", grant.ExpiresAt)
	writeJSON(w, http.StatusOK, envelope{Code: codeOK, Msg: "ok", ReqID: req.RequestID,
		Data: map[string]any{"grant": grant}})
}

func (s *Server) revoke(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ClipID string `json:"clip_id"`
	}
	if !decode(w, r, &req) {
		return
	}
	clip, err := s.pool.Revoke(r.Context(), req.ClipID)
	if err != nil {
		s.fail(w, r, "", err, "revoke")
		return
	}
	s.log.InfoContext(r.Context(), "原声撤回", "clip_id", clip.ClipID, "status", clip.Status)
	writeJSON(w, http.StatusOK, envelope{Code: codeOK, Msg: "ok", Data: map[string]any{"clip": clip}})
}

func (s *Server) clip(w http.ResponseWriter, r *http.Request) {
	clip, err := s.pool.Get(r.Context(), r.PathValue("clipID"))
	if err != nil {
		s.fail(w, r, "", err, "clip")
		return
	}
	writeJSON(w, http.StatusOK, envelope{Code: codeOK, Msg: "ok", Data: map[string]any{"clip": clip}})
}

// audio 在播放前复核授权，再按授权序号流式返回音频字节。
func (s *Server) audio(w http.ResponseWriter, r *http.Request) {
	object, err := s.pool.Audio(r.Context(), r.PathValue("grantID"))
	if err != nil {
		s.fail(w, r, "", err, "audio")
		return
	}
	file, err := s.media.OpenFile(object.Ref)
	if err != nil {
		s.log.ErrorContext(r.Context(), "音频副本不可读", "ref", object.Ref, "err", err)
		writeJSON(w, http.StatusOK, envelope{Code: codeUnavailable, Msg: "这段原声暂时读不到"})
		return
	}
	defer file.Close()
	w.Header().Set("Content-Type", contentType(object.Format))
	w.Header().Set("Cache-Control", "no-store")
	http.ServeContent(w, r, object.Ref, time.Time{}, file)
}

func contentType(format string) string {
	switch format {
	case media.FormatWAV:
		return "audio/wav"
	case media.FormatOpus:
		return "audio/ogg"
	default:
		return "audio/L16"
	}
}

func decode(w http.ResponseWriter, r *http.Request, target any) bool {
	body := http.MaxBytesReader(w, r.Body, maxBodyBytes)
	raw, err := io.ReadAll(body)
	if err != nil {
		writeJSON(w, http.StatusOK, envelope{Code: codeInvalid, Msg: "请求体过大或读取失败"})
		return false
	}
	if err := json.Unmarshal(raw, target); err != nil {
		writeJSON(w, http.StatusOK, envelope{Code: codeInvalid, Msg: "请求参数不是合法 JSON"})
		return false
	}
	return true
}

func (s *Server) fail(w http.ResponseWriter, r *http.Request, reqID string, err error, action string) {
	code, msg := classify(err)
	s.log.WarnContext(r.Context(), "原声池请求失败",
		"action", action, "code", code, "err", err)
	writeJSON(w, http.StatusOK, envelope{Code: code, Msg: msg, ReqID: reqID})
}

// classify 把池的错误映射为对外码与可操作提示。
func classify(err error) (int, string) {
	switch {
	case errors.Is(err, pool.ErrInvalidRequest):
		return codeInvalid, err.Error()
	case errors.Is(err, pool.ErrNotFound):
		return codeNotFound, "没有这段原声"
	case errors.Is(err, pool.ErrNotAvailable), errors.Is(err, media.ErrUnreadable):
		return codeUnavailable, "这段原声还不可用，请稍后重试"
	case errors.Is(err, pool.ErrExpired):
		return codeExpired, "这段原声已过期"
	case errors.Is(err, pool.ErrNotAuthorized):
		return codeUnauthorized, err.Error()
	default:
		return codeInternal, "原声池暂时不可用"
	}
}

func writeJSON(w http.ResponseWriter, status int, body envelope) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(body); err != nil {
		slog.Error("写入响应失败", "err", err)
	}
}
