import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { VirtuosoMockContext } from 'react-virtuoso'
import userEvent from '@testing-library/user-event'
import { afterEach, beforeEach, expect, it, vi } from 'vitest'

import { I18nProvider } from '@/i18n/i18n'
import { makeBootstrap, viewer } from '@/test/fixtures'
import type { BootstrapData, FlowDocument, TrashEntry } from '@/types/flow'

const api = vi.hoisted(() => ({ restoreTrashEntry: vi.fn() }))
const confirm = vi.hoisted(() => vi.fn())
vi.mock('@/lib/api', async importOriginal => ({ ...(await importOriginal<typeof import('@/lib/api')>()), ...api }))
vi.mock('@/components/ui/action-dialog-service', () => ({ confirmAction: confirm }))

import { TeamArchivePage } from './team-archive-page'

const NOW = Date.parse('2026-10-09T12:00:00Z')
const minutesAgo = (minutes: number) => new Date(NOW - minutes * 60_000).toISOString()

function documentPayload(overrides: Partial<FlowDocument>): FlowDocument {
  return { id: 'doc', slugId: 'doc', title: 'Roadmap', icon: '', color: '', content: '', creator: viewer, teamIds: ['team-1'], projectIds: [], subscriberIds: [], favorite: false, revisions: [], createdAt: '', updatedAt: '', ...overrides } as FlowDocument
}

function entry(id: string, document: FlowDocument, deletedAt: string, teamIds: string[] = ['team-1']): TrashEntry {
  return { id, resourceType: 'document', resourceId: document.id, title: document.title, payload: document, teamIds, deletedBy: viewer, deletedAt, expiresAt: '2026-11-08T00:00:00Z' }
}

function renderArchive(trash: TrashEntry[], overrides: Partial<BootstrapData> = {}, onReload = vi.fn().mockResolvedValue(undefined), tab: 'recently-deleted-documents' | 'recently-deleted-projects' = 'recently-deleted-documents') {
  const data = makeBootstrap({ trash, ...overrides })
  const view = render(<I18nProvider><TeamArchivePage data={data} team={data.teams[0]} tab={tab} onNavigate={vi.fn()} onOpenSidebar={vi.fn()} onReload={onReload}/></I18nProvider>)
  return { ...view, data, onReload }
}

beforeEach(() => {
  vi.useFakeTimers({ toFake: ['Date'], now: NOW })
  localStorage.clear()
  api.restoreTrashEntry.mockReset().mockResolvedValue(undefined)
  confirm.mockReset().mockResolvedValue(true)
})
afterEach(() => { vi.useRealTimers(); vi.unstubAllGlobals(); localStorage.clear() })

function issueTrash(count: number) {
  return Array.from({ length: count }, (_, i): TrashEntry => ({
    id: `trash-${i}`, resourceId: `issue-${i}`, resourceType: 'issue', teamIds: ['team-1'],
    title: `Issue ${i}`, deletedBy: viewer, deletedAt: minutesAgo(i), expiresAt: minutesAgo(-60),
  }))
}

function issueArchive(trash: TrashEntry[], onReload = vi.fn().mockResolvedValue(undefined)) {
  const data = makeBootstrap({ trash })
  return <I18nProvider><VirtuosoMockContext.Provider value={{ itemHeight: 45, viewportHeight: 450 }}>
    <TeamArchivePage data={data} team={data.teams[0]} tab="recently-deleted" onNavigate={vi.fn()} onOpenSidebar={vi.fn()} onReload={onReload}/>
  </VirtuosoMockContext.Provider></I18nProvider>
}

it('windows only lists over 80 entries and keeps the full count', () => {
  vi.stubGlobal('ResizeObserver', class { observe() {} unobserve() {} disconnect() {} })
  const { container, rerender } = render(issueArchive(issueTrash(80)))
  const size = () => container.querySelectorAll('[data-trash-id]').length
  expect(size()).toBe(80)
  rerender(issueArchive(issueTrash(81)))
  expect(size()).toBeLessThan(40)
  rerender(issueArchive(issueTrash(500)))
  expect(container.querySelector('.archive-count')).toHaveTextContent('500')
  expect(screen.getByText('Issue 0')).toBeVisible()
  expect(size()).toBeLessThan(40)
})

it('keeps a remote edit, focus and the first open menu on the same trash entry as rows move', async () => {
  vi.stubGlobal('ResizeObserver', class { observe() {} unobserve() {} disconnect() {} })
  const rows = issueTrash(100)
  const { container, rerender } = render(issueArchive(rows))
  const edited = { ...rows[2], title: 'Edited elsewhere', deletedBy: { ...viewer, displayName: 'New name' } }
  const onReload = vi.fn().mockResolvedValue(undefined)
  rerender(issueArchive(rows.with(2, edited), onReload))
  const row = screen.getByText(edited.title).closest<HTMLElement>('[data-trash-id]')!
  expect(within(row).getByText('New name')).toBeVisible()
  const button = within(row).getByRole('button')
  act(() => button.focus())
  const list = container.querySelector('.archive-list')!
  fireEvent.scroll(list, { target: { scrollTop: 1800 } })
  expect(button).toHaveFocus()
  fireEvent.contextMenu(row)
  await screen.findByRole('menuitem', { name: 'Restore' })
  rerender(issueArchive([...rows.slice(3, 75), edited, ...rows.slice(75)], onReload))
  expect(row).toBeInTheDocument()
  expect(list.scrollTop).toBe(1800)
  fireEvent.click(screen.getByRole('menuitem', { name: 'Restore' }))
  await waitFor(() => expect(api.restoreTrashEntry).toHaveBeenCalledWith(edited.id))
  await waitFor(() => expect(onReload).toHaveBeenCalledWith([edited.resourceId]))
})

it('lists deleted documents like the documents list: glyph, title, muted parent and a relative date', () => {
  const base = makeBootstrap()
  const project = base.projects[0]
  const { container } = renderArchive([
    entry('trash-1', documentPayload({ id: 'doc-1', title: 'Roadmap', icon: 'Rocket', color: '#5e6ad2' }), minutesAgo(31)),
    entry('trash-2', documentPayload({ id: 'doc-2', title: '  ', teamIds: [], projectIds: [project.id] }), minutesAgo(0.2)),
  ], {}, undefined)

  const rows = [...container.querySelectorAll<HTMLElement>('.archive-doc-row')]
  expect(rows).toHaveLength(2)
  expect(rows[0].querySelector('svg.archive-doc-glyph')).not.toBeNull()
  expect(rows[0].querySelector('strong')).toHaveTextContent('Roadmap')
  expect(rows[0].querySelector('.archive-doc-parent')).toHaveTextContent(base.teams[0].name)
  const time = rows[0].querySelector('time')!
  expect(time).toHaveTextContent('31min ago')
  expect(time.getAttribute('title')).toMatch(/2026/)
  expect(rows[1].querySelector('strong')).toHaveTextContent('Untitled')
  expect(rows[1].querySelector('.archive-doc-parent')).toHaveTextContent(project.name)
  expect(rows[1].querySelector('time')).toHaveTextContent('just now')
  // The tab counts both rows and does not fall back to the generic archive row layout.
  expect(container.querySelectorAll('.archive-row')).toHaveLength(0)
})

it('shows no parent label for a document without a resolvable parent and formats the date in Chinese', () => {
  localStorage.setItem('flow:locale', 'zh-CN')
  const { container } = renderArchive([entry('trash-1', documentPayload({ id: 'doc-1', title: '', teamIds: [] }), minutesAgo(31), ['team-1'])])
  const row = container.querySelector('.archive-doc-row')!
  expect(row.querySelector('.archive-doc-parent')).toBeNull()
  expect(row.querySelector('strong')).toHaveTextContent('无标题')
  expect(row.querySelector('time')).toHaveTextContent('31分钟前')
})

it("restores a deleted document from the reference app's menu (Copy ▸ / Restore document, no permanent delete)", async () => {
  const user = userEvent.setup()
  const { onReload } = renderArchive([entry('trash-1', documentPayload({ id: 'doc-1' }), minutesAgo(5))])
  await user.click(screen.getByRole('button', { name: 'Open actions' }))
  const menu = await screen.findByRole('menu')
  expect(within(menu).getAllByRole('menuitem').map(item => item.textContent?.replace(/[▶⌘⇧⌥].*$/, '').trim())).toEqual(['Copy', 'Restore document'])
  await user.click(within(menu).getByRole('menuitem', { name: 'Restore document' }))
  await waitFor(() => expect(api.restoreTrashEntry).toHaveBeenCalledWith('trash-1'))
  await waitFor(() => expect(onReload).toHaveBeenCalled())
})

it("offers the reference app's Copy items and Restore project for a deleted project", async () => {
  const user = userEvent.setup()
  const project = makeBootstrap().projects[0]
  const deleted: TrashEntry = { id: 'trash-p', resourceType: 'project', resourceId: project.id, title: project.name, payload: { project, updates: [] }, teamIds: ['team-1'], deletedBy: viewer, deletedAt: minutesAgo(5), expiresAt: '2026-11-08T00:00:00Z' }
  const { onReload } = renderArchive([deleted], {}, undefined, 'recently-deleted-projects')
  await user.click(screen.getByRole('button', { name: 'Open actions' }))
  const menu = await screen.findByRole('menu')
  expect(within(menu).queryByText('Delete permanently')).toBeNull()
  await user.hover(within(menu).getByRole('menuitem', { name: /Copy/ }))
  const submenu = await screen.findByRole('menu', { name: 'Copy' })
  expect(within(submenu).getAllByRole('menuitem').map(item => item.getAttribute('data-menu-item'))).toEqual(['Copy ID', 'Copy URL', 'Copy title', 'Copy title as link', 'Copy overview as Markdown'])
  await user.click(within(menu).getByRole('menuitem', { name: /Restore project/ }))
  await waitFor(() => expect(api.restoreTrashEntry).toHaveBeenCalledWith('trash-p'))
  await waitFor(() => expect(onReload).toHaveBeenCalled())
})

it('says when trash rows are deleted permanently, using the server retention', () => {
  const project = makeBootstrap().projects[0]
  const deleted: TrashEntry = { id: 'trash-p', resourceType: 'project', resourceId: project.id, title: project.name, payload: { project, updates: [] }, teamIds: ['team-1'], deletedBy: viewer, deletedAt: minutesAgo(5), expiresAt: '2026-10-16T12:00:00Z' }
  renderArchive([deleted], { trashRetentionDays: 7 }, undefined, 'recently-deleted-projects')
  expect(screen.getByText(/deleted permanently after 7 days/)).toBeTruthy()
})

it('falls back to 30 days when the server does not say', () => {
  const { container } = renderArchive([entry('trash-1', documentPayload({ id: 'doc-1' }), minutesAgo(5))])
  expect(container.querySelector('time.archive-doc-date')?.getAttribute('title')).toMatch(/deleted permanently after 30 days$/)
})

function action(index: number) {
  return within(screen.getByText(`Issue ${index}`).closest('[data-trash-id]')!).getByRole('button')
}

it('prints all Trash entries, then restores the window, position and focused action', () => {
  vi.stubGlobal('ResizeObserver', class { observe() {} unobserve() {} disconnect() {} })
  const { container } = render(issueArchive(issueTrash(100)))
  const list = container.querySelector('.archive-list')!
  act(() => action(2).focus())
  fireEvent.scroll(list, { target: { scrollTop: 1800 } })
  const ids = () => [...list.querySelectorAll<HTMLElement>('[data-trash-id]')].map(row => row.dataset.trashId)
  expect(ids().length).toBeLessThan(40)
  act(() => { window.dispatchEvent(new Event('beforeprint')) })
  const printed = ids()
  list.scrollTop = 0
  act(() => { window.dispatchEvent(new Event('afterprint')) })
  expect(printed).toEqual(issueTrash(100).map(row => row.id))
  expect(ids().length).toBeLessThan(40)
  expect(list.scrollTop).toBe(1800)
  expect(action(2)).toHaveFocus()
})

it.each([[100, 2, 3], [100, 99, 98], [3, 1, 2], [1, 0, undefined]] as const)(
  'returns focus in a list of %i Trash entries after removing index %i', async (count, index, next) => {
    vi.stubGlobal('ResizeObserver', class { observe() {} unobserve() {} disconnect() {} })
    const rows = issueTrash(count)
    const { rerender } = render(issueArchive(rows))
    act(() => action(index).focus())
    await act(async () => rerender(issueArchive(rows.filter((_, i) => i !== index))))
    expect(next === undefined ? screen.getByRole('link', { current: 'page' }) : action(next)).toHaveFocus()
  },
)

it('leaves focus on a different control when a Trash entry goes away', () => {
  const rows = issueTrash(3)
  const { rerender } = render(issueArchive(rows))
  act(() => action(1).focus())
  const link = screen.getByRole('link', { name: 'Projects' })
  act(() => link.focus())
  rerender(issueArchive(rows.slice(2)))
  expect(link).toHaveFocus()
})

it('moves to the next action after the focused entry moved outside the visible window', async () => {
  vi.stubGlobal('ResizeObserver', class { observe() {} unobserve() {} disconnect() {} })
  const rows = issueTrash(100)
  const { rerender } = render(issueArchive(rows))
  act(() => action(2).focus())
  const remaining = rows.filter((_, index) => index !== 2)
  rerender(issueArchive(remaining.toSpliced(60, 0, rows[2])))
  expect(action(2)).toHaveFocus()
  await act(async () => rerender(issueArchive(remaining)))
  expect(action(61)).toHaveFocus()
})

it('names the team archive on recently deleted pages in Chinese', ({ onTestFinished }) => {
  localStorage.setItem('flow:locale', 'zh-CN')
  onTestFinished(() => localStorage.removeItem('flow:locale'))
  renderArchive([])
  expect(screen.getByRole('main', { name: 'Test team 的归档' })).toBeVisible()
})
