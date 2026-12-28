import { Fragment, useState, type Key, type ReactNode } from 'react'
import { fireEvent, render, screen, within } from '@testing-library/react'
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import * as logos from '@/components/customer/customer-logo'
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
