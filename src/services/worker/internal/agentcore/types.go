package agentcore

import (
	"context"

	"github.com/google/jsonschema-go/jsonschema"
)

// port: types.ts StreamFn
// Stream function used by the agent loop.
//
// The loop passes a normalized transcript: the system prompt and tool
// declarations are carried by the transcript's system messages, never by
// `context.systemPrompt` or `context.tools`.
//
// Go 表达：ctx 承担 options.signal；StreamFn 通过 emit 按顺序回调每个事件，返回值是
// `stream.end(result)` 的 result（已发出 done/error 事件时被忽略）。返回 error 等价于源码中
// streamFn 抛出。
//
// Contract:
//   - Must not return an error for request/model/runtime failures.
//   - Failures must be encoded via protocol events and a final AssistantMessage with
//     StopReason "error" or "aborted" and ErrorMessage.
type StreamFn func(
	ctx context.Context,
	model *Model,
	transcript *TranscriptContext,
	options *SimpleStreamOptions,
	emit AssistantMessageEventSink,
) (*AssistantMessage, error)

// port: types.ts ToolExecutionMode
// Configuration for how tool calls from a single assistant message are executed.
//
//   - "sequential": each tool call is prepared, executed, and finalized before the next one starts.
//   - "parallel": tool calls are prepared sequentially, then allowed tools execute concurrently.
//     `tool_execution_end` is emitted in tool completion order after each tool is finalized,
//     while tool-result message artifacts are emitted later in assistant source order.
type ToolExecutionMode string

const (
	ToolExecutionSequential ToolExecutionMode = "sequential"
	ToolExecutionParallel   ToolExecutionMode = "parallel"
)

// port: types.ts QueueMode
// Controls how many queued user messages are injected when the agent loop reaches a queue drain point.
//
//   - "all": drain and inject every queued message at that point.
//   - "one-at-a-time": drain and inject only the oldest queued message, leaving the rest queued for later drain points.
type QueueMode string

const (
	QueueModeAll        QueueMode = "all"
	QueueModeOneAtATime QueueMode = "one-at-a-time"
)

// port: types.ts AgentToolCall
// A single tool call content block emitted by an assistant message.
type AgentToolCall = ToolCall

// port: types.ts BeforeToolCallResult
// Result returned from BeforeToolCall.
//
// Returning Block: true prevents the tool from executing. The loop emits an error tool result instead.
// Reason becomes the text shown in that error result. If empty, a default blocked message is used.
type BeforeToolCallResult struct {
	Block  bool
	Reason string
	// Hint that the agent should stop after the current tool batch when this call is blocked.
	// Early termination only happens when every finalized tool result in the batch sets this to true.
	Terminate bool
}

// port: types.ts AfterToolCallResult
// Partial override returned from AfterToolCall.
//
// Merge semantics are field-by-field（nil 表示未提供；Content 用非 nil 空切片表示提供了空数组）:
//   - Content: if provided, replaces the tool result content array in full
//   - Details: if provided, replaces the tool result details value in full
//   - IsError: if provided, replaces the tool result error flag
//   - Usage: if provided, replaces the tool result usage
//   - Terminate: if provided, replaces the early-termination hint
//   - StructuredContent: if provided, replaces the structured content. If Content is provided
//     without it, the structured content is dropped, because it may no longer match the content.
//     Return it along with Content to keep it.
//
// Other omitted fields keep the original executed tool result values.
// There is no deep merge for Content, Details, or Usage.
type AfterToolCallResult struct {
	Content           []TextOrImageContent
	Details           any
	StructuredContent any
	IsError           *bool
	// Usage from the final tool execution itself, if available. Not used for main LLM context accounting.
	Usage *Usage
	// Hint that the agent should stop after the current tool batch.
	// Early termination only happens when every finalized tool result in the batch sets this to true.
	Terminate *bool
}

// port: types.ts BeforeToolCallContext
// Context passed to BeforeToolCall.
type BeforeToolCallContext struct {
	// The assistant message that requested the tool call.
	AssistantMessage *AssistantMessage
	// The raw tool call block from AssistantMessage.Content.
	ToolCall *AgentToolCall
	// Validated tool arguments for the target tool schema.
	Args any
	// Current agent context at the time the tool call is prepared.
	Context *AgentContext
}

// port: types.ts AfterToolCallContext
// Context passed to AfterToolCall.
type AfterToolCallContext struct {
	// The assistant message that requested the tool call.
	AssistantMessage *AssistantMessage
	// The raw tool call block from AssistantMessage.Content.
	ToolCall *AgentToolCall
	// Validated tool arguments for the target tool schema.
	Args any
	// The executed tool result before any AfterToolCall overrides are applied.
	Result *AgentToolResult
	// Whether the executed tool result is currently treated as an error.
	IsError bool
	// Current agent context at the time the tool call is finalized.
	Context *AgentContext
}

// port: types.ts AgentTurnContext
// Context passed to completed-turn callbacks.
type AgentTurnContext struct {
	// The assistant message that completed the turn.
	Message *AssistantMessage
	// Tool result messages emitted for the completed turn.
	ToolResults []*ToolResultMessage
	// Current agent context after the turn's assistant message and tool results have been appended.
	Context *AgentContext
	// Messages that this loop invocation will return if it exits at this point. Prompt runs include the initial
	// prompt messages; continuation runs do not include pre-existing context messages.
	NewMessages []AgentMessage
}

// AgentTurnAction 是 AgentTurnDecision.action 的取值。
type AgentTurnAction string

const (
	AgentTurnContinue AgentTurnAction = "continue"
	AgentTurnEnd      AgentTurnAction = "end"
)

// port: types.ts AgentTurnDecision
// Decision returned by FinishTurn. Returning nil preserves normal scheduling.
type AgentTurnDecision struct {
	Action AgentTurnAction
}

// port: types.ts FinishTurn
// Called after a completed assistant turn and all of its tool-result messages, but before `turn_end`.
// On a normal turn, Action "continue" ensures one next provider request. Tool-result, steering, or
// follow-up scheduling can satisfy that request and adds no extra request; otherwise the loop continues once
// with the current context. Error and aborted responses remain hard exits.
type FinishTurn func(ctx context.Context, turn *AgentTurnContext) (*AgentTurnDecision, error)

// port: types.ts AgentLoopTurnUpdate
// Replacement runtime state used by the agent loop before starting another provider request.
type AgentLoopTurnUpdate struct {
	// Context for the next provider request.
	Context *AgentContext
	// Messages to append before the next provider request, with normal lifecycle events.
	Messages []AgentMessage
	// Model for the next provider request.
	Model *Model
	// Thinking level for the next provider request. "" 表示未提供。
	ThinkingLevel ThinkingLevel
}

// port: types.ts PrepareRequestContext
// Runtime state available immediately before a conversational provider request.
type PrepareRequestContext struct {
	Context       *AgentContext
	Model         *Model
	ThinkingLevel ThinkingLevel
}

// port: types.ts AgentRequestUpdate
// Replacement runtime state for the provider request being prepared.
type AgentRequestUpdate struct {
	Context       *AgentContext
	Model         *Model
	ThinkingLevel ThinkingLevel
}

// port: types.ts PrepareRequest
// Called immediately before every conversational provider request, including the first.
// Pending messages have already been appended and emitted when this callback runs.
type PrepareRequest func(ctx context.Context, request *PrepareRequestContext) (*AgentRequestUpdate, error)

// port: types.ts PrepareNextTurnContext
type PrepareNextTurnContext = AgentTurnContext

// port: agent-loop.ts ToolCallHooks
// The BeforeToolCall and AfterToolCall hooks of AgentLoopConfig.
// 源码以 Pick<AgentLoopConfig, ...> 定义；Go 反过来由 AgentLoopConfig 嵌入它。
type ToolCallHooks struct {
	// Called before a tool is executed, after arguments have been validated.
	//
	// Return Block: true to prevent execution. The loop emits an error tool result instead.
	// A blocked result can also set Terminate: true to participate in the batch early-termination rule.
	// The hook receives the agent abort signal and is responsible for honoring it.
	BeforeToolCall func(ctx context.Context, toolContext *BeforeToolCallContext) (*BeforeToolCallResult, error)

	// Called after a tool finishes executing, before `tool_execution_end` and tool-result message events are emitted.
	//
	// Return an AfterToolCallResult to override parts of the executed tool result:
	//   - Content replaces the full content array
	//   - Details replaces the full details payload
	//   - IsError replaces the error flag
	//   - Usage replaces the tool result usage
	//   - Terminate replaces the early-termination hint
	//
	// Any omitted fields keep their original values. No deep merge is performed.
	// The hook receives the agent abort signal and is responsible for honoring it.
	AfterToolCall func(ctx context.Context, toolContext *AfterToolCallContext) (*AfterToolCallResult, error)
}

// port: types.ts AgentLoopConfig
type AgentLoopConfig struct {
	SimpleStreamOptions
	ToolCallHooks

	Model *Model

	// Converts AgentMessage[] to LLM-compatible Message[] before each LLM call.
	//
	// Each AgentMessage must be converted to a SystemMessage, UserMessage, AssistantMessage, or ToolResultMessage
	// that the LLM can understand. AgentMessages that cannot be converted (e.g., UI-only notifications,
	// status messages) should be filtered out.
	//
	// Contract: must not return an error. Return a safe fallback value instead.
	// An error interrupts the low-level agent loop without producing a normal event sequence.
	ConvertToLlm func(messages []AgentMessage) ([]Message, error)

	// Optional transform applied to the context before ConvertToLlm.
	//
	// Use this for operations that work at the AgentMessage level:
	//   - Context window management (pruning old messages)
	//   - Injecting context from external sources
	//
	// Contract: must not return an error. Return the original messages or another
	// safe fallback value instead.
	TransformContext func(ctx context.Context, messages []AgentMessage) ([]AgentMessage, error)

	// Resolves an API key dynamically for each LLM call.
	//
	// Useful for short-lived OAuth tokens (e.g., GitHub Copilot) that may expire
	// during long-running tool execution phases.
	//
	// Contract: must not return an error. Return "" when no key is available.
	GetAPIKey func(provider string) (string, error)

	// Called after the assistant message and all tool-result messages have been emitted, immediately before `turn_end`.
	// Action "end" ends the run without polling queues or preparing another request.
	// On a normal turn, Action "continue" ensures one next provider request. Tool-result, steering, or
	// follow-up scheduling can satisfy that request and adds no extra request; otherwise the loop continues once
	// with the current context. Returning nil preserves normal scheduling. Error and aborted responses remain
	// hard exits.
	FinishTurn FinishTurn

	// Called immediately before every conversational provider request, including the first.
	// Pending messages have already been appended. The returned context, model, and thinking level
	// replace the runtime values for this and later requests in the run. This hook does not poll queues.
	PrepareRequest PrepareRequest

	// Called after `turn_end` when the loop will continue, immediately before the next turn starts.
	// Return replacement context/model/thinking state or messages to append to affect that turn.
	// Return nil to keep using the current context/config.
	PrepareNextTurn func(turn *PrepareNextTurnContext) (*AgentLoopTurnUpdate, error)

	// Returns steering messages to inject into the conversation mid-run.
	//
	// Called after the current assistant turn finishes executing its tool calls, unless FinishTurn ends the run.
	// If messages are returned, they are added to the context before the next LLM call.
	// Tool calls from the current assistant message are not skipped.
	//
	// Use this for "steering" the agent while it's working.
	//
	// Contract: must not return an error. Return nil when no steering messages are available.
	GetSteeringMessages func() ([]AgentMessage, error)

	// Returns follow-up messages to process after the agent would otherwise stop.
	//
	// Called when the agent has no more tool calls and no steering messages.
	// If messages are returned, they're added to the context and the agent
	// continues with another turn.
	//
	// Use this for follow-up messages that should wait until the agent finishes.
	//
	// Contract: must not return an error. Return nil when no follow-up messages are available.
	GetFollowUpMessages func() ([]AgentMessage, error)

	// Tool execution mode.
	//   - "sequential": execute tool calls one by one
	//   - "parallel": preflight tool calls sequentially, then execute allowed tools concurrently;
	//     emit `tool_execution_end` in tool completion order after each tool is finalized,
	//     then emit tool-result message artifacts later in assistant source order
	//
	// Default: "parallel"
	ToolExecution ToolExecutionMode
}

// port: types.ts ThinkingLevel
// Thinking/reasoning level for models that support it.
// Note: "xhigh" and "max" are only supported by selected model families.
// 同时承担 ai 包的 ThinkingLevel（不含 "off"）与 ModelThinkingLevel（含 "off"）。
type ThinkingLevel string

const (
	ThinkingOff     ThinkingLevel = "off"
	ThinkingMinimal ThinkingLevel = "minimal"
	ThinkingLow     ThinkingLevel = "low"
	ThinkingMedium  ThinkingLevel = "medium"
	ThinkingHigh    ThinkingLevel = "high"
	ThinkingXHigh   ThinkingLevel = "xhigh"
	ThinkingMax     ThinkingLevel = "max"
)

// port: types.ts AgentMessage
// AgentMessage: Union of LLM messages + custom messages.
// 源码以 CustomAgentMessages 声明合并扩展；Go 中任何实现 Role() 的类型都可作为自定义消息。
type AgentMessage interface {
	Role() string
}

// port: types.ts AgentToolResult
// Final or partial result produced by a tool.
type AgentToolResult struct {
	// Text or image content returned to the model.
	Content []TextOrImageContent
	// Arbitrary structured details for logs or UI rendering.
	Details any
	// Machine-readable result matching the tool's OutputSchema, for programmatic callers. Not sent
	// to the model; Content remains the model-facing result. nil 表示未设置。
	StructuredContent any
	// Usage from the final tool execution itself, if available. Not used for main LLM context accounting.
	Usage *Usage
	// Report a failure without returning an error. The model sees Content as an error result, like a returned
	// error, but Details and StructuredContent are kept for the UI and programmatic callers.
	IsError bool
	// Hint that the agent should stop after the current tool batch.
	// Early termination only happens when every finalized tool result in the batch sets this to true.
	Terminate bool
}

// port: types.ts AgentToolCallOutcome
// Final outcome of a tool call after hooks ran.
type AgentToolCallOutcome struct {
	ToolCall *AgentToolCall
	Result   *AgentToolResult
	IsError  bool
	// Milliseconds Execute() took, measured with a monotonic clock; nil when the tool did not run.
	DurationMs *int64
}

// port: types.ts AgentToolUpdateCallback
// Callback used by tools to stream partial execution updates.
//
// The callback is scoped to the current Execute() invocation. Calls made after
// Execute returns are ignored.
type AgentToolUpdateCallback func(partialResult *AgentToolResult)

// port: types.ts AgentTool
// Tool definition used by the agent runtime.
type AgentTool struct {
	Tool
	// Human-readable label for UI display.
	Label string
	// Optional compatibility shim for raw tool-call arguments before schema validation.
	// Must return an object that matches Parameters.
	PrepareArguments func(args map[string]any) (map[string]any, error)
	// JSON Schema of StructuredContent in successful results. Tools that declare it should always
	// set StructuredContent.
	OutputSchema *jsonschema.Schema
	// Execute the tool call. Return an error on failure, or return a result with IsError: true; do not only
	// describe the failure in Content.
	Execute func(ctx context.Context, toolCallID string, params any, onUpdate AgentToolUpdateCallback) (*AgentToolResult, error)
	// Recovery policy for an effect whose durable intent exists but whose outcome is unknown: "never" | "safe".
	Replay string
	// Per-tool execution mode override.
	//   - "sequential": this tool must execute one at a time with other tool calls.
	//   - "parallel": this tool can execute concurrently with other tool calls.
	//
	// If empty, the default execution mode applies.
	ExecutionMode ToolExecutionMode
}

// port: types.ts AgentContext
// Context snapshot passed into the low-level agent loop.
type AgentContext struct {
	// Transcript visible to the model.
	Messages []AgentMessage
	// Tools available for execution in this run.
	Tools []*AgentTool
}

// AgentEvent 对应 types.ts AgentEvent 联合，Type() 返回源码的 `type` 判别值。
//
// `agent_end` is the last event emitted for a run, but awaited Agent.Subscribe()
// listeners for that event are still part of run settlement. The agent becomes
// idle only after those listeners finish.
type AgentEvent interface {
	Type() string
}

// Agent lifecycle
type AgentStartEvent struct{}

type AgentEndEvent struct {
	Messages []AgentMessage
}

// Turn lifecycle - a turn is one assistant response + any tool calls/results
type TurnStartEvent struct{}

type TurnEndEvent struct {
	Message     AgentMessage
	ToolResults []*ToolResultMessage
}

// Message lifecycle - emitted for system, user, assistant, and toolResult messages
type MessageStartEvent struct {
	Message AgentMessage
}

// Only emitted for assistant messages during streaming
type MessageUpdateEvent struct {
	Message               AgentMessage
	AssistantMessageEvent AssistantMessageEvent
}

type MessageEndEvent struct {
	Message AgentMessage
}

// Tool execution lifecycle
type ToolExecutionStartEvent struct {
	ToolCallID string
	ToolName   string
	Args       map[string]any
}

type ToolExecutionUpdateEvent struct {
	ToolCallID    string
	ToolName      string
	Args          map[string]any
	PartialResult *AgentToolResult
}

type ToolExecutionEndEvent struct {
	ToolCallID string
	ToolName   string
	Result     *AgentToolResult
	IsError    bool
	// Milliseconds Execute() took, measured with a monotonic clock; nil when the tool did not run.
	DurationMs *int64
}

func (*AgentStartEvent) Type() string          { return "agent_start" }
func (*AgentEndEvent) Type() string            { return "agent_end" }
func (*TurnStartEvent) Type() string           { return "turn_start" }
func (*TurnEndEvent) Type() string             { return "turn_end" }
func (*MessageStartEvent) Type() string        { return "message_start" }
func (*MessageUpdateEvent) Type() string       { return "message_update" }
func (*MessageEndEvent) Type() string          { return "message_end" }
func (*ToolExecutionStartEvent) Type() string  { return "tool_execution_start" }
func (*ToolExecutionUpdateEvent) Type() string { return "tool_execution_update" }
func (*ToolExecutionEndEvent) Type() string    { return "tool_execution_end" }
