import { loadStyleRules, testLocalizedStyle } from '@/test/localized-styles'
import { InboxPage } from './inbox-page'
import { act, fireEvent, render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { describe, expect, it, onTestFinished, vi } from 'vitest'

import { TooltipProvider } from '@/components/ui/tooltip'
import { I18nProvider } from '@/i18n/i18n'
import { loadChineseDictionary } from '@/i18n/translate'
import { InboxHeader, InboxPageShell } from './inbox-page-shell'

const display = { ordering: 'newest', showSnoozed: false, showRead: true, showUnreadFirst: false, priorityInbox: false, unreadGrouping: 'none' } as const

function renderHeader() {
  return render(<I18nProvider><TooltipProvider><InboxHeader displayOptions={display} onDisplayOptionsChange={vi.fn()} onDeleteAll={vi.fn()} onDeleteAllRead={vi.fn()} onDeleteAllReadCompleted={vi.fn()} onMarkAllRead={vi.fn()} onOpenSettings={vi.fn()}/></TooltipProvider></I18nProvider>)
}

describe('inbox header', () => {
  it('keeps an open actions menu current through pending, unread and handler changes', async () => {
    vi.stubGlobal('ResizeObserver', class { observe() {} disconnect() {} })
    onTestFinished(() => { vi.unstubAllGlobals() })
    const user = userEvent.setup()
    const previous = vi.fn()
    const current = vi.fn()
    const view = (unreadCount: number, bulkPending: boolean, onMarkAllRead = previous) => (
      <I18nProvider><TooltipProvider><InboxPageShell displayOptions={display} onDisplayOptionsChange={vi.fn()}
        onDeleteAll={vi.fn()} onDeleteAllRead={vi.fn()} onDeleteAllReadCompleted={vi.fn()}
        unreadCount={unreadCount} bulkPending={bulkPending} onMarkAllRead={onMarkAllRead}>
        <span>Notifications</span>
      </InboxPageShell></TooltipProvider></I18nProvider>
    )
    const { rerender } = render(view(0, false))
    await user.click(screen.getByRole('button', { name: 'Notification actions' }))
    expect(screen.queryByText('Mark all as read')).toBeNull()
    rerender(view(1, true))
    const mark = screen.getByRole('menuitem', { name: /Mark all as read/ })
    expect(mark).toHaveAttribute('aria-disabled', 'true')
    rerender(view(1, false))
    mark.focus()
    rerender(view(1, false, current))
    expect(mark).toHaveFocus()
    await user.keyboard('{Enter}')
    expect(current).toHaveBeenCalledOnce()
    expect(previous).not.toHaveBeenCalled()
  })

  it('updates the team options without losing an open filter query', async () => {
    vi.stubGlobal('ResizeObserver', class { observe() {} unobserve() {} disconnect() {} })
    onTestFinished(() => { vi.unstubAllGlobals() })
    const user = userEvent.setup()
    const view = (label: string) => <I18nProvider><TooltipProvider>
      <InboxHeader displayOptions={display} onDisplayOptionsChange={vi.fn()} onDeleteAll={vi.fn()} onDeleteAllRead={vi.fn()}
        onDeleteAllReadCompleted={vi.fn()} filterOptions={{ team: [{ id: 'team', label }] }}/>
    </TooltipProvider></I18nProvider>
    const { rerender } = render(view('Platform'))
    await user.click(screen.getByRole('button', { name: 'Add filter' }))
    await user.click(screen.getByRole('option', { name: 'Team' }))
    const search = screen.getAllByRole('searchbox').at(-1)!
    await user.type(search, 'Plat')
    rerender(view('Platform team'))
    expect(search).toHaveFocus()
    expect(search).toHaveValue('Plat')
    expect(screen.getByRole('option', { name: 'Platform team' })).toBeVisible()
  })

  it('searches phone notification actions by their translated labels', async () => {
    const media = window.matchMedia
    await loadChineseDictionary()
    localStorage.setItem('flow:locale', 'zh-CN')
    vi.stubGlobal('matchMedia', (query: string) => ({ matches: query === '(max-width: 767px)', media: query, onchange: null, addEventListener: vi.fn(), removeEventListener: vi.fn(), addListener: vi.fn(), removeListener: vi.fn(), dispatchEvent: vi.fn() }))
    try {
      renderHeader()
      await userEvent.setup().click(screen.getByRole('button', { name: '通知操作' }))
      await userEvent.setup().type(screen.getByRole('textbox'), '删除')
      expect(screen.getAllByRole('menuitem')).toHaveLength(3)
    } finally {
      localStorage.removeItem('flow:locale')
      vi.stubGlobal('matchMedia', media)
    }
  })

  it('offers exactly the reference app’s notification actions with the ⌥ U keys rendered separately', async () => {
    renderHeader()
    await userEvent.setup().click(screen.getByRole('button', { name: 'Notification actions' }))
    const items = screen.getAllByRole('menuitem').map(item => item.textContent)
    expect(items).toEqual(['Mark all as read⌥U', 'Delete all', 'Delete all read⇧⌫', 'Go to settings'])
    const keys = screen.getByLabelText('⌥U').querySelectorAll('span')
    expect([...keys].map(key => key.textContent)).toEqual(['⌥', 'U'])
  })

  it('opens display options with ⇧V and separates the priority inbox row', async () => {
    renderHeader()
    fireEvent.keyDown(window, { key: 'V', shiftKey: true })
    expect(await screen.findByText('Group unreads by')).toBeInTheDocument()
    const menu = screen.getByRole('menu')
    expect(menu.querySelector('.flow-inbox-menu__priority-row + .flow-inbox-menu__separator')).not.toBeNull()
  })
})

testLocalizedStyle('inbox error dismissal', async t => {
  vi.stubGlobal('ResizeObserver', class { observe() {} unobserve() {} disconnect() {} })
  onTestFinished(() => { vi.unstubAllGlobals() })
  const adapter = { setRead: vi.fn(), setFavorite: vi.fn(), snooze: vi.fn(), delete: vi.fn(),
    deleteAll: vi.fn(), deleteAllRead: vi.fn(), deleteAllReadCompleted: vi.fn(), markAllRead: vi.fn().mockRejectedValue(new Error('Offline')) }
  render(<I18nProvider><TooltipProvider><InboxPage adapter={adapter} displayOptions={display}
    notifications={[{ id: '1', actor: 'Teammate', kind: 'comment', identifier: 'TST-1', title: 'Issue', body: '', timeLabel: '', timestamp: '', read: false }]}
    onSelectedIdChange={vi.fn()} onNotificationsChange={vi.fn()} onDisplayOptionsChange={vi.fn()} onRetryLoad={vi.fn()} renderDetail={vi.fn()} onOpenIssue={vi.fn()}/>
  </TooltipProvider></I18nProvider>)
  await userEvent.click(screen.getByRole('button', { name: t('Notification actions') }))
  await userEvent.click(screen.getByText(t('Mark all as read')))
  const dismiss = await screen.findByLabelText(t('Dismiss error'))
  loadStyleRules('components/inbox/inbox', '.flow-inbox-mutation-error')
  expect(getComputedStyle(dismiss).width).toBe('24px')
  expect(getComputedStyle(dismiss).fontSize).toBe('16px')
})

it.each([false, true])('opens notification actions from a first click without pointer events (phone %s)', phone => {
  const media = window.matchMedia
  vi.stubGlobal('matchMedia', (query: string) => ({ ...media.call(window, query), matches: phone && query === '(max-width: 767px)' }))
  onTestFinished(() => { vi.unstubAllGlobals() })
  renderHeader()
  const button = screen.getByRole('button', { name: 'Notification actions' })
  expect(button).toHaveAttribute('aria-expanded', 'false')
  fireEvent.click(button, { detail: 0 })
  expect(button).toHaveAttribute('aria-expanded', 'true')
  expect(screen.getByRole(phone ? 'dialog' : 'menu')).toBeVisible()
})

it('keeps notification actions open through the click following a pointer press', () => {
  renderHeader()
  const button = screen.getByRole('button', { name: 'Notification actions' })
  fireEvent.pointerDown(button, { pointerType: 'mouse', button: 0 })
  const menu = screen.getByRole('menu')
  fireEvent.pointerUp(button, { pointerType: 'mouse', button: 0 })
  fireEvent.click(button, { detail: 1 })
  expect(screen.getByRole('menu')).toBe(menu)
})

function renderResponsiveHeader(phone: boolean) {
  const media = window.matchMedia
  const layout = Object.assign(new EventTarget(), { matches: phone })
  vi.stubGlobal('matchMedia', (query: string) => query === '(max-width: 767px)' ? layout : media.call(window, query))
  onTestFinished(() => { vi.unstubAllGlobals() })
  renderHeader()
  return (matches: boolean) => act(() => {
    layout.matches = matches
    layout.dispatchEvent(new Event('change'))
  })
}

it.each([false, true])('keeps notification actions closed after a layout round trip (phone %s)', phone => {
  const resize = renderResponsiveHeader(phone)
  const button = () => screen.getByRole('button', { name: 'Notification actions' })
  fireEvent.click(button())
  expect(screen.getByRole(phone ? 'dialog' : 'menu')).toBeVisible()
  resize(!phone)
  expect(button()).toHaveAttribute('aria-haspopup', phone ? 'menu' : 'dialog')
  expect(button()).toHaveAttribute('aria-expanded', 'false')
  resize(phone)
  expect(screen.queryByRole(phone ? 'dialog' : 'menu')).toBeNull()
  expect(button()).toHaveAttribute('aria-expanded', 'false')
  fireEvent.click(button())
  expect(screen.getByRole(phone ? 'dialog' : 'menu')).toBeVisible()
})

it('returns keyboard focus to phone notification actions on Escape from the filter', async () => {
  const user = userEvent.setup()
  renderResponsiveHeader(true)
  const button = screen.getByRole('button', { name: 'Notification actions' })
  await user.tab()
  expect(button).toHaveFocus()
  await user.keyboard('{Enter}')
  expect(screen.getByRole('textbox', { name: 'Command menu' })).toHaveFocus()
  await user.keyboard('{Escape}')
  expect(screen.queryByRole('dialog')).toBeNull()
  await waitFor(() => expect(button).toHaveFocus())
})
