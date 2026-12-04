package agent

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"arkloop/services/worker/internal/agentcore"
	"arkloop/services/worker/internal/events"
	"arkloop/services/worker/internal/llm"
	"arkloop/services/worker/internal/pipeline"
)

// errRunFinished 在 PrepareRequest 中中止 agentcore：终止事件已登记，由 Run 发出。
var errRunFinished = errors.New("agent run finished")

// coreRun 把一次 Arkloop run 挂到 agentcore 的配置项上。agentcore 负责回合调度、工具
// 调度与 steering 注入；请求改写、重试、预算、heartbeat、ask_user 以及 run event 协议
// 都在这里实现，事件格式与旧 loop 一致。
type coreRun struct {
	loop     *Loop
	ctx      context.Context
	runCtx   *RunContext
	request  llm.Request
	emitter  events.Emitter
	yield    func(events.RunEvent) error
	governor *LoopGovernor

	codec *coreMessageCodec
	tools *coreToolCatalog
	batch *coreToolBatch

	completionTotals       *completionTotals
	promptCacheState       *promptCacheTurnState
	toolResultReplacements *toolResultReplacementState
	prevTurnUsage          map[string]any
	lastCompleted          map[string]any
	turnIndex              int
	turnToolCalls          []llm.ToolCall
	reasoningTurnsUsed     int
	reasoningUsedLastTurn  bool
	pendingActivated       []*agentcore.AgentTool

	continuationMu sync.Mutex
	continuation   continuationBudgetState

	resultMu           sync.Mutex
	seenToolResultKeys map[string]toolResultDedupInfo
	webSourceCount     int

	finished bool
	finishFn func() error

	hostErrMu sync.Mutex
	hostErr   error
}

func (l *Loop) Run(
	ctx context.Context,
	runCtx RunContext,
	request llm.Request,
	emitter events.Emitter,
	yield func(events.RunEvent) error,
) error {
	governor := NewLoopGovernor(runCtx)
	ctx, stopRunTimeouts := governor.WithRunTimeouts(ctx)
	defer stopRunTimeouts()
	if runCtx.ReasoningIterations < 0 {
		if runCtx.RolloutRecorder != nil {
			appendRolloutSync(ctx, runCtx.RolloutRecorder, MakeRunEnd("failed"))
		}
		return yield(emitter.Emit("run.failed", reasoningIterationsExceededError(runCtx.ReasoningIterations).ToJSON(), nil, stringPtr(ErrorClassAgentReasoningIterationsExceeded)))
	}

	run := newCoreRun(l, ctx, &runCtx, request, emitter, yield, governor)
	defer run.closeBatch()
	initialTools, err := run.addTools(request.Tools)
	if err != nil {
		return err
	}
	if runCtx.RolloutRecorder != nil {
		appendRollout(ctx, runCtx.RolloutRecorder, MakeRunMeta(runCtx))
	}

	agentContext := &agentcore.AgentContext{
		Messages: run.codec.toAgentMessages(request.Messages),
		Tools:    initialTools,
	}
	_, err = agentcore.RunAgentLoop(ctx, nil, agentContext, run.loopConfig(), run.handleEvent, run.stream)
	if hostErr := run.currentHostErr(); hostErr != nil {
		return hostErr
	}
	if err != nil && !errors.Is(err, errRunFinished) {
		return err
	}
	return run.complete()
}

func newCoreRun(
	l *Loop,
	ctx context.Context,
	runCtx *RunContext,
	request llm.Request,
	emitter events.Emitter,
	yield func(events.RunEvent) error,
	governor *LoopGovernor,
) *coreRun {
	run := &coreRun{
		loop:                   l,
		ctx:                    ctx,
		runCtx:                 runCtx,
		request:                request,
		emitter:                emitter,
		yield:                  yield,
		governor:               governor,
		tools:                  &coreToolCatalog{specs: map[string]llm.ToolSpec{}, tools: map[string]*agentcore.AgentTool{}},
		completionTotals:       newCompletionTotals(),
		toolResultReplacements: &toolResultReplacementState{ByToolCallID: map[string]string{}},
		continuation: continuationBudgetState{
			Remaining:     maxInt(runCtx.ToolContinuationBudget, 0),
			SessionCounts: map[string]int{},
		},
		seenToolResultKeys: map[string]toolResultDedupInfo{},
	}
	run.codec = newCoreMessageCodec(run.tools.known)
	if promptCacheEnabled(*runCtx) {
		run.promptCacheState = &promptCacheTurnState{KnownToolResultRefs: map[string]struct{}{}}
	}
	return run
}

func (r *coreRun) loopConfig() *agentcore.AgentLoopConfig {
	return &agentcore.AgentLoopConfig{
		Model:               &agentcore.Model{ID: r.request.Model},
		ConvertToLlm:        convertCoreMessages,
		PrepareRequest:      r.prepareRequest,
		FinishTurn:          r.finishTurn,
		PrepareNextTurn:     r.prepareNextTurn,
		GetSteeringMessages: r.steeringMessages,
		ToolExecution:       agentcore.ToolExecutionParallel,
	}
}

func convertCoreMessages(messages []agentcore.AgentMessage) ([]agentcore.Message, error) {
	out := make([]agentcore.Message, 0, len(messages))
	for _, message := range messages {
		if converted, ok := message.(agentcore.Message); ok {
			out = append(out, converted)
		}
	}
	return out, nil
}

func (r *coreRun) handleEvent(event agentcore.AgentEvent) error {
	if err := r.currentHostErr(); err != nil {
		return err
	}
	if r.finished {
		return nil
	}
	switch typed := event.(type) {
	case *agentcore.ToolExecutionStartEvent:
		return r.emitToolCall(typed)
	case *agentcore.MessageEndEvent:
		if result, ok := typed.Message.(*agentcore.ToolResultMessage); ok {
			return r.emitToolResult(result)
		}
	}
	return nil
}

// prepareRequest 对应旧 loop 每轮开头的超时、取消检查与 PreIterHook。
func (r *coreRun) prepareRequest(ctx context.Context, _ *agentcore.PrepareRequestContext) (*agentcore.AgentRequestUpdate, error) {
	termination, err := r.governor.Check(ctx, r.emitter, r.yield)
	if err != nil {
		return nil, err
	}
	switch termination {
	case LoopTerminationDeadline:
		r.finishWith("failed", r.runDeadlineExceeded)
		return nil, errRunFinished
	case LoopTerminationIdle:
		r.finishWith("failed", r.runIdleTimeout)
		return nil, errRunFinished
	}
	if cancelled(*r.runCtx) {
		r.finishWith("", r.runCancelled)
		return nil, errRunFinished
	}
	if r.runCtx.PreIterHook != nil {
		if err := r.runCtx.PreIterHook(ctx, r.turnIndex+1); err != nil {
			return nil, err
		}
	}
	return nil, nil
}

func (r *coreRun) steeringMessages() ([]agentcore.AgentMessage, error) {
	if r.runCtx.PollSteeringInput == nil {
		return nil, nil
	}
	drained, err := drainSteeringMessages(r.ctx, r.runCtx.PollSteeringInput, r.emitter, r.yield)
	if err != nil {
		return nil, err
	}
	recordRuntimeUserMessages(r.runCtx.PipelineRC, drained)
	return r.codec.toAgentMessages(drained), nil
}

// finishTurn 承接工具回合结束后的终止判定与 reasoning 预算；没有工具调用的回合交给
// agentcore 自然结束（期间到达的 steering 会开启新回合）。
func (r *coreRun) finishTurn(_ context.Context, turn *agentcore.AgentTurnContext) (*agentcore.AgentTurnDecision, error) {
	end := &agentcore.AgentTurnDecision{Action: agentcore.AgentTurnEnd}
	if err := r.currentHostErr(); err != nil {
		return nil, err
	}
	if r.finished {
		return end, nil
	}
	r.reasoningUsedLastTurn = false
	if len(turn.ToolResults) == 0 || r.batchFullyResolved() {
		return nil, nil
	}
	if runIdleTimeoutExceeded(r.ctx) {
		r.finishWith("failed", r.runIdleTimeout)
		return end, nil
	}
	if runDeadlineExceeded(r.ctx) {
		r.finishWith("failed", r.runDeadlineExceeded)
		return end, nil
	}
	if heartbeatDecisionFinalized(*r.runCtx) {
		if !r.runCtx.PipelineRC.HeartbeatToolOutcome.Reply {
			r.reasoningTurnsUsed++
			r.finishWith("completed", r.runCompleted)
			return end, nil
		}
		// reply=true: 解除 tool_choice 约束，保留 tool spec 以维持 schema hash 稳定
		r.request.ToolChoice = nil
	}
	if r.runCtx.PipelineRC != nil && r.runCtx.PipelineRC.EndReplyRequested {
		r.reasoningTurnsUsed++
		r.finishWith("completed", r.runCompleted)
		return end, nil
	}
	if r.loop.toolExecutor != nil {
		if activated := r.loop.toolExecutor.DrainActivated(); len(activated) > 0 {
			added, err := r.addTools(activated)
			if err != nil {
				return nil, err
			}
			r.pendingActivated = append(r.pendingActivated, added...)
		}
	}

	pureContinuationTurn := isPureContinuationTurn(r.turnToolCalls)
	reasoningUsed := !pureContinuationTurn || r.batch.continuationRejected
	if reasoningUsed && pureContinuationTurn && hasReasoningIterationLimit(r.runCtx.ReasoningIterations) &&
		r.reasoningTurnsUsed >= r.runCtx.ReasoningIterations {
		r.finishWith("failed", r.reasoningIterationsExceeded)
		return end, nil
	}
	if reasoningUsed {
		r.reasoningTurnsUsed++
	}
	r.reasoningUsedLastTurn = reasoningUsed
	return nil, nil
}

// prepareNextTurn 注入 load_tools 新激活的工具，并给 InteractiveExecutor 的 IterHook 注入用户消息的机会。
func (r *coreRun) prepareNextTurn(turn *agentcore.PrepareNextTurnContext) (*agentcore.AgentLoopTurnUpdate, error) {
	update := &agentcore.AgentLoopTurnUpdate{}
	if len(r.pendingActivated) > 0 {
		next := *turn.Context
		next.Tools = append(append([]*agentcore.AgentTool(nil), turn.Context.Tools...), r.pendingActivated...)
		update.Context = &next
		r.pendingActivated = nil
	}
	if r.reasoningUsedLastTurn && r.runCtx.IterHook != nil {
		injected, inject, err := r.runCtx.IterHook(r.ctx, r.reasoningTurnsUsed)
		if err != nil {
			return nil, err
		}
		if inject && injected != "" {
			update.Messages = []agentcore.AgentMessage{r.codec.toAgent(llm.Message{
				Role:    "user",
				Content: []llm.TextPart{{Text: injected}},
			})}
			if r.runCtx.PipelineRC != nil {
				r.runCtx.PipelineRC.AppendRuntimeUserMessage(injected)
			}
		}
	}
	r.reasoningUsedLastTurn = false
	return update, nil
}

// stream 是一次 provider 请求：把 transcript 还原为 llm.Request，执行旧 loop 的请求改写、
// 重试与事件回放，再把本轮 assistant 消息交还 agentcore。
func (r *coreRun) stream(
	ctx context.Context,
	_ *agentcore.Model,
	transcript *agentcore.TranscriptContext,
	_ *agentcore.SimpleStreamOptions,
	_ agentcore.AssistantMessageEventSink,
) (*agentcore.AssistantMessage, error) {
	r.turnIndex++
	turnIndex := r.turnIndex
	r.closeBatch()
	r.batch = nil
	runCtx := r.runCtx

	messages := compactToolResultsWithState(r.codec.toLLMMessages(transcript.Messages), r.toolResultReplacements)
	base := r.request
	base.Tools = r.currentToolSpecs(transcript.Messages)
	stageStart := time.Now()
	turnRequest := copyRequest(base, messages)
	traceAgentLoopStage(*runCtx, "copy_request", stageStart, map[string]any{
		"message_count": len(messages),
		"tool_count":    len(base.Tools),
	})
	prepareHeartbeatDecisionPhaseRequest(&turnRequest)
	debugEnabled := runCtx.PipelineRC != nil && runCtx.PipelineRC.PromptCacheDebugEnabled

	if runCtx.PipelineRC != nil && runCtx.PipelineRC.PluginHookRunner != nil {
		stageStart = time.Now()
		var pluginErr error
		turnRequest, pluginErr = pipeline.RunPluginBeforeModelCall(ctx, runCtx.PipelineRC, turnRequest)
		traceAgentLoopStage(*runCtx, "plugin_before_model_call_hooks", stageStart, nil)
		if pluginErr != nil {
			r.finishWith("", func() error {
				errorClass := "plugin.before_model_denied"
				return r.yield(r.emitter.Emit("run.failed", map[string]any{
					"error_class": errorClass,
					"message":     pluginErr.Error(),
				}, nil, stringPtr(errorClass)))
			})
			return terminalAssistantMessage(agentcore.StopReasonError), nil
		}
	}
	if r.promptCacheState != nil {
		stageStart = time.Now()
		prepareTurnRequestPromptCache(&turnRequest, *runCtx, r.promptCacheState)
		traceAgentLoopStage(*runCtx, "prepare_prompt_cache", stageStart, nil)
	}
	stageStart = time.Now()
	llm.PrepareRequestModelInputImages(&turnRequest)
	traceAgentLoopStage(*runCtx, "prepare_images", stageStart, nil)
	// computePromptCacheBreak 纯计算：得出 break info 与 stats，并将 state 推进到当前轮
	var breakInfo promptCacheBreakInfo
	var requestStats llm.RequestStats
	stageStart = time.Now()
	if r.promptCacheState != nil {
		breakInfo, requestStats = computePromptCacheBreak(turnRequest, r.promptCacheState)
	} else {
		requestStats = llm.ComputeRequestStats(turnRequest)
	}
	traceAgentLoopStage(*runCtx, "compute_request_stats", stageStart, map[string]any{
		"abstract_request_bytes": requestStats.AbstractRequestBytes,
		"base64_image_bytes":     requestStats.Base64ImageBytes,
		"image_part_count":       requestStats.ImagePartCount,
		"message_bytes":          requestStats.MessagesBytes,
		"tool_bytes":             requestStats.ToolsBytes,
	})
	// emit 调试事件：在 LLM 调用之前。markers 从 plan 计算，与 stream 成败解耦。
	if debugEnabled {
		stageStart = time.Now()
		markers := computePlanMarkers(turnRequest)
		traceAgentLoopStage(*runCtx, "compute_prompt_cache_markers", stageStart, map[string]any{
			"cache_reference_count": markers.CacheReferenceCount,
			"cache_edits_count":     markers.CacheEditsCount,
		})
		stageStart = time.Now()
		payload := buildPromptCacheDebugPayload(
			runCtx.PipelineRC,
			turnIndex,
			promptCacheEnabled(*runCtx),
			requestStats,
			markers,
			breakInfo,
			r.prevTurnUsage,
		)
		if err := r.yield(r.emitter.Emit("run.prompt_cache_debug", payload, nil, nil)); err != nil {
			return nil, err
		}
		traceAgentLoopStage(*runCtx, "emit_prompt_cache_debug", stageStart, nil)
	}

	stageStart = time.Now()
	refreshCacheSafeSnapshot(runCtx, messages, turnRequest)
	traceAgentLoopStage(*runCtx, "refresh_cache_snapshot", stageStart, nil)
	stageStart = time.Now()
	turnRequestContextEstimateTokens := estimateTurnRequestContextTokens(*runCtx, turnRequest)
	traceAgentLoopStage(*runCtx, "estimate_context_tokens", stageStart, map[string]any{
		"estimated_tokens": turnRequestContextEstimateTokens,
	})
	if runCtx.PipelineRC != nil && runCtx.PipelineRC.HookRuntime != nil && runCtx.PipelineRC.HookRegistry != nil {
		stageStart = time.Now()
		runCtx.PipelineRC.HookRuntime.BeforeModelCall(ctx, runCtx.PipelineRC, turnRequest)
		traceAgentLoopStage(*runCtx, "before_model_call_hooks", stageStart, nil)
	}
	stageStart = time.Now()
	turn, err := r.loop.runTurnWithRetry(ctx, *runCtx, turnRequest, r.emitter, r.yield, turnIndex, r.governor)
	traceAgentLoopStage(*runCtx, "run_turn_with_retry", stageStart, nil)
	if err != nil {
		return nil, err
	}
	return r.completeTurn(ctx, turnRequest, turn, turnRequestContextEstimateTokens)
}

func (r *coreRun) completeTurn(
	ctx context.Context,
	turnRequest llm.Request,
	turn turnResult,
	turnRequestContextEstimateTokens int,
) (*agentcore.AssistantMessage, error) {
	runCtx := r.runCtx
	if runIdleTimeoutExceeded(ctx) {
		r.finishWith("failed", r.runIdleTimeout)
		return terminalAssistantMessage(agentcore.StopReasonAborted), nil
	}
	if runDeadlineExceeded(ctx) {
		r.finishWith("failed", r.runDeadlineExceeded)
		return terminalAssistantMessage(agentcore.StopReasonAborted), nil
	}
	r.runModelResponseHooks(ctx, turnRequest, turn)
	if turn.Terminal {
		turn = applyTerminalTotals(turn, r.completionTotals)
	}

	if err := r.yieldTurnEvents(turn); err != nil {
		return nil, err
	}

	if turn.Terminal {
		r.finishWith(terminalStatusFromTurn(turn, "failed"), nil)
		return terminalAssistantMessage(agentcore.StopReasonError), nil
	}
	if turn.Cancelled {
		r.finishWith("cancelled", r.runCancelled)
		return terminalAssistantMessage(agentcore.StopReasonAborted), nil
	}

	pureContinuationTurn := isPureContinuationTurn(turn.ToolCalls)
	if hasReasoningIterationLimit(runCtx.ReasoningIterations) && !pureContinuationTurn && r.reasoningTurnsUsed >= runCtx.ReasoningIterations {
		r.finishWith("failed", r.reasoningIterationsExceeded)
		return terminalAssistantMessage(agentcore.StopReasonError), nil
	}

	if turn.CompletedDataJSON == nil {
		streamErr := llm.InternalStreamEndedError()
		if turnHasRecoverableProgress(turn) {
			streamErr = llm.RetryableStreamEndedError()
		}
		r.finishWith("failed", func() error {
			return r.yield(r.emitter.Emit("run.failed", r.completionTotals.Apply(streamErr.ToJSON()), nil, stringPtr(streamErr.ErrorClass)))
		})
		return terminalAssistantMessage(agentcore.StopReasonError), nil
	}
	r.completionTotals.Add(turn.CompletedDataJSON)

	// emit per-turn 完成事件，含 llm_call_id 和本轮 usage
	attachContextPressureAnchor(turn.CompletedDataJSON, turnRequestContextEstimateTokens)
	if anchor := pressureAnchorFromCompleted(turn.CompletedDataJSON); anchor != nil && runCtx.PipelineRC != nil {
		runCtx.PipelineRC.SetContextCompactPressureAnchor(
			anchor.LastRealPromptTokens,
			anchor.LastRequestContextEstimateTokens,
		)
	}
	if err := r.yield(r.emitter.Emit("llm.turn.completed", turn.CompletedDataJSON, nil, nil)); err != nil {
		return nil, err
	}
	r.prevTurnUsage = copyMap(turn.CompletedDataJSON)
	r.lastCompleted = turn.CompletedDataJSON

	if msg, exceeded := costBudgetExceeded(r.completionTotals, runCtx.MaxCostMicros, runCtx.MaxTotalOutputTokens); exceeded {
		r.finishWith("failed", func() error {
			return r.yield(r.emitter.Emit("run.failed", r.completionTotals.Apply(costBudgetExceededError(msg)), nil, stringPtr(llm.ErrorClassBudgetExceeded)))
		})
		return terminalAssistantMessage(agentcore.StopReasonError), nil
	}

	assistant := turn.assistantHistoryMessage()
	for index := range assistant.ToolCalls {
		assistant.ToolCalls[index] = ensureToolCallID(assistant.ToolCalls[index])
	}
	r.turnToolCalls = assistant.ToolCalls
	if len(assistant.ToolCalls) > 0 {
		if len(pendingToolCalls(assistant.ToolCalls, turn.ToolResults)) > 0 && cancelled(*runCtx) {
			r.finishWith("cancelled", r.runCancelled)
			return terminalAssistantMessage(agentcore.StopReasonAborted), nil
		}
		r.batch = r.newToolBatch(assistant.ToolCalls, turn.ToolResults)
	}
	historyMessage := assistant
	if runCtx.AgentID == "search" && len(assistant.ToolCalls) > 0 {
		historyMessage.Content = nil
	}
	return r.codec.toAgent(historyMessage).(*agentcore.AssistantMessage), nil
}

func (r *coreRun) runModelResponseHooks(ctx context.Context, turnRequest llm.Request, turn turnResult) {
	rc := r.runCtx.PipelineRC
	if rc == nil {
		return
	}
	response := func() pipeline.ModelResponse {
		return pipeline.ModelResponse{
			Model:         turnRequest.Model,
			AssistantText: strings.TrimSpace(turn.AssistantText),
			ToolCalls:     append([]llm.ToolCall(nil), turn.ToolCalls...),
			ToolResults:   append([]llm.StreamToolResult(nil), turn.ToolResults...),
			Completed:     copyMap(turn.CompletedDataJSON),
			Terminal:      turn.Terminal,
			Cancelled:     turn.Cancelled,
		}
	}
	if rc.HookRuntime != nil && rc.HookRegistry != nil {
		rc.HookRuntime.AfterModelResponse(ctx, rc, response())
	}
	if rc.PluginHookRunner != nil {
		pipeline.RunPluginAfterModelResponse(ctx, rc, response())
	}
}

func (r *coreRun) yieldTurnEvents(turn turnResult) error {
	hasToolCalls := len(turn.ToolCalls) > 0
	for _, event := range turn.Events {
		r.governor.Touch()
		if isRunProgressEvent(event) {
			r.governor.TouchProgress()
		}
		if event.Type == "message.delta" && !r.runCtx.StreamThinking {
			if ch, _ := event.DataJSON["channel"].(string); ch == "thinking" {
				continue
			}
		}
		// 当 turn 同时产生了 tool calls 时，只丢弃看起来是 JSON 的非 thinking delta，
		// 保留模型在调用工具前输出的简短说明文本
		if hasToolCalls && event.Type == "message.delta" {
			if ch, _ := event.DataJSON["channel"].(string); ch == "" {
				if text, _ := event.DataJSON["content_delta"].(string); looksLikeJSON(text) {
					continue
				}
			}
		}
		if err := r.yield(event); err != nil {
			return err
		}
	}
	return nil
}

func (r *coreRun) currentToolSpecs(messages []agentcore.Message) []llm.ToolSpec {
	agentMessages := make([]agentcore.AgentMessage, 0, len(messages))
	for _, message := range messages {
		agentMessages = append(agentMessages, message)
	}
	declared := agentcore.GetCurrentTools(agentMessages)
	specs := make([]llm.ToolSpec, 0, len(declared))
	for _, tool := range declared {
		if spec, ok := r.tools.spec(tool.Name); ok {
			specs = append(specs, spec)
		}
	}
	return specs
}

func (r *coreRun) batchFullyResolved() bool {
	if r.batch == nil {
		return false
	}
	for _, entry := range r.batch.calls {
		if entry.resolved == nil {
			return false
		}
	}
	return true
}

func (r *coreRun) closeBatch() {
	if r.batch != nil {
		r.batch.cancel()
	}
}

// terminalAssistantMessage 只用于让 agentcore 结束本次 run，不进入任何请求。
func terminalAssistantMessage(reason agentcore.StopReason) *agentcore.AssistantMessage {
	return &agentcore.AssistantMessage{StopReason: reason}
}

// finishWith 登记终止：status 非空时写 rollout run_end，event 为 nil 表示终止事件已在本轮回放。
func (r *coreRun) finishWith(status string, event func() error) {
	if r.finished {
		return
	}
	r.finished = true
	if status != "" {
		recordRunEnd(r.ctx, r.runCtx.RolloutRecorder, status)
	}
	r.finishFn = event
}

func (r *coreRun) complete() error {
	if !r.finished {
		r.finishWith("completed", r.runCompleted)
	}
	if r.finishFn == nil {
		return nil
	}
	return r.finishFn()
}

func (r *coreRun) runCompleted() error {
	return r.yield(r.emitter.Emit("run.completed", r.completionTotals.Apply(r.lastCompleted), nil, nil))
}

func (r *coreRun) runCancelled() error {
	return r.yield(r.emitter.Emit("run.cancelled", r.completionTotals.Apply(map[string]any{"reason": "cancel_signal"}), nil, nil))
}

func (r *coreRun) reasoningIterationsExceeded() error {
	return r.yield(r.emitter.Emit("run.failed", r.completionTotals.Apply(reasoningIterationsExceededError(r.runCtx.ReasoningIterations).ToJSON()), nil, stringPtr(ErrorClassAgentReasoningIterationsExceeded)))
}

func (r *coreRun) runIdleTimeout() error {
	return yieldRunIdleTimeout(r.emitter, r.yield, *r.runCtx, r.governor)
}

func (r *coreRun) runDeadlineExceeded() error {
	return yieldRunDeadlineExceeded(r.emitter, r.yield, *r.runCtx)
}

// fail 记录工具执行中的宿主错误（事件写出失败、执行器缺失）。agentcore 会把 Execute 的错误
// 转成工具错误结果，这里保留原错误并在下一个事件或回合结束时中止整个 run。
func (r *coreRun) fail(err error) {
	r.hostErrMu.Lock()
	if r.hostErr == nil {
		r.hostErr = err
	}
	r.hostErrMu.Unlock()
}

func (r *coreRun) currentHostErr() error {
	r.hostErrMu.Lock()
	defer r.hostErrMu.Unlock()
	return r.hostErr
}
