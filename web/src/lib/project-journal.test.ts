import { afterEach, describe, expect, it, vi } from 'vitest'
import { makeBootstrap, project, teammate } from '@/test/fixtures'
import type { FlowDocument, Project } from '@/types/flow'
import { fetchBootstrap, updateProject } from './api'
import { mergeWorkspaceDirectory } from './issue-detail-cache'
import { beginProjectEdit, beginProjectRead, confirmProjectReads, mergeProjectSummaries, retiredProjectRead } from './project-journal'
import { removeDocument } from './realtime-entity-sync'
import { clearSessionCaches } from './session-cache-registry'

const header = 'X-Flow-Journal-Head'
const tag = 'A'.repeat(43)
const changed = 'B'.repeat(43)
const scope = makeBootstrap({ issueCollectionPaged: true })
const key = scope.workspace.urlKey
const other = { ...project, id: 'other' }
const row = (summary: string) => ({ ...project, summary })
const body = (projects: Project[]) => ({ ...scope, projects })
const response = (token?: string) => new Response(null, { headers: token ? { [header]: token } : {} })
function edit(summary: string, id = project.id) {
  return beginProjectEdit(scope, id, { summary })
}
function save(summary: string, token?: string, id = project.id) {
  const change = edit(summary, id)
  change.observe(response(token))
  change.complete({ ...row(summary), id })
  expect(change.current(scope)).toBe(true)
}
function read() {
  const headers: Record<string, string> = {}
  const request = beginProjectRead(key, headers)
  return { ...request, sent: headers[header] }
}

afterEach(() => {
  clearSessionCaches()
  vi.unstubAllGlobals()
})

describe('project write and bootstrap ordering', () => {
  it('keeps the complete summary row when the lead reply arrives last', () => {
    const priority = beginProjectEdit(scope, project.id, { priority: 1 })
    const lead = beginProjectEdit(scope, project.id, { leadId: teammate.id })
    const summary = edit('New')
    const first = { ...row('Old'), priority: 1, priorityLabel: 'Urgent', updatedAt: '2026-12-01T10:00:00.123001Z' }
    const second = { ...first, lead: teammate, updatedAt: '2026-12-01T10:00:00.123002Z' }
    const third = { ...second, summary: 'New', updatedAt: '2026-12-01T10:00:00.123003Z' }
    priority.complete(first)
    const visible = priority.merge(row('Old'), first)
    summary.observe(response(tag + '.3'))
    summary.complete(third)
    expect(summary.current(scope)).toBe(true)
    const saved = summary.merge(visible, third)
    lead.complete(second)
    expect(lead.merge(saved, second)).toEqual(third)
    expect(saved).toEqual(third)
  })

  it('keeps the second summary when a later rename arrives between summary replies', () => {
    const first = edit('Alpha')
    const second = edit('Beta')
    const rename = beginProjectEdit(scope, project.id, { name: 'Renamed' })
    const alpha = { ...row('Alpha'), updatedAt: '2026-11-01T00:00:00.123001Z' }
    const beta = { ...row('Beta'), updatedAt: '2026-11-01T00:00:00.123002Z' }
    const renamed = { ...beta, name: 'Renamed', updatedAt: '2026-11-01T00:00:00.123003Z' }
    first.observe(response(tag + '.7'))
    first.complete(alpha)
    const visible = first.merge(project, alpha)
    rename.complete(renamed)
    const next = rename.merge(visible, renamed)
    second.observe(response(tag + '.8'))
    second.complete(beta)
    expect(second.current(scope)).toBe(true)
    expect(second.merge(next, beta)).toEqual(renamed)
  })

  it('keeps the newer summary through a rename and a delayed summary receipt', () => {
    const delayed = edit('mine')
    const answer = { ...row('mine'), updatedAt: '2026-11-01T00:00:00.123001Z' }
    const team = { ...row('team'), updatedAt: '2026-11-01T00:00:00.123002Z' }
    const rename = beginProjectEdit(scope, project.id, { name: 'Renamed' })
    const renamed = { ...team, name: 'Renamed', updatedAt: '2026-11-01T00:00:00.123003Z' }
    rename.complete(renamed)
    const visible = rename.merge(team, renamed)
    delayed.observe(response(tag + '.7'))
    delayed.complete(answer)
    expect(delayed.current(scope)).toBe(true)
    expect(delayed.merge(visible, answer)).toEqual(renamed)
  })

  it('keeps the read generation and summary order when removing a linked document', () => {
    const document = { id: 'doc', projectIds: [project.id] } as FlowDocument
    const resource = { id: document.id, projectId: project.id, type: 'document' as const, title: '', url: '', pinnedTeamIds: [], createdAt: '' }
    const parsed = read().record({ ...body([{ ...row('old'), resources: [resource] }]), documents: [document] })
    save('saved', tag + '.7')
    const next = removeDocument(parsed, document.id)
    expect(next.projects[0].resources).toEqual([])
    expect(mergeProjectSummaries(scope, [row('saved')], next.projects)[0].summary).toBe('saved')
    clearSessionCaches()
    expect(retiredProjectRead(next)).toBe(true)
    expect(retiredProjectRead(removeDocument(parsed, document.id))).toBe(true)
  })

  it('compares committed positions per project, even above the JS safe integer limit', () => {
    const older = edit('older')
    const newer = edit('newer')
    const unrelated = edit('other', other.id)
    newer.observe(response(tag + '.9007199254740993'))
    newer.complete(row('newer'))
    older.observe(response(tag + '.9007199254740992'))
    older.complete(row('older'))
    unrelated.observe(response(tag + '.10'))
    unrelated.complete(other)
    expect(older.current(scope)).toBe(false)
    expect(newer.current(scope)).toBe(true)
    expect(unrelated.current(scope)).toBe(true)
    const first = read()
    expect(first.sent).toBe(tag + '.9007199254740993')
    first.observe(response(first.sent))
    confirmProjectReads(mergeWorkspaceDirectory(scope, first.record(body([row('newer')]))))
    expect(read().sent).toBe(tag + '.10')
  })

  it('uses commit order even when request order is reversed', () => {
    const first = edit('first')
    save('second', tag + '.7')
    first.observe(response(tag + '.8'))
    first.complete(row('first'))
    expect(first.current(scope)).toBe(true)
    expect(read().sent).toBe(tag + '.8')
  })

  it('checks again at delivery, without restoring removed rows or overwriting other fields', () => {
    const old = read()
    const parsed = old.record(body([{ ...row('old'), name: 'remote name' }, other]))
    const directory = beginProjectRead(key).directory([row('old')])
    save('saved', tag + '.7')
    const latest = body([row('saved'), { ...other, summary: 'local' }])
    const fresh = mergeWorkspaceDirectory(latest, parsed)
    expect(fresh.projects[0]).toMatchObject({ name: 'remote name', summary: 'saved' })
    expect(fresh.projects[1]).toBe(other)
    expect(mergeProjectSummaries(scope, latest.projects, directory)[0].summary).toBe('saved')
    expect(mergeWorkspaceDirectory(latest, old.record(body([]))).projects).toEqual([])
    const covered = read()
    covered.observe(response(tag + '.8'))
    const confirmed = mergeWorkspaceDirectory(latest, covered.record(body([row('another edit')])))
    expect(confirmed.projects[0].summary).toBe('another edit')
    confirmProjectReads(confirmed)
    expect(read().sent).toBeUndefined()
    expect(mergeWorkspaceDirectory(confirmed, parsed).projects[0].summary).toBe('another edit')
  })

  it.each(['saved', ''])('keeps an accepted summary (%s) when the fallback list still has the old row', summary => {
    const directory = beginProjectRead(key)
    save(summary, tag + '.7')
    for (const value of ['old', summary]) {
      const incoming = directory.directory([{ ...row(value), name: 'remote name' }])
      expect(mergeProjectSummaries(scope, [row('old')], incoming)[0]).toMatchObject({ name: 'remote name', summary })
    }
    expect(mergeProjectSummaries(scope, [row('old')], directory.directory([]))).toEqual([])
    const later = beginProjectRead(key).directory([row('later')])
    expect(mergeProjectSummaries(scope, [row(summary)], later)[0].summary).toBe('later')
  })

  it('does not consume a newer write on a response that only covers the earlier one', () => {
    save('one', tag + '.5')
    const before = read()
    before.observe(response(tag + '.5'))
    save('two', tag + '.6')
    const parsed = before.record(body([row('one')]))
    expect(mergeWorkspaceDirectory(body([row('two')]), parsed).projects[0].summary).toBe('two')
    expect(read().sent).toBe(tag + '.6')
  })

  it('lets a new epoch progress even if a prior project no longer appears', () => {
    save('removed', tag + '.99')
    save('new', changed + '.2', other.id)
    const one = read()
    one.record(body([other]))
    const two = read()
    expect(new Set([one.sent, two.sent])).toEqual(new Set([tag + '.99', changed + '.2']))
    two.observe(response(changed + '.2'))
    confirmProjectReads(mergeWorkspaceDirectory(scope, two.record(body([other]))))
    expect(read().sent).toBe(tag + '.99')
    expect(read().sent).toBe(tag + '.99')
  })

  it.each([undefined, changed + '.7', tag + '.6', tag + '.07', tag + '.0', tag + '.9223372036854775808', tag + '.7, ' + tag + '.8'])(
    'keeps the floor after missing, foreign, behind or malformed evidence %s', token => {
      save('saved', tag + '.7')
      const incoming = read()
      incoming.observe(response(token))
      confirmProjectReads(mergeWorkspaceDirectory(scope, incoming.record(body([project]))))
      expect(read().sent).toBe(tag + '.7')
      save('saved')
      expect(read().sent).toBe(tag + '.7')
    },
  )

  it('invalidates pending edits on session and workspace resets, including same-user re-entry', () => {
    const before = edit('before')
    before.observe(response(tag + '.9'))
    clearSessionCaches(scope.viewer.id, key)
    before.complete(row('before'))
    expect(before.current(scope)).toBe(false)
    expect(read().sent).toBeUndefined()
    save('new', tag + '.11')
    const wrong = read()
    wrong.observe(response(tag + '.11'))
    wrong.record({ ...scope, viewer: teammate })
    wrong.record({ ...scope, workspace: { ...scope.workspace, id: 'replacement' } })
    expect(read().sent).toBe(tag + '.11')
    const headers: Record<string, string> = {}
    beginProjectRead('unrelated', headers)
    expect(headers).toEqual({})
    clearSessionCaches()
    expect(read().sent).toBeUndefined()
  })

  it.each([true, false])('keeps a concurrent rename in either arrival order, rename first %s', renameFirst => {
    const rename = beginProjectEdit(scope, project.id, { name: 'renamed' })
    const summary = edit('new')
    const renameResult = { ...row('old'), name: 'renamed' }
    const summaryResult = row('new')
    let visible = row('old')
    const apply = (change: ReturnType<typeof edit>, value: Project) => {
      change.complete(value)
      expect(change.current(scope)).toBe(true)
      visible = change.merge(visible, value)
    }
    summary.observe(response(tag + '.9'))
    if (renameFirst) apply(rename, renameResult)
    apply(summary, summaryResult)
    if (!renameFirst) apply(rename, renameResult)
    expect(visible).toMatchObject({ name: 'renamed', summary: 'new' })
    expect(read().sent).toBe(tag + '.9')
  })

  it('keeps a newer teammate rename when the summary receipt arrives later', () => {
    const summary = edit('new')
    const answer = { ...row('new'), updatedAt: '2026-12-01T10:00:01Z' }
    summary.observe(response(tag + '.9'))
    summary.complete(answer)
    const visible = { ...answer, name: 'Teammate', updatedAt: '2026-12-01T10:00:02Z' }
    expect(summary.merge(visible, answer)).toEqual(visible)
    expect(read().sent).toBe(tag + '.9')
  })

  it('holds a later displayed snapshot against a delayed PATCH and an older read', () => {
    save('initial', tag + '.5')
    const delayed = edit('late')
    delayed.observe(response(tag + '.6'))
    const stale = read()
    stale.observe(response(tag + '.6'))
    const fresh = read()
    fresh.observe(response(tag + '.7'))
    const loaded = fresh.record(body([row('peer')]))
    const displayed = mergeWorkspaceDirectory(scope, loaded)
    expect(read().sent).toBe(tag + '.5')
    expect(JSON.stringify(displayed.projects)).toBe(JSON.stringify(loaded.projects))
    confirmProjectReads(body(displayed.projects.map(item => ({ ...item }))))
    expect(read().sent).toBeUndefined()
    delayed.complete(row('late'))
    expect(delayed.current(displayed)).toBe(false)
    const older = mergeWorkspaceDirectory(displayed, stale.record(body([row('late')])))
    expect(older.projects[0].summary).toBe('peer')
    save('after', tag + '.8')
    expect(read().sent).toBe(tag + '.8')
  })

  it('orders a read and a late write in the same render without consuming discarded renders', () => {
    save('initial', tag + '.5')
    const delayed = edit('late')
    const fresh = read()
    fresh.observe(response(tag + '.7'))
    const abandoned = mergeWorkspaceDirectory(scope, fresh.record(body([row('peer')])))
    delayed.observe(response(tag + '.6'))
    delayed.complete(row('late'))
    expect(delayed.current(scope)).toBe(true)
    expect(delayed.merge(abandoned.projects[0], row('late')).summary).toBe('peer')
    expect(delayed.merge(scope.projects[0], row('late')).summary).toBe('late')
    expect(read().sent).toBe(tag + '.6')
    confirmProjectReads(abandoned)
    expect(delayed.current(scope)).toBe(false)
    expect(read().sent).toBeUndefined()
  })

  it('requires the row and its string summary, preserving an intentional clear', () => {
    const clear = beginProjectEdit(scope, project.id, { summary: '', name: undefined })
    const headers: Record<string, string> = clear.headers
    expect(headers[header]).toBe('request')
    clear.observe(response(tag + '.5'))
    clear.complete(row(''))
    expect(clear.current(scope)).toBe(true)
    const empty = body([row('')])
    const { summary: _, ...partial } = project
    const omitted = partial as Project
    const missing = read()
    missing.observe(response(tag + '.5'))
    const merged = mergeWorkspaceDirectory(empty, missing.record(body([omitted])))
    expect(merged.projects[0].summary).toBe('')
    confirmProjectReads(merged)
    expect(read().sent).toBe(tag + '.5')
    const directory = beginProjectRead(key).directory([omitted])
    expect(mergeProjectSummaries(scope, empty.projects, directory)[0].summary).toBe('')
    const malformed = edit('impossible')
    malformed.observe(response(tag + '.6'))
    malformed.complete(omitted)
    expect(malformed.current(scope)).toBe(false)
    const complete = read()
    complete.observe(response(tag + '.5'))
    const actual = mergeWorkspaceDirectory(scope, complete.record(empty))
    expect(actual.projects[0].summary).toBe('')
    confirmProjectReads(actual)
    expect(read().sent).toBeUndefined()
  })

  it('retires reads and callbacks across same-key replacement, logout and re-entry', () => {
    const first = edit('discard')
    const stale = read()
    const data = stale.record(body([row('discard')]))
    const replacement = { ...scope, workspace: { ...scope.workspace, id: 'replacement' } }
    const next = beginProjectEdit(replacement, project.id, { summary: 'new' })
    first.complete(row('discard'))
    expect(first.active(scope)).toBe(false)
    expect(first.current(replacement)).toBe(false)
    expect(stale.active()).toBe(false)
    expect(retiredProjectRead(data)).toBe(true)
    expect(next.active(scope)).toBe(false)
    const olderSession = read()
    clearSessionCaches()
    const later = edit('later')
    const priorResponse = olderSession.record(body([row('discard')]))
    expect(retiredProjectRead(priorResponse)).toBe(true)
    expect(mergeWorkspaceDirectory(scope, priorResponse)).toBe(scope)
    expect(later.active(scope)).toBe(true)
  })

  it('negotiates on the original requests only and waits for a complete body', async () => {
    const original = window.location.pathname + window.location.search + window.location.hash
    window.history.replaceState({}, '', '/' + key + '/projects')
    try {
      const token = tag + '.14'
      const headers = { [header]: token }
      const fetch = vi.fn()
        .mockResolvedValueOnce(Response.json(row('saved'), { headers }))
        .mockResolvedValueOnce(Response.json(body([row('saved')]), { headers }))
        .mockResolvedValueOnce(new Response('{', { headers }))
        .mockResolvedValueOnce(Response.json(body([row('saved')]), { headers }))
      vi.stubGlobal('fetch', fetch)
      const change = edit('saved')
      change.complete(await updateProject(project.id, { summary: 'saved' }, change))
      await fetchBootstrap(key, 'project-list')
      await expect(fetchBootstrap(key)).rejects.toThrow()
      const next = await fetchBootstrap(key)
      confirmProjectReads(mergeWorkspaceDirectory(scope, next))
      expect(fetch.mock.calls.map(([, init]) => new Headers(init.headers).get(header))).toEqual(['request', null, token, token])
      expect(read().sent).toBeUndefined()
    } finally {
      window.history.replaceState({}, '', original)
    }
  })
})

describe('journal retention', () => {
  it('retires old workspace reads and keeps a recently used journal', () => {
    const first = beginProjectRead('first')
    const recent = read()
    for (let i = 0; i < 100; i++) {
      beginProjectRead('workspace-' + i)
      read()
    }
    expect(first.active()).toBe(false)
    expect(recent.active()).toBe(true)
  })

  it('bounds confirmed writes and keeps delayed reads and edits from replacing newer rows', () => {
    const early = read()
    const late = edit('delayed')
    const first = edit('saved')
    first.complete(row('saved'))
    for (let i = 1; i <= 600; i++) {
      const id = 'project-' + i
      const updated = { ...row('confirmed'), id }
      save('new', tag + '.' + i, id)
      const fresh = read()
      fresh.observe(response(fresh.sent))
      confirmProjectReads(mergeWorkspaceDirectory(scope, fresh.record(body([updated]))))
    }
    expect(first.current(scope)).toBe(false)
    expect(early.active()).toBe(false)
    late.complete(row('delayed'))
    expect(late.current(scope)).toBe(false)
    expect(read().sent).toBeUndefined()
  })

  it('keeps a concurrent rename after retiring older edit markers', () => {
    const delayed = edit('summary')
    for (let i = 0; i < 600; i++) {
      const id = i ? 'other-' + i : project.id
      const rename = beginProjectEdit(scope, id, { name: 'changed' })
      rename.complete({ ...project, id, name: 'changed' })
    }
    delayed.complete(row('summary'))
    expect(delayed.merge({ ...project, name: 'changed' }, row('summary')).name).toBe('changed')
  })
})
