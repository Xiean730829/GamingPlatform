package story

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
)

var (
	ErrStoryNotFound       = errors.New("story not found")
	ErrStoryLocked         = errors.New("story is locked by another player")
	ErrVersionMismatch     = errors.New("version mismatch")
	ErrAlreadyParticipated = errors.New("player already participated in this story")
	ErrStoryFull           = errors.New("story has reached maximum segments")
	ErrNoAvailableStory    = errors.New("no available story to match")
)

const (
	StatusOpen   = "open"
	StatusLocked = "locked"
	StatusClosed = "closed"

	defaultLockDuration = 10 * time.Minute
)

// Store 提供故事链的持久化存储。
type Store struct {
	db *sql.DB
}

// NewStore 创建故事链存储。
func NewStore(db *sql.DB) (*Store, error) {
	s := &Store{db: db}
	if err := s.migrate(); err != nil {
		return nil, fmt.Errorf("migrate story tables: %w", err)
	}
	return s, nil
}

func (s *Store) migrate() error {
	schema := `
	CREATE TABLE IF NOT EXISTS story_themes (
		id TEXT PRIMARY KEY,
		game_id TEXT NOT NULL,
		title TEXT NOT NULL,
		background TEXT NOT NULL,
		opening_text TEXT,
		opening_clip TEXT,
		tags TEXT,
		is_active INTEGER NOT NULL DEFAULT 1,
		created_at INTEGER NOT NULL
	);
	CREATE INDEX IF NOT EXISTS idx_themes_game ON story_themes(game_id, is_active);

	CREATE TABLE IF NOT EXISTS stories (
		id TEXT PRIMARY KEY,
		game_id TEXT NOT NULL,
		theme_id TEXT NOT NULL,
		theme_title TEXT NOT NULL,
		status TEXT NOT NULL,
		version INTEGER NOT NULL DEFAULT 1,
		segment_count INTEGER NOT NULL DEFAULT 0,
		participants TEXT NOT NULL,
		locked_by TEXT,
		locked_at INTEGER,
		lock_expire_at INTEGER,
		created_at INTEGER NOT NULL,
		updated_at INTEGER NOT NULL
	);
	CREATE INDEX IF NOT EXISTS idx_stories_theme ON stories(theme_id, status);
	CREATE INDEX IF NOT EXISTS idx_stories_lock ON stories(locked_by, lock_expire_at);

	CREATE TABLE IF NOT EXISTS story_segments (
		id TEXT PRIMARY KEY,
		story_id TEXT NOT NULL,
		position INTEGER NOT NULL,
		author_id TEXT NOT NULL,
		author_name TEXT NOT NULL,
		clip_id TEXT NOT NULL,
		text TEXT NOT NULL,
		created_at INTEGER NOT NULL,
		UNIQUE(story_id, position)
	);
	CREATE INDEX IF NOT EXISTS idx_segments_story ON story_segments(story_id, position);

	CREATE TABLE IF NOT EXISTS notifications (
		id TEXT PRIMARY KEY,
		player_id TEXT NOT NULL,
		type TEXT NOT NULL,
		story_id TEXT NOT NULL,
		trigger_by TEXT NOT NULL,
		trigger_name TEXT NOT NULL,
		message TEXT NOT NULL,
		read INTEGER NOT NULL DEFAULT 0,
		created_at INTEGER NOT NULL
	);
	CREATE INDEX IF NOT EXISTS idx_notifications_player ON notifications(player_id, read, created_at DESC);
	`
	_, err := s.db.Exec(schema)
	return err
}

// CreateStory 创建新故事链（由第一位玩家的第一段触发）。
func (s *Store) CreateStory(ctx context.Context, theme *Theme, firstSegment *AppendRequest) (*StoryDetail, error) {
	var existingStory string
	err := s.db.QueryRowContext(ctx, `SELECT story_id FROM story_segments WHERE clip_id = ?`, firstSegment.ClipID).Scan(&existingStory)
	if err == nil {
		return s.GetStoryDetail(ctx, existingStory)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	storyID := uuid.New().String()
	now := time.Now()
	participants := []string{firstSegment.PlayerID}
	participantsJSON, _ := json.Marshal(participants)

	story := &Story{
		ID:           storyID,
		GameID:       theme.GameID,
		ThemeID:      theme.ID,
		ThemeTitle:   theme.Title,
		Status:       StatusOpen,
		Version:      1,
		SegmentCount: 1,
		Participants: participants,
		CreatedAt:    now,
		UpdatedAt:    now,
	}

	_, err = tx.ExecContext(ctx, `
		INSERT INTO stories (id, game_id, theme_id, theme_title, status, version, segment_count, participants, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		story.ID, story.GameID, story.ThemeID, story.ThemeTitle, story.Status, story.Version, story.SegmentCount,
		string(participantsJSON), now.Unix(), now.Unix())
	if err != nil {
		return nil, fmt.Errorf("insert story: %w", err)
	}

	segmentID := uuid.New().String()
	segment := &Segment{
		ID:         segmentID,
		StoryID:    storyID,
		Position:   1,
		AuthorID:   firstSegment.PlayerID,
		AuthorName: firstSegment.PlayerName,
		ClipID:     firstSegment.ClipID,
		Text:       firstSegment.Text,
		CreatedAt:  now,
	}

	_, err = tx.ExecContext(ctx, `
		INSERT INTO story_segments (id, story_id, position, author_id, author_name, clip_id, text, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		segment.ID, segment.StoryID, segment.Position, segment.AuthorID, segment.AuthorName, segment.ClipID, segment.Text, now.Unix())
	if err != nil {
		return nil, fmt.Errorf("insert segment: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}

	return &StoryDetail{
		Story:    *story,
		Segments: []Segment{*segment},
		Theme:    theme,
	}, nil
}

// MatchStory 匹配可接续的故事（优先匹配别人的，没有才匹配自己的）。
func (s *Store) MatchStory(ctx context.Context, req *MatchRequest) (*StoryDetail, error) {
	// 第一轮：优先匹配不含自己的故事
	detail, err := s.matchWithPriority(ctx, req, true)
	if err == nil {
		return detail, nil
	}

	if !errors.Is(err, ErrNoAvailableStory) {
		return nil, err
	}
	if !req.AllowSelf {
		return nil, ErrNoAvailableStory
	}
	// 单人验收允许没有其他故事时接自己的故事。
	detail, err = s.matchWithPriority(ctx, req, false)
	if err == nil {
		return detail, nil
	}

	return nil, err
}

// matchWithPriority 按优先级匹配故事。
// excludeSelf=true: 只返回不含playerID的故事
// excludeSelf=false: 返回任意故事（包含自己的）
func (s *Store) matchWithPriority(ctx context.Context, req *MatchRequest, excludeSelf bool) (*StoryDetail, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, game_id, theme_id, theme_title, status, version, segment_count, participants, created_at, updated_at
		FROM stories
		WHERE theme_id = ? AND status = ? AND (? <= 0 OR segment_count < ?)
		AND (locked_by IS NULL OR lock_expire_at < ?)
		ORDER BY RANDOM()`,
		req.ThemeID, StatusOpen, req.MaxSegments, req.MaxSegments, time.Now().Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var candidates []Story
	for rows.Next() {
		var st Story
		var participantsJSON string
		var createdAt, updatedAt int64
		if err := rows.Scan(&st.ID, &st.GameID, &st.ThemeID, &st.ThemeTitle, &st.Status, &st.Version, &st.SegmentCount,
			&participantsJSON, &createdAt, &updatedAt); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(participantsJSON), &st.Participants); err != nil {
			return nil, fmt.Errorf("decode story participants: %w", err)
		}
		st.CreatedAt = time.Unix(createdAt, 0)
		st.UpdatedAt = time.Unix(updatedAt, 0)
		candidates = append(candidates, st)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}

	// 根据优先级筛选
	for _, st := range candidates {
		if excludeSelf {
			// 检查是否已参与
			alreadyIn := false
			for _, p := range st.Participants {
				if p == req.PlayerID {
					alreadyIn = true
					break
				}
			}
			if alreadyIn {
				continue // 跳过包含自己的故事
			}
		}

		// 找到符合条件的第一个故事
		detail, err := s.GetStoryDetail(ctx, st.ID)
		if err != nil {
			return nil, fmt.Errorf("get matched story: %w", err)
		}
		return detail, nil
	}

	return nil, ErrNoAvailableStory
}

// ClaimStory 占用故事（防止并发冲突）。
func (s *Store) ClaimStory(ctx context.Context, storyID, playerID string, expectedVersion int) error {
	now := time.Now()
	expireAt := now.Add(defaultLockDuration)

	result, err := s.db.ExecContext(ctx, `
		UPDATE stories
		SET locked_by = ?, locked_at = ?, lock_expire_at = ?, updated_at = ?
		WHERE id = ? AND status = ? AND version = ? AND (locked_by IS NULL OR lock_expire_at < ?)`,
		playerID, now.Unix(), expireAt.Unix(), now.Unix(), storyID, StatusOpen, expectedVersion, now.Unix())
	if err != nil {
		return err
	}

	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return ErrStoryLocked
	}
	return nil
}

// ReleaseStory 释放占用。
func (s *Store) ReleaseStory(ctx context.Context, storyID, playerID string) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE stories SET locked_by = NULL, locked_at = NULL, lock_expire_at = NULL, updated_at = ?
		WHERE id = ? AND locked_by = ?`, time.Now().Unix(), storyID, playerID)
	return err
}

// AppendSegment 追加片段（带版本检查）。
func (s *Store) AppendSegment(ctx context.Context, req *AppendRequest) (*StoryDetail, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	var existingStory string
	err = tx.QueryRowContext(ctx, `SELECT story_id FROM story_segments WHERE clip_id = ?`, req.ClipID).Scan(&existingStory)
	if err == nil {
		if existingStory != req.StoryID {
			return nil, fmt.Errorf("clip belongs to a different story")
		}
		if err := tx.Rollback(); err != nil {
			return nil, err
		}
		return s.GetStoryDetail(ctx, req.StoryID)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	var st Story
	var participantsJSON string
	var lockedBy sql.NullString
	var lockExpiry sql.NullInt64
	err = tx.QueryRowContext(ctx, `SELECT id, version, segment_count, participants, locked_by, lock_expire_at FROM stories WHERE id = ?`, req.StoryID).Scan(
		&st.ID, &st.Version, &st.SegmentCount, &participantsJSON, &lockedBy, &lockExpiry)
	if err == sql.ErrNoRows {
		return nil, ErrStoryNotFound
	}
	if err != nil {
		return nil, err
	}

	if err := json.Unmarshal([]byte(participantsJSON), &st.Participants); err != nil {
		return nil, fmt.Errorf("decode story participants: %w", err)
	}

	if !lockedBy.Valid || lockedBy.String != req.PlayerID || !lockExpiry.Valid || lockExpiry.Int64 <= time.Now().Unix() {
		return nil, ErrStoryLocked
	}
	if req.ExpectVersion <= 0 || st.Version != req.ExpectVersion {
		return nil, ErrVersionMismatch
	}

	alreadyIn := false
	for _, p := range st.Participants {
		if p == req.PlayerID {
			if !req.AllowSelf {
				return nil, ErrAlreadyParticipated
			}
			alreadyIn = true
			break
		}
	}

	newVersion := st.Version + 1
	newSegmentCount := st.SegmentCount + 1
	newParticipants := st.Participants
	if !alreadyIn {
		newParticipants = append(newParticipants, req.PlayerID)
	}
	newParticipantsJSON, _ := json.Marshal(newParticipants)

	result, err := tx.ExecContext(ctx, `UPDATE stories SET version = ?, segment_count = ?, participants = ?, updated_at = ?, locked_by = NULL, locked_at = NULL, lock_expire_at = NULL
		WHERE id = ? AND version = ?`, newVersion, newSegmentCount, string(newParticipantsJSON), time.Now().Unix(), req.StoryID, st.Version)
	if err != nil {
		return nil, fmt.Errorf("update story: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return nil, err
	}
	if affected != 1 {
		return nil, ErrVersionMismatch
	}

	segmentID := uuid.New().String()
	now := time.Now()
	_, err = tx.ExecContext(ctx, `INSERT INTO story_segments (id, story_id, position, author_id, author_name, clip_id, text, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, segmentID, req.StoryID, newSegmentCount, req.PlayerID, req.PlayerName, req.ClipID, req.Text, now.Unix())
	if err != nil {
		return nil, fmt.Errorf("insert segment: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}

	// 通知故事中的其他参与者
	s.notifyParticipants(ctx, req.StoryID, req.PlayerID, req.PlayerName, st.Participants)

	return s.GetStoryDetail(ctx, req.StoryID)
}

// GetStoryDetail 获取故事详情。
func (s *Store) GetStoryDetail(ctx context.Context, storyID string) (*StoryDetail, error) {
	var st Story
	var participantsJSON string
	var createdAt, updatedAt int64
	err := s.db.QueryRowContext(ctx, `SELECT id, game_id, theme_id, theme_title, status, version, segment_count, participants, created_at, updated_at
		FROM stories WHERE id = ?`, storyID).Scan(&st.ID, &st.GameID, &st.ThemeID, &st.ThemeTitle, &st.Status, &st.Version, &st.SegmentCount,
		&participantsJSON, &createdAt, &updatedAt)
	if err == sql.ErrNoRows {
		return nil, ErrStoryNotFound
	}
	if err != nil {
		return nil, err
	}

	json.Unmarshal([]byte(participantsJSON), &st.Participants)
	st.CreatedAt = time.Unix(createdAt, 0)
	st.UpdatedAt = time.Unix(updatedAt, 0)

	rows, err := s.db.QueryContext(ctx, `SELECT id, story_id, position, author_id, author_name, clip_id, text, created_at
		FROM story_segments WHERE story_id = ? ORDER BY position ASC`, storyID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var segments []Segment
	for rows.Next() {
		var seg Segment
		var createdAt int64
		if err := rows.Scan(&seg.ID, &seg.StoryID, &seg.Position, &seg.AuthorID, &seg.AuthorName, &seg.ClipID, &seg.Text, &createdAt); err != nil {
			return nil, err
		}
		seg.CreatedAt = time.Unix(createdAt, 0)
		segments = append(segments, seg)
	}

	theme, _ := s.GetTheme(ctx, st.ThemeID)
	return &StoryDetail{Story: st, Segments: segments, Theme: theme}, nil
}

// GetTheme 获取主题。
func (s *Store) GetTheme(ctx context.Context, themeID string) (*Theme, error) {
	var th Theme
	var tagsJSON string
	err := s.db.QueryRowContext(ctx, `SELECT id, game_id, title, background, opening_text, opening_clip, tags, is_active
		FROM story_themes WHERE id = ?`, themeID).Scan(&th.ID, &th.GameID, &th.Title, &th.Background, &th.OpeningText, &th.OpeningClip, &tagsJSON, &th.IsActive)
	if err == sql.ErrNoRows {
		return nil, errors.New("theme not found")
	}
	if err != nil {
		return nil, err
	}
	json.Unmarshal([]byte(tagsJSON), &th.Tags)
	return &th, nil
}

// CreateTheme 创建主题。
func (s *Store) CreateTheme(ctx context.Context, theme *Theme) error {
	tagsJSON, _ := json.Marshal(theme.Tags)
	_, err := s.db.ExecContext(ctx, `INSERT INTO story_themes (id, game_id, title, background, opening_text, opening_clip, tags, is_active, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`, theme.ID, theme.GameID, theme.Title, theme.Background, theme.OpeningText, theme.OpeningClip,
		string(tagsJSON), 1, time.Now().Unix())
	return err
}

// PutTheme records the fixed opening provided by the game.
func (s *Store) PutTheme(ctx context.Context, theme *Theme) error {
	tags, err := json.Marshal(theme.Tags)
	if err != nil {
		return fmt.Errorf("encode theme tags: %w", err)
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO story_themes (id, game_id, title, background, opening_text, opening_clip, tags, is_active, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, 1, ?)
		ON CONFLICT(id) DO UPDATE SET game_id = excluded.game_id, title = excluded.title,
		background = excluded.background, opening_text = excluded.opening_text, tags = excluded.tags`,
		theme.ID, theme.GameID, theme.Title, theme.Background, theme.OpeningText, theme.OpeningClip, string(tags), time.Now().Unix())
	return err
}

// ListThemes 列出激活的主题。
func (s *Store) ListThemes(ctx context.Context, gameID string) ([]*Theme, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, game_id, title, background, opening_text, opening_clip, tags, is_active
		FROM story_themes WHERE game_id = ? AND is_active = 1 ORDER BY title ASC`, gameID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var themes []*Theme
	for rows.Next() {
		var th Theme
		var tagsJSON string
		if err := rows.Scan(&th.ID, &th.GameID, &th.Title, &th.Background, &th.OpeningText, &th.OpeningClip, &tagsJSON, &th.IsActive); err != nil {
			return nil, err
		}
		json.Unmarshal([]byte(tagsJSON), &th.Tags)
		themes = append(themes, &th)
	}
	return themes, nil
}

// CreateNotification 创建通知。
func (s *Store) CreateNotification(ctx context.Context, n *Notification) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO notifications (id, player_id, type, story_id, trigger_by, trigger_name, message, read, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		n.ID, n.PlayerID, n.Type, n.StoryID, n.TriggerBy, n.TriggerName, n.Message, 0, n.CreatedAt.Unix())
	return err
}

// GetNotifications 获取玩家的通知列表。
func (s *Store) GetNotifications(ctx context.Context, playerID string, unreadOnly bool) ([]*Notification, error) {
	query := `SELECT id, player_id, type, story_id, trigger_by, trigger_name, message, read, created_at
		FROM notifications WHERE player_id = ?`
	if unreadOnly {
		query += " AND read = 0"
	}
	query += " ORDER BY created_at DESC LIMIT 50"

	rows, err := s.db.QueryContext(ctx, query, playerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var notifications []*Notification
	for rows.Next() {
		var n Notification
		var readInt int
		var createdAt int64
		if err := rows.Scan(&n.ID, &n.PlayerID, &n.Type, &n.StoryID, &n.TriggerBy, &n.TriggerName, &n.Message, &readInt, &createdAt); err != nil {
			return nil, err
		}
		n.Read = readInt == 1
		n.CreatedAt = time.Unix(createdAt, 0)
		notifications = append(notifications, &n)
	}

	return notifications, nil
}

// MarkNotificationRead 标记通知为已读。
func (s *Store) MarkNotificationRead(ctx context.Context, notificationID string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE notifications SET read = 1 WHERE id = ?`, notificationID)
	return err
}

// MarkAllNotificationsRead 标记玩家的所有通知为已读。
func (s *Store) MarkAllNotificationsRead(ctx context.Context, playerID string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE notifications SET read = 1 WHERE player_id = ? AND read = 0`, playerID)
	return err
}

// notifyParticipants 通知故事中的其他参与者。
func (s *Store) notifyParticipants(ctx context.Context, storyID, triggerBy, triggerName string, participants []string) {
	for _, participantID := range participants {
		if participantID == triggerBy {
			continue
		}

		notification := &Notification{
			ID:          uuid.New().String(),
			PlayerID:    participantID,
			Type:        "story_continued",
			StoryID:     storyID,
			TriggerBy:   triggerBy,
			TriggerName: triggerName,
			Message:     fmt.Sprintf("%s 接了你参与的故事", triggerName),
			CreatedAt:   time.Now(),
		}

		if err := s.CreateNotification(ctx, notification); err != nil {
			// 记录错误但不影响主流程
			fmt.Printf("Failed to create notification: %v\n", err)
		}
	}
}
