import { beginSessionFlush, clearSessionCaches, flushBeforeSessionEnd } from '@/lib/session-cache-registry'
import { act, fireEvent, render, screen } from '@testing-library/react'
import { MemoryRouter } from 'react-router-dom'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { I18nProvider } from '@/i18n/i18n'
import { ISSUE_QUERY_INVALIDATED } from '@/components/issue-explorer/paged-issue-invalidation'
import { ApiError } from '@/lib/api-client'
import { listIssueRecords } from '@/lib/api'
import { createIssueChoices, IssueChoices } from '@/lib/issue-label-choices'
import { label, makeBootstrap, makeIssue } from '@/test/fixtures'
import type { BootstrapData, Release, ReleasePipeline } from '@/types/flow'
import { ReleaseDetailPage } from './release-detail-page'

vi.mock('@/lib/api', async importOriginal => ({ ...(await importOriginal<typeof import('@/lib/api')>()), recordRecentResource: vi.fn(async () => {}), listIssueRecords: vi.fn(async () => ({ issues: [], total: 0 })) }))
vi.mock('@/lib/route-pages', () => ({ AgentChatPanel: () => null }))

const pipeline = { id: 'pipeline-1', slugId: 'app', name: 'App', teamIds: [], type: 'scheduled', production: true, stages: ['Planned', 'Released'], stageStatuses: { Planned: 'planned', Released: 'released' }, position: 0, pathFilters: [], createdAt: '', updatedAt: '' } as unknown as ReleasePipeline
const release = { id: 'release-1', slugId: 'one', name: 'One', pipelineId: 'pipeline-1', stage: 'Planned', status: 'planned', issueIds: [], resources: [], releaseNotes: 'Old notes', createdAt: '', updatedAt: '' } as unknown as Release

function page(data: BootstrapData) {
  return <MemoryRouter><I18nProvider><ReleaseDetailPage data={data} pipeline={pipeline} release={release} tab="release-notes" onNavigate={vi.fn()} onOpenSidebar={vi.fn()} onReload={vi.fn(async () => {})}/></I18nProvider></MemoryRouter>
}

beforeEach(() => localStorage.setItem('flow:locale', 'en'))

it('keeps the open issue picker on release additions and reordering and drops removed rows immediately', async () => {
  const data = makeBootstrap({ favorites: [], issues: [], releasePipelines: [pipeline], releases: [release] })
  const rows = [1, 2, 3].map(number => makeIssue({ id: 'i' + number, identifier: 'TST-' + number, title: 'Row ' + number, number }))
  const view = (issueIds: string[], next = data, id = release.id) => <MemoryRouter><I18nProvider>
    <ReleaseDetailPage data={next} pipeline={pipeline} release={{ ...release, id, issueIds }} tab="issues" onNavigate={vi.fn()} onOpenSidebar={vi.fn()} onReload={vi.fn(async () => {})}/>
  </I18nProvider></MemoryRouter>
  const reply = (items: typeof rows) => ({ items, hasMore: false, total: items.length })
  const read = vi.mocked(listIssueRecords).mockClear().mockResolvedValueOnce(reply(rows.slice(0, 2)))
  const { rerender } = render(view(['i1', 'i2']))
  await screen.findByText('Row 1')
  fireEvent.click(screen.getAllByLabelText(/Change labels/)[0])
  const input = await screen.findByRole('textbox')
  fireEvent.change(input, { target: { value: 'bug' } })
  expect(input).toHaveFocus()
  rerender(view(['i2', 'i1']))
  expect.soft(input).toHaveFocus()
  expect.soft(read).toHaveBeenCalledOnce()
  let finish!: (result: ReturnType<typeof reply>) => void
  read.mockReturnValueOnce(new Promise(resolve => { finish = resolve }))
  rerender(view(['i1', 'i2', 'i3']))
  expect(input).toHaveFocus()
  expect(input).toHaveValue('bug')
  finish(reply(rows))
  await screen.findByText('Row 3')
  expect(input).toHaveFocus()
  fireEvent.keyDown(input, { key: 'Escape' })
  read.mockResolvedValueOnce(reply([{ ...rows[0], title: 'New title' }, rows[2]]))
  rerender(view(['i1', 'i3']))
  expect(screen.queryByText('Row 2')).toBeNull()
  expect(screen.getByText('Row 1')).toBeVisible()
  await screen.findByText('New title')
  read.mockResolvedValueOnce(reply([rows[0]]))
  rerender(view(['i1'], data, 'another'))
  expect(screen.queryByText('New title')).toBeNull()
  await screen.findByText('Row 1')
  const changed = { ...data, sync: { ...data.sync, authzEpoch: 'next' } } as BootstrapData
  read.mockResolvedValueOnce(reply([rows[0]]))
  rerender(view(['i1'], changed, 'another'))
  expect(screen.queryByText('Row 1')).toBeNull()
  await screen.findByText('Row 1')
  read.mockRejectedValueOnce(new ApiError('Forbidden', 403))
  rerender(view(['i1', 'i2'], changed, 'another'))
  expect(screen.getByText('Row 1')).toBeVisible()
  expect(await screen.findByRole('alert')).toHaveTextContent('Forbidden')
  expect(screen.queryByText('Row 1')).toBeNull()
  expect(read).toHaveBeenCalledTimes(6)
})

it.each(['before', 'after', 'stale recheck', 'access reset'])('reconciles a release team move with the page (%s)', async order => {
  const first = makeIssue({ id: 'a', title: 'Earlier team', version: 1 })
  const second = makeIssue({ id: 'b', identifier: 'TST-2', title: 'Earlier scope', version: 1 })
  const moved = { ...first, team: { ...first.team, id: 'other', key: 'NEW' }, title: 'New team', version: 2 }
  const data = makeBootstrap({ favorites: [], issues: [], releasePipelines: [pipeline], releases: [release] })
  const view = (issues: typeof data.issues, authzEpoch = '1') => <MemoryRouter><I18nProvider>
    <ReleaseDetailPage data={{ ...data, issues, sync: { ...data.sync, authzEpoch } } as BootstrapData} pipeline={pipeline}
      release={{ ...release, issueIds: ['a', 'b'] }} tab="issues" onNavigate={vi.fn()} onOpenSidebar={vi.fn()} onReload={vi.fn(async () => {})}/>
  </I18nProvider></MemoryRouter>
  const reply = (items: typeof data.issues) => ({ items, hasMore: false, total: items.length })
  let initial!: (page: ReturnType<typeof reply>) => void, check!: typeof initial
  const read = vi.mocked(listIssueRecords).mockReset().mockReturnValueOnce(new Promise(resolve => { initial = resolve }))
    .mockReturnValueOnce(new Promise(resolve => { check = resolve }))
    .mockImplementation(() => new Promise(() => {}))
  const { rerender } = render(view([]))
  const reset = order === 'access reset'
  if (order === 'after' || reset) {
    await act(async () => initial(reply([first, second])))
    expect(screen.getByText(first.title)).toBeVisible()
    rerender(view([moved], reset ? '2' : '1'))
  } else {
    rerender(view([moved]))
    await act(async () => initial(reply([first, second])))
  }
  expect(screen.queryByText(first.title)).toBeNull()
  if (reset) expect(screen.queryByText(second.title)).toBeNull()
  expect(read).toHaveBeenCalledTimes(2)
  await act(async () => check(reply([order === 'stale recheck' ? first : moved])))
  rerender(view([], reset ? '2' : '1'))
  expect(screen.queryByText(first.title)).toBeNull()
  if (order !== 'stale recheck') expect(screen.getByText(moved.title)).toBeVisible()
  expect(read).toHaveBeenCalledTimes(2)
})

it.each(['removed', 'reset', 'force', 'moved', 'archived', 'failed'])('rechecks release rows on %s and ignores an older walk', async reason => {
  const first = makeIssue({ id: 'a', title: 'First issue', version: 1 })
  const second = makeIssue({ id: 'b', title: 'Second issue', identifier: 'TST-2', version: 1 })
  const data = makeBootstrap({ favorites: [], issues: [], releasePipelines: [pipeline], releases: [release] })
  const view = (ids: string[], issues: typeof data.issues = []) => <MemoryRouter><I18nProvider>
    <ReleaseDetailPage data={{ ...data, issues }} pipeline={pipeline} release={{ ...release, issueIds: ids }} tab="issues"
      onNavigate={vi.fn()} onOpenSidebar={vi.fn()} onReload={vi.fn(async () => {})}/>
  </I18nProvider></MemoryRouter>
  const reply = (items: typeof data.issues) => ({ items, hasMore: false, total: items.length })
  const read = vi.mocked(listIssueRecords).mockReset().mockResolvedValueOnce(reply([first, second]))
  const { rerender } = render(view(['a', 'b']))
  await screen.findByText(first.title)
  let finish!: (value: ReturnType<typeof reply>) => void
  read.mockReturnValueOnce(new Promise(resolve => { finish = resolve }))
  const ids = ['a', 'b', 'c']
  rerender(view(ids))
  expect(screen.getByText(first.title)).toBeVisible()
  const old = read.mock.calls[1][1]!
  const updated = { ...second, title: 'Confirmed issue' }
  if (reason === 'failed') read.mockRejectedValueOnce(new ApiError('Unavailable', 500))
  read.mockResolvedValueOnce(reply([updated]))
  if (reason === 'failed') {
    rerender(view([...ids, 'd']))
    await act(async () => {})
    expect(screen.queryByText(first.title)).toBeNull()
    fireEvent.click(screen.getByRole('button', { name: 'Try again' }))
  } else if (reason === 'moved' || reason === 'archived') {
    const change = reason === 'moved' ? { team: { ...first.team, id: 'another' } } : { archivedAt: '2026-12-01T00:00:00Z' }
    rerender(view(ids, [{ ...first, ...change, version: 2 }]))
  } else if (reason === 'reset') {
    act(() => clearSessionCaches(data.viewer.id, data.workspace.urlKey))
  } else {
    act(() => { window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: {
      workspaceKey: data.workspace.urlKey, removedIssueIds: ['a'], force: reason === 'force',
    } })) })
  }
  expect(screen.queryByText(first.title)).toBeNull()
  if (reason === 'reset' || reason === 'force') expect(screen.queryByText(second.title)).toBeNull()
  if (reason === 'removed') expect(screen.getByText(second.title)).toBeVisible()
  expect(old.aborted).toBe(true)
  await screen.findByText(updated.title)
  await act(async () => finish(reply([first, second])))
  expect(screen.queryByText(first.title)).toBeNull()
  expect(screen.getByText(updated.title)).toBeVisible()
  expect(read).toHaveBeenCalledTimes(reason === 'failed' ? 4 : 3)
})

it('removes a confirmed release label without another issue page', async () => {
  const alpha = { ...label, id: 'alpha', name: 'Alpha', groupId: undefined }
  const beta = { ...alpha, id: 'beta', name: 'Beta' }
  const issue = makeIssue({ version: 1, labels: [beta] })
  const saved = { ...issue, version: 2, labels: [alpha, beta] }
  const current = { ...release, issueIds: [issue.id] }
  const data = makeBootstrap({ favorites: [], labels: [alpha, beta], releasePipelines: [pipeline], releases: [current] })
  vi.mocked(listIssueRecords).mockClear().mockResolvedValueOnce({ items: [issue], hasMore: false, total: 1 })
  const store = createIssueChoices()
  const write = vi.fn().mockResolvedValue([saved])
  const view = (issues: typeof data.issues) => <MemoryRouter><I18nProvider><IssueChoices.Provider value={{ store, directory: data, write }}>
    <ReleaseDetailPage data={{ ...data, issues }} pipeline={pipeline} release={current} tab="issues" onNavigate={vi.fn()} onOpenSidebar={vi.fn()} onReload={vi.fn(async () => {})}/>
  </IssueChoices.Provider></I18nProvider></MemoryRouter>
  const { rerender } = render(view([]))
  fireEvent.click(await screen.findByLabelText(/Change labels.*Beta/))
  const toggle = async () => fireEvent.click(await screen.findByRole('option', { name: /Alpha/ }))
  await toggle()
  rerender(view([saved]))
  await toggle()
  expect(write.mock.calls).toEqual([[[issue.id], { addedLabelIds: ['alpha'] }], [[issue.id], { removedLabelIds: ['alpha'] }]])
  expect(listIssueRecords).toHaveBeenCalledOnce()
})

describe('release notes painted from cached data', () => {
  it('shows the note the server confirms until the viewer edits it', () => {
    const cached = makeBootstrap({ favorites: [], releasePipelines: [pipeline], releases: [release], releaseNotes: [{ id: 'note-1', releaseId: 'release-1', title: 'Cached title', body: 'Cached body' }] } as unknown as Partial<BootstrapData>)
    const view = render(page(cached))
    expect(screen.getByLabelText('Release notes title')).toHaveValue('Cached title')
    view.rerender(page({ ...cached, releaseNotes: [{ id: 'note-1', releaseId: 'release-1', title: 'Fresh title', body: 'Fresh body' }] } as unknown as BootstrapData))
    expect(screen.getByLabelText('Release notes title')).toHaveValue('Fresh title')
    expect(screen.getByLabelText('Release notes')).toHaveTextContent('Fresh body')
  })
})

it('shares a release note save in flight on leave', async () => {
  vi.useFakeTimers()
  const send = vi.spyOn(globalThis, 'fetch').mockImplementation(async () => Response.json({}))
  try {
    const view = render(page(makeBootstrap({ viewerRole: 'admin', favorites: [], releasePipelines: [pipeline], releases: [release], releaseNotes: [{ id: 'note-1', releaseId: release.id, title: 'Title', body: 'Body' }] } as unknown as Partial<BootstrapData>)))
    fireEvent.change(screen.getByLabelText('Release notes title'), { target: { value: 'New' } })
    send.mockClear()
    vi.advanceTimersByTime(800)
    expect(send).toHaveBeenCalledOnce()
    view.unmount()
    await vi.advanceTimersByTimeAsync(0)
    expect(send).toHaveBeenCalledTimes(2)
  } finally { send.mockRestore(); vi.useRealTimers() }
})

it.each([1, 2])('retries release notes on leave after request %i fails', async failed => {
  vi.useFakeTimers()
  const send = vi.spyOn(globalThis, 'fetch').mockImplementation(async () => Response.json({}))
  try {
    const view = render(page(makeBootstrap({ viewerRole: 'admin', favorites: [], releasePipelines: [pipeline], releases: [release], releaseNotes: [{ id: 'note-1', releaseId: release.id, title: 'Title', body: 'Body' }] } as unknown as Partial<BootstrapData>)))
    fireEvent.change(screen.getByLabelText('Release notes title'), { target: { value: 'New' } })
    send.mockClear()
    if (failed === 2) send.mockResolvedValueOnce(Response.json({}))
    send.mockResolvedValueOnce(Response.json({}, { status: 400 }))
    await act(() => vi.advanceTimersByTimeAsync(800))
    expect(send).toHaveBeenCalledTimes(failed)
    view.unmount()
    await vi.advanceTimersByTimeAsync(0)
    expect(send).toHaveBeenCalledTimes(3)
    expect(send.mock.calls[failed][1]?.body).toBe(send.mock.calls[failed - 1][1]?.body)
    expect(send.mock.calls.map(([url]) => url)).toEqual([0, failed - 1, 1].map(step => '/api/releases/release-1' + (step ? '' : '/notes/note-1')))
  } finally { send.mockRestore(); vi.useRealTimers() }
})

it.each(['timer', 'follow-up'])('stops the release note %s on session end', async phase => {
  vi.useFakeTimers()
  const send = vi.spyOn(globalThis, 'fetch').mockImplementation(async () => Response.json({}))
  try {
    const view = render(page(makeBootstrap({ viewerRole: 'admin', favorites: [], releasePipelines: [pipeline], releases: [release], releaseNotes: [{ id: 'note-1', releaseId: release.id, title: 'Title', body: 'Body' }] } as unknown as Partial<BootstrapData>)))
    fireEvent.change(screen.getByLabelText('Release notes title'), { target: { value: 'New' } })
    send.mockClear()
    if (phase === 'follow-up') vi.advanceTimersByTime(800)
    expect(send).toHaveBeenCalledTimes(phase === 'timer' ? 0 : 1)
    clearSessionCaches()
    view.unmount()
    await vi.advanceTimersByTimeAsync(1000)
    expect(send).toHaveBeenCalledTimes(phase === 'timer' ? 0 : 1)
  } finally { send.mockRestore(); vi.useRealTimers() }
})

it('flushes both release note writes once before sign-out', async () => {
  vi.useFakeTimers()
  const send = vi.spyOn(globalThis, 'fetch').mockImplementation(async () => Response.json({}))
  try {
    const view = render(page(makeBootstrap({ viewerRole: 'admin', favorites: [], releasePipelines: [pipeline], releases: [release], releaseNotes: [{ id: 'note-1', releaseId: release.id, title: 'Title', body: 'Body' }] } as unknown as Partial<BootstrapData>)))
    fireEvent.change(screen.getByLabelText('Release notes title'), { target: { value: 'New' } })
    send.mockClear()
    await act(async () => {
      expect(await flushBeforeSessionEnd()).toBe(true)
      expect(send).toHaveBeenCalledTimes(2)
      await vi.advanceTimersByTimeAsync(800)
    })
    view.unmount()
    expect(send).toHaveBeenCalledTimes(2)
  } finally { send.mockRestore(); vi.useRealTimers() }
})

it('reuses the first note key on leave after all create responses are lost', async () => {
  vi.useFakeTimers()
  const send = vi.spyOn(globalThis, 'fetch').mockImplementation(async () => Response.json({}))
  try {
    const view = render(page(makeBootstrap({ viewerRole: 'admin', favorites: [], releasePipelines: [pipeline], releases: [release], releaseNotes: [] })))
    const title = screen.getByLabelText('Release notes title')
    fireEvent.change(title, { target: { value: 'First' } })
    send.mockClear()
    for (let i = 0; i < 3; i++) send.mockRejectedValueOnce(new TypeError('offline'))
    await act(() => vi.advanceTimersByTimeAsync(1600))
    expect(send).toHaveBeenCalledTimes(3)
    fireEvent.change(title, { target: { value: 'Last' } })
    send.mockResolvedValueOnce(Response.json({ id: 'created', title: 'First', body: release.releaseNotes }))
    view.unmount()
    await vi.advanceTimersByTimeAsync(0)
    const keys = send.mock.calls.filter(([, init]) => init?.method === 'POST').map(([, init]) => new Headers(init?.headers).get('Idempotency-Key'))
    expect(keys[0]).toBeTruthy()
    expect(keys).toEqual(Array(4).fill(keys[0]))
    expect(send.mock.calls[4][0]).toBe('/api/releases/release-1/notes/created')
    expect(JSON.parse(String(send.mock.calls[4][1]?.body))).toMatchObject({ title: 'Last' })
  } finally { send.mockRestore(); vi.useRealTimers() }
})

it('creates one release note and sends the newest edit after both requests', async () => {
  vi.useFakeTimers()
  const send = vi.spyOn(globalThis, 'fetch').mockImplementation(async () => Response.json({}))
  try {
    const view = render(page(makeBootstrap({ viewerRole: 'admin', favorites: [], releasePipelines: [pipeline], releases: [release], releaseNotes: [] })))
    const title = screen.getByLabelText('Release notes title')
    fireEvent.change(title, { target: { value: 'First' } })
    send.mockClear()
    let finish!: () => void
    send.mockImplementationOnce(() => new Promise(resolve => { finish = () => resolve(Response.json({ id: 'created' })) }))
    await act(() => vi.advanceTimersByTimeAsync(800))
    expect(send).toHaveBeenCalledOnce()
    fireEvent.change(title, { target: { value: 'Middle' } })
    await act(() => vi.advanceTimersByTimeAsync(800))
    fireEvent.change(title, { target: { value: 'Last' } })
    view.unmount()
    expect(send).toHaveBeenCalledOnce()
    finish()
    await vi.advanceTimersByTimeAsync(0)
    expect(send.mock.calls.map(([url]) => url)).toEqual(['/api/releases/release-1/notes', '/api/releases/release-1', '/api/releases/release-1/notes/created', '/api/releases/release-1'])
    expect(JSON.parse(String(send.mock.calls[2][1]?.body))).toMatchObject({ title: 'Last' })
  } finally { send.mockRestore(); vi.useRealTimers() }
})

it('saves undo on leave after a lost update reply', async () => {
  vi.useFakeTimers()
  const send = vi.spyOn(globalThis, 'fetch').mockImplementation(async () => Response.json({}))
  try {
    const note = { id: 'note-1', releaseId: release.id, title: 'Title', body: 'Body' }
    const view = render(page(makeBootstrap({ viewerRole: 'admin', favorites: [], releasePipelines: [pipeline], releases: [release], releaseNotes: [note] } as unknown as Partial<BootstrapData>)))
    const title = screen.getByLabelText('Release notes title')
    let stored = note.title
    send.mockClear()
    send.mockImplementation(async (url, init) => {
      if (url === '/api/releases/release-1/notes/note-1') {
        stored = JSON.parse(String(init?.body)).title
        if (stored === 'First') throw new TypeError('offline')
      }
      return Response.json({})
    })
    fireEvent.change(title, { target: { value: 'First' } })
    await act(() => vi.advanceTimersByTimeAsync(800))
    expect(stored).toBe('First')
    fireEvent.change(title, { target: { value: note.title } })
    view.unmount()
    await vi.advanceTimersByTimeAsync(0)
    expect(stored).toBe(note.title)
    expect(send.mock.calls.map(([url]) => url)).toEqual(['/api/releases/release-1/notes/note-1', '/api/releases/release-1/notes/note-1', '/api/releases/release-1'])
  } finally { send.mockRestore(); vi.useRealTimers() }
})

it('saves undo after the note succeeded and publication failed', async () => {
  vi.useFakeTimers()
  const send = vi.spyOn(globalThis, 'fetch').mockImplementation(async () => Response.json({}))
  try {
    const view = render(page(makeBootstrap({ viewerRole: 'admin', favorites: [], releasePipelines: [pipeline], releases: [release], releaseNotes: [{ id: 'note-1', releaseId: release.id, title: 'Title', body: 'Body' }] } as unknown as Partial<BootstrapData>)))
    const title = screen.getByLabelText('Release notes title')
    fireEvent.change(title, { target: { value: 'First' } })
    send.mockClear()
    send.mockResolvedValueOnce(Response.json({})).mockResolvedValueOnce(Response.json({}, { status: 400 }))
    await act(() => vi.advanceTimersByTimeAsync(800))
    expect(send).toHaveBeenCalledTimes(2)
    fireEvent.change(title, { target: { value: 'Title' } })
    view.unmount()
    await vi.advanceTimersByTimeAsync(0)
    expect(send.mock.calls[2]?.[1]?.body).toBe(JSON.stringify({ body: 'Body', title: 'Title' }))
  } finally { send.mockRestore(); vi.useRealTimers() }
})

it('flushes the last release note edit queued behind a pending save', async () => {
  vi.useFakeTimers()
  const send = vi.spyOn(globalThis, 'fetch').mockImplementation(async () => Response.json({}))
  try {
    const view = render(page(makeBootstrap({ viewerRole: 'admin', favorites: [], releasePipelines: [pipeline], releases: [release], releaseNotes: [] })))
    const title = screen.getByLabelText('Release notes title')
    fireEvent.change(title, { target: { value: 'First' } })
    send.mockClear()
    let finish!: () => void
    send.mockImplementationOnce(() => new Promise(resolve => { finish = () => resolve(Response.json({ id: 'created' })) }))
    await act(() => vi.advanceTimersByTimeAsync(800))
    expect(send).toHaveBeenCalledOnce()
    fireEvent.change(title, { target: { value: 'Last' } })
    const flush = beginSessionFlush()
    try {
      finish()
      await act(() => vi.advanceTimersByTimeAsync(0))
      expect(send).toHaveBeenCalledTimes(4)
      expect(JSON.parse(String(send.mock.calls[2][1]?.body))).toMatchObject({ title: 'Last' })
      expect(await flush.saved).toBe(true)
    } finally { flush.release(); view.unmount() }
  } finally { send.mockRestore(); vi.useRealTimers() }
})
