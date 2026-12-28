import { createContext, useContext, useSyncExternalStore } from 'react'
import type { Issue, IssueLabel, IssueUpdateInput, LabelGroup } from '@/types/flow'
import { abortableDelay, ApiError, isConnectivityError, jsonRequest, request } from './api-client'
import { queueIssuesWrite } from './issue-mutation-queue'
import type { OutboxEdit } from './local-store-outbox-model'
import { bulkSubscriberChoice, isIssueChoice, labelChoice, unsupportedChoice } from './labels'
import { drainIssueEdits, queueDurableIssueEdit } from './local-store-outbox'
import type { LocalStoreScope } from './local-store-notice'

export const confirmedIssueChoices = new WeakSet<Issue>()

type Row = { id: string; labels?: IssueLabel[]; version?: number }
type Directory = { labels: IssueLabel[]; labelGroups: LabelGroup[] }
type Finish = (keep: Set<string>) => void
type Write = (ids: string[], input: IssueUpdateInput, finish?: Finish) => Promise<Issue[]>

function project(labels: IssueLabel[], input: IssueUpdateInput, data: Directory) {
  if (input.clearLabels) return []
  if (!input.addedLabelIds && !input.removedLabelIds) return labels
  const add = data.labels.find(label => input.addedLabelIds?.includes(label.id))
  const single = add?.groupId && data.labelGroups.find(group => group.id === add.groupId && !group.multiSelect && !group.archivedAt)
  const kept = labels.filter(label => !input.removedLabelIds?.includes(label.id) &&
    (!single || data.labels.find(item => item.id === label.id)?.groupId !== single.id))
  return add && !kept.some(label => label.id === add.id) ? [...kept, add] : kept
}

// One instance per viewer and workspace. Only chips and menu checks subscribe.
export function createIssueChoices() {
  const confirmed = new Map<string, Pick<Issue, 'labels' | 'version'>>()
  const readbacks = new Map<string, Set<string>>()
  const restored = new Map<string, Map<string, IssueUpdateInput>>()
  const pending = new Map<string, { choices: { input: IssueUpdateInput; mutationId?: string; checking: Set<string> }[]; failed: boolean; inFlight: number }>()
  const listeners = new Set<() => void>()
  let revision = 0
  const notify = () => { revision++; listeners.forEach(listener => listener()) }
  function projectChoices<T>(id: string, value: T, apply: (previous: T, input: IssueUpdateInput) => T) {
    const disk = restored.get(id)
    for (const edit of disk?.values() ?? []) value = apply(value, edit)
    for (const edit of pending.get(id)?.choices ?? []) {
      if (!edit.mutationId || !disk?.has(edit.mutationId)) value = apply(value, edit.input)
    }
    return value
  }
  return {
    confirmed, readbacks, checks: new Set<Map<string, Issue>>(),
    session: new AbortController().signal,
    subscribe(listener: () => void) { listeners.add(listener); return () => { listeners.delete(listener) } },
    snapshot: (id?: string) => id && !restored.has(id) ? pending.get(id)?.choices : revision,
    restore(edits: OutboxEdit[] = []) {
      restored.clear()
      for (const { id, issueId, input } of edits) if (isIssueChoice(input)) {
        const choices = restored.get(issueId) ?? new Map<string, IssueUpdateInput>()
        restored.set(issueId, choices.set(id, input))
      }
      notify()
    },
    preview(row: Row, data: Directory) {
      const saved = confirmed.get(row.id)
      const labels = saved && saved.version > (row.version ?? 0)
        ? saved.labels.map(item => data.labels.find(label => label.id === item.id)).filter(label => label !== undefined) : row.labels ?? []
      return projectChoices(row.id, labels, (labels, input) => project(labels, input, data))
    },
    subscribers(row: Pick<Issue, 'id' | 'subscriberIds'>) {
      return projectChoices(row.id, row.subscriberIds, (ids, { clearSubscribers, removedSubscriberIds, addedSubscriberIds }) => {
        if (clearSubscribers) return []
        const kept = removedSubscriberIds ? ids.filter(id => !removedSubscriberIds.includes(id)) : ids
        return addedSubscriberIds ? [...new Set([...kept, ...addedSubscriberIds])] : kept
      })
    },
    begin(ids: string[], input: IssueUpdateInput, mutationId?: string) {
      const token = { input, mutationId, checking: new Set<string>() }
      for (const id of ids) {
        readbacks.delete(id)
        const entry = pending.get(id) ?? { choices: [], failed: false, inFlight: 0 }
        entry.inFlight++
        entry.choices = [...entry.choices, token]
        pending.set(id, entry)
      }
      notify()
      return {
        checking: token.checking,
        finish() {
          const keep = new Set<string>()
          for (const id of ids) {
            const entry = pending.get(id)!
            if (entry.failed || entry.choices.length) keep.add(id)
            if (--entry.inFlight === 0) pending.delete(id)
          }
          return keep
        },
        settle(done: string[], failed = false) {
          for (const id of done) {
            const entry = pending.get(id)!
            if (mutationId) restored.get(id)?.delete(mutationId)
            entry.failed ||= failed
            // A newer confirmation includes earlier writes still awaiting a visibility check.
            const index = entry.choices.indexOf(token)
            entry.choices = entry.choices.filter((item, i) => item !== token && (failed || i >= index || !item.checking.delete(id)))
          }
          notify()
        },
      }
    },
  }
}

export const IssueChoices = createContext<{ store: ReturnType<typeof createIssueChoices>; directory: Directory; write: Write } | undefined>(undefined)
const idle = () => () => {}
function useChoicePreview(id?: string, enabled = true) {
  const context = useContext(IssueChoices)
  useSyncExternalStore(enabled && context ? context.store.subscribe : idle, () => enabled && context?.store.snapshot(id))
  return context
}

export function useSubscriberPreview(id?: string) {
  const context = useChoicePreview(id)
  return (row: Pick<Issue, 'id' | 'subscriberIds'>) => context ? context.store.subscribers(row) : row.subscriberIds
}

export function useLabelPreview(id?: string, enabled = true) {
  const context = useChoicePreview(id, enabled)
  return (row: Row) => context ? context.store.preview(row, context.directory) : row.labels ?? []
}

export function useBulkChoices() {
  const context = useContext(IssueChoices)
  return (action: string, rows: Row[], value: string | undefined, finish: Finish) => {
    if (!context) return false
    const input = action === 'labels' && value
      ? labelChoice(value, !rows.every(row => context.store.preview(row, context.directory).some(label => label.id === value)))
      : bulkSubscriberChoice(action, value)
    if (!input) return false
    void context.write(rows.map(row => row.id), input, finish).catch(() => {})
    return true
  }
}

export function sendIssueChoices(ids: string[], input: IssueUpdateInput, workspace: string, scope: LocalStoreScope | undefined,
  signal: AbortSignal, saved: (issues: Issue[]) => void, failed: (ids: string[], error: unknown) => void, mutationId?: string) {
  // Start one deadline at dispatch, shared by the batch, separate edits and retry delays.
  const timeout = new AbortController()
  const sending = AbortSignal.any([signal, timeout.signal])
  let deadline: Promise<never> | undefined
  const bounded = <T,>(work: Promise<T>) => {
    deadline ??= abortableDelay(30_000, sending).then(() => {
      const error = new DOMException('Could not update issue', 'TimeoutError')
      timeout.abort(error)
      throw error
    })
    return Promise.race([work, deadline])
  }
  const send = async <T,>(path: string, init: RequestInit) => {
    for (let attempt = 0; ; attempt++) {
      sending.throwIfAborted()
      try { return await bounded(request<T>(path, { ...init, signal: sending, headers: { ...init.headers, 'X-Workspace-Key': workspace } })) }
      catch (error) {
        if (attempt >= 3 || !(error instanceof ApiError && unsupportedChoice(error, input))) throw error
        await abortableDelay(3000, sending)
      }
    }
  }
  let receipt: Promise<Issue[]> | undefined
  return queueIssuesWrite(ids, input, async () => {
    signal.throwIfAborted()
    if (ids.length > 1) {
      if (scope) {
        try { await bounded(Promise.resolve(drainIssueEdits(scope, new Set(ids), sending))) }
        catch {
          // No batch was sent. Keep the selection and report a definite failure.
          throw new Error('Could not update issue')
        }
      }
      try {
        const issues = await send<Issue[]>('/api/issues/batch', jsonRequest('POST', { issueIds: ids, update: input }))
        signal.throwIfAborted()
        saved(issues)
        const confirmed = new Set(issues.map(issue => issue.id))
        const missing = ids.filter(id => !confirmed.has(id))
        if (missing.length) failed(missing, new ApiError('Incomplete batch reply', 503, 'write_unconfirmed'))
        return issues
      } catch (error) {
        if (!(error instanceof ApiError && error.status === 409 && error.code === 'SEPARATE_EDITS_REQUIRED')) throw error
      }
    }
    const remaining = ids.values(), issues: Issue[] = []
    await Promise.all(Array.from({ length: Math.min(6, ids.length) }, async () => {
      for (const id of remaining) {
        signal.throwIfAborted()
        if (sending.aborted) return
        try {
          const path = '/api/issue-records/' + encodeURIComponent(id)
          const queued = ids.length === 1 && scope && await queueDurableIssueEdit(scope, id, input, mutationId)
          if (queued) {
            // The outbox orders delivery. Release the queue slot as soon as this choice is on disk.
            receipt = queued.acknowledged.then(async result => {
              const row = 'issue' in result ? result.issue : await request<Issue>(path, { signal, headers: { 'X-Workspace-Key': workspace } })
              saved([row])
              return [row]
            })
            return
          }
          const issue = await send<Issue>(path, jsonRequest('PATCH', input))
          signal.throwIfAborted()
          issues.push(issue)
          saved([issue])
        } catch (error) { failed([id], error) }
      }
    }))
    return issues
  }, workspace).finally(() => timeout.abort()).then(rows => receipt ?? rows)
}

export const uncertainIssueWrite = (error: unknown) => isConnectivityError(error) || error instanceof SyntaxError || error instanceof ApiError && error.status >= 500
