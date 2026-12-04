import type { SSEEvent } from "../api/types"
import type { RunEventRaw } from "../../../shared/src/run-turns.ts"

export type { RunEventRaw }

export function toRunEventRaw(event: SSEEvent): RunEventRaw {
  return {
    event_id: event.eventId,
    run_id: event.runId,
    seq: event.seq,
    ts: event.ts,
    type: event.type,
    data: event.data,
    tool_name: event.toolName,
    error_class: event.errorClass,
  }
}
