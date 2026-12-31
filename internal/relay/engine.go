package relay

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"pengapi/internal/httpx"
	"pengapi/internal/relay/provider"
	"pengapi/internal/relay/responses"
	"pengapi/internal/store"
)

const logWriteTimeout = 5 * time.Second

// 客户端断开后日志仍要落盘，故 DB 操作用脱离请求生命周期的 ctx
func detachedCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), logWriteTimeout)
}

// finishLog 只做一次落库：进行中的尝试本来就在内存里，不写 DB。
// panic 被 Recoverer 兜住时 defer 仍会执行，此时终态可能为空或仍是 processing，
// 两者都必须显式收口，不能写出没有终态的行。
func (e *Engine) finishLog(key string, entry *store.LogEntry) {
	e.store.EndAttempt(key)
	if entry.Status == "" || entry.Status == store.LogStatusProcessing {
		entry.Status = store.LogStatusFailed
		entry.Error = "interrupted: request did not finish"
	}
	ctx, cancel := detachedCtx()
	defer cancel()
	if _, err := e.store.InsertLog(ctx, *entry); err != nil {
		log.Printf("insert request log: %v", err)
	}
}

// progressReporter 把流式已输出 token 写进内存行；key 为空时不跟踪。
func (e *Engine) progressReporter(key string) func(int) {
	if key == "" {
		return nil
	}
	return func(n int) { e.store.SetAttemptProgress(key, n) }
}

// disableCandidate 把这次失败的模型实体临时禁用一段时间（默认 10 分钟，由 PENG_AUTO_DISABLE_SECONDS 配置）。
// 只在「会触发降级」的失败上调用：429/5xx/网络错误/超时说明上游这个模型当前不可用；
// 其余 4xx 是请求本身的问题（参数、鉴权），禁用模型既治不了病也会误伤，故不调用。
// 禁用只写 disabled_until，到期自动恢复，没有额外的状态列。
func (e *Engine) disableCandidate(cand store.Candidate) {
	if e.autoDisable <= 0 || cand.ModelID == 0 {
		return
	}
	until := time.Now().UTC().Add(e.autoDisable).Unix()
	ctx, cancel := detachedCtx() // 客户端可能已断开，禁用仍然要生效
	defer cancel()
	if err := e.store.SetModelDisabled(ctx, cand.ModelID, until); err != nil {
		log.Printf("auto disable model %d: %v", cand.ModelID, err)
	}
}

// failover 收口一次「会降级到下一模型」的失败：失败原因仍在 run 里汇总，这里额外临时禁用该模型实体。
func (e *Engine) failover(cand store.Candidate, res attemptResult) attemptResult {
	if res.failure != "" {
		e.disableCandidate(cand)
	}
	return res
}

// dispatch 收集一次客户端请求在整轮重试里不变的信息。
// 只有 run / tryCandidate 能看到它，辅助函数通过 attemptResult 返回结论。
type dispatch struct {
	w          http.ResponseWriter
	r          *http.Request
	tok        *store.Token
	mapping    *store.Mapping
	candidates []store.Candidate
	surface    surface
	requestID  string
	agent      string
	failures   []string
}

// attemptResult 是一次上游尝试对重试循环的输出，不携带写响应或改状态的能力。
type attemptResult struct {
	done    bool
	failure string
}

func (e *Engine) run(d *dispatch) {
	d.surface.applyOverrides(d.mapping.ParameterOverrides)
	for i, cand := range d.candidates {
		result := e.tryCandidate(d, i, cand)
		if result.failure != "" {
			d.failures = append(d.failures, result.failure)
		}
		if result.done {
			return
		}
	}
	httpx.OpenAIError(d.w, http.StatusServiceUnavailable,
		"all models failed: "+strings.Join(d.failures, "; "))
}

// tryCandidate 处理一次上游尝试。日志在请求进入时先写一行 processing，
// 由 defer 统一回填终态：finishStream 是同步的，返回时 entry 已填完整，
// 因此流式与非流式走同一条收口路径。
func (e *Engine) tryCandidate(d *dispatch, attempt int, cand store.Candidate) attemptResult {
	p, ok := e.providers.For(cand.Channel.Type)
	if !ok {
		return attemptResult{failure: fmt.Sprintf("%s: unknown channel type %q", cand.Channel.Name, cand.Channel.Type)}
	}
	prepared, err := d.surface.attempt(cand)
	if err != nil {
		httpx.OpenAIError(d.w, http.StatusBadRequest, "invalid request body")
		return attemptResult{done: true}
	}
	reqBody := prepared.body
	stream := d.surface.isStream()
	entry := store.LogEntry{
		RequestID: d.requestID, Attempt: attempt + 1,
		TokenID: &d.tok.ID, TokenName: d.tok.Name, Agent: d.agent,
		ModelRequested: d.surface.modelName(), ModelCanonical: d.mapping.Name, ModelActual: cand.ModelName,
		ChannelID: &cand.Channel.ID, ChannelName: cand.Channel.Name,
		Stream: stream, RequestBody: string(reqBody),
		CreatedAt: time.Now().UTC(),
	}
	key := e.store.BeginAttempt(store.NewActiveAttempt(entry))
	defer e.finishLog(key, &entry)

	start := time.Now()
	ep := provider.Endpoint{BaseURL: cand.Channel.BaseURL, APIKey: cand.Channel.APIKey}
	upReq := provider.ChatRequest{Model: cand.ModelName, Body: reqBody, Stream: stream}
	var res provider.Result
	if prepared.mode == modeNative {
		res, err = p.Responses(d.r.Context(), ep, upReq)
	} else {
		res, err = p.Chat(d.r.Context(), ep, upReq)
	}
	entry.LatencyMS = time.Since(start).Milliseconds()

	if err != nil {
		return e.failover(cand, transportFailure(d.r.Context(), &entry, cand, err))
	}
	entry.HTTPStatus = &res.HTTPStatus
	if res.OK() {
		if stream {
			// p.Chat/p.Responses 返回即收到上游响应头，此刻耗时即首字耗时。
			entry.FirstByteMS = entry.LatencyMS
			proc := streamProcessor(prepared.mode, d.surface.modelName())
			streamWithProcessor(d.r.Context(), d.w, res.Stream, &entry, start, e.progressReporter(key), proc)
			return attemptResult{done: true}
		}
		switch prepared.mode {
		case modeNative:
			writeNativeResponsesSuccess(d.w, &entry, res)
		case modeTranslated:
			return e.writeTranslatedSuccess(d, cand, &entry, res)
		default:
			writeSuccess(d.w, &entry, res)
		}
		return attemptResult{done: true}
	}
	return e.failover(cand, httpFailure(d.w, &entry, cand, res))
}

// streamProcessor 按本次尝试的协议模式选择流式处理器：
// chat 透传、原生 Responses 透传、chat→Responses 事件翻译。
func streamProcessor(mode responseMode, model string) sseProcessor {
	switch mode {
	case modeNative:
		return &responses.NativeStreamProcessor{}
	case modeTranslated:
		return responses.NewStreamTranslator(model)
	default:
		return &chatPassthroughProcessor{}
	}
}

// writeTranslatedSuccess 把 chat 非流式响应翻译成 Responses 对象再返回。
// 上游 2xx 但响应体无法解析时按可降级失败处理（上游返回了坏数据）。
func (e *Engine) writeTranslatedSuccess(d *dispatch, cand store.Candidate, entry *store.LogEntry, res provider.Result) attemptResult {
	out, err := responses.TranslateResponse(res.Body, d.surface.modelName())
	if err != nil {
		entry.ResponseBody = string(res.Body)
		entry.Status = store.LogStatusFailed
		entry.Error = "translate response: " + err.Error()
		return e.failover(cand, attemptResult{failure: cand.Channel.Name + ": translate response: " + err.Error()})
	}
	w := d.w
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(res.HTTPStatus)
	w.Write(out)
	entry.Status = store.LogStatusSuccess
	entry.ResponseBody = string(out)
	entry.PromptTokens, entry.CompletionTokens, entry.PromptCacheHitTokens = responses.ParseUsage(out)
	return attemptResult{done: true}
}

// writeNativeResponsesSuccess 处理原生 Responses 非流式响应：原样透传，按 Responses 口径解析 usage。
func writeNativeResponsesSuccess(w http.ResponseWriter, entry *store.LogEntry, res provider.Result) {
	ct := res.Header.Get("Content-Type")
	if ct == "" {
		ct = "application/json"
	}
	w.Header().Set("Content-Type", ct)
	w.WriteHeader(res.HTTPStatus)
	w.Write(res.Body)
	entry.Status = store.LogStatusSuccess
	entry.ResponseBody = string(res.Body)
	entry.PromptTokens, entry.CompletionTokens, entry.PromptCacheHitTokens = responses.ParseUsage(res.Body)
}

func transportFailure(ctx context.Context, entry *store.LogEntry, cand store.Candidate, err error) attemptResult {
	entry.Status = store.LogStatusFailed
	entry.Error = err.Error()
	if ctx.Err() != nil {
		entry.Error = "client aborted: " + err.Error()
		return attemptResult{done: true} // 客户端已走，只记日志，不再降级
	}
	return attemptResult{failure: cand.Channel.Name + ": " + err.Error()}
}

func writeSuccess(w http.ResponseWriter, entry *store.LogEntry, res provider.Result) {
	ct := res.Header.Get("Content-Type")
	if ct == "" {
		ct = "application/json"
	}
	w.Header().Set("Content-Type", ct)
	w.WriteHeader(res.HTTPStatus)
	w.Write(res.Body)
	entry.Status = store.LogStatusSuccess
	entry.ResponseBody = string(res.Body)
	entry.PromptTokens, entry.CompletionTokens, entry.PromptCacheHitTokens = parseUsage(res.Body)
}

func httpFailure(w http.ResponseWriter, entry *store.LogEntry, cand store.Candidate, res provider.Result) attemptResult {
	entry.ResponseBody = string(res.Body)
	if res.HTTPStatus == 429 || res.HTTPStatus >= 500 {
		entry.Status = store.LogStatusFailed
		entry.Error = fmt.Sprintf("upstream %d", res.HTTPStatus)
		return attemptResult{failure: fmt.Sprintf("%s: upstream %d", cand.Channel.Name, res.HTTPStatus)}
	}
	// 其余 4xx：原样透传，不降级
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(res.HTTPStatus)
	w.Write(res.Body)
	entry.Status = store.LogStatusFailed
	entry.Error = fmt.Sprintf("upstream %d (not retryable)", res.HTTPStatus)
	return attemptResult{done: true}
}
