import { currentWorkspaceKey } from './api-client'
import { localViewer } from './local-store-db'
import type { Draft } from '@/types/flow'
import { ClientStorage } from '@/lib/client-storage'

export type ComposerDraftType = 'comment' | 'project_update' | 'initiative_update'

export interface StoredComposerDraft {
  userId: string
  id?: string
  type: ComposerDraftType
  resourceId: string
  body: string
  title?: string
  metadata?: Record<string, unknown>
  updatedAt: string
}

const scope = (userId: string, workspace: string) => encodeURIComponent(userId) + ':' + (workspace ? `workspace:${encodeURIComponent(workspace)}:` : '')
export const issueDraftPrefix = (userId: string, workspace = '') => `flow:issue-draft:${scope(userId, workspace)}`
const prefix = 'flow:composer-draft:owner:'

export function composerDraftKey(type: ComposerDraftType, resourceId: string, userId = localViewer, workspace = currentWorkspaceKey()) {
  return `${prefix}${scope(userId ?? '', workspace)}${type}:${resourceId}`
}

export function readComposerDraft(type: ComposerDraftType, resourceId: string): StoredComposerDraft | undefined {
  const value = ClientStorage.get<Partial<StoredComposerDraft>>(composerDraftKey(type, resourceId), {
    storageMechanism: 'local',
    logError: false,
  })
  if (!localViewer || value?.userId !== localViewer || value.type !== type || value.resourceId !== resourceId || typeof value.body !== 'string' || !value.body.trim()) {
    return undefined
  }
  return {
    ...value,
    userId: localViewer,
    type,
    resourceId,
    body: value.body,
    updatedAt: typeof value.updatedAt === 'string' ? value.updatedAt : new Date().toISOString(),
  }
}

export function writeComposerDraft(value: StoredComposerDraft, workspace = currentWorkspaceKey()) {
  ClientStorage.set(composerDraftKey(value.type, value.resourceId, value.userId, workspace), value, 'local')
}

export function clearComposerDraft(type: ComposerDraftType, resourceId: string, userId = localViewer, workspace = currentWorkspaceKey()) {
  ClientStorage.remove(composerDraftKey(type, resourceId, userId, workspace), 'local')
}

export function readLocalComposerDrafts(userId: string, workspace = currentWorkspaceKey()) {
  const result: (Draft & Pick<StoredComposerDraft, 'type' | 'resourceId'>)[] = []
  for (const key of ClientStorage.getKeys('local')) {
    if (!key.startsWith(prefix)) continue
    const value = ClientStorage.get<Partial<StoredComposerDraft>>(key, { storageMechanism: 'local', logError: false })
    if (
      !userId || value?.userId !== userId ||
      (value.type !== 'comment' && value.type !== 'project_update' && value.type !== 'initiative_update') ||
      typeof value.resourceId !== 'string' || key !== composerDraftKey(value.type, value.resourceId, userId, workspace) ||
      typeof value.body !== 'string' ||
      !value.body.trim()
    ) {
      continue
    }
    const updatedAt = typeof value.updatedAt === 'string' ? value.updatedAt : new Date().toISOString()
    result.push({
      id: `local:${value.type}:${value.resourceId}`,
      userId,
      type: value.type,
      resourceId: value.resourceId,
      title: typeof value.title === 'string' ? value.title : '',
      body: value.body,
      metadata: { ...(value.metadata ?? {}), ...(typeof value.id === 'string' ? { remoteId: value.id } : {}) },
      createdAt: updatedAt,
      updatedAt,
    })
  }
  return result
}
export function migrateLocalDrafts(userId: string, targets?: Map<string, string>, onMoved?: () => void) {
  const marker = 'flow:legacy-draft-owner'
  if (!targets && (ClientStorage.getString(marker) || !ClientStorage.setString(marker, userId))) return
  let moved = false
  for (const key of targets?.keys() ?? ClientStorage.getKeys()) {
    const match = /^flow:(?:create-issue-draft:(.+)|composer-draft:((?:comment|project_update|initiative_update):.+))$/.exec(key)
    const target = match ? (match[1] ? issueDraftPrefix(userId) + match[1] : `${prefix}${encodeURIComponent(userId)}:${match[2]}`) : targets?.get(key)
    if (!target) continue
    const draft = ClientStorage.get<{ userId?: string; updatedAt: string }>(key)
    if (!draft || (draft.userId && (!targets || draft.userId !== userId))) continue
    const current = ClientStorage.get<{ updatedAt: string }>(target)
    if (current && !(Date.parse(current.updatedAt) < Date.parse(draft.updatedAt))) continue
    if (current && !ClientStorage.set(`flow:legacy-draft-backup:${target}`, current)) continue
    if ((targets || ClientStorage.getString(marker) === userId) && ClientStorage.set(target, { ...draft, userId, migrated: true })) moved = ClientStorage.remove(key) || moved
  }
  if (moved) onMoved?.()
}
