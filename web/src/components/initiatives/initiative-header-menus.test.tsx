import { controlAnimationFrames } from '@/test/animation-frames'
import { fireEvent, render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { describe, expect, it, onTestFinished, vi } from 'vitest'
import { I18nProvider } from '@/i18n/i18n'
import { setViewerCanEditInitiatives } from '@/lib/initiative-permission'
import type { Initiative, User } from '@/types/flow'
import { AddProjectMenu, InitiativeActionsMenu, type InitiativeActionsMenuProps } from './initiative-header-menus'

const viewer = { id: 'user-1', name: 'Dev User', displayName: 'Dev User', email: 'dev@flow.test' } as User
const initiative = {
  id: 'initiative-1', slugId: 'ini-1', name: 'Roadmap', summary: '', description: '', icon: 'Initiative', color: '#d6a526', status: 'active', priority: 2, priorityLabel: 'High',
  health: 'noUpdate', creator: viewer, contributingTeamIds: [], labelIds: [], projectIds: [], resources: [], comments: [], favorite: false, subscribed: false,
  notificationRules: { descriptionChanges: true, newUpdate: true, allProjectUpdates: false }, updateSchedule: { cadence: 'none', weekday: 1, timeRange: '09:00-12:00' },
  descriptionHistory: [], createdAt: '', updatedAt: '',
} as Initiative

function renderMenu() {
  const props: InitiativeActionsMenuProps = {
    initiative, initiatives: [initiative, { ...initiative, id: 'initiative-2', name: 'Platform' }], users: [viewer], teams: [], labels: [], viewer,
    onCreateInitiative: vi.fn(), onCreateLabel: vi.fn(), onCreateReminder: vi.fn().mockResolvedValue(undefined), onDelete: vi.fn(), onNewUpdate: vi.fn(),
    onShowActivity: vi.fn(), onUpdate: vi.fn(), onUpdateInitiative: vi.fn(),
  }
  render(<I18nProvider><InitiativeActionsMenu {...props}/></I18nProvider>)
  return props
}

describe('InitiativeActionsMenu (initiative page "…")', () => {
  it('matches the row menu: shared rows, Parent / Sub-initiatives first, the reference app\'s order', async () => {
    const user = userEvent.setup()
    renderMenu()
    await user.click(screen.getByRole('button', { name: 'Initiative actions' }))
    const menu = screen.getByRole('menu', { name: 'Initiative actions' })
    expect(menu).toHaveClass('flow-menu')
    const rows = [...menu.querySelectorAll<HTMLElement>(':scope > [role=menuitem], :scope > a[role=menuitem], :scope > [role=separator]')]
    expect(rows.map(row => row.getAttribute('role') === 'separator' ? '—' : row.dataset.menuItem)).toEqual([
      'Parent initiatives', 'Sub-initiatives', '—', 'Copy', '—', 'Favorite', 'Subscribe', 'Remind me', '—',
      'New initiative update', 'Change update schedule…', 'Configure Slack notifications…', '—',
      'Show description history', 'Show updates and activity', 'Export projects as CSV…', '—', 'Delete',
    ])
    for (const row of rows.filter(row => row.getAttribute('role') === 'menuitem')) expect(row).toHaveClass('flow-menu__row')
    expect(rows.find(row => row.dataset.menuItem === 'Configure Slack notifications…')).toHaveAttribute('href', expect.stringContaining('/settings/integrations/slack'))
    expect(rows.find(row => row.dataset.menuItem === 'Parent initiatives')?.querySelector('[data-shortcut]')).toHaveAttribute('data-shortcut', '⌘ ⇧ P')
  })

  it('runs every hint it shows from anywhere on the page', async () => {
    const props = renderMenu()
    fireEvent.keyDown(document.body, { key: 'ƒ', code: 'KeyF', altKey: true })
    expect(props.onUpdate).toHaveBeenCalledWith({ favorite: true })
    fireEvent.keyDown(document.body, { key: 'n', code: 'KeyN' })
    fireEvent.keyDown(document.body, { key: 'u', code: 'KeyU' })
    expect(props.onNewUpdate).toHaveBeenCalled()
    fireEvent.keyDown(document.body, { key: 'u', code: 'KeyU', ctrlKey: true })
    expect(props.onShowActivity).toHaveBeenCalled()
    fireEvent.keyDown(document.body, { key: 'H', code: 'KeyH', shiftKey: true })
    expect(await screen.findByRole('menu', { name: 'Remind me' })).toBeInTheDocument()
  })

  it('opens Parent initiatives with ⌘ ⇧ P and sets a parent', async () => {
    const user = userEvent.setup()
    const props = renderMenu()
    fireEvent.keyDown(document.body, { key: 'P', code: 'KeyP', ctrlKey: true, shiftKey: true })
    await screen.findByRole('menu', { name: 'Parent initiatives' })
    await user.click(screen.getByRole('menuitemcheckbox', { name: /Platform/ }))
    expect(props.onUpdate).toHaveBeenCalledWith({ parentInitiativeIds: ['initiative-2'] })
  })
})

describe('AddProjectMenu', () => {
  it.each([true, false])('offers a new project when the viewer may edit initiatives: %s', async allowed => {
    setViewerCanEditInitiatives(allowed)
    onTestFinished(() => setViewerCanEditInitiatives(true))
    const user = userEvent.setup()
    const onCreateNew = vi.fn()
    render(<I18nProvider><AddProjectMenu initiative={initiative} projects={[]} onCreateNew={onCreateNew} onUpdate={vi.fn()}/></I18nProvider>)
    await user.click(screen.getByRole('button', { name: 'Add project' }))
    expect(screen.getByRole('button', { name: 'Add existing projects…' })).toBeVisible()
    const create = screen.queryByRole('button', { name: /Create new project…/ })
    if (!allowed) return expect(create).toBeNull()
    await user.click(create!)
    expect(onCreateNew).toHaveBeenCalledOnce()
  })
})

it('renders the new project shortcut in Chinese', async ({ onTestFinished }) => {
  localStorage.setItem('flow:locale', 'zh-CN')
  onTestFinished(() => localStorage.removeItem('flow:locale'))
  render(<I18nProvider><AddProjectMenu initiative={initiative} projects={[]} onCreateNew={vi.fn()} onUpdate={vi.fn()}/></I18nProvider>)
  await userEvent.setup().click(screen.getByRole('button', { name: '添加项目' }))
  expect(screen.getByText('N 然后 P')).toBeVisible()
})

it('keeps the sub-initiative draft on Escape before priority search takes focus', async () => {
  const user = userEvent.setup()
  renderMenu()
  await user.click(screen.getByRole('button', { name: 'Initiative actions' }))
  await user.click(screen.getByRole('menuitem', { name: /Sub-initiatives/ }))
  await user.click(await screen.findByRole('menuitem', { name: /Create new…/ }))
  const name = await screen.findByRole('textbox', { name: 'Initiative name' })
  await user.type(name, 'Child draft')
  const priority = screen.getByRole('combobox', { name: 'Change priority' })
  await user.keyboard('{Tab}{Tab}{Tab}')
  expect(priority).toHaveFocus()
  const nextFrame = controlAnimationFrames()
  await user.keyboard('{ArrowDown}')
  expect(priority).toHaveAttribute('aria-expanded', 'true')
  expect(priority).toHaveFocus()
  await user.keyboard('{Escape}')
  nextFrame()
  expect(name).toBeInTheDocument()
  expect(name).toHaveValue('Child draft')
  expect(priority).toHaveAttribute('aria-expanded', 'false')
  expect(priority).toHaveFocus()
  await user.keyboard('{Escape}')
  expect(name).not.toBeInTheDocument()
})
