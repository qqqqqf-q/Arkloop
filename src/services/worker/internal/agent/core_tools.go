package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sync"

	"arkloop/services/worker/internal/agentcore"
	"arkloop/services/worker/internal/llm"
	"arkloop/services/worker/internal/tools"
	"arkloop/services/worker/internal/tools/builtin/askuser"
	"github.com/google/jsonschema-go/jsonschema"
)

// coreToolBatch 是一条 assistant 消息里全部工具调用的执行状态。agentcore 只负责
// 串行/并行调度，串行批次失败后跳过余下调用、并行批次失败后取消兄弟调用、并发上限
// 这些既有语义由这里承接。
type coreToolBatch struct {
	serial bool
	ctx    context.Context
	cancel context.CancelFunc
	sem    chan struct{}

	mu                   sync.Mutex
	calls                map[string]*coreToolCall
	failed               bool
	continuationRejected bool
}

type coreToolCall struct {
	call       llm.ToolCall
	resolved   *llm.StreamToolResult // provider 已给出结果（如参数 JSON 修复提示），不再执行
	executed   bool
	result     tools.ExecutionResult
	toolResult llm.StreamToolResult
	askUser    bool
	suppress   bool
	rollout    bool
}

func (r *coreRun) newToolBatch(toolCalls []llm.ToolCall, resolved []llm.StreamToolResult) *coreToolBatch {
	batchCtx, cancel := context.WithCancel(r.ctx)
	batch := &coreToolBatch{ctx: batchCtx, cancel: cancel, calls: map[string]*coreToolCall{}}
	resolvedByID := map[string]llm.StreamToolResult{}
	for _, item := range resolved {
		resolvedByID[item.ToolCallID] = item
	}
	regular := 0
	for _, call := range toolCalls {
		entry := &coreToolCall{call: call}
		if item, ok := resolvedByID[call.ToolCallID]; ok {
			entry.resolved = &item
		} else if call.ToolName != askUserToolName && !isContinuationToolName(call.ToolName) {
			regular++
		}
		if tool := r.tools.get(call.ToolName); tool != nil && tool.ExecutionMode == agentcore.ToolExecutionSequential {
			batch.serial = true
		}
		batch.calls[call.ToolCallID] = entry
	}
	parallelism := r.runCtx.MaxParallelToolCalls
	if parallelism <= 0 || parallelism > regular {
		parallelism = regular
	}
	batch.sem = make(chan struct{}, maxInt(parallelism, 1))
	return batch
}

func (b *coreToolBatch) entry(toolCallID string) *coreToolCall {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.calls[toolCallID]
}

func (b *coreToolBatch) markFailed() {
	b.mu.Lock()
	b.failed = true
	b.mu.Unlock()
}

func (b *coreToolBatch) hasFailed() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.failed
}

// coreToolCatalog 保存按名字可执行的 Arkloop tool spec；load_tools 激活的工具追加进来。
type coreToolCatalog struct {
	mu    sync.RWMutex
	specs map[string]llm.ToolSpec
	tools map[string]*agentcore.AgentTool
}

func (c *coreToolCatalog) get(name string) *agentcore.AgentTool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.tools[name]
}

func (c *coreToolCatalog) spec(name string) (llm.ToolSpec, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	spec, ok := c.specs[name]
	return spec, ok
}

func (c *coreToolCatalog) known(name string) bool {
	return c.get(name) != nil
}

func (r *coreRun) addTools(specs []llm.ToolSpec) ([]*agentcore.AgentTool, error) {
	added := make([]*agentcore.AgentTool, 0, len(specs))
	for _, spec := range specs {
		tool, err := r.agentTool(spec)
		if err != nil {
			return nil, err
		}
		r.tools.mu.Lock()
		r.tools.specs[spec.Name] = spec
		r.tools.tools[spec.Name] = tool
		r.tools.mu.Unlock()
		added = append(added, tool)
	}
	return added, nil
}

func (r *coreRun) agentTool(spec llm.ToolSpec) (*agentcore.AgentTool, error) {
	parameters, err := toolParametersSchema(spec.JSONSchema)
	if err != nil {
		return nil, fmt.Errorf("tool %s schema: %w", spec.Name, err)
	}
	description := ""
	if spec.Description != nil {
		description = *spec.Description
	}
	return &agentcore.AgentTool{
		Tool:          agentcore.Tool{Name: spec.Name, Description: description, Parameters: parameters},
		Label:         spec.Name,
		Execute:       r.executeTool,
		ExecutionMode: r.toolExecutionMode(spec.Name),
	}, nil
}

// 与旧 loop 的批次串行判定一致：任一工具不可并发或需要独占时整批串行。
// ask_user 会阻塞等待用户，同样串行；continue_process 自带串行，不参与判定。
func (r *coreRun) toolExecutionMode(name string) agentcore.ToolExecutionMode {
	if name == askUserToolName {
		return agentcore.ToolExecutionSequential
	}
	if isContinuationToolName(name) || r.runCtx.ToolExecutor == nil {
		return agentcore.ToolExecutionParallel
	}
	capabilities := r.runCtx.ToolExecutor.ToolCapabilities(name)
	if !capabilities.ConcurrencySafe || capabilities.RequiresExclusiveAccess {
		return agentcore.ToolExecutionSequential
	}
	return agentcore.ToolExecutionParallel
}

func toolParametersSchema(raw map[string]any) (*jsonschema.Schema, error) {
	if raw == nil {
		raw = map[string]any{"type": "object"}
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		return nil, err
	}
	var schema jsonschema.Schema
	if err := json.Unmarshal(encoded, &schema); err != nil {
		return nil, err
	}
	return &schema, nil
}

func (r *coreRun) executeTool(ctx context.Context, toolCallID string, params any, _ agentcore.AgentToolUpdateCallback) (*agentcore.AgentToolResult, error) {
	batch := r.batch
	entry := batch.entry(toolCallID)
	if entry == nil {
		return nil, fmt.Errorf("tool call %s not found in current batch", toolCallID)
	}
	if entry.resolved != nil {
		entry.executed = true
		message := toolResultMessage(*entry.resolved)
		r.codec.registerToolResult(toolCallID, message)
		// 旧 loop 中全部调用都已有 provider 结果时直接结束，不再请求模型
		return &agentcore.AgentToolResult{
			Content:   agentToolContentFromLLM(message.Content),
			IsError:   entry.resolved.Error != nil,
			Terminate: true,
		}, nil
	}

	call := entry.call
	if args, ok := params.(map[string]any); ok {
		validated := toolCallFromSchemaArguments(call.ToolCallID, call.ToolName, args)
		call.ArgumentsJSON = validated.ArgumentsJSON
		if validated.DisplayDescription != "" {
			call.DisplayDescription = validated.DisplayDescription
		}
	}
	var toolResult llm.StreamToolResult
	switch {
	case call.ToolName == askUserToolName:
		entry.askUser = true
		result, rollout, err := r.askUser(ctx, call)
		if err != nil {
			r.fail(err)
			return nil, err
		}
		toolResult, entry.rollout = result, rollout
	default:
		result, err := r.executeToolCall(ctx, batch, call)
		if err != nil {
			r.fail(err)
			return nil, err
		}
		entry.result, entry.rollout = result, true
		toolResult = toolResultFromExecution(call.ToolCallID, call.ToolName, call.DisplayDescription, result)
	}

	message := r.toolResultHistoryMessage(entry, call, &toolResult)
	entry.toolResult = toolResult
	entry.executed = true
	r.codec.registerToolResult(toolCallID, message)
	return &agentcore.AgentToolResult{
		Content: agentToolContentFromLLM(message.Content),
		IsError: toolResult.Error != nil,
	}, nil
}

func (r *coreRun) executeToolCall(ctx context.Context, batch *coreToolBatch, call llm.ToolCall) (tools.ExecutionResult, error) {
	if r.runCtx.ToolExecutor == nil {
		return tools.ExecutionResult{}, fmt.Errorf("tool executor not initialized")
	}
	if isContinuationToolName(call.ToolName) {
		r.continuationMu.Lock()
		defer r.continuationMu.Unlock()
		return r.loop.executeContinuationToolCall(ctx, *r.runCtx, call, r.emitter, r.yield, &r.continuation), nil
	}
	if batch.serial {
		if batch.hasFailed() {
			result := skippedToolResult(call)
			r.trackContinuation(call, result)
			return result, nil
		}
		result := r.loop.executeToolCall(ctx, *r.runCtx, call, r.emitter, r.yield)
		if result.Error != nil {
			batch.markFailed()
		}
		r.trackContinuation(call, result)
		return result, nil
	}
	select {
	case batch.sem <- struct{}{}:
	case <-batch.ctx.Done():
		result := cancelledSiblingToolResult(call)
		r.trackContinuation(call, result)
		return result, nil
	}
	defer func() { <-batch.sem }()
	result := r.loop.executeToolCall(batch.ctx, *r.runCtx, call, r.emitter, r.yield)
	if result.Error != nil {
		batch.cancel()
	}
	r.trackContinuation(call, result)
	return result, nil
}

func (r *coreRun) trackContinuation(call llm.ToolCall, result tools.ExecutionResult) {
	r.continuationMu.Lock()
	updateContinuationTracking(&r.continuation, call, result)
	r.continuationMu.Unlock()
}

// toolResultHistoryMessage 生成写回模型上下文的工具结果：web_search 编号、相同参数相同结果去重。
func (r *coreRun) toolResultHistoryMessage(entry *coreToolCall, call llm.ToolCall, toolResult *llm.StreamToolResult) llm.Message {
	if entry.askUser {
		return toolResultMessage(*toolResult)
	}
	r.resultMu.Lock()
	defer r.resultMu.Unlock()
	if call.ToolName == "web_search" {
		r.webSourceCount = injectWebSourceIDs(toolResult.ResultJSON, r.webSourceCount)
	}
	entry.suppress = shouldSuppressToolResultReplay(*r.runCtx, call.ToolName, toolResult.Error == nil)
	if entry.suppress {
		return toolResultMessage(*toolResult)
	}
	dedupKey, signature, ok := toolResultDedupKey(call.ToolName, call.ArgumentsJSON, *toolResult)
	if !ok {
		return toolResultMessage(*toolResult)
	}
	if previous, exists := r.seenToolResultKeys[dedupKey]; exists && previous.Signature == signature {
		return toolResultMessageDedup(*toolResult, previous.ToolCallID)
	}
	r.seenToolResultKeys[dedupKey] = toolResultDedupInfo{ToolCallID: toolResult.ToolCallID, Signature: signature}
	return toolResultMessage(*toolResult)
}

// askUser 不走 dispatcher：发出 input_requested 后阻塞等待用户输入。
// 第二个返回值表示是否写 rollout，参数非法的结果不写。
func (r *coreRun) askUser(ctx context.Context, call llm.ToolCall) (llm.StreamToolResult, bool, error) {
	requestID := call.ToolCallID
	message, schema, normErr := askuser.ValidateAndNormalize(call.ArgumentsJSON)
	if normErr != nil {
		return llm.StreamToolResult{
			ToolCallID: requestID,
			ToolName:   askUserToolName,
			Error:      &llm.GatewayError{ErrorClass: ErrorClassToolArgsInvalid, Message: normErr.Error()},
		}, false, nil
	}
	if r.runCtx.WaitForInput == nil {
		return llm.StreamToolResult{
			ToolCallID: requestID,
			ToolName:   askUserToolName,
			Error: &llm.GatewayError{
				ErrorClass: "tool.not_available",
				Message:    "ask_user requires human-in-the-loop support",
			},
		}, true, nil
	}
	if err := r.yield(r.emitter.Emit("run.input_requested", map[string]any{
		"request_id":      requestID,
		"message":         message,
		"requestedSchema": schema,
	}, nil, nil)); err != nil {
		return llm.StreamToolResult{}, false, err
	}
	text, ok, timedOut, err := r.governor.WaitForUserInput(ctx, r.emitter, r.yield, requestID, r.runCtx.WaitForInput)
	if err != nil {
		return llm.StreamToolResult{}, false, err
	}
	if !ok || text == "" {
		result := llm.StreamToolResult{
			ToolCallID: requestID,
			ToolName:   askUserToolName,
			ResultJSON: map[string]any{"user_response": "", "dismissed": true, "paused": true},
		}
		if timedOut {
			result.Error = &llm.GatewayError{
				ErrorClass: ErrorClassRunPausedWaitingUser,
				Message:    "waiting for user input timed out",
				Details: map[string]any{
					"request_id": requestID,
					"timeout_ms": r.runCtx.PausedInputTimeout.Milliseconds(),
				},
			}
		}
		return result, true, nil
	}
	if r.runCtx.PipelineRC != nil {
		r.runCtx.PipelineRC.AppendRuntimeUserMessage(text)
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(text), &parsed); err == nil {
		return llm.StreamToolResult{ToolCallID: requestID, ToolName: askUserToolName, ResultJSON: map[string]any{"user_response": parsed}}, true, nil
	}
	return llm.StreamToolResult{ToolCallID: requestID, ToolName: askUserToolName, ResultJSON: map[string]any{"user_response": text}}, true, nil
}

// emitToolCall 把 tool_execution_start 翻译为 tool.call，并记下 dispatcher 规范化后的调用。
func (r *coreRun) emitToolCall(event *agentcore.ToolExecutionStartEvent) error {
	entry := r.batch.entry(event.ToolCallID)
	if entry == nil || entry.resolved != nil {
		return nil
	}
	dispatcher := r.runCtx.ToolExecutor
	if entry.call.ToolName == askUserToolName {
		dispatcher = nil
	}
	prepared, startEvent := prepareToolCallStart(r.emitter, dispatcher, entry.call)
	r.batch.mu.Lock()
	entry.call = prepared
	r.batch.mu.Unlock()
	if err := r.yield(startEvent); err != nil {
		return err
	}
	r.governor.TouchProgress()
	return nil
}

// emitToolResult 在工具结果消息落定时（按 assistant 中的调用顺序）发出 tool.result 等事件。
func (r *coreRun) emitToolResult(message *agentcore.ToolResultMessage) error {
	// 运行超时后旧 loop 不回放本批结果，直接以超时失败结束
	if runIdleTimeoutExceeded(r.ctx) || runDeadlineExceeded(r.ctx) {
		return nil
	}
	batch := r.batch
	entry := batch.entry(message.ToolCallID)
	if entry != nil && entry.resolved != nil {
		return nil
	}
	if entry == nil || !entry.executed {
		rejected := r.codec.streamToolResult(message)
		var errorClass *string
		if rejected.Error != nil {
			errorClass = stringPtr(rejected.Error.ErrorClass)
		}
		if err := r.yield(r.emitter.Emit("tool.result", rejected.ToDataJSON(), stringPtr(rejected.ToolName), errorClass)); err != nil {
			return err
		}
		r.governor.TouchProgress()
		return nil
	}
	r.governor.Touch()
	if isContinuationBudgetError(entry.result.Error) {
		batch.mu.Lock()
		batch.continuationRejected = true
		batch.mu.Unlock()
	}
	if !entry.askUser && !entry.result.Streamed {
		for _, ev := range entry.result.Events {
			if ev.Type == "tool.call" {
				continue
			}
			if err := r.yield(ev); err != nil {
				return err
			}
		}
	}
	toolResult := entry.toolResult
	if entry.rollout {
		r.recordToolResultRollout(toolResult)
	}
	if !entry.suppress {
		var errorClass *string
		if toolResult.Error != nil {
			errorClass = stringPtr(toolResult.Error.ErrorClass)
		}
		if err := r.yield(r.emitter.Emit("tool.result", toolResult.ToDataJSON(), stringPtr(toolResult.ToolName), errorClass)); err != nil {
			return err
		}
	}
	r.governor.TouchProgress()
	if !entry.askUser && r.runCtx.PipelineRC != nil && r.runCtx.PipelineRC.HookRuntime != nil && r.runCtx.PipelineRC.HookRegistry != nil {
		r.runCtx.PipelineRC.HookRuntime.AfterToolCall(r.ctx, r.runCtx.PipelineRC, entry.call, entry.result)
	}
	return nil
}

func (r *coreRun) recordToolResultRollout(toolResult llm.StreamToolResult) {
	if r.runCtx.RolloutRecorder == nil {
		return
	}
	var outputJSON json.RawMessage
	if toolResult.ResultJSON != nil {
		var err error
		outputJSON, err = json.Marshal(toolResult.ResultJSON)
		if err != nil {
			slog.WarnContext(r.ctx, "rollout: failed to marshal tool result", "tool_call_id", toolResult.ToolCallID, "err", err)
		}
	}
	errMsg := ""
	if toolResult.Error != nil {
		errMsg = toolResult.Error.Message
	}
	appendRollout(r.ctx, r.runCtx.RolloutRecorder, MakeToolResult(toolResult.ToolCallID, outputJSON, errMsg))
}
