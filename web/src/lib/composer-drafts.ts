import { localViewer } from './local-store-db'
import type { Draft } from '@/types/flow'
import { ClientStorage, draftRevision, legacyDrafts, unchangedDraft } from '@/lib/client-storage'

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
const marker = 'flow:legacy-draft-owner'
const legacyKey = /^flow:(?:create-issue-draft:(.+)|composer-draft:((?:comment|project_update|initiative_update):.+))$/

function legacyTarget(key: string, userId: string) {
  const match = legacyKey.exec(key)
  if (match) return match[1] ? issueDraftPrefix(userId) + match[1] : prefix + scope(userId, '') + match[2]
}

function storedDraft<T extends { userId?: string; updatedAt?: string }>(key: string) {
  const draft = ClientStorage.get<T>(key)
  if (!draft || !legacyKey.test(key)) return draft
  const userId = ClientStorage.getString(marker)
  return userId && !draft.userId && unchangedDraft(key, draft) ? { ...draft, userId } : undefined
}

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
  let value = storedDraft<T>(key)
  const copies = new Map<string, string>()
  for (const source of older) {
    const raw = ClientStorage.getString(source)
    const previous = raw && storedDraft<T>(source)
    if (!raw || !previous || !accepts(previous)) continue
    copies.set(source, raw)
    if (!value || Date.parse(previous.updatedAt ?? '') > Date.parse(value.updatedAt ?? '')) value = previous
  }
  const retire = () => {
    for (const [source, raw] of copies) if (ClientStorage.getString(source) === raw) ClientStorage.remove(source)
  }
  return { value, retire, clear: () => { ClientStorage.remove(key); retire() } }
}

export function draftCleanup(key: string, retire?: () => void, raw = ClientStorage.getString(key)) {
  return () => {
    if (raw && ClientStorage.getString(key) === raw) ClientStorage.remove(key)
    retire?.()
  }
}

export function draftSources(userId: string, targets: Map<string, string>) {
  const sources = new Map<string, string[]>()
  for (const [key, target] of targets) sources.set(target, [...(sources.get(target) ?? []), key])
  const retire = new Map([...sources].map(([key, older]) => [key, key.startsWith(issueDraftPrefix(userId))
    ? issueDraft(key).retire : localDraft(key, older, draft => draft.userId === userId).retire]))
  const prepareClear = (key: string, copies?: string[]) => {
    const clear = copies?.map(source => draftCleanup(source)) ?? [draftCleanup(key, retire.get(key))]
    for (const source of copies?.filter(source => source !== key) ?? sources.get(key) ?? []) {
      const draft = ClientStorage.get<{ userId?: string }>(source)
      if (draft && (!draft.userId || draft.userId === userId)) clear.push(draftCleanup(key, undefined, ClientStorage.stringify({ ...draft, userId, migrated: true })))
    }
    return () => clear.forEach(remove => remove())
  }
  return { targets, sources, prepareClear }
}

export function issueDraft<T extends { updatedAt?: string; userId?: string }>(key: string, resume = true) {
  const old = key.replace(/^(flow:issue-draft:[^:]+:)workspace:[^:]+:/, '$1')
  const older = resume && old !== key ? [old, old.replace(/^flow:issue-draft:[^:]+:/, 'flow:create-issue-draft:')] : []
  return localDraft<T>(key, older, draft => !draft.userId || old.startsWith(issueDraftPrefix(draft.userId)))
}

const withoutURL = (key: string) => key.replace(/^(flow:composer-draft:owner:[^:]+:)workspace:[^:]+:/, '$1')

export function composerDraft(type: ComposerDraftType, resourceId: string, userId: string, workspaceId: string, remoteId?: string) {
  const key = composerDraftKey(type, resourceId, userId, workspaceId)
  const old = composerDraftKey(type, resourceId, userId, '')
  const sources = workspaceId ? ClientStorage.getKeys().filter(source => source.startsWith(prefix) && withoutURL(source) === old) : []
  sources.push(`flow:composer-draft:${type}:${resourceId}`)
  // Issue numbers repeat across workspaces. Only a matching server draft identifies those copies.
  return localDraft<StoredComposerDraft>(key, sources, draft => draft.userId === userId && draft.type === type && draft.resourceId === resourceId &&
    (!/^issue_\d+$/.test(resourceId) || !!remoteId && draft.id === remoteId))
}

export function readComposerDraft(type: ComposerDraftType, resourceId: string, workspaceId: string | undefined) {
  if (!localViewer || workspaceId === undefined) return
  const { value } = composerDraft(type, resourceId, localViewer, workspaceId)
  if (value?.userId === localViewer && value.type === type && value.resourceId === resourceId && typeof value.body === 'string' && value.body.trim()) return { ...value, local: true }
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
    const owned = workspaceId ? key : legacyTarget(key, userId) ?? withoutURL(key)
    if (!owned.startsWith(start)) continue
    const { value } = localDraft<StoredComposerDraft>(key, sources.get(key) ?? [], draft => draft.userId === userId)
    if (!userId || value?.userId !== userId || !['comment', 'project_update', 'initiative_update'].includes(value.type) ||
        typeof value.resourceId !== 'string' || owned !== composerDraftKey(value.type, value.resourceId, userId, workspaceId) ||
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
  const owner = ClientStorage.getString(marker)
  if (!targets && (owner ? owner !== userId : !ClientStorage.setString(marker, userId))) return
  const revisions = !targets && owner ? ClientStorage.get<Record<string, string>>(legacyDrafts) : undefined
  if (!targets && owner && !revisions) return
  const pending: Record<string, string> = {}
  for (const key of targets?.keys() ?? (revisions ? Object.keys(revisions) : ClientStorage.getKeys())) {
    // Only startup assigns an author. Drafts can still read the original if copying failed.
    if (targets && legacyKey.test(key)) continue
    const target = targets ? targets.get(key) : legacyTarget(key, userId)
    if (!target) continue
    const original = ClientStorage.getString(key)
    const draft = ClientStorage.get<{ userId?: string; updatedAt: string }>(key)
    if (!draft || (draft.userId && (!targets || draft.userId !== userId))) continue
    if (revisions && !unchangedDraft(key, draft, revisions)) continue
    if (!targets) pending[key] = revisions?.[key] ?? draftRevision(draft)
    const current = ClientStorage.get<{ updatedAt: string }>(target)
    if (current && !(Date.parse(current.updatedAt) < Date.parse(draft.updatedAt))) continue
    if (current && !ClientStorage.set(`flow:legacy-draft-backup:${target}:${crypto.randomUUID()}`, current)) continue
    if ((targets || ClientStorage.getString(marker) === userId) && ClientStorage.set(target, { ...draft, userId, migrated: true })) {
      if (ClientStorage.getString(key) === original) ClientStorage.remove(key)
      delete pending[key]
    }
  }
  if (targets) return
  if (Object.keys(pending).length) ClientStorage.set(legacyDrafts, pending)
  else ClientStorage.remove(legacyDrafts)
}
