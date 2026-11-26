package pool_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Xiean730829/GamingPlatform/internal/media"
	"github.com/Xiean730829/GamingPlatform/internal/pool"
)

const gameID = "story-relay"

type fixture struct {
	pool  *pool.Pool
	media *media.Store
	dsn   string
	dir   string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	dir := t.TempDir()
	mediaStore, err := media.Open(filepath.Join(dir, "objects"))
	if err != nil {
		t.Fatalf("准备私有音频目录: %v", err)
	}
	dsn := filepath.Join(dir, "index.db")
	store, err := pool.Open(context.Background(), dsn)
	if err != nil {
		t.Fatalf("打开索引库: %v", err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("关闭索引库: %v", err)
		}
	})
	return &fixture{pool: pool.New(store, mediaStore), media: mediaStore, dsn: dsn, dir: dir}
}

// sample 写一段合法的 WAV 样本并返回路径。
func (f *fixture) sample(t *testing.T, name string, pcmBytes int) string {
	t.Helper()
	path := filepath.Join(f.dir, name+".wav")
	raw := append(media.WAVHeader(pcmBytes), make([]byte, pcmBytes)...)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatalf("写入样本 %s: %v", name, err)
	}
	return path
}

func (f *fixture) publish(t *testing.T, req pool.PublishRequest) pool.Clip {
	t.Helper()
	clip, _, err := f.pool.Publish(context.Background(), req)
	if err != nil {
		t.Fatalf("发布原声 %s: %v", req.RequestID, err)
	}
	if clip.Status != pool.StatusAvailable {
		t.Fatalf("发布后状态 = %s, 期望 available", clip.Status)
	}
	return clip
}

// story 组装一条故事接龙素材。
func (f *fixture) story(t *testing.T, reqID, owner, topic, position string, tags []string) pool.Clip {
	t.Helper()
	return f.publish(t, pool.PublishRequest{
		RequestID: reqID + "-pub", GameID: gameID, Kind: pool.KindLine,
		Position: position, Topic: topic, Tags: tags,
		OwnerID: owner, OwnerName: owner,
		SourceMatchID: "match-" + owner, SourceTurnID: "turn-1",
		Audience:  pool.Audience{Scope: pool.AudienceTestPool},
		AudioPath: f.sample(t, reqID, 3200),
	})
}

func TestPublishAvailableAndSurvivesRestart(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	clip := f.story(t, "a1", "kid-a", "森林冒险", pool.PositionMiddle, []string{"回答树洞"})
	if clip.DurationMS != 100 {
		t.Fatalf("时长 = %d ms, 期望 100", clip.DurationMS)
	}
	if clip.Sha256 == "" || clip.SizeBytes == 0 {
		t.Fatalf("音频摘要或大小缺失: %+v", clip)
	}

	store, err := pool.Open(ctx, f.dsn)
	if err != nil {
		t.Fatalf("重开索引库: %v", err)
	}
	defer store.Close()
	reopened := pool.New(store, f.media)
	got, err := reopened.Get(ctx, clip.ClipID)
	if err != nil {
		t.Fatalf("重启后读取条目: %v", err)
	}
	if got.Status != pool.StatusAvailable {
		t.Fatalf("重启后状态 = %s", got.Status)
	}
	found, err := reopened.Search(ctx, pool.SearchRequest{
		GameID: gameID, MatchID: "match-new", RecipientID: "kid-b", Pick: true,
	})
	if err != nil {
		t.Fatalf("重启后检索: %v", err)
	}
	if len(found) != 1 || found[0].ClipID != clip.ClipID {
		t.Fatalf("重启后检索结果 = %+v", found)
	}
}

func TestPublishIsIdempotentByRequestID(t *testing.T) {
	f := newFixture(t)
	req := pool.PublishRequest{
		RequestID: "same-req", GameID: gameID, OwnerID: "kid-a", OwnerName: "小A",
		Topic: "森林冒险", Audience: pool.Audience{Scope: pool.AudienceTestPool},
		AudioPath: f.sample(t, "same", 3200),
	}
	first, existed, err := f.pool.Publish(context.Background(), req)
	if err != nil || existed {
		t.Fatalf("首次发布 err=%v existed=%v", err, existed)
	}
	again, existed, err := f.pool.Publish(context.Background(), req)
	if err != nil {
		t.Fatalf("重复发布: %v", err)
	}
	if !existed || again.ClipID != first.ClipID {
		t.Fatalf("重复发布应返回同一条: %s vs %s, existed=%v", again.ClipID, first.ClipID, existed)
	}
}

func TestSearchFiltersByCondition(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	good1 := f.story(t, "g1", "kid-a", "森林冒险", pool.PositionMiddle, []string{"回答树洞", "声音"})
	good2 := f.story(t, "g2", "kid-b", "森林冒险", pool.PositionMiddle, []string{"回答树洞", "声音"})
	// 同主题但位置和标签都不符，视为答非所问。
	f.story(t, "bad", "kid-c", "森林冒险", pool.PositionOpening, []string{"开场"})

	got, err := f.pool.Search(ctx, pool.SearchRequest{
		GameID: gameID, MatchID: "match-new", RecipientID: "kid-d",
		Topic: "森林冒险", Position: pool.PositionMiddle, Tags: []string{"回答树洞"},
	})
	if err != nil {
		t.Fatalf("检索: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("候选数 = %d, 期望 2: %+v", len(got), got)
	}
	for _, candidate := range got {
		if candidate.ClipID != good1.ClipID && candidate.ClipID != good2.ClipID {
			t.Fatalf("答非所问素材进入候选: %+v", candidate)
		}
		if candidate.Notice == "" {
			t.Fatalf("候选缺少来源提示: %+v", candidate)
		}
	}
}

func TestSearchEmptyPool(t *testing.T) {
	f := newFixture(t)
	got, err := f.pool.Search(context.Background(), pool.SearchRequest{
		GameID: gameID, MatchID: "match-new", RecipientID: "kid-b",
	})
	if err != nil {
		t.Fatalf("空池检索: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("空池应返回空候选，得到 %+v", got)
	}
}

func TestSearchExcludesOwnSameMatchAndUsed(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	clip := f.story(t, "own", "kid-a", "森林冒险", pool.PositionMiddle, nil)

	if got, _ := f.pool.Search(ctx, pool.SearchRequest{GameID: gameID, MatchID: "m2", RecipientID: "kid-a"}); len(got) != 0 {
		t.Fatalf("本人原声不应进入候选: %+v", got)
	}
	if got, _ := f.pool.Search(ctx, pool.SearchRequest{GameID: gameID, MatchID: clip.SourceMatchID, RecipientID: "kid-b"}); len(got) != 0 {
		t.Fatalf("本局来源不应进入候选: %+v", got)
	}
	if got, _ := f.pool.Search(ctx, pool.SearchRequest{GameID: gameID, MatchID: "m2", RecipientID: "kid-b"}); len(got) != 1 {
		t.Fatalf("应命中 1 条候选: %+v", got)
	}
	if _, err := f.pool.Resolve(ctx, pool.ResolveRequest{
		RequestID: "use-1", ClipID: clip.ClipID, MatchID: "m2", RecipientID: "kid-b",
	}); err != nil {
		t.Fatalf("取用: %v", err)
	}
	if got, _ := f.pool.Search(ctx, pool.SearchRequest{GameID: gameID, MatchID: "m2", RecipientID: "kid-b"}); len(got) != 0 {
		t.Fatalf("本局已用素材不应再进候选: %+v", got)
	}
}

func TestSearchExcludesAudienceAndExpiry(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	f.publish(t, pool.PublishRequest{
		RequestID: "friend-only", GameID: gameID, OwnerID: "kid-a", OwnerName: "小A",
		Topic: "森林冒险", Audience: pool.Audience{Scope: pool.AudienceFriends, PlayerIDs: []string{"kid-b"}},
		AudioPath: f.sample(t, "friend", 3200),
	})
	f.publish(t, pool.PublishRequest{
		RequestID: "expired", GameID: gameID, OwnerID: "kid-c", OwnerName: "小C",
		Topic: "森林冒险", Audience: pool.Audience{Scope: pool.AudienceTestPool},
		AudioPath: f.sample(t, "expired", 3200), ExpiresAt: time.Now().Add(-time.Minute),
	})

	if got, _ := f.pool.Search(ctx, pool.SearchRequest{GameID: gameID, MatchID: "m9", RecipientID: "kid-b"}); len(got) != 1 {
		t.Fatalf("好友名单内的接收者应命中 1 条: %+v", got)
	}
	if got, _ := f.pool.Search(ctx, pool.SearchRequest{GameID: gameID, MatchID: "m9", RecipientID: "kid-d"}); len(got) != 0 {
		t.Fatalf("名单外接收者不应命中: %+v", got)
	}
}

func TestResolveIdempotentAndGuarded(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	clip := f.story(t, "g1", "kid-a", "森林冒险", pool.PositionMiddle, nil)
	req := pool.ResolveRequest{RequestID: "use-once", ClipID: clip.ClipID, MatchID: "m1", RecipientID: "kid-b"}

	first, err := f.pool.Resolve(ctx, req)
	if err != nil {
		t.Fatalf("首次取用: %v", err)
	}
	if first.ObjectRef == "" || first.ExpiresAt.IsZero() {
		t.Fatalf("授权缺少播放引用或有效期: %+v", first)
	}
	again, err := f.pool.Resolve(ctx, req)
	if err != nil {
		t.Fatalf("重复取用应返回原授权: %v", err)
	}
	if again.GrantID != first.GrantID {
		t.Fatalf("重复取用返回新授权: %s vs %s", again.GrantID, first.GrantID)
	}
	if _, err := f.pool.Resolve(ctx, pool.ResolveRequest{
		RequestID: "use-twice", ClipID: clip.ClipID, MatchID: "m1", RecipientID: "kid-b",
	}); !errors.Is(err, pool.ErrNotAuthorized) {
		t.Fatalf("同局重复使用应被拒绝, got %v", err)
	}
	if _, err := f.pool.Resolve(ctx, pool.ResolveRequest{
		RequestID: "self", ClipID: clip.ClipID, MatchID: "m1", RecipientID: "kid-a",
	}); !errors.Is(err, pool.ErrNotAuthorized) {
		t.Fatalf("本人原声应被拒绝, got %v", err)
	}
}

func TestAudioRechecksGrant(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	clip := f.story(t, "g1", "kid-a", "森林冒险", pool.PositionMiddle, nil)
	grant, err := f.pool.Resolve(ctx, pool.ResolveRequest{
		RequestID: "use-1", ClipID: clip.ClipID, MatchID: "m1", RecipientID: "kid-b", TTLSeconds: 1,
	})
	if err != nil {
		t.Fatalf("取用: %v", err)
	}
	if _, err := f.pool.Audio(ctx, grant.GrantID); err != nil {
		t.Fatalf("有效期内应可读取: %v", err)
	}
	time.Sleep(1100 * time.Millisecond)
	if _, err := f.pool.Audio(ctx, grant.GrantID); !errors.Is(err, pool.ErrExpired) {
		t.Fatalf("过期授权应被拒绝, got %v", err)
	}
}

func TestRevokeInvalidatesSearchAndGrant(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	clip := f.story(t, "g1", "kid-a", "森林冒险", pool.PositionMiddle, nil)
	grant, err := f.pool.Resolve(ctx, pool.ResolveRequest{
		RequestID: "use-1", ClipID: clip.ClipID, MatchID: "m1", RecipientID: "kid-b",
	})
	if err != nil {
		t.Fatalf("取用: %v", err)
	}
	revoked, err := f.pool.Revoke(ctx, clip.ClipID)
	if err != nil {
		t.Fatalf("撤回: %v", err)
	}
	if revoked.Status != pool.StatusRevoked {
		t.Fatalf("撤回后状态 = %s", revoked.Status)
	}
	if got, _ := f.pool.Search(ctx, pool.SearchRequest{GameID: gameID, MatchID: "m2", RecipientID: "kid-b"}); len(got) != 0 {
		t.Fatalf("撤回后不应再有候选: %+v", got)
	}
	if _, err := f.pool.Audio(ctx, grant.GrantID); !errors.Is(err, pool.ErrNotAuthorized) {
		t.Fatalf("撤回后已签发授权应作废, got %v", err)
	}
	if _, err := f.pool.Resolve(ctx, pool.ResolveRequest{
		RequestID: "use-2", ClipID: clip.ClipID, MatchID: "m2", RecipientID: "kid-b",
	}); !errors.Is(err, pool.ErrNotAvailable) {
		t.Fatalf("撤回后取用应被拒绝, got %v", err)
	}
}

func TestPublishUnreadableStaysPendingThenRetries(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	empty := filepath.Join(f.dir, "empty.wav")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatalf("写空样本: %v", err)
	}
	req := pool.PublishRequest{
		RequestID: "retry", GameID: gameID, OwnerID: "kid-a", Topic: "森林冒险",
		Audience: pool.Audience{Scope: pool.AudienceTestPool}, AudioPath: empty,
	}
	clip, _, err := f.pool.Publish(ctx, req)
	if !errors.Is(err, media.ErrUnreadable) {
		t.Fatalf("空文件应返回不可读, got %v", err)
	}
	if clip.Status != pool.StatusPending {
		t.Fatalf("失败后状态 = %s, 期望 pending", clip.Status)
	}
	if got, _ := f.pool.Search(ctx, pool.SearchRequest{GameID: gameID, MatchID: "m1", RecipientID: "kid-b"}); len(got) != 0 {
		t.Fatalf("pending 素材不应进入候选: %+v", got)
	}

	if err := os.WriteFile(empty, append(media.WAVHeader(3200), make([]byte, 3200)...), 0o600); err != nil {
		t.Fatalf("补写样本: %v", err)
	}
	retried, existed, err := f.pool.Publish(ctx, req)
	if err != nil {
		t.Fatalf("重试发布: %v", err)
	}
	if !existed || retried.ClipID != clip.ClipID || retried.Status != pool.StatusAvailable {
		t.Fatalf("重试应复用同一条并转为可用: %+v existed=%v", retried, existed)
	}
}

func TestSearchPickReturnsOneRandomCandidate(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	for i, owner := range []string{"kid-a", "kid-b", "kid-c"} {
		f.story(t, "pick"+string(rune('a'+i)), owner, "森林冒险", pool.PositionMiddle, []string{"回答树洞"})
	}
	seen := make(map[string]bool)
	for range 30 {
		got, err := f.pool.Search(ctx, pool.SearchRequest{
			GameID: gameID, MatchID: "match-new", RecipientID: "kid-d",
			Topic: "森林冒险", Tags: []string{"回答树洞"}, Pick: true,
		})
		if err != nil {
			t.Fatalf("随机取一条: %v", err)
		}
		if len(got) != 1 {
			t.Fatalf("Pick 应只返回一条，得到 %d", len(got))
		}
		seen[got[0].ClipID] = true
	}
	if len(seen) < 2 {
		t.Fatalf("30 次取用只命中 %d 条素材，随机性不足", len(seen))
	}
}
