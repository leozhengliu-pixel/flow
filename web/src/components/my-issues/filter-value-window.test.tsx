import { act, fireEvent, render, screen, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { beforeEach, expect, it, vi } from 'vitest'
import { I18nProvider } from '@/i18n/i18n'
import { MyIssuesFilterMenu } from './my-issues-filter-menu'
import type { MyIssuesFilterKey, MyIssuesFilterOption } from './my-issues-surface'

class TestResizeObserver { observe() {} unobserve() {} disconnect() {} }
Object.defineProperty(globalThis, 'ResizeObserver', { configurable: true, value: TestResizeObserver })
beforeEach(() => localStorage.setItem('flow:locale', 'en-US'))

const choices = Array.from({ length: 240 }, (_, i) => ({ id: String(i), label: 'Choice ' + i, count: i }))
async function open(field: MyIssuesFilterKey, title: string, items: MyIssuesFilterOption[] = choices) {
  const toggle = vi.fn()
  const menu = (values: MyIssuesFilterOption[], onToggle = toggle) => <I18nProvider>
    <MyIssuesFilterMenu open trigger={<button>Filter</button>} onOpenChange={vi.fn()} onToggle={onToggle}
      filters={[{ id: 'one', field, fieldLabel: title, operator: 'is', value: '238', valueLabel: 'Choice 238' }]}
      options={key => key === field ? values : undefined}/>
  </I18nProvider>
  const { rerender } = render(menu(items))
  fireEvent.mouseMove(await screen.findByText(title))
  const list = await screen.findByRole('listbox', { name: title })
  return { list, toggle, update: (values: MyIssuesFilterOption[], next = toggle) => rerender(menu(values, next)) }
}

it.each([['assignee', 'Assignee'], ['labels', 'Labels'], ['project', 'Project']] as const)(
  'mounts a bounded set of %s choices on hover', async (field, title) => {
    const { list } = await open(field, title)
    expect(within(list).getByText('Choice 0')).toBeVisible()
    expect(list.querySelectorAll('[role=option]').length).toBeLessThan(40)
  },
)

it.each([3, 240])('toggles the focused label and picks again after reopening among %i choices', async count => {
  const user = userEvent.setup()
  const { list, toggle } = await open('labels', 'Labels', choices.slice(0, count))
  act(() => screen.getByRole('searchbox').focus())
  await user.tab()
  await user.tab()
  expect(within(list).getByText('Choice 1').closest('button')).toHaveFocus()
  await user.keyboard('{Enter}')
  expect(toggle).toHaveBeenCalledExactlyOnceWith('labels', choices[1])
  fireEvent.mouseMove(screen.getByText('Labels'))
  const search = await screen.findByRole('searchbox', { name: 'Filter Labels' })
  act(() => search.focus())
  await user.keyboard('{End}{Enter}')
  expect(toggle).toHaveBeenCalledTimes(2)
  expect(toggle).toHaveBeenLastCalledWith('labels', choices[count - 1])
})

it('opens the focused category and toggles only the focused child with Enter', async () => {
  const user = userEvent.setup()
  const category = { id: 'leads', label: 'Leads', children: choices }
  const { list, toggle } = await open('projectProperties', 'Project properties', [category])
  act(() => within(list).getByRole('option').focus())
  await user.keyboard('{Enter}')
  expect(toggle).not.toHaveBeenCalled()
  const search = await screen.findByRole('searchbox', { name: 'Filter Leads' })
  act(() => search.focus())
  await user.tab()
  await user.tab()
  expect(screen.getByText('Choice 1').closest('button')).toHaveFocus()
  await user.keyboard('{Enter}')
  expect(toggle).toHaveBeenCalledExactlyOnceWith('projectProperties', choices[1])
})

it('keeps a short list intact', async () => {
  const { list } = await open('project', 'Project', choices.slice(0, 79))
  expect(list.querySelectorAll('[role=option]')).toHaveLength(79)
})

it('navigates the entire list, keeping the active and checked option available', async () => {
  const { toggle } = await open('assignee', 'Assignee')
  const input = screen.getByRole('searchbox', { name: 'Filter Assignee' })
  for (const key of ['End', 'Home', 'ArrowUp', 'ArrowUp']) fireEvent.keyDown(input, { key })
  const current = document.getElementById(input.getAttribute('aria-activedescendant')!)
  expect(current).toHaveTextContent('Choice 238')
  expect(current).toHaveAttribute('aria-checked', 'true')
  expect(current).toHaveAttribute('aria-posinset', '239')
  expect(current).toHaveAttribute('aria-setsize', '240')
  fireEvent.keyDown(input, { key: 'Enter' })
  expect(toggle).toHaveBeenCalledExactlyOnceWith('assignee', choices[238])
})

it('uses a teammate’s latest name, avatar, count and action on the first pick', async () => {
  const { list, update, toggle } = await open('assignee', 'Assignee')
  const next = vi.fn()
  const changed = { ...choices[125], label: 'Renamed', avatarUrl: '/new.png', count: 987 }
  update(choices.map(item => item.id === changed.id ? changed : item), next)
  fireEvent.change(screen.getByRole('searchbox'), { target: { value: 'Renamed' } })
  const row = within(list).getByRole('option', { name: /Renamed/ })
  expect(row.querySelector('img')).toHaveAttribute('src', '/new.png')
  expect(row).toHaveTextContent('987 issues')
  fireEvent.click(row)
  expect(next).toHaveBeenCalledExactlyOnceWith('assignee', changed)
  expect(toggle).not.toHaveBeenCalled()
})

it('searches nested choices and uses a refreshed child on the first click', async () => {
  const category = { id: 'leads', label: 'Leads', children: choices }
  const { list, update, toggle } = await open('projectProperties', 'Project properties', [category])
  fireEvent.pointerMove(within(list).getByText('Leads'), { pointerType: 'mouse' })
  const nested = await screen.findByRole('listbox', { name: 'Leads' })
  expect(nested.querySelectorAll('[role=option]').length).toBeLessThan(40)
  const changed = { ...choices[138], label: 'New lead', count: 72 }
  update([{ ...category, children: choices.map(item => item.id === changed.id ? changed : item) }])
  fireEvent.change(screen.getByRole('searchbox', { name: 'Filter Leads' }), { target: { value: 'New lead' } })
  fireEvent.click(within(nested).getByText('New lead'))
  expect(toggle).toHaveBeenCalledExactlyOnceWith('projectProperties', changed)
})

it('keeps a renamed and recolored label current in a full window', async () => {
  const { list, update, toggle } = await open('labels', 'Labels', choices.slice(0, 80))
  expect(list.querySelectorAll('[role=option]').length).toBeLessThan(40)
  const changed = { ...choices[3], label: 'Changed label', color: '#123456', groupLabel: 'Area', count: 67 }
  update(choices.slice(0, 80).map(item => item.id === changed.id ? changed : item))
  const row = within(list).getByText('Changed label').closest('button')!
  expect(row).toHaveTextContent('Area')
  expect(row).toHaveTextContent('67 issues')
  expect(row.querySelector('i')).toHaveStyle({ backgroundColor: '#123456' })
  fireEvent.click(row)
  expect(toggle).toHaveBeenCalledExactlyOnceWith('labels', changed)
})

it('checks and chooses the active child without also choosing its parent', async () => {
  const category = { id: 'leads', label: 'Leads', children: choices }
  const { list, toggle } = await open('projectProperties', 'Project properties', [category])
  fireEvent.pointerMove(within(list).getByText('Leads'), { pointerType: 'mouse' })
  const input = await screen.findByRole('searchbox', { name: 'Filter Leads' })
  fireEvent.keyDown(input, { key: 'End' })
  fireEvent.keyDown(input, { key: 'ArrowUp' })
  const row = document.getElementById(input.getAttribute('aria-activedescendant')!)
  expect(row).toHaveAttribute('aria-checked', 'true')
  fireEvent.keyDown(input, { key: 'Enter' })
  expect(toggle).toHaveBeenCalledExactlyOnceWith('projectProperties', choices[238])
})

it('retains a scrolled filter viewport on growth and resets it for a new search', async () => {
  const { list, update } = await open('assignee', 'Assignee', choices.slice(0, 79))
  const search = screen.getByRole('searchbox')
  search.focus()
  fireEvent.scroll(list, { target: { scrollTop: 1500 } })
  for (const count of [80, 81, 79]) {
    update(choices.slice(0, count))
    expect(list.scrollTop).toBe(1500)
    expect(search).toHaveFocus()
  }
  fireEvent.change(search, { target: { value: 'Choice 3' } })
  expect(list.scrollTop).toBe(0)
})

it.each([79, 81])('holds the focused issue filter from %i across the window boundary', async count => {
  const { list, update } = await open('assignee', 'Assignee', choices.slice(0, count))
  fireEvent.scroll(list, { target: { scrollTop: 224 } })
  const row = within(list).getByText('Choice 9').closest('button')!
  act(() => row.focus())
  for (const length of [80, 160 - count, count]) {
    update(choices.slice(0, length))
    expect(list.scrollTop).toBe(224)
    expect(row).toHaveFocus()
    expect(row).toBe(within(list).getByText('Choice 9').closest('button'))
  }
})

it.each([79, 81])('holds the nested filter search from %i across the window boundary', async count => {
  const category = { id: 'leads', label: 'Leads', children: choices }
  const values = (length: number) => [category, ...choices.slice(1, length)]
  const { list, update } = await open('projectProperties', 'Project properties', values(count))
  fireEvent.scroll(list, { target: { scrollTop: 16 } })
  fireEvent.pointerMove(within(list).getByText('Leads'), { pointerType: 'mouse' })
  const input = await screen.findByRole('searchbox', { name: 'Filter Leads' })
  act(() => input.focus())
  fireEvent.change(input, { target: { value: 'Choice 177' } })
  update(values(160 - count))
  expect(input).toHaveFocus()
  expect(input).toHaveValue('Choice 177')
  expect(screen.getByText('Choice 177')).toBeVisible()
})

it('reveals issue filter choices only on keyboard input, never hover or a live reorder', async () => {
  const { list, update } = await open('assignee', 'Assignee')
  fireEvent.scroll(list, { target: { scrollTop: 224 } })
  fireEvent.mouseMove(within(list).getByText('Choice 9'))
  update(choices.slice(1))
  expect(list.scrollTop).toBe(224)
  fireEvent.keyDown(screen.getByRole('searchbox'), { key: 'Home' })
  expect(list.scrollTop).toBe(0)
})

it('scrolls and identifies the keyboard target after the assignee list shrinks below 80', async () => {
  const { list, update } = await open('assignee', 'Assignee', choices.slice(0, 80))
  const input = screen.getByRole('searchbox')
  act(() => input.focus())
  Object.defineProperty(list, 'clientHeight', { value: 393 })
  update(choices.slice(0, 79))
  for (const [key, index] of [['End', 78], ['ArrowUp', 77], ['Home', 0], ['ArrowDown', 1]] as const) {
    fireEvent.keyDown(input, { key })
    expect(list.scrollTop > 0).toBe(index > 10)
    expect(document.getElementById(input.getAttribute('aria-activedescendant')!)).toHaveTextContent('Choice ' + index)
  }
})

it.each([true, false])('keeps the filter draft across an empty update, nested %s', async nested => {
  const values = (count: number) => {
    const children = choices.slice(0, count)
    return nested ? [{ id: 'leads', label: 'Leads', children }] : children
  }
  const { list, update } = nested ? await open('projectProperties', 'Project properties', values(1))
    : await open('assignee', 'Assignee', values(1))
  if (nested) fireEvent.pointerMove(within(list).getByText('Leads'), { pointerType: 'mouse' })
  const input = nested ? await screen.findByRole('searchbox', { name: 'Filter Leads' }) : screen.getByRole('searchbox')
  act(() => input.focus())
  fireEvent.change(input, { target: { value: 'Choice' } })
  update(values(0))
  expect(input).toHaveFocus()
  update(values(1))
  expect(input).toHaveFocus()
  expect(input).toHaveValue('Choice')
  expect(screen.getByText('Choice 0')).toBeVisible()
})
