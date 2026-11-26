package pool

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/Xiean730829/GamingPlatform/internal/media"
)

// 检索与授权的默认口径。
const (
	defaultSearchLimit = 5
	maxSearchLimit     = 20
	defaultGrantTTL    = 5 * time.Minute
	maxGrantTTL        = 15 * time.Minute
)

// Pool 是原声池的业务入口，数据落在索引库与私有音频目录。
type Pool struct {
	store *Store
	media *media.Store
	now   func() time.Time
}

// New 组装原声池。
func New(store *Store, mediaStore *media.Store) *Pool {
	return &Pool{store: store, media: mediaStore, now: time.Now}
}

// Publish 先受理索引再把音频复制进私有存储。只有副本可读且头部匹配声明格式，
// 条目才会变成可查；存储失败时条目保持 pending，调用方可用同一个 request_id 重试。
func (p *Pool) Publish(ctx context.Context, req PublishRequest) (Clip, bool, error) {
	if err := req.normalize(); err != nil {
		return Clip{}, false, err
	}
	clip := Clip{
		ClipID:        newID("clip_"),
		GameID:        req.GameID,
		GameVersion:   req.GameVersion,
		Kind:          req.Kind,
		Position:      req.Position,
		Topic:         req.Topic,
		Tags:          req.Tags,
		OwnerID:       req.OwnerID,
		OwnerName:     req.OwnerName,
		SourceMatchID: req.SourceMatchID,
		SourceSeatID:  req.SourceSeatID,
		SourceTurnID:  req.SourceTurnID,
		Audience:      req.Audience,
		Status:        StatusPending,
		Format:        req.Format,
		DurationMS:    req.DurationMS,
		RequestID:     req.RequestID,
		CreatedAt:     p.now(),
		ExpiresAt:     req.ExpiresAt,
	}
	clip, existed, err := p.store.insert(ctx, clip)
	if err != nil {
		return Clip{}, false, err
	}
	if clip.Status == StatusAvailable {
		return clip, existed, nil
	}
	if clip.Status == StatusRevoked {
		return clip, existed, ErrNotAvailable
	}
	format := clip.Format
	if format == "" {
		format = reqFormat(req)
	}
	ref := clip.ClipID + formatExt(format)
	size, sha, err := p.media.Put(ref, req.AudioPath)
	if err != nil {
		return clip, existed, err
	}
	if _, err := p.media.Probe(ref, format); err != nil {
		return clip, existed, err
	}
	duration := clip.DurationMS
	if duration == 0 {
		duration = estimateDurationMS(size, format)
	}
	if err := p.store.markAvailable(ctx, clip.ClipID, ref, format, size, sha, duration); err != nil {
		return clip, existed, err
	}
	clip.Status, clip.ObjectRef, clip.Format = StatusAvailable, ref, format
	clip.SizeBytes, clip.Sha256, clip.DurationMS = size, sha, duration
	return clip, existed, nil
}

// reqFormat 在请求未显式声明时按扩展名推断。
func reqFormat(req PublishRequest) string {
	switch strings.ToLower(filepath.Ext(req.AudioPath)) {
	case ".wav":
		return media.FormatWAV
	case ".opus", ".ogg":
		return media.FormatOpus
	default:
		return media.FormatPCM
	}
}

func formatExt(format string) string {
	switch format {
	case media.FormatWAV:
		return ".wav"
	case media.FormatOpus:
		return ".opus"
	default:
		return ".pcm"
	}
}

// estimateDurationMS 按 16kHz 单声道 16 位口径估算时长，仅用于未声明的样本。
func estimateDurationMS(size int64, format string) int {
	if format == media.FormatWAV {
		size -= 44
	}
	if size <= 0 {
		return 0
	}
	return int(size*1000) / (16000 * 2)
}

// Search 返回当前局可用的候选。过滤顺序与评审口径一致：可用状态、游戏与版本、
// 房型条件、可见范围、有效期、排除本局来源与本人、排除本局已用。
func (p *Pool) Search(ctx context.Context, req SearchRequest) ([]Candidate, error) {
	if strings.TrimSpace(req.GameID) == "" || strings.TrimSpace(req.RecipientID) == "" {
		return nil, fmt.Errorf("%w: game_id、recipient_id 必填", ErrInvalidRequest)
	}
	clips, err := p.store.candidates(ctx, req.GameID, req.Kind)
	if err != nil {
		return nil, err
	}
	now := p.now()
	matched := make([]Candidate, 0, len(clips))
	for _, clip := range clips {
		if !p.usable(ctx, clip, req, now) {
			continue
		}
		matched = append(matched, Candidate{
			ClipID:      clip.ClipID,
			OwnerID:     clip.OwnerID,
			OwnerName:   clip.OwnerName,
			Kind:        clip.Kind,
			Position:    clip.Position,
			Topic:       clip.Topic,
			Tags:        clip.Tags,
			DurationMS:  clip.DurationMS,
			SourceMatch: clip.SourceMatchID,
			SourceTurn:  clip.SourceTurnID,
			GameVersion: clip.GameVersion,
			PublishedAt: clip.CreatedAt,
			Notice:      noticeFor(clip),
		})
	}
	rand.Shuffle(len(matched), func(i, j int) { matched[i], matched[j] = matched[j], matched[i] })
	limit := req.Limit
	if limit <= 0 {
		limit = defaultSearchLimit
	}
	limit = min(limit, maxSearchLimit)
	if req.Pick {
		limit = 1
	}
	if len(matched) > limit {
		matched = matched[:limit]
	}
	return matched, nil
}

// usable 判断一条素材能否进入本次候选。
func (p *Pool) usable(ctx context.Context, clip Clip, req SearchRequest, now time.Time) bool {
	if clip.expired(now) || clip.OwnerID == req.RecipientID {
		return false
	}
	if req.GameVersion != "" && clip.GameVersion != req.GameVersion {
		return false
	}
	if req.Topic != "" && !strings.EqualFold(clip.Topic, req.Topic) {
		return false
	}
	if req.Position != "" && clip.Position != req.Position {
		return false
	}
	if !containsAll(clip.Tags, req.Tags) {
		return false
	}
	if !clip.Audience.allows(req.RecipientID) {
		return false
	}
	if clip.SourceMatchID != "" && clip.SourceMatchID == req.MatchID {
		return false
	}
	if req.MatchID != "" {
		used, err := p.store.usedInMatch(ctx, clip.ClipID, req.MatchID)
		if err != nil || used {
			return false
		}
	}
	return true
}

func containsAll(have, want []string) bool {
	for _, tag := range want {
		if !slices.Contains(have, tag) {
			return false
		}
	}
	return true
}

func noticeFor(clip Clip) string {
	name := clip.OwnerName
	if name == "" {
		name = "以前的小伙伴"
	}
	return fmt.Sprintf("这是%s以前留下的声音。", name)
}

// Resolve 复核一条素材并对目标场次的接收者签发短时播放凭据。
// 同一个 request_id 重试返回原凭据，不会重复占用本局位置。
func (p *Pool) Resolve(ctx context.Context, req ResolveRequest) (Grant, error) {
	req.RequestID = strings.TrimSpace(req.RequestID)
	req.ClipID = strings.TrimSpace(req.ClipID)
	if req.RequestID == "" || req.ClipID == "" || req.MatchID == "" || req.RecipientID == "" {
		return Grant{}, fmt.Errorf("%w: request_id、clip_id、match_id、recipient_id 必填", ErrInvalidRequest)
	}
	if existing, err := p.store.grantByRequestID(ctx, req.RequestID); err == nil {
		return existing, nil
	} else if !errors.Is(err, ErrNotFound) {
		return Grant{}, err
	}
	clip, err := p.store.ByID(ctx, req.ClipID)
	if err != nil {
		return Grant{}, err
	}
	now := p.now()
	switch {
	case clip.Status != StatusAvailable:
		return Grant{}, ErrNotAvailable
	case clip.expired(now):
		return Grant{}, ErrExpired
	case !clip.Audience.allows(req.RecipientID):
		return Grant{}, ErrNotAuthorized
	case clip.OwnerID == req.RecipientID:
		return Grant{}, fmt.Errorf("%w: 不能把本人原声当作伙伴", ErrNotAuthorized)
	case clip.SourceMatchID != "" && clip.SourceMatchID == req.MatchID:
		return Grant{}, fmt.Errorf("%w: 本局原声走实时交付，不进复用", ErrNotAuthorized)
	}
	used, err := p.store.usedInMatch(ctx, clip.ClipID, req.MatchID)
	if err != nil {
		return Grant{}, err
	}
	if used {
		return Grant{}, fmt.Errorf("%w: 这段原声已经在本局用过", ErrNotAuthorized)
	}
	ttl := time.Duration(req.TTLSeconds) * time.Second
	if ttl <= 0 {
		ttl = defaultGrantTTL
	}
	ttl = min(ttl, maxGrantTTL)
	grant := Grant{
		GrantID:     newID("play_"),
		RequestID:   req.RequestID,
		ClipID:      clip.ClipID,
		MatchID:     req.MatchID,
		RecipientID: req.RecipientID,
		TurnID:      req.TurnID,
		ObjectRef:   clip.ObjectRef,
		Format:      clip.Format,
		DurationMS:  clip.DurationMS,
		SourceMatch: clip.SourceMatchID,
		SourceTurn:  clip.SourceTurnID,
		OwnerName:   clip.OwnerName,
		Notice:      noticeFor(clip),
		ExpiresAt:   now.Add(ttl),
	}
	grant, _, err = p.store.insertGrant(ctx, grant)
	if err != nil {
		return Grant{}, err
	}
	if err := p.store.markUsed(ctx, clip.ClipID, req.MatchID, now); err != nil {
		return Grant{}, err
	}
	return grant, nil
}

// Revoke 撤回素材：后续检索与取用都拿到明确拒绝，已签发的授权作废。
func (p *Pool) Revoke(ctx context.Context, clipID string) (Clip, error) {
	if strings.TrimSpace(clipID) == "" {
		return Clip{}, fmt.Errorf("%w: clip_id 必填", ErrInvalidRequest)
	}
	if err := p.store.revoke(ctx, clipID); err != nil {
		return Clip{}, err
	}
	if err := p.store.revokeGrants(ctx, clipID); err != nil {
		return Clip{}, err
	}
	return p.store.ByID(ctx, clipID)
}

// Object 是一次播放复核通过后可读取的音频对象。
type Object struct {
	Ref        string
	Format     string
	DurationMS int
}

// Audio 在播放前复核授权与素材状态，返回可读取的对象引用。
func (p *Pool) Audio(ctx context.Context, grantID string) (Object, error) {
	grant, err := p.store.grantByID(ctx, grantID)
	if err != nil {
		return Object{}, err
	}
	if !p.now().Before(grant.ExpiresAt) {
		return Object{}, ErrExpired
	}
	clip, err := p.store.ByID(ctx, grant.ClipID)
	if err != nil {
		return Object{}, err
	}
	if clip.Status != StatusAvailable {
		return Object{}, ErrNotAvailable
	}
	return Object{Ref: clip.ObjectRef, Format: clip.Format, DurationMS: clip.DurationMS}, nil
}

// Get 读取条目，供接入层诊断使用。
func (p *Pool) Get(ctx context.Context, clipID string) (Clip, error) {
	return p.store.ByID(ctx, clipID)
}
