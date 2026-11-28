import { jsonRequest, request, requestRetryingBusy } from '@/lib/api-client'
import { enqueueDocumentWrite } from '@/lib/serial-save'
import type { FlowDocument } from '@/types/flow'

const encoder = new TextEncoder()
const maxCheckpointBytes = 48 * 1024

export const minimumCheckpointDocumentSize = 256 * 1024

interface Splice {
  offset: number
  delete: number
  insert: string
}

export interface CheckpointBody {
  markdown: string
  rich: string
}

// Match the stored JSON encoding of the editor's tree. The server also checks
// the digest, so a normalization difference falls back to the full writer.
export function checkpointRichJSON(value: unknown): string {
  return JSON.stringify(value, (_key, item: unknown) => {
    if (!item || typeof item !== 'object' || Array.isArray(item)) return item
    const object = item as Record<string, unknown>
    return Object.fromEntries(Object.keys(object).sort().map(key => [key, object[key]]))
  }).replace(/[<>&\u2028\u2029]/g, char => `\\u${char.charCodeAt(0).toString(16).padStart(4, '0')}`)
}

function lowSurrogate(char: number) {
  return char >= 0xdc00 && char <= 0xdfff
}

export function checkpointSplice(before: string, after: string): Splice | undefined {
  if (before === after) return undefined
  let start = 0
  const common = Math.min(before.length, after.length)
  while (start < common && before.charCodeAt(start) === after.charCodeAt(start)) start++
  if (lowSurrogate(before.charCodeAt(start)) || lowSurrogate(after.charCodeAt(start))) start--
  let left = before.length
  let right = after.length
  while (left > start && right > start && before.charCodeAt(left - 1) === after.charCodeAt(right - 1)) {
    left--
    right--
  }
  if (lowSurrogate(before.charCodeAt(left)) || lowSurrogate(after.charCodeAt(right))) {
    left++
    right++
  }
  const insert = after.slice(start, right)
  if (insert.length > maxCheckpointBytes || left - start > maxCheckpointBytes) return undefined
  // Count the wire offset without allocating a copy of every byte before it.
  let offset = start
  for (let index = 0; index < start; index++) {
    const unit = before.charCodeAt(index)
    if (unit <= 0x7f) continue
    if (unit <= 0x7ff) offset++
    else if (unit >= 0xd800 && unit <= 0xdbff && lowSurrogate(before.charCodeAt(index + 1))) { offset += 2; index++ }
    else offset += 2
  }
  return { offset, delete: encoder.encode(before.slice(start, left)).byteLength, insert }
}

export async function makeDocumentCheckpoint(
  previous: CheckpointBody,
  next: CheckpointBody,
  stateUpdate: string,
  parentReceipt?: string,
) {
  if (stateUpdate.length > maxCheckpointBytes || !globalThis.crypto?.subtle) return undefined
  const content = checkpointSplice(previous.markdown, next.markdown)
  const data = checkpointSplice(previous.rich, next.rich)
  if ((!content && previous.markdown !== next.markdown) || (!data && previous.rich !== next.rich)) return undefined
  const digest = data && new Uint8Array(await crypto.subtle.digest('SHA-256', encoder.encode(previous.rich)))
  const dataBase = digest && Array.from(digest, byte => byte.toString(16).padStart(2, '0')).join('')
  return { parentReceipt, content, data, dataBase, stateUpdate }
}

export function persistDocumentCheckpoint(
  workspace: string,
  document: Pick<FlowDocument, 'id' | 'version' | 'contentVersion'>,
  delta: NonNullable<Awaited<ReturnType<typeof makeDocumentCheckpoint>>>,
  updateIds: string[],
) {
  if (document.version === undefined || document.contentVersion === undefined) return Promise.resolve(undefined)
  const input = {
    snapshotDelta: delta, expectedVersion: document.version, expectedContentVersion: document.contentVersion,
    documentUpdateIds: updateIds.slice(0, 128),
  }
  const init = jsonRequest('PATCH', input)
  if (typeof init.body !== 'string' || encoder.encode(init.body).byteLength > maxCheckpointBytes) return Promise.resolve(undefined)
  return enqueueDocumentWrite(document.id, () => requestRetryingBusy<{ receipt: string }>(`/api/documents/${encodeURIComponent(document.id)}/checkpoint`, {
    ...init, headers: { 'Content-Type': 'application/json', 'X-Workspace-Key': workspace },
  }, 3)).then(result => result.receipt)
}

export function documentCheckpointBase(workspace: string, id: string) {
  return request<FlowDocument>(`/api/documents/${encodeURIComponent(id)}?history=summary`, {
    headers: { 'X-Workspace-Key': workspace },
  })
}
