package admin

import (
	"errors"
	"net/http"
	"strings"

	"pengapi/internal/httpx"
	"pengapi/internal/store"
)

type mappingInput struct {
	Name               string         `json:"name"`
	ContextLength      *int64         `json:"context_length"`
	MaxOutputTokens    *int64         `json:"max_output_tokens"`
	ModelIDs           []int64        `json:"model_ids"`
	ParameterOverrides map[string]any `json:"parameter_overrides"`
}

const maxParameterOverrides = 100

// normalizeOverrides 校验并归一化强制覆盖参数：键去空白、不能为空；返回 nil 表示无覆盖。
// 值允许两种形态：普通值（无条件覆盖）或 {"when": X, "set": Y}（条件覆盖）。
func normalizeOverrides(in map[string]any) (map[string]any, error) {
	if len(in) == 0 {
		return nil, nil
	}
	if len(in) > maxParameterOverrides {
		return nil, errors.New("too many parameter overrides")
	}
	out := make(map[string]any, len(in))
	for k, v := range in {
		k = strings.TrimSpace(k)
		if k == "" {
			return nil, errors.New("override parameter name is required")
		}
		if err := validateOverrideValue(v); err != nil {
			return nil, err
		}
		out[k] = v
	}
	return out, nil
}

// validateOverrideValue 校验单条覆盖值：条件规则的识别复用 store.ParseOverrideRule，
// 避免「界面以为配了条件规则、实际却按整个对象无条件覆盖」；规则残缺直接报错。
func validateOverrideValue(v any) error {
	m, ok := v.(map[string]any)
	if !ok {
		return nil
	}
	_, hasWhen := m["when"]
	_, hasSet := m["set"]
	if !hasWhen && !hasSet {
		return nil // 普通对象值，不是条件规则
	}
	rule := store.ParseOverrideRule(v)
	if rule == nil {
		return errors.New("override rule must have exactly {when, set}")
	}
	switch rule.When.(type) {
	case nil, string, float64, bool:
		return nil
	}
	// 对象/数组型 when 无法可靠比较，转发侧一律不命中，配置时就挡掉
	return errors.New(`override rule "when" must be a string, number, bool or null`)
}

func (h dataAPI) listMappings(w http.ResponseWriter, r *http.Request) {
	mappings, err := h.store.ListMappings(r.Context())
	if err != nil {
		httpx.InternalError(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"data": mappings})
}

func (h dataAPI) createMapping(w http.ResponseWriter, r *http.Request) {
	var in mappingInput
	if !httpx.DecodeAdminJSON(w, r, &in) {
		return
	}
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" {
		httpx.Error(w, http.StatusBadRequest, "name is required")
		return
	}
	overrides, err := normalizeOverrides(in.ParameterOverrides)
	if err != nil {
		httpx.Error(w, http.StatusBadRequest, err.Error())
		return
	}
	mp, err := h.store.CreateMapping(r.Context(), store.MappingInput{
		Name: in.Name, ContextLength: in.ContextLength, MaxOutputTokens: in.MaxOutputTokens,
		ModelIDs: in.ModelIDs, ParameterOverrides: overrides,
	})
	if err != nil {
		writeMappingErr(w, err)
		return
	}
	httpx.JSON(w, http.StatusCreated, mp)
}

// updateMapping 全量更新（含绑定 model_ids 整体替换）
func (h dataAPI) updateMapping(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r)
	if !ok {
		return
	}
	var in mappingInput
	if !httpx.DecodeAdminJSON(w, r, &in) {
		return
	}
	if strings.TrimSpace(in.Name) == "" {
		httpx.Error(w, http.StatusBadRequest, "name is required")
		return
	}
	overrides, err := normalizeOverrides(in.ParameterOverrides)
	if err != nil {
		httpx.Error(w, http.StatusBadRequest, err.Error())
		return
	}
	err = h.store.UpdateMapping(r.Context(), id, store.MappingInput{
		Name: strings.TrimSpace(in.Name), ContextLength: in.ContextLength,
		MaxOutputTokens: in.MaxOutputTokens, ModelIDs: in.ModelIDs, ParameterOverrides: overrides,
	})
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			httpx.Error(w, http.StatusNotFound, "mapping not found")
			return
		}
		writeMappingErr(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// reorderMappingModels 按传入顺序重写映射下绑定模型的尝试顺序（model_ids 必须是当前绑定集合的排列）
func (h dataAPI) reorderMappingModels(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r)
	if !ok {
		return
	}
	var in struct {
		ModelIDs []int64 `json:"model_ids"`
	}
	if !httpx.DecodeAdminJSON(w, r, &in) {
		return
	}
	if in.ModelIDs == nil {
		httpx.Error(w, http.StatusBadRequest, "model_ids is required")
		return
	}
	err := h.store.ReorderMappingModels(r.Context(), id, in.ModelIDs)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			httpx.Error(w, http.StatusNotFound, "mapping not found")
			return
		}
		if errors.Is(err, store.ErrInvalidReference) {
			httpx.Error(w, http.StatusBadRequest, "model_ids must be a permutation of current bound models")
			return
		}
		httpx.InternalError(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (h dataAPI) deleteMapping(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r)
	if !ok {
		return
	}
	if err := h.store.DeleteMapping(r.Context(), id); err != nil {
		httpx.InternalError(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// writeMappingErr 把 store 的领域错误翻译成管理端状态码。
func writeMappingErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrConflict):
		httpx.Error(w, http.StatusBadRequest, "name already exists")
	case errors.Is(err, store.ErrInvalidReference):
		httpx.Error(w, http.StatusBadRequest, "invalid model_ids")
	default:
		httpx.InternalError(w, err)
	}
}
