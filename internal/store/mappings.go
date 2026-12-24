package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"
)

// BoundModel 映射绑定的一个模型实体（附渠道名/启用状态，供管理端按该映射自己的顺序展示）
type BoundModel struct {
	ID             int64  `json:"id"`
	Name           string `json:"name"`
	ChannelName    string `json:"channel_name"`
	ChannelEnabled bool   `json:"channel_enabled"`
	DisabledUntil  int64  `json:"disabled_until"` // 临时禁用过期时间（unix 秒），0 表示未禁用
}

// OverrideRule 是条件覆盖在请求体里的判定逻辑：请求体同名字段的值「等于 When」时，才改写为 Set。
// 配置经 JSON 入库，转发时拿到的是 map[string]any{"when": X, "set": Y}，由 ParseOverrideRule 识别。
type OverrideRule struct {
	When any
	Set  any
}

// ParseOverrideRule 识别条件覆盖形态：map 且恰好只含 when/set 两个键时返回规则，否则返回 nil。
func ParseOverrideRule(v any) *OverrideRule {
	m, ok := v.(map[string]any)
	if !ok || len(m) != 2 {
		return nil
	}
	when, hasWhen := m["when"]
	set, hasSet := m["set"]
	if !hasWhen || !hasSet {
		return nil
	}
	return &OverrideRule{When: when, Set: set}
}

// Matches 判断请求值是否命中规则：只比较标量（string/number/bool/null）。
// When 是对象或数组时一律不命中——interface 比较在动态类型不可比较时会 panic，
// 而这条路径在请求转发中，绝不能 panic。
func (r *OverrideRule) Matches(cur any) bool {
	w := r.When
	if w == nil {
		return cur == nil
	}
	switch want := w.(type) {
	case string:
		got, ok := cur.(string)
		return ok && got == want
	case float64:
		got, ok := cur.(float64)
		return ok && got == want
	case bool:
		got, ok := cur.(bool)
		return ok && got == want
	}
	return false
}

// Mapping 模型映射（标准名）：请求入口，携带上下文参数，须绑定 ≥1 个模型实体才可被请求到。
// 请求按 name 大小写敏感精确匹配。
// ParameterOverrides 是映射侧的强制覆盖配置，键是请求体字段名：
//   - 普通值（string/number/bool/object）→ 无条件覆盖
//   - {"when": X, "set": Y}            → 条件覆盖，请求值 == X 时才改写为 Y
type Mapping struct {
	ID                 int64          `json:"id"`
	Name               string         `json:"name"`
	ContextLength      *int64         `json:"context_length"`
	MaxOutputTokens    *int64         `json:"max_output_tokens"`
	ParameterOverrides map[string]any `json:"parameter_overrides"`
	BoundModels        []BoundModel   `json:"bound_models"`
	CreatedAt          time.Time      `json:"created_at"`
}

// PublicModel 是 /v1/models 对外暴露的标准名视图，只包含该接口需要的字段。
// 与 Mapping 分离，避免出现「同一个结构在不同查询里只填充部分字段」的隐式契约。
type PublicModel struct {
	ID              int64
	Name            string
	ContextLength   *int64
	MaxOutputTokens *int64
	CreatedAt       time.Time
}

// encodeOverrides 序列化为 JSON 文本入库；空映射存”（扫描侧归一为 nil）
func encodeOverrides(overrides map[string]any) (string, error) {
	if len(overrides) == 0 {
		return "", nil
	}
	b, err := json.Marshal(overrides)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func decodeOverrides(text string) (map[string]any, error) {
	if text == "" {
		return nil, nil
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(text), &m); err != nil {
		return nil, err
	}
	return m, nil
}

// MappingInput 是创建/更新标准名映射的配置对象，避免方法参数过长。
type MappingInput struct {
	Name               string
	ContextLength      *int64
	MaxOutputTokens    *int64
	ModelIDs           []int64
	ParameterOverrides map[string]any
}

func (s *Store) CreateMapping(ctx context.Context, in MappingInput) (*Mapping, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	now := time.Now().UTC()
	ovText, err := encodeOverrides(in.ParameterOverrides)
	if err != nil {
		return nil, err
	}
	res, err := tx.ExecContext(ctx,
		`INSERT INTO model_mappings (name, context_length, max_output_tokens, parameter_overrides, created_at) VALUES (?, ?, ?, ?, ?)`,
		in.Name, in.ContextLength, in.MaxOutputTokens, ovText, now)
	if err != nil {
		return nil, classifyConstraintErr(err)
	}
	id, _ := res.LastInsertId()
	if err := replaceMappingModels(ctx, tx, id, in.ModelIDs); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	bound, err := s.boundModelsOf(ctx, id)
	if err != nil {
		return nil, err
	}
	return &Mapping{ID: id, Name: in.Name, ContextLength: in.ContextLength, MaxOutputTokens: in.MaxOutputTokens,
		ParameterOverrides: in.ParameterOverrides, BoundModels: bound, CreatedAt: now}, nil
}

// UpdateMapping 全量更新字段与绑定（model_ids 整体替换）；映射不存在返回 ErrNotFound
func (s *Store) UpdateMapping(ctx context.Context, id int64, in MappingInput) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	ovText, err := encodeOverrides(in.ParameterOverrides)
	if err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx,
		`UPDATE model_mappings SET name=?, context_length=?, max_output_tokens=?, parameter_overrides=? WHERE id=?`,
		in.Name, in.ContextLength, in.MaxOutputTokens, ovText, id)
	if err != nil {
		return classifyConstraintErr(err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	if err := replaceMappingModels(ctx, tx, id, in.ModelIDs); err != nil {
		return err
	}
	return tx.Commit()
}

// ReorderMappingModels 按传入顺序重写该映射下绑定模型的 sort_order（拖拽排序用）。
// model_ids 必须是当前绑定集合的一个排列（不增、不减、不重复），否则返回 ErrInvalidReference；
// 映射不存在返回 ErrNotFound，两种情况都不改动任何数据。
func (s *Store) ReorderMappingModels(ctx context.Context, mappingID int64, modelIDs []int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var exists int64
	err = tx.QueryRowContext(ctx, `SELECT id FROM model_mappings WHERE id=?`, mappingID).Scan(&exists)
	if err == sql.ErrNoRows {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT model_id FROM model_mapping_models WHERE mapping_id=?`, mappingID)
	if err != nil {
		return err
	}
	current := map[int64]bool{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		current[id] = true
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	if len(modelIDs) != len(current) {
		return ErrInvalidReference
	}
	seen := make(map[int64]bool, len(modelIDs))
	for _, id := range modelIDs {
		if !current[id] || seen[id] {
			return ErrInvalidReference
		}
		seen[id] = true
	}
	if err := replaceMappingModels(ctx, tx, mappingID, modelIDs); err != nil {
		return err
	}
	return tx.Commit()
}

// DeleteMapping 删除标准名映射；引用它的 token 强制映射在同一事务内清空
// （tokens.force_mapping_id 无外键，需要显式收口，避免留下指向不存在映射的悬空 id）。
func (s *Store) DeleteMapping(ctx context.Context, id int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `UPDATE tokens SET force_mapping_id=0 WHERE force_mapping_id=?`, id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM model_mappings WHERE id=?`, id); err != nil {
		return err
	}
	return tx.Commit() // 绑定关系由外键 ON DELETE CASCADE 清理
}

func (s *Store) ListMappings(ctx context.Context) ([]Mapping, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, name, context_length, max_output_tokens, parameter_overrides, created_at FROM model_mappings ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Mapping
	for rows.Next() {
		var m Mapping
		var cl, mo sql.NullInt64
		var ovText string
		if err := rows.Scan(&m.ID, &m.Name, &cl, &mo, &ovText, &m.CreatedAt); err != nil {
			return nil, err
		}
		m.ContextLength = nullI64(cl)
		m.MaxOutputTokens = nullI64(mo)
		if m.ParameterOverrides, err = decodeOverrides(ovText); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		bound, err := s.boundModelsOf(ctx, out[i].ID)
		if err != nil {
			return nil, err
		}
		out[i].BoundModels = bound
	}
	return out, nil
}

// boundModelsOf 返回管理端展示用的绑定列表，顺序即该映射自己的尝试顺序
// （sort_order ASC、同值按模型 id ASC，与 SelectModels 同口径）。
// 禁用渠道或临时禁用的模型仍保留在列表原位并带状态字段：
// 编辑映射时 model_ids 由该列表生成并整体替换，拖拽排序也依赖完整列表，不能剔除。
func (s *Store) boundModelsOf(ctx context.Context, mappingID int64) ([]BoundModel, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT m.id, m.name, c.name, c.enabled, m.disabled_until
		FROM model_mapping_models mm
		JOIN models m ON m.id = mm.model_id
		JOIN channels c ON c.id = m.channel_id
		WHERE mm.mapping_id=?
		ORDER BY mm.sort_order ASC, m.id ASC`, mappingID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []BoundModel{}
	for rows.Next() {
		var b BoundModel
		if err := rows.Scan(&b.ID, &b.Name, &b.ChannelName, &b.ChannelEnabled, &b.DisabledUntil); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

func (s *Store) resolveMapping(ctx context.Context, where string, arg any) (*Mapping, error) {
	var m Mapping
	var cl, mo sql.NullInt64
	var ovText string
	err := s.db.QueryRowContext(ctx,
		`SELECT id, name, context_length, max_output_tokens, parameter_overrides, created_at FROM model_mappings WHERE `+where, arg).
		Scan(&m.ID, &m.Name, &cl, &mo, &ovText, &m.CreatedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	m.ContextLength = nullI64(cl)
	m.MaxOutputTokens = nullI64(mo)
	if m.ParameterOverrides, err = decodeOverrides(ovText); err != nil {
		return nil, err
	}
	return &m, nil
}

// ResolveMapping 按标准名精确匹配（大小写敏感），未命中返回 nil
func (s *Store) ResolveMapping(ctx context.Context, name string) (*Mapping, error) {
	return s.resolveMapping(ctx, "name=?", name)
}

// ResolveMappingByID 按 id 精确匹配，未命中返回 nil；供 token 强制映射使用
// （引用按 id 存，标准名改名后强制映射自动跟随）。
func (s *Store) ResolveMappingByID(ctx context.Context, id int64) (*Mapping, error) {
	return s.resolveMapping(ctx, "id=?", id)
}

// ListMappingsWithEnabledModels 至少绑定了一个「启用渠道下、未临时禁用」模型实体的映射，供 /v1/models
func (s *Store) ListMappingsWithEnabledModels(ctx context.Context) ([]PublicModel, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT DISTINCT mp.id, mp.name, mp.context_length, mp.max_output_tokens, mp.created_at
		FROM model_mappings mp
		JOIN model_mapping_models mm ON mm.mapping_id = mp.id
		JOIN models m ON m.id = mm.model_id
		JOIN channels c ON c.id = m.channel_id
		WHERE c.enabled = 1 AND m.disabled_until <= ?
		ORDER BY mp.name`, nowUnix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []PublicModel{}
	for rows.Next() {
		var m PublicModel
		var cl, mo sql.NullInt64
		if err := rows.Scan(&m.ID, &m.Name, &cl, &mo, &m.CreatedAt); err != nil {
			return nil, err
		}
		m.ContextLength = nullI64(cl)
		m.MaxOutputTokens = nullI64(mo)
		out = append(out, m)
	}
	return out, rows.Err()
}
