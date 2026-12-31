package relay

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"pengapi/internal/auth"
	"pengapi/internal/relay/provider"
	"pengapi/internal/store"
)

func TestRequestBodyReplacesModel(t *testing.T) {
	req, err := parseRequestBody([]byte(`{"model":"GLM5.3","messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatalf("parseRequestBody: %v", err)
	}
	out, err := req.bytesFor("glm-5.3-free")
	if err != nil {
		t.Fatalf("bytesFor: %v", err)
	}
	s := string(out)
	if !strings.Contains(s, `"model":"glm-5.3-free"`) || !strings.Contains(s, `"content":"hi"`) {
		t.Errorf("unexpected: %s", s)
	}
	if req.model != "GLM5.3" {
		t.Errorf("original model lost: %q", req.model)
	}
	if _, err := parseRequestBody([]byte(`not json`)); err == nil {
		t.Error("invalid json should error")
	}
	if _, err := parseRequestBody([]byte(`{"messages":[]}`)); !errors.Is(err, errModelRequired) {
		t.Errorf("missing model should return errModelRequired, got %v", err)
	}
}

// overrides 里即使出现 model，也不能污染日志用的客户端原始模型名。
func TestRequestBodyOverridesKeepOriginalModel(t *testing.T) {
	req, err := parseRequestBody([]byte(`{"model":"client-name","temperature":0.2}`))
	if err != nil {
		t.Fatalf("parseRequestBody: %v", err)
	}
	req.applyOverrides(map[string]any{"temperature": 1, "model": "override-name"})
	out, err := req.bytesFor("upstream-name")
	if err != nil {
		t.Fatalf("bytesFor: %v", err)
	}
	if !strings.Contains(string(out), `"model":"upstream-name"`) || !strings.Contains(string(out), `"temperature":1`) {
		t.Errorf("unexpected: %s", out)
	}
	if req.model != "client-name" {
		t.Errorf("original model was overwritten: %q", req.model)
	}
}

// 条件覆盖：{when,set} 只在请求值命中 when 时改写；未命中时保留客户端原值。
func TestRequestBodyConditionalOverride(t *testing.T) {
	rule := map[string]any{"when": "none", "set": "high"}
	cases := []struct {
		name, body, want string
	}{
		{"hit", `{"model":"m","reasoning_effort":"none"}`, `"reasoning_effort":"high"`},
		{"miss", `{"model":"m","reasoning_effort":"low"}`, `"reasoning_effort":"low"`},
		{"absent", `{"model":"m"}`, `reasoning_effort`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req, err := parseRequestBody([]byte(c.body))
			if err != nil {
				t.Fatalf("parseRequestBody: %v", err)
			}
			req.applyOverrides(map[string]any{"reasoning_effort": rule})
			out, err := req.bytesFor("upstream")
			if err != nil {
				t.Fatalf("bytesFor: %v", err)
			}
			if c.name == "absent" {
				if strings.Contains(string(out), `"reasoning_effort"`) {
					t.Errorf("absent field should stay absent: %s", out)
				}
				return
			}
			if !strings.Contains(string(out), c.want) {
				t.Errorf("want %s, got %s", c.want, out)
			}
		})
	}
	// 与无条件覆盖混用：无条件项始终生效，条件项按需生效
	req, _ := parseRequestBody([]byte(`{"model":"m","reasoning_effort":"none","temperature":0.2}`))
	req.applyOverrides(map[string]any{
		"reasoning_effort": rule,
		"temperature":      float64(1),
	})
	out, _ := req.bytesFor("upstream")
	if !strings.Contains(string(out), `"reasoning_effort":"high"`) || !strings.Contains(string(out), `"temperature":1`) {
		t.Errorf("mixed overrides: %s", out)
	}
	// 对象型 when：不参与比较（既不命中也不 panic，转发路径禁止 panic）
	req, _ = parseRequestBody([]byte(`{"model":"m","response_format":{"type":"json_object"}}`))
	req.applyOverrides(map[string]any{
		"response_format": map[string]any{"when": map[string]any{"type": "json_object"}, "set": "rewritten"},
	})
	out, _ = req.bytesFor("upstream")
	if !strings.Contains(string(out), `"response_format":{"type":"json_object"}`) {
		t.Errorf("object when must never rewrite: %s", out)
	}
}

func TestNewUUIDFormat(t *testing.T) {
	a, err := newUUID()
	if err != nil {
		t.Fatalf("newUUID: %v", err)
	}
	b, err := newUUID()
	if err != nil {
		t.Fatalf("newUUID: %v", err)
	}
	if a == b {
		t.Error("uuids must differ")
	}
	if len(a) != 36 || a[8] != '-' || a[13] != '-' || a[14] != '4' {
		t.Errorf("bad uuid v4 format: %s", a)
	}
}

func TestParseUsage(t *testing.T) {
	p, c, h := parseUsage([]byte(`{"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15,"prompt_cache_hit_tokens":7}}`))
	if p == nil || *p != 10 || c == nil || *c != 5 {
		t.Errorf("usage: %v %v", p, c)
	}
	if h == nil || *h != 7 {
		t.Errorf("cache hit: %v", h)
	}
	p, c, h = parseUsage([]byte(`{"usage":{"prompt_tokens":10,"completion_tokens":5}}`))
	if p == nil || h != nil {
		t.Errorf("cache hit absent should be nil: %v %v", p, h)
	}
	p, c, h = parseUsage([]byte(`{"choices":[]}`))
	if p != nil || c != nil || h != nil {
		t.Errorf("no usage should return nils: %v %v %v", p, c, h)
	}
	p, c, h = parseUsage([]byte(`broken`))
	if p != nil || c != nil || h != nil {
		t.Errorf("bad json should return nils")
	}
}

func TestParseUsageCacheHitVariants(t *testing.T) {
	cases := []struct {
		name string
		body string
		want int
	}{
		{"deepseek", `{"usage":{"prompt_tokens":10,"completion_tokens":5,"prompt_cache_hit_tokens":7}}`, 7},
		{"kimi", `{"usage":{"prompt_tokens":10,"completion_tokens":5,"cached_tokens":6,"prompt_tokens_details":{"cached_tokens":6}}}`, 6},
		{"kimi non-stream small prompt no cache", `{"usage":{"prompt_tokens":10,"completion_tokens":5,"prompt_tokens_details":{"cached_tokens":0}}}`, 0},
		{"anthropic", `{"usage":{"prompt_tokens":10,"completion_tokens":5,"cache_read_input_tokens":8}}`, 8},
		{"gemini", `{"usage":{"prompt_tokens":10,"completion_tokens":5,"cached_content_token_count":9}}`, 9},
		{"openai details only", `{"usage":{"prompt_tokens":10,"completion_tokens":5,"prompt_tokens_details":{"cached_tokens":4}}}`, 4},
		{"priority deepseek over details", `{"usage":{"prompt_tokens":10,"completion_tokens":5,"prompt_cache_hit_tokens":7,"cached_tokens":6,"prompt_tokens_details":{"cached_tokens":6}}}`, 7},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, h := parseUsage([]byte(tc.body))
			if h == nil || *h != tc.want {
				t.Errorf("got %v, want %d", h, tc.want)
			}
		})
	}
	// 全缺省 → nil
	_, _, h := parseUsage([]byte(`{"usage":{"prompt_tokens":10,"completion_tokens":5}}`))
	if h != nil {
		t.Errorf("no cache fields should be nil, got %v", *h)
	}
}

func TestParseUsageSSE(t *testing.T) {
	text := "data: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\n\n" +
		"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":1,\"prompt_cache_hit_tokens\":2}}\n\n" +
		"data: [DONE]\n\n"
	p, c, h := parseUsageSSE(text)
	if p == nil || *p != 3 || c == nil || *c != 1 {
		t.Errorf("sse usage: %v %v", p, c)
	}
	if h == nil || *h != 2 {
		t.Errorf("sse cache hit: %v", h)
	}
	p, c, h = parseUsageSSE("data: [DONE]\n\n")
	if p != nil || c != nil || h != nil {
		t.Errorf("no usage chunk should return nils")
	}
}

// ---------- 引擎测试辅助 ----------

type fakeUpstream struct {
	srv     *httptest.Server
	handler http.HandlerFunc
	lastReq atomic.Value // string：最近一次收到的请求体
	hits    atomic.Int64
}

func newFakeUpstream(h http.HandlerFunc) *fakeUpstream {
	f := &fakeUpstream{}
	f.handler = func(w http.ResponseWriter, r *http.Request) {
		f.hits.Add(1)
		b, _ := io.ReadAll(r.Body)
		f.lastReq.Store(string(b))
		h(w, r)
	}
	f.srv = httptest.NewServer(f.handler)
	return f
}

func (f *fakeUpstream) close()      { f.srv.Close() }
func (f *fakeUpstream) url() string { return f.srv.URL }
func (f *fakeUpstream) lastBody() string {
	if v := f.lastReq.Load(); v != nil {
		return v.(string)
	}
	return ""
}

type testEnv struct {
	st     *store.Store
	tok    *store.Token
	client *httptest.Server
}

func newTestEnv(t *testing.T, fbTimeout time.Duration) *testEnv {
	return newTestEnvAutoDisable(t, fbTimeout, 0)
}

func newTestEnvAutoDisable(t *testing.T, fbTimeout, autoDisable time.Duration) *testEnv {
	t.Helper()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	tok, err := st.CreateToken(context.Background(), "tester")
	if err != nil {
		t.Fatalf("CreateToken: %v", err)
	}
	reg := provider.NewRegistry(provider.NewOpenAI(&http.Client{}, 10*time.Second, fbTimeout))
	engine := NewEngine(st, reg, autoDisable)
	r := chi.NewRouter()
	r.Route("/v1", func(r chi.Router) {
		r.Use(auth.Bearer(st))
		r.Post("/chat/completions", engine.ChatCompletions)
		r.Post("/responses", engine.Responses)
		r.Get("/models", engine.Models)
	})
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)
	return &testEnv{st: st, tok: tok, client: srv}
}

// 建渠道 + 其下一个模型实体，返回两者
func (e *testEnv) addModel(t *testing.T, channelName, baseURL, modelName string) (*store.Channel, *store.Model) {
	t.Helper()
	ch, err := e.st.CreateChannel(context.Background(), store.Channel{
		Name: channelName, Type: "openai", BaseURL: baseURL, APIKey: "upkey",
	})
	if err != nil {
		t.Fatalf("CreateChannel: %v", err)
	}
	m, err := e.st.CreateModel(context.Background(), ch.ID, modelName)
	if err != nil {
		t.Fatalf("CreateModel: %v", err)
	}
	return ch, m
}

func (e *testEnv) addMapping(t *testing.T, name string, modelIDs ...int64) *store.Mapping {
	t.Helper()
	mp, err := e.st.CreateMapping(context.Background(), store.MappingInput{Name: name, ModelIDs: modelIDs})
	if err != nil {
		t.Fatalf("CreateMapping: %v", err)
	}
	return mp
}

func (e *testEnv) chat(t *testing.T, body string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, e.client.URL+"/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+e.tok.Token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("chat request: %v", err)
	}
	return resp
}

func (e *testEnv) responses(t *testing.T, body string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, e.client.URL+"/v1/responses", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+e.tok.Token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("responses request: %v", err)
	}
	return resp
}

// markNative 把渠道标记为原生支持 Responses API。
func (e *testEnv) markNative(t *testing.T, ch *store.Channel) {
	t.Helper()
	ch.NativeResponses = true
	if err := e.st.UpdateChannel(context.Background(), *ch); err != nil {
		t.Fatalf("UpdateChannel: %v", err)
	}
}

func readBody(t *testing.T, resp *http.Response) string {
	t.Helper()
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return string(b)
}

// ---------- 非流式引擎测试 ----------

func TestEngineSuccessMappingAndEntityRename(t *testing.T) {
	up := newFakeUpstream(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"choices":[{"message":{"content":"pong"}}],"usage":{"prompt_tokens":3,"completion_tokens":1}}`)
	})
	defer up.close()

	env := newTestEnv(t, 5*time.Second)
	// 标准名 glm-5.3 → 绑定 zhipu 渠道下的模型实体 glm-5.3-free
	_, m := env.addModel(t, "zhipu", up.url(), "glm-5.3-free")
	env.addMapping(t, "glm-5.3", m.ID)

	resp := env.chat(t, `{"model":"glm-5.3","messages":[{"role":"user","content":"ping"}]}`)
	body := readBody(t, resp)
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d body=%s", resp.StatusCode, body)
	}
	if !strings.Contains(body, "pong") {
		t.Errorf("upstream body not passed through: %s", body)
	}
	// 上游收到的 model 必须是模型实体名，不是标准名
	if !strings.Contains(up.lastBody(), `"model":"glm-5.3-free"`) {
		t.Errorf("upstream got wrong model: %s", up.lastBody())
	}
	// 日志：成功一条，记录标准名、token、usage
	logs, total, err := env.st.ListLogs(context.Background(), store.LogFilter{Page: 1, Size: 10})
	if err != nil || total != 1 {
		t.Fatalf("logs: %v total=%d", err, total)
	}
	l := logs[0]
	if l.Status != "success" || l.ModelRequested != "glm-5.3" || l.ModelCanonical != "glm-5.3" ||
		l.TokenName != "tester" || l.ChannelName != "zhipu" || l.Attempt != 1 {
		t.Errorf("bad log entry: %+v", l)
	}
	if l.PromptTokens == nil || *l.PromptTokens != 3 {
		t.Errorf("usage not parsed: %+v", l)
	}
	// 日志要记录本次尝试真正发往上游的模型实体名，而非标准名
	if l.ModelActual != "glm-5.3-free" {
		t.Errorf("log must record actual upstream model: %q", l.ModelActual)
	}
}

func TestEngineAgentHeaderAndUserAgentFallback(t *testing.T) {
	up := newFakeUpstream(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"choices":[{"message":{"content":"ok"}}]}`)
	})
	defer up.close()

	env := newTestEnv(t, 5*time.Second)
	_, m := env.addModel(t, "ch", up.url(), "m1")
	env.addMapping(t, "m1", m.ID)

	// X-Client-Name 优先
	req, _ := http.NewRequest(http.MethodPost, env.client.URL+"/v1/chat/completions", strings.NewReader(`{"model":"m1","messages":[]}`))
	req.Header.Set("Authorization", "Bearer "+env.tok.Token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Client-Name", "kimi-code")
	req.Header.Set("User-Agent", "should-be-ignored/1.0")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	readBody(t, resp)

	// 无 X-Client-Name → 回落 User-Agent
	req, _ = http.NewRequest(http.MethodPost, env.client.URL+"/v1/chat/completions", strings.NewReader(`{"model":"m1","messages":[]}`))
	req.Header.Set("Authorization", "Bearer "+env.tok.Token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "curl/8.0")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	readBody(t, resp)

	logs, total, _ := env.st.ListLogs(context.Background(), store.LogFilter{Page: 1, Size: 10})
	if total != 2 {
		t.Fatalf("expected 2 logs, got %d", total)
	}
	byAgent := map[string]string{}
	for _, l := range logs {
		byAgent[l.Agent] = l.Status
	}
	if byAgent["kimi-code"] != "success" {
		t.Errorf("X-Client-Name not recorded: %+v", logs)
	}
	if byAgent["curl/8.0"] != "success" {
		t.Errorf("User-Agent fallback not recorded: %+v", logs)
	}
}

func TestEngineModelNameCaseSensitive(t *testing.T) {
	up := newFakeUpstream(func(w http.ResponseWriter, r *http.Request) {})
	defer up.close()

	env := newTestEnv(t, 5*time.Second)
	_, m := env.addModel(t, "zhipu", up.url(), "glm-5.3-free")
	env.addMapping(t, "glm-5.3", m.ID)

	// 大小写不同 → 404，不命中
	resp := env.chat(t, `{"model":"GLM-5.3","messages":[]}`)
	body := readBody(t, resp)
	if resp.StatusCode != 404 || !strings.Contains(body, "model not found") {
		t.Errorf("case-insensitive hit must not happen: %d %s", resp.StatusCode, body)
	}
	if up.hits.Load() != 0 {
		t.Error("upstream must not be hit")
	}
}

func TestEngineFailoverOn500(t *testing.T) {
	bad := newFakeUpstream(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(500)
		io.WriteString(w, `{"error":{"message":"boom"}}`)
	})
	defer bad.close()
	good := newFakeUpstream(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"choices":[{"message":{"content":"ok"}}]}`)
	})
	defer good.close()

	env := newTestEnv(t, 5*time.Second)
	// 同一映射绑定两个渠道下的模型实体；bad 排在前面，先试
	_, mBad := env.addModel(t, "bad", bad.url(), "m1-bad")
	_, mGood := env.addModel(t, "good", good.url(), "m1-good")
	env.addMapping(t, "m1", mBad.ID, mGood.ID)

	resp := env.chat(t, `{"model":"m1","messages":[]}`)
	if resp.StatusCode != 200 {
		t.Fatalf("should failover to good channel: %d %s", resp.StatusCode, readBody(t, resp))
	}
	// 两次尝试、同一 request_id
	logs, total, _ := env.st.ListLogs(context.Background(), store.LogFilter{Page: 1, Size: 10})
	if total != 2 {
		t.Fatalf("expected 2 attempt logs, got %d", total)
	}
	if logs[0].RequestID != logs[1].RequestID {
		t.Error("attempts must share request_id")
	}
	var failed, success *store.LogEntry
	for i := range logs {
		if logs[i].Status == "failed" {
			failed = &logs[i]
		} else {
			success = &logs[i]
		}
	}
	if failed == nil || success == nil || failed.ChannelName != "bad" || success.Attempt != 2 {
		t.Errorf("bad attempts: %+v", logs)
	}
	// 每个候选的上游 model 都被替换为各自的模型实体名
	if !strings.Contains(bad.lastBody(), `"model":"m1-bad"`) || !strings.Contains(good.lastBody(), `"model":"m1-good"`) {
		t.Errorf("entity name not replaced: %s / %s", bad.lastBody(), good.lastBody())
	}
}

func TestEngine400PassthroughNoFailover(t *testing.T) {
	up := newFakeUpstream(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(400)
		io.WriteString(w, `{"error":{"message":"bad request: max_tokens too large"}}`)
	})
	defer up.close()
	other := newFakeUpstream(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"choices":[]}`)
	})
	defer other.close()

	env := newTestEnv(t, 5*time.Second)
	// 同一映射绑定两个渠道下的模型实体；m1 排前面，先试
	_, m1 := env.addModel(t, "ch", up.url(), "m1")
	_, m2 := env.addModel(t, "other", other.url(), "m1")
	env.addMapping(t, "m1", m1.ID, m2.ID)

	resp := env.chat(t, `{"model":"m1","messages":[]}`)
	body := readBody(t, resp)
	if resp.StatusCode != 400 || !strings.Contains(body, "max_tokens too large") {
		t.Errorf("4xx must pass through verbatim: %d %s", resp.StatusCode, body)
	}
	if other.hits.Load() != 0 {
		t.Error("4xx must not trigger failover")
	}
}

func TestEngineAllFail503(t *testing.T) {
	up := newFakeUpstream(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(502)
	})
	defer up.close()

	env := newTestEnv(t, 5*time.Second)
	_, m := env.addModel(t, "only", up.url(), "m1")
	env.addMapping(t, "m1", m.ID)

	for i := 0; i < 4; i++ { // 不再自动禁用：每次都尝试、每次都 503
		resp := env.chat(t, `{"model":"m1","messages":[]}`)
		body := readBody(t, resp)
		if resp.StatusCode != 503 || !strings.Contains(body, "all models failed") {
			t.Fatalf("attempt %d: %d %s", i, resp.StatusCode, body)
		}
	}
	if up.hits.Load() != 4 {
		t.Errorf("disabled-by-failure must not exist: hits = %d", up.hits.Load())
	}
}

func TestEngineMappingWithoutModels503(t *testing.T) {
	env := newTestEnv(t, 5*time.Second)
	env.addMapping(t, "m1") // 未绑定模型实体

	resp := env.chat(t, `{"model":"m1","messages":[]}`)
	body := readBody(t, resp)
	if resp.StatusCode != 503 || !strings.Contains(body, "no available model") {
		t.Errorf("unbound mapping: %d %s", resp.StatusCode, body)
	}
}

// 上游失败后自动临时禁用该模型实体：期内后续请求直接跳过它，不再重复撞同一个模型。
func TestEngineAutoDisableFailedModel(t *testing.T) {
	bad := newFakeUpstream(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(500)
		io.WriteString(w, `{"error":{"message":"boom"}}`)
	})
	defer bad.close()
	good := newFakeUpstream(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"choices":[{"message":{"content":"ok"}}]}`)
	})
	defer good.close()

	const disableFor = 10 * time.Minute
	env := newTestEnvAutoDisable(t, 5*time.Second, disableFor)
	_, mBad := env.addModel(t, "bad", bad.url(), "m1-bad")
	_, mGood := env.addModel(t, "good", good.url(), "m1-good")
	env.addMapping(t, "m1", mBad.ID, mGood.ID)

	req := `{"model":"m1","messages":[]}`
	if resp := env.chat(t, req); resp.StatusCode != 200 {
		t.Fatalf("should failover: %d %s", resp.StatusCode, readBody(t, resp))
	}
	// 失败那个模型被写入禁用到期时间（约 now+disableFor），成功那个保持 0
	badModel, _ := env.st.GetModel(context.Background(), mBad.ID)
	goodModel, _ := env.st.GetModel(context.Background(), mGood.ID)
	want := time.Now().UTC().Add(disableFor).Unix()
	if badModel.DisabledUntil < want-5 || badModel.DisabledUntil > want+5 {
		t.Errorf("failed model must be temp disabled until ~%d, got %d", want, badModel.DisabledUntil)
	}
	if goodModel.DisabledUntil != 0 {
		t.Errorf("successful model must stay enabled: %+v", goodModel)
	}

	// 第二次请求：bad 已被跳过，不再命中它
	before := bad.hits.Load()
	if resp := env.chat(t, req); resp.StatusCode != 200 {
		t.Fatalf("second request: %d %s", resp.StatusCode, readBody(t, resp))
	}
	if bad.hits.Load() != before {
		t.Errorf("temp disabled model must not be hit again: hits %d → %d", before, bad.hits.Load())
	}
	// 本次请求只有一次尝试（bad 不在候选里）：首轮 2 条 + 第二次 1 条
	logs, total, _ := env.st.ListLogs(context.Background(), store.LogFilter{Page: 1, Size: 10})
	if total != 3 || logs[0].ChannelName != "good" || logs[0].Attempt != 1 {
		t.Errorf("disabled model must be excluded from candidates: total=%d %+v", total, logs)
	}
}

// 400 是请求本身的问题，不属于「模型不可用」，不能触发自动禁用。
func TestEngineNoAutoDisableOn400(t *testing.T) {
	up := newFakeUpstream(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(400)
		io.WriteString(w, `{"error":{"message":"bad request"}}`)
	})
	defer up.close()

	env := newTestEnvAutoDisable(t, 5*time.Second, 10*time.Minute)
	_, m := env.addModel(t, "bad-req", up.url(), "m1")
	env.addMapping(t, "m1", m.ID)

	if resp := env.chat(t, `{"model":"m1","messages":[]}`); resp.StatusCode != 400 {
		t.Fatalf("4xx must be passed through: %d %s", resp.StatusCode, readBody(t, resp))
	}
	got, _ := env.st.GetModel(context.Background(), m.ID)
	if got.DisabledUntil != 0 {
		t.Errorf("4xx must not disable the model: %+v", got)
	}
}

func TestEngineDisabledChannelSkipped(t *testing.T) {
	up := newFakeUpstream(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"choices":[{"message":{"content":"ok"}}]}`)
	})
	defer up.close()
	off := newFakeUpstream(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"choices":[{"message":{"content":"off"}}]}`)
	})
	defer off.close()

	env := newTestEnv(t, 5*time.Second)
	chOff, mOff := env.addModel(t, "off", off.url(), "m1") // 排在最前但渠道已禁用
	_, mOn := env.addModel(t, "on", up.url(), "m1")
	env.addMapping(t, "m1", mOff.ID, mOn.ID)
	if err := env.st.SetChannelEnabled(context.Background(), chOff.ID, false); err != nil {
		t.Fatal(err)
	}

	resp := env.chat(t, `{"model":"m1","messages":[]}`)
	body := readBody(t, resp)
	if resp.StatusCode != 200 || !strings.Contains(body, "ok") {
		t.Errorf("disabled channel must be skipped: %d %s", resp.StatusCode, body)
	}
	if off.hits.Load() != 0 {
		t.Error("disabled channel must not be hit")
	}
}

func TestEngineUnknownModelAndBadRequests(t *testing.T) {
	env := newTestEnv(t, 5*time.Second)

	resp := env.chat(t, `{"model":"nope","messages":[]}`)
	if resp.StatusCode != 404 {
		t.Errorf("unknown model: %d", resp.StatusCode)
	}
	readBody(t, resp)

	resp = env.chat(t, `{"messages":[]}`)
	if resp.StatusCode != 400 {
		t.Errorf("missing model: %d", resp.StatusCode)
	}
	readBody(t, resp)

	resp = env.chat(t, `not-json`)
	if resp.StatusCode != 400 {
		t.Errorf("bad json: %d", resp.StatusCode)
	}
	readBody(t, resp)

	req, _ := http.NewRequest(http.MethodPost, env.client.URL+"/v1/chat/completions", strings.NewReader(`{}`))
	resp, err := http.DefaultClient.Do(req) // 无 token
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 401 {
		t.Errorf("no token: %d", resp.StatusCode)
	}
	readBody(t, resp)
}

// ---------- 流式与 models 测试 ----------

func TestEngineStreamPassthroughAndLog(t *testing.T) {
	up := newFakeUpstream(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"你\"}}]}\n\n")
		fl.Flush()
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"好\"}}]}\n\n")
		fl.Flush()
		io.WriteString(w, "data: [DONE]\n\n")
		fl.Flush()
	})
	defer up.close()

	env := newTestEnv(t, 5*time.Second)
	_, m := env.addModel(t, "ch", up.url(), "m1")
	env.addMapping(t, "m1", m.ID)

	resp := env.chat(t, `{"model":"m1","messages":[],"stream":true}`)
	body := readBody(t, resp)
	if resp.StatusCode != 200 {
		t.Fatalf("status=%d body=%s", resp.StatusCode, body)
	}
	if !strings.Contains(body, `"content":"你"`) || !strings.Contains(body, "[DONE]") {
		t.Errorf("stream body incomplete: %q", body)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Errorf("Content-Type = %q", ct)
	}
	logs, total, _ := env.st.ListLogs(context.Background(), store.LogFilter{Page: 1, Size: 10})
	if total != 1 || !logs[0].Stream || logs[0].Status != "success" {
		t.Fatalf("stream log: %+v", logs)
	}
	detail, err := env.st.GetLog(context.Background(), logs[0].ID)
	if err != nil || detail == nil {
		t.Fatalf("GetLog: %v", err)
	}
	if !strings.Contains(detail.ResponseBody, "[DONE]") {
		t.Errorf("assembled SSE body missing: %q", detail.ResponseBody)
	}
}

func TestEngineStreamFirstByteTimeoutFailover(t *testing.T) {
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(2 * time.Second) // 永不及时返回响应头
	}))
	defer slow.Close()
	fast := newFakeUpstream(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"快\"}}]}\n\ndata: [DONE]\n\n")
	})
	defer fast.close()

	env := newTestEnv(t, 150*time.Millisecond) // 首字节超时 150ms
	_, mSlow := env.addModel(t, "slow", slow.URL, "m1")
	_, mFast := env.addModel(t, "fast", fast.url(), "m1")
	env.addMapping(t, "m1", mSlow.ID, mFast.ID)

	resp := env.chat(t, `{"model":"m1","messages":[],"stream":true}`)
	body := readBody(t, resp)
	if resp.StatusCode != 200 || !strings.Contains(body, "快") {
		t.Fatalf("should failover to fast channel: %d %q", resp.StatusCode, body)
	}
	_, total, _ := env.st.ListLogs(context.Background(), store.LogFilter{Page: 1, Size: 10})
	if total != 2 {
		t.Fatalf("expected 2 attempts, got %d", total)
	}
}

// finishStream 单元级：上游中途断流
func TestFinishStreamUpstreamInterrupt(t *testing.T) {
	src := io.NopCloser(&failAfterReader{data: []byte("data: partial\n\n")})
	entry := &store.LogEntry{RequestID: "r1", Attempt: 1, Status: "success", Stream: true}
	rec := httptest.NewRecorder()
	finishStream(context.Background(), rec, src, entry, time.Now().Add(-50*time.Millisecond))

	if entry.Status != "failed" || !strings.Contains(entry.Error, "stream interrupted") {
		t.Errorf("entry: %+v", entry)
	}
	if !strings.Contains(rec.Body.String(), "partial") {
		t.Errorf("partial content must reach client: %q", rec.Body.String())
	}
	if entry.ResponseBody != "data: partial\n\n" {
		t.Errorf("partial body must be accumulated: %+v", entry)
	}
}

type failAfterReader struct {
	data []byte
	done bool
}

func (f *failAfterReader) Read(p []byte) (int, error) {
	if f.done {
		return 0, errors.New("connection reset")
	}
	f.done = true
	return copy(p, f.data), nil
}

// finishStream 单元级：客户端断开只记日志
func TestFinishStreamClientDisconnect(t *testing.T) {
	src := io.NopCloser(strings.NewReader("data: a\n\ndata: b\n\n"))
	entry := &store.LogEntry{RequestID: "r2", Attempt: 1, Stream: true}
	finishStream(context.Background(), &brokenWriter{header: http.Header{}}, src, entry, time.Now().Add(-50*time.Millisecond))

	if entry.Status != "failed" || !strings.Contains(entry.Error, "client disconnected") {
		t.Errorf("entry: %+v", entry)
	}
	if entry.ResponseBody != "" {
		t.Errorf("nothing was written, body must stay empty: %+v", entry)
	}
}

// finishStream 单元级：客户端中途断开（请求 ctx 取消）要与上游断流区分开。
func TestFinishStreamClientAbortedMidStream(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	src := io.NopCloser(&failAfterReader{data: []byte("data: partial\n\n")})
	entry := &store.LogEntry{RequestID: "r3", Attempt: 1, Stream: true}
	rec := httptest.NewRecorder()
	finishStream(ctx, rec, src, entry, time.Now().Add(-50*time.Millisecond))

	if entry.Status != store.LogStatusFailed || entry.Error != "client aborted mid-stream" {
		t.Errorf("entry: %+v", entry)
	}
	if !strings.Contains(rec.Body.String(), "partial") {
		t.Errorf("partial content must reach client: %q", rec.Body.String())
	}
}

// finishStream 单元级：已读到 data: [DONE] 就收口 success 并停止读流。
// 客户端收到结束标记后断开连接，继续 read 只会拿到 context canceled，
// 把已经完整交付的一次调用误记成 failed。
func TestFinishStreamDoneBeforeReadError(t *testing.T) {
	src := &doneThenFailReader{data: []byte("data: a\n\ndata: [DONE]\n\n")}
	entry := &store.LogEntry{RequestID: "r4", Attempt: 1, Stream: true}
	rec := httptest.NewRecorder()
	finishStream(context.Background(), rec, src, entry, time.Now().Add(-50*time.Millisecond))

	if entry.Status != store.LogStatusSuccess || entry.Error != "" {
		t.Errorf("entry: %+v", entry)
	}
	if !strings.Contains(entry.ResponseBody, "data: [DONE]") {
		t.Errorf("[DONE] must be accumulated: %q", entry.ResponseBody)
	}
	if !strings.Contains(rec.Body.String(), "data: [DONE]") {
		t.Errorf("[DONE] must reach client: %q", rec.Body.String())
	}
}

// doneThenFailReader 先一次性吐出整段 SSE（含 [DONE]），之后以 context.Canceled 失败：
// 模拟上游发完结束标记就挂住、客户端随后断开的真实顺序。
type doneThenFailReader struct {
	data []byte
	done bool
}

func (d *doneThenFailReader) Read(p []byte) (int, error) {
	if d.done {
		return 0, context.Canceled
	}
	d.done = true
	return copy(p, d.data), nil
}

func (d *doneThenFailReader) Close() error { return nil }

type brokenWriter struct {
	header http.Header
}

func (b *brokenWriter) Header() http.Header       { return b.header }
func (b *brokenWriter) WriteHeader(int)           {}
func (b *brokenWriter) Write([]byte) (int, error) { return 0, errors.New("broken pipe") }
func (b *brokenWriter) Flush()                    {}

func TestModelsEndpoint(t *testing.T) {
	up := newFakeUpstream(func(w http.ResponseWriter, r *http.Request) {})
	defer up.close()

	env := newTestEnv(t, 5*time.Second)
	_, m := env.addModel(t, "ch", up.url(), "glm-5.3-free")
	cl, mot := int64(131072), int64(8192)
	if _, err := env.st.CreateMapping(context.Background(), store.MappingInput{Name: "glm-5.3", ContextLength: &cl, MaxOutputTokens: &mot, ModelIDs: []int64{m.ID}}); err != nil {
		t.Fatal(err)
	}
	env.st.CreateMapping(context.Background(), store.MappingInput{Name: "hidden"}) // 未绑定模型

	req, _ := http.NewRequest(http.MethodGet, env.client.URL+"/v1/models", nil)
	req.Header.Set("Authorization", "Bearer "+env.tok.Token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body := readBody(t, resp)
	if resp.StatusCode != 200 {
		t.Fatalf("status=%d", resp.StatusCode)
	}
	if !strings.Contains(body, `"id":"glm-5.3"`) || strings.Contains(body, "hidden") {
		t.Errorf("models list wrong: %s", body)
	}
	if !strings.Contains(body, `"context_length":131072`) || !strings.Contains(body, `"max_output_tokens":8192`) {
		t.Errorf("mapping params missing: %s", body)
	}
}

func TestEngineParameterOverrides(t *testing.T) {
	// stream 只有一个真相源：覆盖成 false 后，provider 也必须走非流式路径。
	var gotAccept atomic.Value
	up := newFakeUpstream(func(w http.ResponseWriter, r *http.Request) {
		gotAccept.Store(r.Header.Get("Accept"))
		io.WriteString(w, `{"choices":[{"message":{"content":"ok"}}]}`)
	})
	defer up.close()

	env := newTestEnv(t, 5*time.Second)
	_, m := env.addModel(t, "ch", up.url(), "glm-5.3-free")
	// 标准名 glm-5.3：强制 temperature=1、stream=false，客户端传什么都被覆盖
	mp, err := env.st.CreateMapping(context.Background(), store.MappingInput{Name: "glm-5.3", ModelIDs: []int64{m.ID}, ParameterOverrides: map[string]any{"temperature": float64(1), "stream": false}})

	if err != nil {
		t.Fatalf("CreateMapping: %v", err)
	}
	if mp.ParameterOverrides["temperature"] != float64(1) {
		t.Fatalf("overrides not returned: %+v", mp)
	}

	resp := env.chat(t, `{"model":"glm-5.3","messages":[],"temperature":0.2,"top_p":0.5,"stream":true}`)
	body := readBody(t, resp)
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d body=%s", resp.StatusCode, body)
	}
	got := up.lastBody()
	if !strings.Contains(got, `"temperature":1`) {
		t.Errorf("temperature not overridden: %s", got)
	}
	if !strings.Contains(got, `"stream":false`) {
		t.Errorf("stream not overridden: %s", got)
	}
	if accept, _ := gotAccept.Load().(string); accept != "" {
		t.Errorf("overridden stream=false must not use SSE path, Accept=%q", accept)
	}
	if !strings.Contains(got, `"top_p":0.5`) {
		t.Errorf("non-overridden param must pass through: %s", got)
	}
	if !strings.Contains(got, `"model":"glm-5.3-free"`) {
		t.Errorf("model must still be replaced: %s", got)
	}

	// 更新映射清掉覆盖后，客户端参数原样透传
	if err := env.st.UpdateMapping(context.Background(), mp.ID, store.MappingInput{Name: "glm-5.3", ModelIDs: []int64{m.ID}}); err != nil {
		t.Fatal(err)
	}
	resp = env.chat(t, `{"model":"glm-5.3","messages":[],"temperature":0.7}`)
	readBody(t, resp)
	if !strings.Contains(up.lastBody(), `"temperature":0.7`) {
		t.Errorf("override cleared but param not passed through: %s", up.lastBody())
	}
}

// ---- processing 日志：请求进入即可见，结束时原地更新 ----

func TestEngineProcessingLogVisibleBeforeResponse(t *testing.T) {
	arrived := make(chan struct{}, 1)
	release := make(chan struct{}, 1)
	unblock := func() {
		select {
		case release <- struct{}{}:
		default:
		}
	}
	up := newFakeUpstream(func(w http.ResponseWriter, r *http.Request) {
		select {
		case arrived <- struct{}{}:
		default:
		}
		<-release
		time.Sleep(10 * time.Millisecond) // 保证 latency 取整后非 0，断言才有意义
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"choices":[{"message":{"content":"pong"}}],"usage":{"prompt_tokens":3,"completion_tokens":1}}`)
	})
	defer up.close()
	defer unblock() // 断言失败时也要放走上游，避免 httptest.Server.Close 卡住

	env := newTestEnv(t, 5*time.Second)
	_, m := env.addModel(t, "up", up.url(), "m1-free")
	env.addMapping(t, "m1", m.ID)

	done := make(chan *http.Response, 1)
	go func() {
		req, _ := http.NewRequest(http.MethodPost, env.client.URL+"/v1/chat/completions",
			strings.NewReader(`{"model":"m1","messages":[]}`))
		req.Header.Set("Authorization", "Bearer "+env.tok.Token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			done <- nil
			return
		}
		done <- resp
	}()

	select {
	case <-arrived:
	case <-time.After(10 * time.Second):
		t.Fatal("upstream did not receive request")
	}

	// 上游仍阻塞、客户端响应尚未写出：内存里必须已有一条 processing，DB 里一行都没有
	liveRows := env.st.ActiveAttempts(store.LogFilter{})
	if len(liveRows) != 1 {
		t.Fatalf("active attempt must exist before response: %d", len(liveRows))
	}
	live := liveRows[0]
	if live.Status != store.LogStatusProcessing || live.LiveKey == "" {
		t.Errorf("active row: %+v", live)
	}
	if live.RequestID == "" || live.ModelRequested != "m1" || live.ModelActual != "m1-free" {
		t.Errorf("processing row missing request context: %+v", live)
	}
	if live.CreatedAt.IsZero() {
		t.Error("processing row must have a start timestamp")
	}
	// 列表视图不带 body；详情带请求体、无响应体
	if live.RequestBody != "" {
		t.Errorf("list view must not carry body: %+v", live)
	}
	fullLive, ok := env.st.ActiveLog(live.LiveKey)
	if !ok || fullLive == nil || fullLive.RequestBody == "" || fullLive.ResponseBody != "" {
		t.Errorf("active detail: %+v ok=%v", fullLive, ok)
	}
	// 关键：进行中的尝试从不写 request_logs
	if _, total, err := env.st.ListLogs(context.Background(), store.LogFilter{Page: 1, Size: 10}); err != nil || total != 0 {
		t.Fatalf("processing must not touch request_logs: total=%d err=%v", total, err)
	}

	unblock()
	resp := <-done
	if resp == nil {
		t.Fatal("chat request failed")
	}
	if resp.StatusCode != 200 || !strings.Contains(readBody(t, resp), "pong") {
		t.Fatalf("chat: %d", resp.StatusCode)
	}

	// 结束后只落一行、内存释放；created_at 保持请求开始时间
	if n := len(env.st.ActiveAttempts(store.LogFilter{})); n != 0 {
		t.Errorf("active attempt must be released: %d", n)
	}
	logs, total, err := env.st.ListLogs(context.Background(), store.LogFilter{Page: 1, Size: 10})
	if err != nil || total != 1 {
		t.Fatalf("exactly one row after finish: total=%d err=%v", total, err)
	}
	got := logs[0]
	if got.Status != store.LogStatusSuccess {
		t.Errorf("final status = %q", got.Status)
	}
	fullGot, err := env.st.GetLog(context.Background(), got.ID)
	if err != nil || fullGot == nil {
		t.Fatalf("GetLog: %v %+v", err, fullGot)
	}
	if fullGot.ResponseBody == "" || got.LatencyMS <= 0 {
		t.Errorf("response/latency not stored: %+v", fullGot)
	}
	if got.PromptTokens == nil || *got.PromptTokens != 3 {
		t.Errorf("usage not stored: %+v", got.PromptTokens)
	}
	if got.CreatedAt.Unix() != live.CreatedAt.Unix() {
		t.Error("created_at must stay at request start")
	}
}

func TestEngineNoProcessingLeftOnFailure(t *testing.T) {
	up := newFakeUpstream(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(502)
	})
	defer up.close()

	env := newTestEnv(t, 5*time.Second)
	_, m := env.addModel(t, "up", up.url(), "m1")
	env.addMapping(t, "m1", m.ID)

	readBody(t, env.chat(t, `{"model":"m1","messages":[]}`))
	logs, total, _ := env.st.ListLogs(context.Background(), store.LogFilter{Page: 1, Size: 10})
	if total != 1 || logs[0].Status != store.LogStatusFailed {
		t.Fatalf("failed attempt must be finalized: total=%d %+v", total, logs)
	}
	if n := len(env.st.ActiveAttempts(store.LogFilter{})); n != 0 {
		t.Errorf("active attempt must be released: %d", n)
	}
}

func TestFinishLogWritesOnceAndReleases(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()
	e := NewEngine(st, provider.NewRegistry(), 0)
	ctx := context.Background()

	// panic 被 Recoverer 兜住时 defer 仍执行，此时终态可能没写
	key := st.BeginAttempt(store.ActiveAttempt{RequestID: "req-panic", Attempt: 1, StartedAt: time.Now().UTC()})
	entry := store.LogEntry{RequestID: "req-panic", Attempt: 1, ModelRequested: "m1", ModelActual: "m1", RequestBody: "{}"}
	e.finishLog(key, &entry)

	logs, total, _ := st.ListLogs(ctx, store.LogFilter{Page: 1, Size: 10})
	if total != 1 || logs[0].Status != store.LogStatusFailed || !strings.Contains(logs[0].Error, "interrupted") {
		t.Errorf("unfinished attempt must land as failed/interrupted: total=%d %+v", total, logs)
	}
	if n := len(st.ActiveAttempts(store.LogFilter{})); n != 0 {
		t.Errorf("active attempt must be released: %d", n)
	}
}

func TestCountStreamDelta(t *testing.T) {
	cases := []struct {
		name string
		line string
		want int
	}{
		{"content", `data: {"choices":[{"delta":{"content":"你好"}}]}`, 1},
		{"reasoning", `data: {"choices":[{"delta":{"reasoning_content":"想"}}]}`, 1},
		{"role only", `data: {"choices":[{"delta":{"role":"assistant"}}]}`, 0},
		{"empty delta", `data: {"choices":[{"delta":{}}]}`, 0},
		{"usage only", `data: {"choices":[],"usage":{"prompt_tokens":3,"completion_tokens":2}}`, 0},
		{"done", `data: [DONE]`, 0},
		{"comment", `: keep-alive`, 0},
		{"blank", ``, 0},
		{"not data", `event: message`, 0},
		{"multi choices counts once", `data: {"choices":[{"delta":{"content":"a"}},{"delta":{"content":"b"}}]}`, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := countStreamDelta([]byte(tc.line)); got != tc.want {
				t.Errorf("got %d, want %d", got, tc.want)
			}
		})
	}
}

// Token 强制映射：开启后该 token 的请求忽略客户端 model，一律路由到所选标准名；
// 日志 model_requested 保留客户端原名、model_canonical 记强制标准名。
func TestEngineTokenForceMapping(t *testing.T) {
	target := newFakeUpstream(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"choices":[{"message":{"content":"from-target"}}]}`)
	})
	defer target.close()
	other := newFakeUpstream(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"choices":[{"message":{"content":"from-other"}}]}`)
	})
	defer other.close()

	env := newTestEnv(t, 5*time.Second)
	_, mTarget := env.addModel(t, "target-ch", target.url(), "target-upstream")
	_, mOther := env.addModel(t, "other-ch", other.url(), "other-upstream")
	targetMapping := env.addMapping(t, "target-std", mTarget.ID)
	env.addMapping(t, "other-std", mOther.ID)

	// 未开启强制映射：未知模型仍然 404
	resp := env.chat(t, `{"model":"totally-unknown","messages":[]}`)
	readBody(t, resp)
	if resp.StatusCode != 404 {
		t.Fatalf("unforced token unknown model: %d", resp.StatusCode)
	}

	// 开启强制映射
	if err := env.st.UpdateToken(context.Background(), env.tok.ID, store.TokenUpdate{
		Name: env.tok.Name, Enabled: true, ForceMappingID: targetMapping.ID,
	}); err != nil {
		t.Fatalf("UpdateToken: %v", err)
	}

	// 任意不存在的 model 也路由到强制标准名
	resp = env.chat(t, `{"model":"totally-unknown","messages":[]}`)
	body := readBody(t, resp)
	if resp.StatusCode != 200 || !strings.Contains(body, "from-target") {
		t.Fatalf("forced request: %d %s", resp.StatusCode, body)
	}
	if !strings.Contains(target.lastBody(), `"model":"target-upstream"`) {
		t.Errorf("upstream model not replaced by forced mapping entity: %s", target.lastBody())
	}

	// 即使客户端请求的是另一个已存在的标准名，仍走强制标准名
	resp = env.chat(t, `{"model":"other-std","messages":[]}`)
	body = readBody(t, resp)
	if resp.StatusCode != 200 || !strings.Contains(body, "from-target") {
		t.Fatalf("forced request to other mapping: %d %s", resp.StatusCode, body)
	}
	if other.hits.Load() != 0 {
		t.Errorf("non-forced mapping must not be hit: %d", other.hits.Load())
	}

	// 日志：requested 是客户端原名，canonical 是强制标准名，actual 是模型实体名
	logs, total, _ := env.st.ListLogs(context.Background(), store.LogFilter{Page: 1, Size: 10})
	if total != 2 {
		t.Fatalf("expected 2 success logs, got %d", total)
	}
	l := logs[0] // 最新一条
	if l.ModelRequested != "other-std" || l.ModelCanonical != "target-std" || l.ModelActual != "target-upstream" {
		t.Errorf("forced log models: requested=%q canonical=%q actual=%q",
			l.ModelRequested, l.ModelCanonical, l.ModelActual)
	}

	// model 字段仍必填（缺失 → 400）
	resp = env.chat(t, `{"messages":[]}`)
	readBody(t, resp)
	if resp.StatusCode != 400 {
		t.Errorf("missing model must stay 400: %d", resp.StatusCode)
	}

	// /v1/models 保持现状：仍返回全部可用标准名
	req, _ := http.NewRequest(http.MethodGet, env.client.URL+"/v1/models", nil)
	req.Header.Set("Authorization", "Bearer "+env.tok.Token)
	mresp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	models := readBody(t, mresp)
	if !strings.Contains(models, `"id":"target-std"`) || !strings.Contains(models, `"id":"other-std"`) {
		t.Errorf("/v1/models must stay unchanged for forced token: %s", models)
	}

	// 强制映射无可用模型 → 503
	empty := env.addMapping(t, "empty-std")
	if err := env.st.UpdateToken(context.Background(), env.tok.ID, store.TokenUpdate{
		Name: env.tok.Name, Enabled: true, ForceMappingID: empty.ID,
	}); err != nil {
		t.Fatalf("UpdateToken empty mapping: %v", err)
	}
	resp = env.chat(t, `{"model":"whatever","messages":[]}`)
	readBody(t, resp)
	if resp.StatusCode != 503 {
		t.Errorf("forced mapping without models: %d", resp.StatusCode)
	}
}

func TestFinishStreamReportsProgress(t *testing.T) {
	body := strings.Join([]string{
		`data: {"choices":[{"delta":{"role":"assistant"}}]}`,
		`data: {"choices":[{"delta":{"content":"你"}}]}`,
		`data: {"choices":[{"delta":{"content":"好"}}]}`,
		`data: {"choices":[{"delta":{"reasoning_content":"嗯"}}]}`,
		`data: {"choices":[],"usage":{"prompt_tokens":3,"completion_tokens":3}}`,
		`data: [DONE]`,
		``,
	}, "\n\n")

	rec := httptest.NewRecorder()
	entry := &store.LogEntry{}
	var reports []int
	finishStreamWithProgress(context.Background(), rec, io.NopCloser(strings.NewReader(body)), entry, time.Now(),
		func(n int) { reports = append(reports, n) })

	if entry.Status != store.LogStatusSuccess || entry.ResponseBody == "" {
		t.Fatalf("stream not finalized: %+v", entry)
	}
	if entry.CompletionTokens == nil || *entry.CompletionTokens != 3 {
		t.Errorf("usage not parsed: %+v", entry.CompletionTokens)
	}
	// 无论流多短，收口时都要上报一次最终近似值
	if len(reports) == 0 || reports[len(reports)-1] != 3 {
		t.Errorf("final progress report: %v", reports)
	}
}

// 原生 Responses 透传时，上游的终态事件后面可能连一个空行一起发出来；relay 在读到
// 终态就停流，必须自己把这个空行补上，否则严格按 SSE 事件分派的客户端（codex 等）
// 会一直认为「流在 response.completed 之前断了」，反复重连。
func TestEngineNativeResponsesStreamTerminatesTerminalEvent(t *testing.T) {
	up := newFakeUpstream(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/responses" {
			t.Errorf("upstream path = %q, want /responses", r.URL.Path)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		io.WriteString(w, "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"r1\",\"status\":\"in_progress\"}}\n\n")
		fl.Flush()
		// 终态事件不带结尾空行，模拟上游关流前只写了 data 行
		io.WriteString(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"r1\",\"status\":\"completed\",\"usage\":{\"input_tokens\":7,\"output_tokens\":3}}}\n")
		fl.Flush()
	})
	defer up.close()

	env := newTestEnv(t, 5*time.Second)
	ch, m := env.addModel(t, "ch", up.url(), "m1")
	env.markNative(t, ch)
	env.addMapping(t, "m1", m.ID)

	resp := env.responses(t, `{"model":"m1","input":"hi","stream":true}`)
	body := readBody(t, resp)
	if resp.StatusCode != 200 {
		t.Fatalf("status=%d body=%s", resp.StatusCode, body)
	}
	if !strings.Contains(body, "event: response.completed") {
		t.Fatalf("terminal event missing: %q", body)
	}
	if !strings.HasSuffix(body, "}\n\n") {
		t.Errorf("terminal SSE event is not terminated by a blank line: %q", body)
	}
	logs, _, _ := env.st.ListLogs(context.Background(), store.LogFilter{Page: 1, Size: 10})
	if len(logs) == 0 || logs[0].Status != "success" {
		t.Fatalf("stream log: %+v", logs)
	}
}
