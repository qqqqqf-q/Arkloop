// 输入框里图片以 [Image #N] 文本占位，编号在整个进程内递增，删掉占位文本即移除图片
const PLACEHOLDER_PATTERN = /\[Image #(\d+)\]/g
const TRAILING_PLACEHOLDER_PATTERN = /\[Image #\d+\]$/

export function imagePlaceholder(id: number): string {
  return `[Image #${id}]`
}

export function referencedImageIds(text: string): number[] {
  const ids: number[] = []
  for (const match of text.matchAll(PLACEHOLDER_PATTERN)) {
    const id = Number(match[1])
    if (!ids.includes(id)) ids.push(id)
  }
  return ids
}

export function trailingPlaceholderLength(text: string): number {
  return text.match(TRAILING_PLACEHOLDER_PATTERN)?.[0].length ?? 0
}
