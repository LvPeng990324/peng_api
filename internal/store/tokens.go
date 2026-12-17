package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"time"
)

// Token 是客户端 API 的鉴权令牌。ForceMappingID 为 0 表示未开启强制映射；
// 非 0 时该 token 的所有请求忽略客户端的 model，一律路由到该标准名。
// ForceMapping 是 JOIN 带出的只读展示字段（标准名）。
type Token struct {
	ID             int64     `json:"id"`
	Name           string    `json:"name"`
	Token          string    `json:"token"`
	Enabled        bool      `json:"enabled"`
	ForceMappingID int64     `json:"force_mapping_id"`
	ForceMapping   string    `json:"force_mapping"`
	CreatedAt      time.Time `json:"created_at"`
}

// tokenSelect 统一 Token 查询列；LEFT JOIN 带出强制映射的标准名供展示。
const tokenSelect = `SELECT t.id, t.name, t.token, t.enabled, t.force_mapping_id, t.created_at, COALESCE(mp.name, '')
	FROM tokens t LEFT JOIN model_mappings mp ON mp.id = t.force_mapping_id`

func scanToken(scan func(dest ...any) error) (*Token, error) {
	var t Token
	if err := scan(&t.ID, &t.Name, &t.Token, &t.Enabled, &t.ForceMappingID, &t.CreatedAt, &t.ForceMapping); err != nil {
		return nil, err
	}
	return &t, nil
}

func newRandomKey() (string, error) {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return "sk-" + hex.EncodeToString(b), nil
}

func (s *Store) CreateToken(ctx context.Context, name string) (*Token, error) {
	value, err := newRandomKey()
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO tokens (name, token, enabled, created_at) VALUES (?, ?, 1, ?)`,
		name, value, now)
	if err != nil {
		return nil, err
	}
	id, _ := res.LastInsertId()
	return &Token{ID: id, Name: name, Token: value, Enabled: true, CreatedAt: now}, nil
}

func (s *Store) ListTokens(ctx context.Context) ([]Token, error) {
	rows, err := s.db.QueryContext(ctx, tokenSelect+` ORDER BY t.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Token{}
	for rows.Next() {
		t, err := scanToken(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, *t)
	}
	return out, rows.Err()
}

// TokenUpdate 是一次 Token 编辑的完整参数（字段多于三个，用结构体避免位置参数错位）。
// ForceMappingID 为 0 表示不开启强制映射。
type TokenUpdate struct {
	Name           string
	Enabled        bool
	ForceMappingID int64
}

// UpdateToken 更新 token 配置；force_mapping_id 指向的标准名不存在（或为负）返回 ErrInvalidReference。
// 存在性校验与写入放在同一事务，避免与删除映射并发时留下悬空引用。
func (s *Store) UpdateToken(ctx context.Context, id int64, in TokenUpdate) error {
	if in.ForceMappingID < 0 {
		return ErrInvalidReference
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if in.ForceMappingID > 0 {
		var one int
		err := tx.QueryRowContext(ctx, `SELECT 1 FROM model_mappings WHERE id=?`, in.ForceMappingID).Scan(&one)
		if err == sql.ErrNoRows {
			return ErrInvalidReference
		}
		if err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE tokens SET name=?, enabled=?, force_mapping_id=? WHERE id=?`,
		in.Name, in.Enabled, in.ForceMappingID, id); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) DeleteToken(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM tokens WHERE id=?`, id)
	return err
}

func (s *Store) GetToken(ctx context.Context, id int64) (*Token, error) {
	t, err := scanToken(s.db.QueryRowContext(ctx, tokenSelect+` WHERE t.id=?`, id).Scan)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return t, nil
}

func (s *Store) FindTokenByValue(ctx context.Context, value string) (*Token, error) {
	t, err := scanToken(s.db.QueryRowContext(ctx, tokenSelect+` WHERE t.token=? AND t.enabled=1`, value).Scan)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return t, nil
}
