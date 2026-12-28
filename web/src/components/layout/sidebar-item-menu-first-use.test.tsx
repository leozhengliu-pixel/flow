import userEvent from '@testing-library/user-event'
import { SidebarIssuesTooltip } from './sidebar-issues-tooltip'
import * as ContextMenu from '@radix-ui/react-context-menu'
import { act, fireEvent, render, screen } from '@testing-library/react'
import { MemoryRouter, NavLink } from 'react-router-dom'
import { expect, it, onTestFinished, vi } from 'vitest'
import { I18nProvider } from '@/i18n/i18n'
import { useSidebarCustomizationState } from './sidebar-customization-state'
import { SidebarItemMenu } from './sidebar-item-menu'
import { SidebarItemMenuContext } from './sidebar-item-menu-context'

vi.mock('@radix-ui/react-context-menu', async original => {
  const actual = await original<typeof import('@radix-ui/react-context-menu')>()
  return { ...actual, Root: vi.fn(actual.Root) }
})

function Items() {
  const { preferences, badgeModes, badgeStyle, setBadgeMode } = useSidebarCustomizationState()
  return <SidebarItemMenuContext.Provider value={{
    preferences, badgeModes, defaultBadgeStyle: badgeStyle, setBadgeMode, agentHref: '/agent',
    onCustomize: vi.fn(), onMarkAllRead: vi.fn(), setVisibility: vi.fn(),
  }}>
    <SidebarItemMenu entry="inbox"><a href="/inbox">Inbox</a></SidebarItemMenu>
    <SidebarItemMenu entry="reviews"><a href="/reviews">Reviews</a></SidebarItemMenu>
  </SidebarItemMenuContext.Provider>
}

it('renders no unopened context menus and handles the first right click on the original link', () => {
  render(<MemoryRouter><I18nProvider><Items/></I18nProvider></MemoryRouter>)
  const link = screen.getByRole('link', { name: 'Inbox' })
  expect(ContextMenu.Root).toHaveBeenCalledTimes(0)
  expect(fireEvent.contextMenu(link)).toBe(false)
  expect(screen.getByRole('menu')).toBeVisible()
  expect(link.parentElement).toHaveAttribute('data-state', 'open')
  expect(link).toBeInTheDocument()
  expect(screen.getByText('Reviews').parentElement).toHaveAttribute('data-state', 'closed')
})

it('handles a first long press and cancels it on a short tap', () => {
  vi.useFakeTimers()
  onTestFinished(() => { vi.useRealTimers() })
  render(<MemoryRouter><I18nProvider><Items/></I18nProvider></MemoryRouter>)
  const tap = screen.getByRole('link', { name: 'Inbox' })
  fireEvent.pointerDown(tap, { pointerType: 'touch' })
  fireEvent.pointerUp(tap, { pointerType: 'touch' })
  act(() => vi.advanceTimersByTime(700))
  expect(screen.queryByRole('menu')).toBeNull()
  const press = screen.getByRole('link', { name: 'Reviews' })
  fireEvent.pointerDown(press, { pointerType: 'pen' })
  act(() => vi.advanceTimersByTime(700))
  expect(screen.getByRole('menu')).toBeVisible()
  expect(press.parentElement).toHaveAttribute('data-state', 'open')
})

it.each(['ContextMenu', 'F10'])('opens the nested Issues link menu on %s and returns to that link', async key => {
  const click = vi.fn()
  function Navigation() {
    const { preferences, badgeModes, badgeStyle, setBadgeMode } = useSidebarCustomizationState()
    return <SidebarItemMenuContext.Provider value={{
      preferences, badgeModes, defaultBadgeStyle: badgeStyle, setBadgeMode, agentHref: '/agent',
      onCustomize: vi.fn(), onMarkAllRead: vi.fn(), setVisibility: vi.fn(),
    }}>
      <SidebarItemMenu href="/issues"><SidebarIssuesTooltip>
        <NavLink to="/issues" onClick={click}>Issues</NavLink>
      </SidebarIssuesTooltip></SidebarItemMenu>
    </SidebarItemMenuContext.Provider>
  }
  render(<MemoryRouter><I18nProvider><Navigation/></I18nProvider></MemoryRouter>, { reactStrictMode: true })
  const link = screen.getByRole('link')
  const user = userEvent.setup()
  await user.tab({ shift: key === 'F10' })
  expect(link).toHaveFocus()
  expect(screen.getByRole('tooltip')).toHaveTextContent('All issues')
  if (fireEvent.keyDown(link, { key, shiftKey: key === 'F10' })) fireEvent.contextMenu(link)
  expect(screen.getByRole('menu')).toHaveTextContent('Copy link')
  await user.keyboard('{Escape}')
  await vi.waitFor(() => expect(link).toHaveFocus())
  expect(screen.queryByRole('menu')).toBeNull()
  expect(click).not.toHaveBeenCalled()
})

it('keeps the row context menu idle while pointing at or focusing a link', () => {
  render(<MemoryRouter><I18nProvider><Items/></I18nProvider></MemoryRouter>)
  const link = screen.getByRole('link', { name: 'Inbox' })
  vi.mocked(ContextMenu.Root).mockClear()
  fireEvent.pointerEnter(link, { pointerType: 'mouse' })
  fireEvent.pointerDown(link, { pointerType: 'mouse', button: 0 })
  act(() => link.focus())
  expect(ContextMenu.Root).not.toHaveBeenCalled()
  expect(fireEvent.contextMenu(link)).toBe(false)
  expect(screen.getByRole('menu')).toBeVisible()
})
