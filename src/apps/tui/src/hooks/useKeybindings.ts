import { useKeyboard, useRenderer } from "@opentui/solid"
import { overlay, setExpandedView, setOverlay, setCurrentThreadId, setTokenUsage } from "../store/app"
import { clearChat } from "../store/chat"
import { writeSystemClipboardText } from "../lib/clipboard"

export function useKeybindings() {
  const renderer = useRenderer()

  useKeyboard((key) => {
    // 鼠标框选会让输入框失焦，复制必须在全局处理；preventDefault 拦住输入框的退出逻辑
    if (key.ctrl && key.name === "c") {
      const selected = renderer.getSelection()?.getSelectedText() ?? ""
      if (selected) {
        key.preventDefault()
        // 写入失败时保留选区
        if (writeSystemClipboardText(selected)) renderer.clearSelection()
        return
      }
    }

    // overlay open, let overlay handle its own keys
    if (overlay()) return

    if (key.ctrl && key.name === "m") {
      setOverlay("model")
    } else if (key.ctrl && key.name === "t") {
      setOverlay("session")
    } else if (key.ctrl && key.name === "o") {
      setExpandedView((value) => !value)
    } else if (key.ctrl && key.name === "n") {
      clearChat()
      setCurrentThreadId(null)
      setTokenUsage({ input: 0, output: 0, context: 0 })
    }
  })
}
