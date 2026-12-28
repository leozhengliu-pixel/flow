import { act, fireEvent, render, screen } from '@testing-library/react'
import { VirtuosoMockContext } from 'react-virtuoso'
import { afterEach, expect, it, vi } from 'vitest'
import { I18nProvider } from '@/i18n/i18n'
import { makeBootstrap, project, viewer } from '@/test/fixtures'
import { listProjectRecords } from '@/lib/api'
import { ApiError } from '@/lib/api-client'
import { ProjectsPage } from './projects-page'

vi.mock('@/lib/api', async original => ({ ...await original<typeof import('@/lib/api')>(), listProjectRecords: vi.fn() }))
vi.mock('./projects-page-surface', () => ({ ProjectsPageSurface: ({ children }: { children: React.ReactNode }) => children }))
vi.mock('./new-project-dialog', () => ({ NewProjectDialog: ({ dependencies }: { dependencies: { previewData: { member?: string } }[] }) => <span>{dependencies[0]?.previewData.member}</span> }))
vi.mock('./project-updates-preview', () => ({ ProjectUpdatesPreview: () => null }))
// Keep the real list and its endReached subscription, with inexpensive rows.
vi.mock('@/components/ui/virtual-column-list', async original => {
  const { VirtualColumnList } = await original<typeof import('@/components/ui/virtual-column-list')>()
  return { VirtualColumnList: (props: React.ComponentProps<typeof VirtualColumnList>) =>
    <VirtualColumnList {...props} itemContent={i => <div>Row {i}</div>}/> }
})

afterEach(() => { vi.useRealTimers(); vi.unstubAllGlobals(); vi.clearAllMocks() })

it.each(['503', 'abort'])('paces project list appends after %s', async failure => {
  vi.stubGlobal('ResizeObserver', class { observe() {} unobserve() {} disconnect() {} })
  vi.useFakeTimers()
  const data = makeBootstrap({ projects: [] })
  const items = Array.from({ length: 100 }, (_, index) => ({ ...project, id: String(index) }))
  let count = 0
  vi.mocked(listProjectRecords).mockResolvedValueOnce({ items, hasMore: true, nextCursor: 'next', total: 200 })
    .mockImplementation(async () => {
      count++
      await new Promise(resolve => setTimeout(resolve, 100))
      if (failure === '503') throw Object.assign(new ApiError('Unavailable', 503), { retryAfterMs: 12_000 })
      throw new DOMException('Aborted', 'AbortError')
    })
  render(<I18nProvider><VirtuosoMockContext.Provider value={{ viewportHeight: 400, itemHeight: 36 }}>
    <ProjectsPage projects={data.projects} users={data.users} teams={data.teams} workspaceKey={data.workspace.urlKey} customerData={data}/>
  </VirtuosoMockContext.Provider></I18nProvider>)
  await act(async () => { await vi.advanceTimersByTimeAsync(100) })
  const scroller = screen.getByText('Row 0').closest('[data-virtuoso-scroller]')!
  Object.defineProperties(scroller, { scrollHeight: { value: 3600 }, offsetHeight: { value: 400 } })
  fireEvent.scroll(scroller, { target: { scrollTop: 3200 } })
  for (let i = 0; i < 300; i++) await act(async () => { await vi.advanceTimersByTimeAsync(100) })
  expect(count).toBe(failure === '503' ? 3 : 6)
  const before = count
  fireEvent.scroll(scroller)
  await act(async () => {})
  expect(count).toBe(before + 1)
})

function previews(users: typeof viewer[]) {
  vi.stubGlobal('ResizeObserver', class { observe() {} unobserve() {} disconnect() {} })
  const projects = [{ ...project, memberIds: ['gone', viewer.id] }]
  render(<I18nProvider><ProjectsPage workspaceKey={makeBootstrap().workspace.urlKey} projects={projects} users={users} teams={makeBootstrap().teams}/></I18nProvider>)
}
it('indexes project preview members once', () => {
  const users = [viewer], scans = vi.spyOn(users, 'find')
  previews(users)
  expect(scans).not.toHaveBeenCalled()
})
it('keeps the first renamed preview member', () => {
  previews([{ ...viewer, displayName: 'Renamed' }, viewer])
  expect(screen.getByText('Renamed')).toBeInTheDocument()
})

it.each(['list', 'board', 'timeline', 'blurred', 'moved', 'removed'] as const)('restores only the confirmed project control after a forced reload (%s)', async mode => {
  vi.stubGlobal('ResizeObserver', class { observe() {} unobserve() {} disconnect() {} })
  localStorage.clear()
  const data = makeBootstrap({ projects: [], issueCollectionPaged: true })
  const item = { ...project, name: 'First', startDate: '2026-12-01', targetDate: '2026-12-20' }
  const result = { items: [item], total: 1, hasMore: false }
  let finish!: () => void
  vi.mocked(listProjectRecords).mockReset().mockResolvedValueOnce(result).mockImplementationOnce(() =>
    new Promise(resolve => { finish = () => resolve({ ...result, items: [{ ...item, name: 'Returned', id: mode === 'removed' ? 'other' : item.id }] }) }))
  const layout = mode === 'board' || mode === 'timeline' ? mode : 'list'
  const label = (name: string) => layout === 'timeline' ? name + ' timeline bar' : name
  render(<I18nProvider><button>Elsewhere</button><ProjectsPage projects={data.projects} users={data.users} teams={data.teams}
    workspaceKey={data.workspace.urlKey} customerData={data} projectDisplayDefault={{ layout, properties: [] }}/></I18nProvider>)
  const original = await screen.findByLabelText(label('First'))
  act(() => original.focus())
  expect(original).toHaveFocus()
  act(() => { window.dispatchEvent(new CustomEvent('flow:project-directory', { detail: { workspaceKey: data.workspace.urlKey, force: true } })) })
  expect(original).not.toBeInTheDocument()
  if (mode === 'moved' || mode === 'blurred') {
    screen.getByText('Elsewhere').focus()
    expect(screen.getByText('Elsewhere')).toHaveFocus()
    if (mode === 'blurred') screen.getByText('Elsewhere').blur()
  }
  await act(async () => finish())
  const current = await screen.findByLabelText(label('Returned'))
  await act(async () => { await new Promise(requestAnimationFrame) })
  expect(mode === 'moved' ? screen.getByText('Elsewhere') : mode === 'removed' || mode === 'blurred' ? document.body : current).toHaveFocus()
})
