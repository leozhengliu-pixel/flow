import { useState } from 'react'
import * as Menu from '@radix-ui/react-dropdown-menu'
import * as Select from '@radix-ui/react-select'
import { fireEvent, render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { expect, it, vi } from 'vitest'
import { DeferredMenu } from './deferred-menu'
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuSub, DropdownMenuSubContent, DropdownMenuSubTrigger, DropdownMenuTrigger } from './dropdown-menu'
import { SelectControl } from './select-control'

it('opens a closed dropdown on a standalone click and focuses the first enabled item once', async () => {
  const user = userEvent.setup()
  const change = vi.fn(), child = vi.fn(), click = vi.fn()
  render(<DropdownMenu onOpenChange={change}>
    <DropdownMenuTrigger asChild onClick={click}><button onClick={child}>Actions</button></DropdownMenuTrigger>
    <DropdownMenuContent><DropdownMenuItem disabled>Move</DropdownMenuItem><DropdownMenuItem>Edit</DropdownMenuItem></DropdownMenuContent>
  </DropdownMenu>)
  const button = screen.getByRole('button')
  fireEvent.click(button)
  expect(change).toHaveBeenCalledExactlyOnceWith(true)
  expect(screen.getByText('Edit')).toHaveFocus()
  expect(child).toHaveBeenCalledBefore(click)
  fireEvent.click(button)
  expect(click).toHaveBeenCalledTimes(2)
  expect(child).toHaveBeenCalledTimes(2)
  expect(change).toHaveBeenCalledOnce()
  await user.keyboard('{Escape}')
  await waitFor(() => expect(button).toHaveFocus())
})

it('reopens a select with a standalone click after mouse and Escape on the same trigger', async () => {
  const user = userEvent.setup()
  render(<SelectControl label="Order" value="b" options={[{ value: 'a', label: 'First' }, { value: 'b', label: 'Second' }]} onChange={vi.fn()}/>)
  const button = screen.getByRole('combobox')
  await user.click(button)
  expect(screen.getByRole('listbox')).toBeVisible()
  await user.keyboard('{Escape}')
  await waitFor(() => expect(button).toHaveFocus())
  fireEvent.click(button)
  expect(button).toHaveAttribute('aria-expanded', 'true')
  await waitFor(() => expect(screen.getByRole('option', { name: 'Second' })).toHaveFocus())
})

it('opens a deferred row menu on its first click while keeping the row link inactive', () => {
  const row = vi.fn(), click = vi.fn(), change = vi.fn()
  const trigger = <button onClick={event => { click(); event.preventDefault(); event.stopPropagation() }}>Owner</button>
  render(<a href="#row" onClick={row}><DeferredMenu trigger={trigger}>{slot =>
    <Menu.Root onOpenChange={change}><Menu.Trigger asChild>{slot}</Menu.Trigger>
      <Menu.Portal><Menu.Content><Menu.Item>Assign</Menu.Item></Menu.Content></Menu.Portal>
    </Menu.Root>}
  </DeferredMenu></a>)
  const button = screen.getByRole('button')
  expect(fireEvent.click(button)).toBe(false)
  expect(click).toHaveBeenCalledOnce()
  expect(row).not.toHaveBeenCalled()
  expect(change).toHaveBeenCalledExactlyOnceWith(true)
  expect(screen.getByText('Assign')).toHaveFocus()
})

it('opens a nested menu from the first standalone click and returns to its parent on ArrowLeft', async () => {
  const user = userEvent.setup()
  const change = vi.fn()
  render(<DropdownMenu onOpenChange={change}><DropdownMenuTrigger>Actions</DropdownMenuTrigger>
    <DropdownMenuContent><DropdownMenuSub>
      <DropdownMenuSubTrigger>Move</DropdownMenuSubTrigger>
      <DropdownMenuSubContent><DropdownMenuItem>Archive</DropdownMenuItem></DropdownMenuSubContent>
    </DropdownMenuSub></DropdownMenuContent>
  </DropdownMenu>)
  fireEvent.click(screen.getByRole('button'))
  const move = screen.getByRole('menuitem', { name: 'Move' })
  expect(move).toHaveFocus()
  await user.keyboard('{ArrowRight}')
  expect(screen.getByText('Archive')).toHaveFocus()
  await user.keyboard('{ArrowLeft}')
  expect(move).toHaveFocus()
  expect(change).toHaveBeenCalledExactlyOnceWith(true)
  await user.keyboard('{ArrowRight}{Escape}')
  await waitFor(() => expect(screen.getByRole('button')).toHaveFocus())
  expect(change.mock.calls).toEqual([[true], [false]])
})

it.each(['mouse', 'touch', 'pen', 'Enter', 'Space', 'ArrowDown'])('keeps a single dropdown opening for %s', async input => {
  const user = userEvent.setup()
  const change = vi.fn()
  render(<Menu.Root modal={false} onOpenChange={change}><Menu.Trigger>Actions</Menu.Trigger>
    <Menu.Content><Menu.Item>Edit</Menu.Item></Menu.Content></Menu.Root>)
  const button = screen.getByRole('button')
  if (input === 'mouse') await user.click(button)
  else if (input === 'touch') await user.pointer({ target: button, keys: '[TouchA]' })
  else if (input === 'pen') {
    fireEvent.pointerDown(button, { pointerType: 'pen', button: 0 })
    fireEvent.pointerUp(button, { pointerType: 'pen', button: 0 })
    fireEvent.click(button, { detail: 1 })
  } else {
    await user.tab()
    await user.keyboard(input === 'Space' ? ' ' : '{' + input + '}')
    expect(screen.getByText('Edit')).toHaveFocus()
  }
  expect(change).toHaveBeenCalledExactlyOnceWith(true)
  expect(button).toHaveAttribute('aria-expanded', 'true')
})

it('keeps disabled dropdowns and selects closed', () => {
  const change = vi.fn()
  render(<>
    <Menu.Root onOpenChange={change}><Menu.Trigger disabled>Actions</Menu.Trigger></Menu.Root>
    <Menu.Root onOpenChange={change}><Menu.Trigger asChild disabled><span>More</span></Menu.Trigger></Menu.Root>
    <Select.Root disabled onOpenChange={change}><Select.Trigger>Order</Select.Trigger></Select.Root>
  </>)
  for (const name of ['Actions', 'More', 'Order']) fireEvent.click(screen.getByText(name))
  expect(change).not.toHaveBeenCalled()
})

it('opens a direct select once on a first standalone click and preserves its own handler', () => {
  const change = vi.fn(), click = vi.fn()
  render(<Select.Root open={false} onOpenChange={change}><Select.Trigger onClick={click}>Order</Select.Trigger></Select.Root>)
  fireEvent.click(screen.getByRole('combobox'))
  expect(click).toHaveBeenCalledOnce()
  expect(change).toHaveBeenCalledExactlyOnceWith(true)
})

it('does not retry a mouse press when a controlled menu stays closed', async () => {
  const change = vi.fn(), click = vi.fn()
  render(<Menu.Root open={false} onOpenChange={change}><Menu.Trigger onClick={click}>Actions</Menu.Trigger></Menu.Root>)
  await userEvent.click(screen.getByRole('button'))
  expect(click).toHaveBeenCalledOnce()
  expect(change).toHaveBeenCalledExactlyOnceWith(true)
})

it('keeps the parent open when a nested select reopens after mouse use', async () => {
  const user = userEvent.setup()
  const change = vi.fn()
  render(<Menu.Root modal={false}><Menu.Trigger>Display</Menu.Trigger>
    <Menu.Content><Select.Root defaultValue="a" onOpenChange={change}>
      <Select.Trigger>Group</Select.Trigger>
      <Select.Portal><Select.Content position="popper"><Select.Viewport>
        <Select.Item value="a"><Select.ItemText>Team</Select.ItemText></Select.Item>
      </Select.Viewport></Select.Content></Select.Portal>
    </Select.Root></Menu.Content>
  </Menu.Root>)
  await user.click(screen.getByRole('button'))
  const button = screen.getByRole('combobox')
  await user.click(button)
  await user.keyboard('{Escape}')
  await waitFor(() => expect(button).toHaveFocus())
  fireEvent.click(button)
  expect(change.mock.calls).toEqual([[true], [false], [true]])
  await waitFor(() => expect(screen.getByRole('option')).toHaveFocus())
})

it('does not ask a controlled trigger to open again after its own click opens it', () => {
  const change = vi.fn()
  function Actions() {
    const [open, setOpen] = useState(false)
    return <Menu.Root open={open} onOpenChange={change}>
      <Menu.Trigger onPointerDown={event => event.preventDefault()} onClick={() => setOpen(value => !value)}>Actions</Menu.Trigger>
      <Menu.Content><Menu.Item>Edit</Menu.Item></Menu.Content>
    </Menu.Root>
  }
  render(<Actions/>)
  fireEvent.click(screen.getByRole('button'))
  expect(screen.getByRole('menu')).toBeVisible()
  expect(change).not.toHaveBeenCalled()
})

it('uses the menu state when a combobox child omits aria-expanded', () => {
  const change = vi.fn()
  render(<Menu.Root onOpenChange={change}>
    <Menu.Trigger asChild><button role="combobox" aria-expanded={undefined}>Ordering</button></Menu.Trigger>
    <Menu.Content><Menu.Item>Name</Menu.Item></Menu.Content>
  </Menu.Root>)
  const button = screen.getByRole('combobox')
  fireEvent.click(button)
  expect(screen.getByText('Name')).toHaveFocus()
  fireEvent.click(button)
  expect(change).toHaveBeenCalledExactlyOnceWith(true)
})

it.each(['touch', 'pen', 'mouse'])('preserves the select activation order for %s', pointerType => {
  const change = vi.fn(), click = vi.fn()
  render(<Select.Root onOpenChange={change}>
    <Select.Trigger onClick={click}>Order</Select.Trigger>
  </Select.Root>)
  const button = screen.getByRole('combobox')
  fireEvent.pointerDown(button, { pointerType, button: 0 })
  expect(change).toHaveBeenCalledTimes(pointerType === 'mouse' ? 1 : 0)
  fireEvent.pointerUp(button, { pointerType, button: 0 })
  fireEvent.click(button, { detail: 1 })
  expect(change).toHaveBeenCalledExactlyOnceWith(true)
  expect(click).toHaveBeenCalledOnce()
})
