import { act, fireEvent, render, waitFor } from '@testing-library/react'
import { afterEach, expect, it, vi } from 'vitest'
import { MemoryRouter } from 'react-router-dom'
import { VirtuosoMockContext } from 'react-virtuoso'
import { I18nProvider } from '@/i18n/i18n'
import { makeBootstrap, makeIssue, project } from '@/test/fixtures'
import { listIssueRecordGroups, listIssueRecords, listProjectRecords } from '@/lib/api'
import { clearSessionCaches } from '@/lib/session-cache-registry'
import { PagedIssueList } from '@/components/issue-explorer/paged-issue-list'
import { ProjectsPage } from '@/components/projects-page/projects-page'

vi.mock('@/lib/api', async original => ({
  ...await original<typeof import('@/lib/api')>(), listProjectRecords: vi.fn(), listIssueRecords: vi.fn(), listIssueRecordGroups: vi.fn(),
}))
vi.mock('@/components/projects-page/projects-page-surface', () => ({ ProjectsPageSurface: ({ children }: { children: React.ReactNode }) => children }))
vi.mock('@/components/projects-page/project-updates-preview', () => ({ ProjectUpdatesPreview: () => null }))

afterEach(() => { clearSessionCaches(); vi.unstubAllGlobals(); vi.restoreAllMocks() })

function fixture(projects: boolean) {
  vi.stubGlobal('ResizeObserver', class { observe() {} unobserve() {} disconnect() {} })
  const data = makeBootstrap({ projects: [], issues: [], issueCollectionPaged: true })
  const issues = Array.from({ length: 100 }, (_, i) => makeIssue({ id: 'i' + i, title: 'Issue ' + i }))
  const items = issues.map(({ id }) => ({ ...project, id, slugId: id, name: 'Project ' + id }))
  vi.mocked(listProjectRecords).mockResolvedValue({ items, total: 100, hasMore: false })
  vi.mocked(listIssueRecords).mockResolvedValue({ items: issues, total: 100, hasMore: false })
  vi.mocked(listIssueRecordGroups).mockResolvedValue({ groups: [{ value: 'all', count: 100 }] })
  const mount = (key: string) => render(<MemoryRouter initialEntries={[{ pathname: '/list', key }]}><I18nProvider>
    <VirtuosoMockContext.Provider value={{ viewportHeight: 220, itemHeight: 44 }}>
      {projects ? <ProjectsPage projects={[]} users={data.users} teams={data.teams} workspaceKey={data.workspace.urlKey} customerData={data}/>
        : <PagedIssueList data={data} query={{ groupBy: 'none' }} onOpenIssueRecord={vi.fn()}/>}
    </VirtuosoMockContext.Provider>
  </I18nProvider></MemoryRouter>)
  return { mount, data }
}

const selector = '[data-virtuoso-scroller]'
async function scroller() {
  await waitFor(() => expect(document.querySelector(selector + ' [data-index]')).toBeTruthy())
  return document.querySelector<HTMLElement>(selector)!
}

it.each(['issues', 'projects'])('keeps separate positions for two visits to %s', async list => {
  const { mount } = fixture(list === 'projects')
  for (const [key, top] of [['first', 887], ['second', 443]] as const) {
    const view = mount(key)
    const element = await scroller()
    expect(element.scrollTop).toBe(0)
    Object.defineProperties(element, { scrollHeight: { value: 4400 }, offsetHeight: { value: 220 } })
    fireEvent.scroll(element, { target: { scrollTop: top } })
    view.unmount()
  }
  for (const [key, top] of [['first', 887], ['second', 443]] as const) {
    const view = mount(key)
    expect((await scroller()).scrollTop).toBe(top)
    view.unmount()
  }
})

it('reuses only the current issue generation when returning after a reset', async () => {
  const { mount, data } = fixture(false)
  const first = mount('list')
  await scroller()
  act(() => clearSessionCaches(data.viewer.id, data.workspace.urlKey))
  await scroller()
  first.unmount()
  const back = mount('list')
  expect(document.querySelector(selector)).toBeTruthy()
  back.unmount()
  clearSessionCaches(data.viewer.id, data.workspace.urlKey)
  mount('list')
  expect(document.querySelector(selector)).toBeNull()
})

it('leaves a pending directory restore to the user once scrolling starts', async () => {
  const { mount } = fixture(true)
  const first = mount('entry')
  const el = await scroller()
  fireEvent.scroll(el, { target: { scrollTop: 887 } })
  first.unmount()
  mount('entry')
  fireEvent.wheel(window, { deltaY: 50 })
  const returned = await scroller()
  expect(returned.scrollTop).toBe(0)
  fireEvent.scroll(returned, { target: { scrollTop: 173 } })
  await act(async () => {})
  expect(returned.scrollTop).toBe(173)
})

it('never borrows another query’s first page on the same entry', async () => {
  const { mount, data } = fixture(false)
  const first = mount('entry')
  await scroller()
  first.unmount()
  render(<MemoryRouter initialEntries={[{ pathname: '/list', key: 'entry' }]}><I18nProvider>
    <PagedIssueList data={data} query={{ groupBy: 'none', projectId: project.id }} onOpenIssueRecord={vi.fn()}/>
  </I18nProvider></MemoryRouter>)
  expect(document.querySelector(selector)).toBeNull()
  await act(async () => {})
})
