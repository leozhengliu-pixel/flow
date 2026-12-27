import { act, fireEvent, render, screen } from '@testing-library/react'
import { VirtuosoMockContext } from 'react-virtuoso'
import { afterEach, expect, it, vi } from 'vitest'
import { I18nProvider } from '@/i18n/i18n'
import { makeBootstrap, project } from '@/test/fixtures'
import { listProjectRecords } from '@/lib/api'
import { ApiError } from '@/lib/api-client'
import { ProjectsPage } from './projects-page'

vi.mock('@/lib/api', async original => ({ ...await original<typeof import('@/lib/api')>(), listProjectRecords: vi.fn() }))
vi.mock('./projects-page-surface', () => ({ ProjectsPageSurface: ({ children }: { children: React.ReactNode }) => children }))
vi.mock('./new-project-dialog', () => ({ NewProjectDialog: () => null }))
vi.mock('./project-updates-preview', () => ({ ProjectUpdatesPreview: () => null }))
// Keep the real list and its endReached subscription, with inexpensive rows.
vi.mock('@/components/ui/virtual-column-list', async original => {
  const { VirtualColumnList } = await original<typeof import('@/components/ui/virtual-column-list')>()
  return { VirtualColumnList: (props: React.ComponentProps<typeof VirtualColumnList>) =>
    <VirtualColumnList {...props} itemContent={i => <div>Row {i}</div>}/> }
})

afterEach(() => { vi.useRealTimers(); vi.unstubAllGlobals(); vi.clearAllMocks() })

it.each(['503', 'empty', 'abort'])('paces project list appends after %s', async failure => {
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
      if (failure === 'abort') throw new DOMException('Aborted', 'AbortError')
      return { items: [], hasMore: true, nextCursor: String(count), total: 200 }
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
