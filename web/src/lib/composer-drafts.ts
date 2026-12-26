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

export const issueDraftPrefix = (userId: string) => `flow:issue-draft:${encodeURIComponent(userId)}:`
const prefix = 'flow:composer-draft:owner:'

export function composerDraftKey(type: ComposerDraftType, resourceId: string, userId = localViewer) {
  return `${prefix}${encodeURIComponent(userId ?? '')}:${type}:${resourceId}`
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

export function writeComposerDraft(value: StoredComposerDraft) {
  ClientStorage.set(composerDraftKey(value.type, value.resourceId, value.userId), value, 'local')
}

export function clearComposerDraft(type: ComposerDraftType, resourceId: string, userId = localViewer) {
  ClientStorage.remove(composerDraftKey(type, resourceId, userId), 'local')
}

export function readLocalComposerDrafts(userId: string): Draft[] {
  const result: Draft[] = []
  for (const key of ClientStorage.getKeys('local')) {
    if (!key.startsWith(prefix)) continue
    const value = ClientStorage.get<Partial<StoredComposerDraft>>(key, { storageMechanism: 'local', logError: false })
    if (
      !userId || value?.userId !== userId ||
      (value.type !== 'comment' && value.type !== 'project_update' && value.type !== 'initiative_update') ||
      typeof value.resourceId !== 'string' ||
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
export function migrateLocalDrafts(userId: string) {
  const marker = 'flow:legacy-draft-owner'
  if (ClientStorage.getString(marker) || !ClientStorage.setString(marker, userId)) return
  for (const key of ClientStorage.getKeys()) {
    const match = /^flow:(?:create-issue-draft:(.+)|composer-draft:((?:comment|project_update|initiative_update):.+))$/.exec(key)
    const draft = match && ClientStorage.get<{ userId?: string; updatedAt: string }>(key)
    if (!match || !draft || draft.userId) continue
    const target = match[1] ? issueDraftPrefix(userId) + match[1] : `${prefix}${encodeURIComponent(userId)}:${match[2]}`
    const current = ClientStorage.get<{ updatedAt: string }>(target)
    if (current && !(Date.parse(current.updatedAt) < Date.parse(draft.updatedAt))) continue
    if (current && !ClientStorage.set(`flow:legacy-draft-backup:${target}`, current)) continue
    if (ClientStorage.getString(marker) === userId && ClientStorage.set(target, { ...draft, userId, migrated: true })) ClientStorage.remove(key)
  }
}
