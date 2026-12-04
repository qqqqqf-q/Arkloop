import { createResource } from "solid-js"
import { currentThreadId, setOverlay, setCurrentThreadId, setTokenUsage } from "../store/app"
import { clearChat, replaceHistory, setError } from "../store/chat"
import { loadThreadTurns } from "../lib/threadHistory"
import type { ApiClient } from "../api/client"
import { PickerOverlay } from "./PickerOverlay"
import { isWorkThread } from "../lib/threadMode"

interface Props {
  client: ApiClient
}

export function SessionList(props: Props) {
  const [threads] = createResource(() => props.client.listThreads(20))

  async function handleSelect(value: string) {
    if (value === "__new__") {
      clearChat()
      setCurrentThreadId(null)
    } else {
      // 先拉历史再切换，失败时停留在当前会话
      try {
        const turns = await loadThreadTurns(props.client, value)
        replaceHistory(turns)
        setCurrentThreadId(value)
      } catch (err) {
        setError(err instanceof Error ? err.message : String(err))
        setOverlay(null)
        return
      }
    }
    setTokenUsage({ input: 0, output: 0, context: 0 })
    setOverlay(null)
  }

  return (
    <PickerOverlay
      title="Sessions"
      items={[
        { value: "__new__", title: "New session", meta: "ctrl+n" },
        ...((threads() ?? [])
          .filter((thread) => isWorkThread(thread))
          .map((thread) => ({
          value: thread.id,
          title: thread.title || thread.id.slice(0, 8),
          description: new Date(thread.created_at).toLocaleDateString(),
          meta: thread.id.slice(0, 8),
        }))),
      ]}
      currentValue={currentThreadId()}
      loading={threads.loading}
      emptyText="No sessions"
      placeholder="Search session"
      onClose={() => setOverlay(null)}
      onSelect={(item) => handleSelect(item.value)}
    />
  )
}
