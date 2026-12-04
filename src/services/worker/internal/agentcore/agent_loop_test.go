package agentcore

// port: packages/agent/test/agent-loop.test.ts

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
)

// port: agent-loop.test.ts createUsage
func createUsage() Usage {
	return Usage{}
}

// port: agent-loop.test.ts createModel
func createModel() *Model {
	return &Model{
		ID:            "mock",
		Name:          "mock",
		API:           "openai-responses",
		Provider:      "openai",
		BaseURL:       "https://example.invalid",
		Reasoning:     false,
		Input:         []string{"text"},
		Cost:          ModelCost{},
		ContextWindow: 8192,
		MaxTokens:     2048,
	}
}

// port: agent-loop.test.ts createAssistantMessage
func createAssistantMessage(content []AssistantContent, stopReason StopReason) *AssistantMessage {
	if stopReason == "" {
		stopReason = StopReasonStop
	}
	return &AssistantMessage{
		Content:    content,
		API:        "openai-responses",
		Provider:   "openai",
		Model:      "mock",
		Usage:      createUsage(),
		StopReason: stopReason,
		Timestamp:  time.Now().UnixMilli(),
	}
}

// port: agent-loop.test.ts createUserMessage
func createUserMessage(text string) *UserMessage {
	return &UserMessage{
		Content:   TextString(text),
		Timestamp: time.Now().UnixMilli(),
	}
}

// port: agent-loop.test.ts identityConverter
// Simple identity converter for tests - just passes through standard messages
func identityConverter(messages []AgentMessage) ([]Message, error) {
	converted := []Message{}
	for _, message := range messages {
		switch message.Role() {
		case "system", "user", "assistant", "toolResult":
			converted = append(converted, message.(Message))
		}
	}
	return converted, nil
}

// objectSchema 对应 typebox 的 Type.Object(properties)：所有属性必填。
func objectSchema(properties map[string]*jsonschema.Schema) *jsonschema.Schema {
	required := make([]string, 0, len(properties))
	for name := range properties {
		required = append(required, name)
	}
	slices.Sort(required)
	if len(required) == 0 {
		required = nil
	}
	return &jsonschema.Schema{Type: "object", Properties: properties, Required: required}
}

// valueSchema 对应 Type.Object({ value: Type.String() })。
func valueSchema() *jsonschema.Schema {
	return objectSchema(map[string]*jsonschema.Schema{"value": {Type: "string"}})
}

func text(value string) *TextContent { return &TextContent{Text: value} }

func toolCall(id string, name string, arguments map[string]any) *ToolCall {
	return &ToolCall{ID: id, Name: name, Arguments: arguments}
}

func boolPtr(value bool) *bool { return &value }

func paramValue(params any) any { return params.(map[string]any)["value"] }

func messageRoles(messages []AgentMessage) []string {
	roles := make([]string, 0, len(messages))
	for _, message := range messages {
		roles = append(roles, message.Role())
	}
	return roles
}

func eventTypes(events []AgentEvent) []string {
	types := make([]string, 0, len(events))
	for _, event := range events {
		types = append(types, event.Type())
	}
	return types
}

func collect(t *testing.T, stream *AgentEventStream) []AgentEvent {
	t.Helper()
	events := []AgentEvent{}
	for event := range stream.All() {
		events = append(events, event)
	}
	return events
}

func mustResult(t *testing.T, stream *AgentEventStream) []AgentMessage {
	t.Helper()
	messages, err := stream.Result()
	if err != nil {
		t.Fatalf("stream result error: %v", err)
	}
	return messages
}

func userTextsOf(messages []Message) []string {
	texts := []string{}
	for _, message := range messages {
		if user, ok := message.(*UserMessage); ok {
			if content, ok := user.Content.(TextString); ok {
				texts = append(texts, string(content))
			}
		}
	}
	return texts
}

func containsMessage[M comparable](messages []M, target M) bool {
	return slices.Contains(messages, target)
}

func expectEqual(t *testing.T, got any, want any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %#v, want %#v", got, want)
	}
}

func TestDefaultStreamFunctionCompatibility(t *testing.T) {
	t.Run("uses the configured default when a legacy caller omits streamFn", func(t *testing.T) {
		calls := 0
		SetDefaultStreamFn(func(_ context.Context, _ *Model, _ *TranscriptContext, _ *SimpleStreamOptions, emit AssistantMessageEventSink) (*AssistantMessage, error) {
			calls++
			emit(&AssistantDoneEvent{
				Reason:  StopReasonStop,
				Message: createAssistantMessage([]AssistantContent{text("fallback")}, ""),
			})
			return nil, nil
		})
		defer SetDefaultStreamFn(nil)

		agentContext := &AgentContext{Messages: []AgentMessage{}, Tools: []*AgentTool{}}
		config := &AgentLoopConfig{Model: createModel(), ConvertToLlm: identityConverter}
		stream := AgentLoop(context.Background(), []AgentMessage{createUserMessage("Hello")}, agentContext, config, nil)

		mustResult(t, stream)
		expectEqual(t, calls, 1)
	})
}

func TestAgentLoopWithAgentMessage(t *testing.T) {
	t.Run("should emit events with AgentMessage types", func(t *testing.T) {
		agentContext := &AgentContext{
			Messages: []AgentMessage{},
			Tools:    []*AgentTool{},
		}

		userPrompt := createUserMessage("Hello")

		config := &AgentLoopConfig{
			Model:        createModel(),
			ConvertToLlm: identityConverter,
		}

		streamFn := func(_ context.Context, _ *Model, _ *TranscriptContext, _ *SimpleStreamOptions, emit AssistantMessageEventSink) (*AssistantMessage, error) {
			message := createAssistantMessage([]AssistantContent{text("Hi there!")}, "")
			emit(&AssistantDoneEvent{Reason: StopReasonStop, Message: message})
			return nil, nil
		}

		stream := AgentLoop(context.Background(), []AgentMessage{userPrompt}, agentContext, config, streamFn)
		events := collect(t, stream)
		messages := mustResult(t, stream)

		// Should have user message and assistant message
		expectEqual(t, len(messages), 2)
		expectEqual(t, messages[0].Role(), "user")
		expectEqual(t, messages[1].Role(), "assistant")

		// Verify event sequence
		types := eventTypes(events)
		for _, want := range []string{"agent_start", "turn_start", "message_start", "message_end", "turn_end", "agent_end"} {
			if !slices.Contains(types, want) {
				t.Errorf("event types %v missing %s", types, want)
			}
		}
	})

	t.Run("should build provider context exclusively from transcript messages", func(t *testing.T) {
		initialSystem := &SystemMessage{
			Content:    TextString("Transcript prompt"),
			ToolsAdded: []*Tool{},
			Timestamp:  1,
		}
		agentContext := &AgentContext{
			Messages: []AgentMessage{},
			Tools:    []*AgentTool{},
		}
		config := &AgentLoopConfig{
			Model:        createModel(),
			ConvertToLlm: identityConverter,
		}
		stream := AgentLoop(
			context.Background(),
			[]AgentMessage{initialSystem, createUserMessage("Hello")},
			agentContext,
			config,
			func(_ context.Context, _ *Model, providerContext *TranscriptContext, _ *SimpleStreamOptions, emit AssistantMessageEventSink) (*AssistantMessage, error) {
				// The provider receives a transcript: no top-level prompt or tool fields.
				if fields := reflect.TypeOf(*providerContext).NumField(); fields != 1 {
					t.Errorf("transcript context has %d fields, want only Messages", fields)
				}
				if providerContext.Messages[0] != Message(initialSystem) {
					t.Errorf("first provider message is not the caller's system message")
				}
				emit(&AssistantDoneEvent{
					Reason:  StopReasonStop,
					Message: createAssistantMessage([]AssistantContent{text("done")}, ""),
				})
				return nil, nil
			},
		)

		mustResult(t, stream)
	})

	t.Run("should handle custom message types via convertToLlm", func(t *testing.T) {
		notification := &customNotification{
			Text:      "This is a notification",
			Timestamp: time.Now().UnixMilli(),
		}

		agentContext := &AgentContext{
			Messages: []AgentMessage{notification}, // Custom message in context
			Tools:    []*AgentTool{},
		}

		userPrompt := createUserMessage("Hello")

		convertedMessages := []Message{}
		config := &AgentLoopConfig{
			Model: createModel(),
			ConvertToLlm: func(messages []AgentMessage) ([]Message, error) {
				// Filter out notifications, convert rest
				convertedMessages = []Message{}
				for _, message := range messages {
					if message.Role() == "notification" {
						continue
					}
					switch message.Role() {
					case "user", "assistant", "toolResult":
						convertedMessages = append(convertedMessages, message.(Message))
					}
				}
				return convertedMessages, nil
			},
		}

		streamFn := func(_ context.Context, _ *Model, _ *TranscriptContext, _ *SimpleStreamOptions, emit AssistantMessageEventSink) (*AssistantMessage, error) {
			message := createAssistantMessage([]AssistantContent{text("Response")}, "")
			emit(&AssistantDoneEvent{Reason: StopReasonStop, Message: message})
			return nil, nil
		}

		stream := AgentLoop(context.Background(), []AgentMessage{userPrompt}, agentContext, config, streamFn)
		collect(t, stream)
		mustResult(t, stream)

		// The notification should have been filtered out in convertToLlm
		expectEqual(t, len(convertedMessages), 1) // Only user message
		expectEqual(t, convertedMessages[0].Role(), "user")
	})

	t.Run("should apply transformContext before convertToLlm", func(t *testing.T) {
		agentContext := &AgentContext{
			Messages: []AgentMessage{
				createUserMessage("old message 1"),
				createAssistantMessage([]AssistantContent{text("old response 1")}, ""),
				createUserMessage("old message 2"),
				createAssistantMessage([]AssistantContent{text("old response 2")}, ""),
			},
			Tools: []*AgentTool{},
		}

		userPrompt := createUserMessage("new message")

		transformedMessages := []AgentMessage{}
		convertedMessages := []Message{}

		config := &AgentLoopConfig{
			Model: createModel(),
			TransformContext: func(_ context.Context, messages []AgentMessage) ([]AgentMessage, error) {
				// Keep only last 2 messages (prune old ones)
				transformedMessages = messages[len(messages)-2:]
				return transformedMessages, nil
			},
			ConvertToLlm: func(messages []AgentMessage) ([]Message, error) {
				convertedMessages = []Message{}
				for _, message := range messages {
					switch message.Role() {
					case "user", "assistant", "toolResult":
						convertedMessages = append(convertedMessages, message.(Message))
					}
				}
				return convertedMessages, nil
			},
		}

		streamFn := func(_ context.Context, _ *Model, _ *TranscriptContext, _ *SimpleStreamOptions, emit AssistantMessageEventSink) (*AssistantMessage, error) {
			message := createAssistantMessage([]AssistantContent{text("Response")}, "")
			emit(&AssistantDoneEvent{Reason: StopReasonStop, Message: message})
			return nil, nil
		}

		stream := AgentLoop(context.Background(), []AgentMessage{userPrompt}, agentContext, config, streamFn)
		collect(t, stream)
		mustResult(t, stream)

		// transformContext should have been called first, keeping only last 2
		expectEqual(t, len(transformedMessages), 2)
		// Then convertToLlm receives the pruned messages
		expectEqual(t, len(convertedMessages), 2)
	})

	t.Run("should handle tool calls and results", func(t *testing.T) {
		executed := []string{}
		toolUsage := &Usage{
			Input:       1,
			Output:      2,
			CacheRead:   3,
			CacheWrite:  4,
			TotalTokens: 10,
			Cost:        UsageCost{Input: 0.1, Output: 0.2, CacheRead: 0.3, CacheWrite: 0.4, Total: 1},
		}
		patchedToolUsage := &Usage{
			Input:       5,
			Output:      6,
			CacheRead:   7,
			CacheWrite:  8,
			TotalTokens: 26,
			Cost:        UsageCost{Input: 0.5, Output: 0.6, CacheRead: 0.7, CacheWrite: 0.8, Total: 2.6},
		}
		var observedToolUsage *Usage
		tool := &AgentTool{
			Tool:  Tool{Name: "echo", Description: "Echo tool", Parameters: valueSchema()},
			Label: "Echo",
			Execute: func(_ context.Context, _ string, params any, _ AgentToolUpdateCallback) (*AgentToolResult, error) {
				value := paramValue(params).(string)
				executed = append(executed, value)
				return &AgentToolResult{
					Content: []TextOrImageContent{text("echoed: " + value)},
					Details: map[string]any{"value": value},
					Usage:   toolUsage,
				}, nil
			},
		}

		agentContext := &AgentContext{
			Messages: []AgentMessage{},
			Tools:    []*AgentTool{tool},
		}

		userPrompt := createUserMessage("echo something")

		config := &AgentLoopConfig{
			Model:        createModel(),
			ConvertToLlm: identityConverter,
		}
		config.AfterToolCall = func(_ context.Context, toolContext *AfterToolCallContext) (*AfterToolCallResult, error) {
			observedToolUsage = toolContext.Result.Usage
			return &AfterToolCallResult{Usage: patchedToolUsage}, nil
		}

		callIndex := 0
		streamFn := func(_ context.Context, _ *Model, _ *TranscriptContext, _ *SimpleStreamOptions, emit AssistantMessageEventSink) (*AssistantMessage, error) {
			if callIndex == 0 {
				// First call: return tool call
				message := createAssistantMessage(
					[]AssistantContent{toolCall("tool-1", "echo", map[string]any{"value": "hello"})},
					StopReasonToolUse,
				)
				emit(&AssistantDoneEvent{Reason: StopReasonToolUse, Message: message})
			} else {
				// Second call: return final response
				message := createAssistantMessage([]AssistantContent{text("done")}, "")
				emit(&AssistantDoneEvent{Reason: StopReasonStop, Message: message})
			}
			callIndex++
			return nil, nil
		}

		stream := AgentLoop(context.Background(), []AgentMessage{userPrompt}, agentContext, config, streamFn)
		events := collect(t, stream)

		// Tool should have been executed
		expectEqual(t, executed, []string{"hello"})

		// Should have tool execution events
		var toolStart, toolEnd AgentEvent
		for _, event := range events {
			if toolStart == nil && event.Type() == "tool_execution_start" {
				toolStart = event
			}
			if toolEnd == nil && event.Type() == "tool_execution_end" {
				toolEnd = event
			}
		}
		if toolStart == nil || toolEnd == nil {
			t.Fatalf("missing tool execution events")
		}
		expectEqual(t, toolEnd.(*ToolExecutionEndEvent).IsError, false)
		expectEqual(t, observedToolUsage, toolUsage)
		messages := mustResult(t, stream)
		var toolResult *ToolResultMessage
		for _, message := range messages {
			if result, ok := message.(*ToolResultMessage); ok {
				toolResult = result
				break
			}
		}
		if toolResult == nil {
			t.Fatalf("missing tool result")
		}
		expectEqual(t, toolResult.Usage, patchedToolUsage)
	})

	// #10549
	t.Run("records how long execute() took on the tool result, excluding hooks", func(t *testing.T) {
		tool := &AgentTool{
			Tool:  Tool{Name: "echo", Description: "Echo tool", Parameters: valueSchema()},
			Label: "Echo",
			Execute: func(_ context.Context, _ string, params any, _ AgentToolUpdateCallback) (*AgentToolResult, error) {
				time.Sleep(30 * time.Millisecond)
				value := paramValue(params).(string)
				return &AgentToolResult{Content: []TextOrImageContent{text(value)}, Details: map[string]any{"value": value}}, nil
			},
		}
		config := &AgentLoopConfig{
			Model:        createModel(),
			ConvertToLlm: identityConverter,
		}
		config.BeforeToolCall = func(_ context.Context, toolContext *BeforeToolCallContext) (*BeforeToolCallResult, error) {
			time.Sleep(100 * time.Millisecond)
			if toolContext.ToolCall.ID == "blocked" {
				return &BeforeToolCallResult{Block: true, Reason: "no"}, nil
			}
			return nil, nil
		}
		callIndex := 0
		streamFn := func(_ context.Context, _ *Model, _ *TranscriptContext, _ *SimpleStreamOptions, emit AssistantMessageEventSink) (*AssistantMessage, error) {
			var message *AssistantMessage
			if callIndex == 0 {
				message = createAssistantMessage(
					[]AssistantContent{
						toolCall("ran", "echo", map[string]any{"value": "a"}),
						toolCall("blocked", "echo", map[string]any{"value": "b"}),
					},
					StopReasonToolUse,
				)
			} else {
				message = createAssistantMessage([]AssistantContent{text("done")}, "")
			}
			reason := StopReasonStop
			if callIndex == 0 {
				reason = StopReasonToolUse
			}
			emit(&AssistantDoneEvent{Reason: reason, Message: message})
			callIndex++
			return nil, nil
		}
		stream := AgentLoop(
			context.Background(),
			[]AgentMessage{createUserMessage("go")},
			&AgentContext{Messages: []AgentMessage{}, Tools: []*AgentTool{tool}},
			config,
			streamFn,
		)
		collect(t, stream)
		results := []*ToolResultMessage{}
		for _, message := range mustResult(t, stream) {
			if result, ok := message.(*ToolResultMessage); ok {
				results = append(results, result)
			}
		}
		ran, blocked := results[0], results[1]
		if ran.DurationMs == nil || *ran.DurationMs < 25 {
			t.Errorf("ran.DurationMs = %v, want >= 25", ran.DurationMs)
		}
		if ran.DurationMs == nil || *ran.DurationMs >= 100 {
			t.Errorf("ran.DurationMs = %v, want < 100", ran.DurationMs)
		}
		expectEqual(t, blocked.IsError, true)
		if blocked.DurationMs != nil {
			t.Errorf("blocked result should not have DurationMs, got %d", *blocked.DurationMs)
		}
	})

	t.Run("should not execute tool calls from a length-truncated assistant message", func(t *testing.T) {
		executed := []string{}
		tool := &AgentTool{
			Tool:  Tool{Name: "echo", Description: "Echo tool", Parameters: valueSchema()},
			Label: "Echo",
			Execute: func(_ context.Context, _ string, params any, _ AgentToolUpdateCallback) (*AgentToolResult, error) {
				value := paramValue(params).(string)
				executed = append(executed, value)
				return &AgentToolResult{
					Content: []TextOrImageContent{text("echoed: " + value)},
					Details: map[string]any{"value": value},
				}, nil
			},
		}

		agentContext := &AgentContext{
			Messages: []AgentMessage{},
			Tools:    []*AgentTool{tool},
		}

		config := &AgentLoopConfig{
			Model:        createModel(),
			ConvertToLlm: identityConverter,
		}

		callIndex := 0
		streamFn := func(_ context.Context, _ *Model, _ *TranscriptContext, _ *SimpleStreamOptions, emit AssistantMessageEventSink) (*AssistantMessage, error) {
			if callIndex == 0 {
				// Output hit the token limit mid tool call. The salvage parser can
				// produce arguments that validate but are silently truncated, so
				// nothing in this message may execute.
				message := createAssistantMessage(
					[]AssistantContent{toolCall("tool-1", "echo", map[string]any{"value": "hel"})},
					StopReasonLength,
				)
				emit(&AssistantDoneEvent{Reason: StopReasonLength, Message: message})
			} else {
				message := createAssistantMessage([]AssistantContent{text("done")}, "")
				emit(&AssistantDoneEvent{Reason: StopReasonStop, Message: message})
			}
			callIndex++
			return nil, nil
		}

		stream := AgentLoop(context.Background(), []AgentMessage{createUserMessage("echo something")}, agentContext, config, streamFn)
		events := collect(t, stream)

		// The tool must never execute with potentially truncated arguments.
		expectEqual(t, executed, []string{})

		var toolEnd *ToolExecutionEndEvent
		for _, event := range events {
			if end, ok := event.(*ToolExecutionEndEvent); ok {
				toolEnd = end
				break
			}
		}
		if toolEnd == nil {
			t.Fatalf("missing tool_execution_end")
		}
		expectEqual(t, toolEnd.IsError, true)
		resultText := ""
		for _, content := range toolEnd.Result.Content {
			if textContent, ok := content.(*TextContent); ok {
				resultText = textContent.Text
				break
			}
		}
		if !strings.Contains(resultText, "output token limit") {
			t.Errorf("result text %q does not mention output token limit", resultText)
		}

		// The loop continues so the model can re-issue the tool call.
		expectEqual(t, callIndex, 2)
		messages := mustResult(t, stream)
		expectEqual(t, messages[len(messages)-1].Role(), "assistant")
	})

	t.Run("should execute mutated beforeToolCall args without revalidation", func(t *testing.T) {
		executed := []any{}
		tool := &AgentTool{
			Tool:  Tool{Name: "echo", Description: "Echo tool", Parameters: valueSchema()},
			Label: "Echo",
			Execute: func(_ context.Context, _ string, params any, _ AgentToolUpdateCallback) (*AgentToolResult, error) {
				executed = append(executed, paramValue(params))
				return &AgentToolResult{
					Content: []TextOrImageContent{text("echoed")},
					Details: map[string]any{"value": paramValue(params)},
				}, nil
			},
		}

		agentContext := &AgentContext{
			Messages: []AgentMessage{},
			Tools:    []*AgentTool{tool},
		}

		userPrompt := createUserMessage("echo something")

		config := &AgentLoopConfig{
			Model:        createModel(),
			ConvertToLlm: identityConverter,
		}
		config.BeforeToolCall = func(_ context.Context, toolContext *BeforeToolCallContext) (*BeforeToolCallResult, error) {
			mutableArgs := toolContext.Args.(map[string]any)
			mutableArgs["value"] = 123
			return nil, nil
		}

		callIndex := 0
		streamFn := func(_ context.Context, _ *Model, _ *TranscriptContext, _ *SimpleStreamOptions, emit AssistantMessageEventSink) (*AssistantMessage, error) {
			if callIndex == 0 {
				message := createAssistantMessage(
					[]AssistantContent{toolCall("tool-1", "echo", map[string]any{"value": "hello"})},
					StopReasonToolUse,
				)
				emit(&AssistantDoneEvent{Reason: StopReasonToolUse, Message: message})
			} else {
				message := createAssistantMessage([]AssistantContent{text("done")}, "")
				emit(&AssistantDoneEvent{Reason: StopReasonStop, Message: message})
			}
			callIndex++
			return nil, nil
		}

		stream := AgentLoop(context.Background(), []AgentMessage{userPrompt}, agentContext, config, streamFn)
		collect(t, stream)

		expectEqual(t, executed, []any{123})
	})

	t.Run("should prepare tool arguments for validation", func(t *testing.T) {
		replaceSchema := objectSchema(map[string]*jsonschema.Schema{"oldText": {Type: "string"}, "newText": {Type: "string"}})
		toolSchema := objectSchema(map[string]*jsonschema.Schema{"edits": {Type: "array", Items: replaceSchema}})
		executed := [][]any{}
		tool := &AgentTool{
			Tool:  Tool{Name: "edit", Description: "Edit tool", Parameters: toolSchema},
			Label: "Edit",
			PrepareArguments: func(args map[string]any) (map[string]any, error) {
				if args == nil {
					return args, nil
				}
				oldText, oldIsString := args["oldText"].(string)
				newText, newIsString := args["newText"].(string)
				if !oldIsString || !newIsString {
					return args, nil
				}
				edits, _ := args["edits"].([]any)
				return map[string]any{
					"edits": append(slices.Clone(edits), map[string]any{"oldText": oldText, "newText": newText}),
				}, nil
			},
			Execute: func(_ context.Context, _ string, params any, _ AgentToolUpdateCallback) (*AgentToolResult, error) {
				edits := params.(map[string]any)["edits"].([]any)
				executed = append(executed, edits)
				return &AgentToolResult{
					Content: []TextOrImageContent{text("edited")},
					Details: map[string]any{"count": len(edits)},
				}, nil
			},
		}

		agentContext := &AgentContext{
			Messages: []AgentMessage{},
			Tools:    []*AgentTool{tool},
		}

		userPrompt := createUserMessage("edit something")
		config := &AgentLoopConfig{
			Model:        createModel(),
			ConvertToLlm: identityConverter,
		}

		callIndex := 0
		streamFn := func(_ context.Context, _ *Model, _ *TranscriptContext, _ *SimpleStreamOptions, emit AssistantMessageEventSink) (*AssistantMessage, error) {
			if callIndex == 0 {
				message := createAssistantMessage(
					[]AssistantContent{toolCall("tool-1", "edit", map[string]any{"oldText": "before", "newText": "after"})},
					StopReasonToolUse,
				)
				emit(&AssistantDoneEvent{Reason: StopReasonToolUse, Message: message})
			} else {
				message := createAssistantMessage([]AssistantContent{text("done")}, "")
				emit(&AssistantDoneEvent{Reason: StopReasonStop, Message: message})
			}
			callIndex++
			return nil, nil
		}

		stream := AgentLoop(context.Background(), []AgentMessage{userPrompt}, agentContext, config, streamFn)
		collect(t, stream)

		expectEqual(t, executed, [][]any{{map[string]any{"oldText": "before", "newText": "after"}}})
	})

	t.Run("should emit tool_execution_end in completion order but persist tool results in source order", func(t *testing.T) {
		var firstResolved, parallelObserved atomic.Bool
		firstDone := make(chan struct{})

		tool := &AgentTool{
			Tool:  Tool{Name: "echo", Description: "Echo tool", Parameters: valueSchema()},
			Label: "Echo",
			Execute: func(_ context.Context, _ string, params any, _ AgentToolUpdateCallback) (*AgentToolResult, error) {
				value := paramValue(params).(string)
				if value == "first" {
					<-firstDone
					firstResolved.Store(true)
				}
				if value == "second" && !firstResolved.Load() {
					parallelObserved.Store(true)
				}
				return &AgentToolResult{
					Content: []TextOrImageContent{text("echoed: " + value)},
					Details: map[string]any{"value": value},
				}, nil
			},
		}

		agentContext := &AgentContext{
			Messages: []AgentMessage{},
			Tools:    []*AgentTool{tool},
		}

		userPrompt := createUserMessage("echo both")
		config := &AgentLoopConfig{
			Model:         createModel(),
			ConvertToLlm:  identityConverter,
			ToolExecution: ToolExecutionParallel,
		}

		callIndex := 0
		stream := AgentLoop(context.Background(), []AgentMessage{userPrompt}, agentContext, config, func(_ context.Context, _ *Model, _ *TranscriptContext, _ *SimpleStreamOptions, emit AssistantMessageEventSink) (*AssistantMessage, error) {
			if callIndex == 0 {
				message := createAssistantMessage(
					[]AssistantContent{
						toolCall("tool-1", "echo", map[string]any{"value": "first"}),
						toolCall("tool-2", "echo", map[string]any{"value": "second"}),
					},
					StopReasonToolUse,
				)
				emit(&AssistantDoneEvent{Reason: StopReasonToolUse, Message: message})
				time.AfterFunc(20*time.Millisecond, func() { close(firstDone) })
			} else {
				message := createAssistantMessage([]AssistantContent{text("done")}, "")
				emit(&AssistantDoneEvent{Reason: StopReasonStop, Message: message})
			}
			callIndex++
			return nil, nil
		})

		events := collect(t, stream)

		toolExecutionEndIDs := []string{}
		toolResultIDs := []string{}
		turnToolResultIDs := []string{}
		for _, event := range events {
			switch typed := event.(type) {
			case *ToolExecutionEndEvent:
				toolExecutionEndIDs = append(toolExecutionEndIDs, typed.ToolCallID)
			case *MessageEndEvent:
				if result, ok := typed.Message.(*ToolResultMessage); ok {
					toolResultIDs = append(toolResultIDs, result.ToolCallID)
				}
			case *TurnEndEvent:
				for _, result := range typed.ToolResults {
					turnToolResultIDs = append(turnToolResultIDs, result.ToolCallID)
				}
			}
		}

		expectEqual(t, parallelObserved.Load(), true)
		expectEqual(t, toolExecutionEndIDs, []string{"tool-2", "tool-1"})
		expectEqual(t, toolResultIDs, []string{"tool-1", "tool-2"})
		expectEqual(t, turnToolResultIDs, []string{"tool-1", "tool-2"})
	})

	t.Run("should inject queued messages after all tool calls complete", func(t *testing.T) {
		executed := []string{}
		tool := &AgentTool{
			Tool:  Tool{Name: "echo", Description: "Echo tool", Parameters: valueSchema()},
			Label: "Echo",
			Execute: func(_ context.Context, _ string, params any, _ AgentToolUpdateCallback) (*AgentToolResult, error) {
				value := paramValue(params).(string)
				executed = append(executed, value)
				return &AgentToolResult{
					Content: []TextOrImageContent{text("ok:" + value)},
					Details: map[string]any{"value": value},
				}, nil
			},
		}

		agentContext := &AgentContext{
			Messages: []AgentMessage{},
			Tools:    []*AgentTool{tool},
		}

		userPrompt := createUserMessage("start")
		queuedUserMessage := createUserMessage("interrupt")

		queuedDelivered := false
		callIndex := 0
		sawInterruptInContext := false

		config := &AgentLoopConfig{
			Model:         createModel(),
			ConvertToLlm:  identityConverter,
			ToolExecution: ToolExecutionSequential,
			GetSteeringMessages: func() ([]AgentMessage, error) {
				// Return steering message after tool execution has started.
				if len(executed) >= 1 && !queuedDelivered {
					queuedDelivered = true
					return []AgentMessage{queuedUserMessage}, nil
				}
				return []AgentMessage{}, nil
			},
		}

		stream := AgentLoop(context.Background(), []AgentMessage{userPrompt}, agentContext, config, func(_ context.Context, _ *Model, transcript *TranscriptContext, _ *SimpleStreamOptions, emit AssistantMessageEventSink) (*AssistantMessage, error) {
			// Check if interrupt message is in context on second call
			if callIndex == 1 {
				sawInterruptInContext = slices.Contains(userTextsOf(transcript.Messages), "interrupt")
			}

			if callIndex == 0 {
				// First call: return two tool calls
				message := createAssistantMessage(
					[]AssistantContent{
						toolCall("tool-1", "echo", map[string]any{"value": "first"}),
						toolCall("tool-2", "echo", map[string]any{"value": "second"}),
					},
					StopReasonToolUse,
				)
				emit(&AssistantDoneEvent{Reason: StopReasonToolUse, Message: message})
			} else {
				// Second call: return final response
				message := createAssistantMessage([]AssistantContent{text("done")}, "")
				emit(&AssistantDoneEvent{Reason: StopReasonStop, Message: message})
			}
			callIndex++
			return nil, nil
		})

		events := collect(t, stream)

		// Both tools should execute before steering is injected
		expectEqual(t, executed, []string{"first", "second"})

		toolEnds := []*ToolExecutionEndEvent{}
		for _, event := range events {
			if end, ok := event.(*ToolExecutionEndEvent); ok {
				toolEnds = append(toolEnds, end)
			}
		}
		expectEqual(t, len(toolEnds), 2)
		expectEqual(t, toolEnds[0].IsError, false)
		expectEqual(t, toolEnds[1].IsError, false)

		// Queued message should appear in events after both tool result messages
		eventSequence := []string{}
		for _, event := range events {
			start, ok := event.(*MessageStartEvent)
			if !ok {
				continue
			}
			if result, ok := start.Message.(*ToolResultMessage); ok {
				eventSequence = append(eventSequence, "tool:"+result.ToolCallID)
				continue
			}
			if user, ok := start.Message.(*UserMessage); ok {
				if content, ok := user.Content.(TextString); ok {
					eventSequence = append(eventSequence, string(content))
				}
			}
		}
		if !slices.Contains(eventSequence, "interrupt") {
			t.Fatalf("event sequence %v missing interrupt", eventSequence)
		}
		if slices.Index(eventSequence, "tool:tool-1") >= slices.Index(eventSequence, "interrupt") {
			t.Errorf("tool-1 result should precede interrupt: %v", eventSequence)
		}
		if slices.Index(eventSequence, "tool:tool-2") >= slices.Index(eventSequence, "interrupt") {
			t.Errorf("tool-2 result should precede interrupt: %v", eventSequence)
		}

		// Interrupt message should be in context when second LLM call is made
		expectEqual(t, sawInterruptInContext, true)
	})

	t.Run("should force sequential execution when a tool has executionMode=sequential even with default parallel config", func(t *testing.T) {
		var firstResolved, parallelObserved atomic.Bool
		firstDone := make(chan struct{})

		slowTool := &AgentTool{
			Tool:          Tool{Name: "slow", Description: "Slow tool", Parameters: valueSchema()},
			Label:         "Slow",
			ExecutionMode: ToolExecutionSequential,
			Execute: func(_ context.Context, _ string, params any, _ AgentToolUpdateCallback) (*AgentToolResult, error) {
				value := paramValue(params).(string)
				if value == "first" {
					<-firstDone
					firstResolved.Store(true)
				}
				if value == "second" && !firstResolved.Load() {
					parallelObserved.Store(true)
				}
				return &AgentToolResult{
					Content: []TextOrImageContent{text("slow: " + value)},
					Details: map[string]any{"value": value},
				}, nil
			},
		}

		agentContext := &AgentContext{
			Messages: []AgentMessage{},
			Tools:    []*AgentTool{slowTool},
		}

		userPrompt := createUserMessage("run both")
		// config is parallel (default), but tool forces sequential
		config := &AgentLoopConfig{
			Model:        createModel(),
			ConvertToLlm: identityConverter,
		}

		callIndex := 0
		stream := AgentLoop(context.Background(), []AgentMessage{userPrompt}, agentContext, config, func(_ context.Context, _ *Model, _ *TranscriptContext, _ *SimpleStreamOptions, emit AssistantMessageEventSink) (*AssistantMessage, error) {
			if callIndex == 0 {
				message := createAssistantMessage(
					[]AssistantContent{
						toolCall("tool-1", "slow", map[string]any{"value": "first"}),
						toolCall("tool-2", "slow", map[string]any{"value": "second"}),
					},
					StopReasonToolUse,
				)
				emit(&AssistantDoneEvent{Reason: StopReasonToolUse, Message: message})
				time.AfterFunc(20*time.Millisecond, func() { close(firstDone) })
			} else {
				message := createAssistantMessage([]AssistantContent{text("done")}, "")
				emit(&AssistantDoneEvent{Reason: StopReasonStop, Message: message})
			}
			callIndex++
			return nil, nil
		})

		events := collect(t, stream)

		// With sequential execution, second tool should NOT start before first finishes
		expectEqual(t, parallelObserved.Load(), false)

		toolResultIDs := []string{}
		for _, event := range events {
			if end, ok := event.(*MessageEndEvent); ok {
				if result, ok := end.Message.(*ToolResultMessage); ok {
					toolResultIDs = append(toolResultIDs, result.ToolCallID)
				}
			}
		}
		expectEqual(t, toolResultIDs, []string{"tool-1", "tool-2"})
	})

	t.Run("should force sequential execution when one of multiple tools has executionMode=sequential", func(t *testing.T) {
		var orderMu sync.Mutex
		executionOrder := []string{}
		slowDone := make(chan struct{})

		slowTool := &AgentTool{
			Tool:          Tool{Name: "slow", Description: "Slow tool", Parameters: valueSchema()},
			Label:         "Slow",
			ExecutionMode: ToolExecutionSequential,
			Execute: func(_ context.Context, _ string, params any, _ AgentToolUpdateCallback) (*AgentToolResult, error) {
				value := paramValue(params).(string)
				orderMu.Lock()
				executionOrder = append(executionOrder, "slow:"+value)
				orderMu.Unlock()
				if value == "a" {
					<-slowDone
				}
				return &AgentToolResult{
					Content: []TextOrImageContent{text("slow: " + value)},
					Details: map[string]any{"value": value},
				}, nil
			},
		}

		fastTool := &AgentTool{
			Tool:  Tool{Name: "fast", Description: "Fast tool", Parameters: valueSchema()},
			Label: "Fast",
			// no executionMode = defaults to parallel
			Execute: func(_ context.Context, _ string, params any, _ AgentToolUpdateCallback) (*AgentToolResult, error) {
				value := paramValue(params).(string)
				orderMu.Lock()
				executionOrder = append(executionOrder, "fast:"+value)
				orderMu.Unlock()
				return &AgentToolResult{
					Content: []TextOrImageContent{text("fast: " + value)},
					Details: map[string]any{"value": value},
				}, nil
			},
		}

		agentContext := &AgentContext{
			Messages: []AgentMessage{},
			Tools:    []*AgentTool{slowTool, fastTool},
		}

		userPrompt := createUserMessage("run both")
		config := &AgentLoopConfig{
			Model:        createModel(),
			ConvertToLlm: identityConverter,
			// parallel by default, but slowTool forces sequential
		}

		callIndex := 0
		stream := AgentLoop(context.Background(), []AgentMessage{userPrompt}, agentContext, config, func(_ context.Context, _ *Model, _ *TranscriptContext, _ *SimpleStreamOptions, emit AssistantMessageEventSink) (*AssistantMessage, error) {
			if callIndex == 0 {
				message := createAssistantMessage(
					[]AssistantContent{
						toolCall("tool-1", "slow", map[string]any{"value": "a"}),
						toolCall("tool-2", "fast", map[string]any{"value": "b"}),
					},
					StopReasonToolUse,
				)
				emit(&AssistantDoneEvent{Reason: StopReasonToolUse, Message: message})
				time.AfterFunc(20*time.Millisecond, func() { close(slowDone) })
			} else {
				message := createAssistantMessage([]AssistantContent{text("done")}, "")
				emit(&AssistantDoneEvent{Reason: StopReasonStop, Message: message})
			}
			callIndex++
			return nil, nil
		})

		collect(t, stream)

		// Fast tool should NOT run before slow tool finishes
		expectEqual(t, executionOrder[0], "slow:a")
		if !slices.Contains(executionOrder, "fast:b") {
			t.Errorf("execution order %v missing fast:b", executionOrder)
		}
	})

	t.Run("should allow parallel execution when all tools have executionMode=parallel", func(t *testing.T) {
		var firstResolved, parallelObserved atomic.Bool
		firstDone := make(chan struct{})

		tool := &AgentTool{
			Tool:          Tool{Name: "echo", Description: "Echo tool", Parameters: valueSchema()},
			Label:         "Echo",
			ExecutionMode: ToolExecutionParallel,
			Execute: func(_ context.Context, _ string, params any, _ AgentToolUpdateCallback) (*AgentToolResult, error) {
				value := paramValue(params).(string)
				if value == "first" {
					<-firstDone
					firstResolved.Store(true)
				}
				if value == "second" && !firstResolved.Load() {
					parallelObserved.Store(true)
				}
				return &AgentToolResult{
					Content: []TextOrImageContent{text("echoed: " + value)},
					Details: map[string]any{"value": value},
				}, nil
			},
		}

		agentContext := &AgentContext{
			Messages: []AgentMessage{},
			Tools:    []*AgentTool{tool},
		}

		userPrompt := createUserMessage("echo both")
		config := &AgentLoopConfig{
			Model:        createModel(),
			ConvertToLlm: identityConverter,
		}

		callIndex := 0
		stream := AgentLoop(context.Background(), []AgentMessage{userPrompt}, agentContext, config, func(_ context.Context, _ *Model, _ *TranscriptContext, _ *SimpleStreamOptions, emit AssistantMessageEventSink) (*AssistantMessage, error) {
			if callIndex == 0 {
				message := createAssistantMessage(
					[]AssistantContent{
						toolCall("tool-1", "echo", map[string]any{"value": "first"}),
						toolCall("tool-2", "echo", map[string]any{"value": "second"}),
					},
					StopReasonToolUse,
				)
				emit(&AssistantDoneEvent{Reason: StopReasonToolUse, Message: message})
				time.AfterFunc(20*time.Millisecond, func() { close(firstDone) })
			} else {
				message := createAssistantMessage([]AssistantContent{text("done")}, "")
				emit(&AssistantDoneEvent{Reason: StopReasonStop, Message: message})
			}
			callIndex++
			return nil, nil
		})

		collect(t, stream)

		// With executionMode=parallel, second tool should start before first finishes
		expectEqual(t, parallelObserved.Load(), true)
	})

	t.Run("runs finishTurn after tool-result messages and before turn_end", func(t *testing.T) {
		tool := &AgentTool{
			Tool:  Tool{Name: "echo", Description: "Echo tool", Parameters: valueSchema()},
			Label: "Echo",
			Execute: func(_ context.Context, _ string, params any, _ AgentToolUpdateCallback) (*AgentToolResult, error) {
				value := paramValue(params).(string)
				return &AgentToolResult{
					Content:   []TextOrImageContent{text(value)},
					Details:   map[string]any{"value": value},
					Terminate: true,
				}, nil
			},
		}
		ordering := []string{}
		config := &AgentLoopConfig{
			Model:        createModel(),
			ConvertToLlm: identityConverter,
			FinishTurn: func(_ context.Context, turn *AgentTurnContext) (*AgentTurnDecision, error) {
				ordering = append(ordering, "finishTurn")
				expectEqual(t, len(turn.ToolResults), 1)
				expectEqual(t, turn.Context.Messages[len(turn.Context.Messages)-1].Role(), "toolResult")
				return nil, nil
			},
		}

		_, err := RunAgentLoop(
			context.Background(),
			[]AgentMessage{createUserMessage("echo")},
			&AgentContext{Messages: []AgentMessage{}, Tools: []*AgentTool{tool}},
			config,
			func(event AgentEvent) error {
				if end, ok := event.(*MessageEndEvent); ok {
					ordering = append(ordering, "message_end:"+end.Message.Role())
				}
				if event.Type() == "turn_end" {
					ordering = append(ordering, "turn_end")
				}
				return nil
			},
			func(_ context.Context, _ *Model, _ *TranscriptContext, _ *SimpleStreamOptions, emit AssistantMessageEventSink) (*AssistantMessage, error) {
				emit(&AssistantDoneEvent{
					Reason: StopReasonToolUse,
					Message: createAssistantMessage(
						[]AssistantContent{toolCall("tool-1", "echo", map[string]any{"value": "hello"})},
						StopReasonToolUse,
					),
				})
				return nil, nil
			},
		)
		if err != nil {
			t.Fatalf("RunAgentLoop error: %v", err)
		}

		expectEqual(t, ordering[len(ordering)-3:], []string{"message_end:toolResult", "finishTurn", "turn_end"})
	})

	for _, reason := range []StopReason{StopReasonError, StopReasonAborted} {
		t.Run("runs finishTurn for a "+string(reason)+" assistant before turn_end without changing the hard exit", func(t *testing.T) {
			ordering := []string{}
			providerCalls := 0
			steeringPolls := 0
			followUpPolls := 0
			_, err := RunAgentLoop(
				context.Background(),
				[]AgentMessage{createUserMessage("run")},
				&AgentContext{Messages: []AgentMessage{}, Tools: []*AgentTool{}},
				&AgentLoopConfig{
					Model:        createModel(),
					ConvertToLlm: identityConverter,
					FinishTurn: func(_ context.Context, turn *AgentTurnContext) (*AgentTurnDecision, error) {
						expectEqual(t, turn.Message.StopReason, reason)
						ordering = append(ordering, "finishTurn")
						return &AgentTurnDecision{Action: AgentTurnContinue}, nil
					},
					GetSteeringMessages: func() ([]AgentMessage, error) {
						steeringPolls++
						return []AgentMessage{}, nil
					},
					GetFollowUpMessages: func() ([]AgentMessage, error) {
						followUpPolls++
						return []AgentMessage{createUserMessage("queued")}, nil
					},
				},
				func(event AgentEvent) error {
					if event.Type() == "turn_end" {
						ordering = append(ordering, "turn_end")
					}
					return nil
				},
				func(_ context.Context, _ *Model, _ *TranscriptContext, _ *SimpleStreamOptions, emit AssistantMessageEventSink) (*AssistantMessage, error) {
					providerCalls++
					failed := createAssistantMessage([]AssistantContent{}, reason)
					failed.ErrorMessage = string(reason)
					emit(&AssistantErrorEvent{Reason: reason, Error: failed})
					return nil, nil
				},
			)
			if err != nil {
				t.Fatalf("RunAgentLoop error: %v", err)
			}

			expectEqual(t, ordering, []string{"finishTurn", "turn_end"})
			expectEqual(t, providerCalls, 1)
			expectEqual(t, steeringPolls, 1)
			expectEqual(t, followUpPolls, 0)
		})
	}

	t.Run("action:end skips queue polling and next-turn preparation", func(t *testing.T) {
		tool := &AgentTool{
			Tool:  Tool{Name: "noop", Description: "Noop tool", Parameters: objectSchema(map[string]*jsonschema.Schema{})},
			Label: "Noop",
			Execute: func(context.Context, string, any, AgentToolUpdateCallback) (*AgentToolResult, error) {
				return &AgentToolResult{Content: []TextOrImageContent{text("done")}, Details: nil}, nil
			},
		}
		providerCalls := 0
		steeringPolls := 0
		followUpPolls := 0
		prepareNextTurnCalls := 0
		config := &AgentLoopConfig{
			Model:        createModel(),
			ConvertToLlm: identityConverter,
			FinishTurn: func(context.Context, *AgentTurnContext) (*AgentTurnDecision, error) {
				return &AgentTurnDecision{Action: AgentTurnEnd}, nil
			},
			PrepareNextTurn: func(*PrepareNextTurnContext) (*AgentLoopTurnUpdate, error) {
				prepareNextTurnCalls++
				return nil, nil
			},
			GetSteeringMessages: func() ([]AgentMessage, error) {
				steeringPolls++
				return []AgentMessage{}, nil
			},
			GetFollowUpMessages: func() ([]AgentMessage, error) {
				followUpPolls++
				return []AgentMessage{createUserMessage("queued")}, nil
			},
		}

		stream := AgentLoop(context.Background(), []AgentMessage{createUserMessage("run")}, &AgentContext{Messages: []AgentMessage{}, Tools: []*AgentTool{tool}}, config, func(_ context.Context, _ *Model, _ *TranscriptContext, _ *SimpleStreamOptions, emit AssistantMessageEventSink) (*AssistantMessage, error) {
			providerCalls++
			emit(&AssistantDoneEvent{
				Reason: StopReasonToolUse,
				Message: createAssistantMessage(
					[]AssistantContent{toolCall("tool-1", "noop", map[string]any{})},
					StopReasonToolUse,
				),
			})
			return nil, nil
		})
		mustResult(t, stream)

		expectEqual(t, providerCalls, 1)
		expectEqual(t, steeringPolls, 1)
		expectEqual(t, followUpPolls, 0)
		expectEqual(t, prepareNextTurnCalls, 0)
	})

	t.Run("makes exactly one context-only request when no natural request satisfies continuation", func(t *testing.T) {
		providerCalls := 0
		finishCalls := 0
		stream := AgentLoop(
			context.Background(),
			[]AgentMessage{createUserMessage("run")},
			&AgentContext{Messages: []AgentMessage{}, Tools: []*AgentTool{}},
			&AgentLoopConfig{
				Model:        createModel(),
				ConvertToLlm: identityConverter,
				FinishTurn: func(context.Context, *AgentTurnContext) (*AgentTurnDecision, error) {
					finishCalls++
					if finishCalls == 1 {
						return &AgentTurnDecision{Action: AgentTurnContinue}, nil
					}
					return nil, nil
				},
			},
			func(_ context.Context, _ *Model, _ *TranscriptContext, _ *SimpleStreamOptions, emit AssistantMessageEventSink) (*AssistantMessage, error) {
				providerCalls++
				emit(&AssistantDoneEvent{
					Reason:  StopReasonStop,
					Message: createAssistantMessage([]AssistantContent{text("response")}, ""),
				})
				return nil, nil
			},
		)
		mustResult(t, stream)

		expectEqual(t, providerCalls, 2)
		expectEqual(t, finishCalls, 2)
	})

	t.Run("lets a natural tool-result request satisfy continuation", func(t *testing.T) {
		tool := &AgentTool{
			Tool:  Tool{Name: "noop", Description: "Noop tool", Parameters: objectSchema(map[string]*jsonschema.Schema{})},
			Label: "Noop",
			Execute: func(context.Context, string, any, AgentToolUpdateCallback) (*AgentToolResult, error) {
				return &AgentToolResult{Content: []TextOrImageContent{text("done")}, Details: nil}, nil
			},
		}
		providerCalls := 0
		finishCalls := 0
		config := &AgentLoopConfig{
			Model:        createModel(),
			ConvertToLlm: identityConverter,
			FinishTurn: func(context.Context, *AgentTurnContext) (*AgentTurnDecision, error) {
				finishCalls++
				if finishCalls == 1 {
					return &AgentTurnDecision{Action: AgentTurnContinue}, nil
				}
				return nil, nil
			},
		}

		stream := AgentLoop(context.Background(), []AgentMessage{createUserMessage("run")}, &AgentContext{Messages: []AgentMessage{}, Tools: []*AgentTool{tool}}, config, func(_ context.Context, _ *Model, _ *TranscriptContext, _ *SimpleStreamOptions, emit AssistantMessageEventSink) (*AssistantMessage, error) {
			providerCalls++
			if providerCalls == 1 {
				message := createAssistantMessage([]AssistantContent{toolCall("tool-1", "noop", map[string]any{})}, StopReasonToolUse)
				emit(&AssistantDoneEvent{Reason: StopReasonToolUse, Message: message})
			} else {
				message := createAssistantMessage([]AssistantContent{text("done")}, "")
				emit(&AssistantDoneEvent{Reason: StopReasonStop, Message: message})
			}
			return nil, nil
		})
		mustResult(t, stream)

		expectEqual(t, providerCalls, 2)
		expectEqual(t, finishCalls, 2)
	})

	for _, queueKind := range []string{"steering", "follow-up"} {
		t.Run("lets a natural "+queueKind+" request satisfy continuation", func(t *testing.T) {
			queuedMessage := createUserMessage(queueKind)
			providerCalls := 0
			finishCalls := 0
			steeringPolls := 0
			followUpDelivered := false
			secondRequestUsers := []string{}
			config := &AgentLoopConfig{
				Model:        createModel(),
				ConvertToLlm: identityConverter,
				FinishTurn: func(context.Context, *AgentTurnContext) (*AgentTurnDecision, error) {
					finishCalls++
					if finishCalls == 1 {
						return &AgentTurnDecision{Action: AgentTurnContinue}, nil
					}
					return nil, nil
				},
				GetSteeringMessages: func() ([]AgentMessage, error) {
					steeringPolls++
					if queueKind == "steering" && steeringPolls == 2 {
						return []AgentMessage{queuedMessage}, nil
					}
					return []AgentMessage{}, nil
				},
				GetFollowUpMessages: func() ([]AgentMessage, error) {
					if queueKind != "follow-up" || followUpDelivered {
						return []AgentMessage{}, nil
					}
					followUpDelivered = true
					return []AgentMessage{queuedMessage}, nil
				},
			}

			stream := AgentLoop(
				context.Background(),
				[]AgentMessage{createUserMessage("run")},
				&AgentContext{Messages: []AgentMessage{}, Tools: []*AgentTool{}},
				config,
				func(_ context.Context, _ *Model, transcript *TranscriptContext, _ *SimpleStreamOptions, emit AssistantMessageEventSink) (*AssistantMessage, error) {
					providerCalls++
					if providerCalls == 2 {
						secondRequestUsers = append(secondRequestUsers, userTextsOf(transcript.Messages)...)
					}
					emit(&AssistantDoneEvent{
						Reason:  StopReasonStop,
						Message: createAssistantMessage([]AssistantContent{text("done")}, ""),
					})
					return nil, nil
				},
			)
			mustResult(t, stream)

			expectEqual(t, providerCalls, 2)
			expectEqual(t, finishCalls, 2)
			if !slices.Contains(secondRequestUsers, queueKind) {
				t.Errorf("second request users %v missing %s", secondRequestUsers, queueKind)
			}
		})
	}

	t.Run("prepares the initial request after pending messages and can replace request state", func(t *testing.T) {
		replacementModel := createModel()
		replacementModel.ID = "replacement"
		replacementModel.Name = "replacement"
		canonicalMessage := createUserMessage("canonical projection")
		steeringMessage := createUserMessage("steering")
		completedMessages := []AgentMessage{}
		steeringDelivered := false
		prepareCalls := 0
		config := &AgentLoopConfig{
			Model:        createModel(),
			ConvertToLlm: identityConverter,
			GetSteeringMessages: func() ([]AgentMessage, error) {
				if steeringDelivered {
					return []AgentMessage{}, nil
				}
				steeringDelivered = true
				return []AgentMessage{steeringMessage}, nil
			},
			PrepareRequest: func(_ context.Context, request *PrepareRequestContext) (*AgentRequestUpdate, error) {
				prepareCalls++
				if !containsMessage(completedMessages, AgentMessage(steeringMessage)) {
					t.Errorf("completed messages do not contain steering message")
				}
				if !containsMessage(request.Context.Messages, AgentMessage(steeringMessage)) {
					t.Errorf("request context does not contain steering message")
				}
				replacement := *request.Context
				replacement.Messages = []AgentMessage{canonicalMessage}
				return &AgentRequestUpdate{
					Context:       &replacement,
					Model:         replacementModel,
					ThinkingLevel: ThinkingHigh,
				}, nil
			},
		}

		_, err := RunAgentLoop(
			context.Background(),
			[]AgentMessage{createUserMessage("prompt")},
			&AgentContext{Messages: []AgentMessage{}, Tools: []*AgentTool{}},
			config,
			func(event AgentEvent) error {
				if end, ok := event.(*MessageEndEvent); ok {
					completedMessages = append(completedMessages, end.Message)
				}
				return nil
			},
			func(_ context.Context, model *Model, transcript *TranscriptContext, options *SimpleStreamOptions, emit AssistantMessageEventSink) (*AssistantMessage, error) {
				if model != replacementModel {
					t.Errorf("stream model is not the replacement model")
				}
				expectEqual(t, transcript.Messages, []Message{canonicalMessage})
				expectEqual(t, options.Reasoning, ThinkingHigh)
				emit(&AssistantDoneEvent{
					Reason:  StopReasonStop,
					Message: createAssistantMessage([]AssistantContent{text("done")}, ""),
				})
				return nil, nil
			},
		)
		if err != nil {
			t.Fatalf("RunAgentLoop error: %v", err)
		}

		expectEqual(t, prepareCalls, 1)
	})

	t.Run("does not poll steering after prepareRequest", func(t *testing.T) {
		queued := []AgentMessage{}
		lateSteering := createUserMessage("late steering")
		requestIncludedSteering := []bool{}
		requestPreparations := 0
		steeringPolls := 0
		config := &AgentLoopConfig{
			Model:        createModel(),
			ConvertToLlm: identityConverter,
			GetSteeringMessages: func() ([]AgentMessage, error) {
				steeringPolls++
				drained := queued
				queued = []AgentMessage{}
				return drained, nil
			},
			PrepareRequest: func(context.Context, *PrepareRequestContext) (*AgentRequestUpdate, error) {
				requestPreparations++
				if requestPreparations == 1 {
					queued = append(queued, lateSteering)
				}
				return nil, nil
			},
		}

		stream := AgentLoop(
			context.Background(),
			[]AgentMessage{createUserMessage("run")},
			&AgentContext{Messages: []AgentMessage{}, Tools: []*AgentTool{}},
			config,
			func(_ context.Context, _ *Model, transcript *TranscriptContext, _ *SimpleStreamOptions, emit AssistantMessageEventSink) (*AssistantMessage, error) {
				requestIncludedSteering = append(requestIncludedSteering, containsMessage(transcript.Messages, Message(lateSteering)))
				emit(&AssistantDoneEvent{
					Reason:  StopReasonStop,
					Message: createAssistantMessage([]AssistantContent{text("done")}, ""),
				})
				return nil, nil
			},
		)
		mustResult(t, stream)

		expectEqual(t, requestIncludedSteering, []bool{false, true})
		expectEqual(t, requestPreparations, 2)
		// Startup, post-turn delivery, then the final natural-stop check.
		expectEqual(t, steeringPolls, 3)
	})

	t.Run("should use prepareNextTurn snapshot before continuing", func(t *testing.T) {
		tool := &AgentTool{
			Tool:  Tool{Name: "echo", Description: "Echo tool", Parameters: valueSchema()},
			Label: "Echo",
			Execute: func(_ context.Context, _ string, params any, _ AgentToolUpdateCallback) (*AgentToolResult, error) {
				value := paramValue(params).(string)
				return &AgentToolResult{
					Content: []TextOrImageContent{text("echoed: " + value)},
					Details: map[string]any{"value": value},
				}, nil
			},
		}
		agentContext := &AgentContext{
			Messages: []AgentMessage{},
			Tools:    []*AgentTool{tool},
		}
		convertedSecondTurnHasUpdate := false
		prepareCalls := 0
		prepared := false
		config := &AgentLoopConfig{
			Model:        createModel(),
			ConvertToLlm: identityConverter,
			PrepareNextTurn: func(turn *PrepareNextTurnContext) (*AgentLoopTurnUpdate, error) {
				prepareCalls++
				if prepared {
					return nil, nil
				}
				prepared = true
				return &AgentLoopTurnUpdate{
					Context: &AgentContext{
						Messages: slices.Clone(turn.Context.Messages),
						Tools:    turn.Context.Tools,
					},
					Messages: []AgentMessage{&SystemMessage{Content: TextString("updated guidance"), Timestamp: 1}},
				}, nil
			},
		}

		llmCalls := 0
		stream := AgentLoop(context.Background(), []AgentMessage{createUserMessage("echo something")}, agentContext, config, func(_ context.Context, _ *Model, transcript *TranscriptContext, _ *SimpleStreamOptions, emit AssistantMessageEventSink) (*AssistantMessage, error) {
			llmCalls++
			if llmCalls == 2 {
				for _, message := range transcript.Messages {
					if system, ok := message.(*SystemMessage); ok && system.Content == TextString("updated guidance") {
						convertedSecondTurnHasUpdate = true
					}
				}
			}
			if llmCalls == 1 {
				emit(&AssistantDoneEvent{
					Reason: StopReasonToolUse,
					Message: createAssistantMessage(
						[]AssistantContent{toolCall("tool-1", "echo", map[string]any{"value": "hello"})},
						StopReasonToolUse,
					),
				})
			} else {
				emit(&AssistantDoneEvent{
					Reason:  StopReasonStop,
					Message: createAssistantMessage([]AssistantContent{text("done")}, ""),
				})
			}
			return nil, nil
		})

		collect(t, stream)

		expectEqual(t, llmCalls, 2)
		expectEqual(t, prepareCalls, 1)
		expectEqual(t, convertedSecondTurnHasUpdate, true)
	})

	t.Run("picks up steering queued during prepareNextTurn before the next request", func(t *testing.T) {
		tool := &AgentTool{
			Tool:  Tool{Name: "noop", Description: "Noop tool", Parameters: objectSchema(map[string]*jsonschema.Schema{})},
			Label: "Noop",
			Execute: func(context.Context, string, any, AgentToolUpdateCallback) (*AgentToolResult, error) {
				return &AgentToolResult{Content: []TextOrImageContent{text("done")}, Details: nil}, nil
			},
		}
		queued := []AgentMessage{}
		lateSteering := createUserMessage("late steering")
		providerCalls := 0
		secondRequestIncludedSteering := false
		config := &AgentLoopConfig{
			Model:        createModel(),
			ConvertToLlm: identityConverter,
			PrepareNextTurn: func(*PrepareNextTurnContext) (*AgentLoopTurnUpdate, error) {
				queued = append(queued, lateSteering)
				return nil, nil
			},
			GetSteeringMessages: func() ([]AgentMessage, error) {
				drained := queued
				queued = []AgentMessage{}
				return drained, nil
			},
		}

		stream := AgentLoop(
			context.Background(),
			[]AgentMessage{createUserMessage("run")},
			&AgentContext{Messages: []AgentMessage{}, Tools: []*AgentTool{tool}},
			config,
			func(_ context.Context, _ *Model, transcript *TranscriptContext, _ *SimpleStreamOptions, emit AssistantMessageEventSink) (*AssistantMessage, error) {
				providerCalls++
				if providerCalls == 2 {
					secondRequestIncludedSteering = containsMessage(transcript.Messages, Message(lateSteering))
				}
				if providerCalls == 1 {
					message := createAssistantMessage([]AssistantContent{toolCall("tool-1", "noop", map[string]any{})}, StopReasonToolUse)
					emit(&AssistantDoneEvent{Reason: StopReasonToolUse, Message: message})
				} else {
					message := createAssistantMessage([]AssistantContent{text("done")}, "")
					emit(&AssistantDoneEvent{Reason: StopReasonStop, Message: message})
				}
				return nil, nil
			},
		)
		mustResult(t, stream)

		expectEqual(t, providerCalls, 2)
		expectEqual(t, secondRequestIncludedSteering, true)
	})

	t.Run("action:end receives finalized turn context and stops before queue polling", func(t *testing.T) {
		executed := []string{}
		tool := &AgentTool{
			Tool:  Tool{Name: "echo", Description: "Echo tool", Parameters: valueSchema()},
			Label: "Echo",
			Execute: func(_ context.Context, _ string, params any, _ AgentToolUpdateCallback) (*AgentToolResult, error) {
				value := paramValue(params).(string)
				executed = append(executed, value)
				return &AgentToolResult{
					Content: []TextOrImageContent{text("echoed: " + value)},
					Details: map[string]any{"value": value},
				}, nil
			},
		}

		agentContext := &AgentContext{
			Messages: []AgentMessage{},
			Tools:    []*AgentTool{tool},
		}

		steeringPolls := 0
		followUpPolls := 0
		callbackToolResultIDs := []string{}
		callbackContextRoles := []string{}
		config := &AgentLoopConfig{
			Model:        createModel(),
			ConvertToLlm: identityConverter,
			FinishTurn: func(_ context.Context, turn *AgentTurnContext) (*AgentTurnDecision, error) {
				expectEqual(t, turn.Message.Role(), "assistant")
				callbackToolResultIDs = []string{}
				for _, result := range turn.ToolResults {
					callbackToolResultIDs = append(callbackToolResultIDs, result.ToolCallID)
				}
				callbackContextRoles = messageRoles(turn.Context.Messages)
				return &AgentTurnDecision{Action: AgentTurnEnd}, nil
			},
			GetSteeringMessages: func() ([]AgentMessage, error) {
				steeringPolls++
				return []AgentMessage{}, nil
			},
			GetFollowUpMessages: func() ([]AgentMessage, error) {
				followUpPolls++
				return []AgentMessage{createUserMessage("follow up should stay queued")}, nil
			},
		}

		llmCalls := 0
		stream := AgentLoop(context.Background(), []AgentMessage{createUserMessage("echo something")}, agentContext, config, func(_ context.Context, _ *Model, _ *TranscriptContext, _ *SimpleStreamOptions, emit AssistantMessageEventSink) (*AssistantMessage, error) {
			llmCalls++
			if llmCalls == 1 {
				message := createAssistantMessage(
					[]AssistantContent{toolCall("tool-1", "echo", map[string]any{"value": "hello"})},
					StopReasonToolUse,
				)
				emit(&AssistantDoneEvent{Reason: StopReasonToolUse, Message: message})
			} else {
				emit(&AssistantDoneEvent{
					Reason:  StopReasonStop,
					Message: createAssistantMessage([]AssistantContent{text("should not run")}, ""),
				})
			}
			return nil, nil
		})

		events := collect(t, stream)

		messages := mustResult(t, stream)
		expectEqual(t, llmCalls, 1)
		expectEqual(t, executed, []string{"hello"})
		expectEqual(t, steeringPolls, 1)
		expectEqual(t, followUpPolls, 0)
		expectEqual(t, callbackToolResultIDs, []string{"tool-1"})
		expectEqual(t, callbackContextRoles, []string{"system", "user", "assistant", "toolResult"})
		// The context declares no tools, so the loop announces the loadout with a system message.
		expectEqual(t, messageRoles(messages), []string{"system", "user", "assistant", "toolResult"})
		expectEqual(t, eventTypes(events), []string{
			"agent_start",
			"turn_start",
			"message_start",
			"message_end",
			"message_start",
			"message_end",
			"message_start",
			"message_end",
			"tool_execution_start",
			"tool_execution_end",
			"message_start",
			"message_end",
			"turn_end",
			"agent_end",
		})
	})

	t.Run("should stop after a tool batch when every tool result sets terminate=true", func(t *testing.T) {
		tool := &AgentTool{
			Tool:  Tool{Name: "echo", Description: "Echo tool", Parameters: valueSchema()},
			Label: "Echo",
			Execute: func(_ context.Context, _ string, params any, _ AgentToolUpdateCallback) (*AgentToolResult, error) {
				value := paramValue(params).(string)
				return &AgentToolResult{
					Content:   []TextOrImageContent{text("echoed: " + value)},
					Details:   map[string]any{"value": value},
					Terminate: true,
				}, nil
			},
		}

		agentContext := &AgentContext{
			Messages: []AgentMessage{},
			Tools:    []*AgentTool{tool},
		}

		config := &AgentLoopConfig{
			Model:        createModel(),
			ConvertToLlm: identityConverter,
		}

		llmCalls := 0
		stream := AgentLoop(context.Background(), []AgentMessage{createUserMessage("echo something")}, agentContext, config, func(_ context.Context, _ *Model, _ *TranscriptContext, _ *SimpleStreamOptions, emit AssistantMessageEventSink) (*AssistantMessage, error) {
			llmCalls++
			message := createAssistantMessage(
				[]AssistantContent{toolCall("tool-1", "echo", map[string]any{"value": "hello"})},
				StopReasonToolUse,
			)
			emit(&AssistantDoneEvent{Reason: StopReasonToolUse, Message: message})
			return nil, nil
		})

		events := collect(t, stream)

		messages := mustResult(t, stream)
		expectEqual(t, llmCalls, 1)
		expectEqual(t, messageRoles(messages), []string{"system", "user", "assistant", "toolResult"})
		turnEnds := 0
		for _, event := range events {
			if event.Type() == "turn_end" {
				turnEnds++
			}
		}
		expectEqual(t, turnEnds, 1)
	})

	t.Run("should stop after a blocked tool call when beforeToolCall sets terminate=true", func(t *testing.T) {
		executed := false
		tool := &AgentTool{
			Tool:  Tool{Name: "echo", Description: "Echo tool", Parameters: valueSchema()},
			Label: "Echo",
			Execute: func(context.Context, string, any, AgentToolUpdateCallback) (*AgentToolResult, error) {
				executed = true
				return &AgentToolResult{
					Content: []TextOrImageContent{text("should not execute")},
					Details: map[string]any{"value": "unexpected"},
				}, nil
			},
		}
		agentContext := &AgentContext{
			Messages: []AgentMessage{},
			Tools:    []*AgentTool{tool},
		}
		config := &AgentLoopConfig{
			Model:        createModel(),
			ConvertToLlm: identityConverter,
		}
		config.BeforeToolCall = func(context.Context, *BeforeToolCallContext) (*BeforeToolCallResult, error) {
			return &BeforeToolCallResult{Block: true, Reason: "Blocked by policy", Terminate: true}, nil
		}

		llmCalls := 0
		stream := AgentLoop(context.Background(), []AgentMessage{createUserMessage("echo something")}, agentContext, config, func(_ context.Context, _ *Model, _ *TranscriptContext, _ *SimpleStreamOptions, emit AssistantMessageEventSink) (*AssistantMessage, error) {
			llmCalls++
			if llmCalls == 1 {
				message := createAssistantMessage(
					[]AssistantContent{toolCall("tool-1", "echo", map[string]any{"value": "hello"})},
					StopReasonToolUse,
				)
				emit(&AssistantDoneEvent{Reason: StopReasonToolUse, Message: message})
			} else {
				message := createAssistantMessage([]AssistantContent{text("should not run")}, "")
				emit(&AssistantDoneEvent{Reason: StopReasonStop, Message: message})
			}
			return nil, nil
		})

		collect(t, stream)

		messages := mustResult(t, stream)
		var toolResult *ToolResultMessage
		for _, message := range messages {
			if result, ok := message.(*ToolResultMessage); ok {
				toolResult = result
				break
			}
		}
		expectEqual(t, executed, false)
		expectEqual(t, llmCalls, 1)
		if toolResult == nil {
			t.Fatalf("missing tool result")
		}
		expectEqual(t, toolResult.IsError, true)
		found := false
		for _, content := range toolResult.Content {
			if reflect.DeepEqual(content, TextOrImageContent(text("Blocked by policy"))) {
				found = true
			}
		}
		if !found {
			t.Errorf("tool result content %#v missing blocked text", toolResult.Content)
		}
	})

	t.Run("should continue after a mixed batch with one terminating blocked call", func(t *testing.T) {
		var executedMu sync.Mutex
		executed := []string{}
		tool := &AgentTool{
			Tool:  Tool{Name: "echo", Description: "Echo tool", Parameters: valueSchema()},
			Label: "Echo",
			Execute: func(_ context.Context, _ string, params any, _ AgentToolUpdateCallback) (*AgentToolResult, error) {
				value := paramValue(params).(string)
				executedMu.Lock()
				executed = append(executed, value)
				executedMu.Unlock()
				return &AgentToolResult{
					Content: []TextOrImageContent{text("echoed: " + value)},
					Details: map[string]any{"value": value},
				}, nil
			},
		}
		agentContext := &AgentContext{
			Messages: []AgentMessage{},
			Tools:    []*AgentTool{tool},
		}
		config := &AgentLoopConfig{
			Model:         createModel(),
			ConvertToLlm:  identityConverter,
			ToolExecution: ToolExecutionParallel,
		}
		config.BeforeToolCall = func(_ context.Context, toolContext *BeforeToolCallContext) (*BeforeToolCallResult, error) {
			value := paramValue(toolContext.Args)
			if value == "first" {
				return &BeforeToolCallResult{Block: true, Reason: "Blocked first", Terminate: true}, nil
			}
			return nil, nil
		}

		llmCalls := 0
		stream := AgentLoop(context.Background(), []AgentMessage{createUserMessage("echo both")}, agentContext, config, func(_ context.Context, _ *Model, _ *TranscriptContext, _ *SimpleStreamOptions, emit AssistantMessageEventSink) (*AssistantMessage, error) {
			llmCalls++
			if llmCalls == 1 {
				message := createAssistantMessage(
					[]AssistantContent{
						toolCall("tool-1", "echo", map[string]any{"value": "first"}),
						toolCall("tool-2", "echo", map[string]any{"value": "second"}),
					},
					StopReasonToolUse,
				)
				emit(&AssistantDoneEvent{Reason: StopReasonToolUse, Message: message})
			} else {
				message := createAssistantMessage([]AssistantContent{text("done")}, "")
				emit(&AssistantDoneEvent{Reason: StopReasonStop, Message: message})
			}
			return nil, nil
		})

		collect(t, stream)

		expectEqual(t, executed, []string{"second"})
		expectEqual(t, llmCalls, 2)
	})

	t.Run("should continue after parallel tool calls when not all tool results terminate", func(t *testing.T) {
		tool := &AgentTool{
			Tool:  Tool{Name: "echo", Description: "Echo tool", Parameters: valueSchema()},
			Label: "Echo",
			Execute: func(_ context.Context, _ string, params any, _ AgentToolUpdateCallback) (*AgentToolResult, error) {
				value := paramValue(params).(string)
				return &AgentToolResult{
					Content:   []TextOrImageContent{text("echoed: " + value)},
					Details:   map[string]any{"value": value},
					Terminate: value == "first",
				}, nil
			},
		}

		agentContext := &AgentContext{
			Messages: []AgentMessage{},
			Tools:    []*AgentTool{tool},
		}

		config := &AgentLoopConfig{
			Model:         createModel(),
			ConvertToLlm:  identityConverter,
			ToolExecution: ToolExecutionParallel,
		}

		callIndex := 0
		stream := AgentLoop(context.Background(), []AgentMessage{createUserMessage("echo both")}, agentContext, config, func(_ context.Context, _ *Model, _ *TranscriptContext, _ *SimpleStreamOptions, emit AssistantMessageEventSink) (*AssistantMessage, error) {
			if callIndex == 0 {
				message := createAssistantMessage(
					[]AssistantContent{
						toolCall("tool-1", "echo", map[string]any{"value": "first"}),
						toolCall("tool-2", "echo", map[string]any{"value": "second"}),
					},
					StopReasonToolUse,
				)
				emit(&AssistantDoneEvent{Reason: StopReasonToolUse, Message: message})
			} else {
				message := createAssistantMessage([]AssistantContent{text("done")}, "")
				emit(&AssistantDoneEvent{Reason: StopReasonStop, Message: message})
			}
			callIndex++
			return nil, nil
		})

		collect(t, stream)

		messages := mustResult(t, stream)
		expectEqual(t, callIndex, 2)
		expectEqual(t, messageRoles(messages), []string{
			"system",
			"user",
			"assistant",
			"toolResult",
			"toolResult",
			"assistant",
		})
	})

	t.Run("should allow afterToolCall to mark a tool batch as terminating", func(t *testing.T) {
		tool := &AgentTool{
			Tool:  Tool{Name: "echo", Description: "Echo tool", Parameters: valueSchema()},
			Label: "Echo",
			Execute: func(_ context.Context, _ string, params any, _ AgentToolUpdateCallback) (*AgentToolResult, error) {
				value := paramValue(params).(string)
				return &AgentToolResult{
					Content: []TextOrImageContent{text("echoed: " + value)},
					Details: map[string]any{"value": value},
				}, nil
			},
		}

		agentContext := &AgentContext{
			Messages: []AgentMessage{},
			Tools:    []*AgentTool{tool},
		}

		config := &AgentLoopConfig{
			Model:        createModel(),
			ConvertToLlm: identityConverter,
		}
		config.AfterToolCall = func(context.Context, *AfterToolCallContext) (*AfterToolCallResult, error) {
			return &AfterToolCallResult{Terminate: boolPtr(true)}, nil
		}

		llmCalls := 0
		stream := AgentLoop(context.Background(), []AgentMessage{createUserMessage("echo something")}, agentContext, config, func(_ context.Context, _ *Model, _ *TranscriptContext, _ *SimpleStreamOptions, emit AssistantMessageEventSink) (*AssistantMessage, error) {
			llmCalls++
			message := createAssistantMessage(
				[]AssistantContent{toolCall("tool-1", "echo", map[string]any{"value": "hello"})},
				StopReasonToolUse,
			)
			emit(&AssistantDoneEvent{Reason: StopReasonToolUse, Message: message})
			return nil, nil
		})

		collect(t, stream)

		expectEqual(t, llmCalls, 1)
	})
}

// customNotification 对应测试中的 CustomNotification 自定义消息。
type customNotification struct {
	Text      string
	Timestamp int64
}

func (*customNotification) Role() string { return "notification" }

// customMessage 对应测试中的 CustomMessage 自定义消息。
type customMessage struct {
	Text      string
	Timestamp int64
}

func (*customMessage) Role() string { return "custom" }

func TestAgentLoopContinueWithAgentMessage(t *testing.T) {
	t.Run("should throw when context has no messages", func(t *testing.T) {
		agentContext := &AgentContext{
			Messages: []AgentMessage{},
			Tools:    []*AgentTool{},
		}

		config := &AgentLoopConfig{
			Model:        createModel(),
			ConvertToLlm: identityConverter,
		}

		_, err := AgentLoopContinue(context.Background(), agentContext, config, func(context.Context, *Model, *TranscriptContext, *SimpleStreamOptions, AssistantMessageEventSink) (*AssistantMessage, error) {
			return nil, errors.New("Unexpected stream call")
		})
		if err == nil || !strings.Contains(err.Error(), "Cannot continue: no messages in context") {
			t.Errorf("error = %v, want Cannot continue: no messages in context", err)
		}
	})

	t.Run("should continue from existing context without emitting user message events", func(t *testing.T) {
		userMessage := createUserMessage("Hello")

		agentContext := &AgentContext{
			Messages: []AgentMessage{userMessage},
			Tools:    []*AgentTool{},
		}

		config := &AgentLoopConfig{
			Model:        createModel(),
			ConvertToLlm: identityConverter,
		}

		streamFn := func(_ context.Context, _ *Model, _ *TranscriptContext, _ *SimpleStreamOptions, emit AssistantMessageEventSink) (*AssistantMessage, error) {
			message := createAssistantMessage([]AssistantContent{text("Response")}, "")
			emit(&AssistantDoneEvent{Reason: StopReasonStop, Message: message})
			return nil, nil
		}

		stream, err := AgentLoopContinue(context.Background(), agentContext, config, streamFn)
		if err != nil {
			t.Fatalf("AgentLoopContinue error: %v", err)
		}
		events := collect(t, stream)
		messages := mustResult(t, stream)

		// Should only return the new assistant message (not the existing user message)
		expectEqual(t, len(messages), 1)
		expectEqual(t, messages[0].Role(), "assistant")

		// Should NOT have user message events (that's the key difference from agentLoop)
		messageEndEvents := []*MessageEndEvent{}
		for _, event := range events {
			if end, ok := event.(*MessageEndEvent); ok {
				messageEndEvents = append(messageEndEvents, end)
			}
		}
		expectEqual(t, len(messageEndEvents), 1)
		expectEqual(t, messageEndEvents[0].Message.Role(), "assistant")
	})

	t.Run("should allow custom message types as last message (caller responsibility)", func(t *testing.T) {
		// Custom message that will be converted to user message by convertToLlm
		custom := &customMessage{
			Text:      "Hook content",
			Timestamp: time.Now().UnixMilli(),
		}

		agentContext := &AgentContext{
			Messages: []AgentMessage{custom},
			Tools:    []*AgentTool{},
		}

		config := &AgentLoopConfig{
			Model: createModel(),
			ConvertToLlm: func(messages []AgentMessage) ([]Message, error) {
				// Convert custom to user message
				converted := []Message{}
				for _, message := range messages {
					mapped := message
					if customValue, ok := message.(*customMessage); ok {
						mapped = &UserMessage{
							Content:   TextString(customValue.Text),
							Timestamp: customValue.Timestamp,
						}
					}
					switch mapped.Role() {
					case "user", "assistant", "toolResult":
						converted = append(converted, mapped.(Message))
					}
				}
				return converted, nil
			},
		}

		streamFn := func(_ context.Context, _ *Model, _ *TranscriptContext, _ *SimpleStreamOptions, emit AssistantMessageEventSink) (*AssistantMessage, error) {
			message := createAssistantMessage([]AssistantContent{text("Response to custom message")}, "")
			emit(&AssistantDoneEvent{Reason: StopReasonStop, Message: message})
			return nil, nil
		}

		// Should not throw - the custom message will be converted to user message
		stream, err := AgentLoopContinue(context.Background(), agentContext, config, streamFn)
		if err != nil {
			t.Fatalf("AgentLoopContinue error: %v", err)
		}

		collect(t, stream)

		messages := mustResult(t, stream)
		expectEqual(t, len(messages), 1)
		expectEqual(t, messages[0].Role(), "assistant")
	})
}

func TestRunToolCall(t *testing.T) {
	echoSchema := valueSchema()
	echo := &AgentTool{
		Tool:         Tool{Name: "echo", Description: "Echo tool", Parameters: echoSchema},
		Label:        "Echo",
		OutputSchema: valueSchema(),
		Execute: func(_ context.Context, _ string, params any, onUpdate AgentToolUpdateCallback) (*AgentToolResult, error) {
			if onUpdate != nil {
				onUpdate(&AgentToolResult{Content: []TextOrImageContent{text("partial")}, Details: map[string]any{}})
			}
			value := paramValue(params).(string)
			return &AgentToolResult{
				Content:           []TextOrImageContent{text(value)},
				Details:           map[string]any{},
				StructuredContent: map[string]any{"value": value},
			}, nil
		},
	}
	failing := &AgentTool{
		Tool:  Tool{Name: "failing", Description: "Returns an error result", Parameters: objectSchema(map[string]*jsonschema.Schema{})},
		Label: "Failing",
		Execute: func(context.Context, string, any, AgentToolUpdateCallback) (*AgentToolResult, error) {
			return &AgentToolResult{Content: []TextOrImageContent{text("bad")}, Details: map[string]any{"partial": true}, IsError: true}, nil
		},
	}
	assistantMessage := createAssistantMessage([]AssistantContent{}, "")
	call := func(id string, name string, args map[string]any) *AgentToolCall {
		return &AgentToolCall{ID: id, Name: name, Arguments: args}
	}

	t.Run("validates, runs the hooks, and reports failures as error outcomes", func(t *testing.T) {
		hookCalls := []string{}
		updates := []*AgentToolResult{}
		options := &RunToolCallOptions{
			Tools:            []*AgentTool{echo, failing},
			AssistantMessage: assistantMessage,
			Context:          &AgentContext{Messages: []AgentMessage{}},
			OnUpdate: func(partial *AgentToolResult) error {
				updates = append(updates, partial)
				return nil
			},
		}
		options.BeforeToolCall = func(_ context.Context, toolContext *BeforeToolCallContext) (*BeforeToolCallResult, error) {
			hookCalls = append(hookCalls, "before "+toolContext.ToolCall.ID)
			if args, ok := toolContext.Args.(map[string]any); ok && args["value"] == "blocked" {
				return &BeforeToolCallResult{Block: true, Reason: "nope"}, nil
			}
			return nil, nil
		}
		options.AfterToolCall = func(_ context.Context, toolContext *AfterToolCallContext) (*AfterToolCallResult, error) {
			hookCalls = append(hookCalls, "after "+toolContext.ToolCall.ID)
			return nil, nil
		}
		run := func(toolCall *AgentToolCall) *AgentToolCallOutcome {
			t.Helper()
			outcome, err := RunToolCall(context.Background(), toolCall, options)
			if err != nil {
				t.Fatalf("RunToolCall error: %v", err)
			}
			return outcome
		}

		outcomeA := run(call("a", "echo", map[string]any{"value": "a"}))
		expectEqual(t, outcomeA.ToolCall.ID, "a")
		expectEqual(t, outcomeA.Result.StructuredContent, map[string]any{"value": "a"})
		expectEqual(t, outcomeA.IsError, false)
		outcomeB := run(call("b", "echo", map[string]any{"value": map[string]any{"nested": true}}))
		expectEqual(t, outcomeB.IsError, true)
		outcomeC := run(call("c", "echo", map[string]any{"value": "blocked"}))
		expectEqual(t, outcomeC.Result.Content, []TextOrImageContent{text("nope")})
		expectEqual(t, outcomeC.IsError, true)
		outcomeD := run(call("d", "missing", map[string]any{}))
		expectEqual(t, outcomeD.Result.Content, []TextOrImageContent{text("Tool missing not found")})
		expectEqual(t, outcomeD.IsError, true)
		// Error results keep their details.
		outcomeE := run(call("e", "failing", map[string]any{}))
		expectEqual(t, outcomeE.Result.Details, map[string]any{"partial": true})
		expectEqual(t, outcomeE.IsError, true)
		expectEqual(t, updates, []*AgentToolResult{{Content: []TextOrImageContent{text("partial")}, Details: map[string]any{}}})
		// Validation failures and unknown tools never reach the hooks; blocked calls skip afterToolCall.
		expectEqual(t, hookCalls, []string{"before a", "after a", "before c", "before e", "after e"})
	})

	t.Run("lets afterToolCall replace structured content and drops it when only content is replaced", func(t *testing.T) {
		redacted := []TextOrImageContent{text("redacted")}
		results := []*AfterToolCallResult{
			{Content: redacted},
			{StructuredContent: map[string]any{"value": "replaced"}},
			{Content: redacted, StructuredContent: map[string]any{"value": "both"}},
			{Details: map[string]any{"note": "kept"}},
		}
		seen := []any{}
		for _, afterResult := range results {
			options := &RunToolCallOptions{
				Tools:            []*AgentTool{echo},
				AssistantMessage: assistantMessage,
				Context:          &AgentContext{Messages: []AgentMessage{}},
			}
			options.AfterToolCall = func(context.Context, *AfterToolCallContext) (*AfterToolCallResult, error) {
				return afterResult, nil
			}
			outcome, err := RunToolCall(context.Background(), call("x", "echo", map[string]any{"value": "original"}), options)
			if err != nil {
				t.Fatalf("RunToolCall error: %v", err)
			}
			seen = append(seen, outcome.Result.StructuredContent)
		}
		expectEqual(t, seen, []any{nil, map[string]any{"value": "replaced"}, map[string]any{"value": "both"}, map[string]any{"value": "original"}})
	})
}
