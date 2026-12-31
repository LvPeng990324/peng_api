package responses

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// newID 生成 Responses 对象 id，如 resp_3fa9...；格式仅需唯一、带类型前缀。
func newID(prefix string) string {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return prefix + fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return prefix + hex.EncodeToString(b[:])
}

// ChatUsage 是 chat 上游 usage 的宽松视图，兼容常见缓存命中字段变体。
type ChatUsage struct {
	PromptTokens        int  `json:"prompt_tokens"`
	CompletionTokens    int  `json:"completion_tokens"`
	TotalTokens         int  `json:"total_tokens"`
	PromptCacheHit      *int `json:"prompt_cache_hit_tokens"`
	CachedTokens        *int `json:"cached_tokens"`
	CompletionTokensDet *struct {
		ReasoningTokens *int `json:"reasoning_tokens"`
	} `json:"completion_tokens_details"`
	PromptTokensDetails *struct {
		CachedTokens *int `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
}

// Values 返回 chat usage 的 prompt/completion/缓存命中三个指标。
func (u *ChatUsage) Values() (prompt, completion, cacheHit *int) {
	if u == nil {
		return nil, nil, nil
	}
	p, c := u.PromptTokens, u.CompletionTokens
	var hit *int
	for _, v := range []*int{u.PromptCacheHit, u.CachedTokens} {
		if v != nil {
			hit = v
			break
		}
	}
	if hit == nil && u.PromptTokensDetails != nil {
		hit = u.PromptTokensDetails.CachedTokens
	}
	return &p, &c, hit
}

func (u *ChatUsage) reasoningTokens() int {
	if u != nil && u.CompletionTokensDet != nil && u.CompletionTokensDet.ReasoningTokens != nil {
		return *u.CompletionTokensDet.ReasoningTokens
	}
	return 0
}

// responseUsage 构造 Responses 格式 usage；u 为空时返回 nil。
func responseUsage(u *ChatUsage) map[string]any {
	if u == nil {
		return nil
	}
	cached := 0
	if u.PromptTokensDetails != nil && u.PromptTokensDetails.CachedTokens != nil {
		cached = *u.PromptTokensDetails.CachedTokens
	} else if u.PromptCacheHit != nil {
		cached = *u.PromptCacheHit
	} else if u.CachedTokens != nil {
		cached = *u.CachedTokens
	}
	total := u.TotalTokens
	if total == 0 {
		total = u.PromptTokens + u.CompletionTokens
	}
	return map[string]any{
		"input_tokens":         u.PromptTokens,
		"input_tokens_details": map[string]any{"cached_tokens": cached},
		"output_tokens":        u.CompletionTokens,
		"output_tokens_details": map[string]any{
			"reasoning_tokens": u.reasoningTokens(),
		},
		"total_tokens": total,
	}
}

type chatCompletion struct {
	ID      string                `json:"id"`
	Model   string                `json:"model"`
	Choices []chatCompletionEntry `json:"choices"`
	Usage   *ChatUsage            `json:"usage"`
}

type chatCompletionEntry struct {
	Message struct {
		Content          any    `json:"content"`
		ReasoningContent string `json:"reasoning_content"`
		Reasoning        string `json:"reasoning"`
		ToolCalls        []struct {
			ID       string `json:"id"`
			Type     string `json:"type"`
			Function struct {
				Name      string `json:"name"`
				Arguments string `json:"arguments"`
			} `json:"function"`
		} `json:"tool_calls"`
	} `json:"message"`
	FinishReason string `json:"finish_reason"`
}

// TranslateResponse 把非流式 chat completion JSON 翻译成 Responses 对象 JSON。
// model 是返回给客户端的模型名（通常用客户端请求的标准名/原名）。
func TranslateResponse(chatBody []byte, model string) ([]byte, error) {
	var cc chatCompletion
	if err := json.Unmarshal(chatBody, &cc); err != nil {
		return nil, fmt.Errorf("parse chat completion: %w", err)
	}
	if len(cc.Choices) == 0 {
		return nil, fmt.Errorf("chat completion has no choices")
	}
	msg := cc.Choices[0].Message
	finish := cc.Choices[0].FinishReason
	reasoning := msg.ReasoningContent
	if reasoning == "" {
		reasoning = msg.Reasoning
	}

	output := make([]any, 0, 2+len(msg.ToolCalls))
	if reasoning != "" {
		output = append(output, reasoningItem(newID("rs_"), reasoning, true))
	}
	text := contentText(msg.Content)
	if text != "" || len(msg.ToolCalls) == 0 {
		output = append(output, messageItem(newID("msg_"), text, true))
	}
	for _, tc := range msg.ToolCalls {
		callID := tc.ID
		if callID == "" {
			callID = newID("call_")
		}
		output = append(output, functionCallItem(newID("fc_"), callID, tc.Function.Name, tc.Function.Arguments, true))
	}

	status := "completed"
	var incomplete any
	switch finish {
	case "length":
		status = "incomplete"
		incomplete = map[string]any{"reason": "max_output_tokens"}
	case "content_filter":
		status = "incomplete"
		incomplete = map[string]any{"reason": "content_filter"}
	}
	if model == "" {
		model = cc.Model
	}
	resp := map[string]any{
		"id":                 newID("resp_"),
		"object":             "response",
		"created_at":         time.Now().Unix(),
		"status":             status,
		"error":              nil,
		"incomplete_details": incomplete,
		"model":              model,
		"output":             output,
		"output_text":        text,
		"usage":              responseUsage(cc.Usage),
	}
	return json.Marshal(resp)
}

func contentText(v any) string {
	switch c := v.(type) {
	case nil:
		return ""
	case string:
		return c
	case []any:
		var sb strings.Builder
		for _, raw := range c {
			if part, ok := raw.(map[string]any); ok {
				if s, ok := part["text"].(string); ok {
					sb.WriteString(s)
				}
			}
		}
		return sb.String()
	default:
		return fmt.Sprint(c)
	}
}

func reasoningItem(id, text string, completed bool) map[string]any {
	summary := []any{}
	if text != "" {
		summary = append(summary, map[string]any{"type": "summary_text", "text": text})
	}
	_ = completed
	return map[string]any{
		"id":      id,
		"type":    "reasoning",
		"summary": summary,
	}
}

func messageItem(id, text string, completed bool) map[string]any {
	status := "in_progress"
	content := []any{}
	if completed {
		status = "completed"
		content = append(content, map[string]any{"type": "output_text", "text": text, "annotations": []any{}})
	}
	return map[string]any{
		"id":      id,
		"type":    "message",
		"status":  status,
		"role":    "assistant",
		"content": content,
	}
}

func functionCallItem(id, callID, name, args string, completed bool) map[string]any {
	status := "in_progress"
	if completed {
		status = "completed"
	}
	return map[string]any{
		"id":        id,
		"type":      "function_call",
		"status":    status,
		"call_id":   callID,
		"name":      name,
		"arguments": args,
	}
}

// ParseUsage 从原生 Responses 非流式响应体里取 usage。
func ParseUsage(body []byte) (prompt, completion, cacheHit *int) {
	var v struct {
		Usage *struct {
			InputTokens        int `json:"input_tokens"`
			OutputTokens       int `json:"output_tokens"`
			InputTokensDetails *struct {
				CachedTokens *int `json:"cached_tokens"`
			} `json:"input_tokens_details"`
		} `json:"usage"`
	}
	if json.Unmarshal(body, &v) != nil || v.Usage == nil {
		return nil, nil, nil
	}
	p, c := v.Usage.InputTokens, v.Usage.OutputTokens
	var hit *int
	if v.Usage.InputTokensDetails != nil {
		hit = v.Usage.InputTokensDetails.CachedTokens
	}
	return &p, &c, hit
}
