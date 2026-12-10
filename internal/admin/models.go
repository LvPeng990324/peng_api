package admin

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"pengapi/internal/httpx"
	"pengapi/internal/store"
)

type modelInput struct {
	ChannelID  int64    `json:"channel_id"`
	Name       string   `json:"name"`
	MappingIDs *[]int64 `json:"mapping_ids"` // nil = 不动绑定；非 nil（含空数组）= 全量替换
	// DisableSeconds 临时禁用时长（秒）：0 表示解除临时禁用，>0 表示从当前时间起禁用这么久。
	// 客户端传时长而不是时间戳，避免本机时钟偏差把模型禁用成很久之后。
	DisableSeconds int64 `json:"disable_seconds"`
}

func (h dataAPI) listModels(w http.ResponseWriter, r *http.Request) {
	models, err := h.store.ListModels(r.Context())
	if err != nil {
		httpx.InternalError(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"data": models})
}

// createModel 创建模型实体；同渠道重名时幂等返回已存在实体
func (h dataAPI) createModel(w http.ResponseWriter, r *http.Request) {
	var in modelInput
	if !httpx.DecodeAdminJSON(w, r, &in) {
		return
	}
	in.Name = strings.TrimSpace(in.Name)
	if in.ChannelID == 0 {
		httpx.Error(w, http.StatusBadRequest, "channel_id is required")
		return
	}
	if in.Name == "" {
		httpx.Error(w, http.StatusBadRequest, "name is required")
		return
	}
	// 创建是幂等的（重名返回已有实体），此时替换绑定会误伤已有模型；绑定只能在编辑时设置
	if in.MappingIDs != nil {
		httpx.Error(w, http.StatusBadRequest, "mapping_ids is only supported on update; edit the model to bind mappings")
		return
	}
	m, err := h.store.CreateModel(r.Context(), in.ChannelID, in.Name)
	if err != nil {
		if errors.Is(err, store.ErrInvalidReference) {
			httpx.Error(w, http.StatusBadRequest, "channel not found")
			return
		}
		httpx.InternalError(w, err)
		return
	}
	httpx.JSON(w, http.StatusCreated, m)
}

// updateModel 模型实体改名、设置临时禁用期，并可同时全量替换该模型绑定的标准名（同一事务内）
func (h dataAPI) updateModel(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r)
	if !ok {
		return
	}
	var in modelInput
	if !httpx.DecodeAdminJSON(w, r, &in) {
		return
	}
	if strings.TrimSpace(in.Name) == "" {
		httpx.Error(w, http.StatusBadRequest, "name is required")
		return
	}
	if in.DisableSeconds < 0 {
		httpx.Error(w, http.StatusBadRequest, "disable_seconds must be >= 0")
		return
	}
	until := int64(0)
	if in.DisableSeconds > 0 {
		until = time.Now().UTC().Add(time.Duration(in.DisableSeconds) * time.Second).Unix()
	}
	err := h.store.UpdateModel(r.Context(), id, store.ModelUpdate{
		Name: strings.TrimSpace(in.Name), MappingIDs: in.MappingIDs, DisabledUntil: &until,
	})
	if err != nil {
		switch {
		case errors.Is(err, store.ErrNotFound):
			httpx.Error(w, http.StatusNotFound, "model not found")
		case errors.Is(err, store.ErrConflict):
			httpx.Error(w, http.StatusBadRequest, "name already exists in this channel")
		case errors.Is(err, store.ErrInvalidReference):
			httpx.Error(w, http.StatusBadRequest, "invalid mapping_ids")
		default:
			httpx.InternalError(w, err)
		}
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (h dataAPI) deleteModel(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r)
	if !ok {
		return
	}
	if err := h.store.DeleteModel(r.Context(), id); err != nil {
		httpx.InternalError(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]bool{"ok": true})
}
