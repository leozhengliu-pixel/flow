import { createContext, useContext, useSyncExternalStore } from 'react'
import type { Issue, IssueLabel, IssueUpdateInput, LabelGroup } from '@/types/flow'
import { ApiError, isConnectivityError, jsonRequest, request } from './api-client'
import { queueIssuesWrite } from './issue-mutation-queue'
import { labelChoice, unsupportedChoice } from './labels'
import { drainIssueEdits, queueDurableIssueEdit } from './local-store-outbox'
import type { LocalStoreScope } from './local-store-notice'

export const confirmedLabelEdits = new WeakSet<Issue>()

type Row = { id: string; labels?: IssueLabel[] }
type Directory = { labels: IssueLabel[]; labelGroups: LabelGroup[] }
type Finish = (keep: Set<string>) => void
type Write = (ids: string[], input: IssueUpdateInput, finish?: Finish) => Promise<Issue[]>

function project(labels: IssueLabel[], input: IssueUpdateInput, data: Directory) {
  if (input.clearLabels) return []
  const add = data.labels.find(label => input.addedLabelIds?.includes(label.id))
  const single = add?.groupId && data.labelGroups.find(group => group.id === add.groupId && !group.multiSelect && !group.archivedAt)
  const kept = labels.filter(label => !input.removedLabelIds?.includes(label.id) &&
    (!single || data.labels.find(item => item.id === label.id)?.groupId !== single.id))
  return add && !kept.some(label => label.id === add.id) ? [...kept, add] : kept
}

// One instance per viewer and workspace. Only chips and menu checks subscribe.
export function createLabelChoices() {
  const pending = new Map<string, { choices: IssueUpdateInput[]; failed: boolean }>()
  const listeners = new Set<() => void>()
  let revision = 0
  const notify = () => { revision++; listeners.forEach(listener => listener()) }
  return {
    session: new AbortController().signal,
    subscribe(listener: () => void) { listeners.add(listener); return () => { listeners.delete(listener) } },
    snapshot: (id?: string) => id ? pending.get(id)?.choices : revision,
    preview: (row: Row, data: Directory) => pending.get(row.id)?.choices.reduce((labels, edit) => project(labels, edit, data), row.labels ?? []) ?? row.labels ?? [],
    begin(ids: string[], input: IssueUpdateInput) {
      const token = { ...input }
      for (const id of ids) {
        const entry = pending.get(id) ?? { choices: [], failed: false }
        entry.choices = [...entry.choices, token]
        pending.set(id, entry)
      }
      notify()
      return {
        finish() {
          const keep = new Set<string>()
          for (const id of ids) {
            const entry = pending.get(id)!
            if (entry.failed || entry.choices.length) keep.add(id)
            if (!entry.choices.length) pending.delete(id)
          }
          return keep
        },
        settle(done: string[], failed = false) {
          for (const id of done) {
            const entry = pending.get(id)!
            entry.failed ||= failed
            entry.choices = entry.choices.filter(item => item !== token)
          }
          notify()
        },
      }
    },
  }
}

export const LabelChoices = createContext<{ store: ReturnType<typeof createLabelChoices>; directory: Directory; write: Write } | undefined>(undefined)
const idle = () => () => {}
export function useLabelPreview(id?: string, enabled = true) {
  const context = useContext(LabelChoices)
  useSyncExternalStore(enabled && context ? context.store.subscribe : idle, () => enabled && context?.store.snapshot(id))
  return (row: Row) => context ? context.store.preview(row, context.directory) : row.labels ?? []
}

export function useBulkLabels() {
  const context = useContext(LabelChoices)
  if (!context) return
  return (rows: Row[], value: string, finish: Finish) => {
    const selected = rows.every(row => context.store.preview(row, context.directory).some(label => label.id === value))
    void context.write(rows.map(row => row.id), labelChoice(value, !selected), finish).catch(() => {})
  }
}

export function sendLabelChoices(ids: string[], input: IssueUpdateInput, workspace: string, scope: LocalStoreScope | undefined,
  signal: AbortSignal, directory: () => Directory, saved: (issues: Issue[]) => void, failed: (ids: string[], error: unknown) => void) {
  const send = <T,>(path: string, init: RequestInit) => request<T>(path, { ...init, signal, headers: { ...init.headers, 'X-Workspace-Key': workspace } })
  const single = async (id: string, legacy: boolean) => {
    const path = '/api/issue-records/' + encodeURIComponent(id)
    const patch = (body: IssueUpdateInput) => send<Issue>(path, jsonRequest('PATCH', body))
    if (!legacy) {
      const queued = ids.length === 1 && scope && await queueDurableIssueEdit(scope, id, input)
      if (queued) {
        const receipt = await queued.acknowledged
        return 'issue' in receipt ? receipt.issue : send<Issue>(path, {})
      }
      try { return await patch(input) }
      catch (error) { if (!(error instanceof ApiError && unsupportedChoice(error, input))) throw error }
    }
    const row = await send<Issue>(path, {})
    signal.throwIfAborted()
    const data = directory()
    if (!row.version || row.isSummary || row.needsDetailRefresh || !Array.isArray(row.labels) ||
      [...row.labels.map(label => label.id), ...input.addedLabelIds ?? []].some(key => !data.labels.some(label => label.id === key))) throw new Error('Could not load issue')
    return patch({ expectedVersion: row.version, labelIds: project(row.labels, input, data).map(label => label.id) })
  }
  return queueIssuesWrite(ids, input, async () => {
    signal.throwIfAborted()
    let legacy = false
    if (ids.length > 1) {
      if (scope) await drainIssueEdits(scope, new Set(ids), signal)
      try {
        const issues = await send<Issue[]>('/api/issues/batch', jsonRequest('POST', { issueIds: ids, update: input }))
        signal.throwIfAborted()
        saved(issues)
        return issues
      } catch (error) {
        if (!(error instanceof ApiError)) throw error
        legacy = unsupportedChoice(error, input)
        if (!legacy && !(error.status === 409 && error.code === 'SEPARATE_EDITS_REQUIRED')) throw error
      }
    }
    const remaining = ids.values(), issues: Issue[] = []
    await Promise.all(Array.from({ length: Math.min(6, ids.length) }, async () => {
      for (const id of remaining) {
        signal.throwIfAborted()
        try {
          const issue = await single(id, legacy)
          signal.throwIfAborted()
          issues.push(issue)
          saved([issue])
        } catch (error) { failed([id], error) }
      }
    }))
    return issues
  }, workspace)
}

export const uncertainLabelWrite = (error: unknown) => isConnectivityError(error) || error instanceof ApiError && error.status >= 500
