import { createEffect, onCleanup, onMount, Show } from "solid-js"
import { useRenderer } from "@opentui/solid"
import { ChatView } from "./ChatView"
import { ModelSelect } from "./ModelSelect"
import { SessionList } from "./SessionList"
import { EffortSelect } from "./EffortSelect"
import type { ApiClient } from "../api/client"
import { createRunHandler } from "../hooks/useRun"
import { useKeybindings } from "../hooks/useKeybindings"
import {
  applyCurrentModel,
  applyCurrentPersona,
  currentModel,
  currentPersona,
  currentThreadId,
  currentThreadTitle,
  focusInput,
  overlay,
  setCurrentThreadTitle,
} from "../store/app"
import { defaultModel, listFlatModels } from "../lib/models"
import { handleSlashCommand } from "../lib/commands"
import { readLastModel } from "../lib/threadMode"
import { setDebugInfo, streaming } from "../store/chat"
import type { SubmitMode } from "./InputBar"
import type { MessageComposePayload } from "../api/types"

interface Props {
  client: ApiClient
}

export function App(props: Props) {
  const { submit, cancel } = createRunHandler(props.client)
  const renderer = useRenderer()
  useKeybindings()

  // 切换会话时取标题；新会话的标题稍后由 thread.title.updated 事件补上
  createEffect(() => {
    const threadId = currentThreadId()
    setCurrentThreadTitle(null)
    if (!threadId) return
    props.client.getThread(threadId)
      .then((thread) => {
        if (currentThreadId() === threadId) setCurrentThreadTitle(thread.title?.trim() || null)
      })
      .catch((err) => setDebugInfo(`thread:title ${err instanceof Error ? err.message : String(err)}`))
  })

  createEffect(() => {
    const title = currentThreadTitle()
    renderer.setTerminalTitle(title ? `${title} · Arkloop` : "Arkloop")
  })
  onCleanup(() => renderer.setTerminalTitle(""))

  onMount(async () => {
    if (!currentPersona()) {
      applyCurrentPersona("work", "Work")
    }
    if (currentModel()) return
    const models = await listFlatModels(props.client).catch(() => [])
    const lastModel = readLastModel()
    const model = (lastModel ? models.find((item) => item.id === lastModel) : null) ?? defaultModel(models)
    if (!model) return
    applyCurrentModel(model.id, model.label, model.supportsReasoning, model.contextLength)
  })

  async function submitInput(payload: MessageComposePayload, mode: SubmitMode) {
    if (!streaming() && payload.images.length === 0 && payload.text && await handleSlashCommand(props.client, payload.text)) return
    await submit(payload, mode)
  }

  return (
    <box
      flexDirection="column"
      width="100%"
      height="100%"
      onMouseOver={() => {
        if (!overlay()) focusInput()
      }}
    >
      <ChatView onSubmit={submitInput} onCancel={cancel} />
      <Show when={overlay() === "model"}>
        <ModelSelect client={props.client} />
      </Show>
      <Show when={overlay() === "session"}>
        <SessionList client={props.client} />
      </Show>
      <Show when={overlay() === "effort"}>
        <EffortSelect />
      </Show>
    </box>
  )
}
