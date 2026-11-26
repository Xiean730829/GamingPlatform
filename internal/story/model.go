package story

import "time"

// Story 表示一条逐层叠加的异步故事链。
// 同一个固定开头下可以有多条独立发展的故事。
type Story struct {
	ID           string    `json:"id"`             // 故事唯一标识
	GameID       string    `json:"game_id"`        // 所属游戏（如 story-relay）
	ThemeID      string    `json:"theme_id"`       // 主题/固定开头标识（如 forest-adventure）
	ThemeTitle   string    `json:"theme_title"`    // 主题标题（如 "森林冒险"）
	Status       string    `json:"status"`         // open | locked | closed
	Version      int       `json:"version"`        // 乐观锁版本号
	SegmentCount int       `json:"segment_count"`  // 当前片段数
	Participants []string  `json:"participants"`   // 参与者ID列表（用于排除）
	LockedBy     string    `json:"locked_by"`      // 当前占用者ID（空表示未占用）
	LockedAt     time.Time `json:"locked_at"`      // 占用时间
	LockExpireAt time.Time `json:"lock_expire_at"` // 占用过期时间
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
}

// Segment 表示故事的一个片段（一层）。
// 片段按 Position 严格顺序排列，不可跳号或插入。
type Segment struct {
	ID         string    `json:"id"`          // 片段ID
	StoryID    string    `json:"story_id"`    // 所属故事
	Position   int       `json:"position"`    // 位置序号（1, 2, 3...）
	AuthorID   string    `json:"author_id"`   // 作者ID（稳定玩家身份）
	AuthorName string    `json:"author_name"` // 作者名称
	ClipID     string    `json:"clip_id"`     // 关联的原声池clip_id
	Text       string    `json:"text"`        // 转写文本
	CreatedAt  time.Time `json:"created_at"`
}

// Theme 表示固定的故事主题和开头。
type Theme struct {
	ID          string   `json:"id"`           // 主题ID
	GameID      string   `json:"game_id"`      // 所属游戏
	Title       string   `json:"title"`        // 标题
	Background  string   `json:"background"`   // 背景介绍（Buddy播报用）
	OpeningText string   `json:"opening_text"` // 固定开头文本（可选）
	OpeningClip string   `json:"opening_clip"` // 固定开头录音ID（可选）
	Tags        []string `json:"tags"`         // 标签
	IsActive    bool     `json:"is_active"`    // 是否启用
}

// Notification 表示一个通知（如：别人接了你的故事）。
type Notification struct {
	ID          string    `json:"id"`
	PlayerID    string    `json:"player_id"`    // 接收通知的玩家
	Type        string    `json:"type"`         // "story_continued"
	StoryID     string    `json:"story_id"`     // 相关故事
	TriggerBy   string    `json:"trigger_by"`   // 触发者ID
	TriggerName string    `json:"trigger_name"` // 触发者名称
	Message     string    `json:"message"`      // 通知内容
	Read        bool      `json:"read"`         // 是否已读
	CreatedAt   time.Time `json:"created_at"`
}

// MatchRequest 匹配可接续故事的请求。
type MatchRequest struct {
	GameID      string   `json:"game_id"`      // 游戏ID
	ThemeID     string   `json:"theme_id"`     // 主题ID
	PlayerID    string   `json:"player_id"`    // 玩家ID（用于排除自己参与的故事）
	MaxSegments int      `json:"max_segments"` // 最大片段数限制（如9棒）
	Tags        []string `json:"tags"`         // 可选标签筛选
	AllowSelf   bool     `json:"allow_self"`   // 单人验收
}

// AppendRequest 追加片段的请求。
type AppendRequest struct {
	StoryID       string `json:"story_id"`       // 故事ID
	PlayerID      string `json:"player_id"`      // 玩家ID
	PlayerName    string `json:"player_name"`    // 玩家名称
	ClipID        string `json:"clip_id"`        // 原声池clip_id
	Text          string `json:"text"`           // 转写文本
	ExpectVersion int    `json:"expect_version"` // 期望版本（乐观锁）
	AllowSelf     bool   `json:"allow_self"`     // 单人验收
}

// StoryDetail 故事详情（含所有片段）。
type StoryDetail struct {
	Story    Story     `json:"story"`
	Segments []Segment `json:"segments"` // 按position升序
	Theme    *Theme    `json:"theme"`    // 主题信息
}
