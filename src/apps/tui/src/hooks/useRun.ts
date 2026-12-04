import type { ApiClient } from "../api/client"
import type {
  MessageComposePayload,
  MessageContentPart,
  PendingImageAttachment,
  UploadedThreadAttachment,
} from "../api/types"
import { streamRun } from "../api/sse"
import type { SSEEvent } from "../api/types"
import type { RunInputField, RunInputRequest } from "../store/chat"
import {
  activeRunId,
  commitLiveTurns,
  dequeueMessage,
  enqueueFront,
  enqueueMessage,
  inputRequest,
  setActiveRunId,
  setInputRequest,
  startSteeredTurn,
  streaming,
  setStreaming,
  setError,
  setDebugInfo,
  startLiveTurn,
  appendRunEvent,
  liveAssistantTurn,
} from "../store/chat"
import { currentEffort, currentModel, currentPersona, setCurrentThreadId, setCurrentThreadTitle, setTokenUsage, tokenUsage, currentThreadId } from "../store/app"
import { writeThreadMode } from "../lib/threadMode"
import { toRunEventRaw } from "../lib/runTurns"

export function createRunHandler(client: ApiClient) {
  // 已提交但还没收到 run.steering_injected 的 steer。最后一次轮询之后到达的输入不会被
  // 当前 run 消费，run 结束时把它们按顺序作为新消息补发
  let pendingSteers: MessageComposePayload[] = []

  // run 进行中：Enter 走 steer（注入当前 run），Tab 走 queue（run 结束后再发）
  async function submit(input: MessageComposePayload, mode: "steer" | "queue") {
    const runId = activeRunId()
    if (!streaming() || !runId) {
      await sendMessage(input)
      return
    }
    const request = inputRequest()
    if (request) {
      await answerInputRequest(runId, request, input.text)
      return
    }
    // 后端 steer 只接收文本，带图片的消息只能排队
    if (mode === "queue" || input.images.length > 0) {
      enqueueMessage(input)
      return
    }
    const steer = { ...input, text: input.text.trim() }
    pendingSteers.push(steer)
    try {
      await client.provideRunInput(runId, steer.text)
    } catch (err) {
      pendingSteers = pendingSteers.filter((item) => item !== steer)
      setError(err instanceof Error ? err.message : String(err))
    }
  }

  async function answerInputRequest(runId: string, request: RunInputRequest, text: string) {
    const answers = parseInputAnswers(request, text)
    if (typeof answers === "string") {
      setError(answers)
      return
    }
    try {
      await client.provideRunInput(runId, JSON.stringify(answers))
      setError(null)
      setInputRequest(null)
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err))
    }
  }

  async function cancel() {
    const runId = activeRunId()
    if (!runId) return
    try {
      await client.cancelRun(runId)
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err))
    }
  }

  async function sendMessage(input: MessageComposePayload) {
    // 文本里已带 [Image #N] 占位，直接作为待发送预览
    const preview = input.text.trim()
    if (!preview) return
    setError(null)
    try {
      let threadId = currentThreadId()
      setDebugInfo(`send:start thread=${threadId ?? "new"} model=${currentModel() || "auto"} effort=${currentEffort()}`)
      if (!threadId) {
        const thread = await client.createThread()
        threadId = thread.id
        writeThreadMode(threadId, "work")
        setCurrentThreadId(threadId)
        setDebugInfo(`thread:created id=${threadId.slice(0, 8)}`)
      }

      startLiveTurn(preview)
      const uploads = await Promise.all(input.images.map((image) => uploadImage(client, image)))
      await client.addMessage(threadId, buildCreateMessageRequest(input.text, uploads))
      setDebugInfo(`message:created thread=${threadId.slice(0, 8)} chars=${input.text.length} images=${uploads.length}`)

      const run = await client.createRun(threadId, {
        ...(currentModel() ? { model: currentModel() } : {}),
        persona_id: currentPersona() || "work",
        ...(currentEffort() ? { reasoning_mode: currentEffort() } : {}),
      })
      setDebugInfo(`run:created id=${run.run_id.slice(0, 8)}`)
      setActiveRunId(run.run_id)
      setStreaming(true)

      await streamRun(
        client,
        run.run_id,
        (event: SSEEvent) => {
          appendRunEvent(toRunEventRaw(event))

          switch (event.type) {
            case "run.steering_injected": {
              const content = event.data.content
              if (typeof content === "string" && content.trim()) {
                const text = content.trim()
                const index = pendingSteers.findIndex((item) => item.text === text)
                if (index >= 0) pendingSteers.splice(index, 1)
                startSteeredTurn(text)
              }
              break
            }
            case "run.input_requested": {
              setInputRequest(parseInputRequest(event.data))
              break
            }
            case "run.resumed": {
              setInputRequest(null)
              break
            }
            case "thread.title.updated": {
              const title = event.data.title
              if (typeof title === "string" && title.trim()) setCurrentThreadTitle(title.trim())
              break
            }
            case "llm.turn.completed": {
              updateUsage(event)
              break
            }
            case "run.completed": {
              updateUsage(event)
              if (!liveAssistantTurn()) {
                commitLiveTurns()
              }
              setStreaming(false)
              ringBell()
              break
            }
            case "run.failed": {
              if (!liveAssistantTurn()) {
                commitLiveTurns()
              }
              const errMsg = (event.data.error as string) ?? "Run failed"
              setError(errMsg)
              setStreaming(false)
              ringBell()
              break
            }
            case "run.cancelled":
            case "run.interrupted": {
              if (!liveAssistantTurn()) {
                commitLiveTurns()
              }
              setStreaming(false)
              break
            }
          }
        },
        { onTrace: createSSETraceWriter(client, run.run_id) },
      )
    } catch (err) {
      setStreaming(false)
      setDebugInfo(`send:error ${err instanceof Error ? err.message : String(err)}`)
      setError(err instanceof Error ? err.message : String(err))
    } finally {
      setActiveRunId(null)
      setInputRequest(null)
    }
    const unconsumed = pendingSteers
    pendingSteers = []
    const next = unconsumed.shift() ?? dequeueMessage()
    for (const item of unconsumed.reverse()) enqueueFront(item)
    if (next) await sendMessage(next)
  }

  return { submit, cancel }
}

// 响铃交给终端处理：声音、Dock 跳动或 tmux 窗口标记由用户的终端设置决定
function ringBell() {
  process.stdout.write("\x07")
}

function parseInputRequest(data: Record<string, unknown>): RunInputRequest | null {
  const requestId = typeof data.request_id === "string" ? data.request_id : ""
  if (!requestId) return null
  const schema = (data.requestedSchema ?? {}) as {
    properties?: Record<string, Record<string, unknown>>
    required?: string[]
    _fieldOrder?: string[]
  }
  const properties = schema.properties ?? {}
  const order = schema._fieldOrder ?? Object.keys(properties)
  const fields: RunInputField[] = order.flatMap((key) => {
    const prop = properties[key]
    if (!prop) return []
    return [{
      key,
      type: typeof prop.type === "string" ? prop.type : "string",
      title: typeof prop.title === "string" && prop.title ? prop.title : key,
      required: (schema.required ?? []).includes(key),
      options: fieldOptions(prop),
    }]
  })
  return { requestId, message: typeof data.message === "string" ? data.message : "", fields }
}

function fieldOptions(prop: Record<string, unknown>): string[] {
  const source = prop.type === "array" ? (prop.items as Record<string, unknown> | undefined) ?? {} : prop
  if (Array.isArray(source.enum)) return source.enum.filter((item): item is string => typeof item === "string")
  const oneOf = Array.isArray(source.oneOf) ? source.oneOf : Array.isArray(source.anyOf) ? source.anyOf : []
  return oneOf.flatMap((item) => {
    const value = (item as { const?: unknown }).const
    return typeof value === "string" ? [value] : []
  })
}

// 单字段直接取整行作答；多字段每行一个 key=value。选项字段接受选项值或 1 起的序号
function parseInputAnswers(request: RunInputRequest, text: string): Record<string, unknown> | string {
  const trimmed = text.trim()
  const raw: Record<string, string> = {}
  if (request.fields.length === 1) {
    raw[request.fields[0]!.key] = trimmed
  } else {
    for (const line of trimmed.split("\n")) {
      const index = line.indexOf("=")
      if (index <= 0) continue
      raw[line.slice(0, index).trim()] = line.slice(index + 1).trim()
    }
  }
  const answers: Record<string, unknown> = {}
  for (const field of request.fields) {
    const value = raw[field.key]
    if (value === undefined || value === "") {
      if (field.required) return `missing ${field.key}`
      continue
    }
    const parsed = parseFieldValue(field, value)
    if (parsed === undefined) return `invalid ${field.key}: ${value}`
    answers[field.key] = parsed
  }
  return answers
}

function parseFieldValue(field: RunInputField, value: string): unknown {
  const pick = (item: string) => {
    if (field.options.length === 0) return item
    const index = Number(item)
    if (Number.isInteger(index) && index >= 1 && index <= field.options.length) return field.options[index - 1]
    return field.options.includes(item) ? item : undefined
  }
  switch (field.type) {
    case "boolean":
      if (["y", "yes", "true", "1"].includes(value.toLowerCase())) return true
      if (["n", "no", "false", "0"].includes(value.toLowerCase())) return false
      return undefined
    case "number":
    case "integer": {
      const number = Number(value)
      if (!Number.isFinite(number) || (field.type === "integer" && !Number.isInteger(number))) return undefined
      return number
    }
    case "array": {
      const items = value.split(",").map((item) => pick(item.trim()))
      return items.every((item) => item !== undefined) ? items : undefined
    }
    default:
      return pick(value)
  }
}

function uploadImage(client: ApiClient, image: PendingImageAttachment): Promise<UploadedThreadAttachment> {
  const file = new File([image.bytes], image.filename, { type: image.mimeType })
  return client.uploadStagingAttachment(file).then((upload) => {
    if (upload.kind !== "image") {
      throw new Error("Uploaded attachment is not an image")
    }
    return upload
  })
}

function buildCreateMessageRequest(text: string, uploads: UploadedThreadAttachment[]) {
  const normalizedText = text.trim()
  if (uploads.length === 0) {
    return { content: normalizedText }
  }

  const parts: MessageContentPart[] = []
  if (normalizedText) {
    parts.push({ type: "text", text: normalizedText })
  }
  for (const upload of uploads) {
    parts.push({
      type: "image",
      attachment: {
        key: upload.key,
        filename: upload.filename,
        mime_type: upload.mime_type,
        size: upload.size,
      },
    })
  }
  return {
    ...(normalizedText ? { content: normalizedText } : {}),
    content_json: { parts },
  }
}

function updateUsage(event: SSEEvent) {
  const usage = event.data.usage as {
    input_tokens?: number
    output_tokens?: number
    cache_read_input_tokens?: number
    cache_creation_input_tokens?: number
  } | undefined
  if (!usage) return
  const input = usage.input_tokens ?? 0
  const cacheRead = usage.cache_read_input_tokens ?? 0
  const realPrompt = event.data.last_real_prompt_tokens as number | undefined
  const prev = tokenUsage()
  setTokenUsage({
    input: prev.input + input,
    output: prev.output + (usage.output_tokens ?? 0),
    context: realPrompt ?? (input + cacheRead),
  })
}

function createSSETraceWriter(client: ApiClient, runId: string) {
  if (!client.sseTraceEnabled()) return undefined

  return (event: string, fields: Record<string, unknown>) => {
    const payload = {
      ts: new Date().toISOString(),
      event,
      run_id: runId,
      ...fields,
    }
    process.stderr.write(`${JSON.stringify(payload)}\n`)
  }
}
