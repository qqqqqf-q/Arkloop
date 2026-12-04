package agentcore

// Agent loop that works with AgentMessage throughout.
// Transforms to Message[] only at the LLM call boundary.

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

// port: agent-loop.ts AgentEventSink
type AgentEventSink func(event AgentEvent) error

// port: agent-loop.ts agentLoop
// Start an agent loop with a new prompt message.
// The prompt is added to the context and events are emitted for it.
func AgentLoop(
	ctx context.Context,
	prompts []AgentMessage,
	agentContext *AgentContext,
	config *AgentLoopConfig,
	streamFn StreamFn,
) *AgentEventStream {
	stream := createAgentStream()

	go func() {
		messages, err := RunAgentLoop(
			ctx,
			prompts,
			agentContext,
			config,
			func(event AgentEvent) error {
				stream.push(event)
				return nil
			},
			streamFn,
		)
		if err != nil {
			stream.fail(err)
			return
		}
		stream.end(messages)
	}()

	return stream
}

// port: agent-loop.ts agentLoopContinue
// Continue an agent loop from the current context without adding a new message.
// Used for retries - context already has user message or tool results.
//
// **Important:** The last message in context must convert to a `user` or `toolResult` message
// via ConvertToLlm. If it doesn't, the LLM provider will reject the request.
// This cannot be validated here since ConvertToLlm is only called once per turn.
func AgentLoopContinue(
	ctx context.Context,
	agentContext *AgentContext,
	config *AgentLoopConfig,
	streamFn StreamFn,
) (*AgentEventStream, error) {
	if len(agentContext.Messages) == 0 {
		return nil, errors.New("Cannot continue: no messages in context")
	}

	if agentContext.Messages[len(agentContext.Messages)-1].Role() == "assistant" {
		return nil, errors.New("Cannot continue from message role: assistant")
	}

	stream := createAgentStream()

	go func() {
		messages, err := RunAgentLoopContinue(
			ctx,
			agentContext,
			config,
			func(event AgentEvent) error {
				stream.push(event)
				return nil
			},
			streamFn,
		)
		if err != nil {
			stream.fail(err)
			return
		}
		stream.end(messages)
	}()

	return stream, nil
}

// port: agent-loop.ts runAgentLoop
func RunAgentLoop(
	ctx context.Context,
	prompts []AgentMessage,
	agentContext *AgentContext,
	config *AgentLoopConfig,
	emit AgentEventSink,
	streamFn StreamFn,
) ([]AgentMessage, error) {
	initialMessages := declareToolChanges(agentContext, prompts)
	newMessages := concatMessages(nil, initialMessages)
	currentContext := *agentContext
	currentContext.Messages = concatMessages(agentContext.Messages, initialMessages)

	if err := emit(&AgentStartEvent{}); err != nil {
		return nil, err
	}
	if err := emit(&TurnStartEvent{}); err != nil {
		return nil, err
	}
	for _, message := range initialMessages {
		if err := emit(&MessageStartEvent{Message: message}); err != nil {
			return nil, err
		}
		if err := emit(&MessageEndEvent{Message: message}); err != nil {
			return nil, err
		}
	}

	if streamFn == nil {
		defaultFn, err := getDefaultStreamFn()
		if err != nil {
			return nil, err
		}
		streamFn = defaultFn
	}
	if err := runLoop(ctx, &currentContext, &newMessages, config, emit, streamFn); err != nil {
		return nil, err
	}
	return newMessages, nil
}

// port: agent-loop.ts runAgentLoopContinue
func RunAgentLoopContinue(
	ctx context.Context,
	agentContext *AgentContext,
	config *AgentLoopConfig,
	emit AgentEventSink,
	streamFn StreamFn,
) ([]AgentMessage, error) {
	if len(agentContext.Messages) == 0 {
		return nil, errors.New("Cannot continue: no messages in context")
	}

	if agentContext.Messages[len(agentContext.Messages)-1].Role() == "assistant" {
		return nil, errors.New("Cannot continue from message role: assistant")
	}

	newMessages := []AgentMessage{}
	// 源码 `{ ...context }` 浅拷贝后与调用方共享 messages 数组，push 对调用方可见；
	// Go 切片 append 不共享长度，因此直接沿用调用方的 *AgentContext 保持该可见性。
	currentContext := agentContext

	if err := emit(&AgentStartEvent{}); err != nil {
		return nil, err
	}
	if err := emit(&TurnStartEvent{}); err != nil {
		return nil, err
	}

	if streamFn == nil {
		defaultFn, err := getDefaultStreamFn()
		if err != nil {
			return nil, err
		}
		streamFn = defaultFn
	}
	if err := runLoop(ctx, currentContext, &newMessages, config, emit, streamFn); err != nil {
		return nil, err
	}
	return newMessages, nil
}

// port: agent-loop.ts createAgentStream
func createAgentStream() *AgentEventStream {
	return newAgentEventStream()
}

// port: agent-loop.ts runLoop
// Main loop logic shared by agentLoop and agentLoopContinue.
func runLoop(
	ctx context.Context,
	initialContext *AgentContext,
	newMessages *[]AgentMessage,
	initialConfig *AgentLoopConfig,
	emit AgentEventSink,
	streamFunction StreamFn,
) error {
	currentContext := initialContext
	config := initialConfig
	var lastCompletedTurn *PrepareNextTurnContext
	explicitContinuation := false
	// Check for steering messages at start (user may have typed while waiting)
	pendingMessages, err := callMessageSource(config.GetSteeringMessages)
	if err != nil {
		return err
	}

	// Outer loop: continues when queued follow-up messages arrive after agent would stop
	for {
		hasMoreToolCalls := true

		// Inner loop: process tool calls and steering messages
		for hasMoreToolCalls || len(pendingMessages) > 0 {
			preparedMessages := []AgentMessage{}
			if lastCompletedTurn != nil {
				var nextTurnSnapshot *AgentLoopTurnUpdate
				if config.PrepareNextTurn != nil {
					nextTurnSnapshot, err = config.PrepareNextTurn(lastCompletedTurn)
					if err != nil {
						return err
					}
				}
				if nextTurnSnapshot != nil {
					if nextTurnSnapshot.Context != nil {
						currentContext = nextTurnSnapshot.Context
					}
					if nextTurnSnapshot.Messages != nil {
						preparedMessages = nextTurnSnapshot.Messages
					}
					nextConfig := *config
					if nextTurnSnapshot.Model != nil {
						nextConfig.Model = nextTurnSnapshot.Model
					}
					if nextTurnSnapshot.ThinkingLevel == "" {
						nextConfig.Reasoning = config.Reasoning
					} else if nextTurnSnapshot.ThinkingLevel == ThinkingOff {
						nextConfig.Reasoning = ""
					} else {
						nextConfig.Reasoning = nextTurnSnapshot.ThinkingLevel
					}
					config = &nextConfig
				}
				// Preparation can be long-running (for example, compaction). Pick up steering
				// queued while it ran. Only poll again if the earlier poll returned nothing;
				// otherwise one-at-a-time mode would deliver two messages in this turn.
				if len(pendingMessages) == 0 {
					pendingMessages, err = callMessageSource(config.GetSteeringMessages)
					if err != nil {
						return err
					}
				}
				if err := emit(&TurnStartEvent{}); err != nil {
					return err
				}
			}

			// Process prepared and queued messages before the next assistant response.
			for _, message := range declareToolChanges(currentContext, concatMessages(preparedMessages, pendingMessages)) {
				if err := emit(&MessageStartEvent{Message: message}); err != nil {
					return err
				}
				if err := emit(&MessageEndEvent{Message: message}); err != nil {
					return err
				}
				currentContext.Messages = append(currentContext.Messages, message)
				*newMessages = append(*newMessages, message)
			}
			pendingMessages = []AgentMessage{}

			var requestUpdate *AgentRequestUpdate
			if config.PrepareRequest != nil {
				thinkingLevel := config.Reasoning
				if thinkingLevel == "" {
					thinkingLevel = ThinkingOff
				}
				requestUpdate, err = config.PrepareRequest(ctx, &PrepareRequestContext{
					Context:       currentContext,
					Model:         config.Model,
					ThinkingLevel: thinkingLevel,
				})
				if err != nil {
					return err
				}
			}
			if requestUpdate != nil {
				if requestUpdate.Context != nil {
					currentContext = requestUpdate.Context
				}
				nextConfig := *config
				if requestUpdate.Model != nil {
					nextConfig.Model = requestUpdate.Model
				}
				if requestUpdate.ThinkingLevel == "" {
					nextConfig.Reasoning = config.Reasoning
				} else if requestUpdate.ThinkingLevel == ThinkingOff {
					nextConfig.Reasoning = ""
				} else {
					nextConfig.Reasoning = requestUpdate.ThinkingLevel
				}
				config = &nextConfig
			}

			// Stream assistant response
			message, err := streamAssistantResponse(ctx, currentContext, config, emit, streamFunction)
			if err != nil {
				return err
			}
			*newMessages = append(*newMessages, message)

			if message.StopReason == StopReasonError || message.StopReason == StopReasonAborted {
				lastCompletedTurn = &PrepareNextTurnContext{
					Message:     message,
					ToolResults: []*ToolResultMessage{},
					Context:     currentContext,
					NewMessages: *newMessages,
				}
				if config.FinishTurn != nil {
					if _, err := config.FinishTurn(ctx, lastCompletedTurn); err != nil {
						return err
					}
				}
				if err := emit(&TurnEndEvent{Message: message, ToolResults: []*ToolResultMessage{}}); err != nil {
					return err
				}
				return emit(&AgentEndEvent{Messages: *newMessages})
			}

			// Check for tool calls
			toolCalls := filterToolCalls(message)

			toolResults := []*ToolResultMessage{}
			hasMoreToolCalls = false
			if len(toolCalls) > 0 {
				// A "length" stop means the output was cut off by the token limit, so
				// every tool call in the message may carry truncated arguments. Fail
				// them all instead of executing potentially borked calls.
				var executedToolBatch *executedToolCallBatch
				if message.StopReason == StopReasonLength {
					executedToolBatch, err = failToolCallsFromTruncatedMessage(toolCalls, emit)
				} else {
					executedToolBatch, err = executeToolCalls(ctx, currentContext, message, config, emit)
				}
				if err != nil {
					return err
				}
				toolResults = append(toolResults, executedToolBatch.messages...)
				hasMoreToolCalls = !executedToolBatch.terminate

				for _, result := range toolResults {
					currentContext.Messages = append(currentContext.Messages, result)
					*newMessages = append(*newMessages, result)
				}
			}

			lastCompletedTurn = &PrepareNextTurnContext{
				Message:     message,
				ToolResults: toolResults,
				Context:     currentContext,
				NewMessages: *newMessages,
			}
			var decision *AgentTurnDecision
			if config.FinishTurn != nil {
				decision, err = config.FinishTurn(ctx, lastCompletedTurn)
				if err != nil {
					return err
				}
			}
			if err := emit(&TurnEndEvent{Message: message, ToolResults: toolResults}); err != nil {
				return err
			}

			if decision != nil && decision.Action == AgentTurnEnd {
				return emit(&AgentEndEvent{Messages: *newMessages})
			}

			explicitContinuation = decision != nil && decision.Action == AgentTurnContinue
			pendingMessages, err = callMessageSource(config.GetSteeringMessages)
			if err != nil {
				return err
			}
			if hasMoreToolCalls || len(pendingMessages) > 0 {
				explicitContinuation = false
			}
		}

		// Agent would stop here. Check for follow-up messages.
		followUpMessages, err := callMessageSource(config.GetFollowUpMessages)
		if err != nil {
			return err
		}
		if len(followUpMessages) > 0 {
			// Set as pending so inner loop processes them
			explicitContinuation = false
			pendingMessages = followUpMessages
			continue
		}

		// No natural request was selected, so fulfill the continuation decision with one context-only turn.
		if explicitContinuation {
			explicitContinuation = false
			continue
		}

		// No more messages, exit
		break
	}

	return emit(&AgentEndEvent{Messages: *newMessages})
}

// port: agent-loop.ts declareToolChanges
// Declare tool loadout changes to the model.
//
// `context.tools` is what the runtime can execute; the transcript's system messages declare
// what the model may call. Before each request the difference becomes `toolsAdded` and
// `toolsRemoved` on a system message. When a pending system message exists, its tool fields
// are treated as intent and replaced with the delta between the committed transcript and
// the executable set, so replay always yields exactly `context.tools`. Otherwise a new
// system message is inserted before the first non-system pending message.
func declareToolChanges(agentContext *AgentContext, pendingMessages []AgentMessage) []AgentMessage {
	systemIndex := -1
	for i := len(pendingMessages) - 1; i >= 0; i-- {
		if pendingMessages[i].Role() == "system" {
			systemIndex = i
			break
		}
	}
	var pending *SystemMessage
	if systemIndex >= 0 {
		pending, _ = pendingMessages[systemIndex].(*SystemMessage)
	}
	baseline := pendingMessages
	if pending != nil {
		baseline = make([]AgentMessage, len(pendingMessages))
		for index, message := range pendingMessages {
			if index == systemIndex {
				baseline[index] = withToolChanges(pending, noChanges)
			} else {
				baseline[index] = message
			}
		}
	}
	executableTools := make([]*Tool, 0, len(agentContext.Tools))
	for _, tool := range agentContext.Tools {
		executableTools = append(executableTools, ToToolDeclaration(&tool.Tool))
	}
	changes := GetToolStateChanges(
		GetCurrentTools(concatMessages(agentContext.Messages, baseline)),
		executableTools,
	)
	unchanged := len(changes.ToolsAdded) == 0 && len(changes.ToolsRemoved) == 0

	if pending != nil {
		// Keep the caller's message object when it already declares no tool changes.
		if unchanged && len(pending.ToolsAdded) == 0 && len(pending.ToolsRemoved) == 0 {
			return pendingMessages
		}
		rewritten := make([]AgentMessage, len(baseline))
		for index, message := range baseline {
			if index == systemIndex {
				rewritten[index] = withToolChanges(pending, changes)
			} else {
				rewritten[index] = message
			}
		}
		return rewritten
	}
	if unchanged {
		return pendingMessages
	}
	update := withToolChanges(&SystemMessage{Content: TextString(""), Timestamp: time.Now().UnixMilli()}, changes)
	insertIndex := -1
	for index, message := range pendingMessages {
		if message.Role() != "system" {
			insertIndex = index
			break
		}
	}
	index := insertIndex
	if insertIndex == -1 {
		index = len(pendingMessages)
	}
	declared := make([]AgentMessage, 0, len(pendingMessages)+1)
	declared = append(declared, pendingMessages[:index]...)
	declared = append(declared, update)
	return append(declared, pendingMessages[index:]...)
}

// port: agent-loop.ts NO_CHANGES
var noChanges = ToolStateChanges{ToolsAdded: []*Tool{}, ToolsRemoved: []ToolReference{}}

// port: agent-loop.ts withToolChanges
// Copy a system message with its tool fields replaced by `changes`; empty lists omit the field.
func withToolChanges(message *SystemMessage, changes ToolStateChanges) *SystemMessage {
	rest := *message
	rest.ToolsAdded = nil
	rest.ToolsRemoved = nil
	if len(changes.ToolsAdded) > 0 {
		rest.ToolsAdded = changes.ToolsAdded
	}
	if len(changes.ToolsRemoved) > 0 {
		rest.ToolsRemoved = changes.ToolsRemoved
	}
	return &rest
}

// port: agent-loop.ts streamAssistantResponse
// Stream an assistant response from the LLM.
// This is where AgentMessage[] gets transformed to Message[] for the LLM.
func streamAssistantResponse(
	ctx context.Context,
	agentContext *AgentContext,
	config *AgentLoopConfig,
	emit AgentEventSink,
	streamFunction StreamFn,
) (*AssistantMessage, error) {
	// Apply context transform if configured (AgentMessage[] → AgentMessage[])
	messages := agentContext.Messages
	if config.TransformContext != nil {
		transformed, err := config.TransformContext(ctx, messages)
		if err != nil {
			return nil, err
		}
		messages = transformed
	}

	// Convert to LLM-compatible messages (AgentMessage[] → Message[])
	llmMessages, err := config.ConvertToLlm(messages)
	if err != nil {
		return nil, err
	}

	llmContext := NormalizeContext(Context{Messages: llmMessages})

	// Resolve API key (important for expiring tokens)
	resolvedAPIKey := ""
	if config.GetAPIKey != nil {
		resolvedAPIKey, err = config.GetAPIKey(config.Model.Provider)
		if err != nil {
			return nil, err
		}
	}
	if resolvedAPIKey == "" {
		resolvedAPIKey = config.APIKey
	}

	options := config.SimpleStreamOptions
	options.APIKey = resolvedAPIKey
	// Record the requested level, whichever stream function answered.
	requestedLevel := config.Reasoning
	if requestedLevel == "" {
		requestedLevel = ThinkingOff
	}
	result := func(resolved *AssistantMessage) *AssistantMessage {
		resolved.ThinkingLevel = requestedLevel
		return resolved
	}

	var partialMessage *AssistantMessage
	addedPartial := false
	// 回调形式下，源码 for await 循环体中的 return / throw 由下面两个变量记录，之后的事件被忽略。
	var returnedMessage *AssistantMessage
	var emitErr error

	returned, streamErr := streamFunction(ctx, config.Model, &llmContext, &options, func(event AssistantMessageEvent) {
		if returnedMessage != nil || emitErr != nil {
			return
		}
		switch typed := event.(type) {
		case *AssistantStartEvent:
			partialMessage = typed.Partial
			agentContext.Messages = append(agentContext.Messages, partialMessage)
			addedPartial = true
			emitErr = emit(&MessageStartEvent{Message: copyAssistantMessage(partialMessage)})

		case *AssistantTextStartEvent,
			*AssistantTextDeltaEvent,
			*AssistantTextEndEvent,
			*AssistantThinkingStartEvent,
			*AssistantThinkingDeltaEvent,
			*AssistantThinkingEndEvent,
			*AssistantToolCallStartEvent,
			*AssistantToolCallDeltaEvent,
			*AssistantToolCallEndEvent:
			if partialMessage != nil {
				partialMessage = assistantEventPartial(event)
				agentContext.Messages[len(agentContext.Messages)-1] = partialMessage
				emitErr = emit(&MessageUpdateEvent{
					AssistantMessageEvent: event,
					Message:               copyAssistantMessage(partialMessage),
				})
			}

		case *AssistantDoneEvent, *AssistantErrorEvent:
			var finalMessage *AssistantMessage
			if done, ok := typed.(*AssistantDoneEvent); ok {
				finalMessage = result(done.Message)
			} else {
				finalMessage = result(typed.(*AssistantErrorEvent).Error)
			}
			if addedPartial {
				agentContext.Messages[len(agentContext.Messages)-1] = finalMessage
			} else {
				agentContext.Messages = append(agentContext.Messages, finalMessage)
			}
			if !addedPartial {
				if emitErr = emit(&MessageStartEvent{Message: copyAssistantMessage(finalMessage)}); emitErr != nil {
					return
				}
			}
			if emitErr = emit(&MessageEndEvent{Message: finalMessage}); emitErr != nil {
				return
			}
			returnedMessage = finalMessage
		}
	})
	if streamErr != nil {
		return nil, streamErr
	}
	if emitErr != nil {
		return nil, emitErr
	}
	if returnedMessage != nil {
		return returnedMessage, nil
	}

	if returned == nil {
		return nil, errors.New("stream function ended without a final assistant message")
	}
	finalMessage := result(returned)
	if addedPartial {
		agentContext.Messages[len(agentContext.Messages)-1] = finalMessage
	} else {
		agentContext.Messages = append(agentContext.Messages, finalMessage)
		if err := emit(&MessageStartEvent{Message: copyAssistantMessage(finalMessage)}); err != nil {
			return nil, err
		}
	}
	if err := emit(&MessageEndEvent{Message: finalMessage}); err != nil {
		return nil, err
	}
	return finalMessage, nil
}

// port: agent-loop.ts failToolCallsFromTruncatedMessage
// Fail all tool calls from an assistant message that was truncated by the
// output token limit. Streamed tool-call arguments are finalized with a
// best-effort JSON salvage parser, so a truncated message can yield tool calls
// whose arguments parse and validate but are silently incomplete. None of them
// are safe to execute; report each as an error so the model can re-issue them.
func failToolCallsFromTruncatedMessage(toolCalls []*AgentToolCall, emit AgentEventSink) (*executedToolCallBatch, error) {
	messages := []*ToolResultMessage{}
	for _, toolCall := range toolCalls {
		if err := emit(&ToolExecutionStartEvent{
			ToolCallID: toolCall.ID,
			ToolName:   toolCall.Name,
			Args:       toolCall.Arguments,
		}); err != nil {
			return nil, err
		}
		finalized := &finalizedToolCallOutcome{
			ToolCall: toolCall,
			Result: createErrorToolResult(fmt.Sprintf(
				"Tool call \"%s\" was not executed: the response hit the output token limit, so its arguments may be truncated. Re-issue the tool call with complete arguments.",
				toolCall.Name,
			)),
			IsError: true,
		}
		if err := emitToolExecutionEnd(finalized, emit); err != nil {
			return nil, err
		}
		toolResultMessage := createToolResultMessage(finalized)
		if err := emitToolResultMessage(toolResultMessage, emit); err != nil {
			return nil, err
		}
		messages = append(messages, toolResultMessage)
	}
	return &executedToolCallBatch{messages: messages, terminate: false}, nil
}

// port: agent-loop.ts executeToolCalls
// Execute tool calls from an assistant message.
func executeToolCalls(
	ctx context.Context,
	currentContext *AgentContext,
	assistantMessage *AssistantMessage,
	config *AgentLoopConfig,
	emit AgentEventSink,
) (*executedToolCallBatch, error) {
	toolCalls := filterToolCalls(assistantMessage)
	hasSequentialToolCall := false
	for _, toolCall := range toolCalls {
		for _, tool := range currentContext.Tools {
			if tool.Name == toolCall.Name {
				if tool.ExecutionMode == ToolExecutionSequential {
					hasSequentialToolCall = true
				}
				break
			}
		}
		if hasSequentialToolCall {
			break
		}
	}
	if config.ToolExecution == ToolExecutionSequential || hasSequentialToolCall {
		return executeToolCallsSequential(ctx, currentContext, assistantMessage, toolCalls, config, emit)
	}
	return executeToolCallsParallel(ctx, currentContext, assistantMessage, toolCalls, config, emit)
}

// port: agent-loop.ts ExecutedToolCallBatch
type executedToolCallBatch struct {
	messages  []*ToolResultMessage
	terminate bool
}

// port: agent-loop.ts executeToolCallsSequential
func executeToolCallsSequential(
	ctx context.Context,
	currentContext *AgentContext,
	assistantMessage *AssistantMessage,
	toolCalls []*AgentToolCall,
	config *AgentLoopConfig,
	emit AgentEventSink,
) (*executedToolCallBatch, error) {
	finalizedCalls := []*finalizedToolCallOutcome{}
	messages := []*ToolResultMessage{}

	for _, toolCall := range toolCalls {
		if err := emit(&ToolExecutionStartEvent{
			ToolCallID: toolCall.ID,
			ToolName:   toolCall.Name,
			Args:       toolCall.Arguments,
		}); err != nil {
			return nil, err
		}

		preparation := prepareToolCall(ctx, currentContext, assistantMessage, toolCall, config.ToolCallHooks, currentContext.Tools)
		var finalized *finalizedToolCallOutcome
		if immediate, ok := preparation.(*immediateToolCallOutcome); ok {
			finalized = &finalizedToolCallOutcome{
				ToolCall: toolCall,
				Result:   immediate.result,
				IsError:  immediate.isError,
			}
		} else {
			prepared := preparation.(*preparedToolCall)
			executed, err := executePreparedToolCall(ctx, prepared, emitToolExecutionUpdate(toolCall, emit))
			if err != nil {
				return nil, err
			}
			finalized = finalizeExecutedToolCall(
				ctx,
				currentContext,
				assistantMessage,
				prepared,
				executed,
				config.ToolCallHooks,
			)
		}

		if err := emitToolExecutionEnd(finalized, emit); err != nil {
			return nil, err
		}
		toolResultMessage := createToolResultMessage(finalized)
		if err := emitToolResultMessage(toolResultMessage, emit); err != nil {
			return nil, err
		}
		finalizedCalls = append(finalizedCalls, finalized)
		messages = append(messages, toolResultMessage)

		if ctx.Err() != nil {
			break
		}
	}

	return &executedToolCallBatch{
		messages:  messages,
		terminate: shouldTerminateToolBatch(finalizedCalls),
	}, nil
}

// port: agent-loop.ts executeToolCallsParallel
func executeToolCallsParallel(
	ctx context.Context,
	currentContext *AgentContext,
	assistantMessage *AssistantMessage,
	toolCalls []*AgentToolCall,
	config *AgentLoopConfig,
	emit AgentEventSink,
) (*executedToolCallBatch, error) {
	finalizedCalls := []finalizedToolCallEntry{}
	// JS 单线程下并发工具的 emit 不会同时执行；goroutine 并发时由该锁串行化。
	var emitMu sync.Mutex
	serializedEmit := func(event AgentEvent) error {
		emitMu.Lock()
		defer emitMu.Unlock()
		return emit(event)
	}

	for _, toolCall := range toolCalls {
		if err := emit(&ToolExecutionStartEvent{
			ToolCallID: toolCall.ID,
			ToolName:   toolCall.Name,
			Args:       toolCall.Arguments,
		}); err != nil {
			return nil, err
		}

		preparation := prepareToolCall(ctx, currentContext, assistantMessage, toolCall, config.ToolCallHooks, currentContext.Tools)
		if immediate, ok := preparation.(*immediateToolCallOutcome); ok {
			finalized := &finalizedToolCallOutcome{
				ToolCall: toolCall,
				Result:   immediate.result,
				IsError:  immediate.isError,
			}
			if err := emitToolExecutionEnd(finalized, emit); err != nil {
				return nil, err
			}
			finalizedCalls = append(finalizedCalls, finalizedToolCallEntry{outcome: finalized})
			if ctx.Err() != nil {
				break
			}
			continue
		}

		prepared := preparation.(*preparedToolCall)
		finalizedCalls = append(finalizedCalls, finalizedToolCallEntry{run: func() (*finalizedToolCallOutcome, error) {
			if ctx.Err() != nil {
				finalized := &finalizedToolCallOutcome{
					ToolCall: toolCall,
					Result:   createErrorToolResult("Operation aborted"),
					IsError:  true,
				}
				if err := emitToolExecutionEnd(finalized, serializedEmit); err != nil {
					return nil, err
				}
				return finalized, nil
			}
			executed, err := executePreparedToolCall(ctx, prepared, emitToolExecutionUpdate(toolCall, serializedEmit))
			if err != nil {
				return nil, err
			}
			finalized := finalizeExecutedToolCall(
				ctx,
				currentContext,
				assistantMessage,
				prepared,
				executed,
				config.ToolCallHooks,
			)
			if err := emitToolExecutionEnd(finalized, serializedEmit); err != nil {
				return nil, err
			}
			return finalized, nil
		}})
		if ctx.Err() != nil {
			break
		}
	}

	// Promise.all：并发运行全部条目，结果按源码顺序收集；取最先失败的错误。
	orderedFinalizedCalls := make([]*finalizedToolCallOutcome, len(finalizedCalls))
	var waitGroup sync.WaitGroup
	var errMu sync.Mutex
	var firstErr error
	for index, entry := range finalizedCalls {
		if entry.run == nil {
			orderedFinalizedCalls[index] = entry.outcome
			continue
		}
		waitGroup.Add(1)
		go func() {
			defer waitGroup.Done()
			finalized, err := entry.run()
			if err != nil {
				errMu.Lock()
				if firstErr == nil {
					firstErr = err
				}
				errMu.Unlock()
				return
			}
			orderedFinalizedCalls[index] = finalized
		}()
	}
	waitGroup.Wait()
	if firstErr != nil {
		return nil, firstErr
	}
	messages := []*ToolResultMessage{}
	for _, finalized := range orderedFinalizedCalls {
		toolResultMessage := createToolResultMessage(finalized)
		if err := emitToolResultMessage(toolResultMessage, emit); err != nil {
			return nil, err
		}
		messages = append(messages, toolResultMessage)
	}

	return &executedToolCallBatch{
		messages:  messages,
		terminate: shouldTerminateToolBatch(orderedFinalizedCalls),
	}, nil
}

// toolCallPreparation 对应 `PreparedToolCall | ImmediateToolCallOutcome`。
type toolCallPreparation interface {
	preparationKind() string
}

// port: agent-loop.ts PreparedToolCall
type preparedToolCall struct {
	toolCall *AgentToolCall
	tool     *AgentTool
	args     any
}

// port: agent-loop.ts ImmediateToolCallOutcome
type immediateToolCallOutcome struct {
	result  *AgentToolResult
	isError bool
}

func (*preparedToolCall) preparationKind() string         { return "prepared" }
func (*immediateToolCallOutcome) preparationKind() string { return "immediate" }

// port: agent-loop.ts ExecutedToolCallOutcome
type executedToolCallOutcome struct {
	result     *AgentToolResult
	isError    bool
	durationMs int64
}

// port: agent-loop.ts FinalizedToolCallOutcome
type finalizedToolCallOutcome = AgentToolCallOutcome

// port: agent-loop.ts ToolUpdateSink
type toolUpdateSink func(partialResult *AgentToolResult) error

// port: agent-loop.ts FinalizedToolCallEntry
// `FinalizedToolCallOutcome | (() => Promise<FinalizedToolCallOutcome>)`：run 为 nil 时取 outcome。
type finalizedToolCallEntry struct {
	outcome *finalizedToolCallOutcome
	run     func() (*finalizedToolCallOutcome, error)
}

// port: agent-loop.ts shouldTerminateToolBatch
func shouldTerminateToolBatch(finalizedCalls []*finalizedToolCallOutcome) bool {
	if len(finalizedCalls) == 0 {
		return false
	}
	for _, finalized := range finalizedCalls {
		if !finalized.Result.Terminate {
			return false
		}
	}
	return true
}

// port: agent-loop.ts prepareToolCallArguments
func prepareToolCallArguments(tool *AgentTool, toolCall *AgentToolCall) (*AgentToolCall, error) {
	if tool.PrepareArguments == nil {
		return toolCall, nil
	}
	preparedArguments, err := tool.PrepareArguments(toolCall.Arguments)
	if err != nil {
		return nil, err
	}
	if sameArguments(preparedArguments, toolCall.Arguments) {
		return toolCall, nil
	}
	prepared := *toolCall
	prepared.Arguments = preparedArguments
	return &prepared, nil
}

// port: agent-loop.ts prepareToolCall
// tools 对应源码默认参数 `tools = currentContext.tools ?? []`：传 nil 时取 currentContext.Tools。
func prepareToolCall(
	ctx context.Context,
	currentContext *AgentContext,
	assistantMessage *AssistantMessage,
	toolCall *AgentToolCall,
	config ToolCallHooks,
	tools []*AgentTool,
) toolCallPreparation {
	if tools == nil {
		tools = currentContext.Tools
	}
	var tool *AgentTool
	for _, candidate := range tools {
		if candidate.Name == toolCall.Name {
			tool = candidate
			break
		}
	}
	if tool == nil {
		return &immediateToolCallOutcome{
			result:  createErrorToolResult(fmt.Sprintf("Tool %s not found", toolCall.Name)),
			isError: true,
		}
	}

	// try { ... } catch (error) 的 catch 分支。
	catch := func(err error) toolCallPreparation {
		return &immediateToolCallOutcome{
			result:  createErrorToolResult(err.Error()),
			isError: true,
		}
	}

	preparedCall, err := prepareToolCallArguments(tool, toolCall)
	if err != nil {
		return catch(err)
	}
	validatedArgs, err := ValidateToolArguments(&tool.Tool, preparedCall)
	if err != nil {
		return catch(err)
	}
	if config.BeforeToolCall != nil {
		beforeResult, err := config.BeforeToolCall(ctx, &BeforeToolCallContext{
			AssistantMessage: assistantMessage,
			ToolCall:         toolCall,
			Args:             validatedArgs,
			Context:          currentContext,
		})
		if err != nil {
			return catch(err)
		}
		if ctx.Err() != nil {
			return &immediateToolCallOutcome{
				result:  createErrorToolResult("Operation aborted"),
				isError: true,
			}
		}
		if beforeResult != nil && beforeResult.Block {
			reason := beforeResult.Reason
			if reason == "" {
				reason = "Tool execution was blocked"
			}
			result := createErrorToolResult(reason)
			if beforeResult.Terminate {
				result.Terminate = true
			}
			return &immediateToolCallOutcome{
				result:  result,
				isError: true,
			}
		}
	}
	if ctx.Err() != nil {
		return &immediateToolCallOutcome{
			result:  createErrorToolResult("Operation aborted"),
			isError: true,
		}
	}
	return &preparedToolCall{
		toolCall: toolCall,
		tool:     tool,
		args:     validatedArgs,
	}
}

// port: agent-loop.ts emitToolExecutionUpdate
func emitToolExecutionUpdate(toolCall *AgentToolCall, emit AgentEventSink) toolUpdateSink {
	return func(partialResult *AgentToolResult) error {
		return emit(&ToolExecutionUpdateEvent{
			ToolCallID:    toolCall.ID,
			ToolName:      toolCall.Name,
			Args:          toolCall.Arguments,
			PartialResult: partialResult,
		})
	}
}

// port: agent-loop.ts RunToolCallOptions
// Options for RunToolCall. 源码的 signal 由 RunToolCall 的 ctx 参数承担。
type RunToolCallOptions struct {
	ToolCallHooks
	// Tools the call resolves against.
	Tools []*AgentTool
	// Passed to the hooks as the message that issued the call.
	AssistantMessage *AssistantMessage
	// Passed to the hooks as the current agent context.
	Context  *AgentContext
	OnUpdate func(partialResult *AgentToolResult) error
}

// port: agent-loop.ts runToolCall
// Run one tool call through the same steps as a model-issued call: argument preparation, schema
// validation, BeforeToolCall, execution, and AfterToolCall. Emits no events and adds no
// messages. Tools that call other tools use this so the hooks (for example permission checks)
// apply to those calls too.
//
// Never returns an error for tool failures: unknown tools, validation errors, blocked calls, and returned
// errors come back as IsError: true.
func RunToolCall(ctx context.Context, toolCall *AgentToolCall, options *RunToolCallOptions) (*AgentToolCallOutcome, error) {
	assistantMessage, agentContext := options.AssistantMessage, options.Context
	preparation := prepareToolCall(ctx, agentContext, assistantMessage, toolCall, options.ToolCallHooks, options.Tools)
	if immediate, ok := preparation.(*immediateToolCallOutcome); ok {
		return &AgentToolCallOutcome{ToolCall: toolCall, Result: immediate.result, IsError: immediate.isError}, nil
	}
	prepared := preparation.(*preparedToolCall)
	onUpdate := toolUpdateSink(options.OnUpdate)
	if onUpdate == nil {
		onUpdate = func(*AgentToolResult) error { return nil }
	}
	executed, err := executePreparedToolCall(ctx, prepared, onUpdate)
	if err != nil {
		return nil, err
	}
	return finalizeExecutedToolCall(ctx, agentContext, assistantMessage, prepared, executed, options.ToolCallHooks), nil
}

// port: agent-loop.ts executePreparedToolCall
// 返回 error 对应源码中更新事件的 Promise.all reject 后从本函数抛出。
func executePreparedToolCall(
	ctx context.Context,
	prepared *preparedToolCall,
	onUpdate toolUpdateSink,
) (*executedToolCallOutcome, error) {
	// updateMu 同时承担 acceptingUpdates 的可见性与 `await Promise.all(updateEvents)`：
	// 更新回调持锁执行，关闭 acceptingUpdates 时拿到锁即表示在途更新都已完成。
	var updateMu sync.Mutex
	var updateErr error
	acceptingUpdates := true
	stopAcceptingUpdates := func() {
		updateMu.Lock()
		acceptingUpdates = false
		updateMu.Unlock()
	}
	startedAt := time.Now()
	elapsed := func() int64 { return roundMilliseconds(time.Since(startedAt)) }
	// finally
	defer stopAcceptingUpdates()

	result, err := prepared.tool.Execute(
		ctx,
		prepared.toolCall.ID,
		prepared.args,
		func(partialResult *AgentToolResult) {
			updateMu.Lock()
			defer updateMu.Unlock()
			if !acceptingUpdates {
				return
			}
			if updateFailed := onUpdate(partialResult); updateFailed != nil && updateErr == nil {
				updateErr = updateFailed
			}
		},
	)
	if err == nil && result == nil {
		err = errors.New("tool returned no result")
	}
	if err == nil {
		durationMs := elapsed()
		stopAcceptingUpdates()
		if updateErr == nil {
			return &executedToolCallOutcome{result: result, isError: result.IsError, durationMs: durationMs}, nil
		}
		// Promise.all(updateEvents) 在 try 内 reject，流程进入 catch。
		err = updateErr
	}
	durationMs := elapsed()
	stopAcceptingUpdates()
	if updateErr != nil {
		// catch 内再次 await Promise.all(updateEvents)，同一 reject 从本函数抛出。
		return nil, updateErr
	}
	return &executedToolCallOutcome{
		result:     createErrorToolResult(err.Error()),
		isError:    true,
		durationMs: durationMs,
	}, nil
}

// port: agent-loop.ts finalizeExecutedToolCall
func finalizeExecutedToolCall(
	ctx context.Context,
	currentContext *AgentContext,
	assistantMessage *AssistantMessage,
	prepared *preparedToolCall,
	executed *executedToolCallOutcome,
	config ToolCallHooks,
) *finalizedToolCallOutcome {
	result := executed.result
	isError := executed.isError

	if config.AfterToolCall != nil {
		afterResult, err := config.AfterToolCall(ctx, &AfterToolCallContext{
			AssistantMessage: assistantMessage,
			ToolCall:         prepared.toolCall,
			Args:             prepared.args,
			Result:           result,
			IsError:          isError,
			Context:          currentContext,
		})
		if err != nil {
			result = createErrorToolResult(err.Error())
			isError = true
		} else if afterResult != nil {
			// Structured content not replaced along with the content may no longer match it.
			structuredContent := afterResult.StructuredContent
			if structuredContent == nil && afterResult.Content == nil {
				structuredContent = result.StructuredContent
			}
			merged := *result
			if afterResult.Content != nil {
				merged.Content = afterResult.Content
			}
			if afterResult.Details != nil {
				merged.Details = afterResult.Details
			}
			if afterResult.Usage != nil {
				merged.Usage = afterResult.Usage
			}
			if afterResult.Terminate != nil {
				merged.Terminate = *afterResult.Terminate
			}
			merged.StructuredContent = structuredContent
			result = &merged
			if afterResult.IsError != nil {
				isError = *afterResult.IsError
			}
		}
	}

	durationMs := executed.durationMs
	return &finalizedToolCallOutcome{
		ToolCall:   prepared.toolCall,
		Result:     result,
		IsError:    isError,
		DurationMs: &durationMs,
	}
}

// port: agent-loop.ts createErrorToolResult
func createErrorToolResult(message string) *AgentToolResult {
	return &AgentToolResult{
		Content: []TextOrImageContent{&TextContent{Text: message}},
		Details: map[string]any{},
	}
}

// port: agent-loop.ts emitToolExecutionEnd
func emitToolExecutionEnd(finalized *finalizedToolCallOutcome, emit AgentEventSink) error {
	return emit(&ToolExecutionEndEvent{
		ToolCallID: finalized.ToolCall.ID,
		ToolName:   finalized.ToolCall.Name,
		Result:     finalized.Result,
		IsError:    finalized.IsError,
		DurationMs: finalized.DurationMs,
	})
}

// port: agent-loop.ts createToolResultMessage
func createToolResultMessage(finalized *finalizedToolCallOutcome) *ToolResultMessage {
	// Untyped tools can return results without content; normalize
	// so the null never enters session history or provider payloads.
	content := finalized.Result.Content
	if content == nil {
		content = []TextOrImageContent{}
	}
	return &ToolResultMessage{
		ToolCallID: finalized.ToolCall.ID,
		ToolName:   finalized.ToolCall.Name,
		Content:    content,
		Details:    finalized.Result.Details,
		Usage:      finalized.Result.Usage,
		IsError:    finalized.IsError,
		DurationMs: finalized.DurationMs,
		Timestamp:  time.Now().UnixMilli(),
	}
}

// port: agent-loop.ts emitToolResultMessage
func emitToolResultMessage(toolResultMessage *ToolResultMessage, emit AgentEventSink) error {
	if err := emit(&MessageStartEvent{Message: toolResultMessage}); err != nil {
		return err
	}
	return emit(&MessageEndEvent{Message: toolResultMessage})
}
