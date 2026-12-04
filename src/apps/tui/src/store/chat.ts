import { batch, createSignal } from "solid-js"
import { createStore, produce } from "solid-js/store"
import {
  createEmptyAssistantTurnFoldState,
  foldAssistantTurnEvent,
  snapshotAssistantTurn,
  type AssistantTurnFoldState,
  type AssistantTurnUi,
} from "../lib/assistantTurn"
import type { RunEventRaw } from "../lib/runTurns"
import type { MessageComposePayload } from "../api/types"

// ask_user 发出的表单请求；requestedSchema 由后端 askuser.ValidateAndNormalize 规范化
export interface RunInputRequest {
  requestId: string
  message: string
  fields: RunInputField[]
}

export interface RunInputField {
  key: string
  type: string
  title: string
  required: boolean
  options: string[]
}

// 历史与实时共用 fold 出的 AssistantTurnUi，归档时原样搬入，保证展开模式下历史也保留 thinking
export type ChatTurn = {
  userInput: string
  assistant: AssistantTurnUi | null
}

const [historyTurns, setHistoryTurns] = createStore<ChatTurn[]>([])
const [liveAssistantTurn, setLiveAssistantTurn] = createSignal<AssistantTurnUi | null>(null)
const [streaming, setStreaming] = createSignal(false)
const [pendingUserInput, setPendingUserInput] = createSignal<string | null>(null)
const [error, setError] = createSignal<string | null>(null)
const [debugInfo, setDebugInfo] = createSignal("")
const [activeRunId, setActiveRunId] = createSignal<string | null>(null)
// run 进行中按 Tab 排队的消息，run 结束后按顺序作为新消息发出
const [queuedMessages, setQueuedMessages] = createSignal<MessageComposePayload[]>([])
const [inputRequest, setInputRequest] = createSignal<RunInputRequest | null>(null)
let assistantTurnFoldState: AssistantTurnFoldState = createEmptyAssistantTurnFoldState()

export {
  historyTurns,
  liveAssistantTurn,
  streaming, setStreaming,
  pendingUserInput,
  error, setError,
  debugInfo, setDebugInfo,
  activeRunId, setActiveRunId,
  queuedMessages,
  inputRequest, setInputRequest,
}

export function enqueueMessage(payload: MessageComposePayload) {
  setQueuedMessages((items) => [...items, payload])
}

export function enqueueFront(payload: MessageComposePayload) {
  setQueuedMessages((items) => [payload, ...items])
}

export function dequeueMessage(): MessageComposePayload | null {
  const [next, ...rest] = queuedMessages()
  if (!next) return null
  setQueuedMessages(rest)
  return next
}

// steer 进入上下文时把它当作新的一轮：之前的助手输出归档，后续输出接在 steer 消息之后
export function startSteeredTurn(input: string) {
  batch(() => {
    archiveLiveTurn()
    resetLiveState(input)
  })
}

function archiveLiveTurn() {
  const userInput = pendingUserInput()
  const assistant = liveAssistantTurn()
  if (userInput === null && assistant === null) return
  setHistoryTurns(produce((items) => {
    items.push({ userInput: userInput ?? "", assistant })
  }))
}

function resetLiveState(nextPendingUserInput: string | null) {
  assistantTurnFoldState = createEmptyAssistantTurnFoldState()
  setLiveAssistantTurn(null)
  setPendingUserInput(nextPendingUserInput)
}

export function startLiveTurn(input: string) {
  batch(() => {
    archiveLiveTurn()
    resetLiveState(input)
  })
}

function foldsIntoAssistantTurn(event: RunEventRaw): boolean {
  return event.type === "message.delta" || event.type === "tool.call" || event.type === "tool.result"
}

export function appendRunEvent(event: RunEventRaw) {
  if (!foldsIntoAssistantTurn(event)) return
  foldAssistantTurnEvent(assistantTurnFoldState, event)
  setLiveAssistantTurn(snapshotAssistantTurn(assistantTurnFoldState))
}

export function foldRunEvents(events: RunEventRaw[]): AssistantTurnUi {
  const state = createEmptyAssistantTurnFoldState()
  for (const event of events) {
    if (foldsIntoAssistantTurn(event)) foldAssistantTurnEvent(state, event)
  }
  return snapshotAssistantTurn(state)
}

// 恢复会话：用服务端历史替换当前展示
export function replaceHistory(turns: ChatTurn[]) {
  batch(() => {
    setHistoryTurns(turns)
    resetLiveState(null)
    setError(null)
  })
}

export function commitLiveTurns() {
  batch(() => {
    archiveLiveTurn()
    resetLiveState(null)
  })
}

export function clearChat() {
  setHistoryTurns([])
  assistantTurnFoldState = createEmptyAssistantTurnFoldState()
  setLiveAssistantTurn(null)
  setStreaming(false)
  setPendingUserInput(null)
  setError(null)
  setDebugInfo("")
  setQueuedMessages([])
  setInputRequest(null)
}
