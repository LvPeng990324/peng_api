package store

import (
	"context"
	"database/sql"
	"time"
)

// Channel 上游渠道：只提供连接信息，是模型实体的容器。
// QuotaToken 只用于额度查询接口鉴权，与转发用的 APIKey 相互独立。
type Channel struct {
	ID              int64     `json:"id"`
	Name            string    `json:"name"`
	Type            string    `json:"type"`
	QuotaType       string    `json:"quota_type"`
	BaseURL         string    `json:"base_url"`
	APIKey          string    `json:"api_key"`
	QuotaToken      string    `json:"quota_token"`
	NativeResponses bool      `json:"native_responses"` // 上游原生支持 /responses，/v1/responses 优先透传
	Enabled         bool      `json:"enabled"`
	Remark          string    `json:"remark"`
	CreatedAt       time.Time `json:"created_at"`
}

// ChannelRef 是转发路径需要的渠道视图：只带调用上游必需的字段，
// 避免把完整 DB 实体（备注、额度类型、时间戳等）带进请求热路径。
type ChannelRef struct {
	ID              int64
	Name            string
	Type            string
	BaseURL         string
	APIKey          string
	NativeResponses bool
}

// Candidate 一次上游尝试：渠道 + 该渠道下命中的模型实体名
type Candidate struct {
	Channel   ChannelRef
	ModelID   int64 // 模型实体 id，用于失败后按实体临时禁用
	ModelName string
}

func (s *Store) CreateChannel(ctx context.Context, ch Channel) (*Channel, error) {
	if ch.Type == "" {
		ch.Type = "openai"
	}
	now := time.Now().UTC()
	res, err := s.db.ExecContext(ctx, `
		INSERT INTO channels (name, type, quota_type, base_url, api_key, quota_token, native_responses, enabled, remark, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, 1, ?, ?)`,
		ch.Name, ch.Type, ch.QuotaType, ch.BaseURL, ch.APIKey, ch.QuotaToken, ch.NativeResponses, ch.Remark, now)
	if err != nil {
		return nil, err
	}
	ch.ID, _ = res.LastInsertId()
	ch.Enabled = true
	ch.CreatedAt = now
	return &ch, nil
}

func (s *Store) UpdateChannel(ctx context.Context, ch Channel) error {
	if ch.Type == "" {
		ch.Type = "openai"
	}
	_, err := s.db.ExecContext(ctx, `
		UPDATE channels SET name=?, type=?, quota_type=?, base_url=?, api_key=?, quota_token=?,
		native_responses=?, enabled=?, remark=?
		WHERE id=?`,
		ch.Name, ch.Type, ch.QuotaType, ch.BaseURL, ch.APIKey, ch.QuotaToken,
		ch.NativeResponses, ch.Enabled, ch.Remark, ch.ID)
	return err
}

func (s *Store) DeleteChannel(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM channels WHERE id=?`, id)
	return err // 渠道下的模型实体由外键 ON DELETE CASCADE 清理
}

func (s *Store) GetChannel(ctx context.Context, id int64) (*Channel, error) {
	const q = `SELECT id, name, type, quota_type, base_url, api_key, quota_token, native_responses,
		enabled, remark, created_at FROM channels WHERE id=?`
	var c Channel
	err := s.db.QueryRowContext(ctx, q, id).Scan(&c.ID, &c.Name, &c.Type, &c.QuotaType, &c.BaseURL, &c.APIKey, &c.QuotaToken,
		&c.NativeResponses, &c.Enabled, &c.Remark, &c.CreatedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &c, nil
}

func (s *Store) ListChannels(ctx context.Context) ([]Channel, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, name, type, quota_type, base_url, api_key, quota_token,
		native_responses, enabled, remark, created_at FROM channels ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Channel{}
	for rows.Next() {
		var c Channel
		if err := rows.Scan(&c.ID, &c.Name, &c.Type, &c.QuotaType, &c.BaseURL, &c.APIKey, &c.QuotaToken,
			&c.NativeResponses, &c.Enabled, &c.Remark, &c.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *Store) SetChannelEnabled(ctx context.Context, id int64, enabled bool) error {
	_, err := s.db.ExecContext(ctx, `UPDATE channels SET enabled=? WHERE id=?`, enabled, id)
	return err
}

// SelectModels 展开映射绑定的模型实体：仅启用渠道、且不在临时禁用期内，
// 按该映射自己的排序值（sort_order ASC，同值按模型 id ASC）逐个尝试。
// 临时禁用只看 disabled_until 是否已过期，没有额外的状态列，过期即自动恢复可命中。
func (s *Store) SelectModels(ctx context.Context, mappingID int64) ([]Candidate, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT c.id, c.name, c.type, c.base_url, c.api_key, c.native_responses, m.id, m.name
		FROM model_mapping_models mm
		JOIN models m ON m.id = mm.model_id
		JOIN channels c ON c.id = m.channel_id
		WHERE mm.mapping_id=? AND c.enabled=1 AND m.disabled_until <= ?
		ORDER BY mm.sort_order ASC, m.id ASC`, mappingID, nowUnix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Candidate{}
	for rows.Next() {
		var c Candidate
		if err := rows.Scan(&c.Channel.ID, &c.Channel.Name, &c.Channel.Type, &c.Channel.BaseURL,
			&c.Channel.APIKey, &c.Channel.NativeResponses, &c.ModelID, &c.ModelName); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}
