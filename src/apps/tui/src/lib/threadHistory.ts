import type { ApiClient } from "../api/client"
import { parseSSE } from "../api/sse"
import type { ThreadMessage } from "../api/types"
import { foldRunEvents, type ChatTurn } from "../store/chat"
import type { AssistantTurnUi } from "./assistantTurn"
import { toRunEventRaw, type RunEventRaw } from "./runTurns"
import { imagePlaceholder, referencedImageIds } from "./imagePlaceholders"

// 消息给出轮次和用户输入，助手内容用 run 事件重新 fold，和实时渲染保持同一模型（含 thinking 与工具调用）
export async function loadThreadTurns(client: ApiClient, threadId: string): Promise<ChatTurn[]> {
  const messages = await client.listThreadMessages(threadId)
  const assistants = await Promise.all(messages.map((message) =>
    message.role === "assistant" ? loadAssistantTurns(client, message) : Promise.resolve(null),
  ))

  const turns: ChatTurn[] = []
  messages.forEach((message, index) => {
    if (message.role === "user") {
      turns.push({ userInput: formatUserMessage(message), assistant: null })
      return
    }
    const runTurns = assistants[index]
    if (!runTurns) return
    runTurns.forEach((turn, turnIndex) => {
      const last = turns[turns.length - 1]
      if (turnIndex === 0 && last && last.assistant === null) last.assistant = turn.assistant
      else turns.push(turn)
    })
  })
  return turns
}

// steer 不落 messages 表，只存在于 run 事件里；按 run.steering_injected 切分，和实时展示一致。
// 第一项的 userInput 为空，由调用方接到触发该 run 的用户消息上
async function loadAssistantTurns(client: ApiClient, message: ThreadMessage): Promise<ChatTurn[]> {
  if (message.run_id) {
    const turns = splitSteeredTurns(await loadRunEvents(client, message.run_id))
    if (turns.some((turn) => turn.userInput || (turn.assistant?.segments.length ?? 0) > 0)) return turns
  }
  // 没有 run 或事件里没有可展示内容（例如外部写入的消息），只剩消息正文
  const assistant: AssistantTurnUi = { segments: message.content.trim() ? [{ type: "text", content: message.content }] : [] }
  return [{ userInput: "", assistant }]
}

function splitSteeredTurns(events: RunEventRaw[]): ChatTurn[] {
  const turns: ChatTurn[] = []
  let userInput = ""
  let pending: RunEventRaw[] = []
  const flush = () => turns.push({ userInput, assistant: foldRunEvents(pending) })
  for (const event of events) {
    const content = event.type === "run.steering_injected" ? event.data?.content : undefined
    if (typeof content !== "string" || !content.trim()) {
      pending.push(event)
      continue
    }
    flush()
    userInput = content.trim()
    pending = []
  }
  flush()
  return turns
}

async function loadRunEvents(client: ApiClient, runId: string): Promise<RunEventRaw[]> {
  const response = await client.fetchRunEvents(runId)
  if (!response.ok) {
    await response.body?.cancel()
    throw new Error(`load run ${runId} events failed: ${response.status}`)
  }
  const events: RunEventRaw[] = []
  for await (const event of parseSSE(response)) {
    events.push(toRunEventRaw(event))
  }
  return events
}

function formatUserMessage(message: ThreadMessage): string {
  const parts = message.content_json?.parts
  if (!parts) return message.content
  const text = parts.flatMap((part) => part.type === "text" ? [part.text] : []).join("\n\n")
  // 新消息的文本里已经带 [Image #N]；早期消息没有占位，按顺序补上
  if (referencedImageIds(text).length > 0) return text
  const images = parts.filter((part) => part.type === "image").map((_, index) => imagePlaceholder(index + 1))
  return [text, images.join(" ")].filter(Boolean).join("\n")
}
