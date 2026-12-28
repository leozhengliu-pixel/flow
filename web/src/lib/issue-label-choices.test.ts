import { afterEach, expect, it, vi } from 'vitest'
import { createIssueChoices, sendIssueChoices } from './issue-label-choices'
import { queueIssueUpdate, resetIssueMutationQueue } from './issue-mutation-queue'
import { makeBootstrap, makeIssue, label } from '@/test/fixtures'
import { labelChoice } from './labels'

afterEach(() => {
  resetIssueMutationQueue()
  vi.unstubAllGlobals()
  vi.useRealTimers()
})

it('settles just the matching choice over live group membership without changing the row', () => {
  const store = createIssueChoices()
  const other = { ...label, id: 'other' }
  const peer = { ...label, id: 'peer', groupId: undefined }
  const data = makeBootstrap({ labels: [label, other, peer] })
  const row = makeIssue({ labels: [label] })
  const ids = [row.id]
  const add = store.begin(ids, labelChoice('other', true))
  expect(store.preview(row, data)).toEqual([other])
  data.labelGroups[0].multiSelect = true
  const live = { ...row, labels: [label, peer] }
  expect(store.preview(live, data)).toEqual([label, peer, other])
  const off = store.begin(ids, labelChoice('other', false))
  const again = store.begin(ids, labelChoice('other', true))
  add.settle(ids, true)
  expect(store.preview(live, data)).toEqual([label, peer, other])
  off.settle(ids)
  again.settle(ids, true)
  expect(store.preview(live, data)).toEqual([label, peer])
  expect(again.finish()).toEqual(new Set(ids))
  expect(row.labels).toEqual([label])
})

it('retains the failed issue when two durable receipts settle together', () => {
  const store = createIssueChoices()
  const ids = ['issue']
  const first = store.begin(ids, { addedLabelIds: ['one'] })
  const second = store.begin(ids, { removedLabelIds: ['one'] })
  first.settle(ids, true)
  second.settle(ids)
  expect(first.finish()).toEqual(new Set(ids))
  expect(second.finish()).toEqual(new Set(ids))
  expect(store.snapshot(ids[0])).toBeUndefined()
})

it('releases a queued status change when a separate label retry stops answering', async () => {
  vi.useFakeTimers()
  const issue = makeIssue(), failed = vi.fn(), saved = vi.fn()
  let held!: AbortSignal
  const fetch = vi.fn()
    .mockResolvedValueOnce(Response.json({ code: 'SEPARATE_EDITS_REQUIRED' }, { status: 409 }))
    .mockResolvedValueOnce(Response.json({ error: 'Unsupported field "clearLabels"' }, { status: 400 }))
    .mockResolvedValueOnce(Response.json(makeIssue({ id: 'second' })))
    .mockImplementationOnce((_url, init) => new Promise<Response>((_, reject) => {
      held = init.signal
      held.addEventListener('abort', () => reject(held.reason))
    }))
  vi.stubGlobal('fetch', fetch)
  const edit = sendIssueChoices([issue.id, 'second'], { clearLabels: true }, 'workspace', undefined,
    new AbortController().signal, saved, failed)
  const status = vi.fn(async () => issue)
  const next = queueIssueUpdate(issue.id, 'issue', { stateId: 'todo' }, status, 'workspace')
  await vi.advanceTimersByTimeAsync(29999)
  expect(held.aborted).toBe(false)
  expect(status).not.toHaveBeenCalled()
  await vi.advanceTimersByTimeAsync(1)
  expect(held.aborted).toBe(true)
  await Promise.all([edit, next])
  expect(status).toHaveBeenCalledOnce()
  expect(failed).toHaveBeenCalledExactlyOnceWith([issue.id], expect.anything())
  expect(saved).toHaveBeenCalledOnce()
})

it('bounds separate edits, settles failures immediately and reserves overlapping queue slots', async () => {
  const ids = Array.from({ length: 12 }, (_, n) => String(n))
  const failed = vi.fn(), saved = vi.fn()
  let release!: () => void
  const gate = new Promise<void>(resolve => { release = resolve })
  let active = 0, peak = 0
  const batches: string[][] = []
  vi.stubGlobal('fetch', async (path: string, init: RequestInit) => {
    if (init.method === 'POST') {
      const { issueIds } = JSON.parse(String(init.body))
      batches.push(issueIds)
      return batches.length === 1 ? Response.json({ code: 'SEPARATE_EDITS_REQUIRED' }, { status: 409 })
        : Response.json(issueIds.map((id: string) => makeIssue({ id })))
    }
    const id = path.split('/').at(-1)
    if (id === '0') return Response.json({}, { status: 400 })
    peak = Math.max(peak, ++active)
    await gate
    active--
    return Response.json(makeIssue({ id }))
  })
  const write = (targets: string[]) => sendIssueChoices(targets, labelChoice(label.id, true), 'workspace', undefined,
    new AbortController().signal, saved, failed)
  const first = write(ids), second = write(['1', '13'])
  await vi.waitFor(() => expect(failed).toHaveBeenCalledOnce())
  expect(batches).toEqual([ids])
  expect(saved).not.toHaveBeenCalled()
  expect(peak).toBeGreaterThan(1)
  expect(peak).toBeLessThanOrEqual(6)
  release()
  expect(await first).toHaveLength(11)
  expect(await second).toHaveLength(2)
  expect(batches).toEqual([ids, ['1', '13']])
})

it('uses disk order once when a live choice also appears before another tab’s removal', () => {
  const store = createIssueChoices(), row = makeIssue({ labels: [] })
  const input = labelChoice(label.id, true)
  const live = store.begin([row.id], input, 'local')
  const edit = { issueId: row.id, editor: 'tab', createdAt: 0, bytes: 300 }
  store.restore([{ ...edit, id: 'local', input, order: 1 },
    { ...edit, id: 'other', input: labelChoice(label.id, false), order: 2 }])
  expect(store.preview(row, makeBootstrap())).toEqual([])
  live.settle([row.id])
  live.finish()
  store.restore()
  expect(store.snapshot(row.id)).toBeUndefined()
})

it('previews queued subscriber choices over the current row without changing labels or saved subscribers', () => {
  const store = createIssueChoices()
  const row = makeIssue({ labels: [label], subscriberIds: ['peer'] })
  const add = store.begin([row.id], { addedSubscriberIds: ['me'] }, 'pending')
  const saved = { id: 'pending', issueId: row.id, input: { addedSubscriberIds: ['me'] }, order: 1, bytes: 300, editor: 'tab', createdAt: 0 }
  store.restore([saved, { ...saved, id: 'next', order: 2, input: { removedSubscriberIds: ['me'] } }])
  expect(store.subscribers(row)).toEqual(['peer'])
  store.restore([saved])
  expect(store.subscribers(row)).toEqual(['peer', 'me'])
  const clear = store.begin([row.id], { clearSubscribers: true })
  expect(store.subscribers(row)).toEqual([])
  clear.settle([row.id], true)
  clear.finish()
  expect(store.subscribers({ ...row, subscriberIds: ['peer', 'other'] })).toEqual(['peer', 'other', 'me'])
  add.settle([row.id])
  expect(add.finish()).toEqual(new Set([row.id]))
  expect(store.preview(row, makeBootstrap())).toEqual([label])
  expect(row.subscriberIds).toEqual(['peer'])
})
