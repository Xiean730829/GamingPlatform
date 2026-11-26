// Package pool 实现一楼的游戏内原声池：发布、检索、授权取用与撤回。
//
// 数据归属：音频字节放私有存储（本阶段本地目录，正式阶段私有对象存储），
// 索引、授权、撤回状态和本局已用记录放 SQLite。索引只在音频可读后才变为可查。
package pool

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// 素材状态。pending 表示已受理但音频尚未可读，不参与检索。
const (
	StatusPending   = "pending"
	StatusAvailable = "available"
	StatusRevoked   = "revoked"
)

// 可见范围。首版用 test_pool 与显式好友名单表达，好友关系本身在 P1 落地。
const (
	AudienceTestPool = "test_pool"
	AudienceFriends  = "friends"
	AudienceOwner    = "owner"
)

// 素材在故事中的位置，由房型声明。
const (
	PositionOpening = "opening"
	PositionMiddle  = "middle"
	PositionEnding  = "ending"
)

// 素材类型与规则版本的默认值；具体取值由房型声明。
const (
	KindLine           = "line"
	DefaultGameVersion = "v1"
)

// 授权句柄状态。
const (
	GrantIssued  = "issued"
	GrantRevoked = "revoked"
	GrantExpired = "expired"
)

// 池的显式错误，接入层据此给出可操作提示。
var (
	ErrNotFound        = errors.New("没有这段原声")
	ErrNotAvailable    = errors.New("这段原声还不可用")
	ErrNotAuthorized   = errors.New("没有权限使用这段原声")
	ErrExpired         = errors.New("这段原声已过期")
	ErrInvalidRequest  = errors.New("请求参数不完整")
	ErrAudioUnreadable = errors.New("音频文件不可读")
)

// Audience 表示原声的可见范围。
type Audience struct {
	Scope     string   `json:"scope"`
	PlayerIDs []string `json:"player_ids,omitempty"`
}

// allows 判断某个玩家能否作为接收者使用这段原声。
func (a Audience) allows(playerID string) bool {
	switch a.Scope {
	case AudienceTestPool:
		return true
	case AudienceFriends:
		return slices.Contains(a.PlayerIDs, playerID)
	default:
		return false
	}
}

// Clip 是一楼的复用条目，携带音频对象引用与复用条件。
type Clip struct {
	ClipID        string    `json:"clip_id"`
	GameID        string    `json:"game_id"`
	GameVersion   string    `json:"game_version"`
	Kind          string    `json:"kind"`
	Position      string    `json:"position"`
	Topic         string    `json:"topic"`
	Tags          []string  `json:"tags,omitempty"`
	OwnerID       string    `json:"owner_id"`
	OwnerName     string    `json:"owner_name"`
	SourceMatchID string    `json:"source_match_id"`
	SourceSeatID  string    `json:"source_seat_id"`
	SourceTurnID  string    `json:"source_turn_id"`
	Audience      Audience  `json:"audience"`
	Status        string    `json:"status"`
	ObjectRef     string    `json:"object_ref"`
	Format        string    `json:"format"`
	DurationMS    int       `json:"duration_ms"`
	SizeBytes     int64     `json:"size_bytes"`
	Sha256        string    `json:"sha256"`
	RequestID     string    `json:"request_id"`
	CreatedAt     time.Time `json:"created_at"`
	ExpiresAt     time.Time `json:"expires_at,omitzero"`
}

// expired 判断原声是否已过有效期。
func (c Clip) expired(now time.Time) bool {
	return !c.ExpiresAt.IsZero() && !now.Before(c.ExpiresAt)
}

// Candidate 是检索返回的候选项，不包含私有对象引用。
// 只有通过取用复核后才会拿到可播放的引用。
type Candidate struct {
	ClipID      string    `json:"clip_id"`
	OwnerID     string    `json:"owner_id"`
	OwnerName   string    `json:"owner_name"`
	Kind        string    `json:"kind"`
	Position    string    `json:"position"`
	Topic       string    `json:"topic"`
	Tags        []string  `json:"tags,omitempty"`
	DurationMS  int       `json:"duration_ms"`
	SourceMatch string    `json:"source_match_id"`
	SourceTurn  string    `json:"source_turn_id"`
	GameVersion string    `json:"game_version"`
	PublishedAt time.Time `json:"created_at"`
	Notice      string    `json:"notice"`
}

// Grant 是一次授权取用的结果。ExpiresAt 之后不再允许播放。
type Grant struct {
	GrantID     string    `json:"grant_id"`
	RequestID   string    `json:"request_id,omitempty"`
	ClipID      string    `json:"clip_id"`
	MatchID     string    `json:"match_id"`
	RecipientID string    `json:"recipient_id"`
	TurnID      string    `json:"turn_id"`
	ObjectRef   string    `json:"object_ref"`
	Format      string    `json:"format"`
	DurationMS  int       `json:"duration_ms"`
	SourceMatch string    `json:"source_match_id"`
	SourceTurn  string    `json:"source_turn_id"`
	OwnerName   string    `json:"owner_name"`
	Notice      string    `json:"notice"`
	ExpiresAt   time.Time `json:"expires_at"`
}

// PublishRequest 由游戏服务发起。AudioPath 是服务端本地可读文件，
// 正式阶段替换为私有对象存储的暂存引用。
type PublishRequest struct {
	RequestID     string    `json:"request_id"`
	GameID        string    `json:"game_id"`
	GameVersion   string    `json:"game_version"`
	Kind          string    `json:"kind"`
	Position      string    `json:"position"`
	Topic         string    `json:"topic"`
	Tags          []string  `json:"tags,omitempty"`
	OwnerID       string    `json:"owner_id"`
	OwnerName     string    `json:"owner_name"`
	SourceMatchID string    `json:"source_match_id"`
	SourceSeatID  string    `json:"source_seat_id"`
	SourceTurnID  string    `json:"source_turn_id"`
	Audience      Audience  `json:"audience"`
	AudioPath     string    `json:"audio_path"`
	Format        string    `json:"format"`
	DurationMS    int       `json:"duration_ms"`
	ExpiresAt     time.Time `json:"expires_at,omitzero"`
}

// normalize 补齐默认值并校验必备字段。
func (r *PublishRequest) normalize() error {
	r.RequestID = strings.TrimSpace(r.RequestID)
	r.GameID = strings.TrimSpace(r.GameID)
	r.Topic = strings.TrimSpace(r.Topic)
	r.OwnerID = strings.TrimSpace(r.OwnerID)
	r.AudioPath = strings.TrimSpace(r.AudioPath)
	if r.RequestID == "" || r.GameID == "" || r.OwnerID == "" || r.AudioPath == "" {
		return fmt.Errorf("%w: request_id、game_id、owner_id、audio_path 必填", ErrInvalidRequest)
	}
	if r.Audience.Scope == "" {
		r.Audience.Scope = AudienceTestPool
	}
	if r.GameVersion == "" {
		r.GameVersion = DefaultGameVersion
	}
	if r.Kind == "" {
		r.Kind = KindLine
	}
	return nil
}

// SearchRequest 检索当前局可用的候选。Recipient 是接下来的接收者，
// 用于按可见范围过滤；MatchID 用于排除本局来源和本局已用。
type SearchRequest struct {
	GameID      string   `json:"game_id"`
	GameVersion string   `json:"game_version"`
	Kind        string   `json:"kind"`
	Position    string   `json:"position"`
	Topic       string   `json:"topic"`
	Tags        []string `json:"tags,omitempty"`
	MatchID     string   `json:"match_id"`
	RecipientID string   `json:"recipient_id"`
	Limit       int      `json:"limit,omitempty"`
	Pick        bool     `json:"pick,omitempty"`
}

// ResolveRequest 取用一条候选，交给目标场次的接收者播放。
type ResolveRequest struct {
	RequestID   string `json:"request_id"`
	ClipID      string `json:"clip_id"`
	MatchID     string `json:"match_id"`
	RecipientID string `json:"recipient_id"`
	TurnID      string `json:"turn_id"`
	TTLSeconds  int    `json:"ttl_seconds,omitempty"`
}
