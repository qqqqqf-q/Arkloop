import { MessageList } from "./MessageList"
import { InputBar } from "./InputBar"
import type { MessageComposePayload } from "../api/types"
import type { SubmitMode } from "./InputBar"

interface Props {
  onSubmit: (payload: MessageComposePayload, mode: SubmitMode) => void | Promise<void>
  onCancel: () => void
}

export function ChatView(props: Props) {
  return (
    <box position="relative" flexDirection="column" width="100%" flexGrow={1} paddingRight={1}>
      <box flexGrow={1} flexShrink={1} minHeight={0} width="100%">
        <MessageList />
      </box>
      <InputBar onSubmit={props.onSubmit} onCancel={props.onCancel} />
    </box>
  )
}
