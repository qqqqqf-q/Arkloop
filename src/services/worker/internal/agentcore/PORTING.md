# agentcore 移植记录

源码：`github.com/earendil-works/pi` commit `3daa20280f6a7c7cbe0935680c9a38fdc3863005`，`@earendil-works/pi-agent-core` v1.2.0。
规格：`docs/spark/2026-10-14-agent-core-rewrite.md`（移植阶段）。本包不 import 任何 Arkloop 内部包，唯一外部依赖为 `github.com/google/jsonschema-go`。

每个 Go 符号上方的 `// port: <file> <symbol>` 指向源码位置。控制流按源码照搬；下文只登记映射表之外的处理与语义偏差，格式为“源码位置 → Go 实现 → 原因”。

## 文件对应

| 源码 | Go |
| --- | --- |
| `packages/agent/src/agent-loop.ts` | `agent_loop.go` |
| `packages/agent/src/agent.ts` | `agent.go` |
| `packages/agent/src/types.ts` | `types.go` |
| `packages/agent/src/stream-fn.ts` | `stream_fn.go` |
| `packages/agent/src/index.ts` | 无独立文件（Go 包导出即公开 API） |
| `packages/ai/src/types.ts`（被引用子集）、`providers/model-schema.ts`（ModelCost/CacheRetention）、`utils/diagnostics.ts`（诊断类型） | `ai_types.go` |
| `packages/ai/src/utils/transcript.ts`（被引用子集） | `transcript.go` |
| `packages/ai/src/utils/validation.ts`（被引用子集） | `validation.go` |
| `packages/ai/src/utils/text.ts`（被引用子集） | `text.go` |
| 无（TS 语言特性替代） | `go_helpers.go` |
| `packages/agent/test/agent-loop.test.ts` | `agent_loop_test.go`（package `agentcore`） |
| `packages/agent/test/agent.test.ts` | `agent_test.go`（package `agentcore_test`） |

## 函数覆盖

- `agent-loop.ts`：全部函数与内部类型已移植（agentLoop、agentLoopContinue、runAgentLoop、runAgentLoopContinue、createAgentStream、runLoop、declareToolChanges、NO_CHANGES、withToolChanges、streamAssistantResponse、failToolCallsFromTruncatedMessage、executeToolCalls、executeToolCallsSequential、executeToolCallsParallel、prepareToolCallArguments、prepareToolCall、emitToolExecutionUpdate、runToolCall、executePreparedToolCall、finalizeExecutedToolCall、shouldTerminateToolBatch、createErrorToolResult、emitToolExecutionEnd、createToolResultMessage、emitToolResultMessage，以及 ToolCallHooks、RunToolCallOptions、PreparedToolCall、ImmediateToolCallOutcome、ExecutedToolCallOutcome、FinalizedToolCallOutcome、FinalizedToolCallEntry、ExecutedToolCallBatch、ToolUpdateSink、AgentEventSink）。
- `agent.ts`：全部函数、类与常量已移植（defaultConvertToLlm、EMPTY_USAGE、DEFAULT_MODEL、createMutableAgentState 及其访问器、PendingMessageQueue 全部方法、Agent 构造与全部公开/私有方法）。
- `types.ts`、`stream-fn.ts`：全部已移植。
- `ai/utils/transcript.ts`：移植 createInitialSystemMessage、normalizeContext、isSystemMessage、getCurrentTools、getCurrentSystemMessage、getCurrentSystemPrompt、toToolDeclaration、declarationsEqual、ToolStateChanges、getToolStateChanges。未移植 collapseSystemMessages、getDeclaredTools、getInitialSystemMessage、hasNonAdditiveToolChanges、hasToolRedefinitions、resolveTranscript、resolveTranscriptTools、withoutInitialSystemMessage：agent-core 不调用，属于 provider 侧。
- `ai/utils/validation.ts`：移植 validateToolArguments 及其全部内部依赖。未移植 validateToolCall（agent-core 不调用）与 formatValidationPath（见偏差 V3）。
- `ai/utils/text.ts`：移植 contentText、getSystemMessageText。未移植 renderSystemMessageUpdate（provider 侧）。
- `ai/utils/event-stream.ts`：不移植，见偏差 L1、L8。

## go_helpers.go 辅助

每个辅助替代一个 TS 语言特性，源码中无对应函数：orderedMap（JS Map 插入顺序）、ConstrainedSampling 的 JSON 编解码（`false | Config` 联合）、cloneSchemaViaJSON（`JSON.parse(JSON.stringify())`）、mustMarshalJSON（JSON.stringify）、jsonStringifyIndent（`JSON.stringify(v, null, 2)`）、structuredClone、sameJSONValue / sameArguments（`===` 引用比较）、jsNumber / jsIsInteger / jsWhitespace / jsTrim / jsStringToNumber / jsNumberToString（JS 数值与字符串转换语义）、copyAssistantMessage（`{ ...message }`）、assistantEventPartial（统一读取 `event.partial`）、callMessageSource（`(await fn?.()) || []`）、filterToolCalls、concatMessages（数组展开）、roundMilliseconds（`Math.round(performance.now() - t)`）、AgentEventStream（EventStream 的替代）。

## 偏差登记

### 流与 StreamFn

- L1 `types.ts StreamFn`（返回 AssistantMessageEventStream）→ `StreamFn(ctx, model, transcript, options, emit) (*AssistantMessage, error)`，事件经 emit 顺序回调，返回值等价于 `stream.end(result)`，返回 error 等价于 streamFn 抛出 → 规格映射表把 async iterable 映射为回调；ai 的 event-stream 不移植。
- L2 `agent-loop.ts streamAssistantResponse` 中 `for await` 体内的 return/throw → emit 回调记录 returnedMessage / emitErr，之后的事件被忽略，错误在 StreamFn 返回后才上抛 → 回调无法从 StreamFn 内部中断其执行；StreamFn 应在 ctx 取消后尽快返回。
- L3 `streamAssistantResponse` 末尾 `await response.result()` → StreamFn 既未发出 done/error 又返回 nil 时返回 error `stream function ended without a final assistant message` → 源码的 result() 在流未结束时永远挂起，Go 中回调返回即代表流结束，无法挂起。
- L4 ai `AssistantMessageEventStream` 内部对 assistant 消息计时（durationMs）→ 未移植，由 StreamFn 实现负责填写 → event-stream 不在移植范围。
- L5 `streamAssistantResponse` 传入 `{ ...config, apiKey, signal }`（整个 config）→ 只传 `SimpleStreamOptions` 副本并覆盖 APIKey；signal 由 ctx 承担 → loop 专用字段（convertToLlm、hooks 等）对 StreamFn 无意义，Go 中类型上不可混入。
- L6 `ProviderRequestOptions/StreamOptions` 的 `signal`、`telemetryContext`、`fetch` → 不移植；signal 由 ctx 承担 → 规格映射表 AbortSignal→ctx；其余两项为 JS 运行时注入点。
- L7 `SimpleStreamOptions.deferred: boolean | {window}` → `*DeferredRequest`，`true` 用空结构体，`false` 与 undefined 同为 nil → agent-core 只透传该字段。
- L8 `agentLoop` / `agentLoopContinue` 返回 EventStream → 返回 `*AgentEventStream`（无界队列，`All()` 迭代、`Result()` 取结果）；`void runAgentLoop(...)` 被 reject 时调用 `fail(err)` 结束流并让 Result 返回错误 → 源码此时流永不结束（调用方挂起），Go 不复现挂起。
- L9 `agentLoopContinue` 校验失败时同步 throw → 返回 `(*AgentEventStream, error)`。
- L10 `runAgentLoopContinue` 中 `{ ...context }` 与调用方共享 messages 数组 → 直接沿用调用方 `*AgentContext` → Go 切片 append 不共享长度，只有共享指针才能保持“push 对调用方可见”。
- L11 `AgentTurnContext.newMessages` 是源码中持续增长的同一数组 → Go 中是回调时刻的切片快照 → 切片 append 语义。

### 工具执行与并发

- T1 `executeToolCallsParallel` 的 Promise.all → 每个条目一个 goroutine + WaitGroup，结果按源码顺序收集，等待全部完成后返回首个（按时间）错误 → JS 单线程协作式并发在 Go 中只能用真并发表达。
- T2 并行工具的 emit → 由互斥锁串行化；hook（beforeToolCall 只在准备阶段串行调用，afterToolCall / execute 在 goroutine 中）与 listener 需自行保证并发安全 → JS 中不存在真正并发执行，Go 中必须显式加锁。goroutine 启动顺序不保证与源码微任务顺序一致，tool_execution_end 仍按完成顺序发出。
- T3 `executePreparedToolCall` 的 onUpdate（源码排入 updateEvents 后异步 emit）→ onUpdate 在工具 goroutine 内同步 emit 并持有 updateMu；`acceptingUpdates` 关闭时获取同一把锁，表示在途更新已完成 → 用锁同时表达 `await Promise.all(updateEvents)` 与可见性。代价：onUpdate 会阻塞工具直到 listener 返回；listener 若在同一调用的 update 内再触发该工具的 onUpdate 会死锁。
- T4 update emit 失败 → 与源码一致，在 try 内 reject 进入 catch，catch 中再次抛出同一错误，最终由 executePreparedToolCall 返回 error。
- T5 `execute()` 返回 undefined → 视为 error `tool returned no result` → Go 中 nil 指针解引用会 panic，源码随后访问 `result.content` 同样会抛出 TypeError。
- T6 panic → 不 recover → Go 中 panic 表示程序错误；源码把同步 throw 与 reject 统一为 error，这部分由返回 error 覆盖。
- T7 `prepareToolCall(…, tools = currentContext.tools ?? [])` 默认参数 → 传 nil 时取 `currentContext.Tools` → Go 无默认参数。
- T8 `AgentTool.prepareArguments(args: unknown)` → 收窄为 `func(map[string]any) (map[string]any, error)` → ToolCall.Arguments 在 Go 中已是 `map[string]any`。
- T9 `AgentToolUpdateCallback`、事件中的 `partialResult` / `result: any` → 使用 `*AgentToolResult` → Go 中不需要擦除为 any。
- T10 `AfterToolCallResult.content` 区分 undefined 与 `[]` → nil 表示未提供，非 nil 空切片表示提供了空数组。
- T11 `AgentToolResult.structuredContent` 区分 undefined 与 JSON null → 两者都用 nil 表示 → `any` 无法区分；agent-core 只判断“是否提供”，null 结构化内容不在源码用例中。
- T12 `ToolCallHooks = Pick<AgentLoopConfig, "beforeToolCall" | "afterToolCall">` → 独立结构体，被 AgentLoopConfig 与 RunToolCallOptions 嵌入 → Go 无 Pick。

### 校验（validation.ts）

- V1 `coerceWithJsonSchema` 中 `Value.Convert` → 未调用；`TYPEBOX_KIND in schema` 的分支判断 → 恒走纯 JSON Schema 分支 → 已核对 typebox 1.3.27 源码：Value.Convert 只处理带 `~kind` 的 typebox schema，对纯 JSON Schema 为 no-op；Go 侧 schema 都是 `*jsonschema.Schema`，不存在 typebox Kind。
- V2 `getValidator` 的 WeakMap 缓存 → 移除，每次 Resolve → Go 无不阻止回收的弱引用映射；按指针缓存会泄漏且在 schema 被修改后返回过期结果。
- V3 typebox `Compile/Check/Errors` → jsonschema-go `Resolve/Validate`。错误消息为 `Validation failed for tool "<name>":\n  - <jsonschema-go 错误>\n\nReceived arguments:\n<JSON>`；jsonschema-go 只返回第一条错误，措辞与 typebox 不同；formatValidationPath 因此不再需要，未移植 → 规格指定 jsonschema-go。
- V4 jsonschema-go `Resolve` 要求 schema 构成树：同一子 schema 指针在一棵 schema 中出现两次会解析失败（返回校验错误）；typebox 允许共享 → 依赖库限制。工具作者需为每处使用构造独立的子 schema。
- V5 typebox 与 jsonschema-go 的格式、关键字支持并非逐一等价（如 `format`、`$ref` 解析范围）→ 未逐项抹平 → 移植阶段以 jsonschema-go 语义为准，差异留待收敛阶段评估。
- V6 `Received arguments` 中 `JSON.stringify(args, null, 2)` → Go 的 map 按键排序输出 → Go encoding/json 不保留插入顺序。
- V7 JS `typeof`/`Number()`/`String()`/`trim()` 的强制转换语义 → 由 go_helpers 中 js* 系列辅助实现，Go 各整数/浮点类型都视为 number。

### Transcript 与类型

- M1 `SystemMessage.sections: Record<string, string | null>` → `Sections []SystemSection{Name, Value *string}`，按声明顺序保存；JS 对象中整数形键会被提前排序，该行为不复现 → Go map 无序，切片保留源码依赖的插入顺序。
- M2 JS Map（getCurrentTools、getCurrentSystemMessage 的 sections）→ orderedMap，set 已存在键保持原位，delete 后再 set 追加到末尾。
- M3 `isSystemMessage` 只看 `role === "system"` → 额外要求是 `*SystemMessage`；自定义消息返回 role "system" 但不是 SystemMessage 时按非 system 处理 → 源码随后读取 SystemMessage 字段，Go 中必须类型断言。
- M4 `TranscriptContext` 的 brand（仅 normalizeContext 可产生）→ 普通结构体，不强制 → Go 无 nominal brand；调用方约定只经 NormalizeContext 构造。
- M5 `contentText(content: string | Content[])` → 收窄为 `SystemContent` → 移植范围内只用于 SystemMessage.content。
- M6 ai `ThinkingLevel`（无 off）与 agent `ThinkingLevel`（含 off）→ 合并为一个 `ThinkingLevel` 类型，`""` 表示未设置 → 两者字面量相同，分开会在 agent 与 options 之间引入无意义的转换。
- M7 `Model` → 移植 agent-core 读取的字段；`inputLimits`、`compat` 为 `any`；`getModel` 模型目录不移植，测试使用字面量 Model → model-schema / compat-schema 与目录不在移植范围。
- M8 Usage token 计数 → `int64`；可选的 cacheWrite1h / reasoning 用 `*int64`。
- M9 消息与事件结构体不加 JSON tag（Tool 除外，用于 toToolDeclaration / declarationsEqual 的 JSON 往返）→ 移植阶段不涉及持久化格式。
- M10 `AgentMessage`（CustomAgentMessages 声明合并）→ `interface{ Role() string }`；`Message` 额外带未导出方法 `isMessage()` 限定为四种 LLM 消息 → Go 无声明合并。
- M11 回调签名：凡源码接收 signal 的回调，Go 以 ctx 为第一个参数；不接收 signal 的回调（convertToLlm、getApiKey、getSteeringMessages 等）不带 ctx；所有回调返回 error 表示 throw → 规格映射表。
- M12 mustMarshalJSON 在序列化失败时 panic → 源码在这些位置同样不处理 JSON.stringify 异常；Go 中 schema 均可序列化，失败属于不变量破坏。

### Agent 类

- A1 `Agent.prompt` 的两个重载 → `Prompt(input any, images ...*ImageContent)`，input 取 string、AgentMessage 或 []AgentMessage，其他类型返回 error → Go 无重载。
- A2 `agent.state.messages.push(x)`（getter 返回内部数组，push 直接生效）→ 不可表达；必须 `SetMessages(append(Messages(), x))` → Messages() 返回切片头副本，append 不回写。对应测试已按此改写。
- A3 AgentState 字段 → 由互斥锁保护的访问器方法；运行状态（activeRun）、队列、listeners 各有独立锁 → run 在独立 goroutine 中执行，外部读取与 listener 内的 Steer/FollowUp 会并发发生。
- A4 listeners `Set<fn>`（同一函数重复订阅只保留一份）→ 每次 Subscribe 一个独立条目，以条目指针删除；emit 时对快照迭代 → Go 函数值不可比较。
- A5 并发调用 Prompt：源码在同步检查 activeRun 后才进入 run，Go 中检查与启动之间存在窗口，两个并发 Prompt 可能都通过检查后由 runWithLifecycle 再次拒绝，此时返回 runWithLifecycle 的 `Agent is already processing.`（源码中该分支在单线程下不可达）→ goroutine 真并发。
- A6 `Agent.signal`（AbortSignal | undefined）→ `Signal() context.Context`，无运行时返回 nil；run 结束时不调用 cancel，与源码不 abort 已完成 run 的行为一致。
- A7 `waitForIdle()` 返回 Promise → `WaitForIdle()` 阻塞；`Agent.sessionId` 等 getter/setter 属性 → 导出字段。
- A8 `new Agent(options)` → `NewAgent(*AgentOptions) (*Agent, error)`；无默认 streamFn 时返回 getDefaultStreamFn 的错误而非 throw。

## 测试移植

两个源测试文件的全部用例均已移植，`it.each` 展开为对应数量的子测试：`agent-loop.test.ts` 36 个声明 / 38 个用例，`agent.test.ts` 35 个声明 / 40 个用例，共 78 个子测试，无 `t.Skip`。断言与源码一一对应；以下为语言差异导致的写法调整（不放宽断言）：

- 源码 streamFn 在 `queueMicrotask` 中 push 事件 → Go mock 在 StreamFn 内同步 emit 后返回 `nil, nil`（L1）。
- 轮询 `options.signal.aborted` 的 mock → 阻塞在 `<-ctx.Done()` 后发出 aborted error。
- `Promise`/`createDeferred` → channel；`setTimeout(resolve, ms)` → `time.Sleep` / `time.AfterFunc`；不 await 的 `agent.prompt()` → goroutine 中运行并通过 channel 取结果。
- “waitForIdle should wait for async subscribers”：源码 prompt 同步建立 activeRun；Go 中 Prompt 在 goroutine 启动，测试先等待 StreamFn 被调用，再调用 WaitForIdle，否则 WaitForIdle 可能在 run 建立前直接返回。
- 跨 goroutine 读写的计数与记录（并行工具、listener）使用 atomic 或带锁的 recorder。
- `getModel(...)` → 测试内字面量 Model（M7）。
- `Type.Object({...})` → `jsonschema.Schema{Type: "object", Properties, Required}`，所有属性必填，与 typebox 默认一致。
- “should build provider context exclusively from transcript messages” 中 `Object.keys(context)` 只含 messages → 以反射断言 TranscriptContext 只有一个字段。
- “declares tool loadout changes…” 中 `expect.any(Number)` 的 timestamp → 断言非零后代入比较；含 schema 的消息以 JSON 序列化比较；`not.toHaveProperty("execute")` 由 ToolsAdded 元素类型 `*Tool` 在编译期保证。
- “should update state with mutators”：`agent.state.messages.push` 改为 SetMessages(append(...))（A2）；`not.toBe` 副本断言改为比较切片首元素地址。
- “should ignore tool updates after the tool execution settles” 中 `process.on("unhandledRejection")` → Go 无对应机制，迟到的 update 调用不 panic、不产生事件即满足；其余断言照搬。
- `expect(() => agent.abort()).not.toThrow()` → 直接调用 Abort，不 panic 即通过。

两个测试文件分属 `agentcore` 与 `agentcore_test` 包：两份源测试定义了同名但签名不同的辅助函数（createUserMessage、createAssistantMessage），agent.test.ts 只使用公开 API，放入外部测试包可保持辅助函数与源码同名。
