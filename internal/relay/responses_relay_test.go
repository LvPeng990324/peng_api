package relay

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"pengapi/internal/store"
)

func TestResponsesTranslatedNonStream(t *testing.T) {
	var gotPath string
	up := newFakeUpstream(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{
			"id":"chatcmpl-1","model":"m1-up",
			"choices":[{"message":{"role":"assistant","content":"pong","reasoning_content":"th"},"finish_reason":"stop"}],
			"usage":{"prompt_tokens":5,"completion_tokens":2,"prompt_tokens_details":{"cached_tokens":1}}
		}`)
	})
	defer up.close()

	env := newTestEnv(t, 5*time.Second)
	_, m := env.addModel(t, "chat-ch", up.url(), "m1-up")
	mp, err := env.st.CreateMapping(context.Background(), store.MappingInput{
		Name: "m1", ModelIDs: []int64{m.ID},
		ParameterOverrides: map[string]any{
			"reasoning_effort": map[string]any{"when": "none", "set": "high"},
			"temperature":      0.3,
			"max_tokens":       99,
		},
	})
	if err != nil {
		t.Fatalf("CreateMapping: %v", err)
	}
	_ = mp

	resp := env.responses(t, `{
		"model":"m1","instructions":"be brief","input":[
			{"type":"message","role":"user","content":[{"type":"input_text","text":"ping"}]}
		],
		"max_output_tokens":20,"reasoning":{"effort":"none"}
	}`)
	body := readBody(t, resp)
	if resp.StatusCode != 200 {
		t.Fatalf("status=%d body=%s", resp.StatusCode, body)
	}
	if gotPath != "/chat/completions" {
		t.Errorf("non-native channel must use chat endpoint, got %q", gotPath)
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatalf("response not json: %s", body)
	}
	if out["object"] != "response" || out["status"] != "completed" || out["model"] != "m1" {
		t.Errorf("response envelope: %v", out)
	}
	output := out["output"].([]any)
	if len(output) != 2 || output[0].(map[string]any)["type"] != "reasoning" ||
		output[1].(map[string]any)["type"] != "message" {
		t.Errorf("output: %v", output)
	}
	if out["output_text"] != "pong" {
		t.Errorf("output_text=%v", out["output_text"])
	}

	// 上游收到的是翻译后的 chat 请求，且覆盖规则生效
	upBody := up.lastBody()
	for _, want := range []string{
		`"model":"m1-up"`, `"role":"system"`, `"content":"be brief"`, `"role":"user"`,
		`"reasoning_effort":"high"`, `"temperature":0.3`, `"max_tokens":99`,
	} {
		if !strings.Contains(upBody, want) {
			t.Errorf("upstream chat body missing %s: %s", want, upBody)
		}
	}

	// 日志记录原始请求模型、实际模型与用量
	logs, total, _ := env.st.ListLogs(context.Background(), store.LogFilter{Page: 1, Size: 10})
	if total != 1 {
		t.Fatalf("logs = %d", total)
	}
	l := logs[0]
	if l.ModelRequested != "m1" || l.ModelActual != "m1-up" || l.Status != "success" {
		t.Errorf("log: %+v", l)
	}
	if l.PromptTokens == nil || *l.PromptTokens != 5 || l.CompletionTokens == nil || *l.CompletionTokens != 2 {
		t.Errorf("log usage: %+v", l)
	}
	detail, err := env.st.GetLog(context.Background(), l.ID)
	if err != nil || detail == nil {
		t.Fatalf("GetLog: %v", err)
	}
	if !strings.Contains(detail.ResponseBody, `"object":"response"`) {
		t.Errorf("log response body should be client-facing responses object: %s", detail.ResponseBody)
	}
}

func TestResponsesNativePassthrough(t *testing.T) {
	var gotPath, gotAuth string
	up := newFakeUpstream(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"id":"resp_up","object":"response","status":"completed","output":[],"output_text":"native",
			"usage":{"input_tokens":8,"output_tokens":3,"input_tokens_details":{"cached_tokens":2}}}`)
	})
	defer up.close()

	env := newTestEnv(t, 5*time.Second)
	ch, m := env.addModel(t, "native-ch", up.url(), "m1-up")
	env.markNative(t, ch)
	_, err := env.st.CreateMapping(context.Background(), store.MappingInput{
		Name: "m1", ModelIDs: []int64{m.ID},
		ParameterOverrides: map[string]any{
			"reasoning_effort": map[string]any{"when": "none", "set": "high"},
			"max_tokens":       77,
		},
	})
	if err != nil {
		t.Fatalf("CreateMapping: %v", err)
	}

	resp := env.responses(t, `{
		"model":"m1","input":"ping","previous_response_id":"resp_prev",
		"reasoning":{"effort":"none"},"store":false
	}`)
	body := readBody(t, resp)
	if resp.StatusCode != 200 || !strings.Contains(body, `"id":"resp_up"`) {
		t.Fatalf("status=%d body=%s", resp.StatusCode, body)
	}
	if gotPath != "/responses" || gotAuth != "Bearer upkey" {
		t.Errorf("native call path=%q auth=%q", gotPath, gotAuth)
	}
	var upReq map[string]any
	if err := json.Unmarshal([]byte(up.lastBody()), &upReq); err != nil {
		t.Fatalf("upstream body: %v", err)
	}
	if upReq["model"] != "m1-up" || upReq["previous_response_id"] != "resp_prev" || upReq["store"] != false {
		t.Errorf("native body not preserved/replaced correctly: %v", upReq)
	}
	reasoning := upReq["reasoning"].(map[string]any)
	if reasoning["effort"] != "high" {
		t.Errorf("reasoning_effort override should map to reasoning.effort: %v", reasoning)
	}
	if upReq["max_output_tokens"] != float64(77) {
		t.Errorf("max_tokens override should map to max_output_tokens: %v", upReq["max_output_tokens"])
	}

	logs, total, _ := env.st.ListLogs(context.Background(), store.LogFilter{Page: 1, Size: 10})
	if total != 1 {
		t.Fatalf("logs = %d", total)
	}
	if logs[0].PromptTokens == nil || *logs[0].PromptTokens != 8 || *logs[0].CompletionTokens != 3 {
		t.Errorf("native usage not logged: %+v", logs[0])
	}
	detail, err := env.st.GetLog(context.Background(), logs[0].ID)
	if err != nil || detail == nil {
		t.Fatalf("GetLog: %v", err)
	}
	if !strings.Contains(detail.ResponseBody, `"id":"resp_up"`) {
		t.Errorf("native response body not logged: %s", detail.ResponseBody)
	}
}

func TestResponsesNativeFailoverToTranslated(t *testing.T) {
	var nativeHits, chatHits atomic.Int64
	native := newFakeUpstream(func(w http.ResponseWriter, r *http.Request) {
		nativeHits.Add(1)
		if r.URL.Path != "/responses" {
			t.Errorf("native channel called %s", r.URL.Path)
		}
		w.WriteHeader(500)
		io.WriteString(w, `{"error":"boom"}`)
	})
	defer native.close()
	chat := newFakeUpstream(func(w http.ResponseWriter, r *http.Request) {
		chatHits.Add(1)
		if r.URL.Path != "/chat/completions" {
			t.Errorf("chat channel called %s", r.URL.Path)
		}
		io.WriteString(w, `{"choices":[{"message":{"content":"fallback"},"finish_reason":"stop"}]}`)
	})
	defer chat.close()

	env := newTestEnv(t, 5*time.Second)
	nch, nm := env.addModel(t, "native", native.url(), "m-native")
	env.markNative(t, nch)
	_, cm := env.addModel(t, "chat", chat.url(), "m-chat")
	env.addMapping(t, "m1", nm.ID, cm.ID)

	resp := env.responses(t, `{"model":"m1","input":"ping"}`)
	body := readBody(t, resp)
	if resp.StatusCode != 200 || !strings.Contains(body, "fallback") {
		t.Fatalf("should failover from native to translated: %d %s", resp.StatusCode, body)
	}
	if nativeHits.Load() != 1 || chatHits.Load() != 1 {
		t.Errorf("hits native=%d chat=%d", nativeHits.Load(), chatHits.Load())
	}
	_, total, _ := env.st.ListLogs(context.Background(), store.LogFilter{Page: 1, Size: 10})
	if total != 2 {
		t.Fatalf("expected 2 attempt logs, got %d", total)
	}
}

func TestResponsesNativeOnlyFiltersCandidates(t *testing.T) {
	var chatHits, nativeHits atomic.Int64
	chat := newFakeUpstream(func(w http.ResponseWriter, r *http.Request) {
		chatHits.Add(1)
		io.WriteString(w, `{"choices":[{"message":{"content":"chat"}}]}`)
	})
	defer chat.close()
	native := newFakeUpstream(func(w http.ResponseWriter, r *http.Request) {
		nativeHits.Add(1)
		if r.URL.Path != "/responses" {
			t.Errorf("native path = %s", r.URL.Path)
		}
		io.WriteString(w, `{"object":"response","status":"completed","output":[],"output_text":"native"}`)
	})
	defer native.close()

	env := newTestEnv(t, 5*time.Second)
	nch, nm := env.addModel(t, "native", native.url(), "m-native")
	env.markNative(t, nch)
	_, cm := env.addModel(t, "chat", chat.url(), "m-chat")
	// chat 渠道排在前面，但请求含 previous_response_id，必须只走 native
	env.addMapping(t, "m1", cm.ID, nm.ID)

	resp := env.responses(t, `{"model":"m1","input":"ping","previous_response_id":"resp_x"}`)
	body := readBody(t, resp)
	if resp.StatusCode != 200 || !strings.Contains(body, "native") {
		t.Fatalf("native-only request should hit native channel: %d %s", resp.StatusCode, body)
	}
	if chatHits.Load() != 0 || nativeHits.Load() != 1 {
		t.Errorf("hits chat=%d native=%d", chatHits.Load(), nativeHits.Load())
	}

	// 只有非原生渠道时直接 400，不打上游、不写日志
	env2 := newTestEnv(t, 5*time.Second)
	_, cm2 := env2.addModel(t, "chat", chat.url(), "m-chat")
	env2.addMapping(t, "m1", cm2.ID)
	before := chatHits.Load()
	resp = env2.responses(t, `{"model":"m1","input":"ping","previous_response_id":"resp_x"}`)
	body = readBody(t, resp)
	if resp.StatusCode != 400 || !strings.Contains(body, "native") {
		t.Errorf("no native candidate should 400: %d %s", resp.StatusCode, body)
	}
	if chatHits.Load() != before {
		t.Error("non-native channel must not be called for native-only request")
	}
	_, total, _ := env2.st.ListLogs(context.Background(), store.LogFilter{Page: 1, Size: 10})
	if total != 0 {
		t.Errorf("early 400 must not write logs, total=%d", total)
	}
}

func TestResponsesTranslatedStream(t *testing.T) {
	up := newFakeUpstream(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" {
			t.Errorf("path = %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		chunks := []string{
			`data: {"choices":[{"delta":{"reasoning_content":"想"}}]}`,
			`data: {"choices":[{"delta":{"content":"你"}}]}`,
			`data: {"choices":[{"delta":{"content":"好"}}]}`,
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"f","arguments":"{\"a\":"}}]}}]}`,
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"1}"}}]}}]}`,
			`data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
			`data: {"choices":[],"usage":{"prompt_tokens":6,"completion_tokens":4}}`,
			`data: [DONE]`,
		}
		for _, c := range chunks {
			io.WriteString(w, c+"\n\n")
			fl.Flush()
		}
	})
	defer up.close()

	env := newTestEnv(t, 5*time.Second)
	_, m := env.addModel(t, "chat", up.url(), "m1-up")
	env.addMapping(t, "m1", m.ID)

	resp := env.responses(t, `{"model":"m1","input":"ping","stream":true}`)
	body := readBody(t, resp)
	if resp.StatusCode != 200 {
		t.Fatalf("status=%d body=%s", resp.StatusCode, body)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Errorf("content-type=%q", ct)
	}
	for _, want := range []string{
		"event: response.created", "event: response.output_item.added",
		"event: response.reasoning_summary_text.delta", "event: response.output_text.delta",
		"event: response.function_call_arguments.delta", "event: response.completed",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("translated stream missing %s:\n%s", want, body)
		}
	}
	if strings.Contains(body, "[DONE]") {
		t.Errorf("must not forward chat [DONE] sentinel: %s", body)
	}
	if !strings.Contains(up.lastBody(), `"stream_options":{"include_usage":true}`) {
		t.Errorf("stream request should ask upstream for usage: %s", up.lastBody())
	}

	logs, total, _ := env.st.ListLogs(context.Background(), store.LogFilter{Page: 1, Size: 10})
	if total != 1 {
		t.Fatalf("logs=%d", total)
	}
	l := logs[0]
	if l.Status != "success" || !l.Stream {
		t.Errorf("log: %+v", l)
	}
	if l.PromptTokens == nil || *l.PromptTokens != 6 || l.CompletionTokens == nil || *l.CompletionTokens != 4 {
		t.Errorf("stream usage not logged: %+v", l)
	}
	detail, err := env.st.GetLog(context.Background(), l.ID)
	if err != nil || detail == nil {
		t.Fatalf("GetLog: %v", err)
	}
	if !strings.Contains(detail.ResponseBody, "response.completed") {
		t.Errorf("log should keep client-facing translated SSE: %s", detail.ResponseBody)
	}
}

func TestResponsesNativeStreamPassthrough(t *testing.T) {
	var gotPath string
	up := newFakeUpstream(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		events := []string{
			"event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\",\"status\":\"in_progress\"}}\n\n",
			"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"hi\"}\n\n",
			"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"status\":\"completed\",\"output\":[],\"output_text\":\"hi\",\"usage\":{\"input_tokens\":9,\"output_tokens\":2,\"input_tokens_details\":{\"cached_tokens\":1}}}}\n\n",
		}
		for _, e := range events {
			io.WriteString(w, e)
			fl.Flush()
		}
	})
	defer up.close()

	env := newTestEnv(t, 5*time.Second)
	ch, m := env.addModel(t, "native", up.url(), "m1-up")
	env.markNative(t, ch)
	env.addMapping(t, "m1", m.ID)

	resp := env.responses(t, `{"model":"m1","input":"ping","stream":true}`)
	body := readBody(t, resp)
	if resp.StatusCode != 200 {
		t.Fatalf("status=%d body=%s", resp.StatusCode, body)
	}
	if gotPath != "/responses" {
		t.Errorf("path=%q", gotPath)
	}
	if !strings.Contains(body, "event: response.output_text.delta") || !strings.Contains(body, "event: response.completed") {
		t.Errorf("native stream should be passed through: %s", body)
	}

	logs, total, _ := env.st.ListLogs(context.Background(), store.LogFilter{Page: 1, Size: 10})
	if total != 1 {
		t.Fatalf("logs=%d", total)
	}
	l := logs[0]
	if l.Status != "success" || l.PromptTokens == nil || *l.PromptTokens != 9 || l.CompletionTokens == nil || *l.CompletionTokens != 2 {
		t.Errorf("native stream log: %+v", l)
	}
}

func TestResponsesBadRequests(t *testing.T) {
	var hits atomic.Int64
	up := newFakeUpstream(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		io.WriteString(w, `{"choices":[{"message":{"content":"x"}}]}`)
	})
	defer up.close()

	env := newTestEnv(t, 5*time.Second)
	_, m := env.addModel(t, "chat", up.url(), "m1-up")
	env.addMapping(t, "m1", m.ID)

	cases := []struct {
		body string
		want int
	}{
		{`not-json`, 400},
		{`{"input":"ping"}`, 400},
		{`{"model":"unknown","input":"ping"}`, 404},
		{`{"model":"m1","input":[{"type":"mystery"}]}`, 400},
	}
	for _, tc := range cases {
		resp := env.responses(t, tc.body)
		b := readBody(t, resp)
		if resp.StatusCode != tc.want {
			t.Errorf("body %s: status=%d want=%d resp=%s", tc.body, resp.StatusCode, tc.want, b)
		}
	}
	if hits.Load() != 0 {
		t.Errorf("bad requests must not reach upstream, hits=%d", hits.Load())
	}
	_, total, _ := env.st.ListLogs(context.Background(), store.LogFilter{Page: 1, Size: 10})
	if total != 0 {
		t.Errorf("early failures must not log, total=%d", total)
	}
}
