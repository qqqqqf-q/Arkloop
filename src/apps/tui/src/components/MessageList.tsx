import { createMemo, For, Index, Match, Show, Switch, type Accessor } from "solid-js"
import { error, historyTurns, liveAssistantTurn, pendingUserInput, streaming } from "../store/chat"
import { expandedView } from "../store/app"
import type { AssistantTurnSegment, CopBlockItem } from "../lib/assistantTurn"
import { MessageBubble } from "./MessageBubble"
import { StartupCard } from "./StartupCard"
import { describeToolDetail, summarizeLiveToolCall, type ToolRenderItem } from "../lib/toolSummary"

export function MessageList() {
  // 流式期间 liveAssistantTurn 每个 delta 都是新快照；这里只按下标读取 accessor，
  // 让已有气泡原地更新文本，避免整段重建造成闪烁和历史 markdown 反复解析。
  function renderCopItem(item: Accessor<CopBlockItem>, isStreaming: Accessor<boolean>) {
    const tool = createMemo(() => {
      const current = item()
      return current.kind === "call" ? summarizeLiveToolCall(current.call) : null
    })
    const detail = createMemo(() => {
      const current = item()
      return expandedView() && current.kind === "call" ? describeToolDetail(current.call) : null
    })
    return (
      <Switch>
        <Match when={item().kind === "assistant_text"}>
          <MessageBubble role="assistant" content={itemText(item())} streaming={isStreaming()} />
        </Match>
        <Match when={item().kind === "thinking" && expandedView()}>
          <MessageBubble role="thinking" content={itemText(item())} />
        </Match>
        <Match when={tool()}>
          {(current: Accessor<ToolRenderItem>) => (
            <MessageBubble
              role="tool"
              toolName={current().toolName}
              toolSummary={current().summary}
              toolStatus={current().status}
              toolError={current().errorSummary}
              toolResultContent={current().resultContent}
              toolResultLineCount={current().resultLineCount}
              toolDetail={detail()}
            />
          )}
        </Match>
      </Switch>
    )
  }

  function renderSegment(segment: Accessor<AssistantTurnSegment>, isStreaming: Accessor<boolean>) {
    return (
      <Switch>
        <Match when={segment().type === "text"}>
          <MessageBubble role="assistant" content={segmentText(segment())} streaming={isStreaming()} />
        </Match>
        <Match when={segment().type === "cop"}>
          <Index each={segmentItems(segment())}>
            {(item) => renderCopItem(item, isStreaming)}
          </Index>
        </Match>
      </Switch>
    )
  }

  const notStreaming = () => false

  return (
    <scrollbox stickyScroll={true} stickyStart="bottom" flexGrow={1} width="100%">
      <box flexDirection="column" width="100%" minHeight="100%">
        <StartupCard />
        <box flexGrow={1} width="100%" />
        {/* opentui 的动态插入不保证同级锚点顺序，历史区和实时区各用一个固定容器隔开 */}
        <box flexDirection="column" width="100%">
          <For each={historyTurns}>
            {(turn) => (
              <box flexDirection="column" width="100%">
                <Show when={turn.userInput}>
                  <MessageBubble role="user" content={turn.userInput} />
                </Show>
                <Index each={turn.assistant?.segments ?? []}>
                  {(segment) => renderSegment(segment, notStreaming)}
                </Index>
              </box>
            )}
          </For>
        </box>
        <box flexDirection="column" width="100%">
          <Show when={pendingUserInput() !== null}>
            <MessageBubble role="user" content={pendingUserInput() ?? ""} />
          </Show>
          <Index each={liveAssistantTurn()?.segments ?? []}>
            {(segment) => renderSegment(segment, streaming)}
          </Index>
        </box>
        <Show when={error()}>
          <MessageBubble role="tool" toolName="error" toolStatus="error" toolError={error() ?? ""} />
        </Show>
      </box>
    </scrollbox>
  )
}

function segmentText(segment: AssistantTurnSegment): string {
  return segment.type === "text" ? segment.content : ""
}

function segmentItems(segment: AssistantTurnSegment): CopBlockItem[] {
  return segment.type === "cop" ? segment.items : []
}

function itemText(item: CopBlockItem): string {
  return item.kind === "call" ? "" : item.content
}
