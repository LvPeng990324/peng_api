package relay

import (
	"encoding/json"
	"errors"

	"pengapi/internal/relay/responses"
	"pengapi/internal/store"
)

var errInvalidRequestBody = errors.New("invalid request body")

// responseMode 描述一次上游尝试的协议组合：
//   - modeChat：chat 请求 → chat 响应（原样透传）
//   - modeNative：原生 Responses 请求 → Responses 响应（原样透传）
//   - modeTranslated：翻译后的 chat 请求 → 把 chat 响应翻译回 Responses
type responseMode int

const (
	modeChat responseMode = iota
	modeNative
	modeTranslated
)

type attemptRequest struct {
	body []byte
	mode responseMode
}

// surface 是客户端请求“外观”的抽象：/v1/chat/completions 与 /v1/responses
// 各自实现它，引擎的重试、降级、日志、参数覆盖逻辑无需区分入口。
type surface interface {
	modelName() string
	isStream() bool
	applyOverrides(overrides map[string]any)
	// retainCandidates 按请求能力过滤候选（如只允许原生 Responses 的请求）
	retainCandidates(all []store.Candidate) []store.Candidate
	// attempt 为某个候选生成实际发往上游的请求体与协议模式
	attempt(cand store.Candidate) (attemptRequest, error)
}

// chatSurface 是 /v1/chat/completions 的现有行为。
type chatSurface struct {
	req *requestBody
}

func (s *chatSurface) modelName() string                                        { return s.req.model }
func (s *chatSurface) isStream() bool                                           { return s.req.isStream() }
func (s *chatSurface) applyOverrides(overrides map[string]any)                  { s.req.applyOverrides(overrides) }
func (s *chatSurface) retainCandidates(all []store.Candidate) []store.Candidate { return all }

func (s *chatSurface) attempt(cand store.Candidate) (attemptRequest, error) {
	body, err := s.req.bytesFor(cand.ModelName)
	if err != nil {
		return attemptRequest{}, err
	}
	return attemptRequest{body: body, mode: modeChat}, nil
}

// responsesSurface 持有客户端 Responses 原文（供原生渠道透传）与翻译后的
// chat 请求体（供不支持原生 Responses 的渠道兜底）。
type responsesSurface struct {
	model        string
	stream       bool
	nativeFields map[string]any
	chatReq      *requestBody
	nativeOnly   bool
}

func parseResponsesSurface(raw []byte) (*responsesSurface, error) {
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, errInvalidRequestBody
	}
	model, _ := fields["model"].(string)
	if model == "" {
		return nil, errModelRequired
	}
	chatFields, nativeOnly, err := responses.TranslateRequest(fields)
	if err != nil {
		return nil, err
	}
	// 顶层浅拷贝即可：翻译覆盖只读原始字段，原生覆盖改写顶层/新建嵌套 map
	nativeFields := make(map[string]any, len(fields))
	for k, v := range fields {
		nativeFields[k] = v
	}
	stream, _ := fields["stream"].(bool)
	return &responsesSurface{
		model:        model,
		stream:       stream,
		nativeFields: nativeFields,
		chatReq:      &requestBody{model: model, fields: chatFields},
		nativeOnly:   nativeOnly,
	}, nil
}

func (s *responsesSurface) modelName() string { return s.model }
func (s *responsesSurface) isStream() bool    { return s.stream }

// applyOverrides 同时作用于两份请求体：翻译路径直接用 chat 字段名覆盖；
// 原生路径把语义等价的键映射到 Responses 字段位置（reasoning_effort →
// reasoning.effort、max_tokens → max_output_tokens、response_format → text.format）。
func (s *responsesSurface) applyOverrides(overrides map[string]any) {
	s.chatReq.applyOverrides(overrides)
	for k, v := range overrides {
		path, convert := responsesOverrideTarget(k)
		if rule := store.ParseOverrideRule(v); rule != nil {
			if rule.Matches(lookupPath(s.nativeFields, path)) {
				setPath(s.nativeFields, path, convertValue(convert, rule.Set))
			}
			continue
		}
		setPath(s.nativeFields, path, convertValue(convert, v))
	}
}

func (s *responsesSurface) retainCandidates(all []store.Candidate) []store.Candidate {
	if !s.nativeOnly {
		return all
	}
	out := make([]store.Candidate, 0, len(all))
	for _, c := range all {
		if c.Channel.NativeResponses {
			out = append(out, c)
		}
	}
	return out
}

func (s *responsesSurface) attempt(cand store.Candidate) (attemptRequest, error) {
	if cand.Channel.NativeResponses {
		body, err := json.Marshal(withModel(s.nativeFields, cand.ModelName))
		if err != nil {
			return attemptRequest{}, err
		}
		return attemptRequest{body: body, mode: modeNative}, nil
	}
	body, err := s.chatReq.bytesFor(cand.ModelName)
	if err != nil {
		return attemptRequest{}, err
	}
	return attemptRequest{body: body, mode: modeTranslated}, nil
}

func withModel(fields map[string]any, model string) map[string]any {
	out := make(map[string]any, len(fields)+1)
	for k, v := range fields {
		out[k] = v
	}
	out["model"] = model
	return out
}

// responsesOverrideTarget 把映射上按 chat 字段名配置的覆盖键映射到 Responses 请求体路径。
func responsesOverrideTarget(key string) (path []string, convert func(any) any) {
	switch key {
	case "reasoning_effort":
		return []string{"reasoning", "effort"}, nil
	case "max_tokens":
		return []string{"max_output_tokens"}, nil
	case "response_format":
		return []string{"text", "format"}, chatFormatToResponses
	default:
		return []string{key}, nil
	}
}

func convertValue(convert func(any) any, v any) any {
	if convert == nil {
		return v
	}
	return convert(v)
}

// chatFormatToResponses 把 chat 的 response_format 对象反转成 Responses 的 text.format 形态。
func chatFormatToResponses(v any) any {
	m, ok := v.(map[string]any)
	if !ok {
		return v
	}
	if typ, _ := m["type"].(string); typ == "json_schema" {
		out := map[string]any{"type": "json_schema"}
		if js, ok := m["json_schema"].(map[string]any); ok {
			for k, val := range js {
				out[k] = val
			}
		}
		return out
	}
	return m
}

func lookupPath(fields map[string]any, path []string) any {
	var cur any = fields
	for _, seg := range path {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		cur = m[seg]
	}
	return cur
}

func setPath(fields map[string]any, path []string, v any) {
	if len(path) == 0 {
		return
	}
	if len(path) == 1 {
		fields[path[0]] = v
		return
	}
	cur := fields
	for _, seg := range path[:len(path)-1] {
		next, ok := cur[seg].(map[string]any)
		if !ok {
			next = map[string]any{}
			cur[seg] = next
		}
		cur = next
	}
	cur[path[len(path)-1]] = v
}
