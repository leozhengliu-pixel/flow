import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { batchUpdateIssues, toggleIssueReaction, updateIssue, updateIssueRecord } from './api'
import { queueIssuesWrite, queueIssueUpdate, queueIssueWrite, resetIssueMutationQueue } from './issue-mutation-queue'
import type { Issue, IssueUpdateInput } from '@/types/flow'

type StoredIssue = { id: string; version: number; fields: Record<string, unknown> }
type Logged = { method: string; path: string; body: Record<string, unknown> }

// A server with the issue write contract: a write that changes an issue raises
// its version by one, a repeat keeps it, and a stale expectedVersion is a 409.
// It handles a request when it arrives and answers after a delay, so writes
// that are not serialised overlap the way they do over a network.
function fakeServer() {
  const issues = new Map<string, StoredIssue>()
  const log: Logged[] = []
  // Other issues a write changes as a side effect (closing the last sub-issue closes its parent).
  const sideEffects = new Map<string, string>()
  const view = (issue: StoredIssue) => ({ id: issue.id, version: issue.version, ...issue.fields }) as unknown as Issue
  const apply = (issue: StoredIssue, input: IssueUpdateInput) => {
    const { expectedVersion: _expected, documentUpdateIds: _updates, expectedDocumentVersion: _documentVersion, ...fields } = input
    const changed = Object.entries(fields).some(([key, value]) => JSON.stringify(issue.fields[key]) !== JSON.stringify(value))
    if (!changed) return
    issue.fields = { ...issue.fields, ...fields }
    issue.version += 1
  }
  const reply = (payload: unknown, status = 200) => new Promise<Response>(resolve => setTimeout(() => resolve({
    ok: status < 300, status, json: async () => payload, clone() { return this },
  } as unknown as Response), 5))
  const handle = (url: string, init: RequestInit = {}) => {
    const method = init.method ?? 'GET'
    const path = new URL(url, 'http://flow.local').pathname
    const body = init.body ? JSON.parse(String(init.body)) : {}
    log.push({ method, path, body })
    const single = path.match(/^\/api\/issue-records\/([^/]+)$/)
    if (method === 'PATCH' && single) {
      const issue = issues.get(decodeURIComponent(single[1]))
      if (!issue) return reply({ error: 'issue not found' }, 404)
      if (body.expectedVersion !== undefined && body.expectedVersion !== issue.version) return reply({ error: 'This item changed in another session', code: 'VERSION_CONFLICT', current: view(issue) }, 409)
      const before = issue.version
      apply(issue, body)
      const result = view(issue) as Issue & { affectedIssues?: Array<{ id: string; version: number }> }
      const affected = sideEffects.get(issue.id)
      if (affected && issue.version > before && body.stateId === 'done') {
        const other = issues.get(affected)!
        other.fields = { ...other.fields, stateId: 'done' }
        other.version += 1
        result.affectedIssues = [{ id: other.id, version: other.version }]
      }
      return reply(result)
    }
    if (method === 'POST' && path === '/api/issue-records/batch') {
      if (body.expectedVersions) {
        const staleIds = (body.issueIds as string[]).filter(id => issues.get(id)!.version !== body.expectedVersions[id])
        if (staleIds.length) return reply({ error: 'Conflict', code: 'VERSION_CONFLICT', staleIds, current: staleIds.map(id => view(issues.get(id)!)) }, 409)
      }
      const updated = (body.issueIds as string[]).map(id => { const issue = issues.get(id)!; apply(issue, body.update); return view(issue) })
      return reply(updated)
    }
    const reaction = path.match(/^\/api\/issue-records\/([^/]+)\/reactions$/)
    if (method === 'POST' && reaction) {
      const issue = issues.get(reaction[1])!
      const reactions = (issue.fields.reactions as string[] | undefined) ?? []
      issue.fields = { ...issue.fields, reactions: [...reactions, body.emoji] }
      issue.version += 1
      return reply(view(issue))
    }
    return reply({ error: 'unexpected' }, 500)
  }
  return {
    issues,
    log,
    fetch: vi.fn(handle),
    seed(id: string, fields: Record<string, unknown> = {}) { issues.set(id, { id, version: 1, fields }) },
    /** Closing `id` also closes `parentId`, which raises the parent's version. */
    closesParent(id: string, parentId: string) { sideEffects.set(id, parentId) },
    /** A change made by another session. */
    foreign(id: string, fields: Record<string, unknown>) { apply(issues.get(id)!, fields) },
    patches(id: string) { return log.filter(entry => entry.method === 'PATCH' && entry.path.endsWith(`/${id}`)) },
  }
}

describe('issue writes from one tab', () => {
  let server: ReturnType<typeof fakeServer>

  beforeEach(() => {
    resetIssueMutationQueue()
    server = fakeServer()
    vi.stubGlobal('fetch', server.fetch)
    window.history.replaceState({}, '', '/workspace/issues/all')
  })
  afterEach(() => vi.unstubAllGlobals())

  it('keeps label choices separate and leaves unrelated field checks at their original version', async () => {
    server.seed('one')
    const edits: IssueUpdateInput[] = [{ addedLabelIds: ['a'] }, { clearLabels: true }, { addedLabelIds: ['b'] }]
    await Promise.all(edits.map(edit => updateIssue('one', edit)))
    await expect(updateIssue('one', { priority: 1, expectedVersion: 1 })).rejects.toMatchObject({ status: 409 })
    expect(server.patches('one').map(item => item.body)).toEqual([...edits, { priority: 1, expectedVersion: 1 }])
  })

  it('chains rapid edits in two paged issue requests and returns their saved versions', async () => {
    server.seed('issue-1', { stateId: 'todo', priority: 0 })
    const results = await Promise.all([
      updateIssue('issue-1', { stateId: 'started', expectedVersion: 1 }),
      updateIssue('issue-1', { priority: 2, expectedVersion: 1 }),
      updateIssue('issue-1', { labelIds: ['bug'], expectedVersion: 1 }),
    ])
    const path = '/api/issue-records/issue-1'
    expect(server.log).toEqual([
      { method: 'PATCH', path, body: { stateId: 'started', expectedVersion: 1 } },
      { method: 'PATCH', path, body: { priority: 2, labelIds: ['bug'], expectedVersion: 2 } },
    ])
    const fields = { stateId: 'started', priority: 2, labelIds: ['bug'] }
    expect(server.issues.get('issue-1')).toEqual({ id: 'issue-1', version: 3, fields })
    expect(results).toEqual([
      { id: 'issue-1', version: 2, stateId: 'started', priority: 0 },
      { id: 'issue-1', version: 3, ...fields },
      { id: 'issue-1', version: 3, ...fields },
    ])
  })

  it('keeps chaining edits sent one after another while earlier ones are in flight', async () => {
    server.seed('issue-1', { priority: 0 })
    const first = updateIssue('issue-1', { priority: 1, expectedVersion: 1 })
    const second = updateIssue('issue-1', { priority: 2, expectedVersion: 1 })
    await first
    await vi.waitFor(() => expect(server.patches('issue-1')).toHaveLength(2), { interval: 1 })
    // A shortcut pressed after the first answer, from a screen that still shows version 1.
    const third = updateIssueRecord('issue-1', { priority: 3, expectedVersion: 1 })
    await expect(Promise.all([second, third])).resolves.toHaveLength(2)
    expect(server.patches('issue-1').map(entry => entry.body.expectedVersion)).toEqual([1, 2, 3])
    expect(server.log.some(entry => entry.path.startsWith('/api/issue-records/'))).toBe(true)
    expect(server.issues.get('issue-1')?.version).toBe(4)
    expect(server.issues.get('issue-1')?.fields.priority).toBe(3)
  })

  it('sends a description save on its own, chained after a field edit', async () => {
    server.seed('issue-1', { priority: 0, description: '' })
    const results = await Promise.allSettled([
      updateIssue('issue-1', { priority: 1, expectedVersion: 1 }),
      updateIssue('issue-1', { description: 'Body', documentUpdateIds: ['u1'], expectedDocumentVersion: 0, expectedVersion: 1 }),
      updateIssue('issue-1', { priority: 2, expectedVersion: 1 }),
    ])
    expect(results.every(result => result.status === 'fulfilled')).toBe(true)
    expect(server.patches('issue-1').map(entry => [entry.body.expectedVersion, Object.keys(entry.body).sort().join(',')])).toEqual([
      [1, 'expectedVersion,priority'],
      [2, 'description,documentUpdateIds,expectedDocumentVersion,expectedVersion'],
      [3, 'expectedVersion,priority'],
    ])
    expect(server.issues.get('issue-1')).toMatchObject({ version: 4, fields: { priority: 2, description: 'Body' } })
  })

  it('surfaces a change from another session once and accepts the next edit from the refreshed issue', async () => {
    server.seed('issue-1', { title: 'Original', priority: 0 })
    server.foreign('issue-1', { title: 'Renamed elsewhere' })
    const first = updateIssue('issue-1', { priority: 1, expectedVersion: 1 })
    const queued = updateIssue('issue-1', { stateId: 'done', expectedVersion: 1 })
    const [a, b] = await Promise.allSettled([first, queued])
    expect(a).toMatchObject({ status: 'rejected', reason: { status: 409, code: 'VERSION_CONFLICT', current: { version: 2, title: 'Renamed elsewhere' } } })
    // The edit queued behind it was based on the same outdated issue: it
    // shares the conflict instead of making a second request.
    expect(b).toMatchObject({ status: 'rejected' })
    expect((b as PromiseRejectedResult).reason).toBe((a as PromiseRejectedResult).reason)
    expect(server.log.filter(entry => entry.method === 'PATCH')).toHaveLength(1)
    await expect(updateIssue('issue-1', { priority: 1, expectedVersion: 2 })).resolves.toMatchObject({ version: 3, priority: 1, title: 'Renamed elsewhere' })
  })

  it('still refuses an edit based on a version our own writes did not produce', async () => {
    server.seed('issue-1', { priority: 0 })
    await updateIssue('issue-1', { priority: 1, expectedVersion: 1 })
    server.foreign('issue-1', { title: 'Elsewhere' })
    // From a screen that missed both changes.
    await expect(updateIssue('issue-1', { priority: 2, expectedVersion: 1 })).rejects.toMatchObject({ status: 409 })
    expect(server.patches('issue-1').map(entry => entry.body.expectedVersion)).toEqual([1, 2])
    expect(server.issues.get('issue-1')?.fields.priority).toBe(1)
  })

  it.each([['patch', 'patch'], ['batch', 'batch'], ['patch', 'batch'], ['batch', 'patch']])('chains %s then %s priority edits across a title merge', async (first, second) => {
    server.seed('one', { priority: 1 })
    server.foreign('one', { title: 'New title' })
    server.fetch.mockImplementationOnce(async (_url, init) => {
      const body = JSON.parse(String(init?.body))
      expect(body.expectedVersions?.one ?? body.expectedVersion).toBe(1)
      const priority = body.update?.priority ?? body.priority
      expect(priority).toBe(2)
      server.foreign('one', { priority })
      const merged = { id: 'one', version: 3, priority, title: 'New title' }
      return Response.json(first === 'patch' ? merged : [merged])
    })
    const change = (kind: string, priority: number) => kind === 'patch' ? updateIssue('one', { priority, expectedVersion: 1 })
      : batchUpdateIssues(['one'], { priority }, 'workspace', { one: 1 })
    await Promise.all([change(first, 2), change(second, 3)])
    expect(server.log[0].body).toMatchObject(second === 'patch' ? { expectedVersion: 3 } : { expectedVersions: { one: 3 } })
    expect(server.issues.get('one')).toMatchObject({ version: 4, fields: { title: 'New title', priority: 3 } })
    await expect(updateIssue('one', { expectedVersion: 1, title: 'Next title', priority: 4 })).rejects.toMatchObject({ status: 409 })
    expect(server.log.at(-1)?.body.expectedVersion).toBe(1)
  })

  it.each(['patch', 'batch'])('does not advance through a version gap in a merged %s answer', async kind => {
    server.seed('one', { priority: 1 })
    server.foreign('one', { priority: 4 })
    // Assignment merges with the priority change and returns the resulting version.
    server.fetch.mockImplementationOnce(async (_url, init) => {
      const body = JSON.parse(String(init?.body))
      expect(body.expectedVersions?.one ?? body.expectedVersion).toBe(1)
      server.foreign('one', { assigneeId: 'viewer' })
      return Response.json(kind === 'patch' ? { id: 'one', version: 3 } : [{ id: 'one', version: 3 }])
    })
    const assignment = kind === 'patch' ? updateIssue('one', { expectedVersion: 1, assigneeId: 'viewer' })
      : batchUpdateIssues(['one'], { assigneeId: 'viewer' }, 'workspace', { one: 1 })
    const priority = batchUpdateIssues(['one'], { priority: 2 }, 'workspace', { one: 1 })
    await assignment
    await expect(priority).rejects.toMatchObject({ status: 409, current: [{ id: 'one', version: 3, priority: 4 }] })
    expect(server.log[0].body.expectedVersions).toEqual({ one: 1 })
  })

  it('chains a second assignment separately from a queued priority edit', async () => {
    const send = vi.fn(async (input: IssueUpdateInput): Promise<Issue> =>
      ({ id: 'one', version: input.priority ? 4 : input.assigneeId === 'first' ? 2 : 3 }) as Issue)
    const edit = (input: IssueUpdateInput) => queueIssueUpdate('one', '/one', { ...input, expectedVersion: 1 }, send)
    await Promise.all([edit({ assigneeId: 'first' }), edit({ assigneeId: 'next' }), edit({ priority: 2 })])
    expect(send.mock.calls).toEqual([
      [{ assigneeId: 'first', expectedVersion: 1 }],
      [{ assigneeId: 'next', expectedVersion: 2 }],
      [{ priority: 2, expectedVersion: 1 }],
    ])
  })

  it.each(['patch', 'batch'])('checks the displayed priority after an unchanged single assignment before a %s', async kind => {
    server.seed('one', { assigneeId: 'viewer', priority: 1 })
    server.foreign('one', { priority: 4 })
    server.fetch.mockImplementationOnce(async (_url, init) => {
      expect(JSON.parse(String(init?.body))).toEqual({ expectedVersion: 1, assigneeId: 'viewer' })
      return Response.json({ id: 'one', version: 2, priority: 4, assignee: { id: 'viewer' } })
    })
    const assignment = updateIssue('one', { assigneeId: 'viewer', expectedVersion: 1 })
    const priority = kind === 'patch' ? updateIssue('one', { expectedVersion: 1, priority: 2 })
      : batchUpdateIssues(['one'], { priority: 2 }, 'workspace', { one: 1 })
    await assignment
    await expect(priority).rejects.toMatchObject({ status: 409 })
    expect(server.issues.get('one')?.fields.priority).toBe(4)
  })

  it.each(['patch', 'batch'])('checks the displayed priority after an unchanged bulk assignment before a %s', async kind => {
    server.seed('one', { assigneeId: 'viewer', priority: 1 })
    server.foreign('one', { priority: 4 })
    server.fetch.mockImplementationOnce(async (_url, init) => {
      expect(JSON.parse(String(init?.body))).toMatchObject({ expectedVersions: { one: 1 }, update: { assigneeId: 'viewer' } })
      return Response.json([{ id: 'one', version: 2, priority: 4, assigneeId: 'viewer' }])
    })
    const assignment = batchUpdateIssues(['one'], { assigneeId: 'viewer' }, 'workspace', { one: 1 })
    const priority = kind === 'patch' ? updateIssue('one', { expectedVersion: 1, priority: 2 })
      : batchUpdateIssues(['one'], { priority: 2 }, 'workspace', { one: 1 })
    await assignment
    await expect(priority).rejects.toMatchObject({ status: 409 })
    expect(server.issues.get('one')?.fields.priority).toBe(4)
  })

  it.each(['running', 'confirmed'])('checks priority and title separately after a %s priority batch', async state => {
    const batch = queueIssuesWrite(['one'], { priority: 2 }, async versions => {
      expect(versions).toEqual({ one: 1 })
      return [{ id: 'one', priority: 2, version: 2 } as Issue]
    }, 'workspace', { one: 1 })
    if (state === 'confirmed') await batch
    const blocker = state === 'confirmed' ? queueIssueWrite('one', async () => undefined, 'workspace') : batch
    const send = vi.fn(async (input: IssueUpdateInput) => {
      expect(input.expectedVersion).toBe(input.priority ? 2 : 1)
      return { id: 'one', version: input.priority ? 3 : 4 } as Issue
    })
    const edit = (input: IssueUpdateInput) => queueIssueUpdate('one', '/one', { ...input, expectedVersion: 1 }, send, 'workspace')
    const priority = edit({ priority: 3 })
    const title = edit({ title: 'New' })
    const typed = edit({ title: 'New title' })
    await Promise.all([blocker, priority, title, typed])
    expect(send.mock.calls).toEqual([[{ priority: 3, expectedVersion: 2 }], [{ title: 'New title', expectedVersion: 1 }]])
  })

  it('keeps the last confirmed priority version across an unrelated bulk reply', async () => {
    server.seed('one', { assigneeId: 'viewer', priority: 1 })
    const bulk = (update: IssueUpdateInput) => batchUpdateIssues(['one'], update, 'workspace', { one: 1 })
    await bulk({ priority: 2 })
    server.foreign('one', { priority: 4 })
    server.fetch.mockImplementationOnce(async () => Response.json([{ id: 'one', version: 3, priority: 4, assigneeId: 'viewer' }]))
    await bulk({ assigneeId: 'viewer' })
    await expect(bulk({ priority: 3 })).rejects.toMatchObject({ status: 409 })
    expect(server.log.at(-1)?.body.expectedVersions).toEqual({ one: 2 })
  })

  it('chains a checked priority edit through a reaction after a versioned batch', async () => {
    server.seed('one', { priority: 1 })
    await batchUpdateIssues(['one'], { priority: 2 }, 'workspace', { one: 1 })
    await toggleIssueReaction('one', '👍')
    await expect(updateIssue('one', { priority: 3, expectedVersion: 1 })).resolves.toMatchObject({ version: 4 })
    expect(server.patches('one')[0].body.expectedVersion).toBe(3)
  })

  it('keeps the confirmed version of a selected issue outside staleIds', async () => {
    server.seed('one')
    server.seed('two')
    server.foreign('two', { priority: 4 })
    const first = updateIssue('one', { expectedVersion: 1, priority: 1 })
    const both = batchUpdateIssues(['one', 'two'], { priority: 2 }, 'workspace', { one: 1, two: 1 })
    const last = batchUpdateIssues(['one'], { priority: 3 }, 'workspace', { one: 1 })
    await first
    await expect(both).rejects.toMatchObject({ status: 409, current: [{ id: 'two', version: 2 }] })
    await expect(last).resolves.toMatchObject([{ id: 'one', version: 3 }])
    expect(server.log[2].body.expectedVersions).toEqual({ one: 2 })
  })

  it('uses the answers of a pending patch and batch for rapid bulk edits', async () => {
    server.seed('one')
    server.seed('two')
    const edit = (priority: number) => batchUpdateIssues(['one', 'two'], { priority }, 'workspace', { one: 1, two: 1, other: 7 })
    await Promise.all([updateIssue('one', { priority: 1, expectedVersion: 1 }), edit(2), edit(3)])
    expect(server.log.slice(1).map(entry => entry.body.expectedVersions)).toEqual([{ one: 2, two: 1 }, { one: 3, two: 2 }])
    expect(server.issues.get('one')).toMatchObject({ version: 4, fields: { priority: 3 } })
  })

  it('stops at the version returned by our own write when another session edits before the batch', async () => {
    server.seed('one')
    server.seed('two')
    const handle = server.fetch.getMockImplementation()!
    server.fetch.mockImplementationOnce((url, init) => {
      const answer = handle(url, init)
      server.foreign('one', { priority: 4 })
      return answer
    })
    const first = updateIssue('one', { priority: 1, expectedVersion: 1 })
    const bulk = batchUpdateIssues(['one', 'two'], { priority: 2 }, 'workspace', { one: 1, two: 1 })
    await first
    await expect(bulk).rejects.toMatchObject({ status: 409, current: [{ id: 'one', version: 3, priority: 4 }] })
    expect(server.log[1].body.expectedVersions).toEqual({ one: 2, two: 1 })
    expect(server.issues.get('two')?.version).toBe(1)
  })

  it('omits the entire version map when a row has no positive version', async () => {
    server.seed('one')
    server.seed('two')
    const incomplete: Record<string, number>[] = [{ one: 1 }, { one: 1, two: 0 }, { one: 1, two: -1 }]
    for (const versions of incomplete) {
      await batchUpdateIssues(['one', 'two'], { priority: 1 }, 'workspace', versions)
      expect(server.log.at(-1)?.body).not.toHaveProperty('expectedVersions')
    }
  })

  it.each(['priority', 'status'])('explains the batch limit before sending %s for 1,001 issues', async field => {
    const ids = Array.from({ length: 1001 }, (_, i) => 'issue-' + i)
    const versions = Object.fromEntries(ids.map(id => [id, 1]))
    const input = field === 'priority' ? { priority: 2 as const } : { stateId: 'done' }
    server.fetch.mockResolvedValueOnce(Response.json({ error: 'invalid issue query' }, { status: 400 }))
    await expect(batchUpdateIssues(ids, input, 'workspace', versions)).rejects.toMatchObject({
      status: 400, message: 'batch updates are limited to 1000 issues',
    })
    expect(server.fetch).not.toHaveBeenCalled()
  })

  it('orders a bulk edit between single edits of the same issues', async () => {
    server.seed('issue-1', { priority: 0 })
    server.seed('issue-2', { priority: 0 })
    const single = updateIssue('issue-1', { stateId: 'started', expectedVersion: 1 })
    const bulk = batchUpdateIssues(['issue-1', 'issue-2'], { priority: 1 })
    const after = updateIssue('issue-1', { priority: 3, expectedVersion: 1 })
    const other = updateIssue('issue-2', { stateId: 'done', expectedVersion: 1 })
    const results = await Promise.allSettled([single, bulk, after, other])
    expect(results.map(result => result.status)).toEqual(['fulfilled', 'fulfilled', 'fulfilled', 'fulfilled'])
    // The bulk edit waited for the single one, and the later edits for it.
    expect(server.log.map(entry => `${entry.method} ${entry.path} ${entry.body.expectedVersion ?? ''}`.trim())).toEqual([
      'PATCH /api/issue-records/issue-1 1',
      'POST /api/issue-records/batch',
      'PATCH /api/issue-records/issue-1 3',
      'PATCH /api/issue-records/issue-2 2',
    ])
    expect(server.issues.get('issue-1')).toMatchObject({ version: 4, fields: { stateId: 'started', priority: 3 } })
    expect(server.issues.get('issue-2')).toMatchObject({ version: 3, fields: { stateId: 'done', priority: 1 } })
  })

  it('lets a single edit follow a bulk edit that is still in flight', async () => {
    server.seed('issue-1', { priority: 0 })
    const bulk = batchUpdateIssues(['issue-1'], { priority: 4 })
    const single = updateIssue('issue-1', { labelIds: ['bug'], expectedVersion: 1 })
    await expect(Promise.all([bulk, single])).resolves.toHaveLength(2)
    expect(server.patches('issue-1').map(entry => entry.body.expectedVersion)).toEqual([2])
    expect(server.issues.get('issue-1')).toMatchObject({ version: 3, fields: { priority: 4, labelIds: ['bug'] } })
  })

  it('chains an edit after a reaction to the same issue', async () => {
    server.seed('issue-1', { priority: 0 })
    const reaction = toggleIssueReaction('issue-1', '👍')
    const edit = updateIssue('issue-1', { priority: 2, expectedVersion: 1 })
    await expect(Promise.all([reaction, edit])).resolves.toHaveLength(2)
    expect(server.patches('issue-1').map(entry => entry.body.expectedVersion)).toEqual([2])
  })

  it('keeps the version after a repeat of stored values', async () => {
    server.seed('issue-1', { priority: 2 })
    const repeat = updateIssue('issue-1', { priority: 2, expectedVersion: 1 })
    expect(await repeat).toMatchObject({ version: 1, priority: 2 })
    const edit = updateIssue('issue-1', { stateId: 'started', expectedVersion: 1 })
    await expect(Promise.all([repeat, edit])).resolves.toHaveLength(2)
    expect(server.patches('issue-1').map(entry => entry.body.expectedVersion)).toEqual([1, 1])
    expect(server.issues.get('issue-1')?.version).toBe(2)
  })

  it('edits a parent right after closing its last sub-issue, before any realtime update', async () => {
    server.seed('parent', { stateId: 'todo' })
    server.seed('child', { stateId: 'todo' })
    server.closesParent('child', 'parent')
    // Both screens still show version 1 of each issue.
    const closed = await updateIssue('child', { stateId: 'done', expectedVersion: 1 })
    expect(closed).not.toHaveProperty('affectedIssues')
    expect(server.issues.get('parent')?.version).toBe(2)
    await expect(updateIssue('parent', { priority: 2, expectedVersion: 1 })).resolves.toMatchObject({ version: 3, priority: 2 })
    expect(server.patches('parent').map(entry => entry.body.expectedVersion)).toEqual([2])
    expect(server.issues.get('parent')).toMatchObject({ version: 3, fields: { stateId: 'done', priority: 2 } })
  })

  it('chains several quick edits of the parent after the side effect', async () => {
    server.seed('parent', { stateId: 'todo' })
    server.seed('child', { stateId: 'todo' })
    server.closesParent('child', 'parent')
    await updateIssue('child', { stateId: 'done', expectedVersion: 1 })
    const quick = [updateIssue('parent', { priority: 1, expectedVersion: 1 }), updateIssue('parent', { labelIds: ['bug'], expectedVersion: 1 })]
    await expect(Promise.all(quick)).resolves.toHaveLength(2)
    expect(server.patches('parent').map(entry => entry.body.expectedVersion)).toEqual([2, 3])
    expect(server.issues.get('parent')?.version).toBe(4)
  })

  it('still refuses an edit of an affected issue from a version no write of ours produced', async () => {
    server.seed('parent', { stateId: 'todo' })
    server.seed('child', { stateId: 'todo' })
    server.closesParent('child', 'parent')
    server.foreign('parent', { title: 'Elsewhere' })
    await updateIssue('child', { stateId: 'done', expectedVersion: 1 })
    // The parent moved to 2 elsewhere and to 3 by the side effect: version 1 is stale.
    await expect(updateIssue('parent', { priority: 2, expectedVersion: 1 })).rejects.toMatchObject({ status: 409 })
  })

  it('records the issues a bulk edit changed outside the bulk edit', async () => {
    server.seed('parent', { stateId: 'todo' })
    server.seed('child', { stateId: 'todo' })
    const batch = vi.fn((url: string, init?: RequestInit) => {
      if (init?.method === 'POST' && new URL(url, 'http://flow.local').pathname === '/api/issue-records/batch') {
        return Promise.resolve({ ok: true, status: 200, clone() { return this }, json: async () => [{ id: 'child', version: 2, stateId: 'done', affectedIssues: [{ id: 'parent', version: 2 }] }] } as unknown as Response)
      }
      return server.fetch(url, init)
    })
    vi.stubGlobal('fetch', batch)
    server.issues.get('parent')!.version = 2
    await batchUpdateIssues(['child'], { stateId: 'done' })
    await expect(updateIssue('parent', { priority: 2, expectedVersion: 1 })).resolves.toMatchObject({ version: 3 })
    expect(server.patches('parent').map(entry => entry.body.expectedVersion)).toEqual([2])
  })
})
