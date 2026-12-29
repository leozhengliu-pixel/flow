import { fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { describe, expect, it, vi } from 'vitest'

import { controlAnimationFrames } from '@/test/animation-frames'
import { I18nProvider } from '@/i18n/i18n'

import { InboxFilterBuilder } from './inbox-filter-builder'

describe('InboxFilterBuilder', () => {
  it('returns focus to Add filter on Escape from the phone search', async () => {
    const user = userEvent.setup()
    const media = window.matchMedia, resizeObserver = globalThis.ResizeObserver
    vi.stubGlobal('matchMedia', (query: string) => ({ matches: query === '(max-width: 767px)', media: query, addEventListener: vi.fn(), removeEventListener: vi.fn() }))
    vi.stubGlobal('ResizeObserver', class { observe() {} unobserve() {} disconnect() {} })
    try {
      render(<I18nProvider><InboxFilterBuilder filters={[]} onFiltersChange={vi.fn()}/></I18nProvider>)
      const trigger = screen.getByRole('button', { name: 'Add filter' })
      trigger.focus()
      await user.keyboard('{Enter}')
      expect(await screen.findByLabelText('Command menu')).toHaveFocus()
      await user.keyboard('{Escape}')
      await waitFor(() => expect(trigger).toHaveFocus())
    } finally {
      vi.stubGlobal('matchMedia', media)
      vi.stubGlobal('ResizeObserver', resizeObserver)
    }
  })

  it('applies a phone filter value found directly from the property search', async () => {
    const user = userEvent.setup()
    const media = window.matchMedia, resizeObserver = globalThis.ResizeObserver
    vi.stubGlobal('matchMedia', (query: string) => ({ matches: query === '(max-width: 767px)', media: query, addEventListener: vi.fn(), removeEventListener: vi.fn() }))
    vi.stubGlobal('ResizeObserver', class { observe() {} unobserve() {} disconnect() {} })
    const onFiltersChange = vi.fn()
    try {
      render(<I18nProvider><InboxFilterBuilder filters={[]} options={{ project: [{ id: 'launch', label: 'International launch' }] }} onFiltersChange={onFiltersChange}/></I18nProvider>)
      await user.click(screen.getByRole('button', { name: 'Add filter' }))
      await user.type(screen.getByLabelText('Command menu'), 'International')
      await user.click(screen.getByRole('option', { name: 'Project International launch' }))
      expect(onFiltersChange).toHaveBeenCalledWith([expect.objectContaining({ property: 'project', values: [expect.objectContaining({ value: 'launch' })] })])
    } finally {
      vi.stubGlobal('matchMedia', media)
      vi.stubGlobal('ResizeObserver', resizeObserver)
    }
  })

  it('keeps typing in the phone command input after choosing a property', async () => {
    const user = userEvent.setup()
    const media = window.matchMedia
    const resizeObserver = globalThis.ResizeObserver
    vi.stubGlobal('ResizeObserver', class { observe() {} unobserve() {} disconnect() {} })
    vi.stubGlobal('matchMedia', (query: string) => ({ matches: query === '(max-width: 767px)', media: query, onchange: null, addEventListener: vi.fn(), removeEventListener: vi.fn(), addListener: vi.fn(), removeListener: vi.fn(), dispatchEvent: vi.fn() }))
    try {
      render(<I18nProvider><InboxFilterBuilder filters={[]} options={{ team: [{ id: 'team-1', label: 'Platform' }] }} onFiltersChange={vi.fn()}/></I18nProvider>)
      await user.click(screen.getByRole('button', { name: 'Add filter' }))
      await user.click(screen.getByRole('option', { name: 'Team' }))
      await waitFor(() => expect(screen.getByLabelText('Command menu')).toHaveFocus())
      await user.keyboard('zz')
      expect(screen.getByLabelText('Command menu')).toHaveValue('zz')
    } finally {
      vi.stubGlobal('matchMedia', media)
      vi.stubGlobal('ResizeObserver', resizeObserver)
    }
  })

  it('offers working team and initiative properties', async () => {
    const user = userEvent.setup()
    const onFiltersChange = vi.fn()
    render(<I18nProvider><InboxFilterBuilder filters={[]} options={{ team: [{ id: 'team-1', label: 'Platform' }], initiative: [{ id: 'initiative-1', label: 'Launch' }] }} onFiltersChange={onFiltersChange}/></I18nProvider>)
    await user.click(screen.getByRole('button', { name: 'Add filter' }))
    expect(screen.getByRole('option', { name: 'Team' })).toBeVisible()
    expect(screen.getByRole('option', { name: 'Initiative' })).toBeVisible()
    await user.click(screen.getByRole('option', { name: 'Team' }))
    await user.click(screen.getByRole('option', { name: 'Platform' }))
    expect(onFiltersChange).toHaveBeenCalledWith([expect.objectContaining({ property: 'team', values: [expect.objectContaining({ value: 'team-1' })] })])
  })

  it('shows the shortcut on the initial toolbar menu and opens a separate command dialog with F', async () => {
    const user = userEvent.setup()
    const { unmount } = render(<I18nProvider><InboxFilterBuilder trigger={<button type="button">Filter</button>} filters={[]} onFiltersChange={vi.fn()} /></I18nProvider>)

    await user.click(screen.getByRole('button', { name: 'Add filter' }))
    const pointerMenu = screen.getByRole('dialog', { name: 'Add filter' })
    expect(pointerMenu).toHaveAttribute('data-additional', 'false')
    expect(within(pointerMenu).getByText('F')).toBeInTheDocument()
    expect(within(pointerMenu).getByRole('option', { name: 'Notification type' })).toHaveAttribute('aria-selected', 'false')

    unmount()
    render(<I18nProvider><InboxFilterBuilder filters={[]} onFiltersChange={vi.fn()} /></I18nProvider>)
    await user.keyboard('f')
    const keyboardMenu = screen.getByRole('dialog', { name: 'Filter notifications' })
    expect(within(keyboardMenu).getByPlaceholderText('Filter notifications by…')).toHaveFocus()
    expect(within(keyboardMenu).queryByText('F')).not.toBeInTheDocument()
    expect(within(keyboardMenu).getByRole('option', { name: 'Notification type' })).toHaveAttribute('aria-selected', 'true')
  })

  it('omits the shortcut when adding another condition', async () => {
    const user = userEvent.setup()
    render(<I18nProvider><InboxFilterBuilder filters={[{id:'priority',property:'issuePriority',operator:'is',values:[{value:'1',valueLabel:'Urgent'}]}]} onFiltersChange={vi.fn()}/></I18nProvider>)
    await user.click(screen.getByRole('button', {name:'Add another filter'}))
    const menu = screen.getByRole('dialog', {name:'Add filter'})
    expect(menu).toHaveAttribute('data-additional', 'true')
    expect(within(menu).queryByText('F')).not.toBeInTheDocument()
  })

  it('keeps the Inbox value filter open during composition', async () => {
    const nextFrame = controlAnimationFrames()
    const user = userEvent.setup()
    render(<I18nProvider><InboxFilterBuilder filters={[]} onFiltersChange={vi.fn()}/></I18nProvider>)
    await user.keyboard('f')
    await user.type(screen.getByLabelText('Command menu'), 'Issue priority{Enter}')
    nextFrame()
    const input = screen.getByLabelText('Command menu')
    fireEvent.keyDown(input, { key: 'ArrowLeft', isComposing: true })
    expect(screen.queryByRole('option', { name: 'Notification type' })).toBeNull()
    fireEvent.keyDown(input, { key: 'ArrowLeft' })
    expect(screen.getByRole('option', { name: 'Notification type' })).toBeVisible()
  })

  it('navigates command stages and applies a matching value with the keyboard', async () => {
    const nextFrame = controlAnimationFrames()
    const user = userEvent.setup()
    const onFiltersChange = vi.fn()
    render(<I18nProvider><InboxFilterBuilder filters={[]} onFiltersChange={onFiltersChange}/></I18nProvider>)
    await user.keyboard('f')
    await user.type(screen.getByLabelText('Command menu'), 'Issue priority')
    await user.keyboard('{Enter}')
    expect(screen.queryByRole('option', {name:'Notification type'})).not.toBeInTheDocument()
    nextFrame()
    expect(screen.getByLabelText('Command menu')).toHaveFocus()
    await user.keyboard('{ArrowLeft}')
    expect(screen.getByRole('option', {name:'Notification type'})).toBeInTheDocument()
    await user.click(screen.getByRole('option', {name:'Issue priority'}))
    await user.type(screen.getByLabelText('Command menu'), 'Urgent')
    await user.keyboard('{Enter}')
    expect(onFiltersChange).toHaveBeenCalledWith([expect.objectContaining({property:'issuePriority',values:[expect.objectContaining({value:'1'})]})])
    expect(screen.queryByRole('dialog')).not.toBeInTheDocument()
  })

  it('does not select hidden unmatched options and expands them without losing search', async () => {
    const nextFrame = controlAnimationFrames()
    const user = userEvent.setup()
    const onFiltersChange = vi.fn()
    const options = Array.from({length:12},(_,index)=>({id:`type-${index}`,label:`Category ${index}`,count:index===5?3:0}))
    render(<I18nProvider><InboxFilterBuilder filters={[]} options={{notificationType:options}} onFiltersChange={onFiltersChange}/></I18nProvider>)
    await user.click(screen.getByRole('button',{name:'Add filter'}))
    nextFrame()
    expect(screen.getByRole('searchbox', {name:'Add Filter'})).toHaveFocus()
    await user.keyboard('{ArrowRight}')
    const menu = screen.getByRole('dialog',{name:'Filter Notification type'})
    expect(within(menu).getAllByRole('option')).toHaveLength(2)
    nextFrame()
    expect(within(menu).getByRole('searchbox')).toHaveFocus()
    await user.keyboard('{Enter}')
    expect(onFiltersChange).toHaveBeenCalledWith([expect.objectContaining({values:[expect.objectContaining({value:'type-5'})]})])
    await user.click(screen.getByRole('button',{name:'Add filter'}))
    // The menu moves focus to its search box on the next frame; opening a
    // submenu before that would be dismissed by the late focus change.
    nextFrame()
    expect(screen.getByRole('searchbox', {name:'Add Filter'})).toHaveFocus()
    await user.click(screen.getByRole('option',{name:'Notification type'}))
    await user.click(screen.getByRole('option',{name:'11 options not matching any notifications'}))
    const expanded = screen.getByRole('dialog',{name:'Filter Notification type'})
    expect(within(expanded).getAllByRole('option')).toHaveLength(12)
    expect(within(expanded).getByRole('separator')).toBeInTheDocument()
    await user.type(within(expanded).getByRole('searchbox'), 'Category 11')
    expect(within(expanded).getAllByRole('option')).toHaveLength(1)
    await user.keyboard('{Escape}')
    expect(screen.queryByRole('dialog')).not.toBeInTheDocument()
  })

  it('keeps a property submenu open when it is clicked before the search takes focus', async () => {
    const nextFrame = controlAnimationFrames()
    const user = userEvent.setup()
    render(<I18nProvider><InboxFilterBuilder filters={[]} onFiltersChange={vi.fn()} /></I18nProvider>)
    await user.click(screen.getByRole('button',{name:'Add filter'}))
    await user.click(screen.getByRole('option',{name:'Issue priority'}))
    nextFrame()
    expect(within(screen.getByRole('dialog',{name:'Filter Issue priority'})).getByRole('searchbox')).toHaveFocus()
    expect(screen.getByRole('dialog',{name:'Filter Issue priority'})).toBeInTheDocument()
    expect(screen.getByRole('option',{name:'Issue priority'})).toHaveAttribute('aria-expanded','true')
  })

  it('opens submenus on hover with the first property highlighted', async () => {
    const nextFrame = controlAnimationFrames()
    const user = userEvent.setup()
    render(<I18nProvider><InboxFilterBuilder open filters={[]} onFiltersChange={vi.fn()} /></I18nProvider>)
    const notificationType = screen.getByRole('option', { name: 'Notification type' })
    const priority = screen.getByRole('option', { name: 'Issue priority' })

    expect(notificationType).toHaveAttribute('aria-selected', 'false')
    nextFrame()
    expect(screen.getByRole('searchbox', {name:'Add Filter'})).toHaveFocus()
    await user.hover(priority)

    await waitFor(() => expect(screen.getByRole('dialog', { name: 'Filter Issue priority' })).toBeVisible())
    expect(priority).toHaveAttribute('aria-selected', 'true')
  })

  it('applies a value selected from a hovered submenu', async () => {
    const nextFrame = controlAnimationFrames()
    const user = userEvent.setup()
    const onFiltersChange = vi.fn()
    render(<I18nProvider><InboxFilterBuilder open filters={[]} onFiltersChange={onFiltersChange} /></I18nProvider>)
    nextFrame()
    expect(screen.getByRole('searchbox', {name:'Add Filter'})).toHaveFocus()
    await user.hover(screen.getByRole('option', { name: 'Issue priority' }))
    const submenu = await screen.findByRole('dialog', { name: 'Filter Issue priority' })
    await user.click(within(submenu).getByRole('option', { name: 'Urgent' }))

    expect(onFiltersChange).toHaveBeenCalledWith([
      expect.objectContaining({
        property: 'issuePriority',
        operator: 'is',
        values: [expect.objectContaining({ value: '1', valueLabel: 'Urgent' })],
      }),
    ])
  })

  it('groups the selected value first and opens a compact operator menu', async () => {
    const user = userEvent.setup()
    render(<I18nProvider><div className="flow-inbox__list-pane"><InboxFilterBuilder
      filters={[{ id: 'status-filter', property: 'issueStatusType', operator: 'is', values: [{ value: 'backlog', valueLabel: 'Backlog' }] }]}
      options={{ issueStatusType: [{ id: 'triage', label: 'Triage' }, { id: 'backlog', label: 'Backlog' }] }}
      onFiltersChange={vi.fn()}
    /></div></I18nProvider>)

    await user.click(await screen.findByRole('button', { name: 'Issue status type' }))
    const valueMenu = screen.getByRole('dialog', { name: 'Filter Issue status type' })
    expect(within(valueMenu).getAllByRole('option').map(option => option.textContent)).toEqual(['Backlog', 'Triage'])
    expect(within(valueMenu).getByRole('separator')).toBeInTheDocument()

    await user.keyboard('{Escape}')
    await user.click(screen.getByRole('button', { name: 'Issue status type operator' }))
    const operatorMenu = screen.getByRole('dialog', { name: 'Issue status type operator' })
    expect(within(operatorMenu).getAllByRole('option')).toHaveLength(2)
    expect(within(operatorMenu).getAllByRole('option').every(option => option.getAttribute('aria-selected') === 'false')).toBe(true)

    await user.keyboard('{Escape}')
    await user.click(within(screen.getByRole('region', {name:'Applied filters'})).getByRole('button',{name:'Add another filter'}))
    const addMenu = screen.getByRole('dialog',{name:'Add filter'})
    expect(within(addMenu).getByPlaceholderText('Filter notifications by…')).toBeInTheDocument()
    expect(within(addMenu).getByText('F')).toBeInTheDocument()
  })
})
