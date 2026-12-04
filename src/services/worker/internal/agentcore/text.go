package agentcore

import "strings"

// 移植 packages/ai/src/utils/text.ts 中 transcript 依赖的函数。

// port: text.ts contentText
// Extract and join text from message content.
// 源码参数为 `string | readonly Content[]`；移植范围内只用于 SystemMessage.content。
func ContentText(content SystemContent, separator string) string {
	if text, ok := content.(TextString); ok {
		return string(text)
	}
	blocks, _ := content.(TextBlocks)
	texts := make([]string, 0, len(blocks))
	for _, block := range blocks {
		texts = append(texts, block.Text)
	}
	return strings.Join(texts, separator)
}

// port: text.ts getSystemMessageText
// Render a system message as a complete prompt: its content followed by its sections.
func GetSystemMessageText(message *SystemMessage) string {
	parts := []string{ContentText(message.Content, "\n")}
	for _, section := range message.Sections {
		if section.Value != nil {
			parts = append(parts, *section.Value)
		}
	}
	nonEmpty := make([]string, 0, len(parts))
	for _, part := range parts {
		if len(part) > 0 {
			nonEmpty = append(nonEmpty, part)
		}
	}
	return strings.Join(nonEmpty, "\n\n")
}
