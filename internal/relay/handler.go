package relay

import (
	"errors"
	"io"
	"net/http"
	"time"

	"pengapi/internal/auth"
	"pengapi/internal/httpx"
	"pengapi/internal/relay/provider"
	"pengapi/internal/store"
)

type Engine struct {
	store       *store.Store
	providers   *provider.Registry
	autoDisable time.Duration // 上游失败后临时禁用该模型的时长，<=0 表示不自动禁用
}

func NewEngine(st *store.Store, reg *provider.Registry, autoDisable time.Duration) *Engine {
	return &Engine{store: st, providers: reg, autoDisable: autoDisable}
}

func (e *Engine) ChatCompletions(w http.ResponseWriter, r *http.Request) {
	e.serve(w, r, func(raw []byte) (surface, error) {
		req, err := parseRequestBody(raw)
		if err != nil {
			if errors.Is(err, errModelRequired) {
				return nil, err
			}
			return nil, errInvalidRequestBody
		}
		return &chatSurface{req: req}, nil
	})
}

func (e *Engine) Responses(w http.ResponseWriter, r *http.Request) {
	e.serve(w, r, func(raw []byte) (surface, error) {
		return parseResponsesSurface(raw)
	})
}

func (e *Engine) serve(w http.ResponseWriter, r *http.Request, parse func([]byte) (surface, error)) {
	tok := auth.TokenFrom(r.Context())
	if tok == nil {
		httpx.OpenAIError(w, http.StatusUnauthorized, "missing bearer token")
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, httpx.MaxRequestBodyBytes))
	if err != nil {
		httpx.OpenAIError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	surf, err := parse(raw)
	if err != nil {
		msg := "invalid request: " + err.Error()
		switch {
		case errors.Is(err, errModelRequired):
			msg = "invalid request: model is required"
		case errors.Is(err, errInvalidRequestBody):
			msg = "invalid request body"
		}
		httpx.OpenAIError(w, http.StatusBadRequest, msg)
		return
	}
	requestID, err := newUUID()
	if err != nil {
		httpx.InternalOpenAIError(w, err)
		return
	}
	// 开启了强制映射的 token 忽略客户端请求的 model，一律路由到所选标准名；
	// 未开启时按标准名大小写敏感精确匹配
	var mapping *store.Mapping
	if tok.ForceMappingID > 0 {
		mapping, err = e.store.ResolveMappingByID(r.Context(), tok.ForceMappingID)
	} else {
		mapping, err = e.store.ResolveMapping(r.Context(), surf.modelName())
	}
	if err != nil {
		httpx.InternalOpenAIError(w, err)
		return
	}
	if mapping == nil {
		if tok.ForceMappingID > 0 {
			// 删除映射时 store.DeleteMapping 会同步清空引用，走到这里只可能是数据被手工改坏
			httpx.OpenAIError(w, http.StatusNotFound, "forced mapping not found")
		} else {
			httpx.OpenAIError(w, http.StatusNotFound, "model not found: "+surf.modelName())
		}
		return
	}
	all, err := e.store.SelectModels(r.Context(), mapping.ID)
	if err != nil {
		httpx.InternalOpenAIError(w, err)
		return
	}
	if len(all) == 0 {
		httpx.OpenAIError(w, http.StatusServiceUnavailable, "no available model: "+mapping.Name)
		return
	}
	candidates := surf.retainCandidates(all)
	if len(candidates) == 0 {
		httpx.OpenAIError(w, http.StatusBadRequest,
			"request uses native-only Responses features, but no available channel supports native Responses API")
		return
	}
	e.run(&dispatch{
		w: w, r: r, tok: tok, mapping: mapping, candidates: candidates,
		surface: surf, requestID: requestID, agent: clientAgent(r),
	})
}

func (e *Engine) Models(w http.ResponseWriter, r *http.Request) {
	models, err := e.store.ListMappingsWithEnabledModels(r.Context())
	if err != nil {
		httpx.InternalOpenAIError(w, err)
		return
	}
	data := make([]map[string]any, 0, len(models))
	for _, m := range models {
		item := map[string]any{
			"id": m.Name, "object": "model", "created": m.CreatedAt.Unix(), "owned_by": "peng-api",
		}
		if m.ContextLength != nil {
			item["context_length"] = *m.ContextLength
		}
		if m.MaxOutputTokens != nil {
			item["max_output_tokens"] = *m.MaxOutputTokens
		}
		data = append(data, item)
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"object": "list", "data": data})
}
