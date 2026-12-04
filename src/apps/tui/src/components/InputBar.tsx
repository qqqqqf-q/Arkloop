import type { KeyEvent, TextareaRenderable } from "@opentui/core"
import { usePaste, useRenderer } from "@opentui/solid"
import { createEffect, createMemo, createSignal, For, Show, type Accessor } from "solid-js"
import type { MessageComposePayload, PendingImageAttachment } from "../api/types"
import { effortSymbol, formatEffort } from "../lib/effort"
import { addEntry, historyDown, historyUp, loadHistory, saveHistory } from "../lib/history"
import { inputRequest, queuedMessages, streaming, type RunInputRequest } from "../store/chat"
import { CHAT_CONTENT_GUTTER, CHAT_PREFIX_WIDTH } from "../lib/chatLayout"
import { activeText, tuiTheme } from "../lib/theme"
import { readSystemClipboardImage, resolvePastedImage } from "../lib/clipboard"
import { imagePlaceholder, referencedImageIds, trailingPlaceholderLength } from "../lib/imagePlaceholders"
import {
  connected,
  currentEffort,
  currentModelLabel,
  currentModelSupportsReasoning,
  currentPersonaLabel,
  currentThreadId,
  exitConfirmPending,
  expandedView,
  registerInputFocus,
  setExitConfirmPending,
  setOverlay,
  tokenUsage,
} from "../store/app"

export type SubmitMode = "steer" | "queue"

interface Props {
  onSubmit: (payload: MessageComposePayload, mode: SubmitMode) => void | Promise<void>
  onCancel: () => void
}

interface SlashCommand {
  command: string
  insert: string
  description: string
}

const keyBindings = [
  { name: "return", action: "submit" as const },
  { name: "return", meta: true, action: "newline" as const },
]

const slashCommands: SlashCommand[] = [
  { command: "/models", insert: "/models", description: "打开 model 选择器" },
  { command: "/effort", insert: "/effort ", description: "设置思考强度" },
  { command: "/sessions", insert: "/sessions", description: "打开会话列表" },
  { command: "/new", insert: "/new", description: "新建会话" },
  { command: "/model <name>", insert: "/model ", description: "直接切换模型" },
  { command: "/effort <level>", insert: "/effort ", description: "none|minimal|low|medium|high|max" },
]

// 编号跨消息递增，和输入历史里残留的占位符不会撞号
let nextImageId = 1

export function InputBar(props: Props) {
  let input: TextareaRenderable
  const renderer = useRenderer()
  const [text, setText] = createSignal("")
  const pastedImages = new Map<number, PendingImageAttachment>()
  const [selectedIndex, setSelectedIndex] = createSignal(0)
  const [historyBrowsing, setHistoryBrowsing] = createSignal(false)

  // input history
  let history = loadHistory()
  let historyCursor = -1
  let draft = ""
  let exitConfirmTimer: ReturnType<typeof setTimeout> | null = null

  const suggestions = createMemo(() => {
    if (historyBrowsing()) return []
    const value = text().trimStart()
    if (!value.startsWith("/")) return []
    const needle = value.toLowerCase()
    return slashCommands.filter((item) => item.command.toLowerCase().startsWith(needle) || item.command.toLowerCase().includes(needle))
  })

  const activeSuggestion = createMemo(() => suggestions()[selectedIndex()] ?? suggestions()[0])
  const connectionText = () => connected() ? "connected" : "offline"
  const connectionColor = () => connected() ? tuiTheme.success : tuiTheme.error
  const usageText = () => {
    const usage = tokenUsage()
    const parts: string[] = []
    if (usage.input > 0 || usage.output > 0) {
      parts.push(`usage ${formatTokenCount(usage.input)}/${formatTokenCount(usage.output)}`)
    }
    if (usage.context > 0) {
      parts.push(`ctx ${formatTokenCount(usage.context)}`)
    }
    return parts.length > 0 ? parts.join(" · ") : null
  }

  const hintText = () => {
    if (suggestions().length > 0) return "tab 补全"
    if (expandedView()) return "ctrl+o 收起"
    if (inputRequest()) return "enter 回答 · esc 取消"
    if (streaming()) return "enter 插话 · tab 排队 · esc 取消"
    return "/ 命令"
  }

  const placeholderText = () => {
    const request = inputRequest()
    if (request) return request.fields.length === 1 ? "Answer..." : "key=value per line..."
    return streaming() ? "Steer the running task..." : "Type a message or / for commands..."
  }

  usePaste((event) => {
    if (!input || input.isDestroyed || !input.focused) return
    const image = resolvePastedImage(event)
    if (!image) return
    event.preventDefault()
    attachImage(image)
  })

  function attachImage(image: PendingImageAttachment) {
    const id = nextImageId++
    pastedImages.set(id, image)
    input.insertText(imagePlaceholder(id))
    input.focus()
  }

  function clearComposer() {
    input?.clear()
    setText("")
    pastedImages.clear()
    setHistoryBrowsing(false)
  }

  function submit(mode: SubmitMode = "steer") {
    if (!input || input.isDestroyed) return
    const value = (input.plainText ?? "").trim()
    if (!value) return
    const pendingImages = referencedImageIds(value)
      .map((id) => pastedImages.get(id))
      .filter((image): image is PendingImageAttachment => image !== undefined)
    props.onSubmit({ text: value, images: pendingImages }, mode)
    if (value) {
      history = addEntry(history, value)
      saveHistory(history)
    }
    historyCursor = -1
    draft = ""
    clearComposer()
  }

  createEffect(() => {
    if (!input || input.isDestroyed) return
    if (!input.focused) input.focus()
  })

  createEffect(() => {
    registerInputFocus(() => {
      if (!input || input.isDestroyed) return
      input.focus()
    })
  })

  createEffect(() => {
    const items = suggestions()
    if (items.length === 0) {
      setSelectedIndex(0)
      return
    }
    if (selectedIndex() > items.length - 1) {
      setSelectedIndex(items.length - 1)
    }
  })

  function replaceWithSuggestion(command: string) {
    if (!input || input.isDestroyed) return
    input.setText(command)
    setText(input.plainText ?? "")
    setHistoryBrowsing(false)
    input.focus()
  }

  function handleKeyDown(event: KeyEvent) {
    // Ctrl+C three-tier logic
    if (event.ctrl && event.name === "c") {
      event.preventDefault()
      const value = (input?.plainText ?? "").trim()
      const hasDraft = value.length > 0

      // tier 1: input has content — clear and save to history
      if (hasDraft) {
        if (value) {
          history = addEntry(history, value)
          saveHistory(history)
        }
        historyCursor = -1
        draft = ""
        setHistoryBrowsing(false)
        clearComposer()
        setExitConfirmPending(false)
        if (exitConfirmTimer) clearTimeout(exitConfirmTimer)
        exitConfirmTimer = null
        return
      }

      // tier 2: input empty, not confirming — enter confirm state
      if (!exitConfirmPending()) {
        setExitConfirmPending(true)
        exitConfirmTimer = setTimeout(() => {
          setExitConfirmPending(false)
          exitConfirmTimer = null
        }, 3000)
        return
      }

      // tier 3: already confirming — exit
      if (exitConfirmTimer) clearTimeout(exitConfirmTimer)
      renderer.destroy()
      const threadId = currentThreadId()
      if (threadId) {
        process.stderr.write(`\nTo resume this session:\n  ark --resume ${threadId}\n`)
      }
      process.exit(0)
    }

    // any other key resets exit confirm
    if (exitConfirmPending()) {
      setExitConfirmPending(false)
      if (exitConfirmTimer) clearTimeout(exitConfirmTimer)
      exitConfirmTimer = null
    }

    if (event.name === "escape" && streaming() && suggestions().length === 0) {
      event.preventDefault()
      props.onCancel()
      return
    }

    // run 进行中 Tab 把消息排到本次 run 之后；ask_user 等待回答时不排队
    if (event.name === "tab" && streaming() && !inputRequest() && suggestions().length === 0) {
      event.preventDefault()
      submit("queue")
      return
    }

    // 剪贴板只有图片时终端不会发出 paste 事件，截图只能靠 Ctrl+V 主动读系统剪贴板
    if (event.ctrl && event.name === "v") {
      const image = readSystemClipboardImage()
      if (!image) return
      event.preventDefault()
      attachImage(image)
      return
    }

    // 占位符整体删除，避免留下半截 [Image #
    if (event.name === "backspace" && input) {
      // cursorOffset 按显示宽度计（中文占 2），要用同单位的 getTextRange 取光标前文本
      const length = trailingPlaceholderLength(input.getTextRange(0, input.cursorOffset))
      if (length > 0) {
        event.preventDefault()
        for (let i = 0; i < length; i++) input.deleteCharBackward()
        return
      }
    }

    // slash command suggestions take priority
    if (suggestions().length > 0) {
      if (event.name === "up") {
        event.preventDefault()
        setSelectedIndex((prev) => (prev <= 0 ? suggestions().length - 1 : prev - 1))
        return
      }

      if (event.name === "down") {
        event.preventDefault()
        setSelectedIndex((prev) => (prev >= suggestions().length - 1 ? 0 : prev + 1))
        return
      }

      if (event.name === "tab") {
        event.preventDefault()
        const next = activeSuggestion()
        if (!next) return
        replaceWithSuggestion(next.insert)
        return
      }

      if (event.name === "return") {
        const value = (input?.plainText ?? "").trim()
        if (value.startsWith("/") && !slashCommands.some((item) => item.command === value) && activeSuggestion()) {
          event.preventDefault()
          replaceWithSuggestion(activeSuggestion()!.insert)
        }
      }
      return
    }

    // history navigation (no suggestions active)
    if (event.name === "up") {
      const current = (input?.plainText ?? "")
      if (historyCursor < 0) draft = current
      const [next, value] = historyUp(history, historyCursor, draft)
      if (next !== historyCursor) {
        event.preventDefault()
        historyCursor = next
        input?.setText(value)
        setText(value)
        setHistoryBrowsing(true)
      }
      return
    }

    if (event.name === "down") {
      if (historyCursor < 0) return
      const [next, value] = historyDown(history, historyCursor, draft)
      event.preventDefault()
      historyCursor = next
      input?.setText(value)
      setText(value)
      setHistoryBrowsing(next >= 0)
      return
    }
  }

  return (
    <box zIndex={40} width="100%" flexShrink={0} flexDirection="column">
      <Show when={inputRequest()}>
        {(request: Accessor<RunInputRequest>) => (
          <box flexDirection="column" width="100%" paddingLeft={CHAT_CONTENT_GUTTER + CHAT_PREFIX_WIDTH} paddingRight={1} paddingBottom={1}>
            <text content={request().message} fg={tuiTheme.warning ?? tuiTheme.primary} wrapMode="word" />
            <For each={request().fields}>
              {(field) => (
                <text
                  content={`${request().fields.length > 1 ? `${field.key}: ` : ""}${field.title}${field.required ? " *" : ""}${fieldHint(field.type, field.options)}`}
                  fg={tuiTheme.textMuted}
                  wrapMode="word"
                />
              )}
            </For>
          </box>
        )}
      </Show>
      <Show when={queuedMessages().length > 0}>
        <box flexDirection="column" width="100%" paddingLeft={CHAT_CONTENT_GUTTER + CHAT_PREFIX_WIDTH} paddingRight={1}>
          <For each={queuedMessages()}>
            {(item) => <text content={`↳ ${firstLine(item.text)}`} fg={tuiTheme.textMuted} truncate />}
          </For>
        </box>
      </Show>
      <box
        position="relative"
        width="100%"
        flexDirection="column"
        border={["top", "bottom"]}
        borderColor={tuiTheme.borderSubtle}
        onMouseOver={() => input?.focus()}
        onMouseDown={() => input?.focus()}
      >
        <Show when={suggestions().length > 0}>
          <box
            position="absolute"
            bottom="100%"
            left={0}
            right={0}
            zIndex={60}
            width="100%"
            paddingLeft={CHAT_CONTENT_GUTTER + CHAT_PREFIX_WIDTH}
            paddingRight={1}
          >
            <box flexDirection="column" width="100%" backgroundColor={tuiTheme.panel}>
              <For each={suggestions()}>
                {(item, index) => {
                  const active = () => index() === selectedIndex()
                  return (
                    <box
                      flexDirection="row"
                      justifyContent="space-between"
                      paddingLeft={2}
                      paddingRight={2}
                      backgroundColor={active() ? tuiTheme.primary : tuiTheme.panel}
                    >
                      <text content={item.command} fg={active() ? activeText : tuiTheme.text} />
                      <text content={item.description} fg={active() ? activeText : tuiTheme.textMuted} />
                    </box>
                  )
                }}
              </For>
            </box>
          </box>
        </Show>
        <box
          width="100%"
          flexDirection="row"
          alignItems="flex-start"
          paddingLeft={CHAT_CONTENT_GUTTER}
          paddingRight={1}
        >
          <box width={CHAT_PREFIX_WIDTH}>
            <text content="❯" fg={streaming() ? tuiTheme.primary : tuiTheme.text} />
          </box>
          <box flexGrow={1}>
            <textarea
              ref={(r: TextareaRenderable) => {
                input = r
              }}
              onSubmit={() => {
                setTimeout(() => setTimeout(() => submit(), 0), 0)
              }}
              onContentChange={() => {
                const value = input?.plainText ?? ""
                setText(value)
                if (historyBrowsing() && value !== historyValue(history, historyCursor, draft)) {
                  historyCursor = -1
                  draft = ""
                  setHistoryBrowsing(false)
                }
              }}
              onKeyDown={handleKeyDown}
              keyBindings={keyBindings}
              placeholder={placeholderText()}
              placeholderColor={tuiTheme.textMuted}
              textColor={tuiTheme.text}
              focusedTextColor={tuiTheme.text}
              focusedBackgroundColor="transparent"
              cursorColor={tuiTheme.primary}
              width="100%"
              minHeight={1}
              maxHeight={4}
            />
          </box>
        </box>
      </box>
      <box
        flexDirection="row"
        justifyContent="space-between"
        width="100%"
        paddingLeft={CHAT_CONTENT_GUTTER + CHAT_PREFIX_WIDTH}
        paddingRight={1}
      >
        <box flexDirection="row" gap={1}>
          <text content={currentPersonaLabel() || "Work"} fg={tuiTheme.textMuted} />
          <text content="·" fg={tuiTheme.border} />
          <text content={currentModelLabel() || "auto"} fg={tuiTheme.textMuted} />
          <Show when={currentModelSupportsReasoning() && currentEffort() !== "none"}>
            <text content="·" fg={tuiTheme.border} />
            <text
              content={`${effortSymbol(currentEffort())}${effortSymbol(currentEffort()) ? " " : ""}${formatEffort(currentEffort())}`}
              fg={tuiTheme.primary}
              onMouseUp={() => setOverlay("effort")}
            />
          </Show>
        </box>
        <box flexDirection="row" gap={1}>
          <Show when={exitConfirmPending()} fallback={
            <>
              <Show when={usageText()}>
                <text content={usageText() ?? ""} fg={tuiTheme.textMuted} />
                <text content="·" fg={tuiTheme.border} />
              </Show>
              <text content={connectionText()} fg={connectionColor()} />
              <text content="·" fg={tuiTheme.border} />
              <text content={hintText()} fg={expandedView() ? tuiTheme.primary : tuiTheme.textMuted} />
            </>
          }>
            <text content="Press Ctrl+C again to exit" fg={tuiTheme.warning ?? tuiTheme.error} />
          </Show>
        </box>
      </box>
    </box>
  )
}

function fieldHint(type: string, options: string[]): string {
  if (options.length > 0) {
    const listed = options.map((option, index) => `${index + 1}.${option}`).join(" ")
    return type === "array" ? ` (多选，逗号分隔) ${listed}` : ` ${listed}`
  }
  return type === "boolean" ? " (y/n)" : ""
}

function firstLine(text: string): string {
  return text.split("\n")[0] ?? ""
}

function formatTokenCount(count: number): string {
  if (count < 1000) return String(count)
  if (count < 1_000_000) return `${tenths(count, 100)}k`
  return `${tenths(count, 100_000)}M`
}

// 截断到一位小数：四舍五入会把 999_950 显示成 1000k
function tenths(count: number, unit: number): string {
  const scaled = Math.floor(count / unit)
  return scaled % 10 === 0 ? String(scaled / 10) : `${Math.floor(scaled / 10)}.${scaled % 10}`
}

function historyValue(entries: string[], cursor: number, draft: string): string {
  if (cursor < 0) return draft
  return entries[entries.length - 1 - cursor] ?? draft
}
