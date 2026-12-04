package agentcore

import "github.com/google/jsonschema-go/jsonschema"

// 本文件移植 packages/ai/src/types.ts 中被 agent-loop / agent / transcript / validation
// 引用到的类型。可选字段的表示：字符串类字段用零值 "" 表示未设置；数值类字段在 0 有独立含义时用指针，
// nil 表示未设置；切片/映射用 nil 表示未设置。

// port: ai/types.ts Api
type Api = string

// port: ai/types.ts ProviderId
type ProviderId = string

// port: ai/types.ts ToolChoice
type ToolChoice string

const (
	ToolChoiceAuto ToolChoice = "auto"
	ToolChoiceNone ToolChoice = "none"
)

// port: ai/types.ts ThinkingBudgets
// Token budgets for each thinking level (token-based providers only)
type ThinkingBudgets struct {
	Minimal *int64
	Low     *int64
	Medium  *int64
	High    *int64
}

// port: ai/types.ts Transport
type Transport string

const (
	TransportSSE             Transport = "sse"
	TransportWebsocket       Transport = "websocket"
	TransportWebsocketCached Transport = "websocket-cached"
	TransportAuto            Transport = "auto"
)

// port: providers/model-schema.ts CacheRetention
type CacheRetention string

// port: ai/types.ts ProviderResponse
type ProviderResponse struct {
	Status  int
	Headers map[string]string
}

// port: ai/types.ts ProviderRequestOptions
// Authentication, HTTP transport, and lifecycle callbacks shared by provider requests.
// signal 由 StreamFn 的 ctx 参数承担；telemetryContext、fetch 不移植。
type ProviderRequestOptions struct {
	APIKey string
	// Provider-scoped environment values. These take precedence over process.env.
	Env map[string]string
	// Optional callback for inspecting or replacing provider payloads before sending.
	// Return nil to keep the payload unchanged.
	OnPayload func(payload any, model *Model) (any, error)
	// Optional callback invoked after an HTTP response is received.
	OnResponse func(response ProviderResponse, model *Model) error
	// Optional custom HTTP headers. A nil value suppresses a provider/API default header with the same name.
	Headers map[string]*string
	// HTTP request timeout in milliseconds for providers/SDKs that support it.
	TimeoutMs *int64
	// Maximum retry attempts for providers/SDKs that support client-side retries.
	MaxRetries *int64
	// Maximum delay in milliseconds to wait for a retry when the server requests a long wait.
	// Default: 60000 (60 seconds). Set to 0 to disable the cap.
	MaxRetryDelayMs *int64
}

// port: ai/types.ts StreamOptions
type StreamOptions struct {
	ProviderRequestOptions
	// Optional observer for each parsed provider stream event before Pi normalization.
	OnProviderStreamEvent func(data any, model *Model) error
	Temperature           *float64
	// Arbitrary sampling parameters merged into the request body as-is.
	SamplingParams map[string]any
	MaxTokens      *int64
	// Preferred transport for providers that support multiple transports.
	Transport Transport
	// Prompt cache retention preference. Default: "short".
	CacheRetention CacheRetention
	// Optional session identifier for providers that support session-based caching.
	SessionID string
	// WebSocket connect timeout in milliseconds for providers that support WebSocket transports.
	WebsocketConnectTimeoutMs *int64
	// Optional metadata to include in API requests.
	Metadata map[string]any
}

// DeferredRequest 对应 SimpleStreamOptions.deferred 的对象形式 `{ window?: ... }`；`true` 用空结构体表示。
type DeferredRequest struct {
	Window string
}

// port: ai/types.ts SimpleStreamOptions
// Unified options with reasoning passed to streamSimple() and completeSimple()
type SimpleStreamOptions struct {
	StreamOptions
	// Provider-neutral tool selection for simple requests.
	ToolChoice ToolChoice
	// "" 表示未设置；agent loop 不会把 "off" 写入这里。
	Reasoning ThinkingLevel
	// Ask a capable provider to return a durable handle and continue the request asynchronously.
	Deferred *DeferredRequest
	// Custom token budgets for thinking levels (token-based providers only)
	ThinkingBudgets *ThinkingBudgets
}

// ContentBlock 是消息内容块联合的公共接口，Type() 返回源码的 `type` 判别值。
type ContentBlock interface {
	Type() string
}

// AssistantContent 对应 `TextContent | ThinkingContent | ToolCall`。
type AssistantContent interface {
	ContentBlock
	isAssistantContent()
}

// TextOrImageContent 对应 `TextContent | ImageContent`。
type TextOrImageContent interface {
	ContentBlock
	isTextOrImageContent()
}

// port: ai/types.ts TextContent
type TextContent struct {
	Text string
	// e.g., for OpenAI responses, message metadata (legacy id string or TextSignatureV1 JSON)
	TextSignature string
}

func (*TextContent) Type() string          { return "text" }
func (*TextContent) isAssistantContent()   {}
func (*TextContent) isTextOrImageContent() {}

// port: ai/types.ts ThinkingContent
type ThinkingContent struct {
	Thinking string
	// Provider-specific opaque or serialized reasoning replay data
	ThinkingSignature string
	// When true, the thinking content was redacted by safety filters. The opaque
	// encrypted payload is stored in ThinkingSignature so it can be passed back
	// to the API for multi-turn continuity.
	Redacted bool
}

func (*ThinkingContent) Type() string        { return "thinking" }
func (*ThinkingContent) isAssistantContent() {}

// port: ai/types.ts ImageContent
type ImageContent struct {
	// base64 encoded image data
	Data string
	// e.g., "image/jpeg", "image/png"
	MimeType string
}

func (*ImageContent) Type() string          { return "image" }
func (*ImageContent) isTextOrImageContent() {}

// port: ai/types.ts ToolCall
type ToolCall struct {
	ID        string
	Name      string
	Arguments map[string]any
	// Google-specific: opaque signature for reusing thought context
	ThoughtSignature string
	// OpenAI Responses namespace for calls to dynamically loaded or namespaced tools.
	Namespace string
}

func (*ToolCall) Type() string        { return "toolCall" }
func (*ToolCall) isAssistantContent() {}

// UsageCost 对应 Usage.cost 的内联对象类型。
type UsageCost struct {
	Input      float64
	Output     float64
	CacheRead  float64
	CacheWrite float64
	Total      float64
}

// port: ai/types.ts Usage
type Usage struct {
	Input      int64
	Output     int64
	CacheRead  int64
	CacheWrite int64
	// Subset of CacheWrite written with 1h retention. Only Anthropic reports this split.
	CacheWrite1h *int64
	// Reasoning/thinking tokens, when the provider reports them. This is a subset of
	// Output. Set (possibly to 0) by providers that expose a reasoning breakdown; nil otherwise.
	Reasoning   *int64
	TotalTokens int64
	Cost        UsageCost
}

// port: ai/types.ts StopReason
type StopReason string

const (
	StopReasonPending  StopReason = "pending"
	StopReasonStop     StopReason = "stop"
	StopReasonLength   StopReason = "length"
	StopReasonToolUse  StopReason = "toolUse"
	StopReasonError    StopReason = "error"
	StopReasonAborted  StopReason = "aborted"
	StopReasonDeferred StopReason = "deferred"
)

// port: ai/types.ts DeferredHandle
type DeferredHandle struct {
	Provider string
	ModelID  string
	API      string
	// Provider token, such as a response id or batch id plus row id.
	ID          string
	ExpiresAt   *int64
	PollAfterMs *int64
	// Provider conversion data required to reconstruct the final assistant message.
	Data any
}

// port: utils/diagnostics.ts DiagnosticErrorInfo
type DiagnosticErrorInfo struct {
	Name    string
	Message string
	Stack   string
	// string | number
	Code any
}

// port: utils/diagnostics.ts AssistantMessageDiagnostic
type AssistantMessageDiagnostic struct {
	Type      string
	Timestamp int64
	Error     *DiagnosticErrorInfo
	Details   map[string]any
}

// SystemContent 对应 `string | TextContent[]`：TextString 或 TextBlocks。
type SystemContent interface {
	isSystemContent()
}

// UserContent 对应 `string | (TextContent | ImageContent)[]`：TextString 或 UserBlocks。
type UserContent interface {
	isUserContent()
}

// TextString 是内容联合中的 string 形式。
type TextString string

func (TextString) isSystemContent() {}
func (TextString) isUserContent()   {}

// TextBlocks 是 SystemMessage.content 的数组形式。
type TextBlocks []*TextContent

func (TextBlocks) isSystemContent() {}

// UserBlocks 是 UserMessage.content 的数组形式。
type UserBlocks []TextOrImageContent

func (UserBlocks) isUserContent() {}

// SystemSection 是 SystemMessage.sections 的一项；Value 为 nil 表示源码中的 null。
type SystemSection struct {
	Name  string
	Value *string
}

// Sections 对应 `Record<string, string | null>`，以切片保留声明顺序。
type Sections []SystemSection

// Message 对应 `SystemMessage | UserMessage | AssistantMessage | ToolResultMessage`。
type Message interface {
	AgentMessage
	isMessage()
}

// port: ai/types.ts SystemMessage
// System instructions and tool declarations at one point in the transcript.
//
// The leading system message is the system prompt. Later system messages change it:
// `content` adds instructions from that point on, `sections` replace or remove named
// prompt sections, and `toolsAdded`/`toolsRemoved` change the tool set. Replaying
// every system message in order yields the current prompt and tools. Providers that
// accept system messages mid-conversation send each one in place; other providers
// rebuild the leading system message from the replayed state.
type SystemMessage struct {
	// Instruction text. On the leading message this is the base prompt; later, additional instructions.
	Content SystemContent
	// Named, ordered prompt sections rendered verbatim after `content`. The leading message
	// declares them; later messages replace sections by name, and null removes one.
	Sections Sections
	// Complete definitions of tools that become available at this point.
	ToolsAdded []*Tool
	// Tools that stop being available at this point.
	ToolsRemoved []ToolReference
	// Unix timestamp in milliseconds
	Timestamp int64
}

func (*SystemMessage) Role() string { return "system" }
func (*SystemMessage) isMessage()   {}

// port: ai/types.ts UserMessage
type UserMessage struct {
	Content UserContent
	// Unix timestamp in milliseconds
	Timestamp int64
}

func (*UserMessage) Role() string { return "user" }
func (*UserMessage) isMessage()   {}

// port: ai/types.ts AssistantMessage
type AssistantMessage struct {
	Content  []AssistantContent
	API      Api
	Provider ProviderId
	Model    string
	// Concrete model reported by the provider when different from the requested Model
	ResponseModel string
	// Provider-specific response/message identifier when the upstream API exposes one
	ResponseID string
	// Exact provider-native effort level used for this response. "" for legacy or unmanaged responses.
	ProviderThinkingLevel string
	// Pi thinking level the agent loop requested for this response. "" outside the agent loop and for legacy responses.
	ThinkingLevel ThinkingLevel
	// Redacted provider/runtime diagnostics for failures and recoveries.
	Diagnostics   []AssistantMessageDiagnostic
	Usage         Usage
	StopReason    StopReason
	Deferred      *DeferredHandle
	ErrorMessage  string
	RawStopReason string
	// Provider indication of whether the model explicitly ended its turn.
	// Preserved for debugging and does not currently affect agent control flow.
	EndTurn *bool
	// Unix timestamp in milliseconds when the request started.
	Timestamp int64
	// Milliseconds from Timestamp until the response ended, measured with a monotonic clock.
	DurationMs *int64
}

func (*AssistantMessage) Role() string { return "assistant" }
func (*AssistantMessage) isMessage()   {}

// port: ai/types.ts NestedToolCallRecord
// A tool call that another tool made while it ran, for example from a codemode script.
type NestedToolCallRecord struct {
	ID   string
	Name string
	// Omitted when over the size limits; ArgumentsBytes then gives their size.
	Arguments map[string]any
	// UTF-8 size of the arguments as JSON, set when Arguments is omitted.
	ArgumentsBytes *int64
	// "ok" | "error" | "unfinished"
	Status     string
	DurationMs *int64
	// Error text, truncated.
	Error string
}

// port: ai/types.ts NestedToolCalls
// Bounded record of the nested calls a tool made. Results are not recorded.
type NestedToolCalls struct {
	Calls []NestedToolCallRecord
	// False when calls were dropped, arguments omitted, or calls had not finished.
	Complete bool
}

// port: ai/types.ts ToolResultMessage
type ToolResultMessage struct {
	ToolCallID string
	ToolName   string
	// Supports text and images
	Content []TextOrImageContent
	Details any
	// Usage from the tool execution itself, if available. Not part of main LLM context accounting.
	Usage *Usage
	// Calls this tool made to other tools. Kept for the session record; not sent to the model.
	NestedCalls *NestedToolCalls
	IsError     bool
	// Unix timestamp in milliseconds when the result was created.
	Timestamp int64
	// Milliseconds the tool's execution took, measured with a monotonic clock. nil for legacy results.
	DurationMs *int64
}

func (*ToolResultMessage) Role() string { return "toolResult" }
func (*ToolResultMessage) isMessage()   {}

// port: ai/types.ts ConstrainedSamplingConfig
// Optional provider-side constrained sampling configs for a tool.
type ConstrainedSamplingConfig struct {
	// "json_schema" | "grammar"
	Type string `json:"type"`
	// json_schema: "prefer" | "require"
	Strict string `json:"strict,omitempty"`
	// grammar: OpenAI grammar variants keyed by "openai_lark" | "openai_regex"
	Variants map[string]string `json:"variants,omitempty"`
}

// ConstrainedSampling 对应 `false | ConstrainedSamplingConfig`：Config 为 nil 表示 false。
// Tool.ConstrainedSampling 为 nil 表示 undefined。
type ConstrainedSampling struct {
	Config *ConstrainedSamplingConfig
}

// port: ai/types.ts Tool
// json tag 用于 toToolDeclaration / declarationsEqual 的 JSON 往返与比较。
type Tool struct {
	Name                string               `json:"name"`
	Description         string               `json:"description"`
	Parameters          *jsonschema.Schema   `json:"parameters"`
	ConstrainedSampling *ConstrainedSampling `json:"constrainedSampling,omitempty"`
}

// port: ai/types.ts ToolReference
type ToolReference struct {
	Name string
}

// port: ai/types.ts Context
// Request input accepted by the public stream entry points. SystemPrompt and Tools are shorthand
// for a leading system message; NormalizeContext() folds them into one before the request
// reaches a provider.
type Context struct {
	SystemPrompt string
	Messages     []Message
	Tools        []*Tool
}

// port: ai/types.ts TranscriptContext
// Normalized request context passed to providers and API implementations. The
// prompt and tool declarations are carried by the transcript's system messages.
// Only NormalizeContext() produces this type.
type TranscriptContext struct {
	Messages []Message
}

// AssistantMessageEvent 对应 ai/types.ts AssistantMessageEvent 联合，Type() 返回源码的 `type` 判别值。
//
// Successful streams emit `start` before partial updates and terminate with
// `done`. A stream may terminate directly with `error` when request setup fails
// before generation starts; after `start`, failures also terminate with `error`.
// Updates and `done` must never appear before `start`.
//
// `partial` is the shared live response-so-far helper, not an event-time
// snapshot.
type AssistantMessageEvent interface {
	Type() string
}

type AssistantStartEvent struct {
	Partial *AssistantMessage
}

type AssistantTextStartEvent struct {
	ContentIndex int
	Partial      *AssistantMessage
}

type AssistantTextDeltaEvent struct {
	ContentIndex int
	Delta        string
	Partial      *AssistantMessage
}

type AssistantTextEndEvent struct {
	ContentIndex int
	Content      string
	Partial      *AssistantMessage
}

type AssistantThinkingStartEvent struct {
	ContentIndex int
	Partial      *AssistantMessage
}

type AssistantThinkingDeltaEvent struct {
	ContentIndex int
	Delta        string
	Partial      *AssistantMessage
}

type AssistantThinkingEndEvent struct {
	ContentIndex int
	Content      string
	Partial      *AssistantMessage
}

type AssistantToolCallStartEvent struct {
	ContentIndex int
	Partial      *AssistantMessage
}

type AssistantToolCallDeltaEvent struct {
	ContentIndex int
	Delta        string
	Partial      *AssistantMessage
}

type AssistantToolCallEndEvent struct {
	ContentIndex int
	ToolCall     *ToolCall
	Partial      *AssistantMessage
}

type AssistantDoneEvent struct {
	// "stop" | "length" | "toolUse" | "deferred"
	Reason  StopReason
	Message *AssistantMessage
}

type AssistantErrorEvent struct {
	// "aborted" | "error"
	Reason StopReason
	Error  *AssistantMessage
}

func (*AssistantStartEvent) Type() string         { return "start" }
func (*AssistantTextStartEvent) Type() string     { return "text_start" }
func (*AssistantTextDeltaEvent) Type() string     { return "text_delta" }
func (*AssistantTextEndEvent) Type() string       { return "text_end" }
func (*AssistantThinkingStartEvent) Type() string { return "thinking_start" }
func (*AssistantThinkingDeltaEvent) Type() string { return "thinking_delta" }
func (*AssistantThinkingEndEvent) Type() string   { return "thinking_end" }
func (*AssistantToolCallStartEvent) Type() string { return "toolcall_start" }
func (*AssistantToolCallDeltaEvent) Type() string { return "toolcall_delta" }
func (*AssistantToolCallEndEvent) Type() string   { return "toolcall_end" }
func (*AssistantDoneEvent) Type() string          { return "done" }
func (*AssistantErrorEvent) Type() string         { return "error" }

// AssistantMessageEventSink 是 `for await (const event of response)` 的 Go 表达：
// StreamFn 按顺序逐个回调事件，回调返回后才处理下一个。
type AssistantMessageEventSink func(event AssistantMessageEvent)

// port: providers/model-schema.ts ModelCostRates / ModelCostTier
type ModelCostTier struct {
	// Use this tier when total request input exceeds this token count.
	InputTokensAbove float64
	Input            float64
	Output           float64
	CacheRead        float64
	CacheWrite       float64
}

// port: providers/model-schema.ts ModelCost
type ModelCost struct {
	// Input cost in USD per million tokens.
	Input float64
	// Output cost in USD per million tokens.
	Output float64
	// Cache-read cost in USD per million tokens.
	CacheRead float64
	// Cache-write cost in USD per million tokens.
	CacheWrite float64
	// Request-wide pricing tiers. The highest matching input threshold applies to the full request.
	Tiers []ModelCostTier
}

// port: ai/types.ts Model (含 BaseModel 字段)
// Chat model: usable with `stream()` and friends.
type Model struct {
	ID       string
	Name     string
	API      Api
	Provider ProviderId
	BaseURL  string
	// "text" | "image"
	Input []string
	// Provider input limits and cache-safe preprocessing metadata（model-schema 未移植，保持原始结构）。
	InputLimits any
	Cost        ModelCost
	Headers     map[string]string
	// "" 或 "chat"
	Type      string
	Reasoning bool
	// Maps pi thinking levels to provider/model-specific values. nil value marks a level as unsupported.
	ThinkingLevelMap map[ThinkingLevel]*string
	// Prompt cache lifetimes in seconds per retention tier ("short" | "long").
	PromptCache   map[string]float64
	ContextWindow int64
	MaxTokens     int64
	// Default sampling parameters for this model.
	SamplingParams map[string]any
	// Sampling parameter overrides selected by the effective pi thinking level.
	SamplingParamsByThinkingLevel map[ThinkingLevel]map[string]any
	// Compatibility overrides for OpenAI-compatible APIs（compat-schema 未移植，保持原始结构）。
	Compat any
}
