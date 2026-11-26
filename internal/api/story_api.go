package api

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/Xiean730829/GamingPlatform/internal/story"
)

func (s *Server) handlePutTheme(w http.ResponseWriter, r *http.Request) {
	var theme story.Theme
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes)).Decode(&theme); err != nil {
		s.writeError(w, r, codeInvalid, "invalid request", err)
		return
	}
	if strings.TrimSpace(theme.ID) == "" || strings.TrimSpace(theme.GameID) == "" || strings.TrimSpace(theme.Title) == "" || strings.TrimSpace(theme.Background) == "" {
		s.writeError(w, r, codeInvalid, "missing theme fields", nil)
		return
	}
	if s.storyStore == nil {
		s.writeError(w, r, codeUnavailable, "story feature not available", nil)
		return
	}
	if err := s.storyStore.PutTheme(r.Context(), &theme); err != nil {
		s.writeError(w, r, codeInternal, "save theme failed", err)
		return
	}
	s.writeJSON(w, r, map[string]bool{"saved": true})
}

// 故事链相关 API 端点

// handleListThemes 列出可用主题
func (s *Server) handleListThemes(w http.ResponseWriter, r *http.Request) {
	var req struct {
		GameID string `json:"game_id"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes)).Decode(&req); err != nil {
		s.writeError(w, r, codeInvalid, "invalid request", err)
		return
	}

	if s.storyStore == nil {
		s.writeError(w, r, codeUnavailable, "story feature not available", nil)
		return
	}

	themes, err := s.storyStore.ListThemes(r.Context(), req.GameID)
	if err != nil {
		s.writeError(w, r, codeInternal, "list themes failed", err)
		return
	}

	s.writeJSON(w, r, themes)
}

// handleMatchStory 匹配可接续的故事
func (s *Server) handleMatchStory(w http.ResponseWriter, r *http.Request) {
	var req story.MatchRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes)).Decode(&req); err != nil {
		s.writeError(w, r, codeInvalid, "invalid request", err)
		return
	}

	if s.storyStore == nil {
		s.writeError(w, r, codeUnavailable, "story feature not available", nil)
		return
	}

	detail, err := s.storyStore.MatchStory(r.Context(), &req)
	if err == story.ErrNoAvailableStory {
		s.writeJSON(w, r, map[string]any{"matched": false, "reason": "no_available_story"})
		return
	}
	if err != nil {
		s.writeError(w, r, codeInternal, "match story failed", err)
		return
	}

	s.writeJSON(w, r, map[string]any{"matched": true, "story": detail})
}

// handleCreateStory 创建新故事
func (s *Server) handleCreateStory(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ThemeID    string `json:"theme_id"`
		PlayerID   string `json:"player_id"`
		PlayerName string `json:"player_name"`
		ClipID     string `json:"clip_id"`
		Text       string `json:"text"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes)).Decode(&req); err != nil {
		s.writeError(w, r, codeInvalid, "invalid request", err)
		return
	}

	if s.storyStore == nil {
		s.writeError(w, r, codeUnavailable, "story feature not available", nil)
		return
	}

	theme, err := s.storyStore.GetTheme(r.Context(), req.ThemeID)
	if err != nil {
		s.writeError(w, r, codeNotFound, "theme not found", err)
		return
	}

	firstSegment := &story.AppendRequest{
		PlayerID:   req.PlayerID,
		PlayerName: req.PlayerName,
		ClipID:     req.ClipID,
		Text:       req.Text,
	}

	detail, err := s.storyStore.CreateStory(r.Context(), theme, firstSegment)
	if err != nil {
		s.writeError(w, r, codeInternal, "create story failed", err)
		return
	}

	s.writeJSON(w, r, detail)
}

// handleAppendSegment 追加故事片段
func (s *Server) handleAppendSegment(w http.ResponseWriter, r *http.Request) {
	var req story.AppendRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes)).Decode(&req); err != nil {
		s.writeError(w, r, codeInvalid, "invalid request", err)
		return
	}

	if s.storyStore == nil {
		s.writeError(w, r, codeUnavailable, "story feature not available", nil)
		return
	}

	detail, err := s.storyStore.AppendSegment(r.Context(), &req)
	if err == story.ErrStoryNotFound {
		s.writeError(w, r, codeNotFound, "story not found", err)
		return
	}
	if err == story.ErrVersionMismatch {
		s.writeError(w, r, codeInvalid, "version mismatch", err)
		return
	}
	if err == story.ErrStoryLocked {
		s.writeError(w, r, codeUnavailable, "story is not reserved by this player", err)
		return
	}
	if err == story.ErrAlreadyParticipated {
		s.writeError(w, r, codeInvalid, "already participated", err)
		return
	}
	if err != nil {
		s.writeError(w, r, codeInternal, "append segment failed", err)
		return
	}

	s.writeJSON(w, r, detail)
}

// handleGetStory 获取故事详情
func (s *Server) handleGetStory(w http.ResponseWriter, r *http.Request) {
	storyID := r.PathValue("story_id")
	if storyID == "" {
		s.writeError(w, r, codeInvalid, "missing story_id", nil)
		return
	}

	if s.storyStore == nil {
		s.writeError(w, r, codeUnavailable, "story feature not available", nil)
		return
	}

	detail, err := s.storyStore.GetStoryDetail(r.Context(), storyID)
	if err == story.ErrStoryNotFound {
		s.writeError(w, r, codeNotFound, "story not found", err)
		return
	}
	if err != nil {
		s.writeError(w, r, codeInternal, "get story failed", err)
		return
	}

	s.writeJSON(w, r, detail)
}

// handleClaimStory 占用故事
func (s *Server) handleClaimStory(w http.ResponseWriter, r *http.Request) {
	var req struct {
		StoryID       string `json:"story_id"`
		PlayerID      string `json:"player_id"`
		ExpectVersion int    `json:"expect_version"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes)).Decode(&req); err != nil {
		s.writeError(w, r, codeInvalid, "invalid request", err)
		return
	}

	if s.storyStore == nil {
		s.writeError(w, r, codeUnavailable, "story feature not available", nil)
		return
	}

	err := s.storyStore.ClaimStory(r.Context(), req.StoryID, req.PlayerID, req.ExpectVersion)
	if err == story.ErrStoryLocked {
		s.writeError(w, r, codeUnavailable, "story is locked", err)
		return
	}
	if err != nil {
		s.writeError(w, r, codeInternal, "claim story failed", err)
		return
	}

	s.writeJSON(w, r, map[string]any{"claimed": true})
}

// handleReleaseStory 释放故事占用
func (s *Server) handleReleaseStory(w http.ResponseWriter, r *http.Request) {
	var req struct {
		StoryID  string `json:"story_id"`
		PlayerID string `json:"player_id"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes)).Decode(&req); err != nil {
		s.writeError(w, r, codeInvalid, "invalid request", err)
		return
	}

	if s.storyStore == nil {
		s.writeError(w, r, codeUnavailable, "story feature not available", nil)
		return
	}

	err := s.storyStore.ReleaseStory(r.Context(), req.StoryID, req.PlayerID)
	if err != nil {
		s.writeError(w, r, codeInternal, "release story failed", err)
		return
	}

	s.writeJSON(w, r, map[string]any{"released": true})
}

// writeJSON 写入成功响应
func (s *Server) writeJSON(w http.ResponseWriter, r *http.Request, data any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	resp := map[string]any{"code": codeOK, "msg": "success", "data": data}
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		s.log.DebugContext(r.Context(), "write response", "error", err)
	}
}

// writeError 写入错误响应
func (s *Server) writeError(w http.ResponseWriter, r *http.Request, code int, msg string, err error) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	resp := map[string]any{"code": code, "msg": msg}
	if err != nil {
		s.log.WarnContext(r.Context(), "api error", "code", code, "msg", msg, "error", err)
	}
	if encErr := json.NewEncoder(w).Encode(resp); encErr != nil {
		s.log.DebugContext(r.Context(), "write error response", "error", encErr)
	}
}
