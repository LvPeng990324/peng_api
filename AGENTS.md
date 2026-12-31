# AGENTS.md — peng_api

面向 AI agent 的项目说明。**修改代码、架构或约定后必须同步更新本文件**；详细实现以代码为准，不再另维护重复的设计文档。

## 项目是什么

自用 LLM API 分发网关：多上游渠道 → 统一 OpenAI 格式 `/v1` 出口。Go 单二进制 + SQLite，按模型映射自己的尝试顺序分发、失败降级，记录完整请求日志。

## 常用命令

- 构建：`go build -o peng_api .`
- 前端构建：`cd web && npm run build`（`web/dist/` 不进 git，go build 前先构建；线上打包用 `npm ci && npm run build`；`npm run dev` 起 Vite 开发服务器，`/api` 代理到 :8080）
- 测试：`go test ./...`（转发路径改动后加 `-race` 跑一遍）
- 运行：`./peng_api`（配置见 `.env`，可复制 `.env.example`；也可用 `-admin-password` 等 flag 或 `PENG_*` 环境变量）
- 静态检查：`go vet ./...`

## 目录结构

- `main.go` — 装配入口（config→store→provider→engine→admin→web→server）
- `internal/config` — flag/env/.env 配置解析（优先级：flag > 环境变量 > .env > 默认值）
- `internal/store` — SQLite 访问层（channels/models/mappings/tokens/logs 按资源分文件；models 是渠道下的模型实体，mappings 是标准名模型映射）；`migrate.go` 维护静态补列清单（`schema_test.go` 校验与 DDL 一致），`errors.go` 定义领域错误，`logs.go` 用 `logColumns` 作为唯一列清单，`active.go` 是进行中尝试的内存注册表（不落库）
- `internal/relay` — 转发引擎：`handler.go`（/v1 入口）、`surface.go`（请求外观抽象 chat/responses，按候选渠道选原生透传或翻译）、`request.go`（请求体唯一载体）、`engine.go`（重试循环）、`stream.go`（SSE 泵与处理器接口）、`util.go`（工具）；`internal/relay/responses` 是 Responses↔Chat 纯函数翻译层（请求/非流式响应/流式事件状态机/原生响应与流解析），不依赖 HTTP 与存储
- `internal/relay/provider` — 上游协议抽象；`Provider` 接口为 `Chat`（/chat/completions）/ `Responses`（/responses）/ `ListModels`，新增协议（如 anthropic）在此实现并注册进 `main.go` 的 Registry
- `internal/auth` — Bearer 中间件 + 管理端 session
- `internal/httpx` — 两类 HTTP 响应与内部错误的唯一实现
- `internal/admin` — 管理 API（`handler.go` 是组合根，按资源持有最小依赖的子 handler；`helpers.go` 提供 id/渠道解析）
- `web/` — Vue3 SPA（Vite 工程：Vue 3 SFC + Ant Design Vue 4 按需引入）；`views/` 放页面，`components/` 放各页拆出的弹窗组件；`state.js`/`selectors.js`/`resources.js` 分别是状态、选择器、加载逻辑，`store.js` 只做 re-export；`npm run build` 产出 `dist/` 并由 `embed.go` 经 `//go:embed all:dist` 打进二进制；`dist/` 不提交进 git（本地/线上构建时生成），`node_modules/` 忽略；非 API 未命中路径回退 `index.html`

## 关键约定（改了会破坏东西的地方）

- **HTTP 入口边界**：`/v1/*` 是 Bearer token 鉴权的客户端 API（`/v1/chat/completions`、`/v1/responses`、`/v1/models`），`/api/*` 是 session 鉴权的管理 API（login 除外），`/` 是静态 SPA
- **CGO 必须为 0**：SQLite 只用 modernc.org/sqlite，不引入任何 CGO 依赖
- **请求路径禁止 panic**：错误显式处理；chi Recoverer 兜底
- **时间戳一律 Go 端写 UTC**（time.Now().UTC()），不依赖 DB DEFAULT；扫描 DATETIME 列进 time.Time
- **sql.DB 必须 SetMaxOpenConns(1)**（单写者 + :memory: 测试安全）
- **旧库迁移**：检测到 `model_aliases` 时 DROP 重建 `models/model_aliases/channel_models/channels`，保留 tokens/request_logs；新增列要同时改 `schema` DDL 与 `addedColumns` 静态表（由 `TestAddedColumnsMatchSchema` 强制校验一致），再经 `ensureColumn` 幂等补齐
- **数据模型是三级结构**：`channels 1─n models(模型实体) n─n model_mappings(标准名)`；渠道只与模型实体关联，标准名只与模型实体关联；context_length/max_output_tokens/parameter_overrides 参数放在标准名侧
- **绑定关系可双向编辑**：映射页 `PUT /api/mappings/{id}` 的 `model_ids` 按标准名维度全量替换，传入顺序同时决定新的尝试顺序（`model_mapping_models.sort_order` 从 0 递增）；模型页 `PUT /api/models/{id}` 的 `mapping_ids`（`*[]int64`，nil=不动绑定、非 nil 含空数组=全量替换）按模型维度全量替换，只增删关系、不打乱该映射已排好的顺序，新绑定追加到对应映射末尾（`store.replaceModelMappings`），`GET /api/models` 返回 `mapping_ids` 供回显。改名、`disable_seconds` 与绑定替换在同一事务内（`store.ModelUpdate`，字段为 nil 表示不动该维度），失败整体回滚（无效 id 返回 400、模型不存在返回 404）。`POST /api/models` 创建是幂等的（重名返回已有实体），**不接受** `mapping_ids`，避免误改已有模型的绑定
- **映射内模型顺序（每个映射自己一套）**：`model_mapping_models.sort_order`（INTEGER，旧库 ensureColumn 补列默认 0，同值按模型 id ASC 兜底，等价于旧数据初始按模型 id 升序）。渠道没有优先级字段（已从 schema DDL、store 实体、admin DTO、前端表单/列表和排序逻辑下线；旧库残留的 `priority` 列不读不写，可手工 `ALTER TABLE channels DROP COLUMN priority` 清理）。`SelectModels` 只按 `mm.sort_order ASC, m.id ASC` 逐个尝试，仍过滤渠道禁用与临时禁用。拖拽排序接口 `PUT /api/mappings/{id}/models/order` 收 `{model_ids}`，必须是当前绑定集合的完整排列（不增不减不重复，否则 400 / `ErrInvalidReference`），映射不存在 404 / `ErrNotFound`，`store.ReorderMappingModels` 校验与写入同事务，失败不改数据
- **强制参数覆盖**：`model_mappings.parameter_overrides`（JSON 文本列，旧库 ensureColumn 补列）存标准名侧覆盖规则，键是请求体字段名，值有两种形态：**普通值**（如 `temperature: 1`）→ 无条件覆盖；**`{"when": X, "set": Y}`** → 条件覆盖，仅当请求体同名字段的值等于 `X` 时才改写为 `Y`，否则客户端原值透传（字段未出现时同样不覆盖；典型用法：`reasoning_effort: {"when":"none","set":"high"}`，glm-5.4 不接受 none）。转发时对所有降级候选生效，model 字段除外（始终被替换）。识别逻辑在 `store.ParseOverrideRule`（单返回值；map 恰好只含 when/set 两键才算规则），`admin.validateOverrideValue` 复用它判定残缺形态（只有 `{when}`/只有 `{set}`/多键直接 400，不静默当普通对象覆盖）。**`when` 只接受标量**（string/number/bool/null）：配置侧非标量直接 400，转发侧 `OverrideRule.Matches` 也只比较标量、其余一律不命中——interface 比较遇到同类型不可比较值（map/slice）会 panic，而这条路径在请求转发中；数值比较统一按 float64（JSON 解码口径）。前端 `MappingFormModal.vue` 每行有「始终覆盖 / 仅当等于」模式切换，列表页 `overrideSummary` 把条件规则显示为 `k="none"→"high"`，两处判定共用 `utils.isCondRule`（与后端同为「恰好两键」口径）
- **渠道协议与额度类型分离**：`channels.type` 是转发协议，保存渠道时用 `Registry.Has` 校验，未知协议直接 400，不推迟到转发时才降级成 503；`channels.quota_type` 是额度查询类型（由 `admin/quotaSources` 注册，当前 openrouter/kimi/deepseek/new-api/zhipu）。额度通过 `GET /api/channels/{id}/quota` 实时查询，不落库；可用类型经 `GET /api/quota-types` 下发给前端下拉；实现见 `internal/admin/quotas.go`
- **Responses 协议双路径（`/v1/responses`）**：`channels.native_responses`（INTEGER 0/1，旧库 ensureColumn 补列，默认 0）标记上游原生支持 `/responses`。每个候选渠道独立决定走向且降级可跨模式：`native_responses=1` → 客户端 Responses 原文只替换 `model`（+ 覆盖映射）后原样打上游 `/responses`，响应/SSE 原样透传；`native_responses=0` → 用 `internal/relay/responses` 翻译成 Chat Completions 打 `/chat/completions`，非流式/流式响应再翻译回 Responses 格式。逐候选由 `Engine.tryCandidate` 生成 `responseMode`（modeChat/modeNative/modeTranslated），日志的 request_body/response_body 记实际发往上游/返回客户端的原文。翻译请求覆盖 `instructions`/`input`（string 或 message/function_call/function_call_output 数组，reasoning 跳过）/`tools`（仅 function）/`tool_choice`/`max_output_tokens`→`max_tokens`/`reasoning.effort`→`reasoning_effort`/`text.format`→`response_format`/`parallel_tool_calls` 与常用采样参数，流式自动补 `stream_options:{include_usage:true}`；`previous_response_id`、`conversation`、`background:true`、非 function 内置工具与 `item_reference` 翻译路径无法表达，这类请求在候选筛选阶段只保留 `native_responses=1` 的渠道，一个都没有直接 400（静默降级到翻译会丢上下文）。不支持/畸形的输入项或 text.format 返回 400；映射参数覆盖同时作用于两份请求体，原生路径把 chat 键名做等价转换：`reasoning_effort`→`reasoning.effort`、`max_tokens`→`max_output_tokens`、`response_format`→`text.format`（json_schema 展平），其余同名顶层字段
- **渠道连通性测试测两种上游格式**：`POST /api/channels/{id}/test` 一次请求内分别调 `Chat`（`/chat/completions`）与 `Responses`（原生 `/responses`，最小 body `{model, instructions?, input, stream:false}`），返回 `{model, results:{chat:{...}, responses:{...}}}`，每组含 `success/latency_ms/http_status?/error?/request_body/response_body?`，互不阻塞；只报告不改渠道配置，前端在 responses 探测成功且渠道未开 `native_responses` 时给出提示。chat 探测沿用原 system+user 消息结构（system 留空不发 system 消息，responses 同理不带 instructions）
- **额度令牌与转发密钥分离**：`channels.quota_token` 只给额度接口鉴权用（当前仅 new-api 需要，令牌形如 `nap_xxx`），与转发用的 `api_key` 互不影响；`quotaSources` 里 `requiresToken` 的类型保存渠道时必须带令牌（`validateQuotaConfig` 直接 400），前端 `ChannelFormModal` 也据 `/api/quota-types` 的 `requires_token` 决定是否显示「访问令牌」输入框
- **new-api 额度地址跟着渠道走**：new-api 是自建网关，无法写死域名，`quotaSources["new-api"].urlFrom` 取渠道 `base_url` 的 `scheme://host` 拼 `/api/subscription/self`（base_url 带 `/v1` 前缀也能正确推导）；返回里按 `subscriptions[].subscription.status == "active"` 汇总 `amount_used`/`amount_total`（重置时间不展示，字段不解析）
- **new-api 金额换算在展示层**：上游返回的是 quota 单位，`/api/channels/{id}/quota` 额外下发 `quota_per_unit`（`newAPIQuotaPerUnit` = 500000，即 500000 quota = ¥1），`used/limit/remaining` 保持原始 quota 不下折算；换算只在 `Channels.vue` 的 `fmtQuota` 里做，单元格只显示「剩余 / 总额」两个数字（不带货币符号、不加提示）
- **智谱额度是套餐积分窗口**：`quotaSources["zhipu"]` 打固定地址 `GET https://open.bigmodel.cn/api/monitor/usage/quota/limit`（用渠道 `api_key` 鉴权，不需要 `quota_token`），取 `data.limits[]` 里 `type=CREDIT_LIMIT` 的条目，按 `unit` 映射窗口（3 → `5h`，6 → `周`），按 5h、周 的顺序填进 `channelQuota.Windows`（`label`/`remaining`/`limit`），单元格每行显示「剩余 / 总额」。两个坑：上游 `percentage` 是向上取整的整数（已用 0 也可能返回 1）、`remaining` 也不等于 `usage-currentValue`，所以百分比一律不展示也不换算，只用 `remaining` 和 `usage` 两个原始值；上游业务失败是 HTTP 200 + `code != 200`，必须当错误抛而不是当空数据。该接口只有套餐额度口径，**没有账户余额**，按量付费钱包查不到
- **请求匹配**：客户端 model 与标准名大小写敏感精确匹配（无别名），未命中返回 404（`/v1/chat/completions` 与 `/v1/responses` 共用这套匹配、强制映射、参数覆盖与降级）→ 展开绑定的模型实体，按该映射自己的 `sort_order ASC`（同值 `m.id ASC`）逐个尝试，跳过禁用渠道与临时禁用模型；无可用模型返回 503；`/v1/responses` 的 native-only 请求经 `surface.retainCandidates` 过滤后无候选返回 400
- **Token 强制映射模式**：`tokens.force_mapping_id`（INTEGER，旧库 ensureColumn 补列，`0` = 未开启）按映射 id 引用标准名（改名自动跟随）；`PUT /api/tokens/{id}` 收 `force_mapping_id`，负数或映射不存在返回 400（store 返回 `ErrInvalidReference`，校验与写入同事务），`tokenView` 额外下发 `force_mapping_id` + `force_mapping`（JOIN 带出的标准名，供列表展示）。开启后 `/v1/chat/completions` 与 `/v1/responses` 忽略客户端请求的 model（model 字段仍必填，缺失/空串 400），按 `ResolveMappingByID` 取强制标准名并走其绑定/参数覆盖；日志 `model_requested` 保留客户端原名、`model_canonical` 记强制标准名。`GET /v1/models` 不受影响。删除映射时 `store.DeleteMapping` 在同一事务内把引用它的 token `force_mapping_id` 清 0（该列无外键）。前端 Token 编辑弹窗用映射下拉单选（可清空即关闭），Token 页有「强制映射」列，`tabDeps.tokens` 同时刷新 mappings
- **管理端绑定模型列表**：`bound_models` 顺序须与 `SelectModels` 的真实调用顺序对齐（`mm.sort_order ASC, m.id ASC`），禁用渠道 / 临时禁用的模型**原位保留并带状态字段**，不再强制沉底也**不可剔除**（编辑映射的 `model_ids` 由该列表生成并全量替换、拖拽排序提交完整排列，剔除会导致保存时误删绑定或排序被拒）
- **模型可用性 = 渠道 enabled + 不在临时禁用期**，两者都在查询时动态推导，不落库布尔状态（JOIN channels 过滤 + `m.disabled_until <= now`）；无渠道自动禁用、无连续失败统计，渠道启停只有手动
- **模型临时禁用只存过期时间戳**：`models.disabled_until`（INTEGER，unix 秒，旧库 ensureColumn 补列，`0` = 未禁用），**没有**「是否禁用」的状态列——每次请求都用 `disabled_until <= now` 判断，过期自动恢复可命中，不需要任何清理任务。写入只有两处：`PUT /api/models/{id}`（管理端）收 `disable_seconds`（`0` 解除、`>0` 从现在起算，客户端传时长而不是时间戳，规避本机时钟偏差，负数 400），以及转发失败后的自动禁用（`Store.SetModelDisabled`）
- **失败自动禁用**：`PENG_AUTO_DISABLE_SECONDS`（默认 600 = 10 分钟，`0` 关闭）控制时长，`relay.Engine.autoDisable` 由 `NewEngine` 注入；只有「会触发降级」的失败（5xx/429/网络错误/超时）才禁用该模型实体（`engine.failover` 在 `failure != ""` 时调用），其余 4xx 是请求本身的问题，禁用既治不了病也会误伤。写入用脱离请求的 detached ctx，客户端断开也生效
- **模型页标记不可用模型**：`Model.channel_enabled` 由 `ListModels`/`ModelsOfChannel`/`GetModel` JOIN `channels.enabled` 带出（不落库），`Models.vue` 对 `false` 行加 `model-row-off` 类，整行文字加删除线并压暗（操作列除外）；处于临时禁用期的行改用 `model-row-temp`（红字 `#f87171` + 删除线，「临时禁用至」列与操作列不划线），两者都命中时按临时禁用展示。判定统一走 `utils.js` 的 `tempDisabled(row)`（与后端同为 `disabled_until > now` 口径），页面挂载时算一次，不做前端倒计时
- **临时禁用可视化**：模型页有「临时禁用至」列（仅禁用期显示时间）；映射页点「绑定模型数」弹出的 `BoundModelsModal` 里所有绑定行按该映射自己的顺序原位展示、都可整行拖动排序（原生 HTML5 拖拽，松手调 `PUT /api/mappings/{id}/models/order` 立即保存，失败回滚并提示），临时禁用行整行红字并给「临时禁用至 xxx」，不占「调用顺序」编号（禁用渠道行编号同样跳过）；编辑模型弹窗的「临时禁用时长」是「数字 + 分钟/小时/天」两段输入，提示行显式写出当前状态与「填 0 保存即解除」，避免用户什么都没改就拿走禁用
- **渠道页排序**：`selectors.js` 的 `sortedChannels` 按「启用在前、已停用沉底 → id ASC」排序，停用的渠道始终排在列表最下面
- **列表禁用行统一划线**：渠道页与模型页对被禁用/停用的行都用同一种视觉——`customRow` 给行加类（`ch-row-off` / `model-row-off`），scoped `:deep()` 对 `td` 加 `line-through` + `#94a3b8`，状态列（`className: 'col-status'`的状态标签）与操作列用 `:not()` 排除，别把删除线画到 tag 和按钮上。模型页的临时禁用行是同一套机制的另一档配色（`model-row-temp`：`line-through` + `#f87171`），红字表示「暂时不可用、会自动恢复」，与渠道禁用的灰字区分开
- **弹窗宽度统一走 `utils.js` 的 `MODAL_WIDTH`**：`sm/md/lg/xl` 四档，值是 CSS `min(上限px, 92~94vw)`，宽屏按内容量给足、窄屏自动收窄，不需要监听 resize（antd 的 `width` 接受字符串并直接作为内联样式）。新增弹窗按内容选档：字段极少的 `sm`、常规表单/两列表格 `md`、多列排布的表单与多列表格 `lg`、长列表与请求详情 `xl`；不要再写死 `width="860px"`
- **`GET /v1/models`**：只返回至少绑定一个可用模型实体（渠道启用且未临时禁用）的标准名，OpenAI 格式附带标准名侧参数（NULL 省略）
- **发往上游的 model 字段总是被替换**为模型实体的 name（上游真实模型名）
- **上游 4xx（除 429）不重试**，原样透传；5xx/429/网络错误/超时才降级到下一模型，且只有这类降级失败会触发该模型的临时禁用
- **流式**：写出响应头后不再降级；日志 response_body 存发给客户端的完整 SSE 文本（chat/原生透传即上游原文，翻译路径是翻译后的事件流）
- **流式收口规则**（`streamWithProcessor` + `sseProcessor` 抽象，`http_status` 是上游响应码、`status` 是本次尝试的收口结果，200 也可以是 failed）：三种处理器——`chatPassthroughProcessor`（chat 原样透传，`finishStream`/`finishStreamWithProgress` 是它的薄封装）、`responses.NativeStreamProcessor`（原生 Responses 旁路转发，遇 `response.completed`/`response.incomplete`/`response.failed` 收口，usage 取事件内 `response.usage`）、`responses.StreamTranslator`（chat SSE → Responses 事件状态机，`[DONE]`/EOF 时补齐 `response.completed` 等收尾事件，不把 `[DONE]` 转发给客户端）。共同规则：
  - 读到协议结束标记（chat 是 `data: [DONE]`，原生 Responses 是终态事件）立即收口并停止读流——SDK 收到后常直接关连接，继续 read 只会拿到 `context canceled`，会把已完整交付的调用误记成 failed；
  - 读流返回 `io.EOF`（上游不带结束标记直接关流）记 success，翻译/原生路径先让处理器 `Finalize` 补齐收尾事件；
  - 其余读错误按 ctx 归因：`ctx.Err() != nil` → `client aborted mid-stream`（下游客户端中途断开，不是上游问题），否则 → `stream interrupted: <err>`（上游断流）；
  - 写客户端失败 → `client disconnected: <err>`；处理器 `Failure()` 非空（如 `response.failed` 事件、上游在流内返回 error）→ failed 并记该错误；`ctx` 由 `tryCandidate` 传入 `d.r.Context()`，是区分「客户端断开」与「上游断流」的唯一依据
- **日志按上游尝试记录，且请求进入即可见**：每次尝试一行，request_id（UUID）归组同次客户端请求；进行中的尝试**只存在内存**（`store/active.go` 的 `BeginAttempt`/`SetAttemptProgress`/`EndAttempt`/`ActiveAttempts`/`ActiveLog`），发往上游前登记即可被日志页看到，结束时 `finishLog` 一次 `InsertLog` 落库并 `EndAttempt` 释放——**每次尝试只有 1 次 DB 写**，进程崩溃时内存行随进程消失，`request_logs` 里永远不会出现 `processing` 行，也不需要僵尸行清理。状态常量仍在 `store`（`LogStatusProcessing` 只用于内存行）；`created_at` 用登记时的 `StartedAt`，语义是**请求开始时间**，时间范围筛选与保留清理都按这个时间；启动时及每 24h 清理过期日志
- **流式 token 进度是内存近似值**：chat 由 `countStreamDelta` 把含非空 `delta.content`/`reasoning_content` 的 SSE chunk 记 1（同一 chunk 多 choices 不重复计），翻译路径由 `StreamTranslator` 按含可见增量（reasoning/content/tool 参数）的 chat chunk 记 1，原生 Responses 由 `NativeStreamProcessor` 按 `response.output_text.delta`/`response.reasoning_summary_text.delta`/`response.function_call_arguments.delta` 事件记 1；各处理器按 `progressInterval=1s` 节流写内存、收口时再报一次最终值；SSE 行解析统一走 `ssePayload`（`data:` 后载荷），`[DONE]` 判定走 `isDoneSSELine`；它是 chunk 计数近似，与上游 usage 不等价，只在 processing 行以 `live_completion_tokens` 展示并标「约」，不能当用量统计用
- **日志模型三列**：`model_requested`（客户端原始名）/`model_canonical`（命中标准名）/`model_actual`（本次尝试发往上游的模型实体名，由 engine 写入 cand.ModelName）；`model_actual` 对旧库用 ensureColumn 幂等补列，历史日志为空串，模型模糊筛选同时匹配三列；日志页模型列主行显示标准名、下方用 `.ch-remark` 灰色小字显示实际名
- **落库用脱离请求 ctx 的 detached ctx（5s 超时）**，防止客户端断开丢日志；落库失败只记日志，不影响已经结束的尝试；panic 被 Recoverer 兜住时 defer 仍执行，`finishLog` 把空状态或仍为 `processing` 都兜底成 `failed/interrupted` 后再落库
- **日志页实时性**：`Logs.vue` 3s 静默轮询（不置 loading、in-flight 防重入），仅第 1 页生效，提供「自动刷新」开关，`document.hidden` 暂停、切回可见立即刷一次，`onUnmounted` 清 timer 与事件监听；进行中的行来自 `GET /api/logs` 的 `live` 数组（**只在 `page=1` 返回、不占分页槽位、不计入 total**），前端拼在 `data` 前面、`row-key` 用 `live_key`（见 `utils.js` 的 `logRowKey`），详情走 `GET /api/logs/live/{key}`；`processing` 行的「已运行」由 `created_at` + 前端本地时钟（`fmtElapsed`）算出；状态标签/颜色/文案统一走 `statusLabel`/`statusTagColor`/`statusTextColor`
- **live 桌面查询的筛选要跟着 SQL 走**：`LogFilter.matchActive` 在 Go 侧复刻 `LogFilter.where` 的模糊匹配/相等/时间范围语义，新增筛选条件时必须两处同步；`ActiveAttempts` 返回值拷贝，避免读锁外看到被并发修改的字段
- **早期失败不记日志**：401（在 `auth.Bearer` 中间件）、请求体解析 400、`model not found` 404、无可用模型 503 都在 `run` 之前返回，维持不落日志；日志表只含真实上游尝试，`newUUID()` 保持在 `handler.go` 解析成功之后
- **日志 `agent` 字段**记录下游调用方：`X-Client-Name` 请求头优先，缺省回落 `User-Agent`
- **详情弹窗的请求体默认只显示 user 消息**：`utils.js` 的 `requestText` 抽 `messages` 里 `role=user` 的文本（多模态 content 数组只取 `text` 部分，图片等非文本部分显示 `[类型]` 占位，避免 base64 撑爆详情），首行给 `model` + 角色分布（`system 1 / user 4 / assistant 15 / tool 13`）；跳过 system 提示词、tools 定义与 tool 结果。`LogDetailModal.vue` 里「查看原文 / 只看用户消息」切换走 `state.viewReqRaw`，复制按钮跟随当前视图；响应体侧对应 `sseText`/`parseSSE`，同样有 `state.viewRaw` 切换
- 客户端错误格式 `{"error":{"message","type","code"}}`；管理 API `{"error":"..."}`
- 管理端 session 在内存中，重启失效是预期行为；Token 响应统一用 `tokenView`（列表 `maskedTokenView` 打码，创建与详情 `fullTokenView` 给完整值）
- 新增/修改管理 API 时同步改 `web/src/` 下对应页面（views/ 与 components/）、`api.js`，以及 `resources.js`（加载）/ `selectors.js`（派生数据）；`store.js` 只做 re-export
- **上游协议扩展**：实现 `provider.Provider` 接口（Chat/Responses/ListModels），在 main.go 注册；对下游永远暴露 OpenAI 格式（chat 与 Responses 两个入口）

## 测试约定

- store 测试用 `:memory:`；relay/provider 测试用 httptest.Server 假上游
- 新功能先写失败测试再实现（TDD）

## 代码结构约定

- **HTTP 响应与内部错误只有一处实现** `internal/httpx`：`JSON` / `Error`（管理端）/ `OpenAIError`（`/v1`）/ `DecodeAdminJSON` / `InternalError` / `InternalOpenAIError`；内部错误统一记日志、不回显细节，admin 不再有委托别名
- **store 错误类型化且按错误码分类**：`ErrNotFound` / `ErrConflict` / `ErrInvalidReference`；`classifyConstraintErr` 用 `errors.As` 取 `*sqlite.Error.Code()`（`SQLITE_CONSTRAINT_UNIQUE` / `FOREIGNKEY`），不看错误文本；上层用 `errors.Is` 决定 400/404/500
- **配置/启动期 fail-fast**：`envOrInt` 非法数值返回 error；`web/index.html` 缺失 panic；`rand.Read` 错误上抛；`channelInput.validate` 用 `Registry.Has` 挡住未知协议
- **重试循环职责分离**：`dispatch` 只被 `run` / `tryCandidate` 看见，持有 `surface`（chat / responses 请求外观）；辅助函数（`transportFailure` / `writeSuccess` / `writeNativeResponsesSuccess` / `writeTranslatedSuccess` / `httpFailure`）返回 `attemptResult{done, failure}`，不接触全知上下文；`streamWithProcessor` 只回填 entry；`tryCandidate` 在调上游之前 `BeginAttempt` 登记内存行（按候选的 `attemptRequest.mode` 选 `p.Responses` 或 `p.Chat`），defer 里 `finishLog` 一次落库并释放（流式与非流式同一条路径）
- **协议层不认识 DB 实体**：`Provider` 只收 `Endpoint{BaseURL, APIKey}`，`Chat/Responses/ListModels` 返回 `(Result, error)`，2xx 走 `Result.OK()`；`Chat` 与 `Responses` 共用 `post`，拆成 `chatNonStream` / `chatStream` 两条路径
- **请求体只解析一次且 stream 单一真相源**：`requestBody` 只存 `model` 与 `fields`，`isStream()` 从 fields 读；`applyOverrides` 改 map（条件规则命中 when 才改写，否则跳过、`when` 只比标量）、`bytesFor` 只替换 model，保证上游 body 与 provider 的 Stream 开关一致。`/v1/responses` 由 `responsesSurface` 同时持有原文 `nativeFields` 与翻译后的 `chatReq`，`attempt(cand)` 按渠道 `native_responses` 二选一出发
- **store 单一列清单**：`logColumns` 派生 INSERT / SELECT / Scan 目标（`logValues` / `logTargets`），`schema_test.go` 校验对齐；补列用静态 `addedColumns` 表 + 一致性测试，不在生产代码里解析 DDL；`replaceBindings` 双向复用；`CreateMapping` / `UpdateMapping` 收 `MappingInput`、`UpdateModel` 收 `ModelUpdate` 配置对象（调用点只写非零字段，nil 表示不动该维度）；`LogEntry.LiveKey` / `LiveCompletionTokens` 是只读虚拟字段，不参与 `logColumns`、不落库
- **转发候选是精简视图**：`Candidate` 用 `ChannelRef`（ID/Name/Type/BaseURL/APIKey/NativeResponses），不带仅测试需要的字段，只额外带 `ModelID`（失败后按模型实体临时禁用）；`/v1/models` 用 `PublicModel`
- **admin 按依赖差异分组**：`Handler` 只是组合根，只拆 `authAPI`（session）/ `dataAPI`（纯 CRUD）/ `channelAPI`（+ providers）/ `quotaAPI`（+ quotaService）四类，共用一个 `storeAPI`；`storeAPI.loadChannel` 返回 `(渠道, bool)`；分页归一化只在 `LogFilter.Normalize`
- **admin DTO 与状态**：`channelInput.toChannel` 是输入→实体的唯一转换；`tokenView` 是 Token 唯一响应形状；`quotaService.urlFor` 默认取 `quotaSources`，测试用 `setURL` 只登记覆盖项
- **渠道连通性测试由前端传参**：`POST /api/channels/{id}/test` 收 `{model, system_prompt, user_prompt}`，`model` 必须是该渠道下的模型实体（否则 400）、`user_prompt` 必填、`system_prompt` 留空则 chat 不发 system 消息且 responses 不带 instructions；返回 `{model, results:{chat, responses}}`，两种上游格式各自探测互不阻塞，请求体与响应原文回给前端弹窗展示，不写 `request_logs`。渠道表已无 `test_model` 列（旧库残留列对显式列写入无影响，可手工 `ALTER TABLE channels DROP COLUMN test_model` 清理）
- **额度类型单一注册点** `admin/quotaSources`：白名单、fetch 分发、`GET /api/quota-types` 下拉从此派生
- **main 只做装配**：过期日志清理抽到 `startLogCleaner(ctx, st, retentionDays)`；超时/周期提为命名常量
- **前端分层**：`state.js`（reactive 状态）/ `selectors.js`（派生数据）/ `resources.js`（`ensureLoaded` 幂等加载），`store.js` 只 re-export；`api.js` 不持有全局回调；`resources.js` 的 `reportError` 负责错误反馈与 401 登出，`guard` 返回 fn 结果让调用方感知失败，`loadInitial` 用 `loaded` 标记返回就绪状态；各页弹窗都在 `components/`；日志格式化（含状态三态与 processing 本地计时）集中在 `utils.js`
- **切页重拉数据**：菜单切换（`App.vue` 的 `onMenu`）调 `resources.js` 的 `refreshTab(tab)`，按 `tabDeps` 忽略 `loaded` 标记强制重拉该页依赖的资源（`channels: channels+models`、`models: models+mappings+channels`、`mappings: mappings+models`、`tokens: tokens`；日志页的日志自己在 onMounted 按筛选条件分页拉取，`tabDeps.logs` 只补筛选下拉用的 channels/tokens）。不靠首屏缓存撑页面，避免「在映射页拖完顺序/在模型页改了绑定，切到对应页点绑定模型数仍是旧数据」这类跨页旧数据；并发请求按资源合并（`pending`），连续切页不会叠加。渠道额度要打上游接口，只在进入渠道页时才查（`refreshTab` 里的 `loadChannelQuotas`），`loadChannelQuotas` 复用已有 `quotaState[c.id]` 并保留上次额度，重刷时单元格不会闪回「加载中…」
