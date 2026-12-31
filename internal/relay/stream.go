package relay

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"time"

	"pengapi/internal/store"
)

// progressInterval 是流式进度写内存的节流间隔；前端 3s 轮询，1s 足够。
const progressInterval = time.Second

// doneSentinel 是 OpenAI SSE 的流结束标记载荷。
var doneSentinel = []byte("[DONE]")

// sseProcessor 把上游 SSE 行转换为写给客户端的行，并在旁路维护结束判定、
// 用量与近似进度。chat 透传 / 原生 Responses 透传 / 翻译成 Responses 三种
// 流式路径共用同一套收口逻辑，差异只在处理器实现。
type sseProcessor interface {
	// Process 消费一行上游 SSE，返回要写给客户端的字节（可为 nil）。
	Process(line []byte) []byte
	// Done 报告是否已读到协议结束标记，读到后停止读流。
	Done() bool
	// Finalize 在上游直接 EOF（没有结束标记）时补齐收尾字节。
	Finalize() []byte
	Usage() (prompt, completion, cacheHit *int)
	// Progress 是近似已输出 token 数（chunk 计数）。
	Progress() int
	// Failure 返回协议内错误（如 response.failed 事件），空串表示正常。
	Failure() string
}

// chatPassthroughProcessor 是 chat 流原样透传的处理器。
type chatPassthroughProcessor struct {
	acc      bytes.Buffer
	progress int
	done     bool
}

func (p *chatPassthroughProcessor) Process(line []byte) []byte {
	p.acc.Write(line)
	p.progress += countStreamDelta(line)
	if isDoneSSELine(line) {
		p.done = true
	}
	return line
}

func (p *chatPassthroughProcessor) Done() bool       { return p.done }
func (p *chatPassthroughProcessor) Finalize() []byte { return nil }
func (p *chatPassthroughProcessor) Progress() int    { return p.progress }
func (p *chatPassthroughProcessor) Failure() string  { return "" }
func (p *chatPassthroughProcessor) Usage() (prompt, completion, cacheHit *int) {
	return parseUsageSSE(p.acc.String())
}

// 透传上游 SSE 到客户端，累积全文并回填 entry；日志由调用方统一落盘。
// 写出响应头后无法降级：客户端断开/上游断流都只影响日志，不再尝试下一模型。
func finishStream(ctx context.Context, w http.ResponseWriter, src io.ReadCloser, entry *store.LogEntry, start time.Time) {
	finishStreamWithProgress(ctx, w, src, entry, start, nil)
}

// finishStreamWithProgress 额外把流式近似已输出 token 通过 onProgress 上报：
// 循环内按 progressInterval 节流，收口时再报一次最终值（短流也有值）。
//
// 收口规则：
//   - 读到协议结束标记立即收口 success 并停止读流。这是协议约定的结束标记，
//     客户端（SDK）收到后往往直接关连接，继续 read 只会拿到 context canceled，
//     把已经完整交付的一次调用误记成 failed；
//   - 读流返回 io.EOF（上游不带结束标记直接关流）记 success，并先让处理器补齐收尾事件；
//   - 其余读错误按 ctx 归因：ctx 已取消 = 下游客户端中途断开（client aborted mid-stream），
//     否则 = 上游断流（stream interrupted）；
//   - 写客户端失败记 client disconnected；
//   - 处理器报告协议内错误（如 response.failed）记 failed。
func finishStreamWithProgress(ctx context.Context, w http.ResponseWriter, src io.ReadCloser, entry *store.LogEntry, start time.Time, onProgress func(int)) {
	streamWithProcessor(ctx, w, src, entry, start, onProgress, &chatPassthroughProcessor{})
}

func streamWithProcessor(ctx context.Context, w http.ResponseWriter, src io.ReadCloser, entry *store.LogEntry, start time.Time, onProgress func(int), proc sseProcessor) {
	defer src.Close()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)

	var acc bytes.Buffer
	lastReport := time.Now() // 从首字开始计时，避免第一个 chunk 就上报一个极小的值
	// complete 是唯一的收口：回填总耗时、状态、响应体与用量，并上报最终近似值。
	complete := func(status, errMsg string) {
		entry.LatencyMS = time.Since(start).Milliseconds()
		entry.Status = status
		entry.Error = errMsg
		entry.ResponseBody = acc.String()
		if status == store.LogStatusSuccess {
			entry.PromptTokens, entry.CompletionTokens, entry.PromptCacheHitTokens = proc.Usage()
		}
		if onProgress != nil {
			onProgress(proc.Progress())
		}
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		complete(store.LogStatusFailed, "streaming unsupported by response writer")
		return
	}

	writeOut := func(out []byte) bool {
		if len(out) == 0 {
			return true
		}
		if _, werr := w.Write(out); werr != nil {
			complete(store.LogStatusFailed, "client disconnected: "+werr.Error())
			return false
		}
		flusher.Flush()
		acc.Write(out)
		if onProgress != nil && time.Since(lastReport) >= progressInterval {
			onProgress(proc.Progress())
			lastReport = time.Now()
		}
		return true
	}

	reader := bufio.NewReaderSize(src, 64<<10)
	for {
		line, err := reader.ReadBytes('\n')
		if len(line) > 0 {
			if !writeOut(proc.Process(line)) {
				return
			}
			if proc.Done() {
				// SSE 的事件由空行派发。终态事件（response.completed 等）的数据行
				// 之后上游还会紧跟一个空行，而这里已经停止读流了：少了这个空行，
				// 严格按事件分派的客户端（如 codex / OpenAI Responses SDK）会认为
				// 流在终态事件之前就断了，于是反复重连、永远收不到终态。
				// 已经写出的字节没有以空行收尾时补一个换行，把当前事件收尾。
				if !bytes.HasSuffix(acc.Bytes(), []byte("\n\n")) {
					if !writeOut([]byte("\n")) {
						return
					}
				}
				if f := proc.Failure(); f != "" {
					complete(store.LogStatusFailed, f)
				} else {
					complete(store.LogStatusSuccess, "")
				}
				return
			}
		}
		if err == nil {
			continue
		}
		switch {
		case err == io.EOF:
			// 上游没给结束标记直接关流：处理器可能还有收尾事件要发给客户端
			if tail := proc.Finalize(); len(tail) > 0 {
				if !writeOut(tail) {
					return
				}
			}
			if f := proc.Failure(); f != "" {
				complete(store.LogStatusFailed, f)
			} else {
				complete(store.LogStatusSuccess, "")
			}
		case ctx.Err() != nil:
			complete(store.LogStatusFailed, "client aborted mid-stream")
		default:
			complete(store.LogStatusFailed, "stream interrupted: "+err.Error())
		}
		return
	}
}

// ssePayload 取出 `data:` 行的载荷（去掉首尾空白），非 data 行返回 nil。
func ssePayload(line []byte) []byte {
	s := bytes.TrimSpace(line)
	if !bytes.HasPrefix(s, []byte("data:")) {
		return nil
	}
	return bytes.TrimSpace(s[len("data:"):])
}

// isDoneSSELine 判断一行是否为 OpenAI 流结束标记 `data: [DONE]`。
func isDoneSSELine(line []byte) bool {
	payload := ssePayload(line)
	return len(payload) > 0 && bytes.Equal(payload, doneSentinel)
}

// countStreamDelta 把一行 SSE 换算成近似 token 数：含非空 delta.content 或
// reasoning_content 的 chunk 记 1，同一 chunk 多个 choices 不重复计。
func countStreamDelta(line []byte) int {
	payload := ssePayload(line)
	if len(payload) == 0 || bytes.Equal(payload, doneSentinel) {
		return 0
	}
	var v struct {
		Choices []struct {
			Delta struct {
				Content          string `json:"content"`
				ReasoningContent string `json:"reasoning_content"`
			} `json:"delta"`
		} `json:"choices"`
	}
	if json.Unmarshal(payload, &v) != nil {
		return 0
	}
	for _, c := range v.Choices {
		if c.Delta.Content != "" || c.Delta.ReasoningContent != "" {
			return 1
		}
	}
	return 0
}
