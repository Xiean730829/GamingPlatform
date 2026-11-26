package pool

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	_ "modernc.org/sqlite"
)

// schema 是一楼的持久化结构。场次与好友在后续阶段补表，这里先落原声索引、
// 授权记录和本局已用记录。
const schema = `
CREATE TABLE IF NOT EXISTS clips (
	clip_id         TEXT PRIMARY KEY,
	request_id      TEXT NOT NULL UNIQUE,
	game_id         TEXT NOT NULL,
	game_version    TEXT NOT NULL,
	kind            TEXT NOT NULL,
	position        TEXT NOT NULL DEFAULT '',
	topic           TEXT NOT NULL DEFAULT '',
	tags            TEXT NOT NULL DEFAULT '[]',
	owner_id        TEXT NOT NULL,
	owner_name      TEXT NOT NULL DEFAULT '',
	source_match_id TEXT NOT NULL DEFAULT '',
	source_seat_id  TEXT NOT NULL DEFAULT '',
	source_turn_id  TEXT NOT NULL DEFAULT '',
	audience        TEXT NOT NULL,
	status          TEXT NOT NULL,
	object_ref      TEXT NOT NULL DEFAULT '',
	format          TEXT NOT NULL DEFAULT '',
	duration_ms     INTEGER NOT NULL DEFAULT 0,
	size_bytes      INTEGER NOT NULL DEFAULT 0,
	sha256          TEXT NOT NULL DEFAULT '',
	created_at      INTEGER NOT NULL,
	expires_at      INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_clips_candidates ON clips (game_id, status, kind);
CREATE TABLE IF NOT EXISTS clip_uses (
	clip_id  TEXT NOT NULL,
	match_id TEXT NOT NULL,
	used_at  INTEGER NOT NULL,
	PRIMARY KEY (clip_id, match_id)
);
CREATE TABLE IF NOT EXISTS grants (
	grant_id     TEXT PRIMARY KEY,
	request_id   TEXT NOT NULL UNIQUE,
	clip_id      TEXT NOT NULL,
	match_id     TEXT NOT NULL,
	recipient_id TEXT NOT NULL,
	turn_id      TEXT NOT NULL DEFAULT '',
	status       TEXT NOT NULL,
	created_at   INTEGER NOT NULL,
	expires_at   INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_grants_clip ON grants (clip_id);
`

// Store 管理原声索引的持久化。
type Store struct {
	db *sql.DB
}

// Open 打开或创建索引数据库。dsn 传文件路径，测试可用 ":memory:"。
func Open(ctx context.Context, dsn string) (*Store, error) {
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("打开索引数据库 %s: %w", dsn, err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.ExecContext(ctx, schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("初始化索引表: %w", err)
	}
	return &Store{db: db}, nil
}

// Close 关闭数据库。
func (s *Store) Close() error {
	return s.db.Close()
}

// insert 写入待发布条目。request_id 已存在时返回既有条目和 existed=true。
func (s *Store) insert(ctx context.Context, c Clip) (Clip, bool, error) {
	result, err := s.db.ExecContext(ctx, `
		INSERT INTO clips (clip_id, request_id, game_id, game_version, kind, position, topic, tags,
			owner_id, owner_name, source_match_id, source_seat_id, source_turn_id, audience, status,
			created_at, expires_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT (request_id) DO NOTHING`,
		c.ClipID, c.RequestID, c.GameID, c.GameVersion, c.Kind, c.Position, c.Topic, encodeTags(c.Tags),
		c.OwnerID, c.OwnerName, c.SourceMatchID, c.SourceSeatID, c.SourceTurnID,
		encodeAudience(c.Audience), c.Status, c.CreatedAt.Unix(), unixOrZero(c.ExpiresAt))
	if err != nil {
		return Clip{}, false, fmt.Errorf("写入原声索引: %w", err)
	}
	if affected, err := result.RowsAffected(); err != nil {
		return Clip{}, false, fmt.Errorf("确认原声索引写入: %w", err)
	} else if affected == 1 {
		return c, false, nil
	}
	existing, err := s.byRequestID(ctx, c.RequestID)
	if err != nil {
		return Clip{}, false, err
	}
	return existing, true, nil
}

// markAvailable 在音频可读后把条目变为可查。
func (s *Store) markAvailable(ctx context.Context, clipID, objectRef, format string, size int64, sha string, durationMS int) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE clips SET status = ?, object_ref = ?, format = ?, size_bytes = ?, sha256 = ?, duration_ms = ?
		WHERE clip_id = ?`,
		StatusAvailable, objectRef, format, size, sha, durationMS, clipID)
	if err != nil {
		return fmt.Errorf("标记原声可用 %s: %w", clipID, err)
	}
	return nil
}

func (s *Store) byRequestID(ctx context.Context, requestID string) (Clip, error) {
	return s.queryClip(ctx, `WHERE request_id = ?`, requestID)
}

// ByID 读取条目，供取用与诊断使用。
func (s *Store) ByID(ctx context.Context, clipID string) (Clip, error) {
	return s.queryClip(ctx, `WHERE clip_id = ?`, clipID)
}

func (s *Store) queryClip(ctx context.Context, where string, args ...any) (Clip, error) {
	row := s.db.QueryRowContext(ctx, selectClip+where, args...)
	clip, err := scanClip(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Clip{}, ErrNotFound
	}
	if err != nil {
		return Clip{}, fmt.Errorf("读取原声索引: %w", err)
	}
	return clip, nil
}

const selectClip = `
SELECT clip_id, request_id, game_id, game_version, kind, position, topic, tags, owner_id, owner_name,
	source_match_id, source_seat_id, source_turn_id, audience, status, object_ref, format,
	duration_ms, size_bytes, sha256, created_at, expires_at
FROM clips `

// candidates 读取某游戏当前可用的条目，条件过滤在业务层完成，
// 以便把可见范围、有效期和本局已用放在同一处判断。
func (s *Store) candidates(ctx context.Context, gameID, kind string) ([]Clip, error) {
	args := []any{gameID, StatusAvailable}
	where := `WHERE game_id = ? AND status = ?`
	if kind != "" {
		where += ` AND kind = ?`
		args = append(args, kind)
	}
	rows, err := s.db.QueryContext(ctx, selectClip+where+` ORDER BY created_at DESC`, args...)
	if err != nil {
		return nil, fmt.Errorf("查询原声候选: %w", err)
	}
	defer rows.Close()
	var clips []Clip
	for rows.Next() {
		clip, err := scanClip(rows)
		if err != nil {
			return nil, fmt.Errorf("读取原声候选: %w", err)
		}
		clips = append(clips, clip)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历原声候选: %w", err)
	}
	return clips, nil
}

func (s *Store) revoke(ctx context.Context, clipID string) error {
	result, err := s.db.ExecContext(ctx, `UPDATE clips SET status = ? WHERE clip_id = ? AND status <> ?`,
		StatusRevoked, clipID, StatusRevoked)
	if err != nil {
		return fmt.Errorf("撤回原声 %s: %w", clipID, err)
	}
	if affected, err := result.RowsAffected(); err != nil {
		return fmt.Errorf("确认撤回 %s: %w", clipID, err)
	} else if affected == 0 {
		if _, err := s.ByID(ctx, clipID); err != nil {
			return err
		}
	}
	return nil
}

// usedInMatch 判断素材是否已在目标局使用过。
func (s *Store) usedInMatch(ctx context.Context, clipID, matchID string) (bool, error) {
	var exists int
	err := s.db.QueryRowContext(ctx,
		`SELECT 1 FROM clip_uses WHERE clip_id = ? AND match_id = ?`, clipID, matchID).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("查询本局已用原声: %w", err)
	}
	return true, nil
}

// markUsed 记录素材在某一局已被使用。
func (s *Store) markUsed(ctx context.Context, clipID, matchID string, at time.Time) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO clip_uses (clip_id, match_id, used_at) VALUES (?,?,?) ON CONFLICT DO NOTHING`,
		clipID, matchID, at.Unix())
	if err != nil {
		return fmt.Errorf("记录本局已用原声: %w", err)
	}
	return nil
}

// insertGrant 写入授权记录，request_id 重复时返回既有记录。
func (s *Store) insertGrant(ctx context.Context, g Grant) (Grant, bool, error) {
	result, err := s.db.ExecContext(ctx, `
		INSERT INTO grants (grant_id, request_id, clip_id, match_id, recipient_id, turn_id, status, created_at, expires_at)
		VALUES (?,?,?,?,?,?,?,?,?)
		ON CONFLICT (request_id) DO NOTHING`,
		g.GrantID, g.RequestID, g.ClipID, g.MatchID, g.RecipientID, g.TurnID, GrantIssued,
		time.Now().Unix(), g.ExpiresAt.Unix())
	if err != nil {
		return Grant{}, false, fmt.Errorf("写入授权记录: %w", err)
	}
	if affected, err := result.RowsAffected(); err != nil {
		return Grant{}, false, fmt.Errorf("确认授权写入: %w", err)
	} else if affected == 1 {
		return g, false, nil
	}
	existing, err := s.grantByRequestID(ctx, g.GrantID)
	if err != nil {
		return Grant{}, false, err
	}
	return existing, true, nil
}

func (s *Store) grantByRequestID(ctx context.Context, requestID string) (Grant, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT grant_id, clip_id, match_id, recipient_id, turn_id, status, expires_at
		FROM grants WHERE request_id = ?`, requestID)
	var g Grant
	var status string
	var expires int64
	if err := row.Scan(&g.GrantID, &g.ClipID, &g.MatchID, &g.RecipientID, &g.TurnID, &status, &expires); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Grant{}, ErrNotFound
		}
		return Grant{}, fmt.Errorf("读取授权记录: %w", err)
	}
	g.ExpiresAt = time.Unix(expires, 0)
	g.RequestID = requestID
	if status != GrantIssued {
		return Grant{}, ErrNotAuthorized
	}
	return g, nil
}

// grantByID 读取一次授权，供播放前复核。
func (s *Store) grantByID(ctx context.Context, grantID string) (Grant, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT grant_id, clip_id, match_id, recipient_id, turn_id, status, expires_at
		FROM grants WHERE grant_id = ?`, grantID)
	var g Grant
	var status string
	var expires int64
	if err := row.Scan(&g.GrantID, &g.ClipID, &g.MatchID, &g.RecipientID, &g.TurnID, &status, &expires); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Grant{}, ErrNotFound
		}
		return Grant{}, fmt.Errorf("读取授权记录: %w", err)
	}
	g.ExpiresAt = time.Unix(expires, 0)
	switch status {
	case GrantIssued:
		return g, nil
	case GrantRevoked:
		return Grant{}, ErrNotAuthorized
	default:
		return Grant{}, ErrExpired
	}
}

// revokeGrants 让某段原声尚未失效的授权全部作废。
func (s *Store) revokeGrants(ctx context.Context, clipID string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE grants SET status = ? WHERE clip_id = ? AND status = ?`, GrantRevoked, clipID, GrantIssued)
	if err != nil {
		return fmt.Errorf("作废原声授权 %s: %w", clipID, err)
	}
	return nil
}

type scanner interface {
	Scan(dest ...any) error
}

func scanClip(row scanner) (Clip, error) {
	var c Clip
	var tags, audience string
	var created, expires int64
	if err := row.Scan(&c.ClipID, &c.RequestID, &c.GameID, &c.GameVersion, &c.Kind, &c.Position,
		&c.Topic, &tags, &c.OwnerID, &c.OwnerName, &c.SourceMatchID, &c.SourceSeatID, &c.SourceTurnID,
		&audience, &c.Status, &c.ObjectRef, &c.Format, &c.DurationMS, &c.SizeBytes, &c.Sha256,
		&created, &expires); err != nil {
		return Clip{}, err
	}
	if err := json.Unmarshal([]byte(tags), &c.Tags); err != nil {
		return Clip{}, fmt.Errorf("解析 tags: %w", err)
	}
	if err := json.Unmarshal([]byte(audience), &c.Audience); err != nil {
		return Clip{}, fmt.Errorf("解析 audience: %w", err)
	}
	c.CreatedAt = time.Unix(created, 0)
	if expires > 0 {
		c.ExpiresAt = time.Unix(expires, 0)
	}
	return c, nil
}

func encodeTags(tags []string) string {
	if len(tags) == 0 {
		return "[]"
	}
	raw, err := json.Marshal(tags)
	if err != nil {
		return "[]"
	}
	return string(raw)
}

func encodeAudience(audience Audience) string {
	raw, err := json.Marshal(audience)
	if err != nil {
		return `{"scope":"owner"}`
	}
	return string(raw)
}

func unixOrZero(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.Unix()
}

// newID 生成带前缀的随机标识。
func newID(prefix string) string {
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		return prefix + hex.EncodeToString([]byte(time.Now().Format("150405.000000")))
	}
	return prefix + hex.EncodeToString(buf)
}
