import { readFileSync } from 'node:fs'
import { controlAnimationFrames } from '@/test/animation-frames'
import userEvent from '@testing-library/user-event'
import { describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen } from '@testing-library/react'
import { Editor } from '@tiptap/core'
import { editorViewport } from '@/test/editor-viewport'
import { visibilitySelectors } from '@/test/visibility-selectors'
import { I18nProvider } from '@/i18n/i18n'
import type { Initiative, InitiativeUpdate, User } from '@/types/flow'
import * as menus from './initiative-row-menu'
import { InitiativesPage } from './initiatives-page'

const viewer = { id: 'u1', displayName: 'Ada', name: 'Ada' } as User
const initiative = { id: 'init-1', name: 'Launch', color: '#5E6AD2', icon: 'Initiative', status: 'active', health: 'onTrack', priority: 1, position: 0, createdAt: '2026-01-01T00:00:00Z', updatedAt: '2026-01-01T00:00:00Z', projectIds: [], labelIds: [], subscribed: false } as unknown as Initiative

function page(displayDefault: { properties: string[] }, updates: InitiativeUpdate[] = []) {
  return <I18nProvider><InitiativesPage initiatives={[initiative]} initiativeUpdates={{ [initiative.id]: updates }} projects={[]} projectUpdates={{}} users={[viewer]} teams={[]} labels={[]} viewer={viewer} view="all" displayDefault={displayDefault}
    onViewChange={vi.fn()} onOpen={vi.fn()} onCreate={vi.fn()} onCreateLabel={vi.fn()} onCreateUpdate={vi.fn()} onUpdate={vi.fn()} onDelete={vi.fn()} onCreateReminder={vi.fn()} onSetDefault={vi.fn()}/></I18nProvider>
}

function listPage() {
  const props = {
    initiatives: [initiative, { ...initiative, id: 'init-2', name: 'Platform' }], initiativeUpdates: {}, projects: [], projectUpdates: {},
    users: [viewer], teams: [], labels: [], viewer, view: 'all' as const, displayDefault: { properties: ['status'] },
    onViewChange: vi.fn(), onOpen: vi.fn(), onCreate: vi.fn(), onCreateLabel: vi.fn(), onCreateUpdate: vi.fn(), onUpdate: vi.fn(),
    onDelete: vi.fn(), onCreateReminder: vi.fn(), onSetDefault: vi.fn(),
  }
  return (changes: Partial<Parameters<typeof InitiativesPage>[0]> = {}) =>
    <I18nProvider><InitiativesPage {...props} labels={[]} labelGroups={[]} {...changes}/></I18nProvider>
}

it('keeps the Chinese initiative Name header aligned', ({ onTestFinished }) => {
  localStorage.setItem('flow:locale', 'zh-CN')
  onTestFinished(() => localStorage.clear())
  const { container } = render(listPage()())
  const css = readFileSync('src/components/initiatives/initiative-desktop-parity.css', 'utf8')
  const selector = css.match(/(\.li-page \.li-columns button[^{]*)\{ margin-inline:/)![1]
  const [name, status] = container.querySelectorAll('.li-columns button')
  expect(name).toHaveAccessibleName('按名称排序')
  expect(name.matches(selector)).toBe(false)
  expect(status.matches(selector)).toBe(true)
})

it('matches the sidebar visibility rules in Chinese only when expanded', ({ onTestFinished }) => {
  localStorage.setItem('flow:locale', 'zh-CN')
  onTestFinished(() => localStorage.clear())
  const { container } = render(listPage()())
  const sidebar = container.querySelector('.li-toolbar-actions button:has(.li-sidebar-desktop)')!
  const tablet = visibilitySelectors('initiatives/initiatives-list-parity', '.li-toolbar-actions')
  const phone = visibilitySelectors('initiatives/initiatives-mobile', '.li-toolbar-actions', 'grid')
  expect(sidebar.matches(tablet)).toBe(false)
  fireEvent.click(sidebar)
  expect(sidebar).toHaveAccessibleName('关闭侧边栏')
  expect(sidebar.matches(tablet)).toBe(true)
  expect(sidebar.matches(phone)).toBe(true)
  expect(container.querySelectorAll(tablet)).toHaveLength(1)
})

it('repeats no unchanged initiative menus on refresh or selection', () => {
  const renders = vi.spyOn(menus, 'InitiativeRowMenu')
  try {
    const list = listPage()
    const view = render(list())
    expect(renders).toHaveBeenCalledTimes(2)
    renders.mockClear()
    view.rerender(list({ initiatives: structuredClone([initiative, { ...initiative, id: 'init-2', name: 'Platform' }]),
      users: [structuredClone(viewer)], projects: [], teams: [], projectUpdates: {}, onOpen: vi.fn(), onUpdate: vi.fn() }))
    expect(renders).not.toHaveBeenCalled()
    fireEvent.click(screen.getAllByRole('button', { name: 'Select initiative' })[0])
    expect(renders.mock.calls.map(([props]) => props.initiative.id)).toEqual([initiative.id])
  } finally { renders.mockRestore() }
})

it('opens the first row menu with the latest name and edit action', async () => {
  const list = listPage()
  const view = render(list())
  const initiatives = [{ ...initiative, name: 'Renamed' }]
  view.rerender(list({ initiatives }))
  const onOpen = vi.fn()
  view.rerender(list({ initiatives, onOpen }))
  expect(screen.getByText('Renamed')).toBeInTheDocument()
  fireEvent.click(screen.getByRole('button', { name: 'Initiative actions' }))
  fireEvent.click(await screen.findByRole('menuitem', { name: 'Edit' }))
  expect(onOpen).toHaveBeenCalledWith(initiatives[0])
})

it('mounts only the visible update editors in the initiative list panel', () => {
  localStorage.clear()
  const show = editorViewport()
  const mounts = vi.spyOn(Editor.prototype, 'mount')
  try {
    const updates: InitiativeUpdate[] = Array.from({ length: 20 }, (_, i) => ({
      id: String(i), initiativeId: initiative.id, body: `**Update ${i}**`, health: 'onTrack',
      createdAt: '2026-10-01T00:00:00Z', user: viewer, comments: [], reactions: {}, attachments: [],
    }))
    render(page({ properties: ['health'] }, updates))
    fireEvent.click(screen.getByRole('button', { name: /on track/i }))
    const first = screen.getByText('Update 0').closest('article')!
    const last = screen.getByText('Update 19').closest('article')!
    expect(mounts).not.toHaveBeenCalled()
    show([first])
    expect(mounts).toHaveBeenCalledTimes(1)
    expect(last.querySelector('p strong')).toHaveTextContent('Update 19')
    show([last])
    show([first])
    expect(mounts).toHaveBeenCalledTimes(2)
  } finally {
    mounts.mockRestore()
    vi.unstubAllGlobals()
  }
})

describe('InitiativesPage display default', () => {
  it('follows the default the server confirms after mounting from cached data', () => {
    localStorage.clear()
    const view = render(page({ properties: ['status'] }))
    expect(screen.getByRole('button', { name: 'Order by Status' })).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: 'Order by Priority' })).not.toBeInTheDocument()
    view.rerender(page({ properties: ['priority'] }))
    expect(screen.getByRole('button', { name: 'Order by Priority' })).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: 'Order by Status' })).not.toBeInTheDocument()
  })
})

it('keeps the initiative draft on Escape before priority search takes focus', async () => {
  const user = userEvent.setup()
  render(listPage()())
  await user.click(screen.getByRole('button', { name: 'New initiative' }))
  const name = screen.getByRole('textbox', { name: 'Initiative name' })
  await user.type(name, 'Launch draft')
  await user.keyboard('{Tab}{Tab}{Tab}')
  const priority = screen.getByRole('combobox', { name: 'Change priority' })
  expect(priority).toHaveFocus()
  const nextFrame = controlAnimationFrames()
  await user.keyboard('{ArrowDown}')
  expect(priority).toHaveAttribute('aria-expanded', 'true')
  expect(priority).toHaveFocus()
  await user.keyboard('{Escape}')
  nextFrame()
  expect(name).toBeInTheDocument()
  expect(name).toHaveValue('Launch draft')
  expect(priority).toHaveAttribute('aria-expanded', 'false')
  expect(priority).toHaveFocus()
  await user.keyboard('{Escape}')
  expect(name).not.toBeInTheDocument()
})
