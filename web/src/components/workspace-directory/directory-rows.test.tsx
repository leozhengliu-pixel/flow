import { Fragment, useState, type Key, type ReactNode } from 'react'
import { fireEvent, render, screen, within } from '@testing-library/react'
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import * as logos from '@/components/customer/customer-logo'
import * as glyphs from '@/components/views/view-icon-picker'
import { ViewsPage } from '@/components/views-page/views-page'
import type { SavedView } from '@/types/flow'
import { TooltipProvider } from '@/components/ui/tooltip'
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
  const page = (next = props) => <I18nProvider><TooltipProvider><CustomersDirectory {...next}/></TooltipProvider></I18nProvider>
  return { ...render(page()), page, props }
}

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
  const page = (next = props) => <I18nProvider><ViewsPage {...next} resource="issues" scope={{ kind: 'workspace' }}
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
