package agent

import (
	"reflect"
	"testing"

	"arkloop/services/shared/messagecontent"
	"arkloop/services/worker/internal/agentcore"
	"arkloop/services/worker/internal/llm"
)

func TestCoreMessageCodecRegisteredRoundTripKeepsArkloopFields(t *testing.T) {
	phase := "commentary"
	outputTokens := int64(42)
	cacheControl := "ephemeral"
	messages := []llm.Message{
		{Role: "system", Content: []llm.ContentPart{{Type: "text", Text: "sys", CacheControl: &cacheControl, TrustSource: "system"}}},
		{Role: "user", Content: []llm.ContentPart{
			{Type: "text", Text: "look", TrustSource: "user"},
			{Type: "image", Data: []byte{1, 2, 3}, Attachment: &messagecontent.AttachmentRef{Key: "att/1", Filename: "a.png", MimeType: "image/png", Size: 3}},
			{Type: "file", Attachment: &messagecontent.AttachmentRef{Key: "att/2", Filename: "b.txt"}, ExtractedText: "body"},
		}},
		{
			Role:  "assistant",
			Phase: &phase,
			Content: []llm.ContentPart{
				{Type: "thinking", Text: "reason", Signature: "sig_1"},
				{Type: "redacted_thinking", Text: "opaque"},
				{Type: "text", Text: "calling"},
			},
			ToolCalls:    []llm.ToolCall{{ToolCallID: "call_1", ToolName: "echo", ArgumentsJSON: map[string]any{"text": "hi"}, DisplayDescription: "Echo"}},
			OutputTokens: &outputTokens,
		},
		toolResultMessage(llm.StreamToolResult{
			ToolCallID:         "call_1",
			ToolName:           "echo",
			DisplayDescription: "Echo",
			ResultJSON:         map[string]any{"text": "hi"},
			ContentParts:       []llm.ContentPart{{Type: "image", Data: []byte{9}, Attachment: &messagecontent.AttachmentRef{Key: "tool/1", MimeType: "image/png"}}},
		}),
	}

	codec := newCoreMessageCodec(nil)
	agentMessages := codec.toAgentMessages(messages)
	transcript := make([]agentcore.Message, 0, len(agentMessages))
	for _, message := range agentMessages {
		transcript = append(transcript, message.(agentcore.Message))
	}
	if got := codec.toLLMMessages(transcript); !reflect.DeepEqual(got, messages) {
		t.Fatalf("llm -> agentcore -> llm changed messages\nwant %#v\ngot  %#v", messages, got)
	}
}

func TestCoreMessageCodecStructuralRoundTripFromAgentcore(t *testing.T) {
	envelope := toolResultMessage(llm.StreamToolResult{
		ToolCallID: "call_1",
		ToolName:   "echo",
		Error:      &llm.GatewayError{ErrorClass: "tool.execution_failed", Message: "boom"},
	})
	messages := []agentcore.Message{
		&agentcore.SystemMessage{Content: agentcore.TextString("sys")},
		&agentcore.UserMessage{Content: agentcore.UserBlocks{
			&agentcore.TextContent{Text: "look"},
			&agentcore.ImageContent{Data: "AQID", MimeType: "image/png"},
		}},
		&agentcore.AssistantMessage{
			Content: []agentcore.AssistantContent{
				&agentcore.ThinkingContent{Thinking: "reason", ThinkingSignature: "sig_1"},
				&agentcore.ThinkingContent{ThinkingSignature: "opaque", Redacted: true},
				&agentcore.TextContent{Text: "calling", TextSignature: "msg_1"},
				&agentcore.ToolCall{ID: "call_1", Name: "echo", Arguments: map[string]any{"text": "hi"}},
			},
			Usage:      agentcore.Usage{Output: 7},
			StopReason: agentcore.StopReasonToolUse,
		},
		&agentcore.ToolResultMessage{
			ToolCallID: "call_1",
			ToolName:   "echo",
			Content: []agentcore.TextOrImageContent{
				&agentcore.TextContent{Text: envelope.Content[0].Text},
				&agentcore.ImageContent{Data: "CQ==", MimeType: "image/png"},
			},
			IsError: true,
		},
	}

	codec := newCoreMessageCodec(nil)
	for _, message := range messages {
		converted, ok := codec.llmMessageFromAgent(message)
		if !ok {
			t.Fatalf("message %T was dropped", message)
		}
		if back := agentMessageFromLLM(converted); !reflect.DeepEqual(back, message) {
			t.Fatalf("agentcore -> llm -> agentcore changed %T\nwant %#v\ngot  %#v", message, message, back)
		}
	}
}

func TestCoreMessageCodecStructuralRoundTripFromLLM(t *testing.T) {
	outputTokens := int64(7)
	messages := []llm.Message{
		{Role: "system", Content: []llm.ContentPart{{Type: "text", Text: "sys"}}},
		{Role: "user", Content: []llm.ContentPart{
			{Type: "text", Text: "look"},
			{Type: "image", Data: []byte{1, 2, 3}, Attachment: &messagecontent.AttachmentRef{MimeType: "image/png"}},
		}},
		{
			Role: "assistant",
			Content: []llm.ContentPart{
				{Type: "thinking", Text: "reason", Signature: "sig_1"},
				{Type: "redacted_thinking", Text: "opaque"},
				{Type: "text", Text: "calling", Signature: "msg_1"},
			},
			ToolCalls:    []llm.ToolCall{{ToolCallID: "call_1", ToolName: "echo", ArgumentsJSON: map[string]any{"text": "hi"}}},
			OutputTokens: &outputTokens,
		},
		toolResultMessage(llm.StreamToolResult{
			ToolCallID:   "call_1",
			ToolName:     "echo",
			ResultJSON:   map[string]any{"text": "hi"},
			ContentParts: []llm.ContentPart{{Type: "image", Data: []byte{9}, Attachment: &messagecontent.AttachmentRef{MimeType: "image/png"}}},
		}),
	}

	codec := newCoreMessageCodec(nil)
	for _, message := range messages {
		back, ok := codec.llmMessageFromAgent(agentMessageFromLLM(message))
		if !ok {
			t.Fatalf("%s message was dropped", message.Role)
		}
		if !reflect.DeepEqual(back, message) {
			t.Fatalf("llm -> agentcore -> llm changed %s message\nwant %#v\ngot  %#v", message.Role, message, back)
		}
	}
}

func TestCoreMessageCodecRejectedToolResultKeepsErrorClass(t *testing.T) {
	codec := newCoreMessageCodec(func(name string) bool { return name == "echo" })
	rejected := func(name string) *agentcore.ToolResultMessage {
		return &agentcore.ToolResultMessage{
			ToolCallID: "call_1",
			ToolName:   name,
			Content:    []agentcore.TextOrImageContent{&agentcore.TextContent{Text: "rejected"}},
			IsError:    true,
		}
	}
	if got := codec.streamToolResult(rejected("echo")).Error; got == nil || got.ErrorClass != ErrorClassToolArgsInvalid || got.Message != "rejected" {
		t.Fatalf("expected args_invalid for declared tool, got %#v", got)
	}
	if got := codec.streamToolResult(rejected("missing")).Error; got == nil || got.ErrorClass != "tool.not_registered" {
		t.Fatalf("expected not_registered for undeclared tool, got %#v", got)
	}
}

func TestCoreMessageCodecToolCallKeepsDisplayDescriptionForSchema(t *testing.T) {
	call := llm.ToolCall{ToolCallID: "call_1", ToolName: "exec_command", ArgumentsJSON: map[string]any{"command": "ls"}, DisplayDescription: "List files"}
	agentMessage := agentAssistantFromLLM(llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{call}})
	toolCall := agentMessage.Content[0].(*agentcore.ToolCall)
	if toolCall.Arguments["display_description"] != "List files" {
		t.Fatalf("expected display_description in schema arguments, got %#v", toolCall.Arguments)
	}
	if _, ok := call.ArgumentsJSON["display_description"]; ok {
		t.Fatalf("original arguments were mutated: %#v", call.ArgumentsJSON)
	}
	back := llmAssistantFromAgent(agentMessage)
	if !reflect.DeepEqual(back.ToolCalls, []llm.ToolCall{call}) {
		t.Fatalf("expected tool call round trip, got %#v", back.ToolCalls)
	}
}
