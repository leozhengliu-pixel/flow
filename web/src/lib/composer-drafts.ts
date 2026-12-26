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

const scope = (userId: string, workspace: string, kind = 'workspace') => encodeURIComponent(userId) + ':' + (workspace ? `${kind}:${encodeURIComponent(workspace)}:` : '')
export const issueDraftPrefix = (userId: string, workspaceId = '') => `flow:issue-draft:${scope(userId, workspaceId)}`
const prefix = 'flow:composer-draft:owner:'

// Author-scoped issue drafts survive expiry. Confirmed logout ends pending saves in every tab.
const issueDraftSessionKey = 'flow:issue-draft-session'
export const endIssueDraftSession = () => ClientStorage.remove(issueDraftSessionKey)
export function issueDraftSession() {
  const current = ClientStorage.getString(issueDraftSessionKey)
  const id = current ?? crypto.randomUUID()
  if (!current && !ClientStorage.setString(issueDraftSessionKey, id)) return
  return () => ClientStorage.getString(issueDraftSessionKey) === id
}

export function composerDraftKey(type: ComposerDraftType, resourceId: string, userId: string, workspaceId: string) {
  return `${prefix}${scope(userId, workspaceId, 'workspace-id')}${type}:${resourceId}`
}

// Keep the source until a successful save or explicit discard. An older tab may still edit it.
function localDraft<T extends { updatedAt?: string; userId?: string }>(key: string, older: string[], accepts: (value: T) => boolean) {
  let value = ClientStorage.get<T>(key)
  const copies = new Map<string, string>()
  for (const source of older) {
    const raw = ClientStorage.getString(source)
    const previous = ClientStorage.get<T>(source)
    if (!raw || !previous || !accepts(previous)) continue
    copies.set(source, raw)
    if (!value || Date.parse(previous.updatedAt ?? '') > Date.parse(value.updatedAt ?? '')) value = previous
  }
  const retire = () => {
    for (const [source, raw] of copies) if (ClientStorage.getString(source) === raw) ClientStorage.remove(source)
  }
  return { value, retire, clear: () => { ClientStorage.remove(key); retire() } }
}

export function draftSources(userId: string, targets: Map<string, string>) {
  const sources = new Map<string, string[]>()
  for (const [key, target] of targets) sources.set(target, [...(sources.get(target) ?? []), key])
  const cleanup = new Map([...sources].map(([key, older]) => [key, localDraft(key, older, draft => !draft.userId || draft.userId === userId).clear]))
  return { targets, sources, clear: (key: string) => cleanup.has(key) ? cleanup.get(key)!() : ClientStorage.remove(key) }
}

export function issueDraft<T extends { updatedAt?: string; userId?: string }>(key: string) {
  const old = key.replace(/^(flow:issue-draft:[^:]+:)workspace:[^:]+:/, '$1')
  return localDraft<T>(key, old === key ? [] : [old], draft => !draft.userId || old.startsWith(issueDraftPrefix(draft.userId)))
}

const withoutURL = (key: string) => key.replace(/^(flow:composer-draft:owner:[^:]+:)workspace:[^:]+:/, '$1')

export function composerDraft(type: ComposerDraftType, resourceId: string, userId: string, workspaceId: string, remoteId?: string) {
  const key = composerDraftKey(type, resourceId, userId, workspaceId)
  const old = composerDraftKey(type, resourceId, userId, '')
  const sources = workspaceId ? ClientStorage.getKeys().filter(source => source.startsWith(prefix) && withoutURL(source) === old) : []
  // Issue numbers repeat across workspaces. Only a matching server draft identifies those copies.
  return localDraft<StoredComposerDraft>(key, sources, draft => draft.userId === userId && draft.type === type && draft.resourceId === resourceId &&
    (!/^issue_\d+$/.test(resourceId) || !!remoteId && draft.id === remoteId))
}

export function readComposerDraft(type: ComposerDraftType, resourceId: string, workspaceId: string | undefined) {
  if (!localViewer || workspaceId === undefined) return
  const { value } = composerDraft(type, resourceId, localViewer, workspaceId)
  if (value?.userId === localViewer && value.type === type && value.resourceId === resourceId && typeof value.body === 'string' && value.body.trim()) return value
}

export function writeComposerDraft(value: StoredComposerDraft, workspaceId: string) {
  return ClientStorage.set(composerDraftKey(value.type, value.resourceId, value.userId, workspaceId), value)
}

export function clearComposerDraft(type: ComposerDraftType, resourceId: string, userId: string, workspaceId: string, remoteId?: string) {
  composerDraft(type, resourceId, userId, workspaceId, remoteId).clear()
}

export function readLocalComposerDrafts(userId: string, workspaceId: string, sources = new Map<string, string[]>()) {
  const result: (Draft & Pick<StoredComposerDraft, 'type' | 'resourceId'> & { storageKey: string })[] = []
  const start = prefix + scope(userId, workspaceId, 'workspace-id')
  const keys = new Set([...ClientStorage.getKeys(), ...sources.keys()])
  for (const key of keys) {
    if (!key.startsWith(start)) continue
    const { value } = localDraft<StoredComposerDraft>(key, sources.get(key) ?? [], draft => draft.userId === userId)
    if (!userId || value?.userId !== userId || !['comment', 'project_update', 'initiative_update'].includes(value.type) ||
        typeof value.resourceId !== 'string' || (workspaceId ? key : withoutURL(key)) !== composerDraftKey(value.type, value.resourceId, userId, workspaceId) ||
        typeof value.body !== 'string' || !value.body.trim()) continue
    const updatedAt = typeof value.updatedAt === 'string' ? value.updatedAt : new Date().toISOString()
    result.push({
      storageKey: key, id: `local:${value.type}:${value.resourceId}`, userId, type: value.type, resourceId: value.resourceId,
      title: typeof value.title === 'string' ? value.title : '', body: value.body,
      metadata: { ...(value.metadata ?? {}), ...(typeof value.id === 'string' ? { remoteId: value.id } : {}) },
      createdAt: updatedAt, updatedAt,
    })
  }
  return result
}
export function migrateLocalDrafts(userId: string, targets?: Map<string, string>) {
  const marker = 'flow:legacy-draft-owner'
  if (!targets && (ClientStorage.getString(marker) || !ClientStorage.setString(marker, userId))) return
  for (const key of targets?.keys() ?? ClientStorage.getKeys()) {
    const match = /^flow:(?:create-issue-draft:(.+)|composer-draft:((?:comment|project_update|initiative_update):.+))$/.exec(key)
    const target = match ? (match[1] ? issueDraftPrefix(userId) + match[1] : `${prefix}${encodeURIComponent(userId)}:${match[2]}`) : targets?.get(key)
    if (!target) continue
    const original = ClientStorage.getString(key)
    const draft = ClientStorage.get<{ userId?: string; updatedAt: string }>(key)
    if (!draft || (draft.userId && (!targets || draft.userId !== userId))) continue
    const current = ClientStorage.get<{ updatedAt: string }>(target)
    if (current && !(Date.parse(current.updatedAt) < Date.parse(draft.updatedAt))) continue
    if (current && !ClientStorage.set(`flow:legacy-draft-backup:${target}:${crypto.randomUUID()}`, current)) continue
    if ((targets || ClientStorage.getString(marker) === userId) && ClientStorage.set(target, { ...draft, userId, migrated: true }) && ClientStorage.getString(key) === original) ClientStorage.remove(key)
  }
}
