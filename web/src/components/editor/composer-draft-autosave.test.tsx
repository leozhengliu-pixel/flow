import { act, fireEvent, render, screen } from '@testing-library/react'
import { afterAll, afterEach, beforeAll, beforeEach, describe, expect, it, vi } from 'vitest'
import type { Editor } from '@tiptap/react'
import { Composer } from './composer'
import { I18nProvider } from '@/i18n/i18n'
import { TooltipProvider } from '@/components/ui/tooltip'
import { ApiError } from '@/lib/api-client'
import { logoutAccount } from '@/lib/api'
import { registerSessionEditor, SESSION_FLUSH_BOUND_MS } from '@/lib/session-cache-registry'
import { completeActionDialog, currentActionDialog } from '@/components/ui/action-dialog-service'
import { announceSessionChange, localViewer } from '@/lib/local-store-db'
import { resetDraftAutosaves, wasDiscardedDraft } from '@/lib/draft-autosave'
import { ClientStorage } from '@/lib/client-storage'
import { composerDraftKey, readLocalComposerDrafts, readComposerDraft, clearComposerDraft, writeComposerDraft } from '@/lib/composer-drafts'
import { makeBootstrap, viewer } from '@/test/fixtures'
import { AgentEntityDataContext } from '@/components/agent/agent-entity-data'
import type { Draft } from '@/types/flow'

// A controllable draft API: every request waits until the test answers it, and the answers act on an in-memory server that
// behaves like POST/PATCH/DELETE /api/drafts (a POST that carries a clientKey the server already has returns that draft).
type DraftRecord = Draft & { clientKey?: string }
type Pending = { kind: 'create' | 'update' | 'delete'; id?: string; input?: Record<string, unknown>; settled: boolean; apply: () => unknown; resolve: (value: unknown) => void; reject: (reason: unknown) => void }
const net = vi.hoisted(() => {
  const state = { pending: [] as Pending[], records: new Map<string, DraftRecord>(), seq: 0, missing: (id: string): unknown => new Error(`missing ${id}`) }
  const enqueue = (kind: Pending['kind'], id: string | undefined, input: Record<string, unknown> | undefined, apply: () => unknown) => new Promise((resolve, reject) => {
    state.pending.push({ kind, id, input, settled: false, apply, resolve, reject })
  })
  const now = () => new Date(Date.UTC(2026, 10, 15, 0, 0, state.seq)).toISOString()
  const create = (input: Record<string, unknown>) => enqueue('create', undefined, input, () => {
    const key = typeof input.clientKey === 'string' ? input.clientKey : ''
    const existing = key ? [...state.records.values()].find(item => item.clientKey === key && item.type === input.type && item.resourceId === input.resourceId) : undefined
    if (existing) { Object.assign(existing, input, { updatedAt: now() }); return { ...existing } }
    state.seq++
    const record = { ...input, id: `draft_${state.seq}`, userId: 'viewer', createdAt: now(), updatedAt: now() } as DraftRecord
    state.records.set(record.id, record)
    return { ...record }
  })
  const update = (id: string, input: Record<string, unknown>) => enqueue('update', id, input, () => {
    const record = state.records.get(id)
    if (!record) throw state.missing(id)
    Object.assign(record, input, { updatedAt: now() })
    return { ...record }
  })
  const remove = (id: string) => enqueue('delete', id, undefined, () => {
    if (!state.records.delete(id)) throw state.missing(id)
    return undefined
  })
  return { state, create, update, remove }
})
vi.mock('@/lib/api', async importOriginal => ({
  ...await importOriginal<typeof import('@/lib/api')>(),
  createDraft: vi.fn(net.create),
  updateDraft: vi.fn(net.update),
  deleteDraft: vi.fn(net.remove),
}))

const notFound = () => new ApiError('resource not found', 404, 'resource not found')
const networkDown = () => new TypeError('Failed to fetch')
const outcomes: Record<string, () => unknown> = {
  timeout: () => new DOMException('The operation timed out.', 'TimeoutError'),
  '502': () => new ApiError('Request failed: 502', 502),
  '503': () => new ApiError('Request failed: 503', 503),
  'network error (unknown outcome)': networkDown,
}

const originalRects = Object.getOwnPropertyDescriptor(Range.prototype, 'getClientRects')
const originalRect = Object.getOwnPropertyDescriptor(Range.prototype, 'getBoundingClientRect')
const originalFromPoint = Document.prototype.elementFromPoint
beforeAll(() => {
  Object.defineProperty(Range.prototype, 'getClientRects', { configurable: true, value: () => [] })
  Object.defineProperty(Range.prototype, 'getBoundingClientRect', { configurable: true, value: () => new DOMRect(0, 0, 1, 1) })
  Document.prototype.elementFromPoint = function (this: Document) { return this.body }
})
afterAll(() => {
  if (originalRects) Object.defineProperty(Range.prototype, 'getClientRects', originalRects)
  else Reflect.deleteProperty(Range.prototype, 'getClientRects')
  if (originalRect) Object.defineProperty(Range.prototype, 'getBoundingClientRect', originalRect)
  else Reflect.deleteProperty(Range.prototype, 'getBoundingClientRect')
  Document.prototype.elementFromPoint = originalFromPoint
})

let issueSeq = 0
let issueId = ''
beforeEach(() => {
  net.state.pending.length = 0
  net.state.records.clear()
  net.state.missing = () => notFound()
  localStorage.clear()
  announceSessionChange('viewer')
  // Each test edits its own issue, so nothing a previous test left behind can be mistaken for this one's draft.
  issueSeq++
  issueId = `issue-autosave-${issueSeq}`
})
afterEach(() => { vi.useRealTimers() })

type Props = Parameters<typeof Composer>[0]
const workspaceData = makeBootstrap()
const tree = (props: Props, data = workspaceData) => <AgentEntityDataContext.Provider value={data}><I18nProvider><TooltipProvider><Composer {...props}/></TooltipProvider></I18nProvider></AgentEntityDataContext.Provider>
// The issue page's composer: the same props detail-pane passes, metadata as a fresh inline object on every render.
const issueProps = (overrides: Partial<Props> = {}): Props => ({ draftType: 'comment', draftResourceId: issueId, draftTitle: 'Autosave issue', draftMetadata: { resourceType: 'issue' }, drafts: [], onSubmit: vi.fn().mockResolvedValue(undefined), ...overrides })
async function mount(props: Props) {
  const view = render(tree(props))
  await screen.findByRole('textbox', { name: 'Leave a comment…' })
  vi.useFakeTimers()
  return view
}
const editor = () => (document.querySelector('.ProseMirror') as HTMLElement & { editor: Editor }).editor
const typeText = (text: string) => act(() => { const current = editor(); current.commands.insertContentAt(current.state.doc.content.size - 1, text) })
const tick = (ms = 0) => act(() => vi.advanceTimersByTimeAsync(ms))
const unsettled = (kind?: Pending['kind']) => net.state.pending.filter(request => !request.settled && (!kind || request.kind === kind))
const requests = (kind: Pending['kind']) => net.state.pending.filter(request => request.kind === kind)
async function answer(request: Pending, how: 'ok' | 'lose-response' | { error: unknown } = 'ok') {
  request.settled = true
  if (how === 'ok') {
    let value: unknown
    try { value = request.apply() } catch (error) { request.reject(error); await tick(); return }
    request.resolve(value)
  } else if (how === 'lose-response') {
    try { request.apply() } catch { /* the server's answer is lost either way */ }
    request.reject(networkDown())
  } else request.reject(how.error)
  await tick()
}
/** Answers every request in arrival order (and any request those answers lead to) and lets every timer run. */
async function settle() {
  for (let round = 0; round < 60; round++) {
    const next = unsettled()[0]
    if (next) await answer(next)
    else await tick(60_000)
    if (!unsettled().length) { await tick(60_000); if (!unsettled().length) return }
  }
  throw new Error('draft requests did not settle')
}
const recordsFor = (resourceId: string) => [...net.state.records.values()].filter(record => record.resourceId === resourceId)
const seeded = (resourceId: string, body: string, bodyData?: Record<string, unknown>): Draft => {
  const record = { id: `draft_seed_${resourceId}`, userId: viewer.id, type: 'comment', resourceId, title: 'Autosave issue', body, metadata: { resourceType: 'issue', ...(bodyData ? { bodyData } : {}) }, createdAt: '2026-11-01T00:00:00.000Z', updatedAt: '2026-11-01T00:00:00.000Z' } as Draft
  net.state.records.set(record.id, { ...record })
  return record
}

describe('comment draft autosave', () => {
  it.for([false, true])('opens the server card after leaving a local mirror (linked: %s)', async (linked, { onTestFinished }) => {
    const original = location.href
    onTestFinished(() => history.replaceState(null, '', original))
    const draft = seeded(issueId, 'Server')
    writeComposerDraft({ ...draft, userId: localViewer!, type: 'comment', resourceId: issueId, body: 'Mirror', updatedAt: '2026-10-01' }, workspaceData.workspace.id)
    if (linked) history.replaceState(null, '', '?draftId=' + draft.id)
    const page = await mount(issueProps())
    expect(editor().getText()).toBe('Mirror')
    page.unmount()
    expect(requests('update').map(request => request.input?.body)).toEqual([])
    history.replaceState(null, '', '?draftId=' + draft.id)
    vi.useRealTimers()
    await mount(issueProps({ drafts: [draft] }))
    expect(editor().getText()).toBe('Server')
    await tick(350)
    expect(requests('update')).toHaveLength(0)
  })

  it.for([false, true])('ignores a future local clock when reopening a saved comment (linked: %s)', async (linked, { onTestFinished }) => {
    const original = location.href
    onTestFinished(() => history.replaceState(null, '', original))
    const draft = seeded(issueId, 'Server')
    const page = await mount(issueProps({ drafts: [draft] }))
    page.unmount()
    writeComposerDraft({ ...draft, userId: localViewer!, type: 'comment', resourceId: issueId, body: 'Local', updatedAt: '2099-01-01' }, workspaceData.workspace.id)
    vi.useRealTimers()
    if (linked) history.replaceState(null, '', '?draftId=' + draft.id)
    await mount(issueProps())
    expect(editor().getText()).toBe('Server')
  })

  it('opens the newer server text from a refreshed draft card after saving and leaving', async ({ onTestFinished }) => {
    const original = location.href
    onTestFinished(() => history.replaceState(null, '', original))
    const page = await mount(issueProps())
    await typeText('A')
    await settle()
    page.unmount()
    const [draft] = recordsFor(issueId)
    Object.assign(draft, { body: 'B', metadata: { resourceType: 'issue' }, updatedAt: draft.updatedAt.replace('.000Z', '.000001Z') })
    vi.useRealTimers()
    history.replaceState(null, '', '?draftId=' + draft.id)
    await mount(issueProps({ drafts: [draft] }))
    expect(editor().getText()).toBe('B')
    await tick(350)
    expect(requests('update')).toHaveLength(0)
    await typeText(' edited')
    await settle()
    expect(recordsFor(issueId).map(item => item.body)).toEqual(['B edited'])
  })

  it('keeps both linked comment edits across a create retry', async ({ onTestFinished }) => {
    const original = location.href
    onTestFinished(() => history.replaceState(null, '', original))
    const page = await mount(issueProps())
    await typeText('A')
    await tick(350)
    const [create] = unsettled('create')
    const listed = create.apply() as Draft
    page.unmount()
    vi.useRealTimers()
    history.replaceState(null, '', '?draftId=' + listed.id)
    const linked = await mount(issueProps({ drafts: [listed] }))
    await typeText('B')
    linked.unmount()
    await answer(create, { error: networkDown() })
    await tick(1_000)
    expect(unsettled('create')).toHaveLength(1)
    vi.useRealTimers()
    await mount(issueProps({ drafts: [listed] }))
    await typeText('C')
    await tick(350)
    await answer(unsettled('create')[0])
    await settle()
    expect(recordsFor(issueId).map(item => item.body)).toEqual(['ABC'])
  })

  it('restores the next comment after sending a linked draft and reloading its URL', async ({ onTestFinished }) => {
    const original = location.href
    onTestFinished(() => history.replaceState(null, '', original))
    const first = seeded(issueId, 'First')
    history.replaceState(null, '', '?draftId=' + first.id)
    const view = await mount(issueProps({ drafts: [first] }))
    expect(editor().getText()).toBe('First')
    fireEvent.click(screen.getByRole('button', { name: 'Submit comment' }))
    await settle()
    await typeText('Second')
    await settle()
    expect(recordsFor(issueId).map(item => item.body)).toEqual(['Second'])
    view.unmount()
    resetDraftAutosaves()
    vi.useRealTimers()
    await mount(issueProps({ drafts: recordsFor(issueId) }))
    expect(editor().getText()).toBe('Second')
  })

  it.each(['resource', 'type'])('ignores a link for another %s when opening a reply', async other => {
    const original = location.href
    const reply = seeded(issueId, 'My reply')
    const linked = { ...reply, id: 'other', body: 'Other', ...(other === 'resource' ? { resourceId: 'parent' } : { type: 'project_update' }) }
    history.replaceState(null, '', '?draftId=other')
    try {
      await mount(issueProps({ drafts: [linked, reply] }))
      expect(editor().getText()).toBe('My reply')
    } finally { history.replaceState(null, '', original) }
  })

  it('shares a pending edit when reopening the same draft through a link', async ({ onTestFinished }) => {
    const original = location.href
    onTestFinished(() => history.replaceState(null, '', original))
    const draft = seeded(issueId, 'First')
    const props = issueProps({ drafts: [draft] })
    const view = await mount(props)
    await typeText(' edit')
    view.unmount()
    vi.useRealTimers()
    history.replaceState(null, '', '?draftId=' + draft.id)
    await mount(props)
    expect(editor().getText()).toBe('First edit')
    await typeText(' too')
    await tick(350)
    expect(unsettled('update')).toHaveLength(1)
    await settle()
    expect(recordsFor(issueId)[0].body).toBe('First edit too')
  })

  it('edits the linked draft after another comment on the issue was open', async ({ onTestFinished }) => {
    const original = location.href
    onTestFinished(() => history.replaceState(null, '', original))
    const other = seeded(issueId, 'Other')
    const selected = { ...other, id: 'chosen', body: 'Chosen' }
    net.state.records.set(selected.id, selected)
    const props = issueProps({ drafts: [other, selected] })
    const previous = await mount(props)
    await settle()
    previous.unmount()
    vi.useRealTimers()
    history.replaceState(null, '', '?draftId=chosen')
    const opened = await mount(props)
    expect(editor().getText()).toBe('Chosen')
    await typeText(' edit')
    opened.unmount()
    vi.useRealTimers()
    history.replaceState(null, '', original)
    await mount(issueProps({ drafts: [selected, other] }))
    expect(editor().getText()).toBe('Chosen edit')
    await settle()
    expect(net.state.records.get(selected.id)?.body).toBe('Chosen edit')
    expect(net.state.records.get(other.id)?.body).toBe('Other')
  })

  it('1. a slow first create with continued edits ends with exactly one draft holding the latest content', async () => {
    await mount(issueProps())
    await typeText('@')
    await tick(350)
    expect(requests('create')).toHaveLength(1)
    // The first POST is still pending while the user keeps typing and the debounce fires again and again.
    for (const text of [' a', 'b', 'c']) { await typeText(text); await tick(350) }
    expect(requests('create')).toHaveLength(1)
    await settle()
    expect(requests('create')).toHaveLength(1)
    expect(recordsFor(issueId)).toHaveLength(1)
    expect(recordsFor(issueId)[0].body).toBe('@ abc')
  })

  it.each(Object.keys(outcomes))('2. a PATCH that fails with %s keeps the draft and creates no other', async name => {
    const draft = seeded(issueId, 'first words')
    await mount(issueProps({ drafts: [draft] }))
    await typeText(' and more')
    await tick(350)
    expect(unsettled('update')).toHaveLength(1)
    await answer(unsettled('update')[0], { error: outcomes[name]() })
    await settle()
    expect(requests('create')).toHaveLength(0)
    expect(requests('update').every(request => request.id === draft.id)).toBe(true)
    expect(recordsFor(issueId)).toHaveLength(1)
    expect(recordsFor(issueId)[0].body).toBe('first words and more')
  })

  it('saves an edit as a new comment when the draft was deleted elsewhere', async () => {
    const draft = seeded(issueId, 'Saved')
    await mount(issueProps({ drafts: [draft] }))
    net.state.records.delete(draft.id)
    await typeText(' again')
    await settle()
    expect(requests('update')).toHaveLength(1)
    expect(requests('create')).toHaveLength(1)
    expect(recordsFor(issueId).map(record => record.body)).toEqual(['Saved again'])
    expect(recordsFor(issueId)[0].id).not.toBe(draft.id)
  })

  it('clears the local comment after the first deletion reply is lost', async () => {
    await mount(issueProps())
    await typeText('Remove me')
    await settle()
    expect(readComposerDraft('comment', issueId, workspaceData.workspace.id)?.body).toBe('Remove me')
    act(() => { editor().commands.clearContent() })
    await tick(350)
    await answer(unsettled('delete')[0], 'lose-response')
    await settle()
    expect(requests('delete')).toHaveLength(2)
    expect(readComposerDraft('comment', issueId, workspaceData.workspace.id)).toBeUndefined()
  })

  it('3. an update the server applied but whose response was lost is retried as the same draft, never copied', async () => {
    const draft = seeded(issueId, 'kept')
    await mount(issueProps({ drafts: [draft] }))
    await typeText(' safe')
    await tick(350)
    await answer(unsettled('update')[0], 'lose-response')
    await settle()
    expect(requests('create')).toHaveLength(0)
    expect(recordsFor(issueId).map(record => [record.id, record.body])).toEqual([[draft.id, 'kept safe']])
  })

  it('3. a create the server applied but whose response was lost is retried without a second draft', async () => {
    await mount(issueProps())
    await typeText('lost reply')
    await tick(350)
    await answer(unsettled('create')[0], 'lose-response')
    await typeText(' and later')
    await tick(350)
    await settle()
    expect(recordsFor(issueId)).toHaveLength(1)
    expect(recordsFor(issueId)[0].body).toBe('lost reply and later')
  })

  it('4. switching issues with responses arriving out of order keeps each draft on its own issue', async () => {
    const first = issueId, second = `${issueId}-other`
    const view = await mount(issueProps())
    await typeText('for the first issue')
    await tick(350)
    view.rerender(tree(issueProps({ draftResourceId: second })))
    await tick()
    const switchedText = editor().getText()
    await typeText('for the second issue')
    await tick(350)
    const [firstCreate, secondCreate] = unsettled('create')
    expect(secondCreate?.input?.resourceId).toBe(second)
    await answer(secondCreate)
    await answer(firstCreate)
    await typeText(' again')
    await tick(350)
    await settle()
    expect(recordsFor(first).map(record => record.body)).toEqual(['for the first issue'])
    expect(recordsFor(second).map(record => record.body)).toEqual(['for the second issue again'])
    expect(requests('update').every(request => recordsFor(second).some(record => record.id === request.id) && request.input?.resourceId === second)).toBe(true)
    expect(switchedText).toBe('')
  })

  it('4. unmounting while the first create is pending and coming back makes no second draft', async () => {
    const view = await mount(issueProps())
    await typeText('typed before leaving')
    await tick(350)
    expect(unsettled('create')).toHaveLength(1)
    view.unmount()
    vi.useRealTimers()
    // data.drafts has not caught up yet: the page comes back with no draft for the issue.
    await mount(issueProps())
    const restoredText = editor().getText()
    await typeText(', back again')
    await tick(350)
    await settle()
    expect(requests('create')).toHaveLength(1)
    expect(recordsFor(issueId)).toHaveLength(1)
    expect(restoredText).toBe('typed before leaving')
    expect(recordsFor(issueId)[0].body).toBe('typed before leaving, back again')
  })

  it.each([0, 350])('clears the last saved revision when sending a final edit after %i ms', async delay => {
    const onSubmit = vi.fn().mockResolvedValue(undefined)
    await mount(issueProps({ onSubmit }))
    await typeText('Almost')
    await settle()
    expect(readComposerDraft('comment', issueId, workspaceData.workspace.id)?.body).toBe('Almost')
    await typeText(' done')
    await tick(delay)
    expect(unsettled('update')).toHaveLength(delay === 0 ? 0 : 1)
    fireEvent.click(screen.getByRole('button', { name: 'Submit comment' }))
    await settle()
    expect(onSubmit).toHaveBeenCalledWith('Almost done', expect.anything())
    expect(recordsFor(issueId)).toHaveLength(0)
    expect(readComposerDraft('comment', issueId, workspaceData.workspace.id)).toBeUndefined()
  })

  it('clears the unchanged local copy after a lost update reply and post', async () => {
    const onSubmit = vi.fn().mockResolvedValue(undefined)
    await mount(issueProps({ onSubmit }))
    await typeText('Almost')
    await settle()
    await typeText(' done')
    await tick(350)
    await answer(unsettled('update')[0], 'lose-response')
    expect(readComposerDraft('comment', issueId, workspaceData.workspace.id)?.body).toBe('Almost')
    fireEvent.click(screen.getByRole('button', { name: 'Submit comment' }))
    await settle()
    expect(onSubmit).toHaveBeenCalledWith('Almost done', expect.anything())
    expect(recordsFor(issueId)).toHaveLength(0)
    expect(readComposerDraft('comment', issueId, workspaceData.workspace.id)).toBeUndefined()
  })

  it('5. sending while the first create is in flight leaves no draft behind', async () => {
    const onSubmit = vi.fn().mockResolvedValue(undefined)
    await mount(issueProps({ onSubmit }))
    await typeText('send me')
    await tick(350)
    expect(unsettled('create')).toHaveLength(1)
    fireEvent.click(screen.getByRole('button', { name: 'Submit comment' }))
    await tick()
    expect(onSubmit).toHaveBeenCalledWith('send me', expect.anything())
    await settle()
    expect(recordsFor(issueId)).toHaveLength(0)
    expect(localStorage.getItem(composerDraftKey('comment', issueId, 'viewer', workspaceData.workspace.id))).toBeNull()
    expect(editor().getText()).toBe('')
  })

  it('5. sending while an update is in flight does not bring the draft back after the delete', async () => {
    const draft = seeded(issueId, 'almost')
    await mount(issueProps({ drafts: [draft] }))
    await typeText(' sent')
    await tick(350)
    const patch = unsettled('update')[0]
    expect(patch).toBeDefined()
    fireEvent.click(screen.getByRole('button', { name: 'Submit comment' }))
    await tick()
    // If the client deletes right away, the delete reaches the server before the PATCH does.
    for (const remove of unsettled('delete')) await answer(remove)
    await answer(patch)
    await settle()
    expect(recordsFor(issueId)).toHaveLength(0)
    expect(localStorage.getItem(composerDraftKey('comment', issueId, 'viewer', workspaceData.workspace.id))).toBeNull()
    expect(editor().getText()).toBe('')
  })

  it.each(['deleted', 'still on server'])('keeps a sent comment out of the composer after lost deletion replies (%s)', async outcome => {
    const view = await mount(issueProps())
    await typeText('Sent once')
    await settle()
    const local = () => readComposerDraft('comment', issueId, workspaceData.workspace.id)
    expect(local()?.body).toBe('Sent once')
    fireEvent.click(screen.getByRole('button', { name: 'Submit comment' }))
    await tick()
    for (const delay of [1000, 2000, 4000, 0]) {
      await answer(unsettled('delete')[0], outcome === 'deleted' ? 'lose-response' : { error: networkDown() })
      await tick(delay)
    }
    expect(recordsFor(issueId)).toHaveLength(outcome === 'deleted' ? 0 : 1)
    expect.soft(local()).toBeUndefined()
    view.unmount()
    resetDraftAutosaves()
    vi.useRealTimers()
    await mount(issueProps({ drafts: recordsFor(issueId) }))
    expect(editor().getText()).toBe('')
  })

  it.each(['Next comment', 'Earlier'])('preserves a newer local revision when an earlier send finishes (%s)', async body => {
    let posted!: () => void
    await mount(issueProps({ onSubmit: () => new Promise<void>(resolve => { posted = resolve }) }))
    await typeText('Earlier')
    await settle()
    fireEvent.click(screen.getByRole('button', { name: 'Submit comment' }))
    await tick()
    const key = composerDraftKey('comment', issueId, 'viewer', workspaceData.workspace.id)
    const earlier = readComposerDraft('comment', issueId, workspaceData.workspace.id)
    localStorage.setItem(key, JSON.stringify({ ...earlier, body, updatedAt: '2026-12-26' }))
    posted()
    await tick()
    await settle()
    expect(readComposerDraft('comment', issueId, workspaceData.workspace.id)?.body).toBe(body)
  })

  it.each(['confirmed', 'unconfirmed'])('deletes only confirmed comment drafts during sign-out (%s)', async state => {
    announceSessionChange(viewer.id)
    const draft = seeded(issueId, 'ready')
    let posted!: () => void
    const onSubmit = vi.fn(() => new Promise<void>(resolve => { posted = resolve }))
    const view = await mount(issueProps({ drafts: [draft], onSubmit }))
    fireEvent.click(screen.getByRole('button', { name: 'Submit comment' }))
    expect(onSubmit).toHaveBeenCalledOnce()
    let failSave!: () => void
    const unregister = registerSessionEditor(() => new Promise<boolean>(resolve => { failSave = () => resolve(false) }), () => {})
    vi.stubGlobal('fetch', vi.fn(async () => new Response(null, { status: 204 })))
    const logout = logoutAccount()
    try {
      await tick()
      expect(requests('delete')).toHaveLength(0)
      expect(wasDiscardedDraft(draft.id)).toBe(false)
      if (state === 'confirmed') posted()
      await tick()
      expect(wasDiscardedDraft(draft.id)).toBe(state === 'confirmed')
      failSave()
      await tick(SESSION_FLUSH_BOUND_MS - 1)
      const earlyDialog = currentActionDialog()
      for (const remove of unsettled('delete')) {
        expect(localViewer).toBe(draft.userId)
        await answer(remove)
      }
      await tick(1)
      expect(currentActionDialog()?.title).toBe('Discard changes?')
      completeActionDialog(true)
      expect(await logout).toBeUndefined()
      announceSessionChange('other')
      if (state === 'unconfirmed') posted()
      await tick()
      expect.soft(wasDiscardedDraft(draft.id)).toBe(false)
      view.unmount()
      announceSessionChange(viewer.id)
      vi.useRealTimers()
      const reopened = await mount(issueProps({ drafts: recordsFor(issueId) }))
      expect.soft(editor().getText()).toBe(state === 'confirmed' ? '' : draft.body)
      reopened.unmount()
      // A second device has only the server copy.
      expect(recordsFor(issueId)).toEqual(state === 'confirmed' ? [] : [draft])
      expect(requests('delete').map(request => request.id)).toEqual(state === 'confirmed' ? [draft.id] : [])
      expect(earlyDialog).toBeUndefined()
    } finally {
      if (currentActionDialog()) completeActionDialog(false)
      unregister()
      vi.unstubAllGlobals()
    }
  })

  it.each(['independent', 'kept'])('uses the %s draft key when the previous editor reports a late failure', async mode => {
    let fail!: (error: Error) => void
    const create = vi.fn().mockImplementationOnce(() => new Promise<void>((_, reject) => { fail = reject })).mockResolvedValue(undefined)
    const props = issueProps({ onCreateComment: create })
    const send = () => fireEvent.click(screen.getByLabelText('Submit comment'))
    const first = await mount(props)
    typeText('Same words')
    send()
    first.unmount()
    await tick(10)
    if (mode === 'independent') {
      vi.useRealTimers()
      await mount(props)
      expect(editor().isEmpty).toBe(true)
      typeText('Same words')
    }
    await act(async () => fail(networkDown()))
    await tick()
    if (mode === 'kept') {
      vi.useRealTimers()
      await mount(props)
    }
    expect(editor().getText()).toBe('Same words')
    send()
    await tick()
    expect(create.mock.calls[1][2] === create.mock.calls[0][2]).toBe(mode === 'kept')
    await settle()
  })

  it.each(['kept', 'discarded', 'changed', 'formatted'])('scopes a failed comment key to the %s draft after remount', async mode => {
    const create = vi.fn().mockRejectedValueOnce(networkDown()).mockResolvedValue(undefined)
    const props = issueProps({ onCreateComment: create })
    const send = () => fireEvent.click(screen.getByLabelText('Submit comment'))
    const view = await mount(props)
    typeText('First')
    send()
    await tick()
    await settle()
    expect(editor().getText()).toBe('First')
    expect(recordsFor(issueId)).toHaveLength(1)
    if (mode === 'discarded') act(() => { editor().commands.clearContent() })
    if (mode === 'changed') typeText(' version')
    if (mode === 'formatted') act(() => { editor().chain().selectAll().toggleBold().run() })
    await settle()
    view.unmount()
    vi.useRealTimers()
    await mount({ ...props, drafts: recordsFor(issueId) })
    if (mode === 'discarded') {
      expect(editor().isEmpty).toBe(true)
      typeText('First')
    }
    send()
    await tick()
    expect(create.mock.calls[1][0]).toBe(mode === 'changed' ? 'First version' : 'First')
    expect(create.mock.calls[1][2] === create.mock.calls[0][2]).toBe(mode === 'kept')
    await settle()
    typeText('First')
    send()
    await tick()
    expect(create.mock.calls[2][2]).not.toBe(create.mock.calls[0][2])
    await settle()
  })

  it('6. a failed send restores the body, its mention and its attachment, and keeps the one draft', async () => {
    const bodyData = { type: 'doc', content: [{ type: 'paragraph', content: [{ type: 'text', text: 'see ' }, { type: 'mention', attrs: { id: 'app-restore', label: 'Build agent' } }, { type: 'text', text: ' here' }] }, { type: 'image', attrs: { src: 'https://files.example.test/shot.png', alt: 'shot' } }] }
    const draft = seeded(issueId, 'see @Build agent here', bodyData)
    const onSubmit = vi.fn().mockRejectedValueOnce(new Error('Network down')).mockResolvedValue(undefined)
    const { container } = await mount(issueProps({ drafts: [draft], onSubmit }))
    fireEvent.click(screen.getByRole('button', { name: 'Submit comment' }))
    await tick()
    await settle()
    expect(screen.getByRole('alert')).toHaveTextContent('Network down')
    expect(editor().getText()).toContain('see')
    expect(JSON.stringify(editor().getJSON())).toContain('app-restore')
    expect(container.querySelector('img[src="https://files.example.test/shot.png"]')).not.toBeNull()
    expect(recordsFor(issueId).map(record => record.id)).toEqual([draft.id])
    expect(requests('create')).toHaveLength(0)
    fireEvent.click(screen.getByRole('button', { name: 'Submit comment' }))
    await tick()
    await settle()
    expect(onSubmit).toHaveBeenCalledTimes(2)
    expect(JSON.stringify(onSubmit.mock.calls[1][1])).toContain('app-restore')
    expect(JSON.stringify(onSubmit.mock.calls[1][1])).toContain('https://files.example.test/shot.png')
    expect(recordsFor(issueId)).toHaveLength(0)
  })

  it('7. an unchanged draft sends nothing however often the parent re-renders', async () => {
    const draft = seeded(issueId, 'already saved')
    const view = await mount(issueProps({ drafts: [draft] }))
    for (let render = 0; render < 6; render++) {
      view.rerender(tree(issueProps({ drafts: [draft], draftMetadata: { resourceType: 'issue' } })))
      await tick(200)
    }
    await tick(5_000)
    expect(net.state.pending).toHaveLength(0)
  })

  it('7. one edit followed by parent re-renders sends one save', async () => {
    const view = await mount(issueProps())
    await typeText('only once')
    for (let render = 0; render < 6; render++) {
      view.rerender(tree(issueProps({ draftMetadata: { resourceType: 'issue' } })))
      await tick(100)
    }
    await settle()
    for (let render = 0; render < 6; render++) {
      view.rerender(tree(issueProps({ draftMetadata: { resourceType: 'issue' } })))
      await tick(400)
    }
    expect(net.state.pending.map(request => request.kind)).toEqual(['create'])
    expect(recordsFor(issueId).map(record => record.body)).toEqual(['only once'])
  })
})

it('keeps saved comments with their author and preserves unowned drafts privately', async () => {
  const legacy = 'flow:composer-draft:comment:legacy'
  const raw = JSON.stringify({ type: 'comment', resourceId: 'legacy', body: 'earlier words' })
  localStorage.setItem(legacy, raw)
  try {
    const view = await mount(issueProps())
    await typeText('my words')
    await settle()
    view.unmount()
    announceSessionChange()
    announceSessionChange('other')
    expect(readLocalComposerDrafts('other', workspaceData.workspace.id)).toEqual([])
    expect(readComposerDraft('comment', issueId, workspaceData.workspace.id)).toBeUndefined()
    expect(readComposerDraft('comment', 'legacy', workspaceData.workspace.id)).toBeUndefined()
    clearComposerDraft('comment', issueId, 'other', workspaceData.workspace.id)
    announceSessionChange('viewer')
    expect(readLocalComposerDrafts('viewer', workspaceData.workspace.id).map(draft => draft.body)).toEqual(['my words'])
    expect(readComposerDraft('comment', issueId, workspaceData.workspace.id)?.body).toBe('my words')
    ClientStorage.clearAllNonAuthData()
    expect(localStorage.getItem(legacy)).toBe(raw)
  } finally { announceSessionChange() }
})

it('keeps the same numbered issue draft through a rename and separates a reused workspace URL', async () => {
  const original = location.href
  const data = makeBootstrap()
  const page = (id: string, urlKey: string) => {
    history.replaceState(null, '', '/' + urlKey + '/issue/TST-12')
    const workspace = { ...data.workspace, id, urlKey }
    return tree(issueProps({ draftResourceId: 'issue_12' }), { ...data, workspace })
  }
  try {
    const view = render(page('first', 'old-key'))
    vi.useFakeTimers()
    await typeText('Original draft')
    await settle()
    view.rerender(page('second', 'old-key'))
    expect.soft(editor().getText()).toBe('')
    await typeText('Different draft')
    await settle()
    view.unmount()
    const renamed = render(page('first', 'new-key'))
    expect.soft(editor().getText()).toBe('Original draft')
    renamed.unmount()
    render(page('second', 'old-key'))
    expect(editor().getText()).toBe('Different draft')
  } finally { history.replaceState(null, '', original) }
})

it('resumes the earlier local draft before Drafts opens and updates its server record', async () => {
  announceSessionChange(viewer.id)
  const key = composerDraftKey('comment', issueId, viewer.id, '')
  const record = seeded(issueId, 'Original')
  localStorage.setItem(key, JSON.stringify(record))
  await mount(issueProps())
  expect.soft(editor().getText()).toBe('Original')
  await typeText(' revision')
  await settle()
  expect(requests('create')).toHaveLength(0)
  expect(recordsFor(issueId)).toMatchObject([{ id: record.id, body: 'Original revision' }])
  expect(localStorage.getItem(composerDraftKey('comment', issueId, viewer.id, workspaceData.workspace.id))).toContain('Original revision')
  expect(localStorage.getItem(key)).toBeNull()
})

it.each(['send', 'save'])('retires an uncopied comment after %s while storage is full', async action => {
  const key = 'flow:composer-draft:comment:' + issueId
  localStorage.setItem(key, JSON.stringify({ type: 'comment', resourceId: issueId, body: 'Original' }))
  const { keepUncopiedDrafts } = await import('@/test/uncopied-drafts')
  keepUncopiedDrafts('viewer')
  const storage = vi.spyOn(Storage.prototype, 'setItem').mockImplementation(() => { throw new DOMException('Full', 'QuotaExceededError') })
  try {
    const props = issueProps()
    await mount(props)
    expect(editor().getText()).toBe('Original')
    await typeText(' revision')
    if (action === 'send') fireEvent.click(screen.getByRole('button', { name: 'Submit comment' }))
    await settle()
    if (action === 'send') expect(props.onSubmit).toHaveBeenCalledWith('Original revision', expect.anything())
    else expect(recordsFor(issueId)).toMatchObject([{ body: 'Original revision' }])
    expect(localStorage.getItem(key)).toBeNull()
  } finally { storage.mockRestore() }
})
