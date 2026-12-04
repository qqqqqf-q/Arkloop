package agentcore

import (
	"bytes"
	"strings"
)

// 移植 packages/ai/src/utils/transcript.ts 中 agent-loop / agent 实际调用的函数及其内部依赖。

// port: transcript.ts createInitialSystemMessage
// Build the leading system message for a prompt and tool set. Returns nil when
// both are empty, so an empty transcript stays empty.
func CreateInitialSystemMessage(systemPrompt string, tools []*Tool) *SystemMessage {
	hasSystemPrompt := len(systemPrompt) > 0
	hasTools := tools != nil && len(tools) > 0
	if !hasSystemPrompt && !hasTools {
		return nil
	}
	message := &SystemMessage{
		Content:   TextString(systemPrompt),
		Timestamp: 0,
	}
	if hasTools {
		message.ToolsAdded = tools
	}
	return message
}

// port: transcript.ts normalizeContext
// Fold Context.SystemPrompt and Context.Tools into a leading system message.
// This is the only entry point that produces a TranscriptContext; every
// provider-facing function expects the result.
func NormalizeContext(context Context) TranscriptContext {
	initialMessage := CreateInitialSystemMessage(context.SystemPrompt, context.Tools)
	messages := context.Messages
	if initialMessage != nil {
		messages = append([]Message{initialMessage}, context.Messages...)
	}
	return TranscriptContext{Messages: messages}
}

// port: transcript.ts isSystemMessage
func isSystemMessage(message AgentMessage) (*SystemMessage, bool) {
	if message.Role() != "system" {
		return nil, false
	}
	systemMessage, ok := message.(*SystemMessage)
	return systemMessage, ok
}

// port: transcript.ts getCurrentTools
// Resolve the tools available after applying every transcript delta in order.
func GetCurrentTools(messages []AgentMessage) []*Tool {
	tools := newOrderedMap[*Tool]()
	for _, message := range messages {
		systemMessage, ok := isSystemMessage(message)
		if !ok {
			continue
		}
		for _, tool := range systemMessage.ToolsRemoved {
			tools.delete(tool.Name)
		}
		for _, tool := range systemMessage.ToolsAdded {
			tools.set(tool.Name, tool)
		}
	}
	return tools.values()
}

// port: transcript.ts getCurrentSystemMessage
// Replay every system message into one leading system message holding the current
// prompt and tools. Later `content` is appended to the base prompt, `sections` are
// patched by name, and tools are resolved with GetCurrentTools.
func GetCurrentSystemMessage(messages []AgentMessage) *SystemMessage {
	content := []string{}
	sections := newOrderedMap[string]()
	var timestamp *int64
	for _, message := range messages {
		systemMessage, ok := isSystemMessage(message)
		if !ok {
			continue
		}
		if timestamp == nil {
			messageTimestamp := systemMessage.Timestamp
			timestamp = &messageTimestamp
		}
		text := ContentText(systemMessage.Content, "\n")
		if len(text) > 0 {
			content = append(content, text)
		}
		for _, section := range systemMessage.Sections {
			if section.Value == nil {
				sections.delete(section.Name)
			} else {
				sections.set(section.Name, *section.Value)
			}
		}
	}
	tools := GetCurrentTools(messages)
	if timestamp == nil && len(tools) == 0 {
		return nil
	}
	result := &SystemMessage{
		Content: TextString(strings.Join(content, "\n\n")),
	}
	if sections.len() > 0 {
		for _, name := range sections.keys() {
			value, _ := sections.get(name)
			result.Sections = append(result.Sections, SystemSection{Name: name, Value: &value})
		}
	}
	if len(tools) > 0 {
		result.ToolsAdded = tools
	}
	if timestamp != nil {
		result.Timestamp = *timestamp
	}
	return result
}

// port: transcript.ts getCurrentSystemPrompt
// Render the current system prompt text after replaying every system message.
func GetCurrentSystemPrompt(messages []AgentMessage) string {
	message := GetCurrentSystemMessage(messages)
	if message != nil {
		return GetSystemMessageText(message)
	}
	return ""
}

// port: transcript.ts toToolDeclaration
// Strip executable and display-only fields from a tool before transcript comparison or persistence.
func ToToolDeclaration(tool *Tool) *Tool {
	declaration := &Tool{
		Name:        tool.Name,
		Description: tool.Description,
		Parameters:  cloneSchemaViaJSON(tool.Parameters),
	}
	if tool.ConstrainedSampling != nil {
		declaration.ConstrainedSampling = tool.ConstrainedSampling
	}
	return declaration
}

// port: transcript.ts declarationsEqual
// Whether two tools declare the same interface to the model.
//
// Both sides go through ToToolDeclaration first and are compared as serialized
// declarations, which avoids a deep-equal over schema structs.
func DeclarationsEqual(left *Tool, right *Tool) bool {
	return bytes.Equal(mustMarshalJSON(ToToolDeclaration(left)), mustMarshalJSON(ToToolDeclaration(right)))
}

// port: transcript.ts ToolStateChanges
type ToolStateChanges struct {
	ToolsAdded   []*Tool
	ToolsRemoved []ToolReference
}

// port: transcript.ts getToolStateChanges
// Compare two complete tool states. A changed definition is a removal followed by an addition.
func GetToolStateChanges(previous []*Tool, current []*Tool) ToolStateChanges {
	previousTools := map[string]*Tool{}
	for _, tool := range previous {
		previousTools[tool.Name] = tool
	}
	currentTools := map[string]*Tool{}
	for _, tool := range current {
		currentTools[tool.Name] = tool
	}
	changes := ToolStateChanges{ToolsAdded: []*Tool{}, ToolsRemoved: []ToolReference{}}
	for _, tool := range current {
		previousTool, ok := previousTools[tool.Name]
		if !ok || !DeclarationsEqual(previousTool, tool) {
			changes.ToolsAdded = append(changes.ToolsAdded, ToToolDeclaration(tool))
		}
	}
	for _, tool := range previous {
		currentTool, ok := currentTools[tool.Name]
		if !ok || !DeclarationsEqual(tool, currentTool) {
			changes.ToolsRemoved = append(changes.ToolsRemoved, ToolReference{Name: tool.Name})
		}
	}
	return changes
}
