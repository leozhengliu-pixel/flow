import { APPLIED_CURSOR_SCHEMA } from '@/lib/realtime-cache-limits'
import { registerSessionCacheClearer } from '@/lib/session-cache-registry'

// Applied checkpoints are diagnostics. A new stream needs a fresh baseline.
interface RealtimeCacheRecord {
  workspaceKey: string
  viewerId?: string
  schema?: number
  cursor?: string
  updatedAt: string
}

export function loadRealtimeCursor(workspaceKey: string, viewerId?: string, schema = APPLIED_CURSOR_SCHEMA): string | undefined {
  return readAppliedCheckpoint(workspaceKey, viewerId, schema)?.cursor
}

const appliedPrefix = 'flow:realtime:applied:'

function appliedKey(workspaceKey: string, viewerId: string, schema: number) {
  return `${appliedPrefix}${schema}:${encodeURIComponent(viewerId)}:${encodeURIComponent(workspaceKey)}`
}

function readAppliedCheckpoint(workspaceKey: string, viewerId?: string, schema = APPLIED_CURSOR_SCHEMA): RealtimeCacheRecord | undefined {
  if (!workspaceKey || !viewerId || typeof localStorage === 'undefined') return undefined
  try {
    const raw = localStorage.getItem(appliedKey(workspaceKey, viewerId, schema))
    if (!raw || raw.length > 4096) return undefined
    const record = JSON.parse(raw) as RealtimeCacheRecord
    return record.workspaceKey === workspaceKey && record.viewerId === viewerId && record.schema === schema && typeof record.cursor === 'string' ? record : undefined
  } catch { return undefined }
}

function clearAppliedCheckpoints(viewerId?: string, workspaceKey?: string) {
  if (typeof localStorage === 'undefined') return
  try {
    for (let i = localStorage.length - 1; i >= 0; i--) {
      const key = localStorage.key(i)
      if (!key?.startsWith(appliedPrefix)) continue
      const [, viewer, workspace] = key.slice(appliedPrefix.length).split(':')
      if ((!viewerId || viewer === encodeURIComponent(viewerId)) && (!workspaceKey || workspace === encodeURIComponent(workspaceKey))) localStorage.removeItem(key)
    }
  } catch { /* Storage is optional; checkpoints never replace initialization. */ }
}

registerSessionCacheClearer(clearAppliedCheckpoints)


export async function saveRealtimeCursor(workspaceKey: string, cursor: string, viewerId?: string, schema = APPLIED_CURSOR_SCHEMA): Promise<void> {
  if (!workspaceKey || !cursor || !viewerId || typeof localStorage === 'undefined') return
  try {
    localStorage.setItem(appliedKey(workspaceKey, viewerId, schema), JSON.stringify({ workspaceKey, viewerId, schema, cursor, updatedAt: new Date().toISOString() }))
  } catch { /* Quota/private-mode failures must not interrupt delivery. */ }
}
