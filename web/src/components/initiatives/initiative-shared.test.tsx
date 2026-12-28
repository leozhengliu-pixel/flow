import { loadStyleRules, testLocalizedStyle } from '@/test/localized-styles'
import type { Initiative, IssueLabel } from '@/types/flow'
import { render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { describe, expect, it, vi } from 'vitest'

import { I18nProvider } from '@/i18n/i18n'
import { viewer } from '@/test/fixtures'
import { visibilitySelectors } from '@/test/visibility-selectors'
import { InitiativeLabelsPicker, InitiativeProperties } from './initiative-shared'

const initiative = {
  id: 'initiative-1',
  name: 'Roadmap',
  labelIds: [],
} as unknown as Initiative

const label = {
  id: 'label-1',
  name: 'Launch',
  color: '#5e6ad2',
  resourceType: 'initiative',
  issueCount: 0,
} as unknown as IssueLabel

it('matches the phone visibility rule only for an empty Chinese lead team', ({ onTestFinished }) => {
  localStorage.setItem('flow:locale', 'zh-CN')
  const original = window.matchMedia
  const media = vi.spyOn(window, 'matchMedia').mockImplementation(query => ({ ...original(query), matches: query === '(max-width: 767px)' }))
  onTestFinished(() => { media.mockRestore(); localStorage.removeItem('flow:locale') })
  const team = { id: 'eng', key: 'ENG', name: 'Engineering', color: '#123456' }
  const page = (leadTeamId: string) => <I18nProvider><div className="li-detail">
    <InitiativeProperties only="leadTeam" users={[]} teams={[team]} initiative={{ ...initiative, status: 'active', leadTeamId }} onUpdate={vi.fn()}/>
  </div></I18nProvider>
  const { rerender } = render(page(''))
  const hidden = visibilitySelectors('initiatives/initiative-detail-mobile', '.phone-property-trigger')
  expect(screen.getByRole('button', { name: '主导团队' }).closest(hidden)).not.toBeNull()
  rerender(page(team.id))
  expect(screen.getByRole('button', { name: 'ENG' }).closest(hidden)).toBeNull()
})

describe('InitiativeLabelsPicker', () => {
  it('opens the label command with a two-key shortcut and preserves selection', async () => {
    const previousLocale = localStorage.getItem('flow:locale')
    localStorage.setItem('flow:locale', 'zh-CN')
    const user = userEvent.setup()
    const onUpdate = vi.fn().mockResolvedValue(undefined)
    try {
      const { container } = render(<I18nProvider><InitiativeLabelsPicker compact initiative={initiative} labels={[label]} onUpdate={onUpdate} /></I18nProvider>)

      await user.click(screen.getByRole('button', { name: '添加标签' }))
      expect(container.querySelector('.li-label-picker--compact')).toBeInTheDocument()
      const dialog = await screen.findByRole('dialog', { name: '更改标签' })
      const search = within(dialog).getByRole('textbox')
      await waitFor(() => expect(search).toHaveAttribute('placeholder', '添加标签…'))

      const shortcut = dialog.querySelector('.property-command-search-shortcut')
      expect(shortcut).toBeInTheDocument()
      expect(shortcut?.querySelectorAll('kbd')).toHaveLength(2)
      expect(shortcut?.querySelector('kbd:first-child')).toHaveTextContent('N')
      expect(shortcut?.querySelector('kbd:last-child')).toHaveTextContent('L')
      // The word between the keys follows the interface language.
      expect(shortcut?.querySelector('span')).toHaveTextContent('然后')

      await user.click(await within(dialog).findByRole('option', { name: 'Launch' }))
      expect(onUpdate).toHaveBeenCalledWith({ labelIds: ['label-1'] })
    } finally {
      if (previousLocale) localStorage.setItem('flow:locale', previousLocale)
      else localStorage.removeItem('flow:locale')
    }
  })

  it('creates a new label from the empty-state command', async () => {
    const previousLocale = localStorage.getItem('flow:locale')
    localStorage.setItem('flow:locale', 'zh-CN')
    const user = userEvent.setup()
    const onUpdate = vi.fn().mockResolvedValue(undefined)
    const onCreateLabel = vi.fn().mockResolvedValue({ ...label, id: 'label-new', name: 'Roadmap' })
    try {
      render(<I18nProvider><InitiativeLabelsPicker compact initiative={initiative} labels={[]} onCreateLabel={onCreateLabel} onUpdate={onUpdate} /></I18nProvider>)
      await user.click(screen.getByRole('button', { name: '添加标签' }))
      const dialog = await screen.findByRole('dialog', { name: '更改标签' })
      const search = within(dialog).getByRole('textbox')
      await user.type(search, 'Roadmap')
      const createOption = await within(dialog).findByRole('option', { name: /Create new workspace label.*Roadmap/ })
      await user.click(createOption)
      await waitFor(() => expect(onCreateLabel).toHaveBeenCalledWith('Roadmap', undefined))
      await waitFor(() => expect(onUpdate).toHaveBeenCalledWith({ labelIds: ['label-new'] }))
    } finally {
      if (previousLocale) localStorage.setItem('flow:locale', previousLocale)
      else localStorage.removeItem('flow:locale')
    }
  })

  it('renders a disabled plus hint before a label name is entered', async () => {
    const previousLocale = localStorage.getItem('flow:locale')
    localStorage.setItem('flow:locale', 'zh-CN')
    const user = userEvent.setup()
    try {
      render(<I18nProvider><InitiativeLabelsPicker compact initiative={initiative} labels={[]} onUpdate={vi.fn()} /></I18nProvider>)
      await user.click(screen.getByRole('button', { name: '添加标签' }))
      const dialog = await screen.findByRole('dialog', { name: '更改标签' })
      const hint = within(dialog).getByRole('option', { name: 'Start typing to create a new label' })
      expect(hint).toHaveAttribute('aria-disabled', 'true')
      expect(hint).toHaveAttribute('data-i18n-ignore', 'true')
      expect(hint.querySelector('svg')).toHaveAttribute('width', '16')
      expect(hint.querySelector('svg')).toHaveAttribute('height', '16')
    } finally {
      if (previousLocale) localStorage.setItem('flow:locale', previousLocale)
      else localStorage.removeItem('flow:locale')
    }
  })
})

describe('New initiative property pills', () => {
  it('render the shared create-pill style: values strong, empty properties as placeholders', async () => {
    const { InitiativeCreateRow } = await import('./initiatives-page')
    const previousLocale = localStorage.getItem('flow:locale')
    localStorage.setItem('flow:locale', 'zh-CN')
    try {
      const viewer = { id: 'user-1', name: 'Ada', displayName: 'Ada', email: 'ada@example.com', active: true } as unknown as Parameters<typeof InitiativeCreateRow>[0]['viewer']
      const { container } = render(<I18nProvider><InitiativeCreateRow labels={[label]} teams={[]} users={[viewer]} viewer={viewer} view="active" onCancel={vi.fn()} onCreate={vi.fn()} onCreateLabel={vi.fn()}/></I18nProvider>)
      const pills = [...container.querySelectorAll('.li-create-properties > button.create-pill')]
      expect(pills).toHaveLength(6)
      expect(container.querySelector('.li-create-properties')).toHaveClass('create-pill-row')
      await waitFor(() => expect(pills.map(pill => pill.textContent)).toEqual(['进行中', '无优先级', '所有者', '主导团队', '目标日期', '标签']))
      // Status and priority are set values; owner, lead team, target date and labels are placeholders.
      expect(pills.map(pill => pill.classList.contains('is-placeholder'))).toEqual([false, false, true, true, true, true])
      // Every pill carries a 14px icon (status, priority dashes, owner, team, calendar, label tag).
      for (const pill of pills) expect(pill.querySelector('svg')).toBeInTheDocument()
      expect(container.querySelector('.li-label-picker')).not.toBeInTheDocument()
    } finally {
      if (previousLocale === null) localStorage.removeItem('flow:locale')
      else localStorage.setItem('flow:locale', previousLocale)
    }
  })

  it('shows a chosen label on the Labels pill', async () => {
    const { InitiativeLabelsPill } = await import('./initiative-shared')
    const { container } = render(<I18nProvider><InitiativeLabelsPill initiative={{ ...initiative, labelIds: [label.id] } as Initiative} labels={[label]} onUpdate={vi.fn()}/></I18nProvider>)
    const pill = container.querySelector('button.create-pill')
    expect(pill).toHaveTextContent('Launch')
    expect(pill).not.toHaveClass('is-placeholder')
    expect(pill?.querySelector('.create-pill__label-dot')).toHaveStyle({ backgroundColor: '#5e6ad2' })
  })
})

const owner = (users: typeof viewer[]) => <I18nProvider><InitiativeProperties only="owner" initiative={{ ...initiative, status: "active" }} users={users} onUpdate={vi.fn()}/></I18nProvider>
it('skips closed initiative owner options', () => {
  const users = [viewer], scans = vi.spyOn(users, 'map')
  render(owner(users))
  expect(scans).not.toHaveBeenCalled()
})
it('shows the renamed owner on opening', async () => {
  const view = render(owner([viewer]))
  view.rerender(owner([{ ...viewer, displayName: 'Renamed' }]))
  await userEvent.click(screen.getByRole('button', { name: 'Owner' }))
  expect(await screen.findByText('Renamed')).toBeVisible()
})

it('shows the assigned owner profile before opening the initiative menu', async () => {
  const person = { ...viewer, userId: 'EMP-1001' }
  const users = [person]
  const scans = vi.spyOn(users, 'map')
  render(<I18nProvider><InitiativeProperties only="owner" initiative={{ ...initiative, status: 'active', owner: person }} users={users} onUpdate={vi.fn()}/></I18nProvider>)
  await userEvent.hover(screen.getByRole('button', { name: person.displayName }))
  expect(await screen.findByRole('tooltip')).toHaveTextContent('EMP-1001')
  expect(scans).not.toHaveBeenCalled()
})

it('keeps suspended people out of new initiative owner selections', async () => {
  const onUpdate = vi.fn()
  const users = [{ ...viewer, active: false }, { ...viewer, id: 'other', displayName: 'Other' }]
  render(<I18nProvider><InitiativeProperties only="owner" initiative={{ ...initiative, status: 'active' }} users={users} onUpdate={onUpdate}/></I18nProvider>)
  await userEvent.click(screen.getByRole('button', { name: 'Owner' }))
  expect(screen.queryByText('Invited')).toBeNull()
  await userEvent.keyboard('{ArrowDown}{Enter}')
  expect(onUpdate).not.toHaveBeenCalledWith({ ownerId: viewer.id })
})

testLocalizedStyle('initiative owner and target glyphs', t => {
  render(<I18nProvider><div className="li-detail">
    <InitiativeProperties only="owner" users={[]} teams={[]} initiative={{ ...initiative, status: 'active' }} onUpdate={vi.fn()}/>
    <InitiativeProperties only="target" users={[]} teams={[]} initiative={{ ...initiative, status: 'active' }} onUpdate={vi.fn()}/>
  </div></I18nProvider>)
  loadStyleRules('components/initiatives/initiative-detail-mobile', '.li-properties button')
  const owner = screen.getByLabelText(t('Owner')).querySelector('svg')!
  const target = screen.getByLabelText(t('Change initiative target date')).querySelector('svg')!
  expect(getComputedStyle(owner).width).toBe('18px')
  expect(getComputedStyle(target).color).toBe('var(--issue-muted)')
})

it('names the draft initiative owner picker in Chinese', ({ onTestFinished }) => {
  localStorage.setItem('flow:locale', 'zh-CN')
  onTestFinished(() => localStorage.removeItem('flow:locale'))
  render(<I18nProvider><InitiativeProperties only="owner" users={[viewer]} initiative={{ ...initiative, id: 'draft', status: 'active' }} onUpdate={vi.fn()}/></I18nProvider>)
  expect(screen.getByRole('combobox', { name: '更改目标所有者' })).toBeVisible()
})
