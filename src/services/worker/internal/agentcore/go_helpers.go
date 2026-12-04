package agentcore

// 本文件集中放置移植所需、但源码中没有对应函数的 Go 辅助代码。每个辅助都注明它替代的 TS 语言特性。

import (
	"bytes"
	"encoding/json"
	"errors"
	"iter"
	"math"
	"math/big"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
)

// orderedMap 替代 JS Map 的插入顺序语义：set 已存在的键保持原位置，delete 后再 set 追加到末尾。
type orderedMap[V any] struct {
	order   []string
	entries map[string]V
}

func newOrderedMap[V any]() *orderedMap[V] {
	return &orderedMap[V]{entries: map[string]V{}}
}

func (m *orderedMap[V]) set(key string, value V) {
	if _, ok := m.entries[key]; !ok {
		m.order = append(m.order, key)
	}
	m.entries[key] = value
}

func (m *orderedMap[V]) get(key string) (V, bool) {
	value, ok := m.entries[key]
	return value, ok
}

func (m *orderedMap[V]) delete(key string) {
	if _, ok := m.entries[key]; !ok {
		return
	}
	delete(m.entries, key)
	for index, existing := range m.order {
		if existing == key {
			m.order = append(m.order[:index], m.order[index+1:]...)
			break
		}
	}
}

func (m *orderedMap[V]) len() int { return len(m.order) }

func (m *orderedMap[V]) keys() []string { return append([]string(nil), m.order...) }

func (m *orderedMap[V]) values() []V {
	values := make([]V, 0, len(m.order))
	for _, key := range m.order {
		values = append(values, m.entries[key])
	}
	return values
}

// MarshalJSON 让 ConstrainedSampling 序列化为源码的 `false | ConstrainedSamplingConfig`，
// 供 declarationsEqual 的 JSON 比较使用。
func (c ConstrainedSampling) MarshalJSON() ([]byte, error) {
	if c.Config == nil {
		return []byte("false"), nil
	}
	return json.Marshal(c.Config)
}

// UnmarshalJSON 是 MarshalJSON 的逆过程，供 toToolDeclaration 的 JSON 往返使用。
func (c *ConstrainedSampling) UnmarshalJSON(data []byte) error {
	if bytes.Equal(bytes.TrimSpace(data), []byte("false")) {
		c.Config = nil
		return nil
	}
	var config ConstrainedSamplingConfig
	if err := json.Unmarshal(data, &config); err != nil {
		return err
	}
	c.Config = &config
	return nil
}

// cloneSchemaViaJSON 替代 `JSON.parse(JSON.stringify(schema))`。
func cloneSchemaViaJSON(schema *jsonschema.Schema) *jsonschema.Schema {
	if schema == nil {
		return nil
	}
	var cloned jsonschema.Schema
	if err := json.Unmarshal(mustMarshalJSON(schema), &cloned); err != nil {
		panic("agentcore: JSON schema round-trip failed: " + err.Error())
	}
	return &cloned
}

// mustMarshalJSON 替代 JSON.stringify。源码在这些位置不处理序列化失败（循环引用会直接抛出），
// Go 中 schema 与声明都是可序列化的数据结构，失败视为不变量破坏。
func mustMarshalJSON(value any) []byte {
	encoded, err := json.Marshal(value)
	if err != nil {
		panic("agentcore: JSON serialization failed: " + err.Error())
	}
	return encoded
}

// jsonStringifyIndent 替代 `JSON.stringify(value, null, 2)`。Go 的 map 按键排序输出，不保留插入顺序。
func jsonStringifyIndent(value any) string {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(value); err != nil {
		return "undefined"
	}
	return strings.TrimSuffix(buffer.String(), "\n")
}

// structuredClone 替代 JS structuredClone，对 JSON 值做深拷贝。
func structuredClone(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		if typed == nil {
			return typed
		}
		cloned := make(map[string]any, len(typed))
		for key, item := range typed {
			cloned[key] = structuredClone(item)
		}
		return cloned
	case []any:
		if typed == nil {
			return typed
		}
		cloned := make([]any, len(typed))
		for index, item := range typed {
			cloned[index] = structuredClone(item)
		}
		return cloned
	default:
		return value
	}
}

// sameJSONValue 替代 JS 的 `===`：对象/数组比较引用，基本值比较值（NaN 与自身不等）。
func sameJSONValue(left any, right any) bool {
	leftValue := reflect.ValueOf(left)
	rightValue := reflect.ValueOf(right)
	if !leftValue.IsValid() || !rightValue.IsValid() {
		return !leftValue.IsValid() && !rightValue.IsValid()
	}
	switch leftValue.Kind() {
	case reflect.Map:
		return rightValue.Kind() == reflect.Map && leftValue.UnsafePointer() == rightValue.UnsafePointer()
	case reflect.Slice:
		return rightValue.Kind() == reflect.Slice &&
			leftValue.UnsafePointer() == rightValue.UnsafePointer() &&
			leftValue.Len() == rightValue.Len()
	}
	if rightValue.Kind() == reflect.Map || rightValue.Kind() == reflect.Slice {
		return false
	}
	if !leftValue.Type().Comparable() || !rightValue.Type().Comparable() {
		return false
	}
	return left == right
}

// sameArguments 替代 `preparedArguments === toolCall.arguments` 的引用比较。
func sameArguments(left map[string]any, right map[string]any) bool {
	return sameJSONValue(left, right)
}

// jsNumber 替代 `typeof value === "number"`：Go 的各数值类型都视作 JS number。
func jsNumber(value any) (float64, bool) {
	switch typed := value.(type) {
	case float64:
		return typed, true
	case float32:
		return float64(typed), true
	case int:
		return float64(typed), true
	case int8:
		return float64(typed), true
	case int16:
		return float64(typed), true
	case int32:
		return float64(typed), true
	case int64:
		return float64(typed), true
	case uint:
		return float64(typed), true
	case uint8:
		return float64(typed), true
	case uint16:
		return float64(typed), true
	case uint32:
		return float64(typed), true
	case uint64:
		return float64(typed), true
	case json.Number:
		parsed, err := typed.Float64()
		return parsed, err == nil
	default:
		return 0, false
	}
}

// jsIsInteger 替代 Number.isInteger。
func jsIsInteger(number float64) bool {
	return !math.IsInf(number, 0) && !math.IsNaN(number) && math.Trunc(number) == number
}

// jsWhitespace 是 ECMAScript WhiteSpace 与 LineTerminator 的集合（String.prototype.trim 使用）。
func jsWhitespace(r rune) bool {
	switch r {
	case '\t', '\n', '\v', '\f', '\r', ' ', '\u00a0', '\u1680', '\u2028', '\u2029', '\u202f', '\u205f', '\u3000', '\ufeff':
		return true
	}
	return r >= '\u2000' && r <= '\u200a'
}

// jsTrim 替代 String.prototype.trim。
func jsTrim(text string) string {
	return strings.TrimFunc(text, jsWhitespace)
}

var (
	jsDecimalLiteral = regexp.MustCompile(`^[+-]?(Infinity|([0-9]+\.?[0-9]*|\.[0-9]+)([eE][+-]?[0-9]+)?)$`)
	jsRadixLiteral   = regexp.MustCompile(`^0([xX][0-9a-fA-F]+|[oO][0-7]+|[bB][01]+)$`)
)

// jsStringToNumber 替代 `Number(string)`（ECMAScript StringToNumber）。
func jsStringToNumber(text string) float64 {
	trimmed := jsTrim(text)
	if trimmed == "" {
		return 0
	}
	if jsRadixLiteral.MatchString(trimmed) {
		base := 16
		switch trimmed[1] {
		case 'o', 'O':
			base = 8
		case 'b', 'B':
			base = 2
		}
		integer, ok := new(big.Int).SetString(trimmed[2:], base)
		if !ok {
			return math.NaN()
		}
		number, _ := new(big.Float).SetInt(integer).Float64()
		return number
	}
	if !jsDecimalLiteral.MatchString(trimmed) {
		return math.NaN()
	}
	switch trimmed {
	case "Infinity", "+Infinity":
		return math.Inf(1)
	case "-Infinity":
		return math.Inf(-1)
	}
	number, err := strconv.ParseFloat(trimmed, 64)
	if err != nil && !errors.Is(err, strconv.ErrRange) {
		return math.NaN()
	}
	return number
}

// jsNumberToString 替代 `String(number)`（ECMAScript Number::toString，基数 10）。
func jsNumberToString(number float64) string {
	switch {
	case math.IsNaN(number):
		return "NaN"
	case math.IsInf(number, 1):
		return "Infinity"
	case math.IsInf(number, -1):
		return "-Infinity"
	case number == 0:
		return "0"
	}
	sign := ""
	if number < 0 {
		sign = "-"
		number = -number
	}
	// 最短往返十进制表示：digits 为有效数字，pointPosition 为小数点相对 digits 起点的位置（ECMAScript 的 n）。
	exponential := strconv.FormatFloat(number, 'e', -1, 64)
	mantissa, exponentText, _ := strings.Cut(exponential, "e")
	digits := strings.Replace(mantissa, ".", "", 1)
	exponent, _ := strconv.Atoi(exponentText)
	pointPosition := exponent + 1
	digitCount := len(digits)

	switch {
	case digitCount <= pointPosition && pointPosition <= 21:
		return sign + digits + strings.Repeat("0", pointPosition-digitCount)
	case 0 < pointPosition && pointPosition <= 21:
		return sign + digits[:pointPosition] + "." + digits[pointPosition:]
	case -6 < pointPosition && pointPosition <= 0:
		return sign + "0." + strings.Repeat("0", -pointPosition) + digits
	}
	exponentSign := "+"
	if pointPosition-1 < 0 {
		exponentSign = "-"
	}
	exponentValue := strconv.Itoa(int(math.Abs(float64(pointPosition - 1))))
	if digitCount == 1 {
		return sign + digits + "e" + exponentSign + exponentValue
	}
	return sign + digits[:1] + "." + digits[1:] + "e" + exponentSign + exponentValue
}

// copyAssistantMessage 替代对象展开 `{ ...message }` 的浅拷贝。
func copyAssistantMessage(message *AssistantMessage) *AssistantMessage {
	copied := *message
	return &copied
}

// assistantEventPartial 替代对 update 类事件统一读取 `event.partial`。
func assistantEventPartial(event AssistantMessageEvent) *AssistantMessage {
	switch typed := event.(type) {
	case *AssistantStartEvent:
		return typed.Partial
	case *AssistantTextStartEvent:
		return typed.Partial
	case *AssistantTextDeltaEvent:
		return typed.Partial
	case *AssistantTextEndEvent:
		return typed.Partial
	case *AssistantThinkingStartEvent:
		return typed.Partial
	case *AssistantThinkingDeltaEvent:
		return typed.Partial
	case *AssistantThinkingEndEvent:
		return typed.Partial
	case *AssistantToolCallStartEvent:
		return typed.Partial
	case *AssistantToolCallDeltaEvent:
		return typed.Partial
	case *AssistantToolCallEndEvent:
		return typed.Partial
	default:
		return nil
	}
}

// callMessageSource 替代 `(await config.getXMessages?.()) || []`。
func callMessageSource(source func() ([]AgentMessage, error)) ([]AgentMessage, error) {
	if source == nil {
		return []AgentMessage{}, nil
	}
	messages, err := source()
	if err != nil {
		return nil, err
	}
	if messages == nil {
		return []AgentMessage{}, nil
	}
	return messages, nil
}

// filterToolCalls 替代 `message.content.filter((c) => c.type === "toolCall")`。
func filterToolCalls(message *AssistantMessage) []*AgentToolCall {
	toolCalls := []*AgentToolCall{}
	for _, content := range message.Content {
		if toolCall, ok := content.(*ToolCall); ok {
			toolCalls = append(toolCalls, toolCall)
		}
	}
	return toolCalls
}

// concatMessages 替代数组展开 `[...left, ...right]`，总是返回新数组。
func concatMessages(left []AgentMessage, right []AgentMessage) []AgentMessage {
	combined := make([]AgentMessage, 0, len(left)+len(right))
	combined = append(combined, left...)
	return append(combined, right...)
}

// roundMilliseconds 替代 `Math.round(performance.now() - startedAt)`。
func roundMilliseconds(duration time.Duration) int64 {
	return int64(math.Round(float64(duration) / float64(time.Millisecond)))
}

// AgentEventStream 替代 agentLoop / agentLoopContinue 返回的 EventStream<AgentEvent, AgentMessage[]>
// （ai event-stream.ts 不移植）。队列无界，生产者从不阻塞；All() 对应 `for await`，Result() 对应 `result()`。
type AgentEventStream struct {
	mu       sync.Mutex
	wake     *sync.Cond
	queue    []AgentEvent
	done     bool
	resolved chan struct{}
	settled  bool
	result   []AgentMessage
	err      error
}

func newAgentEventStream() *AgentEventStream {
	stream := &AgentEventStream{resolved: make(chan struct{})}
	stream.wake = sync.NewCond(&stream.mu)
	return stream
}

func (s *AgentEventStream) resolveLocked(result []AgentMessage, err error) {
	if s.settled {
		return
	}
	s.settled = true
	s.result = result
	s.err = err
	close(s.resolved)
}

// push 对应 EventStream.push：agent_end 事件结束流并决定 result。
func (s *AgentEventStream) push(event AgentEvent) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.done {
		return
	}
	if end, ok := event.(*AgentEndEvent); ok {
		s.done = true
		s.resolveLocked(end.Messages, nil)
	}
	s.queue = append(s.queue, event)
	s.wake.Broadcast()
}

// end 对应 EventStream.end(result)。
func (s *AgentEventStream) end(result []AgentMessage) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.done = true
	if result != nil {
		s.resolveLocked(result, nil)
	}
	s.wake.Broadcast()
}

// fail 处理源码中 `void runAgentLoop(...)` 被 reject 的情况：源码的流此时永不结束，Go 把错误交给 Result。
func (s *AgentEventStream) fail(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.done = true
	s.resolveLocked(nil, err)
	s.wake.Broadcast()
}

// All 对应 `for await (const event of stream)`。
func (s *AgentEventStream) All() iter.Seq[AgentEvent] {
	return func(yield func(AgentEvent) bool) {
		for {
			s.mu.Lock()
			for len(s.queue) == 0 && !s.done {
				s.wake.Wait()
			}
			if len(s.queue) == 0 {
				s.mu.Unlock()
				return
			}
			event := s.queue[0]
			s.queue = s.queue[1:]
			s.mu.Unlock()
			if !yield(event) {
				return
			}
		}
	}
}

// Result 对应 `await stream.result()`。
func (s *AgentEventStream) Result() ([]AgentMessage, error) {
	<-s.resolved
	return s.result, s.err
}
