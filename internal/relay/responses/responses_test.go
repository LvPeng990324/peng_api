package responses

import (
	"encoding/json"
	"strings"
	"testing"
)

func decodeEvents(t *testing.T, s string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, block := range strings.Split(s, "\n\n") {
		block = strings.TrimSpace(block)
		if block == "" {
			continue
		}
		var dataLine string
		var eventName string
		for _, line := range strings.Split(block, "\n") {
			if strings.HasPrefix(line, "event: ") {
				eventName = strings.TrimPrefix(line, "event: ")
			}
			if strings.HasPrefix(line, "data: ") {
				dataLine = strings.TrimPrefix(line, "data: ")
			}
		}
		if dataLine == "" {
			t.Fatalf("sse block without data line: %q", block)
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(dataLine), &m); err != nil {
			t.Fatalf("bad event json %q: %v", dataLine, err)
		}
		if m["type"] != eventName {
			t.Errorf("event name %q != data.type %v", eventName, m["type"])
		}
		out = append(out, m)
	}
	return out
}

func eventTypes(events []map[string]any) []string {
	types := make([]string, 0, len(events))
	for _, e := range events {
		types = append(types, e["type"].(string))
	}
	return types
}

func containsType(events []map[string]any, typ string) bool {
	for _, e := range events {
		if e["type"] == typ {
			return true
		}
	}
	return false
}

func TestTranslateRequestBasic(t *testing.T) {
	in := map[string]any{
		"model":             "glm-5",
		"instructions":      "be brief",
		"input":             "ping",
		"stream":            true,
		"max_output_tokens": float64(128),
		"temperature":       0.5,
		"reasoning":         map[string]any{"effort": "high"},
		"tool_choice":       "auto",
		"tools": []any{map[string]any{
			"type": "function", "name": "get_weather", "description": "d",
			"parameters": map[string]any{"type": "object"},
		}},
		"text": map[string]any{"format": map[string]any{
			"type": "json_schema", "name": "out", "schema": map[string]any{"type": "object"}, "strict": true,
		}},
	}
	chat, nativeOnly, err := TranslateRequest(in)
	if err != nil {
		t.Fatalf("TranslateRequest: %v", err)
	}
	if nativeOnly {
		t.Error("plain request must not be nativeOnly")
	}
	if chat["model"] != "glm-5" || chat["stream"] != true || chat["max_tokens"] != float64(128) ||
		chat["temperature"] != 0.5 || chat["reasoning_effort"] != "high" || chat["tool_choice"] != "auto" {
		t.Errorf("unexpected chat fields: %v", chat)
	}
	so, _ := chat["stream_options"].(map[string]any)
	if so["include_usage"] != true {
		t.Errorf("stream_options missing include_usage: %v", chat["stream_options"])
	}
	msgs := chat["messages"].([]any)
	if len(msgs) != 2 {
		t.Fatalf("messages = %v", msgs)
	}
	sys := msgs[0].(map[string]any)
	user := msgs[1].(map[string]any)
	if sys["role"] != "system" || sys["content"] != "be brief" {
		t.Errorf("system message: %v", sys)
	}
	if user["role"] != "user" || user["content"] != "ping" {
		t.Errorf("user message: %v", user)
	}
	tools := chat["tools"].([]any)
	fn := tools[0].(map[string]any)["function"].(map[string]any)
	if fn["name"] != "get_weather" || fn["description"] != "d" {
		t.Errorf("tool translation: %v", tools)
	}
	rf := chat["response_format"].(map[string]any)
	if rf["type"] != "json_schema" {
		t.Errorf("response_format: %v", rf)
	}
	js := rf["json_schema"].(map[string]any)
	if js["name"] != "out" || js["strict"] != true {
		t.Errorf("json_schema: %v", js)
	}
}

func TestTranslateRequestInputItems(t *testing.T) {
	in := map[string]any{
		"model": "m",
		"input": []any{
			map[string]any{"type": "message", "role": "developer", "content": "dev rule"},
			map[string]any{"type": "message", "role": "user", "content": []any{
				map[string]any{"type": "input_text", "text": "hello"},
				map[string]any{"type": "input_text", "text": "world"},
			}},
			map[string]any{"type": "function_call", "call_id": "call_a", "name": "f1", "arguments": `{"x":1}`},
			map[string]any{"type": "function_call", "call_id": "call_b", "name": "f2", "arguments": `{}`},
			map[string]any{"type": "function_call_output", "call_id": "call_a", "output": "ok"},
			map[string]any{"type": "function_call_output", "call_id": "call_b", "output": map[string]any{"v": 2}},
			map[string]any{"type": "reasoning", "summary": []any{}},
		},
	}
	chat, _, err := TranslateRequest(in)
	if err != nil {
		t.Fatalf("TranslateRequest: %v", err)
	}
	msgs := chat["messages"].([]any)
	if len(msgs) != 5 {
		t.Fatalf("messages = %d: %v", len(msgs), msgs)
	}
	dev := msgs[0].(map[string]any)
	if dev["role"] != "system" || dev["content"] != "dev rule" {
		t.Errorf("developer should map to system: %v", dev)
	}
	user := msgs[1].(map[string]any)
	if user["content"] != "hello\nworld" {
		t.Errorf("user content = %v", user["content"])
	}
	asst := msgs[2].(map[string]any)
	calls := asst["tool_calls"].([]any)
	if asst["role"] != "assistant" || len(calls) != 2 {
		t.Errorf("assistant tool_calls: %v", asst)
	}
	if calls[0].(map[string]any)["id"] != "call_a" {
		t.Errorf("tool call id: %v", calls[0])
	}
	tool1 := msgs[3].(map[string]any)
	tool2 := msgs[4].(map[string]any)
	if tool1["role"] != "tool" || tool1["tool_call_id"] != "call_a" || tool1["content"] != "ok" {
		t.Errorf("tool message 1: %v", tool1)
	}
	if tool2["content"] != `{"v":2}` {
		t.Errorf("structured tool output should be stringified: %v", tool2)
	}
}

func TestTranslateRequestImageContent(t *testing.T) {
	chat, _, err := TranslateRequest(map[string]any{
		"model": "m",
		"input": []any{map[string]any{"type": "message", "role": "user", "content": []any{
			map[string]any{"type": "input_text", "text": "what"},
			map[string]any{"type": "input_image", "image_url": "data:image/png;base64,xx"},
		}}},
	})
	if err != nil {
		t.Fatalf("TranslateRequest: %v", err)
	}
	content := chat["messages"].([]any)[0].(map[string]any)["content"].([]any)
	if len(content) != 2 {
		t.Fatalf("content parts = %v", content)
	}
	img := content[1].(map[string]any)
	if img["type"] != "image_url" || img["image_url"].(map[string]any)["url"] != "data:image/png;base64,xx" {
		t.Errorf("image part: %v", img)
	}
}

func TestTranslateRequestNativeOnly(t *testing.T) {
	cases := []struct {
		name string
		body map[string]any
	}{
		{"previous_response_id", map[string]any{"model": "m", "input": "hi", "previous_response_id": "resp_1"}},
		{"conversation", map[string]any{"model": "m", "input": "hi", "conversation": "conv_1"}},
		{"background", map[string]any{"model": "m", "input": "hi", "background": true}},
		{"builtin tool", map[string]any{"model": "m", "input": "hi",
			"tools": []any{map[string]any{"type": "web_search"}}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, nativeOnly, err := TranslateRequest(tc.body)
			if err != nil {
				t.Fatalf("TranslateRequest: %v", err)
			}
			if !nativeOnly {
				t.Errorf("%s should mark nativeOnly", tc.name)
			}
		})
	}
}

func TestTranslateRequestErrors(t *testing.T) {
	cases := []struct {
		name string
		body map[string]any
	}{
		{"missing input", map[string]any{"model": "m"}},
		{"bad input type", map[string]any{"model": "m", "input": 3}},
		{"unknown item", map[string]any{"model": "m", "input": []any{map[string]any{"type": "weird"}}}},
		{"bad part", map[string]any{"model": "m", "input": []any{map[string]any{
			"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_file"}},
		}}}},
		{"tool missing name", map[string]any{"model": "m", "input": "hi",
			"tools": []any{map[string]any{"type": "function"}}}},
		{"bad format", map[string]any{"model": "m", "input": "hi",
			"text": map[string]any{"format": map[string]any{"type": "xml"}}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, err := TranslateRequest(tc.body); err == nil {
				t.Errorf("%s should error", tc.name)
			}
		})
	}
}

func TestTranslateResponseNonStream(t *testing.T) {
	chat := `{
		"id":"chatcmpl-1","model":"glm-5",
		"choices":[{"message":{
			"content":"answer",
			"reasoning_content":"think",
			"tool_calls":[{"id":"call_1","type":"function","function":{"name":"f","arguments":"{}"}}]
		},"finish_reason":"length"}],
		"usage":{"prompt_tokens":10,"completion_tokens":5,"prompt_tokens_details":{"cached_tokens":3}}
	}`
	out, err := TranslateResponse([]byte(chat), "glm-5.3")
	if err != nil {
		t.Fatalf("TranslateResponse: %v", err)
	}
	var resp map[string]any
	if err := json.Unmarshal(out, &resp); err != nil {
		t.Fatalf("bad json: %v", err)
	}
	if !strings.HasPrefix(resp["id"].(string), "resp_") || resp["object"] != "response" {
		t.Errorf("response envelope: %v", resp)
	}
	if resp["model"] != "glm-5.3" || resp["status"] != "incomplete" {
		t.Errorf("status/model: %v %v", resp["status"], resp["model"])
	}
	if resp["incomplete_details"].(map[string]any)["reason"] != "max_output_tokens" {
		t.Errorf("incomplete_details: %v", resp["incomplete_details"])
	}
	output := resp["output"].([]any)
	if len(output) != 3 {
		t.Fatalf("output = %v", output)
	}
	if output[0].(map[string]any)["type"] != "reasoning" {
		t.Errorf("first item should be reasoning: %v", output[0])
	}
	msg := output[1].(map[string]any)
	if msg["type"] != "message" {
		t.Errorf("second item should be message: %v", msg)
	}
	part := msg["content"].([]any)[0].(map[string]any)
	if part["text"] != "answer" {
		t.Errorf("message text: %v", part)
	}
	fc := output[2].(map[string]any)
	if fc["type"] != "function_call" || fc["call_id"] != "call_1" || fc["name"] != "f" {
		t.Errorf("function_call item: %v", fc)
	}
	usage := resp["usage"].(map[string]any)
	if usage["input_tokens"] != float64(10) || usage["output_tokens"] != float64(5) ||
		usage["input_tokens_details"].(map[string]any)["cached_tokens"] != float64(3) {
		t.Errorf("usage: %v", usage)
	}
	if resp["output_text"] != "answer" {
		t.Errorf("output_text = %v", resp["output_text"])
	}
}

func TestStreamTranslatorTextEvents(t *testing.T) {
	tr := NewStreamTranslator("glm-5.3")
	lines := []string{
		`data: {"choices":[{"delta":{"content":"你"}}]}` + "\n",
		`data: {"choices":[{"delta":{"content":"好"}}]}` + "\n",
		`data: {"choices":[{"delta":{},"finish_reason":"stop"}]}` + "\n",
		`data: {"choices":[],"usage":{"prompt_tokens":4,"completion_tokens":2,"prompt_tokens_details":{"cached_tokens":1}}}` + "\n",
		`data: [DONE]` + "\n",
	}
	var out strings.Builder
	for i, line := range lines {
		out.Write(tr.Process([]byte(line)))
		if i < len(lines)-1 && tr.Done() {
			t.Errorf("must not be done before [DONE]")
		}
	}
	if !tr.Done() {
		t.Fatal("should be done after [DONE]")
	}
	events := decodeEvents(t, out.String())
	types := eventTypes(events)
	for _, want := range []string{
		"response.created", "response.in_progress",
		"response.output_item.added", "response.content_part.added",
		"response.output_text.delta", "response.output_text.done",
		"response.content_part.done", "response.output_item.done", "response.completed",
	} {
		if !containsType(events, want) {
			t.Errorf("missing event %s in %v", want, types)
		}
	}
	if strings.Contains(out.String(), "[DONE]") {
		t.Error("translated stream must not forward [DONE]")
	}
	// 两个 delta 事件
	deltas := 0
	for _, e := range events {
		if e["type"] == "response.output_text.delta" {
			deltas++
		}
	}
	if deltas != 2 {
		t.Errorf("expected 2 content deltas, got %d", deltas)
	}
	last := events[len(events)-1]
	resp := last["response"].(map[string]any)
	if resp["status"] != "completed" || resp["model"] != "glm-5.3" {
		t.Errorf("final response: %v", resp)
	}
	if resp["output_text"] != "你好" {
		t.Errorf("output_text = %v", resp["output_text"])
	}
	usage := resp["usage"].(map[string]any)
	if usage["input_tokens"] != float64(4) || usage["output_tokens"] != float64(2) {
		t.Errorf("usage: %v", usage)
	}
	if resp["output"].([]any)[0].(map[string]any)["type"] != "message" {
		t.Errorf("final output: %v", resp["output"])
	}
	p, c, h := tr.Usage()
	if p == nil || *p != 4 || c == nil || *c != 2 || h == nil || *h != 1 {
		t.Errorf("Usage(): %v %v %v", p, c, h)
	}
	if tr.Progress() != 2 {
		t.Errorf("progress = %d, want 2", tr.Progress())
	}
	// sequence_number 严格递增
	for i, e := range events {
		if int(e["sequence_number"].(float64)) != i {
			t.Errorf("sequence_number at %d = %v", i, e["sequence_number"])
		}
	}
}

func TestStreamTranslatorReasoningAndTools(t *testing.T) {
	tr := NewStreamTranslator("m")
	lines := []string{
		`data: {"choices":[{"delta":{"reasoning_content":"想"}}]}`,
		`data: {"choices":[{"delta":{"reasoning_content":"法"}}]}`,
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"f","arguments":""}}]}}]}`,
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"a\":"}}]}}]}`,
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"1}"}}]}}]}`,
		`data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
		`data: [DONE]`,
	}
	var out strings.Builder
	for _, line := range lines {
		out.Write(tr.Process([]byte(line + "\n")))
	}
	events := decodeEvents(t, out.String())
	for _, want := range []string{
		"response.reasoning_summary_part.added",
		"response.reasoning_summary_text.delta",
		"response.reasoning_summary_text.done",
		"response.output_item.added",
		"response.function_call_arguments.delta",
		"response.function_call_arguments.done",
		"response.completed",
	} {
		if !containsType(events, want) {
			t.Errorf("missing event %s in %v", want, eventTypes(events))
		}
	}
	final := events[len(events)-1]["response"].(map[string]any)
	if final["status"] != "completed" {
		t.Errorf("status: %v", final["status"])
	}
	output := final["output"].([]any)
	if len(output) != 2 {
		t.Fatalf("output = %v", output)
	}
	reasoning := output[0].(map[string]any)
	if reasoning["type"] != "reasoning" || reasoning["summary"].([]any)[0].(map[string]any)["text"] != "想法" {
		t.Errorf("reasoning item: %v", reasoning)
	}
	fc := output[1].(map[string]any)
	if fc["type"] != "function_call" || fc["call_id"] != "call_1" || fc["name"] != "f" || fc["arguments"] != `{"a":1}` {
		t.Errorf("function_call item: %v", fc)
	}
}

func TestStreamTranslatorFinalizeWithoutDone(t *testing.T) {
	tr := NewStreamTranslator("m")
	if out := tr.Process([]byte(`data: {"choices":[{"delta":{"content":"x"}}]}`)); len(out) == 0 {
		t.Fatal("expected events")
	}
	tail := tr.Finalize()
	events := decodeEvents(t, string(tail))
	if !containsType(events, "response.completed") {
		t.Errorf("EOF without [DONE] must still emit response.completed: %v", eventTypes(events))
	}
	if again := tr.Finalize(); len(again) != 0 {
		t.Error("Finalize must be idempotent")
	}
}

func TestStreamTranslatorUpstreamErrorChunk(t *testing.T) {
	tr := NewStreamTranslator("m")
	out := tr.Process([]byte(`data: {"error":{"message":"boom"}}` + "\n"))
	if !tr.Done() || tr.Failure() != "boom" {
		t.Errorf("done=%v failure=%q", tr.Done(), tr.Failure())
	}
	events := decodeEvents(t, string(out))
	if !containsType(events, "response.failed") {
		t.Errorf("expected response.failed: %v", eventTypes(events))
	}
}

func TestNativeStreamProcessor(t *testing.T) {
	p := &NativeStreamProcessor{}
	lines := []string{
		"event: response.created\ndata: {\"type\":\"response.created\",\"response\":{}}\n\n",
		"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"a\"}\n\n",
		"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":7,\"output_tokens\":2,\"input_tokens_details\":{\"cached_tokens\":1}}}}\n\n",
	}
	for i, block := range lines {
		// 泵按行喂给处理器，这里同样逐行调用
		for _, line := range strings.SplitAfter(block, "\n") {
			if line == "" {
				continue
			}
			if got := p.Process([]byte(line)); string(got) != line {
				t.Errorf("native processor must pass line unchanged: %q -> %q", line, got)
			}
		}
		if i < len(lines)-1 && p.Done() {
			t.Errorf("done too early at line %d", i)
		}
	}
	if !p.Done() || p.Failure() != "" {
		t.Errorf("done=%v failure=%q", p.Done(), p.Failure())
	}
	pr, c, h := p.Usage()
	if pr == nil || *pr != 7 || c == nil || *c != 2 || h == nil || *h != 1 {
		t.Errorf("usage: %v %v %v", pr, c, h)
	}
	if p.Progress() != 1 {
		t.Errorf("progress = %d", p.Progress())
	}

	failed := &NativeStreamProcessor{}
	failed.Process([]byte("data: {\"type\":\"response.failed\",\"response\":{\"error\":{\"message\":\"bad\"}}}\n"))
	if !failed.Done() || failed.Failure() != "bad" {
		t.Errorf("failed event: done=%v failure=%q", failed.Done(), failed.Failure())
	}
}

func TestParseUsageResponses(t *testing.T) {
	p, c, h := ParseUsage([]byte(`{"usage":{"input_tokens":9,"output_tokens":3,"input_tokens_details":{"cached_tokens":4}}}`))
	if p == nil || *p != 9 || c == nil || *c != 3 || h == nil || *h != 4 {
		t.Errorf("usage parse: %v %v %v", p, c, h)
	}
	p, c, h = ParseUsage([]byte(`{"id":"x"}`))
	if p != nil || c != nil || h != nil {
		t.Error("missing usage should return nils")
	}
}

func TestTranslateRequestNamespaceToolsFlattened(t *testing.T) {
	body := map[string]any{
		"model": "m", "input": "hi",
		"tools": []any{
			map[string]any{"type": "function", "name": "exec_command", "parameters": map[string]any{"type": "object"}},
			map[string]any{"type": "namespace", "name": "goals", "tools": []any{
				map[string]any{"type": "function", "name": "create_goal", "parameters": map[string]any{"type": "object"}},
				map[string]any{"type": "function", "name": "update_goal", "description": "d"},
			}},
		},
	}
	chat, nativeOnly, err := TranslateRequest(body)
	if err != nil {
		t.Fatalf("TranslateRequest: %v", err)
	}
	if nativeOnly {
		t.Errorf("namespace tools are translatable, request must not be nativeOnly")
	}
	tools, _ := chat["tools"].([]any)
	if len(tools) != 3 {
		t.Fatalf("want 3 flattened function tools, got %d: %v", len(tools), tools)
	}
	names := make([]string, 0, len(tools))
	for _, raw := range tools {
		tool, _ := raw.(map[string]any)
		fn, _ := tool["function"].(map[string]any)
		if tool["type"] != "function" {
			t.Errorf("flattened tool type = %v", tool["type"])
		}
		names = append(names, fn["name"].(string))
	}
	want := []string{"exec_command", "create_goal", "update_goal"}
	for i, w := range want {
		if names[i] != w {
			t.Errorf("tool[%d] name = %q, want %q (all=%v)", i, names[i], w, names)
		}
	}
}

func TestTranslateRequestReasoningBecomesReasoningContent(t *testing.T) {
	cases := []struct {
		name string
		item map[string]any
		want string
	}{
		{"summary", map[string]any{"type": "reasoning", "summary": []any{
			map[string]any{"type": "summary_text", "text": "先想一下"},
		}}, "先想一下"},
		{"content", map[string]any{"type": "reasoning", "content": []any{
			map[string]any{"type": "reasoning_text", "text": "推理原文"},
		}}, "推理原文"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := map[string]any{"model": "m", "input": []any{
				map[string]any{"type": "message", "role": "user", "content": "hi"},
				tc.item,
				map[string]any{"type": "message", "role": "assistant", "content": []any{
					map[string]any{"type": "output_text", "text": "hello"},
				}},
			}}
			chat, _, err := TranslateRequest(body)
			if err != nil {
				t.Fatalf("TranslateRequest: %v", err)
			}
			msgs, _ := chat["messages"].([]any)
			last, _ := msgs[len(msgs)-1].(map[string]any)
			if last["role"] != "assistant" {
				t.Fatalf("last message role = %v", last["role"])
			}
			if got, _ := last["reasoning_content"].(string); got != tc.want {
				t.Errorf("reasoning_content = %q, want %q (msgs=%v)", got, tc.want, msgs)
			}
		})
	}
}

func TestTranslateRequestReasoningAttachesToToolCallMessage(t *testing.T) {
	body := map[string]any{"model": "m", "input": []any{
		map[string]any{"type": "message", "role": "user", "content": "hi"},
		map[string]any{"type": "reasoning", "summary": []any{map[string]any{"type": "summary_text", "text": "要调工具"}}},
		map[string]any{"type": "function_call", "call_id": "c1", "name": "exec_command", "arguments": "{}"},
		map[string]any{"type": "function_call_output", "call_id": "c1", "output": "ok"},
	}}
	chat, _, err := TranslateRequest(body)
	if err != nil {
		t.Fatalf("TranslateRequest: %v", err)
	}
	msgs, _ := chat["messages"].([]any)
	var assistant map[string]any
	for _, raw := range msgs {
		if m, ok := raw.(map[string]any); ok && m["role"] == "assistant" {
			assistant = m
		}
	}
	if assistant == nil {
		t.Fatalf("no assistant message built: %v", msgs)
	}
	if got, _ := assistant["reasoning_content"].(string); got != "要调工具" {
		t.Errorf("assistant reasoning_content = %q, want 要调工具", got)
	}
}
