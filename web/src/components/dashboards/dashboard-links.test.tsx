import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { expect, it, vi } from 'vitest'
import { I18nProvider } from '@/i18n/i18n'
import { dashboardsPath, parseAppRoute } from '@/lib/app-routes'
import { label, makeBootstrap, viewer } from '@/test/fixtures'
import { DashboardsPage } from './dashboards-page'

const save = vi.hoisted(() => vi.fn())
vi.mock('@/lib/api', async original => ({
  ...await original<typeof import('@/lib/api')>(),
  fetchDashboards: async () => ({ items: [{
    id: 'd1', name: 'Reports', ownerId: 'user-1', visibility: 'workspace', shareToken: 'shared',
    teamIds: [], widgets: [], subscriberIds: [], createdAt: '', updatedAt: new Date().toISOString(),
  }] }),
  updateDashboard: save,
  fetchDashboardResults: async () => ({ results: [] }),
}))

it('copies a dashboard address for the workspace that owns it', async () => {
  const user = userEvent.setup()
  const data = makeBootstrap({ favorites: [] })
  const workspace = data.workspace.urlKey
  const route = parseAppRoute(dashboardsPath(workspace, 'd1'))
  if (route.kind !== 'dashboards') throw new Error('Expected dashboard')
  render(<I18nProvider><DashboardsPage data={data} dashboardId={route.dashboardId} dashboardsHref={dashboardsPath(workspace)}
    onNavigate={vi.fn()} onExploreIssues={vi.fn()} onOpenResource={vi.fn()} onOpenSidebar={vi.fn()}
    onOpenCreate={vi.fn()} onOpenWidget={vi.fn()} resourceHref={vi.fn()}/></I18nProvider>)
  await user.click(await screen.findByRole('button', { name: 'Share' }))
  const link = new URL(await navigator.clipboard.readText())
  expect(link.pathname).toBe('/api/shared/dashboards/shared')
  expect(link.searchParams.get('workspace')).toBe(workspace)
})

class TestResizeObserver { observe() {} unobserve() {} disconnect() {} }
Object.defineProperty(globalThis, 'ResizeObserver', { configurable: true, value: TestResizeObserver })

async function openFilters(count = 240) {
  const data = makeBootstrap({
    favorites: [],
    users: Array.from({ length: 240 }, (_, i) => ({ ...viewer, id: 'u' + i, displayName: 'Member ' + i })),
    labels: Array.from({ length: 240 }, (_, i) => ({ ...label, groupId: undefined, id: 'l' + i, name: 'Label ' + i })),
  })
  const page = (users = data.users) => <I18nProvider><DashboardsPage data={{ ...data, users }} dashboardId="d1"
    dashboardsHref={dashboardsPath(data.workspace.urlKey)} onNavigate={vi.fn()} onExploreIssues={vi.fn()}
    onOpenResource={vi.fn()} onOpenSidebar={vi.fn()} onOpenCreate={vi.fn()} onOpenWidget={vi.fn()} resourceHref={vi.fn()}/></I18nProvider>
  const { rerender } = render(page(data.users.slice(0, count)))
  fireEvent.click(await screen.findByRole('button', { name: 'Filter' }))
  const group = (name: string) => screen.getByRole('group', { name })
  return { group, resize: (size: number) => rerender(page(data.users.slice(0, size))), rename: () => rerender(page(data.users.map((user, i) => i === 125 ? { ...user, displayName: 'Zelda' } : user))) }
}

it('mounts a bounded set of dashboard checkboxes for each long group', async () => {
  const { group } = await openFilters()
  for (const name of ['Assignees', 'Labels']) {
    const inputs = group(name).querySelectorAll('input')
    expect(inputs.length).toBeGreaterThan(0)
    expect(inputs.length).toBeLessThan(40)
  }
})

it('finds a renamed member on the first keypress and keeps distant checks across navigation', async () => {
  const { group, rename } = await openFilters()
  const members = within(group('Assignees'))
  const first = members.getByLabelText('Member 0')
  fireEvent.click(first)
  rename()
  fireEvent.keyDown(first, { key: 'z' })
  const renamed = await members.findByLabelText('Zelda')
  await waitFor(() => expect(renamed).toHaveFocus())
  expect(renamed).not.toHaveAttribute('aria-posinset')
  expect(renamed).not.toHaveAttribute('aria-setsize')
  const item = renamed.closest('[role=listitem]')
  expect(item).toHaveAttribute('aria-posinset', '126')
  expect(item).toHaveAttribute('aria-setsize', '240')
  expect(item?.parentElement).toBe(members.getByRole('list'))
  expect(renamed).toHaveAccessibleName('Zelda')
  fireEvent.click(renamed)
  fireEvent.keyDown(renamed, { key: 'End' })
  const last = members.getByLabelText('Member 239')
  expect(last).toHaveFocus()
  fireEvent.keyDown(last, { key: 'Home' })
  expect(members.getByLabelText('Member 0')).toBeChecked()
  fireEvent.keyDown(members.getByLabelText('Member 0'), { key: 'z' })
  expect(await members.findByLabelText('Zelda')).toBeChecked()
  const filters = { assigneeIds: ['u0', 'u125'] }
  save.mockResolvedValueOnce({ id: 'd1', name: 'Reports', filters, widgets: [], teamIds: [], subscriberIds: [] })
  fireEvent.click(screen.getByRole('button', { name: 'Save filters' }))
  await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull())
  expect(save).toHaveBeenCalledExactlyOnceWith('d1', { filters, hideFilters: false })
  fireEvent.click(screen.getByRole('button', { name: 'Filter' }))
  const reopened = within(group('Assignees'))
  const start = reopened.getByLabelText('Member 0')
  expect(start).toBeChecked()
  fireEvent.keyDown(start, { key: 'z' })
  expect(await reopened.findByLabelText('Zelda')).toBeChecked()
})

it('uses full label positions for arrows and leaves short statuses in their original markup', async () => {
  const { group } = await openFilters()
  expect(group('Statuses').querySelector('[aria-setsize]')).toBeNull()
  const labels = within(group('Labels'))
  fireEvent.keyDown(labels.getByLabelText('Label 0'), { key: 'ArrowUp' })
  const last = labels.getByLabelText('Label 239')
  expect(last).toHaveFocus()
  fireEvent.keyDown(last, { key: 'ArrowDown' })
  expect(labels.getByLabelText('Label 0')).toHaveFocus()
})

it.each([79, 81])('holds the focused dashboard checkbox from %i across the window boundary', async count => {
  const { group, resize } = await openFilters(count)
  const list = group('Assignees').querySelector('div')!
  fireEvent.scroll(list, { target: { scrollTop: 224 } })
  const box = within(list).getByLabelText('Member 9')
  act(() => box.focus())
  for (const length of [80, 160 - count, count]) {
    resize(length)
    expect(box).toHaveFocus()
    expect(list.scrollTop).toBe(224)
    expect(within(list).getByLabelText('Member 9')).toBe(box)
  }
  await userEvent.keyboard(' ')
  expect(box).toBeChecked()
})

it('navigates the retained dashboard window below 80 people', async () => {
  const { group, resize } = await openFilters(81)
  const member = (index: number) => within(group('Assignees')).getByLabelText('Member ' + index)
  act(() => member(0).focus())
  resize(79)
  expect(member(0)).toHaveFocus()
  for (const [key, index] of [['End', 78], ['ArrowUp', 77], ['Home', 0], ['ArrowDown', 1]] as const) {
    fireEvent.keyDown(document.activeElement!, { key })
    expect(member(index)).toHaveFocus()
  }
})
