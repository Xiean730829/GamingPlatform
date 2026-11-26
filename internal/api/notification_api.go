package api

import (
	"net/http"
)

// 通知相关 API 端点

// handleGetNotifications 获取玩家的通知列表
func (s *Server) handleGetNotifications(w http.ResponseWriter, r *http.Request) {
	playerID := r.URL.Query().Get("player_id")
	if playerID == "" {
		s.writeError(w, r, codeInvalid, "missing player_id", nil)
		return
	}

	unreadOnly := r.URL.Query().Get("unread_only") == "true"

	if s.storyStore == nil {
		s.writeError(w, r, codeUnavailable, "story feature not available", nil)
		return
	}

	notifications, err := s.storyStore.GetNotifications(r.Context(), playerID, unreadOnly)
	if err != nil {
		s.writeError(w, r, codeInternal, "get notifications failed", err)
		return
	}

	s.writeJSON(w, r, notifications)
}

// handleMarkNotificationRead 标记通知为已读
func (s *Server) handleMarkNotificationRead(w http.ResponseWriter, r *http.Request) {
	notificationID := r.PathValue("id")
	if notificationID == "" {
		s.writeError(w, r, codeInvalid, "missing notification id", nil)
		return
	}

	if s.storyStore == nil {
		s.writeError(w, r, codeUnavailable, "story feature not available", nil)
		return
	}

	err := s.storyStore.MarkNotificationRead(r.Context(), notificationID)
	if err != nil {
		s.writeError(w, r, codeInternal, "mark read failed", err)
		return
	}

	s.writeJSON(w, r, map[string]any{"success": true})
}

// handleMarkAllRead 标记所有通知为已读
func (s *Server) handleMarkAllRead(w http.ResponseWriter, r *http.Request) {
	playerID := r.URL.Query().Get("player_id")
	if playerID == "" {
		s.writeError(w, r, codeInvalid, "missing player_id", nil)
		return
	}

	if s.storyStore == nil {
		s.writeError(w, r, codeUnavailable, "story feature not available", nil)
		return
	}

	err := s.storyStore.MarkAllNotificationsRead(r.Context(), playerID)
	if err != nil {
		s.writeError(w, r, codeInternal, "mark all read failed", err)
		return
	}

	s.writeJSON(w, r, map[string]any{"success": true})
}
