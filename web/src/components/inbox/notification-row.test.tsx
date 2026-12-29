import { controlAnimationFrames } from '@/test/animation-frames'
import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { describe, expect, it, onTestFinished, vi } from 'vitest'

import { I18nProvider, useI18n } from '@/i18n/i18n'
import { THEME_CHANGE_EVENT } from '@/lib/theme'
import { InboxNotificationList } from './notification-list'
import { VirtuosoMockContext } from 'react-virtuoso'
import { InboxNotificationRow, type InboxNotificationRowData } from './notification-row'

const notification: InboxNotificationRowData = {
  id: 'inbox-1',
  actor: 'Flow user',
  actorInitials: 'FU',
  kind: 'assignment',
  identifier: 'INT-1',
  title: 'Favorite perf issue',
  body: 'Flow user assigned the issue to you',
  timeLabel: '2h',
  timestamp: 'Sep 12, 10:00',
  read: false,
}

describe('notification list updates', () => {
  const actions = () => ({ onOpen: vi.fn(), onReadChange: vi.fn(), onDelete: vi.fn(), onSnooze: vi.fn(), onFavoriteChange: vi.fn() })

  it('uses the current actions and order on an unchanged focused row', () => {
    const first = actions(), next = actions()
    const other = { ...notification, id: 'other' }
    const { rerender } = render(<InboxNotificationList notifications={[notification, other]} {...first}/>)
    const link = screen.getAllByRole('link')[0]
    link.focus()
    rerender(<InboxNotificationList notifications={[other, notification]} {...next}/>)
    link.focus()
    for (const key of ['Enter', 'u', 'Delete']) fireEvent.keyDown(link, { key })
    fireEvent.keyDown(link, { key: 'f', altKey: true })
    fireEvent.keyDown(link, { key: 'h' })
    fireEvent.click(screen.getByRole('menuitem', { name: 'An hour from now' }))
    link.focus()
    fireEvent.keyDown(link, { key: 'ArrowUp' })
    expect(next.onOpen.mock.calls).toEqual([[notification], [other]])
    expect(next.onReadChange).toHaveBeenCalledWith(notification, true)
    expect(next.onDelete).toHaveBeenCalledWith(notification)
    expect(next.onFavoriteChange).toHaveBeenCalledWith(notification, true)
    expect(next.onSnooze).toHaveBeenCalledWith(notification, 'hour')
    for (const action of Object.values(first)) expect(action).not.toHaveBeenCalled()
  })

  it('keeps the custom workflow name on the inbox status icon', () => {
    localStorage.setItem('flow:locale', 'zh-CN')
    onTestFinished(() => localStorage.removeItem('flow:locale'))
    const issueState = { id: 'review', name: 'Review', type: 'started', color: '#888' } as const
    render(<I18nProvider><InboxNotificationList notifications={[{ ...notification, issueState }]} {...actions()}/></I18nProvider>)
    const icon = document.querySelector('.flow-inbox-row__issue-state')
    expect.soft(icon).toHaveAttribute('title', 'Review')
    expect(icon).toHaveAttribute('aria-label', 'Review')
  })

  it('updates status contrast and translated actions with unchanged inputs', async () => {
    const root = document.documentElement
    const { theme, locale: htmlLocale } = root.dataset
    const lang = root.lang
    const locale = localStorage.getItem('flow:locale')
    onTestFinished(() => {
      if (lang) root.lang = lang
      else root.removeAttribute('lang')
      if (htmlLocale) root.dataset.locale = htmlLocale
      else delete root.dataset.locale
      if (theme) root.dataset.theme = theme
      else delete root.dataset.theme
      if (locale) localStorage.setItem('flow:locale', locale)
      else localStorage.removeItem('flow:locale')
    })
    root.dataset.theme = 'dark'
    localStorage.setItem('flow:locale', 'en-US')
    function SwitchLanguage() {
      const { setLocale } = useI18n()
      return <button onClick={() => setLocale('zh-CN')}>Switch</button>
    }
    const issueState = { id: 'backlog', name: 'Backlog', type: 'backlog', color: '#e2e2e2' } as const
    render(<I18nProvider><SwitchLanguage/><InboxNotificationList notifications={[{ ...notification, issueState }]} {...actions()}/></I18nProvider>)
    const circle = screen.getByRole('link').querySelector('circle')
    expect(circle).toHaveAttribute('stroke', issueState.color)
    root.dataset.theme = 'light'
    act(() => { window.dispatchEvent(new Event(THEME_CHANGE_EVENT)) })
    expect(circle?.getAttribute('stroke')).toMatch(/^lch/)
    expect(screen.getByRole('button', { name: 'Snooze notification' })).toBeInTheDocument()
    fireEvent.click(screen.getByText('Switch'))
    expect(await screen.findByRole('button', { name: '稍后提醒通知' })).toBeInTheDocument()
  })
})

describe('inbox row hover actions', () => {
  async function openKeyboardSnooze() {
    const nextFrame = controlAnimationFrames()
    const user = userEvent.setup()
    render(<><InboxNotificationRow notification={notification} onOpen={vi.fn()} onReadChange={vi.fn()} onDelete={vi.fn()} onSnooze={vi.fn()}/><button>Next row</button></>)
    const row = screen.getByRole('link')
    row.focus()
    await user.keyboard('h')
    return { user, nextFrame, row, next: screen.getByRole('button', { name: 'Next row' }) }
  }

  it('keeps a newer focus choice when opening and leaving keyboard snooze', async () => {
    const { user, nextFrame, next } = await openKeyboardSnooze()
    const field = screen.getByRole('textbox', { name: 'Snooze time' })
    await user.type(field, 'in 2')
    nextFrame()
    expect.soft(field).toHaveFocus()
    await user.keyboard('{Escape}')
    expect(screen.queryByRole('menu')).toBeNull()
    next.focus()
    nextFrame()
    expect(next).toHaveFocus()
  })

  it.each(['Escape', 'click'])('returns focus only when appropriate after dismissing keyboard snooze with %s', async method => {
    const { user, nextFrame, row, next } = await openKeyboardSnooze()
    nextFrame()
    expect(screen.getByRole('menuitem', { name: 'An hour from now' })).toHaveFocus()
    if (method === 'Escape') await user.keyboard('{Escape}')
    else await user.click(next)
    expect(screen.queryByRole('menu')).toBeNull()
    nextFrame()
    expect(method === 'Escape' ? row : next).toHaveFocus()
  })

  it('opens the complete dated snooze menu with H and accepts a typed time', async () => {
    vi.setSystemTime(new Date(2026, 11, 10, 12))
    onTestFinished(() => { vi.useRealTimers() })
    const user = userEvent.setup()
    const onSnooze = vi.fn()
    render(<InboxNotificationRow notification={notification} onOpen={vi.fn()} onReadChange={vi.fn()} onDelete={vi.fn()} onSnooze={onSnooze}/>)
    screen.getByRole('link').focus()
    await user.keyboard('h')
    const menu = screen.getByRole('menu', { name: 'Snooze notification' })
    await waitFor(() => expect(within(menu).getByRole('menuitem', { name: 'An hour from now' })).toHaveFocus())
    expect(within(menu).getAllByRole('menuitem')).toHaveLength(7)
    for (const option of within(menu).getAllByRole('menuitem').slice(0, -1)) {
      expect(option.querySelector('time')).not.toBeNull()
      expect(option.querySelector('svg')).not.toBeNull()
    }
    expect(within(menu).getByRole('menuitem', { name: 'Custom…' }).querySelector('svg')).not.toBeNull()
    const input = within(menu).getByRole('textbox', { name: 'Snooze time' })
    await user.type(input, 'not a date{Enter}')
    expect(onSnooze).not.toHaveBeenCalled()
    expect(screen.getByRole('alert')).toHaveTextContent('Choose a valid date and time.')
    await user.clear(input)
    const start = Date.now()
    await user.type(input, 'in 3 hours{Enter}')
    expect(onSnooze).toHaveBeenCalledWith(notification, expect.objectContaining({ kind: 'custom' }))
    const chosen = new Date(onSnooze.mock.calls[0][1].snoozedUntil).getTime()
    expect(Math.abs(chosen - start - 3 * 60 * 60 * 1000)).toBeLessThan(5000)
  })

  it.each(['下午 4 点','2 天后','5 周后','两周后','下周','明年','下个月'])('accepts the Chinese snooze input %s',async query=>{
    const user=userEvent.setup()
    const onSnooze=vi.fn()
    render(<InboxNotificationRow notification={notification} onOpen={vi.fn()} onReadChange={vi.fn()} onDelete={vi.fn()} onSnooze={onSnooze}/>)
    screen.getByRole('link').focus()
    await user.keyboard('h')
    const menu=screen.getByRole('menu',{name:'Snooze notification'})
    await waitFor(()=>expect(within(menu).getByRole('menuitem',{name:'An hour from now'})).toHaveFocus())
    await user.type(within(menu).getByRole('textbox',{name:'Snooze time'}),`${query}{Enter}`)
    expect(onSnooze).toHaveBeenCalledWith(notification,expect.objectContaining({kind:'custom'}))
    expect(Date.parse(onSnooze.mock.calls[0][1].snoozedUntil)).toBeGreaterThan(Date.now())
  })
  it('keeps IME confirmation separate from submitting the snooze query',async()=>{
    const user=userEvent.setup(),onSnooze=vi.fn()
    render(<InboxNotificationRow notification={notification} onOpen={vi.fn()} onReadChange={vi.fn()} onDelete={vi.fn()} onSnooze={onSnooze}/>)
    screen.getByRole('link').focus()
    await user.keyboard('h')
    const menu=screen.getByRole('menu',{name:'Snooze notification'})
    await waitFor(()=>expect(within(menu).getByRole('menuitem',{name:'An hour from now'})).toHaveFocus())
    const input=within(menu).getByRole('textbox',{name:'Snooze time'})
    await user.type(input,'2 天后')
    fireEvent.keyDown(input,{key:'Enter',isComposing:true})
    expect(onSnooze).not.toHaveBeenCalled()
    await user.keyboard('{Enter}')
    expect(onSnooze).toHaveBeenCalledWith(notification,expect.objectContaining({kind:'custom'}))
  })

  it('retains the favorite keyboard action after simplifying the row menu', async () => {
    const user = userEvent.setup()
    const onFavoriteChange = vi.fn()
    render(<InboxNotificationRow notification={notification} onOpen={vi.fn()} onReadChange={vi.fn()} onDelete={vi.fn()} onSnooze={vi.fn()} onFavoriteChange={onFavoriteChange}/>)
    screen.getByRole('link').focus()
    await user.keyboard('{Alt>}f{/Alt}')
    expect(onFavoriteChange).toHaveBeenCalledWith(notification, true)
  })

  it('exposes only the compact snooze action without opening the notification', async () => {
    const user = userEvent.setup()
    const onOpen = vi.fn()
    const onReadChange = vi.fn()
    const onDelete = vi.fn()
    const onSnooze = vi.fn()
    render(
      <InboxNotificationRow
        notification={notification}
        onOpen={onOpen}
        onReadChange={onReadChange}
        onDelete={onDelete}
        onSnooze={onSnooze}
      />,
    )
    await user.click(screen.getByRole('button', { name: 'Snooze notification' }))
    await user.click(screen.getByRole('menuitem', { name: 'An hour from now' }))
    expect(onSnooze).toHaveBeenCalledWith(notification, 'hour')
    expect(onOpen).not.toHaveBeenCalled()
    expect(screen.getByRole('button', { name: 'Snooze notification' })).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: 'Mark as read' })).not.toBeInTheDocument()
    expect(screen.queryByRole('button', { name: 'Notification actions' })).not.toBeInTheDocument()
  })
})

it('keeps the snooze draft across the list boundary', async () => {
  const user = userEvent.setup()
  const rows = Array.from({ length: 81 }, (_, i) => ({ ...notification, id: String(i) }))
  const list = (count: number) => <VirtuosoMockContext.Provider value={{ viewportHeight: 480, itemHeight: 60 }}>
    <InboxNotificationList notifications={rows.slice(0, count)} onOpen={vi.fn()} onReadChange={vi.fn()} onDelete={vi.fn()} onSnooze={vi.fn()}/>
  </VirtuosoMockContext.Provider>
  const { rerender } = render(list(80))
  document.querySelector<HTMLElement>('[role=link]')!.focus()
  await user.keyboard('h')
  const input = screen.getByRole('textbox', { name: 'Snooze time' })
  await user.type(input, 'in 2')
  rerender(list(81))
  expect(input).toHaveFocus()
  expect(input).toHaveValue('in 2')
})

function renderLongInbox(count = 100) {
  const rows = Array.from({ length: 100 }, (_, i) => ({ ...notification, id: String(i) }))
  const actions = { onOpen: vi.fn(), onDelete: vi.fn(), onReadChange: vi.fn(), onSnooze: vi.fn(), onFavoriteChange: vi.fn() }
  const list = (size: number) => <VirtuosoMockContext.Provider value={{ viewportHeight: 480, itemHeight: 60 }}>
    <InboxNotificationList notifications={rows.slice(0, size)} {...actions}/>
  </VirtuosoMockContext.Provider>
  const { rerender } = render(list(count))
  return { rows, ...actions, loadMore: () => rerender(list(100)) }
}

const press = (key: string) => fireEvent.keyDown(document.activeElement!, { key, altKey: key === 'f' })

it('targets the adjacent row with every shortcut before the next frame', async () => {
  const { rows, onOpen, onDelete, onReadChange, onSnooze, onFavoriteChange } = renderLongInbox()
  const links = await screen.findAllByRole('link')
  const frame = controlAnimationFrames()
  links[1].focus()
  press('ArrowDown')
  press('Backspace')
  expect(onDelete).toHaveBeenCalledWith(rows[2])
  expect(links[2]).toHaveFocus()
  press('Delete')
  expect(onDelete).toHaveBeenLastCalledWith(rows[2])
  press('u')
  expect(onReadChange).toHaveBeenCalledWith(rows[2], true)
  press('f')
  expect(onFavoriteChange).toHaveBeenCalledWith(rows[2], true)
  for (const key of ['Enter', ' ']) {
    onOpen.mockClear()
    press(key)
    expect(onOpen).toHaveBeenCalledWith(rows[2])
  }
  press('ArrowUp')
  press('h')
  frame()
  frame()
  expect(screen.getByRole('menuitem', { name: 'An hour from now' })).toHaveFocus()
  fireEvent.click(document.activeElement!)
  expect(onSnooze).toHaveBeenCalledWith(rows[1], 'hour')
})

it('does not act on the old row when the adjacent row is still outside the window', async () => {
  const { rows, onOpen, onDelete } = renderLongInbox()
  const links = await screen.findAllByRole('link')
  controlAnimationFrames()
  links.at(-1)!.focus()
  press('ArrowDown')
  press('Backspace')
  expect(onOpen).toHaveBeenCalledWith(rows[links.length])
  expect(onDelete).not.toHaveBeenCalledWith(rows[links.length - 1])
})

it('keeps scroll and keyboard focus across page two and opens its first two rows', () => {
  const { rows, onOpen, loadMore } = renderLongInbox(50)
  const list = screen.getByRole('list')
  list.scrollTop = 2500
  screen.getAllByRole('link')[49].focus()
  loadMore()
  expect(screen.getByRole('list').scrollTop).toBe(2500)
  expect(screen.getAllByRole('link')[49]).toHaveFocus()
  press('ArrowDown')
  expect(onOpen).toHaveBeenCalledWith(rows[50])
  press('ArrowDown')
  expect(onOpen).toHaveBeenLastCalledWith(rows[51])
  expect(screen.getAllByRole('link')[51]).toHaveFocus()
})
