import userEvent from '@testing-library/user-event'
import * as ContextMenu from '@radix-ui/react-context-menu'
import * as DropdownMenu from '@radix-ui/react-dropdown-menu'
import { Fragment, useState, type Key, type ReactNode } from 'react'
import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import * as rowMenu from '@/components/ui/row-context-menu'
import * as logos from '@/components/customer/customer-logo'
import * as tooltips from '@/components/ui/tooltip'
import * as glyphs from '@/components/views/view-icon-picker'
import { ViewsPage } from '@/components/views-page/views-page'
import viewStyles from '@/components/views-page/views-page.module.css'
import { loadStyleRules } from '@/test/localized-styles'
import type { SavedView } from '@/types/flow'
import { I18nProvider } from '@/i18n/i18n'
import { makeBootstrap, teammate, viewer } from '@/test/fixtures'
import { CustomersDirectory } from './customers-directory'

// Move the window without rendering the page again, as the virtualizer does on scroll.
vi.mock('react-virtuoso', () => ({
  Virtuoso({ data, computeItemKey, itemContent }: {
    data: unknown[]
    computeItemKey: (index: number, item: unknown) => Key
    itemContent: (index: number, item: unknown) => ReactNode
  }) {
    const [start, setStart] = useState(0)
    return <div data-testid="viewport" onScroll={() => setStart(start + 1)}>
      {data.slice(start, start + 4).map((item, i) =>
        <Fragment key={computeItemKey(start + i, item)}>{itemContent(start + i, item)}</Fragment>)}
    </div>
  },
}))

beforeEach(() => localStorage.clear())
afterEach(() => vi.restoreAllMocks())

const customers = Array.from({ length: 100 }, (_, i) => ({
  id: String(i), name: 'Client ' + (100 + i), ownerId: viewer.id, domains: [], status: 'active', createdAt: '2026-01-01', updatedAt: '',
}))

function customerPage() {
  const data = makeBootstrap({ customers, users: [viewer, teammate], subscriptions: [], favorites: [] })
  const props = { data, onCreate: vi.fn(), onDelete: vi.fn(), onOpen: vi.fn(), onUpdate: vi.fn() }
  const page = (next: Partial<typeof props> = {}) => <I18nProvider><tooltips.TooltipProvider><CustomersDirectory {...props} {...next}/></tooltips.TooltipProvider></I18nProvider>
  return { ...render(page()), page, props }
}

it.each(['click', 'mouse'])('includes eligible people on the first customer owner render from %s', async input => {
  const options = vi.spyOn(rowMenu, 'FlowMenuOptions')
  customerPage()
  vi.mocked(DropdownMenu.Root).mockClear()
  const button = screen.getAllByRole('button', { name: 'Owner: Viewer' })[0]
  if (input === 'mouse') await userEvent.click(button)
  else fireEvent.click(button)
  expect(vi.mocked(DropdownMenu.Root).mock.calls[0][0].open).toBe(false)
  expect(vi.mocked(DropdownMenu.Root).mock.calls.at(-1)?.[0].open).toBe(true)
  expect(options.mock.calls[0][0].options.map(option => option.id)).toEqual(expect.arrayContaining([viewer.id, teammate.id]))
  expect(screen.getByRole('menu')).toHaveTextContent(teammate.displayName)
})

it('draws only the incoming customer when the window advances', () => {
  const draws = vi.spyOn(logos, 'CustomerLogo')
  customerPage()
  expect(draws).toHaveBeenCalledTimes(4)
  draws.mockClear()
  fireEvent.scroll(screen.getByTestId('viewport'))
  expect(draws).toHaveBeenCalledTimes(1)
  expect(draws.mock.calls[0][0].customer?.id).toBe('4')
})

it('uses a remote customer edit and the latest action on the first right click', async () => {
  const { rerender, page, props } = customerPage()
  const edited = { ...customers[0], name: 'Client 100 updated', ownerId: teammate.id }
  const record = { id: '1', userId: viewer.id, resourceId: edited.id, resourceType: 'customer', position: 1, createdAt: '' }
  const data = { ...props.data, customers: [edited, ...customers.slice(1)], favorites: [record], subscriptions: [record] }
  const onDelete = vi.fn()
  rerender(page({ ...props, data, onDelete }))
  const row = screen.getByText(edited.name).closest('a')!
  expect(within(row).getByTitle(teammate.displayName)).toBeVisible()
  fireEvent.contextMenu(row)
  expect(await screen.findByRole('menuitem', { name: 'Unfavorite' })).toBeVisible()
  expect(screen.getByRole('menuitem', { name: 'Unsubscribe' })).toBeVisible()
  fireEvent.click(screen.getByRole('menuitem', { name: 'Delete' }))
  expect(onDelete).toHaveBeenCalledWith(edited)
})

const views: SavedView[] = Array.from({ length: 100 }, (_, i) => ({
  id: String(i), name: 'View ' + (100 + i), description: '', scope: 'workspace', view: 'all',
  ownerId: teammate.id, filters: [], display: {}, createdAt: '2026-01-01', updatedAt: '',
}))

function viewsPage() {
  const data = makeBootstrap({ users: [viewer, teammate], favorites: [], subscriptions: [] })
  const props = {
    data, views, onCreate: vi.fn(), onDelete: vi.fn(), onDuplicate: vi.fn(), onEdit: vi.fn(), onOpen: vi.fn(),
    onOpenDashboards: vi.fn(), onResourceChange: vi.fn(), onSetSubscriptionEvents: vi.fn(), onToggleFavorite: vi.fn(), onUpdate: vi.fn(),
  }
  const page = (next: Partial<typeof props> = {}) => <I18nProvider><ViewsPage {...props} {...next} resource="issues" scope={{ kind: 'workspace' }}
    dashboardsHref="/dashboards" resourceHref={resource => '/' + resource} viewHref={view => '/' + view.id}/></I18nProvider>
  return { ...render(page()), page, props }
}

it('draws only the incoming view when the window advances past the heading', () => {
  const draws = vi.spyOn(glyphs, 'ViewGlyph')
  viewsPage()
  expect(draws).toHaveBeenCalledTimes(3)
  draws.mockClear()
  fireEvent.scroll(screen.getByTestId('viewport'))
  expect(draws).toHaveBeenCalledTimes(1)
  expect(screen.getByText('View 103')).toBeVisible()
})

it('uses a renamed view and owner and the latest favorite action in the first menu', async () => {
  const { rerender, page, props } = viewsPage()
  const edited = { ...views[0], name: 'View 100 updated', color: '#123456' }
  const owner = { ...teammate, displayName: 'New name' }
  const favorite = { id: '1', userId: viewer.id, resourceId: edited.id, resourceType: 'view', position: 1, createdAt: '' }
  const data = { ...props.data, users: [viewer, owner], favorites: [favorite] }
  const onToggleFavorite = vi.fn()
  rerender(page({ ...props, data, views: [edited, ...views.slice(1)], onToggleFavorite }))
  const row = within(screen.getByText(edited.name).closest('a')!)
  expect(row.getByRole('button', { name: 'Owner: New name' })).toBeVisible()
  expect(row.getByLabelText('Favorite')).toBeInTheDocument()
  fireEvent.click(row.getByRole('button', { name: 'View actions' }))
  fireEvent.click(await screen.findByRole('menuitem', { name: /Unfavorite/ }))
  expect(onToggleFavorite).toHaveBeenCalledWith(edited)
})

vi.mock('@radix-ui/react-context-menu', async importOriginal => {
  const menu = await importOriginal<typeof ContextMenu>()
  return { ...menu, Root: vi.fn(menu.Root) }
})
vi.mock('@radix-ui/react-dropdown-menu', async importOriginal => {
  const menu = await importOriginal<typeof DropdownMenu>()
  return { ...menu, Root: vi.fn(menu.Root) }
})

it.each([['customers', customerPage], ['views', viewsPage]] as const)('mounts no closed menus for incoming %s', (_, setup) => {
  setup()
  const hints = vi.spyOn(tooltips, 'FlowTooltip')
  vi.mocked(ContextMenu.Root).mockClear()
  vi.mocked(DropdownMenu.Root).mockClear()
  fireEvent.scroll(screen.getByTestId('viewport'))
  expect(ContextMenu.Root).not.toHaveBeenCalled()
  expect(DropdownMenu.Root).not.toHaveBeenCalled()
  expect(hints).not.toHaveBeenCalled()
})

it.each([['customers', customerPage], ['views', viewsPage]] as const)('opens the current %s owner choices on the first Enter', async (kind, setup) => {
  const { rerender, props, page } = setup()
  const owner = { ...teammate, displayName: 'Renamed teammate' }
  const onUpdate = vi.fn()
  const data = { ...props.data, users: [viewer, owner] }
  rerender(page({ data, onUpdate }))
  const customer = kind === 'customers'
  const button = screen.getAllByRole('button', { name: customer ? 'Owner: Viewer' : 'Owner: Renamed teammate' })[0]
  fireEvent.keyDown(button, { key: 'Enter' })
  const menu = await screen.findByRole('menu')
  expect(menu).toHaveTextContent('Viewer')
  expect(menu).toHaveTextContent(owner.displayName)
  fireEvent.click(within(menu).getByText(customer ? owner.displayName : viewer.displayName))
  expect(onUpdate).toHaveBeenCalledWith(customer ? customers[0] : views[0].id, { ownerId: customer ? owner.id : viewer.id })
  expect(props.onOpen).not.toHaveBeenCalled()
})

it.each(['Enter', 'Space'])('opens Edit with %s after releasing a View actions press outside the row', async key => {
  const user = userEvent.setup()
  const { props } = viewsPage()
  const button = screen.getAllByRole('button', { name: 'View actions' })[0]
  await user.pointer([{ target: button, keys: '[MouseLeft>]' }, { target: document.body, keys: '[/MouseLeft]' }])
  expect(button).toHaveFocus()
  expect(screen.queryByRole('menu')).toBeNull()
  await user.keyboard(key === 'Space' ? ' ' : '{Enter}')
  expect(await screen.findByRole('menuitem', { name: 'Edit…' })).toHaveFocus()
  await user.keyboard('{Enter}')
  expect(props.onEdit).toHaveBeenCalledWith(views[0])
  expect(props.onOpen).not.toHaveBeenCalled()
})

it('keeps focus on the menu for a mouse click on View actions', async () => {
  viewsPage()
  await userEvent.click(screen.getAllByRole('button', { name: 'View actions' })[0])
  expect(await screen.findByRole('menu')).toHaveFocus()
})

it.each(['unmount', 'window blur'])('removes both row press listeners on %s', end => {
  const { unmount } = viewsPage()
  const row = screen.getAllByTestId('views-row')[0]
  const added = vi.spyOn(document, 'addEventListener')
  fireEvent.pointerDown(row, { pointerType: 'mouse', button: 0 })
  const signals = added.mock.calls.flatMap(([type, , options]) =>
    (type === 'pointerup' || type === 'pointercancel') && typeof options === 'object' && options.signal ? [options.signal] : [])
  expect(signals.map(signal => signal.aborted)).toEqual([false, false])
  if (end === 'unmount') unmount()
  else fireEvent.blur(window)
  expect(signals.map(signal => signal.aborted)).toEqual([true, true])
})

it('keeps View actions focusable through Escape without a pointer over the row', async () => {
  const user = userEvent.setup()
  viewsPage()
  const row = screen.getAllByTestId('views-row')[0]
  const button = within(row).getByRole('button', { name: 'View actions' })
  act(() => row.focus())
  await user.tab()
  await user.tab()
  expect(button).toHaveFocus()
  await user.keyboard('{Enter}')
  expect(await screen.findByRole('menuitem', { name: 'Edit…' })).toHaveFocus()
  loadStyleRules('components/views-page/views-page.module', '.more', viewStyles)
  expect(button).toHaveStyle({ display: 'grid', opacity: '0', pointerEvents: 'none' })
  await user.keyboard('{Escape}')
  await waitFor(() => expect(button).toHaveFocus())
})

it.each(['{Enter}', 'Space'])('focuses Edit after reverse Tab to View actions and %s', async key => {
  const user = userEvent.setup()
  viewsPage()
  const [row, next] = screen.getAllByTestId('views-row')
  const button = within(row).getByRole('button', { name: 'View actions' })
  await user.hover(row)
  act(() => next.focus())
  await user.tab({ shift: true })
  expect(button).toHaveFocus()
  await user.keyboard(key === 'Space' ? ' ' : key)
  expect(await screen.findByRole('menuitem', { name: 'Edit…' })).toHaveFocus()
  await user.keyboard('{Escape}')
  await waitFor(() => expect(button).toHaveFocus())
})

it('focuses Edit on the first Shift+F10 after clicking a customer', async () => {
  const user = userEvent.setup()
  customerPage()
  const row = screen.getByText(customers[0].name).closest('a')!
  await user.click(row)
  expect(row).toHaveFocus()
  fireEvent.keyDown(row, { key: 'F10', shiftKey: true })
  expect(await screen.findByRole('menuitem', { name: 'Edit…' })).toHaveFocus()
  await user.keyboard('{Escape}')
  await waitFor(() => expect(row).toHaveFocus())
})

it('binds the customer menu on keyboard focus after releasing the mouse outside', () => {
  customerPage()
  const row = screen.getByText(customers[0].name).closest('a')!
  vi.mocked(ContextMenu.Root).mockClear()
  fireEvent.pointerDown(row, { pointerType: 'mouse', button: 0 })
  fireEvent.pointerUp(document.body, { pointerType: 'mouse', button: 0 })
  expect(ContextMenu.Root).not.toHaveBeenCalled()
  fireEvent.keyDown(document.body, { key: 'Tab' })
  act(() => row.focus())
  expect(ContextMenu.Root).toHaveBeenCalled()
})

it('opens view actions with the keyboard without following the row link', async () => {
  const { props } = viewsPage()
  const button = screen.getAllByRole('button', { name: 'View actions' })[0]
  button.focus()
  await userEvent.keyboard('{Enter}')
  expect(props.onOpen).not.toHaveBeenCalled()
  fireEvent.click(await screen.findByRole('menuitem', { name: 'Edit…' }))
  expect(props.onEdit).toHaveBeenCalledWith(views[0])
})

it('opens customer actions with Shift+F10 and edits the focused customer', async () => {
  const { props } = customerPage()
  fireEvent.keyDown(screen.getByText(customers[0].name).closest('a')!, { key: 'F10', shiftKey: true })
  fireEvent.click(await screen.findByRole('menuitem', { name: 'Edit…' }))
  expect(await screen.findByPlaceholderText('Customer name')).toHaveValue(customers[0].name)
  expect(props.onOpen).not.toHaveBeenCalled()
})

it('picks the updated status on the first keyboard opening', async () => {
  const { rerender, page, props } = customerPage()
  const status = { id: 'new', name: 'Renamed status', color: '#123456', position: 0, createdAt: '', updatedAt: '' }
  rerender(page({ data: { ...props.data, customerStatuses: [status] } }))
  fireEvent.keyDown(screen.getAllByRole('button', { name: 'Change customer status' })[0], { key: 'Enter' })
  fireEvent.click(await screen.findByRole('menuitem', { name: /Renamed status/ }))
  expect(props.onUpdate).toHaveBeenCalledWith(customers[0], { status: status.id })
  expect(props.onOpen).not.toHaveBeenCalled()
})

it('reflects changed subscriptions in a previously opened view menu', async () => {
  const { rerender, page, props } = viewsPage()
  const user = userEvent.setup()
  const row = screen.getByText(views[0].name).closest('a')!
  fireEvent.contextMenu(row)
  await user.click(await screen.findByRole('menuitem', { name: 'Subscribe' }))
  const added = await screen.findByRole('menuitemcheckbox', { name: /is added/ })
  expect(added).toHaveAttribute('aria-checked', 'false')
  const subscription = { id: '1', userId: viewer.id, resourceId: views[0].id, resourceType: 'view', events: ['issue-added'], createdAt: '' }
  const onSetSubscriptionEvents = vi.fn()
  rerender(page({ data: { ...props.data, subscriptions: [subscription] }, onSetSubscriptionEvents }))
  expect(added).toHaveAttribute('aria-checked', 'true')
  // A simulated pointer crossing the submenu gap closes it without layout in jsdom.
  expect(added).toBeVisible()
  fireEvent.click(added)
  expect(onSetSubscriptionEvents).toHaveBeenCalledWith(views[0], [])
  expect(props.onOpen).not.toHaveBeenCalled()
})

it('shows the current customer name on the first hover', async () => {
  const { page, props, rerender } = customerPage()
  const edited = { ...customers[0], name: 'Client 100 renamed' }
  rerender(page({ data: { ...props.data, customers: [edited, ...customers.slice(1)] } }))
  await userEvent.hover(screen.getByText(edited.name))
  expect(await screen.findByRole('tooltip')).toHaveTextContent(edited.name)
})

const pickers = [
  ['customer status', customerPage, 'Change customer status'],
  ['customer owner', customerPage, 'Owner: Viewer'],
  ['view owner', viewsPage, 'Owner: ' + teammate.displayName],
] as const

it.each(pickers)('announces the closed %s menu before focus', (_, setup, name) => {
  setup()
  const button = screen.getAllByRole('button', { name })[0]
  expect(button).toHaveAttribute('aria-haspopup', 'menu')
  expect(button).toHaveAttribute('aria-expanded', 'false')
})

it.each(pickers)('opens %s from a click without a preceding pointer or key event', (_, setup, name) => {
  const { props } = setup()
  const button = screen.getAllByRole('button', { name })[0]
  fireEvent.click(button, { detail: 0 })
  expect(props.onOpen).not.toHaveBeenCalled()
  expect(button).toHaveAttribute('aria-expanded', 'true')
  expect(screen.getByRole('menu')).toBeVisible()
})

it.each(pickers)('opens %s on the first ArrowDown and returns focus on Escape', async (_, setup, name) => {
  const { props } = setup()
  const button = screen.getAllByRole('button', { name })[0]
  fireEvent.keyDown(button, { key: 'ArrowDown' })
  expect(screen.getByRole('menu')).toBeVisible()
  await userEvent.keyboard('{Escape}')
  await vi.waitFor(() => expect(button).toHaveFocus())
  expect(button).toHaveAttribute('aria-expanded', 'false')
  expect(props.onOpen).not.toHaveBeenCalled()
})

it.each([['customers', customerPage], ['views', viewsPage]] as const)('opens the first %s row menu with the Menu key and restores the link', async (kind, setup) => {
  const { props } = setup()
  const link = screen.getByText(kind === 'customers' ? customers[0].name : views[0].name).closest('a')!
  link.focus()
  // Supply the browser default only when the row does not synthesize the menu itself.
  if (fireEvent.keyDown(link, { key: 'ContextMenu' })) fireEvent.contextMenu(link)
  expect(screen.getByRole('menu')).toBeVisible()
  await userEvent.keyboard('{Escape}')
  await vi.waitFor(() => expect(link).toHaveFocus())
  expect(props.onOpen).not.toHaveBeenCalled()
})

it.each(pickers)('keeps %s open through the click following a pointer press', (_, setup, name) => {
  const { props } = setup()
  const button = screen.getAllByRole('button', { name })[0]
  fireEvent.pointerDown(button, { pointerType: 'mouse', button: 0 })
  const menu = screen.getByRole('menu')
  fireEvent.pointerUp(button, { pointerType: 'mouse', button: 0 })
  fireEvent.click(button, { detail: 1 })
  expect(props.onOpen).not.toHaveBeenCalled()
  expect(screen.getByRole('menu')).toBe(menu)
})

it.each(['Change customer status', 'Owner: Viewer'])('opens %s without binding the row context menu', async name => {
  customerPage()
  vi.mocked(ContextMenu.Root).mockClear()
  await userEvent.click(screen.getAllByRole('button', { name })[0])
  expect(screen.getByRole('menu')).toBeVisible()
  expect(ContextMenu.Root).not.toHaveBeenCalled()
})

it('focuses the first action when opening a customer menu from the keyboard', async () => {
  customerPage()
  const row = screen.getByText(customers[0].name).closest('a')!
  fireEvent.keyDown(document.body, { key: 'Tab' })
  row.focus()
  await userEvent.keyboard('{Shift>}{F10}{/Shift}')
  expect(await screen.findByRole('menuitem', { name: 'Edit…' })).toHaveFocus()
})
