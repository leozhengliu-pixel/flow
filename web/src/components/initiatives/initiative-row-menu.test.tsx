import { makeBootstrap } from '@/test/fixtures'
import { WorkspaceStoreProvider } from '@/store/application-store-context'
import type { Invitation, BootstrapData } from '@/types/flow'
import { fireEvent, render, screen, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { describe, expect, it, vi } from 'vitest'
import { I18nProvider } from '@/i18n/i18n'
import type { Initiative, User } from '@/types/flow'
import { InitiativeProperties } from './initiative-shared'
import { InitiativeRowMenu, type InitiativeRowMenuProps } from './initiative-row-menu'

const viewer = { id: 'user-1', name: 'Dev User', displayName: 'Dev User', email: 'dev@flow.test' } as User
const initiative = {
  id: 'initiative-1', slugId: 'ini-1', name: 'Roadmap', summary: '', description: '', icon: 'Initiative', color: '#d6a526', status: 'active', priority: 2, priorityLabel: 'High',
  health: 'noUpdate', creator: viewer, owner: viewer, contributingTeamIds: [], labelIds: [], projectIds: [], resources: [], comments: [], favorite: false, subscribed: false,
  notificationRules: { descriptionChanges: true, newUpdate: true, allProjectUpdates: false }, updateSchedule: { cadence: 'none', weekday: 1, timeRange: '09:00-12:00' },
  descriptionHistory: [], createdAt: '', updatedAt: '', targetDate: '2026-10-01', targetDateResolution: 'quarter',
} as Initiative

function renderMenu(overrides: Partial<InitiativeRowMenuProps> = {}, data: BootstrapData | null = null) {
  const props: InitiativeRowMenuProps = {
    children: <a data-flow-menu-row="" href="/i" role="row">Roadmap</a>,
    initiative, href: '/ws/initiative/ini-1/overview', initiatives: [initiative, { ...initiative, id: 'initiative-2', name: 'Platform' }], canParent: (child, parent) => child !== parent,
    users: [viewer], teams: [], labels: [{ id: 'label-1', name: 'Bet', color: '#f00' }],
    onCreateLabel: vi.fn(), onCreateReminder: vi.fn().mockResolvedValue(undefined), onCreateSubInitiative: vi.fn(), onDelete: vi.fn(), onEdit: vi.fn(),
    onNewComment: vi.fn(), onNewUpdate: vi.fn(), onUpdate: vi.fn(), onUpdateInitiative: vi.fn(), ...overrides,
  }
  render(<WorkspaceStoreProvider data={data} session={null} account={null}><I18nProvider><InitiativeRowMenu {...props}/></I18nProvider></WorkspaceStoreProvider>)
  fireEvent.contextMenu(screen.getByRole('row', { name: 'Roadmap' }), { clientX: 40, clientY: 40 })
  return props
}

describe('InitiativeRowMenu', () => {
  it('keeps phone selection available in the existing row menu', async () => {
    const user = userEvent.setup(), onSelect = vi.fn()
    renderMenu({ onSelect })
    await user.click(screen.getByRole('menuitem', { name: 'Select initiative' }))
    expect(onSelect).toHaveBeenCalledOnce()
  })
  it('lists the reference app\'s initiative row menu in order with shared, left-aligned rows', () => {
    renderMenu()
    const menu = screen.getByRole('menu', { name: 'Initiative actions' })
    const rows = [...menu.querySelectorAll<HTMLElement>(':scope > [role=menuitem], :scope > [role=separator]')]
    expect(rows.map(row => row.getAttribute('role') === 'separator' ? '—' : row.dataset.menuItem)).toEqual([
      'Edit', 'Status', 'Priority', 'Owner', 'Lead team', 'Target date…', 'Parent initiatives', 'Sub-initiatives', 'Labels', '—',
      'Copy', '—', 'Favorite', 'Subscribe', 'Remind me', '—', 'New initiative update', 'New comment…', '—', 'Delete',
    ])
    for (const row of rows.filter(row => row.getAttribute('role') === 'menuitem')) {
      expect(row).toHaveClass('flow-menu__row')
      expect(row.firstElementChild).toHaveClass('flow-menu__icon')
    }
    const hint = (name: string) => rows.find(row => row.dataset.menuItem === name)?.querySelector('[data-shortcut]')?.getAttribute('data-shortcut')
    expect(['Status', 'Owner', 'Target date…', 'Labels', 'Favorite', 'Remind me', 'New initiative update', 'New comment…'].map(hint)).toEqual(['S', 'N then O', 'Ctrl ⌥ D', 'N then L', '⌥ F', '⇧ H', 'N then U', 'N then C'])
    expect(rows.find(row => row.dataset.menuItem === 'Target date…')?.querySelector('.flow-menu__detail')?.textContent).toBe('Q4 2026')
    expect(rows.find(row => row.dataset.menuItem === 'Target date…')?.querySelector('.flow-menu__marker')).toBeNull()
    expect(rows.find(row => row.dataset.menuItem === 'Lead team')?.querySelector('.flow-menu__marker')?.textContent).toBe('▶')
    // Hints use the menu font, not monospace keycaps.
    expect(rows.find(row => row.dataset.menuItem === 'Owner')?.querySelector('.flow-menu__shortcut kbd')?.textContent).toBe('N')
  })

  it('applies status and priority from their submenus', async () => {
    const user = userEvent.setup()
    const props = renderMenu()
    await user.click(screen.getByRole('menuitem', { name: /^Status/ }))
    expect(screen.getByRole('menu', { name: 'Status' }).querySelector('input')).toHaveAttribute('placeholder', 'Change status…')
    await user.click(screen.getByRole('menuitem', { name: /Completed/ }))
    expect(props.onUpdate).toHaveBeenCalledWith({ status: 'completed' })
    fireEvent.contextMenu(screen.getByRole('row', { name: 'Roadmap' }), { clientX: 40, clientY: 40 })
    await user.click(screen.getByRole('menuitem', { name: /^Priority/ }))
    await user.click(screen.getByRole('menuitem', { name: /Urgent/ }))
    expect(props.onUpdate).toHaveBeenCalledWith({ priority: 1 })
  })

  it('runs key hints: S opens Status, ⌥ F favorites, N then U starts an update', async () => {
    const props = renderMenu()
    const menu = () => screen.getByRole('menu', { name: 'Initiative actions' })
    fireEvent.keyDown(menu(), { key: 's', code: 'KeyS' })
    expect(await screen.findByRole('menu', { name: 'Status' })).toBeInTheDocument()
    fireEvent.keyDown(screen.getByRole('menu', { name: 'Status' }).querySelector('input')!, { key: '5', code: 'Digit5' })
    expect(props.onUpdate).toHaveBeenCalledWith({ status: 'canceled' })

    fireEvent.contextMenu(screen.getByRole('row', { name: 'Roadmap' }), { clientX: 40, clientY: 40 })
    fireEvent.keyDown(menu(), { key: 'ƒ', code: 'KeyF', altKey: true })
    expect(props.onUpdate).toHaveBeenCalledWith({ favorite: true })

    fireEvent.contextMenu(screen.getByRole('row', { name: 'Roadmap' }), { clientX: 40, clientY: 40 })
    fireEvent.keyDown(menu(), { key: 'n', code: 'KeyN' })
    fireEvent.keyDown(menu(), { key: 'u', code: 'KeyU' })
    expect(props.onNewUpdate).toHaveBeenCalled()
  })

  it('sets parent initiatives and adds an existing sub-initiative', async () => {
    const user = userEvent.setup()
    const props = renderMenu()
    await user.click(screen.getByRole('menuitem', { name: /^Parent initiatives/ }))
    await user.click(screen.getByRole('menuitemcheckbox', { name: /Platform/ }))
    expect(props.onUpdate).toHaveBeenCalledWith({ parentInitiativeIds: ['initiative-2'] })
    await user.keyboard('{Escape}')
    fireEvent.contextMenu(screen.getByRole('row', { name: 'Roadmap' }), { clientX: 40, clientY: 40 })
    await user.click(screen.getByRole('menuitem', { name: /^Sub-initiatives/ }))
    await user.click(screen.getByRole('menuitem', { name: /Add existing/ }))
    await user.click(screen.getByRole('menuitemcheckbox', { name: /Platform/ }))
    expect(props.onUpdateInitiative).toHaveBeenCalledWith('initiative-2', { parentInitiativeIds: ['initiative-1'] })
  })
})

it('offers active initiative owners in the row menu after suspension', async () => {
  const props = renderMenu({ users: [viewer, { ...viewer, id: 'former', displayName: 'Former', active: false }] })
  await userEvent.click(screen.getByRole('menuitem', { name: /^Owner/ }))
  expect(screen.queryByText('Former')).toBeNull()
  await userEvent.click(screen.getByText('No owner'))
  expect(props.onUpdate).toHaveBeenCalledWith({ ownerId: '' })
})

it.each(['row', 'properties'])('shows and clears the current suspended owner in %s', async surface => {
  const owner = { ...viewer, active: false }
  const users = [owner, { ...viewer, id: '2', displayName: 'Active', active: true }]
  const onUpdate = vi.fn()
  if (surface === 'row') {
    renderMenu({ users, initiative: { ...initiative, owner }, onUpdate })
    await userEvent.click(screen.getByRole('menuitem', { name: /^Owner/ }))
  } else {
    render(<I18nProvider><InitiativeProperties only="owner" initiative={{ ...initiative, owner }} users={users} onUpdate={onUpdate}/></I18nProvider>)
    await userEvent.click(screen.getByRole('button', { name: 'Dev User' }))
  }
  const menu = within(surface === 'row' ? screen.getByRole('menu', { name: 'Owner' }) : screen.getByRole('listbox'))
  expect(menu.getByText('Active')).toBeVisible()
  const option = menu.getByText('Dev User').closest('[role=option],[role=menuitem]')
  if (surface === 'row') expect(option).toHaveAttribute('data-disabled')
  else expect(option).toBeDisabled()
  await userEvent.click(menu.getByText('No owner'))
  expect(onUpdate).toHaveBeenCalledWith({ ownerId: '' })
})

it.each(['row', 'properties'])('allows an invited directory owner in %s', async surface => {
  const pending = { ...viewer, id: 'pending', email: 'pending@example.test', displayName: 'Pending', active: false }
  const users = [viewer, pending]
  const onUpdate = vi.fn()
  const data = makeBootstrap({ users, members: [], invitations: [{ status: 'pending', email: pending.email }] as Invitation[] })
  const props = { users, initiative, onUpdate }
  if (surface === 'row') {
    renderMenu(props, data)
    await userEvent.click(screen.getByRole('menuitem', { name: /^Owner/ }))
  } else {
    render(<WorkspaceStoreProvider data={data} session={null} account={null}><I18nProvider><InitiativeProperties only="owner" {...props}/></I18nProvider></WorkspaceStoreProvider>)
    await userEvent.click(screen.getByRole('button', { name: 'Dev User' }))
  }
  await userEvent.click(screen.getByText('Pending'))
  expect(onUpdate).toHaveBeenCalledWith({ ownerId: pending.id })
})
