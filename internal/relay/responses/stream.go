package responses

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// chatStreamChunk 是 chat 上游流式 chunk 中翻译所需的最小字段集。
type chatStreamChunk struct {
	Model   string `json:"model"`
	Choices []struct {
		Delta struct {
			Content          any    `json:"content"`
			ReasoningContent string `json:"reasoning_content"`
			Reasoning        string `json:"reasoning"`
			ToolCalls        []struct {
				Index    int    `json:"index"`
				ID       string `json:"id"`
				Type     string `json:"type"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
		FinishReason *string `json:"finish_reason"`
	} `json:"choices"`
	Usage *ChatUsage      `json:"usage"`
	Error json.RawMessage `json:"error"`
}

// StreamTranslator 把 chat 上游的 SSE 逐行翻译成 Responses API 的事件序列。
// 它实现 relay 的流式处理器接口（Process/Done/Finalize/Usage/Progress/Failure）。
type StreamTranslator struct {
	model     string
	respID    string
	createdAt int64
	seq       int

	started bool
	items   []*streamItem
	msg     *streamItem
	reason  *streamItem
	tools   map[int]*streamItem

	usage        *ChatUsage
	finishReason string
	progress     int

	failure   string
	failed    bool
	done      bool
	finalized bool
}

type streamItem struct {
	kind        string // reasoning / message / function_call
	id          string
	outputIndex int
	text        string
	partAdded   bool
	callID      string
	name        string
	args        string
}

// NewStreamTranslator 创建流式翻译器；model 是回给客户端的模型名。
func NewStreamTranslator(model string) *StreamTranslator {
	return &StreamTranslator{
		model:     model,
		respID:    newID("resp_"),
		createdAt: time.Now().Unix(),
		tools:     map[int]*streamItem{},
	}
}

func ssePayload(line []byte) []byte {
	s := bytes.TrimSpace(line)
	if !bytes.HasPrefix(s, []byte("data:")) {
		return nil
	}
	return bytes.TrimSpace(s[len("data:"):])
}

func (t *StreamTranslator) event(typ string, fields map[string]any) []byte {
	fields["type"] = typ
	fields["sequence_number"] = t.seq
	t.seq++
	data, err := json.Marshal(fields)
	if err != nil {
		return nil
	}
	var b bytes.Buffer
	b.WriteString("event: ")
	b.WriteString(typ)
	b.WriteString("\ndata: ")
	b.Write(data)
	b.WriteString("\n\n")
	return b.Bytes()
}

func (t *StreamTranslator) ensureStarted() []byte {
	if t.started {
		return nil
	}
	t.started = true
	resp := t.baseResponse("in_progress", []any{}, nil)
	return bytes.Join([][]byte{
		t.event("response.created", map[string]any{"response": resp}),
		t.event("response.in_progress", map[string]any{"response": resp}),
	}, nil)
}

func (t *StreamTranslator) baseResponse(status string, output []any, incomplete any) map[string]any {
	texts := make([]string, 0, 1)
	for _, it := range t.items {
		if it.kind == "message" && it.text != "" {
			texts = append(texts, it.text)
		}
	}
	return map[string]any{
		"id":                 t.respID,
		"object":             "response",
		"created_at":         t.createdAt,
		"status":             status,
		"error":              nil,
		"incomplete_details": incomplete,
		"model":              t.model,
		"output":             output,
		"output_text":        strings.Join(texts, ""),
		"usage":              responseUsage(t.usage),
	}
}

// Process 消费一行上游 SSE，返回要写给客户端的完整 SSE 事件字节。
func (t *StreamTranslator) Process(line []byte) []byte {
	payload := ssePayload(line)
	if len(payload) == 0 {
		return nil
	}
	if bytes.Equal(payload, []byte("[DONE]")) {
		var out bytes.Buffer
		out.Write(t.ensureStarted())
		out.Write(t.finalizeEvents())
		t.done = true
		return out.Bytes()
	}
	var chunk chatStreamChunk
	if json.Unmarshal(payload, &chunk) != nil {
		return nil
	}
	var out bytes.Buffer
	out.Write(t.ensureStarted())
	if chunk.Usage != nil {
		t.usage = chunk.Usage
	}
	if len(chunk.Error) > 0 && string(chunk.Error) != "null" {
		t.failure = extractErrorMessage(chunk.Error)
		t.failed = true
		out.Write(t.finalizeEvents())
		t.done = true
		return out.Bytes()
	}
	chunkProgress := false
	for _, ch := range chunk.Choices {
		d := ch.Delta
		reasoning := d.ReasoningContent
		if reasoning == "" {
			reasoning = d.Reasoning
		}
		if reasoning != "" {
			out.Write(t.appendReasoning(reasoning))
			chunkProgress = true
		}
		if s, ok := d.Content.(string); ok && s != "" {
			out.Write(t.appendContent(s))
			chunkProgress = true
		}
		for _, tc := range d.ToolCalls {
			out.Write(t.appendToolCall(tc.Index, tc.ID, tc.Function.Name, tc.Function.Arguments))
			if tc.Function.Arguments != "" {
				chunkProgress = true
			}
		}
		if ch.FinishReason != nil && *ch.FinishReason != "" {
			t.finishReason = *ch.FinishReason
		}
	}
	if chunkProgress {
		t.progress++
	}
	return out.Bytes()
}

func (t *StreamTranslator) appendReasoning(delta string) []byte {
	var out bytes.Buffer
	if t.reason == nil {
		it := &streamItem{kind: "reasoning", id: newID("rs_"), outputIndex: len(t.items)}
		t.items = append(t.items, it)
		t.reason = it
		out.Write(t.event("response.output_item.added", map[string]any{
			"output_index": it.outputIndex,
			"item":         map[string]any{"id": it.id, "type": "reasoning", "summary": []any{}},
		}))
	}
	it := t.reason
	if !it.partAdded {
		it.partAdded = true
		out.Write(t.event("response.reasoning_summary_part.added", map[string]any{
			"item_id": it.id, "output_index": it.outputIndex, "summary_index": 0,
			"part": map[string]any{"type": "summary_text", "text": ""},
		}))
	}
	it.text += delta
	out.Write(t.event("response.reasoning_summary_text.delta", map[string]any{
		"item_id": it.id, "output_index": it.outputIndex, "summary_index": 0, "delta": delta,
	}))
	return out.Bytes()
}

func (t *StreamTranslator) appendContent(delta string) []byte {
	var out bytes.Buffer
	if t.msg == nil {
		it := &streamItem{kind: "message", id: newID("msg_"), outputIndex: len(t.items)}
		t.items = append(t.items, it)
		t.msg = it
		out.Write(t.event("response.output_item.added", map[string]any{
			"output_index": it.outputIndex,
			"item": map[string]any{
				"id": it.id, "type": "message", "status": "in_progress",
				"role": "assistant", "content": []any{},
			},
		}))
	}
	it := t.msg
	if !it.partAdded {
		it.partAdded = true
		out.Write(t.event("response.content_part.added", map[string]any{
			"item_id": it.id, "output_index": it.outputIndex, "content_index": 0,
			"part": map[string]any{"type": "output_text", "text": "", "annotations": []any{}},
		}))
	}
	it.text += delta
	out.Write(t.event("response.output_text.delta", map[string]any{
		"item_id": it.id, "output_index": it.outputIndex, "content_index": 0, "delta": delta,
	}))
	return out.Bytes()
}

func (t *StreamTranslator) appendToolCall(index int, id, name, args string) []byte {
	var out bytes.Buffer
	it, ok := t.tools[index]
	if !ok {
		callID := id
		if callID == "" {
			callID = newID("call_")
		}
		it = &streamItem{
			kind: "function_call", id: newID("fc_"), outputIndex: len(t.items),
			callID: callID, name: name,
		}
		t.items = append(t.items, it)
		t.tools[index] = it
		out.Write(t.event("response.output_item.added", map[string]any{
			"output_index": it.outputIndex,
			"item":         functionCallItem(it.id, it.callID, it.name, "", false),
		}))
	} else {
		if it.callID == "" && id != "" {
			it.callID = id
		}
		if it.name == "" && name != "" {
			it.name = name
		}
	}
	if args == "" {
		return out.Bytes()
	}
	it.args += args
	out.Write(t.event("response.function_call_arguments.delta", map[string]any{
		"item_id": it.id, "output_index": it.outputIndex, "delta": args,
	}))
	return out.Bytes()
}

// finalizeEvents 为每个已开 item 补齐 done 事件，并以终态 response 事件收尾。
func (t *StreamTranslator) finalizeEvents() []byte {
	if t.finalized {
		return nil
	}
	t.finalized = true
	var out bytes.Buffer
	output := make([]any, 0, len(t.items))
	for _, it := range t.items {
		switch it.kind {
		case "reasoning":
			if it.partAdded {
				out.Write(t.event("response.reasoning_summary_text.done", map[string]any{
					"item_id": it.id, "output_index": it.outputIndex, "summary_index": 0, "text": it.text,
				}))
				out.Write(t.event("response.reasoning_summary_part.done", map[string]any{
					"item_id": it.id, "output_index": it.outputIndex, "summary_index": 0,
					"part": map[string]any{"type": "summary_text", "text": it.text},
				}))
			}
			final := reasoningItem(it.id, it.text, true)
			out.Write(t.event("response.output_item.done", map[string]any{"output_index": it.outputIndex, "item": final}))
			output = append(output, final)
		case "message":
			if it.partAdded {
				out.Write(t.event("response.output_text.done", map[string]any{
					"item_id": it.id, "output_index": it.outputIndex, "content_index": 0, "text": it.text,
				}))
				out.Write(t.event("response.content_part.done", map[string]any{
					"item_id": it.id, "output_index": it.outputIndex, "content_index": 0,
					"part": map[string]any{"type": "output_text", "text": it.text, "annotations": []any{}},
				}))
			}
			final := messageItem(it.id, it.text, true)
			out.Write(t.event("response.output_item.done", map[string]any{"output_index": it.outputIndex, "item": final}))
			output = append(output, final)
		case "function_call":
			out.Write(t.event("response.function_call_arguments.done", map[string]any{
				"item_id": it.id, "output_index": it.outputIndex, "arguments": it.args,
			}))
			final := functionCallItem(it.id, it.callID, it.name, it.args, true)
			out.Write(t.event("response.output_item.done", map[string]any{"output_index": it.outputIndex, "item": final}))
			output = append(output, final)
		}
	}

	status, eventType := "completed", "response.completed"
	var incomplete any
	if t.failed {
		status, eventType = "failed", "response.failed"
	} else {
		switch t.finishReason {
		case "length":
			status, eventType = "incomplete", "response.incomplete"
			incomplete = map[string]any{"reason": "max_output_tokens"}
		case "content_filter":
			status, eventType = "incomplete", "response.incomplete"
			incomplete = map[string]any{"reason": "content_filter"}
		}
	}
	resp := t.baseResponse(status, output, incomplete)
	if t.failed {
		resp["error"] = map[string]any{"message": t.failure, "type": "api_error", "code": nil}
	}
	out.Write(t.event(eventType, map[string]any{"response": resp}))
	return out.Bytes()
}

// Finalize 在上游直接 EOF（没有 [DONE]）时补齐终态事件。
func (t *StreamTranslator) Finalize() []byte {
	var out bytes.Buffer
	out.Write(t.ensureStarted())
	out.Write(t.finalizeEvents())
	return out.Bytes()
}

// Done 报告上游是否已给出协议结束标记（[DONE] 或错误收口）。
func (t *StreamTranslator) Done() bool { return t.done }

// Failure 返回协议内错误信息（用于日志终态），空串表示正常。
func (t *StreamTranslator) Failure() string { return t.failure }

// Progress 是近似已输出 token 数：含可见内容增量的 chunk 记 1。
func (t *StreamTranslator) Progress() int { return t.progress }

// Usage 返回从 chunk.usage 提取的用量。
func (t *StreamTranslator) Usage() (prompt, completion, cacheHit *int) {
	return t.usage.Values()
}

func extractErrorMessage(raw json.RawMessage) string {
	var v struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(raw, &v) == nil && v.Message != "" {
		return v.Message
	}
	var s string
	if json.Unmarshal(raw, &s) == nil && s != "" {
		return s
	}
	return fmt.Sprintf("upstream error: %s", strings.TrimSpace(string(raw)))
}

// NativeStreamProcessor 是原生 Responses 流的旁路处理器：原样转发并识别
// 终态事件（response.completed / response.incomplete / response.failed），
// 同时提取用量与近似进度。它实现 relay 的流式处理器接口。
type NativeStreamProcessor struct {
	usage    ints
	progress int
	done     bool
	failure  string
}

type ints struct {
	prompt, completion, cacheHit *int
}

// Process 原样返回该行，只做旁路观测。
func (p *NativeStreamProcessor) Process(line []byte) []byte {
	payload := ssePayload(line)
	if len(payload) == 0 {
		return line
	}
	if bytes.Equal(payload, []byte("[DONE]")) {
		p.done = true
		return line
	}
	var ev struct {
		Type     string `json:"type"`
		Response *struct {
			Usage *struct {
				InputTokens        *int `json:"input_tokens"`
				OutputTokens       *int `json:"output_tokens"`
				InputTokensDetails *struct {
					CachedTokens *int `json:"cached_tokens"`
				} `json:"input_tokens_details"`
			} `json:"usage"`
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
		} `json:"response"`
	}
	if json.Unmarshal(payload, &ev) != nil {
		return line
	}
	switch ev.Type {
	case "response.output_text.delta", "response.reasoning_summary_text.delta", "response.function_call_arguments.delta":
		p.progress++
	case "response.completed", "response.incomplete":
		p.done = true
	case "response.failed":
		p.done = true
		if ev.Response != nil && ev.Response.Error != nil && ev.Response.Error.Message != "" {
			p.failure = ev.Response.Error.Message
		} else {
			p.failure = "upstream response failed"
		}
	}
	if ev.Response != nil && ev.Response.Usage != nil {
		p.usage.prompt = ev.Response.Usage.InputTokens
		p.usage.completion = ev.Response.Usage.OutputTokens
		if ev.Response.Usage.InputTokensDetails != nil {
			p.usage.cacheHit = ev.Response.Usage.InputTokensDetails.CachedTokens
		}
	}
	return line
}

func (p *NativeStreamProcessor) Done() bool       { return p.done }
func (p *NativeStreamProcessor) Finalize() []byte { return nil }
func (p *NativeStreamProcessor) Failure() string  { return p.failure }
func (p *NativeStreamProcessor) Progress() int    { return p.progress }
func (p *NativeStreamProcessor) Usage() (*int, *int, *int) {
	return p.usage.prompt, p.usage.completion, p.usage.cacheHit
}
