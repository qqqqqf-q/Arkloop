package agentcore

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"
)

// port: agent.ts defaultConvertToLlm
func defaultConvertToLlm(messages []AgentMessage) ([]Message, error) {
	filtered := []Message{}
	for _, message := range messages {
		switch message.Role() {
		case "system", "user", "assistant", "toolResult":
			if llmMessage, ok := message.(Message); ok {
				filtered = append(filtered, llmMessage)
			}
		}
	}
	return filtered, nil
}

// port: agent.ts EMPTY_USAGE
var emptyUsage = Usage{}

// port: agent.ts DEFAULT_MODEL
var defaultModel = &Model{
	ID:            "unknown",
	Name:          "unknown",
	API:           "unknown",
	Provider:      "unknown",
	BaseURL:       "",
	Reasoning:     false,
	Input:         []string{},
	Cost:          ModelCost{},
	ContextWindow: 0,
	MaxTokens:     0,
}

// port: agent.ts MutableAgentState（同时承担 types.ts AgentState 的访问器语义）
// Public agent state.
//
// Tools and Messages use accessor methods so implementations can copy
// assigned slices before storing them. 字段由 mu 保护，供运行 goroutine 与外部读取者并发访问。
type AgentState struct {
	mu               sync.Mutex
	model            *Model
	thinkingLevel    ThinkingLevel
	tools            []*AgentTool
	messages         []AgentMessage
	isStreaming      bool
	streamingMessage AgentMessage
	pendingToolCalls map[string]struct{}
	errorMessage     string
}

// port: agent.ts AgentInitialState
// Initial state for Agent. SystemPrompt and Tools become the leading system message unless Messages already starts with one.
type AgentInitialState struct {
	SystemPrompt  string
	Model         *Model
	ThinkingLevel ThinkingLevel
	Tools         []*AgentTool
	Messages      []AgentMessage
}

// port: agent.ts createMutableAgentState
func createMutableAgentState(initialState *AgentInitialState) *AgentState {
	tools := []*AgentTool{}
	messages := []AgentMessage{}
	systemPrompt := ""
	var model *Model
	var thinkingLevel ThinkingLevel
	if initialState != nil {
		if initialState.Tools != nil {
			tools = slices.Clone(initialState.Tools)
		}
		if initialState.Messages != nil {
			messages = slices.Clone(initialState.Messages)
		}
		systemPrompt = initialState.SystemPrompt
		model = initialState.Model
		thinkingLevel = initialState.ThinkingLevel
	}
	declarations := make([]*Tool, 0, len(tools))
	for _, tool := range tools {
		declarations = append(declarations, ToToolDeclaration(&tool.Tool))
	}
	initialMessage := CreateInitialSystemMessage(systemPrompt, declarations)
	if (len(messages) == 0 || messages[0].Role() != "system") && initialMessage != nil {
		messages = append([]AgentMessage{initialMessage}, messages...)
	}

	if model == nil {
		model = defaultModel
	}
	if thinkingLevel == "" {
		thinkingLevel = ThinkingOff
	}
	return &AgentState{
		model:            model,
		thinkingLevel:    thinkingLevel,
		tools:            tools,
		messages:         messages,
		isStreaming:      false,
		streamingMessage: nil,
		pendingToolCalls: map[string]struct{}{},
		errorMessage:     "",
	}
}

// port: agent.ts createMutableAgentState get systemPrompt
// Current system prompt, replayed from the transcript's system messages.
//
// Read-only: to change the prompt, append a system message with content or sections.
func (s *AgentState) SystemPrompt() string {
	s.mu.Lock()
	messages := s.messages
	s.mu.Unlock()
	return GetCurrentSystemPrompt(messages)
}

// Active model used for future turns.
func (s *AgentState) Model() *Model {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.model
}

func (s *AgentState) SetModel(model *Model) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.model = model
}

// Requested reasoning level for future turns.
func (s *AgentState) ThinkingLevel() ThinkingLevel {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.thinkingLevel
}

func (s *AgentState) SetThinkingLevel(thinkingLevel ThinkingLevel) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.thinkingLevel = thinkingLevel
}

// port: agent.ts createMutableAgentState get tools
// Executable tools.
//
// Differences from the tools declared in the transcript are announced to the model
// with a system message before the next request.
func (s *AgentState) Tools() []*AgentTool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.tools
}

// port: agent.ts createMutableAgentState set tools
// Assigning a new slice copies the top-level slice.
func (s *AgentState) SetTools(nextTools []*AgentTool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tools = slices.Clone(nextTools)
}

// port: agent.ts createMutableAgentState get messages
// Conversation transcript. System messages in the transcript carry the prompt and tool declarations.
func (s *AgentState) Messages() []AgentMessage {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.messages
}

// port: agent.ts createMutableAgentState set messages
// Assigning a new slice copies the top-level slice.
func (s *AgentState) SetMessages(nextMessages []AgentMessage) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.messages = slices.Clone(nextMessages)
	if s.messages == nil {
		s.messages = []AgentMessage{}
	}
}

// True while the agent is processing a prompt or continuation.
//
// This remains true until awaited `agent_end` listeners settle.
func (s *AgentState) IsStreaming() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.isStreaming
}

// Partial assistant message for the current streamed response, if any.
func (s *AgentState) StreamingMessage() AgentMessage {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.streamingMessage
}

// Tool call ids currently executing. 返回的集合只读（状态更新总是替换整个集合）。
func (s *AgentState) PendingToolCalls() map[string]struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pendingToolCalls
}

// Error message from the most recent failed or aborted assistant turn, if any.
func (s *AgentState) ErrorMessage() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.errorMessage
}

// port: agent.ts AgentOptions
// Options for constructing an Agent.
type AgentOptions struct {
	InitialState               *AgentInitialState
	ConvertToLlm               func(messages []AgentMessage) ([]Message, error)
	TransformContext           func(ctx context.Context, messages []AgentMessage) ([]AgentMessage, error)
	StreamFn                   StreamFn
	GetAPIKey                  func(provider string) (string, error)
	OnPayload                  func(payload any, model *Model) (any, error)
	OnResponse                 func(response ProviderResponse, model *Model) error
	OnProviderStreamEvent      func(data any, model *Model) error
	BeforeToolCall             func(ctx context.Context, toolContext *BeforeToolCallContext) (*BeforeToolCallResult, error)
	AfterToolCall              func(ctx context.Context, toolContext *AfterToolCallContext) (*AfterToolCallResult, error)
	FinishTurn                 FinishTurn
	PrepareRequest             PrepareRequest
	PrepareNextTurn            func(ctx context.Context) (*AgentLoopTurnUpdate, error)
	PrepareNextTurnWithContext func(
		ctx context.Context,
		turn *PrepareNextTurnContext,
	) (*AgentLoopTurnUpdate, error)
	SteeringMode    QueueMode
	FollowUpMode    QueueMode
	SessionID       string
	ThinkingBudgets *ThinkingBudgets
	Transport       Transport
	MaxRetryDelayMs *int64
	ToolExecution   ToolExecutionMode
}

// port: agent.ts PendingMessageQueue
// 并发保护由 Agent.queueMu 负责。
type pendingMessageQueue struct {
	messages []AgentMessage
	mode     QueueMode
}

// port: agent.ts PendingMessageQueue constructor
func newPendingMessageQueue(mode QueueMode) *pendingMessageQueue {
	return &pendingMessageQueue{messages: []AgentMessage{}, mode: mode}
}

// port: agent.ts PendingMessageQueue.enqueue
func (q *pendingMessageQueue) enqueue(message AgentMessage) {
	q.messages = append(q.messages, message)
}

// port: agent.ts PendingMessageQueue.hasItems
func (q *pendingMessageQueue) hasItems() bool {
	return len(q.messages) > 0
}

// port: agent.ts PendingMessageQueue.peek
func (q *pendingMessageQueue) peek() []AgentMessage {
	if q.mode == QueueModeAll {
		return slices.Clone(q.messages)
	}
	if len(q.messages) > 0 && q.messages[0] != nil {
		return []AgentMessage{q.messages[0]}
	}
	return []AgentMessage{}
}

// port: agent.ts PendingMessageQueue.drain
func (q *pendingMessageQueue) drain() []AgentMessage {
	drained := q.peek()
	q.messages = slices.Clone(q.messages[len(drained):])
	return drained
}

// port: agent.ts PendingMessageQueue.clear
func (q *pendingMessageQueue) clear() {
	q.messages = []AgentMessage{}
}

// port: agent.ts ActiveRun
// done 关闭对应 promise resolve；cancel 对应 abortController.abort()。
type activeRun struct {
	done   chan struct{}
	ctx    context.Context
	cancel context.CancelFunc
}

// agentListener 对应 listeners Set 中的一项；Go 函数不可比较，用指针身份代替 Set 去重与删除。
type agentListener struct {
	fn func(ctx context.Context, event AgentEvent) error
}

// port: agent.ts Agent
// Stateful wrapper around the low-level agent loop.
//
// Agent owns the current transcript, emits lifecycle events, executes tools,
// and exposes queueing APIs for steering and follow-up messages.
type Agent struct {
	state         *AgentState
	listenersMu   sync.Mutex
	listeners     []*agentListener
	queueMu       sync.Mutex
	steeringQueue *pendingMessageQueue
	followUpQueue *pendingMessageQueue

	ConvertToLlm               func(messages []AgentMessage) ([]Message, error)
	TransformContext           func(ctx context.Context, messages []AgentMessage) ([]AgentMessage, error)
	StreamFunction             StreamFn
	GetAPIKey                  func(provider string) (string, error)
	OnPayload                  func(payload any, model *Model) (any, error)
	OnResponse                 func(response ProviderResponse, model *Model) error
	OnProviderStreamEvent      func(data any, model *Model) error
	BeforeToolCall             func(ctx context.Context, toolContext *BeforeToolCallContext) (*BeforeToolCallResult, error)
	AfterToolCall              func(ctx context.Context, toolContext *AfterToolCallContext) (*AfterToolCallResult, error)
	FinishTurn                 FinishTurn
	PrepareRequest             PrepareRequest
	PrepareNextTurn            func(ctx context.Context) (*AgentLoopTurnUpdate, error)
	PrepareNextTurnWithContext func(
		ctx context.Context,
		turn *PrepareNextTurnContext,
	) (*AgentLoopTurnUpdate, error)

	runMu     sync.Mutex
	activeRun *activeRun

	// Session identifier forwarded to providers for cache-aware backends.
	SessionID string
	// Optional per-level thinking token budgets forwarded to the stream function.
	ThinkingBudgets *ThinkingBudgets
	// Preferred transport forwarded to the stream function.
	Transport Transport
	// Optional cap for provider-requested retry delays.
	MaxRetryDelayMs *int64
	// Tool execution strategy for assistant messages that contain multiple tool calls.
	ToolExecution ToolExecutionMode
}

// port: agent.ts Agent constructor
func NewAgent(options *AgentOptions) (*Agent, error) {
	// Older callers may omit options or StreamFn even though the current API requires them.
	runtimeOptions := options
	if runtimeOptions == nil {
		runtimeOptions = &AgentOptions{}
	}
	agent := &Agent{}
	agent.state = createMutableAgentState(runtimeOptions.InitialState)
	agent.ConvertToLlm = runtimeOptions.ConvertToLlm
	if agent.ConvertToLlm == nil {
		agent.ConvertToLlm = defaultConvertToLlm
	}
	agent.TransformContext = runtimeOptions.TransformContext
	agent.StreamFunction = runtimeOptions.StreamFn
	if agent.StreamFunction == nil {
		streamFn, err := getDefaultStreamFn()
		if err != nil {
			return nil, err
		}
		agent.StreamFunction = streamFn
	}
	agent.GetAPIKey = runtimeOptions.GetAPIKey
	agent.OnPayload = runtimeOptions.OnPayload
	agent.OnResponse = runtimeOptions.OnResponse
	agent.OnProviderStreamEvent = runtimeOptions.OnProviderStreamEvent
	agent.BeforeToolCall = runtimeOptions.BeforeToolCall
	agent.AfterToolCall = runtimeOptions.AfterToolCall
	agent.FinishTurn = runtimeOptions.FinishTurn
	agent.PrepareRequest = runtimeOptions.PrepareRequest
	agent.PrepareNextTurn = runtimeOptions.PrepareNextTurn
	agent.PrepareNextTurnWithContext = runtimeOptions.PrepareNextTurnWithContext
	steeringMode := runtimeOptions.SteeringMode
	if steeringMode == "" {
		steeringMode = QueueModeOneAtATime
	}
	agent.steeringQueue = newPendingMessageQueue(steeringMode)
	followUpMode := runtimeOptions.FollowUpMode
	if followUpMode == "" {
		followUpMode = QueueModeOneAtATime
	}
	agent.followUpQueue = newPendingMessageQueue(followUpMode)
	agent.SessionID = runtimeOptions.SessionID
	agent.ThinkingBudgets = runtimeOptions.ThinkingBudgets
	agent.Transport = runtimeOptions.Transport
	if agent.Transport == "" {
		agent.Transport = TransportAuto
	}
	agent.MaxRetryDelayMs = runtimeOptions.MaxRetryDelayMs
	agent.ToolExecution = runtimeOptions.ToolExecution
	if agent.ToolExecution == "" {
		agent.ToolExecution = ToolExecutionParallel
	}
	return agent, nil
}

// port: agent.ts Agent.subscribe
// Subscribe to agent lifecycle events.
//
// Listeners are called in subscription order and are included in
// the current run's settlement. Listeners also receive the active abort
// context for the current run.
//
// `agent_end` is the final emitted event for a run, but the agent does not
// become idle until all listeners for that event have returned.
func (a *Agent) Subscribe(listener func(ctx context.Context, event AgentEvent) error) func() {
	entry := &agentListener{fn: listener}
	a.listenersMu.Lock()
	a.listeners = append(a.listeners, entry)
	a.listenersMu.Unlock()
	return func() {
		a.listenersMu.Lock()
		defer a.listenersMu.Unlock()
		a.listeners = slices.DeleteFunc(a.listeners, func(candidate *agentListener) bool {
			return candidate == entry
		})
	}
}

// port: agent.ts Agent.state
// Current agent state.
//
// Assigning tools or messages copies the provided top-level slice.
func (a *Agent) State() *AgentState {
	return a.state
}

// port: agent.ts Agent.steeringMode (set)
// Controls how queued steering messages are drained.
func (a *Agent) SetSteeringMode(mode QueueMode) {
	a.queueMu.Lock()
	defer a.queueMu.Unlock()
	a.steeringQueue.mode = mode
}

// port: agent.ts Agent.steeringMode (get)
func (a *Agent) SteeringMode() QueueMode {
	a.queueMu.Lock()
	defer a.queueMu.Unlock()
	return a.steeringQueue.mode
}

// port: agent.ts Agent.followUpMode (set)
// Controls how queued follow-up messages are drained.
func (a *Agent) SetFollowUpMode(mode QueueMode) {
	a.queueMu.Lock()
	defer a.queueMu.Unlock()
	a.followUpQueue.mode = mode
}

// port: agent.ts Agent.followUpMode (get)
func (a *Agent) FollowUpMode() QueueMode {
	a.queueMu.Lock()
	defer a.queueMu.Unlock()
	return a.followUpQueue.mode
}

// port: agent.ts Agent.steer
// Queue a message to be injected after the current assistant turn finishes.
func (a *Agent) Steer(message AgentMessage) {
	a.queueMu.Lock()
	defer a.queueMu.Unlock()
	a.steeringQueue.enqueue(message)
}

// port: agent.ts Agent.followUp
// Queue a message to run only after the agent would otherwise stop.
func (a *Agent) FollowUp(message AgentMessage) {
	a.queueMu.Lock()
	defer a.queueMu.Unlock()
	a.followUpQueue.enqueue(message)
}

// port: agent.ts Agent.clearSteeringQueue
// Remove all queued steering messages.
func (a *Agent) ClearSteeringQueue() {
	a.queueMu.Lock()
	defer a.queueMu.Unlock()
	a.steeringQueue.clear()
}

// port: agent.ts Agent.clearFollowUpQueue
// Remove all queued follow-up messages.
func (a *Agent) ClearFollowUpQueue() {
	a.queueMu.Lock()
	defer a.queueMu.Unlock()
	a.followUpQueue.clear()
}

// port: agent.ts Agent.clearAllQueues
// Remove all queued steering and follow-up messages.
func (a *Agent) ClearAllQueues() {
	a.ClearSteeringQueue()
	a.ClearFollowUpQueue()
}

// port: agent.ts Agent.hasQueuedMessages
// Returns true when either queue still contains pending messages.
func (a *Agent) HasQueuedMessages() bool {
	a.queueMu.Lock()
	defer a.queueMu.Unlock()
	return a.steeringQueue.hasItems() || a.followUpQueue.hasItems()
}

// port: agent.ts Agent.peekQueuedMessages
// Preview the messages selected for the next turn without consuming them.
func (a *Agent) PeekQueuedMessages() []AgentMessage {
	a.queueMu.Lock()
	defer a.queueMu.Unlock()
	steering := a.steeringQueue.peek()
	if len(steering) > 0 {
		return steering
	}
	return a.followUpQueue.peek()
}

// port: agent.ts Agent.signal
// Active abort context for the current run, if any.
func (a *Agent) Signal() context.Context {
	a.runMu.Lock()
	defer a.runMu.Unlock()
	if a.activeRun == nil {
		return nil
	}
	return a.activeRun.ctx
}

// port: agent.ts Agent.abort
// Abort the current run, if one is active.
func (a *Agent) Abort() {
	a.runMu.Lock()
	defer a.runMu.Unlock()
	if a.activeRun != nil {
		a.activeRun.cancel()
	}
}

// port: agent.ts Agent.waitForIdle
// Block until the current run and all event listeners have finished.
//
// This returns after `agent_end` listeners settle.
func (a *Agent) WaitForIdle() {
	a.runMu.Lock()
	run := a.activeRun
	a.runMu.Unlock()
	if run == nil {
		return
	}
	<-run.done
}

// port: agent.ts Agent.reset
// Clear conversation state and queues while retaining the replayed prompt/tool baseline.
func (a *Agent) Reset() error {
	a.runMu.Lock()
	running := a.activeRun != nil
	a.runMu.Unlock()
	if running {
		return errors.New("Agent is already processing. Wait for completion before resetting.")
	}

	a.state.mu.Lock()
	baseline := GetCurrentSystemMessage(a.state.messages)
	if baseline != nil {
		a.state.messages = []AgentMessage{baseline}
	} else {
		a.state.messages = []AgentMessage{}
	}
	a.state.isStreaming = false
	a.state.streamingMessage = nil
	a.state.pendingToolCalls = map[string]struct{}{}
	a.state.errorMessage = ""
	a.state.mu.Unlock()
	a.ClearFollowUpQueue()
	a.ClearSteeringQueue()
	return nil
}

// port: agent.ts Agent.prompt
// Start a new prompt from text, a single message, or a batch of messages.
// input 取 string（可附 images）、AgentMessage 或 []AgentMessage，对应源码的两个重载。
func (a *Agent) Prompt(input any, images ...*ImageContent) error {
	a.runMu.Lock()
	running := a.activeRun != nil
	a.runMu.Unlock()
	if running {
		return errors.New(
			"Agent is already processing a prompt. Use steer() or followUp() to queue messages, or wait for completion.",
		)
	}
	messages, err := a.normalizePromptInput(input, images)
	if err != nil {
		return err
	}
	return a.runPromptMessages(messages, promptRunOptions{})
}

// port: agent.ts Agent.continue
// Continue from the current transcript. The last message must be a user or tool-result message.
func (a *Agent) Continue() error {
	a.runMu.Lock()
	running := a.activeRun != nil
	a.runMu.Unlock()
	if running {
		return errors.New("Agent is already processing. Wait for completion before continuing.")
	}

	messages := a.state.Messages()
	var lastMessage AgentMessage
	if len(messages) > 0 {
		lastMessage = messages[len(messages)-1]
	}
	allSystem := true
	for _, message := range messages {
		if message.Role() != "system" {
			allSystem = false
			break
		}
	}
	if lastMessage == nil || allSystem {
		return errors.New("No messages to continue from")
	}

	if lastMessage.Role() == "assistant" {
		a.queueMu.Lock()
		queuedSteering := a.steeringQueue.drain()
		a.queueMu.Unlock()
		if len(queuedSteering) > 0 {
			return a.runPromptMessages(queuedSteering, promptRunOptions{skipInitialSteeringPoll: true})
		}

		a.queueMu.Lock()
		queuedFollowUps := a.followUpQueue.drain()
		a.queueMu.Unlock()
		if len(queuedFollowUps) > 0 {
			return a.runPromptMessages(queuedFollowUps, promptRunOptions{})
		}

		return errors.New("Cannot continue from message role: assistant")
	}

	return a.runContinuation()
}

// port: agent.ts Agent.normalizePromptInput
func (a *Agent) normalizePromptInput(input any, images []*ImageContent) ([]AgentMessage, error) {
	if messages, ok := input.([]AgentMessage); ok {
		return messages, nil
	}

	text, ok := input.(string)
	if !ok {
		message, isMessage := input.(AgentMessage)
		if !isMessage {
			return nil, errors.New("prompt input must be a string, an AgentMessage, or []AgentMessage")
		}
		return []AgentMessage{message}, nil
	}

	content := UserBlocks{&TextContent{Text: text}}
	if len(images) > 0 {
		for _, image := range images {
			content = append(content, image)
		}
	}
	return []AgentMessage{&UserMessage{Content: content, Timestamp: time.Now().UnixMilli()}}, nil
}

// promptRunOptions 对应 runPromptMessages / createLoopConfig 的 `{ skipInitialSteeringPoll?: boolean }`。
type promptRunOptions struct {
	skipInitialSteeringPoll bool
}

// port: agent.ts Agent.runPromptMessages
func (a *Agent) runPromptMessages(messages []AgentMessage, options promptRunOptions) error {
	return a.runWithLifecycle(func(ctx context.Context) error {
		_, err := RunAgentLoop(
			ctx,
			messages,
			a.createContextSnapshot(),
			a.createLoopConfig(options),
			a.processEvents,
			a.StreamFunction,
		)
		return err
	})
}

// port: agent.ts Agent.runContinuation
func (a *Agent) runContinuation() error {
	return a.runWithLifecycle(func(ctx context.Context) error {
		_, err := RunAgentLoopContinue(
			ctx,
			a.createContextSnapshot(),
			a.createLoopConfig(promptRunOptions{}),
			a.processEvents,
			a.StreamFunction,
		)
		return err
	})
}

// port: agent.ts Agent.createContextSnapshot
func (a *Agent) createContextSnapshot() *AgentContext {
	a.state.mu.Lock()
	defer a.state.mu.Unlock()
	return &AgentContext{
		Messages: slices.Clone(a.state.messages),
		Tools:    slices.Clone(a.state.tools),
	}
}

// port: agent.ts Agent.createLoopConfig
func (a *Agent) createLoopConfig(options promptRunOptions) *AgentLoopConfig {
	skipInitialSteeringPoll := options.skipInitialSteeringPoll
	config := &AgentLoopConfig{
		Model:        a.state.Model(),
		ConvertToLlm: a.ConvertToLlm,
	}
	if thinkingLevel := a.state.ThinkingLevel(); thinkingLevel != ThinkingOff {
		config.Reasoning = thinkingLevel
	}
	config.SessionID = a.SessionID
	config.OnPayload = a.OnPayload
	config.OnResponse = a.OnResponse
	config.OnProviderStreamEvent = a.OnProviderStreamEvent
	config.Transport = a.Transport
	config.ThinkingBudgets = a.ThinkingBudgets
	config.MaxRetryDelayMs = a.MaxRetryDelayMs
	config.ToolExecution = a.ToolExecution
	config.BeforeToolCall = a.BeforeToolCall
	config.AfterToolCall = a.AfterToolCall
	config.FinishTurn = a.FinishTurn
	config.PrepareRequest = a.PrepareRequest
	if a.PrepareNextTurnWithContext != nil || a.PrepareNextTurn != nil {
		config.PrepareNextTurn = func(turn *PrepareNextTurnContext) (*AgentLoopTurnUpdate, error) {
			if a.PrepareNextTurnWithContext != nil {
				return a.PrepareNextTurnWithContext(a.Signal(), turn)
			}
			if a.PrepareNextTurn == nil {
				return nil, nil
			}
			return a.PrepareNextTurn(a.Signal())
		}
	}
	config.TransformContext = a.TransformContext
	config.GetAPIKey = a.GetAPIKey
	config.GetSteeringMessages = func() ([]AgentMessage, error) {
		if skipInitialSteeringPoll {
			skipInitialSteeringPoll = false
			return []AgentMessage{}, nil
		}
		a.queueMu.Lock()
		defer a.queueMu.Unlock()
		return a.steeringQueue.drain(), nil
	}
	config.GetFollowUpMessages = func() ([]AgentMessage, error) {
		a.queueMu.Lock()
		defer a.queueMu.Unlock()
		return a.followUpQueue.drain(), nil
	}
	return config
}

// port: agent.ts Agent.runWithLifecycle
func (a *Agent) runWithLifecycle(executor func(ctx context.Context) error) error {
	a.runMu.Lock()
	if a.activeRun != nil {
		a.runMu.Unlock()
		return errors.New("Agent is already processing.")
	}

	runCtx, cancel := context.WithCancel(context.Background())
	run := &activeRun{done: make(chan struct{}), ctx: runCtx, cancel: cancel}
	a.activeRun = run
	a.runMu.Unlock()

	a.state.mu.Lock()
	a.state.isStreaming = true
	a.state.streamingMessage = nil
	a.state.errorMessage = ""
	a.state.mu.Unlock()

	// try / catch / finally
	var failure error
	if err := executor(runCtx); err != nil {
		failure = a.handleRunFailure(err, runCtx.Err() != nil)
	}
	a.finishRun()
	return failure
}

// port: agent.ts Agent.handleRunFailure
func (a *Agent) handleRunFailure(err error, aborted bool) error {
	model := a.state.Model()
	stopReason := StopReasonError
	if aborted {
		stopReason = StopReasonAborted
	}
	failureMessage := &AssistantMessage{
		Content:      []AssistantContent{&TextContent{Text: ""}},
		API:          model.API,
		Provider:     model.Provider,
		Model:        model.ID,
		Usage:        emptyUsage,
		StopReason:   stopReason,
		ErrorMessage: err.Error(),
		Timestamp:    time.Now().UnixMilli(),
	}
	if err := a.processEvents(&MessageStartEvent{Message: failureMessage}); err != nil {
		return err
	}
	if err := a.processEvents(&MessageEndEvent{Message: failureMessage}); err != nil {
		return err
	}
	if err := a.processEvents(&TurnEndEvent{Message: failureMessage, ToolResults: []*ToolResultMessage{}}); err != nil {
		return err
	}
	return a.processEvents(&AgentEndEvent{Messages: []AgentMessage{failureMessage}})
}

// port: agent.ts Agent.finishRun
func (a *Agent) finishRun() {
	a.state.mu.Lock()
	a.state.isStreaming = false
	a.state.streamingMessage = nil
	a.state.pendingToolCalls = map[string]struct{}{}
	a.state.mu.Unlock()
	a.runMu.Lock()
	if a.activeRun != nil {
		close(a.activeRun.done)
	}
	a.activeRun = nil
	a.runMu.Unlock()
}

// port: agent.ts Agent.processEvents
// Reduce internal state for a loop event, then call listeners.
//
// `agent_end` only means no further loop events will be emitted. The run is
// considered idle later, after all listeners for `agent_end` finish
// and finishRun() clears runtime-owned state.
func (a *Agent) processEvents(event AgentEvent) error {
	a.state.mu.Lock()
	switch typed := event.(type) {
	case *MessageStartEvent:
		a.state.streamingMessage = typed.Message

	case *MessageUpdateEvent:
		a.state.streamingMessage = typed.Message

	case *MessageEndEvent:
		a.state.streamingMessage = nil
		a.state.messages = append(a.state.messages, typed.Message)

	case *ToolExecutionStartEvent:
		pendingToolCalls := make(map[string]struct{}, len(a.state.pendingToolCalls)+1)
		for id := range a.state.pendingToolCalls {
			pendingToolCalls[id] = struct{}{}
		}
		pendingToolCalls[typed.ToolCallID] = struct{}{}
		a.state.pendingToolCalls = pendingToolCalls

	case *ToolExecutionEndEvent:
		pendingToolCalls := make(map[string]struct{}, len(a.state.pendingToolCalls))
		for id := range a.state.pendingToolCalls {
			pendingToolCalls[id] = struct{}{}
		}
		delete(pendingToolCalls, typed.ToolCallID)
		a.state.pendingToolCalls = pendingToolCalls

	case *TurnEndEvent:
		if assistant, ok := typed.Message.(*AssistantMessage); ok && assistant.ErrorMessage != "" {
			a.state.errorMessage = assistant.ErrorMessage
		}

	case *AgentEndEvent:
		a.state.streamingMessage = nil
	}
	a.state.mu.Unlock()

	signal := a.Signal()
	if signal == nil {
		return errors.New("Agent listener invoked outside active run")
	}
	a.listenersMu.Lock()
	listeners := slices.Clone(a.listeners)
	a.listenersMu.Unlock()
	for _, listener := range listeners {
		if err := listener.fn(signal, event); err != nil {
			return err
		}
	}
	return nil
}
