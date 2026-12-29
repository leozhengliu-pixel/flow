import { toast } from '@/lib/toast'
import { clearSessionCaches } from '@/lib/session-cache-registry'
import { act, fireEvent, render, screen } from '@testing-library/react'
import { MemoryRouter } from 'react-router-dom'
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { I18nProvider } from '@/i18n/i18n'
import { makeBootstrap } from '@/test/fixtures'
import type { BootstrapData } from '@/types/flow'
import { ReleaseDetailPage } from './release-detail-page'
import { ReleaseChangelog } from './release-changelog'

vi.mock('@/lib/route-pages', () => ({ AgentChatPanel: () => null }))
vi.mock('@/lib/api', async original => ({ ...await original<object>(), recordRecentResource: vi.fn() }))

const original = location.href
const data = makeBootstrap({
  favorites: [],
  releasePipelines: [{ id: 'p', slugId: 'app', name: 'App', type: 'scheduled', stages: ['Planned'], stageStatuses: {}, teamIds: [] }],
  releases: [{ id: 'r', pipelineId: 'p', slugId: 'one', name: 'One', stage: 'Planned', status: 'planned', releaseNotes: 'Notes', createdAt: '2025-01-01', issueIds: [], resources: [] }],
  releaseNotes: [{ id: 'n', releaseId: 'r', title: 'Title', body: 'Notes' }],
} as unknown as Partial<BootstrapData>)
const props = { data, pipeline: data.releasePipelines[0], onNavigate: vi.fn(), onReload: vi.fn(async () => {}) }
const writes: string[] = []

beforeEach(() => {
  history.replaceState(null, '', '/workspace/releases')
  writes.length = 0
  vi.spyOn(globalThis, 'fetch').mockImplementation(async (url, init) => {
    if (init?.method && init.method !== 'GET' && String(url).startsWith('/api/')) {
      writes.push(new Headers(init?.headers).get('X-Workspace-Key')!)
      history.replaceState(null, '', '/other/releases')
    }
    return Response.json({ id: 'n' })
  })
})
afterEach(() => {
  vi.restoreAllMocks()
  history.replaceState(null, '', original)
})

it('clears both release note fields in the original workspace', async () => {
  render(<MemoryRouter><I18nProvider><ReleaseChangelog {...props} onCreate={vi.fn()}/></I18nProvider></MemoryRouter>)
  fireEvent.pointerDown(screen.getByLabelText('Release notes options'), { button: 0, ctrlKey: false })
  const remove = await screen.findByText('Delete')
  await act(async () => { fireEvent.click(remove) })
  expect(writes).toEqual(['workspace', 'workspace'])
})

it('stops clearing release notes when the session ends between writes', async () => {
  render(<MemoryRouter><I18nProvider><ReleaseChangelog {...props} onCreate={vi.fn()}/></I18nProvider></MemoryRouter>)
  fireEvent.pointerDown(screen.getByLabelText('Release notes options'), { button: 0, ctrlKey: false })
  const remove = await screen.findByText('Delete')
  await act(async () => {
    fireEvent.click(remove)
    expect(writes).toEqual(['workspace'])
    clearSessionCaches()
  })
  expect(writes).toEqual(['workspace'])
})

it('links a new release document in the original workspace', async () => {
  render(<MemoryRouter><I18nProvider><ReleaseDetailPage {...props} release={data.releases[0]} tab="release-notes" onOpenSidebar={vi.fn()}/></I18nProvider></MemoryRouter>)
  fireEvent.pointerDown(screen.getByText('Add document or link…'), { button: 0, ctrlKey: false })
  const create = await screen.findByText('Create new document…')
  await act(async () => { fireEvent.click(create) })
  expect(writes).toEqual(['workspace', 'workspace'])
})

it('stops linking a new release document after sign-out', async () => {
  render(<MemoryRouter><I18nProvider><ReleaseDetailPage {...props} release={data.releases[0]} tab="release-notes" onOpenSidebar={vi.fn()}/></I18nProvider></MemoryRouter>)
  fireEvent.pointerDown(screen.getByText('Add document or link…'), { button: 0, ctrlKey: false })
  const create = await screen.findByText('Create new document…')
  await act(async () => {
    fireEvent.click(create)
    expect(writes).toEqual(['workspace'])
    clearSessionCaches()
  })
  expect(writes).toEqual(['workspace'])
})

it.each(['create', 'edit'])('publishes a release note %s in the original workspace', async action => {
  const source = action === 'create' ? { ...data, releaseNotes: [] } : data
  const view = render(<MemoryRouter><I18nProvider><ReleaseDetailPage {...props} data={source} release={data.releases[0]} tab="release-notes" onOpenSidebar={vi.fn()}/></I18nProvider></MemoryRouter>)
  fireEvent.change(screen.getByLabelText('Release notes title'), { target: { value: 'Changed' } })
  await act(async () => view.unmount())
  expect(writes).toEqual(['workspace', 'workspace'])
})

it('keeps the next page when the release link finishes after sign-out', async () => {
  const onNavigate = vi.fn(), onReload = vi.fn(async () => {})
  const page = render(<MemoryRouter><I18nProvider><ReleaseDetailPage {...props} onNavigate={onNavigate}
    onReload={onReload} release={data.releases[0]} tab="release-notes" onOpenSidebar={vi.fn()}/></I18nProvider></MemoryRouter>)
  fireEvent.pointerDown(screen.getByText('Add document or link…'), { button: 0, ctrlKey: false })
  const create = await screen.findByText('Create new document…')
  let finish!: () => void
  vi.mocked(fetch).mockImplementationOnce(async () => Response.json({ id: 'doc', slugId: 'notes', title: 'Notes' }))
    .mockImplementationOnce(() => new Promise<Response>(resolve => { finish = () => resolve(Response.json({})) }))
  await act(async () => { fireEvent.click(create) })
  expect(finish).toBeDefined()
  page.unmount()
  clearSessionCaches(data.viewer.id)
  await act(async () => finish())
  expect.soft(onReload).not.toHaveBeenCalled()
  expect(onNavigate).not.toHaveBeenCalled()
})

it('keeps a late release document error off the next page', async () => {
  const error = vi.spyOn(toast, 'error').mockReturnValue(0)
  render(<MemoryRouter><I18nProvider><ReleaseDetailPage {...props} release={data.releases[0]} tab="release-notes" onOpenSidebar={vi.fn()}/></I18nProvider></MemoryRouter>)
  fireEvent.pointerDown(screen.getByText('Add document or link…'), { button: 0, ctrlKey: false })
  const create = await screen.findByText('Create new document…')
  vi.mocked(fetch).mockResolvedValueOnce(Response.json({ error: 'Document refused' }, { status: 403 }))
  await act(async () => {
    fireEvent.click(create)
    expect(fetch).toHaveBeenCalledWith('/api/documents', expect.anything())
    clearSessionCaches()
  })
  expect(error).not.toHaveBeenCalled()
})
