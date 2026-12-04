package agentcore_test

// port: packages/agent/test/agent.test.ts

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/jsonschema-go/jsonschema"

	. "arkloop/services/worker/internal/agentcore"
)

// port: agent.test.ts createUserMessage
func createUserMessage(text string) *UserMessage {
	return &UserMessage{Content: TextString(text), Timestamp: time.Now().UnixMilli()}
}

// port: agent.test.ts createAssistantMessage
func createAssistantMessage(text string) *AssistantMessage {
	return &AssistantMessage{
		Content:    []AssistantContent{&TextContent{Text: text}},
		API:        "openai-responses",
		Provider:   "openai",
		Model:      "mock",
		Usage:      Usage{},
		StopReason: StopReasonStop,
		Timestamp:  time.Now().UnixMilli(),
	}
}

func emptyObjectSchema() *jsonschema.Schema {
	return &jsonschema.Schema{Type: "object", Properties: map[string]*jsonschema.Schema{}}
}

// port: agent.test.ts createTool
func createTool(name string) *AgentTool {
	return &AgentTool{
		Tool:  Tool{Name: name, Description: name + " tool", Parameters: emptyObjectSchema()},
		Label: name,
		Execute: func(context.Context, string, any, AgentToolUpdateCallback) (*AgentToolResult, error) {
			return &AgentToolResult{Content: []TextOrImageContent{&TextContent{Text: name}}, Details: map[string]any{}}, nil
		},
	}
}

// port: agent.test.ts createAssistantToolUseMessage
func createAssistantToolUseMessage(content []*ToolCall) *AssistantMessage {
	blocks := make([]AssistantContent, 0, len(content))
	for _, call := range content {
		blocks = append(blocks, call)
	}
	return &AssistantMessage{
		Content:    blocks,
		API:        "openai-responses",
		Provider:   "openai",
		Model:      "mock",
		Usage:      Usage{},
		StopReason: StopReasonToolUse,
		Timestamp:  time.Now().UnixMilli(),
	}
}

// port: agent.test.ts unusedStreamFunction
func unusedStreamFunction(context.Context, *Model, *TranscriptContext, *SimpleStreamOptions, AssistantMessageEventSink) (*AssistantMessage, error) {
	return nil, errors.New("Unexpected stream call")
}

// doneStream 对应测试中反复出现的“微任务里 push 一个 done 事件”的 streamFn。
func doneStream(text string) StreamFn {
	return func(_ context.Context, _ *Model, _ *TranscriptContext, _ *SimpleStreamOptions, emit AssistantMessageEventSink) (*AssistantMessage, error) {
		emit(&AssistantDoneEvent{Reason: StopReasonStop, Message: createAssistantMessage(text)})
		return nil, nil
	}
}

// abortableStream 对应 start 后轮询 signal、中止时 push aborted error 的 streamFn。
func abortableStream(started chan<- struct{}) StreamFn {
	return func(ctx context.Context, _ *Model, _ *TranscriptContext, _ *SimpleStreamOptions, emit AssistantMessageEventSink) (*AssistantMessage, error) {
		emit(&AssistantStartEvent{Partial: createAssistantMessage("")})
		if started != nil {
			close(started)
		}
		<-ctx.Done()
		emit(&AssistantErrorEvent{Reason: StopReasonAborted, Error: createAssistantMessage("Aborted")})
		return nil, nil
	}
}

// userStringContents 对应 flatMap 出 string content 的 user 消息。
func userStringContents(messages []Message) []string {
	contents := []string{}
	for _, message := range messages {
		if user, ok := message.(*UserMessage); ok {
			if content, ok := user.Content.(TextString); ok {
				contents = append(contents, string(content))
			}
		}
	}
	return contents
}

// requestRecorder 在运行 goroutine 中记录每次 provider 请求看到的 user 文本。
type requestRecorder struct {
	mu       sync.Mutex
	requests [][]string
}

func (r *requestRecorder) record(transcript *TranscriptContext) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.requests = append(r.requests, userStringContents(transcript.Messages))
}

func (r *requestRecorder) snapshot() [][]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.requests)
}

// eventRecorder 收集 listener 收到的事件，listener 运行在 run goroutine 上。
type eventRecorder struct {
	mu     sync.Mutex
	events []AgentEvent
}

func (r *eventRecorder) push(event AgentEvent) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, event)
}

func (r *eventRecorder) snapshot() []AgentEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.events)
}

func mustNewAgent(t *testing.T, options *AgentOptions) *Agent {
	t.Helper()
	agent, err := NewAgent(options)
	if err != nil {
		t.Fatalf("NewAgent error: %v", err)
	}
	return agent
}

func mustPrompt(t *testing.T, agent *Agent, input any) {
	t.Helper()
	if err := agent.Prompt(input); err != nil {
		t.Fatalf("Prompt error: %v", err)
	}
}

func mustContinue(t *testing.T, agent *Agent) {
	t.Helper()
	if err := agent.Continue(); err != nil {
		t.Fatalf("Continue error: %v", err)
	}
}

func expectEqual(t *testing.T, got any, want any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %#v, want %#v", got, want)
	}
}

// expectJSONEqual 用于含 schema 的结构比较：schema 在声明里经 JSON 克隆。
func expectJSONEqual(t *testing.T, got any, want any) {
	t.Helper()
	gotJSON, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("marshal got: %v", err)
	}
	wantJSON, err := json.Marshal(want)
	if err != nil {
		t.Fatalf("marshal want: %v", err)
	}
	if string(gotJSON) != string(wantJSON) {
		t.Errorf("got %s, want %s", gotJSON, wantJSON)
	}
}

func roles(messages []AgentMessage) []string {
	result := make([]string, 0, len(messages))
	for _, message := range messages {
		result = append(result, message.Role())
	}
	return result
}

func toolNames(tools []*Tool) []string {
	names := make([]string, 0, len(tools))
	for _, tool := range tools {
		names = append(names, tool.Name)
	}
	return names
}

func countEvents(events []AgentEvent, eventType string) int {
	count := 0
	for _, event := range events {
		if event.Type() == eventType {
			count++
		}
	}
	return count
}

// promptAsync 在 goroutine 中运行 Prompt，对应不 await 的 prompt Promise。
func promptAsync(agent *Agent, input any) <-chan error {
	done := make(chan error, 1)
	go func() { done <- agent.Prompt(input) }()
	return done
}

// getModel 的模型目录未移植，这里只保留测试用到的标识字段。
func catalogModel(provider string, id string) *Model {
	return &Model{ID: id, Name: id, Provider: ProviderId(provider)}
}

func TestAgent(t *testing.T) {
	t.Run("uses the configured default when a legacy caller omits streamFn", func(t *testing.T) {
		calls := 0
		SetDefaultStreamFn(func(_ context.Context, _ *Model, _ *TranscriptContext, _ *SimpleStreamOptions, emit AssistantMessageEventSink) (*AssistantMessage, error) {
			calls++
			emit(&AssistantDoneEvent{Reason: StopReasonStop, Message: createAssistantMessage("fallback")})
			return nil, nil
		})
		defer SetDefaultStreamFn(nil)

		agent := mustNewAgent(t, &AgentOptions{})
		mustPrompt(t, agent, "Hello")
		expectEqual(t, calls, 1)
	})

	t.Run("should create an agent instance with default state", func(t *testing.T) {
		agent := mustNewAgent(t, &AgentOptions{StreamFn: unusedStreamFunction})

		if agent.State() == nil {
			t.Fatalf("state is nil")
		}
		if agent.State().Model() == nil {
			t.Errorf("model is nil")
		}
		expectEqual(t, agent.State().ThinkingLevel(), ThinkingOff)
		expectEqual(t, agent.State().Tools(), []*AgentTool{})
		expectEqual(t, agent.State().Messages(), []AgentMessage{})
		expectEqual(t, agent.State().IsStreaming(), false)
		expectEqual(t, agent.State().StreamingMessage(), nil)
		expectEqual(t, agent.State().PendingToolCalls(), map[string]struct{}{})
		expectEqual(t, agent.State().ErrorMessage(), "")
	})

	t.Run("should create an agent instance with custom initial state", func(t *testing.T) {
		customModel := catalogModel("openai", "gpt-4o-mini")
		agent := mustNewAgent(t, &AgentOptions{
			StreamFn: unusedStreamFunction,
			InitialState: &AgentInitialState{
				SystemPrompt:  "You are a helpful assistant.",
				Model:         customModel,
				ThinkingLevel: ThinkingLow,
			},
		})

		expectEqual(t, agent.State().Messages(), []AgentMessage{
			&SystemMessage{Content: TextString("You are a helpful assistant."), Timestamp: 0},
		})
		if agent.State().Model() != customModel {
			t.Errorf("model is not the custom model")
		}
		expectEqual(t, agent.State().ThinkingLevel(), ThinkingLow)
	})

	t.Run("converts initial prompt and tools into transcript state", func(t *testing.T) {
		tool := &AgentTool{
			Tool:  Tool{Name: "echo", Description: "Echo input", Parameters: emptyObjectSchema()},
			Label: "Echo",
			Execute: func(context.Context, string, any, AgentToolUpdateCallback) (*AgentToolResult, error) {
				return &AgentToolResult{Content: []TextOrImageContent{&TextContent{Text: "echo"}}, Details: map[string]any{}}, nil
			},
		}
		agent := mustNewAgent(t, &AgentOptions{
			InitialState: &AgentInitialState{SystemPrompt: "You are helpful.", Tools: []*AgentTool{tool}},
			StreamFn:     unusedStreamFunction,
		})

		initial, ok := agent.State().Messages()[0].(*SystemMessage)
		if !ok {
			t.Fatalf("expected initial system message")
		}
		expectEqual(t, initial.Content, SystemContent(TextString("You are helpful.")))
		expectEqual(t, toolNames(initial.ToolsAdded), []string{"echo"})
	})

	t.Run("declares tool loadout changes to the model before the next request", func(t *testing.T) {
		first := createTool("first")
		second := createTool("second")
		requests := [][]string{}
		agent := mustNewAgent(t, &AgentOptions{
			InitialState: &AgentInitialState{SystemPrompt: "You are helpful.", Tools: []*AgentTool{first}},
			StreamFn: func(_ context.Context, _ *Model, transcript *TranscriptContext, _ *SimpleStreamOptions, emit AssistantMessageEventSink) (*AssistantMessage, error) {
				request := []string{}
				for _, message := range transcript.Messages {
					system, ok := message.(*SystemMessage)
					if !ok {
						continue
					}
					removed := []string{}
					for _, tool := range system.ToolsRemoved {
						removed = append(removed, tool.Name)
					}
					request = append(request,
						"+"+strings.Join(toolNames(system.ToolsAdded), ","),
						"-"+strings.Join(removed, ","),
					)
				}
				requests = append(requests, request)
				emit(&AssistantDoneEvent{Reason: StopReasonStop, Message: createAssistantMessage("done")})
				return nil, nil
			},
		})

		mustPrompt(t, agent, "one")
		agent.State().SetTools([]*AgentTool{second})
		mustPrompt(t, agent, "two")
		mustPrompt(t, agent, "three")

		expectEqual(t, requests, [][]string{
			{"+first", "-"},
			{"+first", "-", "+second", "-first"},
			{"+first", "-", "+second", "-first"},
		})
		var update *SystemMessage
		for _, message := range agent.State().Messages() {
			if system, ok := message.(*SystemMessage); ok && system.ToolsRemoved != nil {
				update = system
				break
			}
		}
		if update == nil {
			t.Fatalf("missing tool update message")
		}
		if update.Timestamp == 0 {
			t.Errorf("update timestamp should be set")
		}
		expectJSONEqual(t, update, &SystemMessage{
			Content:      TextString(""),
			ToolsAdded:   []*Tool{{Name: "second", Description: "second tool", Parameters: emptyObjectSchema()}},
			ToolsRemoved: []ToolReference{{Name: "first"}},
			Timestamp:    update.Timestamp,
		})
		// not.toHaveProperty("execute")：ToolsAdded 元素类型是 *Tool，不携带 Execute，由类型系统保证。
		if _, ok := agent.State().Messages()[0].(*SystemMessage); !ok {
			t.Fatalf("expected initial system message")
		}
	})

	t.Run("merges tool changes into a pending system message", func(t *testing.T) {
		tool := &AgentTool{
			Tool:  Tool{Name: "echo", Description: "Echo input", Parameters: emptyObjectSchema()},
			Label: "Echo",
			Execute: func(context.Context, string, any, AgentToolUpdateCallback) (*AgentToolResult, error) {
				return &AgentToolResult{Content: []TextOrImageContent{&TextContent{Text: "echo"}}, Details: map[string]any{}}, nil
			},
		}
		agent := mustNewAgent(t, &AgentOptions{
			InitialState: &AgentInitialState{SystemPrompt: "You are helpful."},
			StreamFn: func(_ context.Context, _ *Model, transcript *TranscriptContext, _ *SimpleStreamOptions, emit AssistantMessageEventSink) (*AssistantMessage, error) {
				systemCount := 0
				for _, message := range transcript.Messages {
					if message.Role() == "system" {
						systemCount++
					}
				}
				expectEqual(t, systemCount, 2)
				emit(&AssistantDoneEvent{Reason: StopReasonStop, Message: createAssistantMessage("done")})
				return nil, nil
			},
		})

		skills := "<skills>x</skills>"
		agent.State().SetTools([]*AgentTool{tool})
		mustPrompt(t, agent, []AgentMessage{
			&SystemMessage{Content: TextString(""), Sections: Sections{{Name: "skills", Value: &skills}}, Timestamp: 1},
			&UserMessage{Content: TextString("hi"), Timestamp: 2},
		})

		expectJSONEqual(t, agent.State().Messages()[1], &SystemMessage{
			Content:    TextString(""),
			Sections:   Sections{{Name: "skills", Value: &skills}},
			ToolsAdded: []*Tool{{Name: "echo", Description: "Echo input", Parameters: emptyObjectSchema()}},
			Timestamp:  1,
		})
	})

	t.Run("rewrites pending tool declarations to match the executable set", func(t *testing.T) {
		agent := mustNewAgent(t, &AgentOptions{
			InitialState: &AgentInitialState{SystemPrompt: "You are helpful.", Tools: []*AgentTool{createTool("first")}},
			StreamFn:     doneStream("done"),
		})

		// The pending message claims to add `second` and remove `first`, but the executable
		// set still has `first` and lacks `second`: the executable set wins.
		note := "<note>x</note>"
		mustPrompt(t, agent, []AgentMessage{
			&SystemMessage{
				Content:      TextString(""),
				Sections:     Sections{{Name: "note", Value: &note}},
				ToolsAdded:   []*Tool{ToToolDeclaration(&createTool("second").Tool)},
				ToolsRemoved: []ToolReference{{Name: "first"}},
				Timestamp:    1,
			},
			&UserMessage{Content: TextString("hi"), Timestamp: 2},
		})

		expectEqual(t, agent.State().Messages()[1], AgentMessage(&SystemMessage{
			Content:   TextString(""),
			Sections:  Sections{{Name: "note", Value: &note}},
			Timestamp: 1,
		}))
		current := GetCurrentSystemMessage(agent.State().Messages())
		if current == nil {
			t.Fatalf("missing current system message")
		}
		expectEqual(t, toolNames(current.ToolsAdded), []string{"first"})
	})

	t.Run("restores the transcript baseline when reset", func(t *testing.T) {
		tool := &AgentTool{
			Tool:  Tool{Name: "echo", Description: "Echo input", Parameters: emptyObjectSchema()},
			Label: "Echo",
			Execute: func(context.Context, string, any, AgentToolUpdateCallback) (*AgentToolResult, error) {
				return &AgentToolResult{Content: []TextOrImageContent{&TextContent{Text: "echo"}}, Details: map[string]any{}}, nil
			},
		}
		agent := mustNewAgent(t, &AgentOptions{
			InitialState: &AgentInitialState{
				SystemPrompt: "You are helpful.",
				Tools:        []*AgentTool{tool},
				Messages:     []AgentMessage{&UserMessage{Content: TextString("old"), Timestamp: 1}},
			},
			StreamFn: unusedStreamFunction,
		})

		if err := agent.Reset(); err != nil {
			t.Fatalf("Reset error: %v", err)
		}

		expectEqual(t, len(agent.State().Messages()), 1)
		initial, ok := agent.State().Messages()[0].(*SystemMessage)
		if !ok {
			t.Fatalf("expected initial system message")
		}
		expectEqual(t, initial.Content, SystemContent(TextString("You are helpful.")))
		expectEqual(t, toolNames(initial.ToolsAdded), []string{"echo"})
	})

	t.Run("should subscribe to events", func(t *testing.T) {
		agent := mustNewAgent(t, &AgentOptions{StreamFn: unusedStreamFunction})

		eventCount := 0
		unsubscribe := agent.Subscribe(func(context.Context, AgentEvent) error {
			eventCount++
			return nil
		})

		// No initial event on subscribe
		expectEqual(t, eventCount, 0)

		// State mutators don't emit events
		agent.State().SetThinkingLevel(ThinkingLow)
		expectEqual(t, eventCount, 0)
		expectEqual(t, agent.State().ThinkingLevel(), ThinkingLow)

		// Unsubscribe should work
		unsubscribe()
		agent.State().SetThinkingLevel(ThinkingHigh)
		expectEqual(t, eventCount, 0) // Should not increase
	})

	t.Run("emits full lifecycle events for thrown run failures", func(t *testing.T) {
		agent := mustNewAgent(t, &AgentOptions{
			StreamFn: func(context.Context, *Model, *TranscriptContext, *SimpleStreamOptions, AssistantMessageEventSink) (*AssistantMessage, error) {
				return nil, errors.New("provider exploded")
			},
		})
		events := []string{}
		agent.Subscribe(func(_ context.Context, event AgentEvent) error {
			events = append(events, event.Type())
			return nil
		})

		mustPrompt(t, agent, "hello")

		expectEqual(t, events, []string{
			"agent_start",
			"turn_start",
			"message_start",
			"message_end",
			"message_start",
			"message_end",
			"turn_end",
			"agent_end",
		})
		messages := agent.State().Messages()
		lastMessage, ok := messages[len(messages)-1].(*AssistantMessage)
		if !ok {
			t.Fatalf("Expected assistant message")
		}
		expectEqual(t, lastMessage.StopReason, StopReasonError)
		expectEqual(t, lastMessage.ErrorMessage, "provider exploded")
		expectEqual(t, agent.State().ErrorMessage(), "provider exploded")
	})

	t.Run("should await async subscribers before prompt resolves", func(t *testing.T) {
		barrier := make(chan struct{})
		agent := mustNewAgent(t, &AgentOptions{StreamFn: doneStream("ok")})

		var mu sync.Mutex
		listenerFinished := false
		agent.Subscribe(func(_ context.Context, event AgentEvent) error {
			if event.Type() == "agent_end" {
				<-barrier
				mu.Lock()
				listenerFinished = true
				mu.Unlock()
			}
			return nil
		})

		promptDone := promptAsync(agent, "hello")

		time.Sleep(10 * time.Millisecond)
		select {
		case <-promptDone:
			t.Fatalf("prompt resolved before listener finished")
		default:
		}
		mu.Lock()
		expectEqual(t, listenerFinished, false)
		mu.Unlock()
		expectEqual(t, agent.State().IsStreaming(), true)

		close(barrier)
		if err := <-promptDone; err != nil {
			t.Fatalf("Prompt error: %v", err)
		}

		mu.Lock()
		expectEqual(t, listenerFinished, true)
		mu.Unlock()
		expectEqual(t, agent.State().IsStreaming(), false)
	})

	t.Run("waitForIdle should wait for async subscribers", func(t *testing.T) {
		barrier := make(chan struct{})
		started := make(chan struct{})
		agent := mustNewAgent(t, &AgentOptions{
			StreamFn: func(ctx context.Context, model *Model, transcript *TranscriptContext, options *SimpleStreamOptions, emit AssistantMessageEventSink) (*AssistantMessage, error) {
				close(started)
				return doneStream("ok")(ctx, model, transcript, options, emit)
			},
		})

		agent.Subscribe(func(_ context.Context, event AgentEvent) error {
			if end, ok := event.(*MessageEndEvent); ok && end.Message.Role() == "assistant" {
				<-barrier
			}
			return nil
		})

		promptDone := promptAsync(agent, "hello")
		// Go 的 Prompt 在 goroutine 中启动，先等 run 进入 streamFn，再调用 WaitForIdle。
		<-started
		idleDone := make(chan struct{})
		go func() {
			agent.WaitForIdle()
			close(idleDone)
		}()

		time.Sleep(10 * time.Millisecond)
		select {
		case <-idleDone:
			t.Fatalf("waitForIdle resolved before listener finished")
		default:
		}
		expectEqual(t, agent.State().IsStreaming(), true)

		close(barrier)
		if err := <-promptDone; err != nil {
			t.Fatalf("Prompt error: %v", err)
		}
		<-idleDone

		expectEqual(t, agent.State().IsStreaming(), false)
	})

	t.Run("should pass the active abort signal to subscribers", func(t *testing.T) {
		var mu sync.Mutex
		var receivedSignal context.Context
		agent := mustNewAgent(t, &AgentOptions{StreamFn: abortableStream(nil)})

		agent.Subscribe(func(ctx context.Context, event AgentEvent) error {
			if event.Type() == "agent_start" {
				mu.Lock()
				receivedSignal = ctx
				mu.Unlock()
			}
			return nil
		})

		promptDone := promptAsync(agent, "hello")
		time.Sleep(10 * time.Millisecond)

		mu.Lock()
		signal := receivedSignal
		mu.Unlock()
		if signal == nil {
			t.Fatalf("listener did not receive a signal")
		}
		expectEqual(t, signal.Err(), nil)

		agent.Abort()
		if err := <-promptDone; err != nil {
			t.Fatalf("Prompt error: %v", err)
		}

		if signal.Err() == nil {
			t.Errorf("signal should be aborted")
		}
	})

	t.Run("should ignore tool updates after the tool execution settles", func(t *testing.T) {
		var delayedUpdate AgentToolUpdateCallback
		events := &eventRecorder{}
		tool := &AgentTool{
			Tool:  Tool{Name: "delayed_tool", Description: "Captures progress callbacks", Parameters: emptyObjectSchema()},
			Label: "Delayed Tool",
			Execute: func(_ context.Context, _ string, _ any, onUpdate AgentToolUpdateCallback) (*AgentToolResult, error) {
				delayedUpdate = onUpdate
				if onUpdate != nil {
					onUpdate(&AgentToolResult{
						Content: []TextOrImageContent{&TextContent{Text: "running"}},
						Details: map[string]any{"status": "running"},
					})
				}
				return &AgentToolResult{
					Content:   []TextOrImageContent{&TextContent{Text: "ok"}},
					Details:   map[string]any{"status": "done"},
					Terminate: true,
				}, nil
			},
		}
		agent := mustNewAgent(t, &AgentOptions{
			InitialState: &AgentInitialState{Tools: []*AgentTool{tool}},
			StreamFn: func(_ context.Context, _ *Model, _ *TranscriptContext, _ *SimpleStreamOptions, emit AssistantMessageEventSink) (*AssistantMessage, error) {
				emit(&AssistantDoneEvent{
					Reason: StopReasonToolUse,
					Message: createAssistantToolUseMessage([]*ToolCall{
						{ID: "call-1", Name: "delayed_tool", Arguments: map[string]any{}},
					}),
				})
				return nil, nil
			},
		})
		agent.Subscribe(func(_ context.Context, event AgentEvent) error {
			events.push(event)
			return nil
		})

		// 源码同时断言没有 unhandledRejection；Go 中对应为迟到的 update 不 panic、不产生错误。
		mustPrompt(t, agent, "run tool")
		eventCountAfterPrompt := len(events.snapshot())

		if delayedUpdate != nil {
			delayedUpdate(&AgentToolResult{
				Content: []TextOrImageContent{&TextContent{Text: "late"}},
				Details: map[string]any{"status": "late"},
			})
		}
		time.Sleep(0)

		expectEqual(t, countEvents(events.snapshot(), "tool_execution_update"), 1)
		expectEqual(t, len(events.snapshot()), eventCountAfterPrompt)
	})

	t.Run("should ignore a settled parallel tool update while another tool is still running", func(t *testing.T) {
		slowStarted := make(chan struct{})
		settledToolEnded := make(chan struct{})
		releaseSlow := make(chan struct{})
		var updateMu sync.Mutex
		var settledToolUpdate AgentToolUpdateCallback
		events := &eventRecorder{}
		settledTool := &AgentTool{
			Tool:  Tool{Name: "settled_tool", Description: "Captures progress callbacks", Parameters: emptyObjectSchema()},
			Label: "Settled Tool",
			Execute: func(_ context.Context, _ string, _ any, onUpdate AgentToolUpdateCallback) (*AgentToolResult, error) {
				updateMu.Lock()
				settledToolUpdate = onUpdate
				updateMu.Unlock()
				return &AgentToolResult{
					Content:   []TextOrImageContent{&TextContent{Text: "done"}},
					Details:   map[string]any{"status": "done"},
					Terminate: true,
				}, nil
			},
		}
		slowTool := &AgentTool{
			Tool:  Tool{Name: "slow_tool", Description: "Keeps the agent run active", Parameters: emptyObjectSchema()},
			Label: "Slow Tool",
			Execute: func(context.Context, string, any, AgentToolUpdateCallback) (*AgentToolResult, error) {
				close(slowStarted)
				<-releaseSlow
				return &AgentToolResult{
					Content:   []TextOrImageContent{&TextContent{Text: "done"}},
					Details:   map[string]any{"status": "done"},
					Terminate: true,
				}, nil
			},
		}
		agent := mustNewAgent(t, &AgentOptions{
			InitialState: &AgentInitialState{Tools: []*AgentTool{settledTool, slowTool}},
			StreamFn: func(_ context.Context, _ *Model, _ *TranscriptContext, _ *SimpleStreamOptions, emit AssistantMessageEventSink) (*AssistantMessage, error) {
				emit(&AssistantDoneEvent{
					Reason: StopReasonToolUse,
					Message: createAssistantToolUseMessage([]*ToolCall{
						{ID: "call-1", Name: "settled_tool", Arguments: map[string]any{}},
						{ID: "call-2", Name: "slow_tool", Arguments: map[string]any{}},
					}),
				})
				return nil, nil
			},
		})
		agent.Subscribe(func(_ context.Context, event AgentEvent) error {
			events.push(event)
			if end, ok := event.(*ToolExecutionEndEvent); ok && end.ToolCallID == "call-1" {
				close(settledToolEnded)
			}
			return nil
		})

		promptDone := promptAsync(agent, "run tools")
		<-slowStarted
		<-settledToolEnded
		eventCountBeforeLateUpdate := len(events.snapshot())

		updateMu.Lock()
		update := settledToolUpdate
		updateMu.Unlock()
		if update != nil {
			update(&AgentToolResult{
				Content: []TextOrImageContent{&TextContent{Text: "late"}},
				Details: map[string]any{"status": "late"},
			})
		}
		time.Sleep(0)
		expectEqual(t, len(events.snapshot()), eventCountBeforeLateUpdate)

		close(releaseSlow)
		if err := <-promptDone; err != nil {
			t.Fatalf("Prompt error: %v", err)
		}
		expectEqual(t, countEvents(events.snapshot(), "tool_execution_update"), 0)
	})

	t.Run("should update state with mutators", func(t *testing.T) {
		agent := mustNewAgent(t, &AgentOptions{StreamFn: unusedStreamFunction})

		// Test setModel
		newModel := catalogModel("google", "gemini-2.5-flash")
		agent.State().SetModel(newModel)
		if agent.State().Model() != newModel {
			t.Errorf("model is not the new model")
		}

		// Test setThinkingLevel
		agent.State().SetThinkingLevel(ThinkingHigh)
		expectEqual(t, agent.State().ThinkingLevel(), ThinkingHigh)

		// Test setTools
		tools := []*AgentTool{{Tool: Tool{Name: "test", Description: "test tool"}}}
		agent.State().SetTools(tools)
		expectEqual(t, agent.State().Tools(), tools)
		if &agent.State().Tools()[0] == &tools[0] {
			t.Errorf("tools should be a copy")
		}

		// Test replaceMessages
		messages := []AgentMessage{&UserMessage{Content: TextString("Hello"), Timestamp: time.Now().UnixMilli()}}
		agent.State().SetMessages(messages)
		expectEqual(t, agent.State().Messages(), messages)
		if &agent.State().Messages()[0] == &messages[0] {
			t.Errorf("messages should be a copy")
		}

		// Test appendMessage
		// 源码直接对 getter 返回的数组 push；Go 切片 append 不回写，改为读取、追加、再赋值。
		newMessage := &AssistantMessage{Content: []AssistantContent{&TextContent{Text: "Hi"}}}
		agent.State().SetMessages(append(agent.State().Messages(), newMessage))
		expectEqual(t, len(agent.State().Messages()), 2)
		if agent.State().Messages()[1] != AgentMessage(newMessage) {
			t.Errorf("appended message identity changed")
		}

		// Test clearMessages
		agent.State().SetMessages([]AgentMessage{})
		expectEqual(t, agent.State().Messages(), []AgentMessage{})
	})

	t.Run("should support steering message queue", func(t *testing.T) {
		agent := mustNewAgent(t, &AgentOptions{StreamFn: unusedStreamFunction})

		message := &UserMessage{Content: TextString("Steering message"), Timestamp: time.Now().UnixMilli()}
		agent.Steer(message)

		// The message is queued but not yet in state.messages
		for _, existing := range agent.State().Messages() {
			if reflect.DeepEqual(existing, AgentMessage(message)) {
				t.Errorf("steering message should not be in state messages")
			}
		}
	})

	t.Run("should support follow-up message queue", func(t *testing.T) {
		agent := mustNewAgent(t, &AgentOptions{StreamFn: unusedStreamFunction})

		message := &UserMessage{Content: TextString("Follow-up message"), Timestamp: time.Now().UnixMilli()}
		agent.FollowUp(message)

		// The message is queued but not yet in state.messages
		for _, existing := range agent.State().Messages() {
			if reflect.DeepEqual(existing, AgentMessage(message)) {
				t.Errorf("follow-up message should not be in state messages")
			}
		}
	})

	t.Run("should handle abort controller", func(t *testing.T) {
		agent := mustNewAgent(t, &AgentOptions{StreamFn: unusedStreamFunction})

		// Should not panic even if nothing is running
		agent.Abort()
	})

	t.Run("should reject reset while processing without corrupting the transcript", func(t *testing.T) {
		streamStarted := make(chan struct{})
		releaseResponse := make(chan struct{})
		agent := mustNewAgent(t, &AgentOptions{
			StreamFn: func(_ context.Context, _ *Model, _ *TranscriptContext, _ *SimpleStreamOptions, emit AssistantMessageEventSink) (*AssistantMessage, error) {
				emit(&AssistantStartEvent{Partial: createAssistantMessage("")})
				close(streamStarted)
				<-releaseResponse
				emit(&AssistantDoneEvent{Reason: StopReasonStop, Message: createAssistantMessage("Done")})
				return nil, nil
			},
		})

		promptDone := promptAsync(agent, "Hello")
		<-streamStarted

		func() {
			defer func() {
				close(releaseResponse)
				if err := <-promptDone; err != nil {
					t.Fatalf("Prompt error: %v", err)
				}
			}()
			expectEqual(t, agent.State().IsStreaming(), true)
			expectEqual(t, roles(agent.State().Messages()), []string{"user"})
			err := agent.Reset()
			if err == nil || !strings.Contains(err.Error(), "Agent is already processing. Wait for completion before resetting.") {
				t.Errorf("Reset error = %v", err)
			}
			expectEqual(t, agent.State().IsStreaming(), true)
			expectEqual(t, roles(agent.State().Messages()), []string{"user"})
		}()

		expectEqual(t, agent.State().IsStreaming(), false)
		expectEqual(t, roles(agent.State().Messages()), []string{"user", "assistant"})
	})

	t.Run("should throw when prompt() called while streaming", func(t *testing.T) {
		agent := mustNewAgent(t, &AgentOptions{
			// Use a stream function that responds to abort
			StreamFn: abortableStream(nil),
		})

		// Start first prompt (don't await, it will block until abort)
		firstPrompt := promptAsync(agent, "First message")

		// Wait a tick for isStreaming to be set
		time.Sleep(10 * time.Millisecond)
		expectEqual(t, agent.State().IsStreaming(), true)

		// Second prompt should reject
		err := agent.Prompt("Second message")
		if err == nil || !strings.Contains(err.Error(), "Agent is already processing a prompt. Use steer() or followUp() to queue messages, or wait for completion.") {
			t.Errorf("second Prompt error = %v", err)
		}

		// Cleanup - abort to stop the stream
		agent.Abort()
		<-firstPrompt // Ignore abort error
	})

	t.Run("should throw when continue() called while streaming", func(t *testing.T) {
		agent := mustNewAgent(t, &AgentOptions{StreamFn: abortableStream(nil)})

		// Start first prompt
		firstPrompt := promptAsync(agent, "First message")
		time.Sleep(10 * time.Millisecond)
		expectEqual(t, agent.State().IsStreaming(), true)

		// continue() should reject
		err := agent.Continue()
		if err == nil || !strings.Contains(err.Error(), "Agent is already processing. Wait for completion before continuing.") {
			t.Errorf("Continue error = %v", err)
		}

		// Cleanup
		agent.Abort()
		<-firstPrompt
	})

	t.Run("continue() should process queued follow-up messages after an assistant turn", func(t *testing.T) {
		agent := mustNewAgent(t, &AgentOptions{StreamFn: doneStream("Processed")})

		agent.State().SetMessages([]AgentMessage{
			&UserMessage{
				Content:   UserBlocks{&TextContent{Text: "Initial"}},
				Timestamp: time.Now().UnixMilli() - 10,
			},
			createAssistantMessage("Initial response"),
		})

		agent.FollowUp(&UserMessage{
			Content:   UserBlocks{&TextContent{Text: "Queued follow-up"}},
			Timestamp: time.Now().UnixMilli(),
		})

		mustContinue(t, agent)

		hasQueuedFollowUp := false
		for _, message := range agent.State().Messages() {
			user, ok := message.(*UserMessage)
			if !ok {
				continue
			}
			switch content := user.Content.(type) {
			case TextString:
				if content == "Queued follow-up" {
					hasQueuedFollowUp = true
				}
			case UserBlocks:
				for _, part := range content {
					if textPart, ok := part.(*TextContent); ok && textPart.Text == "Queued follow-up" {
						hasQueuedFollowUp = true
					}
				}
			}
		}

		expectEqual(t, hasQueuedFollowUp, true)
		messages := agent.State().Messages()
		expectEqual(t, messages[len(messages)-1].Role(), "assistant")
	})

	for _, testCase := range []struct {
		mode             QueueMode
		expectedRequests int
	}{
		{mode: QueueModeOneAtATime, expectedRequests: 2},
		{mode: QueueModeAll, expectedRequests: 1},
	} {
		t.Run("continue() keeps "+string(testCase.mode)+" steering semantics for assistant-tail fallback", func(t *testing.T) {
			requests := &requestRecorder{}
			agent := mustNewAgent(t, &AgentOptions{
				SteeringMode: testCase.mode,
				StreamFn: func(_ context.Context, _ *Model, transcript *TranscriptContext, _ *SimpleStreamOptions, emit AssistantMessageEventSink) (*AssistantMessage, error) {
					requests.record(transcript)
					emit(&AssistantDoneEvent{Reason: StopReasonStop, Message: createAssistantMessage("Processed")})
					return nil, nil
				},
			})
			agent.State().SetMessages([]AgentMessage{createUserMessage("Initial"), createAssistantMessage("Initial response")})
			agent.Steer(createUserMessage("Steering 1"))
			agent.Steer(createUserMessage("Steering 2"))

			mustContinue(t, agent)

			recorded := requests.snapshot()
			expectEqual(t, len(recorded), testCase.expectedRequests)
			expectContains(t, recorded[0], "Steering 1", true)
			if testCase.mode == QueueModeOneAtATime {
				expectContains(t, recorded[0], "Steering 2", false)
				expectContains(t, recorded[1], "Steering 2", true)
			} else {
				expectContains(t, recorded[0], "Steering 2", true)
			}
		})
	}

	t.Run("keeps legacy prepareNextTurn signal callback behavior", func(t *testing.T) {
		tool := &AgentTool{
			Tool:  Tool{Name: "noop", Description: "Noop tool", Parameters: emptyObjectSchema()},
			Label: "Noop",
			Execute: func(context.Context, string, any, AgentToolUpdateCallback) (*AgentToolResult, error) {
				return &AgentToolResult{Content: []TextOrImageContent{&TextContent{Text: "ok"}}, Details: map[string]any{}}, nil
			},
		}
		requestCount := 0
		sawAbortSignal := false
		agent := mustNewAgent(t, &AgentOptions{
			InitialState: &AgentInitialState{Tools: []*AgentTool{tool}},
			PrepareNextTurn: func(ctx context.Context) (*AgentLoopTurnUpdate, error) {
				sawAbortSignal = ctx != nil
				return nil, nil
			},
			StreamFn: func(_ context.Context, _ *Model, _ *TranscriptContext, _ *SimpleStreamOptions, emit AssistantMessageEventSink) (*AssistantMessage, error) {
				requestCount++
				if requestCount == 1 {
					message := createAssistantToolUseMessage([]*ToolCall{{ID: "tool-1", Name: "noop", Arguments: map[string]any{}}})
					emit(&AssistantDoneEvent{Reason: StopReasonToolUse, Message: message})
					return nil, nil
				}
				emit(&AssistantDoneEvent{Reason: StopReasonStop, Message: createAssistantMessage("done")})
				return nil, nil
			},
		})

		mustPrompt(t, agent, "start")

		expectEqual(t, requestCount, 2)
		expectEqual(t, sawAbortSignal, true)
	})

	t.Run("forwards finishTurn through AgentOptions with the active abort signal", func(t *testing.T) {
		tool := &AgentTool{
			Tool:  Tool{Name: "noop", Description: "Noop tool", Parameters: emptyObjectSchema()},
			Label: "Noop",
			Execute: func(context.Context, string, any, AgentToolUpdateCallback) (*AgentToolResult, error) {
				return &AgentToolResult{Content: []TextOrImageContent{&TextContent{Text: "tool complete"}}, Details: map[string]any{}}, nil
			},
		}
		requestCount := 0
		sawAbortSignal := false
		callbackContextRoles := []string{}
		agent := mustNewAgent(t, &AgentOptions{
			InitialState: &AgentInitialState{Tools: []*AgentTool{tool}},
			FinishTurn: func(ctx context.Context, turn *AgentTurnContext) (*AgentTurnDecision, error) {
				sawAbortSignal = ctx != nil
				callbackContextRoles = roles(turn.Context.Messages)
				return &AgentTurnDecision{Action: AgentTurnEnd}, nil
			},
			StreamFn: func(_ context.Context, _ *Model, _ *TranscriptContext, _ *SimpleStreamOptions, emit AssistantMessageEventSink) (*AssistantMessage, error) {
				requestCount++
				if requestCount == 1 {
					message := createAssistantToolUseMessage([]*ToolCall{{ID: "tool-1", Name: "noop", Arguments: map[string]any{}}})
					emit(&AssistantDoneEvent{Reason: StopReasonToolUse, Message: message})
					return nil, nil
				}
				emit(&AssistantDoneEvent{Reason: StopReasonStop, Message: createAssistantMessage("should not run")})
				return nil, nil
			},
		})

		mustPrompt(t, agent, "start")

		expectEqual(t, requestCount, 1)
		expectEqual(t, sawAbortSignal, true)
		expectEqual(t, callbackContextRoles, []string{"system", "user", "assistant", "toolResult"})
	})

	for _, testCase := range []struct {
		name     string
		messages []AgentMessage
	}{
		{name: "empty", messages: []AgentMessage{}},
		{name: "system-only", messages: []AgentMessage{&SystemMessage{Content: TextString("system only"), Timestamp: 1}}},
	} {
		t.Run("rejects a queued continuation from "+testCase.name+" context without draining queues", func(t *testing.T) {
			agent := mustNewAgent(t, &AgentOptions{
				InitialState: &AgentInitialState{Messages: testCase.messages},
				StreamFn:     unusedStreamFunction,
			})
			steering := createUserMessage("steering")
			followUp := createUserMessage("follow-up")
			agent.Steer(steering)
			agent.FollowUp(followUp)

			err := agent.Continue()
			if err == nil || !strings.Contains(err.Error(), "No messages to continue from") {
				t.Errorf("Continue error = %v", err)
			}
			expectEqual(t, agent.PeekQueuedMessages(), []AgentMessage{steering})
			agent.ClearSteeringQueue()
			expectEqual(t, agent.PeekQueuedMessages(), []AgentMessage{followUp})
		})
	}

	for _, testCase := range []struct {
		name     string
		messages []AgentMessage
	}{
		{
			name:     "user",
			messages: []AgentMessage{createUserMessage("existing user")},
		},
		{
			name: "toolResult",
			messages: []AgentMessage{
				createUserMessage("existing user"),
				createAssistantToolUseMessage([]*ToolCall{{ID: "call-1", Name: "noop", Arguments: map[string]any{}}}),
				&ToolResultMessage{
					ToolCallID: "call-1",
					ToolName:   "noop",
					Content:    []TextOrImageContent{&TextContent{Text: "done"}},
					IsError:    false,
					Timestamp:  1,
				},
			},
		},
	} {
		t.Run("defers follow-up input on the first continuation request from a "+testCase.name+" tail", func(t *testing.T) {
			requests := &requestRecorder{}
			agent := mustNewAgent(t, &AgentOptions{
				InitialState: &AgentInitialState{Messages: testCase.messages},
				StreamFn: func(_ context.Context, _ *Model, transcript *TranscriptContext, _ *SimpleStreamOptions, emit AssistantMessageEventSink) (*AssistantMessage, error) {
					requests.record(transcript)
					emit(&AssistantDoneEvent{Reason: StopReasonStop, Message: createAssistantMessage("done")})
					return nil, nil
				},
			})
			agent.FollowUp(createUserMessage("follow-up"))

			mustContinue(t, agent)

			recorded := requests.snapshot()
			expectEqual(t, len(recorded), 2)
			expectContains(t, recorded[0], "follow-up", false)
			expectContains(t, recorded[1], "follow-up", true)
		})
	}

	for _, testCase := range []struct {
		mode             QueueMode
		expectedRequests int
	}{
		{mode: QueueModeOneAtATime, expectedRequests: 2},
		{mode: QueueModeAll, expectedRequests: 1},
	} {
		t.Run("polls "+string(testCase.mode)+" steering at continuation startup", func(t *testing.T) {
			requests := &requestRecorder{}
			agent := mustNewAgent(t, &AgentOptions{
				InitialState: &AgentInitialState{Messages: []AgentMessage{createUserMessage("existing")}},
				SteeringMode: testCase.mode,
				StreamFn: func(_ context.Context, _ *Model, transcript *TranscriptContext, _ *SimpleStreamOptions, emit AssistantMessageEventSink) (*AssistantMessage, error) {
					requests.record(transcript)
					emit(&AssistantDoneEvent{Reason: StopReasonStop, Message: createAssistantMessage("done")})
					return nil, nil
				},
			})
			agent.Steer(createUserMessage("first"))
			agent.Steer(createUserMessage("second"))

			mustContinue(t, agent)

			recorded := requests.snapshot()
			expectEqual(t, len(recorded), testCase.expectedRequests)
			expectContains(t, recorded[0], "first", true)
			if testCase.mode == QueueModeOneAtATime {
				expectContains(t, recorded[0], "second", false)
				expectContains(t, recorded[1], "second", true)
			} else {
				expectContains(t, recorded[0], "second", true)
			}
		})
	}

	t.Run("keeps steering ahead of follow-up from a non-assistant continuation tail", func(t *testing.T) {
		requests := &requestRecorder{}
		agent := mustNewAgent(t, &AgentOptions{
			InitialState: &AgentInitialState{Messages: []AgentMessage{createUserMessage("existing")}},
			StreamFn: func(_ context.Context, _ *Model, transcript *TranscriptContext, _ *SimpleStreamOptions, emit AssistantMessageEventSink) (*AssistantMessage, error) {
				requests.record(transcript)
				emit(&AssistantDoneEvent{Reason: StopReasonStop, Message: createAssistantMessage("done")})
				return nil, nil
			},
		})
		agent.Steer(createUserMessage("steering"))
		agent.FollowUp(createUserMessage("follow-up"))

		mustContinue(t, agent)

		recorded := requests.snapshot()
		expectEqual(t, len(recorded), 2)
		expectContains(t, recorded[0], "steering", true)
		expectContains(t, recorded[0], "follow-up", false)
		expectContains(t, recorded[1], "follow-up", true)
	})

	for _, stopReason := range []StopReason{StopReasonError, StopReasonAborted} {
		t.Run("keeps queues on a "+string(stopReason)+" response even when finishTurn requests continuation", func(t *testing.T) {
			queuedDuringResponse := createUserMessage("steering")
			followUp := createUserMessage("follow-up")
			var agent *Agent
			agent = mustNewAgent(t, &AgentOptions{
				FinishTurn: func(context.Context, *AgentTurnContext) (*AgentTurnDecision, error) {
					return &AgentTurnDecision{Action: AgentTurnContinue}, nil
				},
				StreamFn: func(_ context.Context, _ *Model, _ *TranscriptContext, _ *SimpleStreamOptions, emit AssistantMessageEventSink) (*AssistantMessage, error) {
					failed := createAssistantMessage(string(stopReason))
					failed.StopReason = stopReason
					failed.ErrorMessage = string(stopReason)
					emit(&AssistantErrorEvent{Reason: stopReason, Error: failed})
					return nil, nil
				},
			})
			agent.FollowUp(followUp)
			agent.Subscribe(func(_ context.Context, event AgentEvent) error {
				if end, ok := event.(*MessageEndEvent); ok && end.Message.Role() == "assistant" {
					agent.Steer(queuedDuringResponse)
				}
				return nil
			})

			mustPrompt(t, agent, "start")

			expectEqual(t, agent.PeekQueuedMessages(), []AgentMessage{queuedDuringResponse})
			agent.ClearSteeringQueue()
			expectEqual(t, agent.PeekQueuedMessages(), []AgentMessage{followUp})
		})
	}

	t.Run("keeps queues when finishTurn ends the run", func(t *testing.T) {
		queuedDuringResponse := createUserMessage("steering")
		followUp := createUserMessage("follow-up")
		var agent *Agent
		agent = mustNewAgent(t, &AgentOptions{
			FinishTurn: func(context.Context, *AgentTurnContext) (*AgentTurnDecision, error) {
				return &AgentTurnDecision{Action: AgentTurnEnd}, nil
			},
			StreamFn: doneStream("done"),
		})
		agent.FollowUp(followUp)
		agent.Subscribe(func(_ context.Context, event AgentEvent) error {
			if end, ok := event.(*MessageEndEvent); ok && end.Message.Role() == "assistant" {
				agent.Steer(queuedDuringResponse)
			}
			return nil
		})

		mustPrompt(t, agent, "start")

		expectEqual(t, agent.PeekQueuedMessages(), []AgentMessage{queuedDuringResponse})
		agent.ClearSteeringQueue()
		expectEqual(t, agent.PeekQueuedMessages(), []AgentMessage{followUp})
	})

	t.Run("previews the next selected queued messages without consuming them", func(t *testing.T) {
		agent := mustNewAgent(t, &AgentOptions{
			SteeringMode: QueueModeOneAtATime,
			FollowUpMode: QueueModeAll,
			StreamFn:     unusedStreamFunction,
		})
		first := createUserMessage("first steering")
		second := createUserMessage("second steering")
		followUp := createUserMessage("follow-up")
		agent.Steer(first)
		agent.Steer(second)
		agent.FollowUp(followUp)

		expectEqual(t, agent.PeekQueuedMessages(), []AgentMessage{first})
		expectEqual(t, agent.PeekQueuedMessages(), []AgentMessage{first})
		agent.ClearSteeringQueue()
		expectEqual(t, agent.PeekQueuedMessages(), []AgentMessage{followUp})
	})

	t.Run("forwards provider stream event observers through AgentOptions", func(t *testing.T) {
		providerEvents := []any{}
		agent := mustNewAgent(t, &AgentOptions{
			OnProviderStreamEvent: func(data any, _ *Model) error {
				providerEvents = append(providerEvents, data)
				return nil
			},
			StreamFn: func(_ context.Context, model *Model, _ *TranscriptContext, options *SimpleStreamOptions, emit AssistantMessageEventSink) (*AssistantMessage, error) {
				if options != nil && options.OnProviderStreamEvent != nil {
					if err := options.OnProviderStreamEvent(map[string]any{"request_cost": 0.01}, model); err != nil {
						return nil, err
					}
				}
				emit(&AssistantDoneEvent{Reason: StopReasonStop, Message: createAssistantMessage("ok")})
				return nil, nil
			},
		})

		mustPrompt(t, agent, "hello")

		expectEqual(t, providerEvents, []any{map[string]any{"request_cost": 0.01}})
	})

	t.Run("forwards sessionId to streamFunction options", func(t *testing.T) {
		receivedSessionID := ""
		agent := mustNewAgent(t, &AgentOptions{
			SessionID: "session-abc",
			StreamFn: func(_ context.Context, _ *Model, _ *TranscriptContext, options *SimpleStreamOptions, emit AssistantMessageEventSink) (*AssistantMessage, error) {
				if options != nil {
					receivedSessionID = options.SessionID
				}
				emit(&AssistantDoneEvent{Reason: StopReasonStop, Message: createAssistantMessage("ok")})
				return nil, nil
			},
		})

		mustPrompt(t, agent, "hello")
		expectEqual(t, receivedSessionID, "session-abc")

		// Test setter
		agent.SessionID = "session-def"
		expectEqual(t, agent.SessionID, "session-def")

		mustPrompt(t, agent, "hello again")
		expectEqual(t, receivedSessionID, "session-def")
	})
}

func expectContains(t *testing.T, values []string, target string, want bool) {
	t.Helper()
	if slices.Contains(values, target) != want {
		t.Errorf("contains(%v, %q) = %v, want %v", values, target, !want, want)
	}
}
