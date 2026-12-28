import { I18nProvider } from '@/i18n/i18n'
import { useState } from 'react'
import { fireEvent, render, renderHook, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { describe, expect, it, vi } from 'vitest'
import { usePropertyCommand } from './use-property-command'

const options = [
  { id: 'one', label: 'First option', shortcut: '1' },
  { id: 'disabled', label: 'Disabled option', disabled: true },
  { id: 'two', label: 'Second option', keywords: 'beta', shortcut: '2' },
]

function CommandHarness({ onSelect, onOpenChange, highlightOnOpen = true }: { onSelect: (id: string) => void; onOpenChange: (open: boolean) => void; highlightOnOpen?: boolean }) {
  const [open, setOpen] = useState(true)
  const command = usePropertyCommand({ autoFocus: false, highlightOnOpen, open, options, selectedIds: ['one'], onOpenChange: next => { setOpen(next); onOpenChange(next) }, onSelect: option => onSelect(option.id) })
  return <div>
    <input aria-label="Search options" value={command.query} onChange={event => command.onQueryChange(event.target.value)} onKeyDown={command.onKeyDown}/>
    <output>{command.activeId}</output>
    {command.filteredOptions.map(option => <button disabled={option.disabled} key={option.id} onClick={() => command.choose(option)}>{option.label}</button>)}
    <span>{String(open)}</span>
  </div>
}

describe('property command keyboard behavior', () => {
  it('keeps property shortcuts inactive during composition', () => {
    const select = vi.fn()
    render(<I18nProvider><CommandHarness onSelect={select} onOpenChange={vi.fn()}/></I18nProvider>)
    const input = screen.getByRole('textbox')
    fireEvent.keyDown(input, { key: '2', keyCode: 229, isComposing: true })
    expect(select).not.toHaveBeenCalled()
    fireEvent.keyDown(input, { key: '2' })
    expect(select).toHaveBeenCalledExactlyOnceWith('two')
  })

  it('can wait for keyboard navigation before highlighting a row', async () => {
    const user = userEvent.setup()
    render(<CommandHarness highlightOnOpen={false} onSelect={vi.fn()} onOpenChange={vi.fn()}/>)
    expect(screen.getByRole('status')).toBeEmptyDOMElement()
    await user.click(screen.getByRole('textbox', { name: 'Search options' }))
    await user.keyboard('{ArrowDown}')
    expect(screen.getByRole('status')).toHaveTextContent('one')
  })

  it('keeps a fetched list unhighlighted when opening highlights are disabled', () => {
    const { result, rerender } = renderHook(({ rows }) => usePropertyCommand({ autoFocus: false, highlightOnOpen: false, open: true, options: rows, selectedIds: ['two'], onOpenChange: vi.fn(), onSelect: vi.fn() }), { initialProps: { rows: [] as typeof options } })
    rerender({ rows: options })
    expect(result.current.activeId).toBeUndefined()
  })

  it.each([true, false])('keeps the selected option highlighted when opening from %s', initiallyOpen => {
    const { result, rerender } = renderHook(({ open, rows }) => usePropertyCommand({ autoFocus: false, open, options: rows, selectedIds: ['two'], onOpenChange: vi.fn(), onSelect: vi.fn() }), { initialProps: { open: initiallyOpen, rows: options } })
    if (!initiallyOpen) rerender({ open: true, rows: options })
    expect(result.current.activeId).toBe('two')
  })

  it('highlights the selected option when a fetched list arrives after opening', () => {
    const { result, rerender } = renderHook(({ rows }) => usePropertyCommand({ autoFocus: false, open: true, options: rows, selectedIds: ['two'], onOpenChange: vi.fn(), onSelect: vi.fn() }), { initialProps: { rows: [] as typeof options } })
    rerender({ rows: options })
    expect(result.current.activeId).toBe('two')
  })

  it('filters, skips disabled options, selects, and closes with keyboard controls', async () => {
    const user = userEvent.setup()
    const onSelect = vi.fn()
    const onOpenChange = vi.fn()
    render(<CommandHarness onOpenChange={onOpenChange} onSelect={onSelect}/>)
    await waitFor(() => expect(screen.getByText('one')).toBeVisible())
    const search = screen.getByRole('textbox', { name: 'Search options' })
    await user.type(search, 'beta')
    expect(screen.queryByText('First option')).not.toBeInTheDocument()
    expect(screen.getByText('Second option')).toBeVisible()
    await user.keyboard('{Enter}')
    expect(onSelect).toHaveBeenCalledWith('two')
    expect(onOpenChange).toHaveBeenCalledWith(false)
  })

  it('wraps arrow navigation and supports numeric shortcuts and escape', async () => {
    const user = userEvent.setup()
    const onSelect = vi.fn()
    const onOpenChange = vi.fn()
    render(<CommandHarness onOpenChange={onOpenChange} onSelect={onSelect}/>)
    const search = screen.getByRole('textbox', { name: 'Search options' })
    search.focus()
    await user.keyboard('{ArrowUp}')
    expect(screen.getByText('two')).toBeVisible()
    await user.keyboard('1')
    expect(onSelect).toHaveBeenCalledWith('one')
    await user.keyboard('{Escape}')
    expect(onOpenChange).toHaveBeenLastCalledWith(false)
  })
})
