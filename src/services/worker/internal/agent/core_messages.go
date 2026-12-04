package agent

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"sync"

	"arkloop/services/shared/messagecontent"
	"arkloop/services/worker/internal/agentcore"
	"arkloop/services/worker/internal/llm"
	"arkloop/services/worker/internal/tools"
)

// ErrorClassToolArgsInvalid 是 agentcore 参数校验失败时工具结果的错误类。
const ErrorClassToolArgsInvalid = "tool.args_invalid"

// coreMessageCodec 是 llm.Message 与 agentcore 消息之间的过渡转换层，收敛阶段删除。
//
// Pi 消息类型没有承载附件引用、cache hint、TrustSource、Phase、OutputTokens、
// DisplayDescription 的字段，所以由 llm.Message 生成的 Pi 消息会登记原始值，转回时取登记值，
// 往返无损。agentcore 自己生成的消息（工具声明、Pi 拒绝执行的工具结果）没有登记，走结构转换。
// 工具结果由 agentcore 按 ToolCallID 新建，因此按 ToolCallID 登记。
type coreMessageCodec struct {
	mu          sync.Mutex
	origins     map[agentcore.Message]llm.Message
	toolResults map[string]llm.Message
	knownTool   func(name string) bool
}

func newCoreMessageCodec(knownTool func(name string) bool) *coreMessageCodec {
	return &coreMessageCodec{
		origins:     map[agentcore.Message]llm.Message{},
		toolResults: map[string]llm.Message{},
		knownTool:   knownTool,
	}
}

func (c *coreMessageCodec) toAgent(message llm.Message) agentcore.Message {
	converted := agentMessageFromLLM(message)
	c.mu.Lock()
	c.origins[converted] = message
	c.mu.Unlock()
	return converted
}

func (c *coreMessageCodec) toAgentMessages(messages []llm.Message) []agentcore.AgentMessage {
	out := make([]agentcore.AgentMessage, 0, len(messages))
	for _, message := range messages {
		out = append(out, c.toAgent(message))
	}
	return out
}

func (c *coreMessageCodec) registerToolResult(toolCallID string, message llm.Message) {
	c.mu.Lock()
	c.toolResults[toolCallID] = message
	c.mu.Unlock()
}

// toLLMMessages 把 transcript 还原成发给 gateway 的消息序列。
func (c *coreMessageCodec) toLLMMessages(messages []agentcore.Message) []llm.Message {
	out := make([]llm.Message, 0, len(messages))
	for _, message := range messages {
		if converted, ok := c.toLLM(message); ok {
			out = append(out, converted)
		}
	}
	return out
}

func (c *coreMessageCodec) toLLM(message agentcore.Message) (llm.Message, bool) {
	c.mu.Lock()
	origin, ok := c.origins[message]
	if !ok {
		if result, isToolResult := message.(*agentcore.ToolResultMessage); isToolResult {
			origin, ok = c.toolResults[result.ToolCallID]
		}
	}
	c.mu.Unlock()
	if ok {
		return origin, !isEmptyAssistantMessage(origin)
	}
	return c.llmMessageFromAgent(message)
}

func (c *coreMessageCodec) llmMessageFromAgent(message agentcore.Message) (llm.Message, bool) {
	switch typed := message.(type) {
	case *agentcore.SystemMessage:
		// 只声明工具变更的 system 消息不进 messages，工具集由 transcript 回放得到
		text := systemContentText(typed.Content)
		if text == "" {
			return llm.Message{}, false
		}
		return llm.Message{Role: "system", Content: []llm.ContentPart{{Type: messagecontent.PartTypeText, Text: text}}}, true
	case *agentcore.UserMessage:
		return llm.Message{Role: "user", Content: llmPartsFromUserContent(typed.Content)}, true
	case *agentcore.AssistantMessage:
		converted := llmAssistantFromAgent(typed)
		return converted, !isEmptyAssistantMessage(converted)
	case *agentcore.ToolResultMessage:
		parts := llmPartsFromToolContent(typed.Content)
		if _, ok := toolResultEnvelope(parts); ok {
			return llm.Message{Role: "tool", Content: parts}, true
		}
		return toolResultMessage(c.streamToolResult(typed)), true
	default:
		return llm.Message{}, false
	}
}

// streamToolResult 还原工具结果的 Arkloop 表示。适配层产出的结果正文就是 envelope；
// 正文不是 envelope 的只有 agentcore 在执行前拒绝的调用（工具不存在、参数校验失败）。
func (c *coreMessageCodec) streamToolResult(message *agentcore.ToolResultMessage) llm.StreamToolResult {
	parts := llmPartsFromToolContent(message.Content)
	if envelope, ok := toolResultEnvelope(parts); ok {
		result := llm.StreamToolResult{
			ToolCallID:         message.ToolCallID,
			ToolName:           message.ToolName,
			DisplayDescription: stringField(envelope, "display_description"),
		}
		if resultJSON, ok := envelope["result"].(map[string]any); ok {
			result.ResultJSON = resultJSON
		}
		if errJSON, ok := envelope["error"].(map[string]any); ok {
			result.Error = gatewayErrorFromJSON(errJSON)
		}
		if len(parts) > 1 {
			result.ContentParts = parts[1:]
		}
		return result
	}
	errorClass := ErrorClassToolArgsInvalid
	if c.knownTool == nil || !c.knownTool(message.ToolName) {
		errorClass = tools.ErrorClassToolNotRegistered
	}
	return llm.StreamToolResult{
		ToolCallID: message.ToolCallID,
		ToolName:   message.ToolName,
		Error: &llm.GatewayError{
			ErrorClass: errorClass,
			Message:    toolContentText(message.Content),
		},
	}
}

func agentMessageFromLLM(message llm.Message) agentcore.Message {
	switch message.Role {
	case "system":
		return &agentcore.SystemMessage{Content: agentcore.TextString(llm.VisibleMessageText(message))}
	case "assistant":
		return agentAssistantFromLLM(message)
	case "tool":
		return agentToolResultFromLLM(message)
	default:
		return &agentcore.UserMessage{Content: agentUserContentFromLLM(message.Content)}
	}
}

func agentAssistantFromLLM(message llm.Message) *agentcore.AssistantMessage {
	content := make([]agentcore.AssistantContent, 0, len(message.Content)+len(message.ToolCalls))
	for _, part := range message.Content {
		switch part.Kind() {
		case "thinking":
			content = append(content, &agentcore.ThinkingContent{Thinking: part.Text, ThinkingSignature: part.Signature})
		case "redacted_thinking":
			content = append(content, &agentcore.ThinkingContent{ThinkingSignature: part.Text, Redacted: true})
		default:
			content = append(content, &agentcore.TextContent{Text: llm.PartPromptText(part), TextSignature: part.Signature})
		}
	}
	for _, call := range message.ToolCalls {
		content = append(content, &agentcore.ToolCall{ID: call.ToolCallID, Name: call.ToolName, Arguments: toolCallArgumentsForSchema(call)})
	}
	converted := &agentcore.AssistantMessage{Content: content, StopReason: agentcore.StopReasonStop}
	if len(message.ToolCalls) > 0 {
		converted.StopReason = agentcore.StopReasonToolUse
	}
	if message.OutputTokens != nil {
		converted.Usage.Output = *message.OutputTokens
	}
	return converted
}

func llmAssistantFromAgent(message *agentcore.AssistantMessage) llm.Message {
	converted := llm.Message{Role: "assistant"}
	for _, block := range message.Content {
		switch typed := block.(type) {
		case *agentcore.ThinkingContent:
			if typed.Redacted {
				converted.Content = append(converted.Content, llm.ContentPart{Type: "redacted_thinking", Text: typed.ThinkingSignature})
				continue
			}
			converted.Content = append(converted.Content, llm.ContentPart{Type: "thinking", Text: typed.Thinking, Signature: typed.ThinkingSignature})
		case *agentcore.TextContent:
			converted.Content = append(converted.Content, llm.ContentPart{Type: messagecontent.PartTypeText, Text: typed.Text, Signature: typed.TextSignature})
		case *agentcore.ToolCall:
			converted.ToolCalls = append(converted.ToolCalls, toolCallFromSchemaArguments(typed.ID, typed.Name, typed.Arguments))
		}
	}
	if message.Usage.Output > 0 {
		output := message.Usage.Output
		converted.OutputTokens = &output
	}
	return converted
}

func agentToolResultFromLLM(message llm.Message) *agentcore.ToolResultMessage {
	converted := &agentcore.ToolResultMessage{Content: agentToolContentFromLLM(message.Content)}
	if envelope, ok := toolResultEnvelope(message.Content); ok {
		converted.ToolCallID = stringField(envelope, "tool_call_id")
		converted.ToolName = stringField(envelope, "tool_name")
		_, converted.IsError = envelope["error"]
	}
	return converted
}

func agentUserContentFromLLM(parts []llm.ContentPart) agentcore.UserBlocks {
	content := make(agentcore.UserBlocks, 0, len(parts))
	for _, part := range parts {
		content = append(content, agentTextOrImageFromLLM(part))
	}
	return content
}

func agentToolContentFromLLM(parts []llm.ContentPart) []agentcore.TextOrImageContent {
	content := make([]agentcore.TextOrImageContent, 0, len(parts))
	for _, part := range parts {
		content = append(content, agentTextOrImageFromLLM(part))
	}
	return content
}

func agentTextOrImageFromLLM(part llm.ContentPart) agentcore.TextOrImageContent {
	if part.Kind() == messagecontent.PartTypeImage {
		mimeType := ""
		if part.Attachment != nil {
			mimeType = part.Attachment.MimeType
		}
		return &agentcore.ImageContent{Data: base64.StdEncoding.EncodeToString(part.Data), MimeType: mimeType}
	}
	return &agentcore.TextContent{Text: llm.PartPromptText(part)}
}

func llmPartsFromUserContent(content agentcore.UserContent) []llm.ContentPart {
	switch typed := content.(type) {
	case agentcore.TextString:
		return []llm.ContentPart{{Type: messagecontent.PartTypeText, Text: string(typed)}}
	case agentcore.UserBlocks:
		parts := make([]llm.ContentPart, 0, len(typed))
		for _, block := range typed {
			parts = append(parts, llmPartFromTextOrImage(block))
		}
		return parts
	default:
		return nil
	}
}

func llmPartsFromToolContent(content []agentcore.TextOrImageContent) []llm.ContentPart {
	parts := make([]llm.ContentPart, 0, len(content))
	for index, block := range content {
		part := llmPartFromTextOrImage(block)
		if index == 0 && part.Type == messagecontent.PartTypeText {
			part.TrustSource = "tool"
		}
		parts = append(parts, part)
	}
	return parts
}

func llmPartFromTextOrImage(block agentcore.TextOrImageContent) llm.ContentPart {
	switch typed := block.(type) {
	case *agentcore.ImageContent:
		data, _ := base64.StdEncoding.DecodeString(typed.Data)
		return llm.ContentPart{
			Type:       messagecontent.PartTypeImage,
			Data:       data,
			Attachment: &messagecontent.AttachmentRef{MimeType: typed.MimeType},
		}
	case *agentcore.TextContent:
		return llm.ContentPart{Type: messagecontent.PartTypeText, Text: typed.Text}
	default:
		return llm.ContentPart{}
	}
}

func toolResultEnvelope(parts []llm.ContentPart) (map[string]any, bool) {
	if len(parts) == 0 || parts[0].Kind() != messagecontent.PartTypeText {
		return nil, false
	}
	var envelope map[string]any
	if err := json.Unmarshal([]byte(parts[0].Text), &envelope); err != nil {
		return nil, false
	}
	if stringField(envelope, "tool_call_id") == "" {
		return nil, false
	}
	return envelope, true
}

func gatewayErrorFromJSON(raw map[string]any) *llm.GatewayError {
	converted := &llm.GatewayError{
		ErrorClass: stringField(raw, "error_class"),
		Message:    stringField(raw, "message"),
	}
	if details, ok := raw["details"].(map[string]any); ok {
		converted.Details = details
	}
	return converted
}

func stringField(raw map[string]any, key string) string {
	value, _ := raw[key].(string)
	return value
}

func systemContentText(content agentcore.SystemContent) string {
	switch typed := content.(type) {
	case agentcore.TextString:
		return string(typed)
	case agentcore.TextBlocks:
		texts := make([]string, 0, len(typed))
		for _, block := range typed {
			texts = append(texts, block.Text)
		}
		return strings.Join(texts, "\n")
	default:
		return ""
	}
}

func toolContentText(content []agentcore.TextOrImageContent) string {
	texts := []string{}
	for _, block := range content {
		if text, ok := block.(*agentcore.TextContent); ok {
			texts = append(texts, text.Text)
		}
	}
	return strings.Join(texts, "\n")
}

// 没有正文也没有工具调用的 assistant 消息对模型没有信息量，旧 loop 同样不写入历史。
func isEmptyAssistantMessage(message llm.Message) bool {
	return message.Role == "assistant" && len(message.Content) == 0 && len(message.ToolCalls) == 0
}

// CanonicalToolCall 把 display_description 从参数移到独立字段，但工具 schema 把它当作参数
// （exec_command 等将其列为必填）。交给 agentcore 校验前放回参数，执行前再拆出。
func toolCallArgumentsForSchema(call llm.ToolCall) map[string]any {
	description := strings.TrimSpace(call.DisplayDescription)
	if description == "" {
		return call.ArgumentsJSON
	}
	args := make(map[string]any, len(call.ArgumentsJSON)+1)
	for key, value := range call.ArgumentsJSON {
		args[key] = value
	}
	args["display_description"] = description
	return args
}

func toolCallFromSchemaArguments(id string, name string, args map[string]any) llm.ToolCall {
	copied := make(map[string]any, len(args))
	for key, value := range args {
		copied[key] = value
	}
	call := llm.CanonicalToolCall(llm.ToolCall{ToolCallID: id, ToolName: name, ArgumentsJSON: copied})
	if args == nil && len(call.ArgumentsJSON) == 0 {
		call.ArgumentsJSON = nil
	}
	return call
}
