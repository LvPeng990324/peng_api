// Package responses 提供 OpenAI Responses API 与 Chat Completions API 之间的
// 纯函数翻译层：请求体翻译、非流式响应翻译、流式 SSE 事件状态机，以及原生
// Responses 响应/流式事件的用量与结束判定。不依赖 HTTP 与存储层，便于单测。
package responses

import (
	"encoding/json"
	"fmt"
	"strings"
)

// TranslateRequest 把 Responses API 请求体翻译成 Chat Completions 请求体。
// nativeOnly=true 表示请求含有翻译路径无法表达的字段（有状态串联、内置工具等），
// 只应交给声明了原生 Responses 的渠道；此时返回的 chat 可能是残缺的，
// 调用方在 nativeOnly 为真时不应使用它。
func TranslateRequest(in map[string]any) (chat map[string]any, nativeOnly bool, err error) {
	chat = map[string]any{}
	if model, ok := in["model"].(string); ok {
		chat["model"] = model
	}

	// 有状态串联依赖上游服务端存储，翻译路径无法复现
	if v, ok := in["previous_response_id"]; ok && v != nil && v != "" {
		nativeOnly = true
	}
	if v, ok := in["conversation"]; ok && v != nil && v != "" {
		nativeOnly = true
	}
	if v, _ := in["background"].(bool); v {
		nativeOnly = true
	}

	// stream 与流式用量开关
	if stream, ok := in["stream"].(bool); ok {
		chat["stream"] = stream
		if stream {
			chat["stream_options"] = map[string]any{"include_usage": true}
		}
	}

	messages := make([]any, 0, 4)
	if instr, ok := in["instructions"].(string); ok && strings.TrimSpace(instr) != "" {
		messages = append(messages, map[string]any{"role": "system", "content": instr})
	}

	input, hasInput := in["input"]
	if hasInput && input != nil {
		msgs, n, err := translateInput(input)
		if err != nil {
			return nil, false, err
		}
		nativeOnly = nativeOnly || n
		messages = append(messages, msgs...)
	} else if !nativeOnly {
		return nil, false, fmt.Errorf("input is required")
	}
	if len(messages) > 0 {
		chat["messages"] = messages
	}

	// 工具定义：仅支持 function 类型，其余视为上游原生能力
	if tv, ok := in["tools"]; ok && tv != nil {
		arr, ok := tv.([]any)
		if !ok {
			return nil, false, fmt.Errorf("tools must be an array")
		}
		outTools := make([]any, 0, len(arr))
		for _, item := range arr {
			t, ok := item.(map[string]any)
			if !ok {
				return nil, false, fmt.Errorf("tool must be an object")
			}
			typ, _ := t["type"].(string)
			switch typ {
			case "function":
				out, err := chatFunctionTool(t)
				if err != nil {
					return nil, false, err
				}
				outTools = append(outTools, out)
			case "namespace":
				// namespace 只是把一组 function 工具打包命名的容器（codex 的
				// goals / multi_agent / message_user 等）。chat 上游没有这种结构，
				// 但里面的工具本身完全表达得出：摊平成普通 function 工具。
				// 之前按「未知类型」处理会让请求被判成 nativeOnly 并把工具丢掉，
				// 纯 chat 渠道的映射会因此直接 400。
				inner, _ := t["tools"].([]any)
				for _, raw := range inner {
					it, ok := raw.(map[string]any)
					if !ok {
						return nil, false, fmt.Errorf("namespace tool must be an object")
					}
					if innerTyp, _ := it["type"].(string); innerTyp != "" && innerTyp != "function" {
						nativeOnly = true
						continue
					}
					out, err := chatFunctionTool(it)
					if err != nil {
						return nil, false, err
					}
					outTools = append(outTools, out)
				}
			default:
				// web_search / file_search / computer_use 这类服务端内置工具 chat
				// 上游表达不了：标记 nativeOnly，让调度层只挑声明了原生 Responses 的渠道。
				nativeOnly = true
			}
		}
		if len(outTools) > 0 {
			chat["tools"] = outTools
		}
	}

	if tc, ok := in["tool_choice"]; ok && tc != nil {
		switch v := tc.(type) {
		case string:
			switch v {
			case "auto", "none", "required":
				chat["tool_choice"] = v
			default:
				nativeOnly = true
			}
		case map[string]any:
			typ, _ := v["type"].(string)
			if typ != "function" {
				nativeOnly = true
				break
			}
			name, _ := v["name"].(string)
			if name == "" {
				return nil, false, fmt.Errorf("tool_choice function name is required")
			}
			chat["tool_choice"] = map[string]any{"type": "function", "function": map[string]any{"name": name}}
		default:
			return nil, false, fmt.Errorf("invalid tool_choice")
		}
	}

	if v, ok := in["parallel_tool_calls"].(bool); ok {
		chat["parallel_tool_calls"] = v
	}

	if v, ok := in["max_output_tokens"]; ok && v != nil {
		chat["max_tokens"] = v
	}

	if r, ok := in["reasoning"].(map[string]any); ok {
		if effort, ok := r["effort"].(string); ok && effort != "" {
			chat["reasoning_effort"] = effort
		}
	}

	if text, ok := in["text"].(map[string]any); ok {
		if format, ok := text["format"].(map[string]any); ok {
			rf, err := translateTextFormat(format)
			if err != nil {
				return nil, false, err
			}
			if rf != nil {
				chat["response_format"] = rf
			}
		}
	}

	// 与 chat 同名的标量采样参数直接透传
	for _, k := range []string{"temperature", "top_p", "top_k", "seed", "presence_penalty", "frequency_penalty", "user"} {
		if v, ok := in[k]; ok && v != nil {
			chat[k] = v
		}
	}

	return chat, nativeOnly, nil
}

// chatFunctionTool 把 Responses 的 function 工具定义转成 chat 的 tools 项。
func chatFunctionTool(t map[string]any) (map[string]any, error) {
	name, _ := t["name"].(string)
	if name == "" {
		return nil, fmt.Errorf("function tool name is required")
	}
	fn := map[string]any{"name": name}
	if v, ok := t["description"]; ok {
		fn["description"] = v
	}
	if v, ok := t["parameters"]; ok {
		fn["parameters"] = v
	}
	if v, ok := t["strict"]; ok {
		fn["strict"] = v
	}
	return map[string]any{"type": "function", "function": fn}, nil
}

// translateInput 把 Responses 的 input（字符串或 item 数组）转成 chat messages。
func translateInput(input any) ([]any, bool, error) {
	switch v := input.(type) {
	case string:
		return []any{map[string]any{"role": "user", "content": v}}, false, nil
	case []any:
		out := make([]any, 0, len(v))
		nativeOnly := false
		var pendingCalls []any // 连续 function_call 合并进同一条 assistant 消息
		pendingReasoning := "" // 待回填给 assistant 消息的推理原文
		flushCalls := func() {
			if len(pendingCalls) == 0 {
				return
			}
			msg := map[string]any{"role": "assistant", "content": nil, "tool_calls": pendingCalls}
			if pendingReasoning != "" {
				msg["reasoning_content"] = pendingReasoning
				pendingReasoning = ""
			}
			out = append(out, msg)
			pendingCalls = nil
		}
		for _, raw := range v {
			item, ok := raw.(map[string]any)
			if !ok {
				return nil, false, fmt.Errorf("input item must be an object")
			}
			typ, _ := item["type"].(string)
			switch typ {
			case "message":
				flushCalls()
				role, _ := item["role"].(string)
				if role == "" {
					return nil, false, fmt.Errorf("message item role is required")
				}
				if role == "developer" {
					role = "system"
				}
				content, err := translateMessageContent(item["content"])
				if err != nil {
					return nil, false, err
				}
				msg := map[string]any{"role": role, "content": content}
				if role == "assistant" && pendingReasoning != "" {
					msg["reasoning_content"] = pendingReasoning
					pendingReasoning = ""
				}
				out = append(out, msg)
			case "function_call":
				callID, _ := item["call_id"].(string)
				name, _ := item["name"].(string)
				if callID == "" {
					callID, _ = item["id"].(string)
				}
				if callID == "" || name == "" {
					return nil, false, fmt.Errorf("function_call item requires call_id and name")
				}
				args, _ := item["arguments"].(string)
				pendingCalls = append(pendingCalls, map[string]any{
					"id": callID, "type": "function",
					"function": map[string]any{"name": name, "arguments": args},
				})
			case "function_call_output":
				flushCalls()
				callID, _ := item["call_id"].(string)
				if callID == "" {
					return nil, false, fmt.Errorf("function_call_output item requires call_id")
				}
				out = append(out, map[string]any{
					"role": "tool", "tool_call_id": callID, "content": stringifyOutput(item["output"]),
				})
			case "reasoning":
				// thinking 上游（DeepSeek 等）要求把推理原文随 assistant 消息一起回传
				// （chat 侧字段 reasoning_content）。以前直接跳过，多轮请求会被上游
				// 以「reasoning_content must be passed back」拒掉。
				if text := reasoningText(item); text != "" {
					attached := false
					if n := len(out); n > 0 {
						if prev, ok := out[n-1].(map[string]any); ok && prev["role"] == "assistant" {
							if _, has := prev["reasoning_content"]; !has {
								prev["reasoning_content"] = text
								attached = true
							}
						}
					}
					if !attached {
						pendingReasoning = text
					}
				}
			case "item_reference":
				nativeOnly = true
			default:
				return nil, false, fmt.Errorf("unsupported input item type: %q", typ)
			}
		}
		flushCalls()
		return out, nativeOnly, nil
	default:
		return nil, false, fmt.Errorf("input must be a string or an array")
	}
}

// reasoningText 取出一条 reasoning item 的推理原文：优先 content 里的
// reasoning_text 分片，没有就退回 summary 里的摘要文本。
func reasoningText(item map[string]any) string {
	var b strings.Builder
	appendParts := func(v any) {
		parts, _ := v.([]any)
		for _, raw := range parts {
			part, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			if s, ok := part["text"].(string); ok && s != "" {
				b.WriteString(s)
			}
		}
	}
	appendParts(item["content"])
	if b.Len() == 0 {
		appendParts(item["summary"])
	}
	return b.String()
}

func translateMessageContent(content any) (any, error) {
	switch v := content.(type) {
	case nil:
		return "", nil
	case string:
		return v, nil
	case []any:
		parts := make([]any, 0, len(v))
		texts := make([]string, 0, len(v))
		hasImage := false
		for _, raw := range v {
			part, ok := raw.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("content part must be an object")
			}
			typ, _ := part["type"].(string)
			switch typ {
			case "input_text", "output_text", "text":
				s, _ := part["text"].(string)
				texts = append(texts, s)
				parts = append(parts, map[string]any{"type": "text", "text": s})
			case "input_image":
				img, err := translateImage(part)
				if err != nil {
					return nil, err
				}
				hasImage = true
				parts = append(parts, img)
			default:
				return nil, fmt.Errorf("unsupported content part type: %q", typ)
			}
		}
		if !hasImage {
			// 纯文本用字符串，兼容只接受 string content 的上游
			return strings.Join(texts, "\n"), nil
		}
		return parts, nil
	default:
		return nil, fmt.Errorf("invalid message content")
	}
}

func translateImage(part map[string]any) (map[string]any, error) {
	detail, _ := part["detail"].(string)
	switch u := part["image_url"].(type) {
	case string:
		if u == "" {
			return nil, fmt.Errorf("input_image image_url is required")
		}
		obj := map[string]any{"url": u}
		if detail != "" {
			obj["detail"] = detail
		}
		return map[string]any{"type": "image_url", "image_url": obj}, nil
	case map[string]any:
		url, _ := u["url"].(string)
		if url == "" {
			return nil, fmt.Errorf("input_image image_url is required")
		}
		obj := map[string]any{"url": url}
		if d, ok := u["detail"].(string); ok && d != "" {
			obj["detail"] = d
		} else if detail != "" {
			obj["detail"] = detail
		}
		return map[string]any{"type": "image_url", "image_url": obj}, nil
	default:
		return nil, fmt.Errorf("input_image requires image_url (file_id is not supported)")
	}
}

func stringifyOutput(v any) string {
	switch s := v.(type) {
	case nil:
		return ""
	case string:
		return s
	default:
		b, err := json.Marshal(s)
		if err != nil {
			return fmt.Sprint(s)
		}
		return string(b)
	}
}

func translateTextFormat(format map[string]any) (map[string]any, error) {
	typ, _ := format["type"].(string)
	switch typ {
	case "", "text":
		return nil, nil
	case "json_object":
		return map[string]any{"type": "json_object"}, nil
	case "json_schema":
		js := map[string]any{}
		if name, ok := format["name"].(string); ok {
			js["name"] = name
		}
		if schema, ok := format["schema"]; ok {
			js["schema"] = schema
		}
		if strict, ok := format["strict"]; ok {
			js["strict"] = strict
		}
		if desc, ok := format["description"]; ok {
			js["description"] = desc
		}
		return map[string]any{"type": "json_schema", "json_schema": js}, nil
	default:
		return nil, fmt.Errorf("unsupported text.format type: %q", typ)
	}
}
