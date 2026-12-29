import { toast } from '@/lib/toast'
import { clearSessionCaches } from '@/lib/session-cache-registry'
import { loadStyleRules, testLocalizedStyle } from '@/test/localized-styles'
import { visibilitySelectors } from '@/test/visibility-selectors'
import { simulateMenuExit } from '@/test/menu-exit'
import { act, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { I18nProvider } from '@/i18n/i18n'
import { parseAppRoute } from '@/lib/app-routes'
import { WorkspaceSecondaryPage } from '@/components/workspace/workspace-secondary-page'
import { makeBootstrap, project } from '@/test/fixtures'
import { mergeLabels, updateWorkspaceLabel } from '@/lib/api'
import type { BootstrapData, LabelResourceType } from '@/types/flow'
import { DomainLabelsSettings } from './domain-settings'
import { canMergeLabels, labelGridTemplate, matchesLabelFilters, mergeTarget, visibleLabelColumns } from './label-settings-model'

const conversions = vi.hoisted(() => ({
  createLabelGroup: vi.fn(), createWorkspaceLabel: vi.fn(), deleteLabelGroup: vi.fn(), deleteWorkspaceLabel: vi.fn(),
}))
vi.mock('@/lib/api', async original => ({ ...await original<typeof import('@/lib/api')>(), ...conversions, mergeLabels: vi.fn(), updateWorkspaceLabel: vi.fn() }))
vi.mock('@/lib/toast', () => ({ toast: { error: vi.fn(), success: vi.fn() } }))
beforeEach(() => { vi.clearAllMocks(); localStorage.clear(); localStorage.setItem('flow:locale', 'en-US') })

function page(resourceType: LabelResourceType, overrides: Partial<BootstrapData> = {}, onReload = vi.fn().mockResolvedValue(undefined)) {
  return render(<I18nProvider><DomainLabelsSettings resourceType={resourceType} onReload={onReload} data={makeBootstrap({ labels: [], labelGroups: [], initiatives: [], ...overrides } as never)}/></I18nProvider>)
}

describe('label colour picker', () => {
  it('picks from the reference app\'s fixed swatches, saves at once and moves the ✓', async () => {
    const user = userEvent.setup()
    vi.mocked(updateWorkspaceLabel).mockResolvedValue({ id: 'l1', name: 'Bug', color: '#26b5ce' })
    page('issue', { labels: [{ id: 'l1', name: 'Bug', color: '#eb5757', resourceType: 'issue' }] } as never)
    await user.click(screen.getByRole('button', { name: 'Choose Bug color' }))
    expect(screen.getAllByRole('radio').map(swatch => swatch.getAttribute('aria-label'))).toEqual(['Grey', 'Dark Grey', 'Purple', 'Teal', 'Green', 'Yellow', 'Orange', 'Pink', 'Red'])
    expect(screen.getByRole('radio', { name: 'Red' })).toHaveAttribute('aria-checked', 'true')
    await user.click(screen.getByRole('radio', { name: 'Teal' }))
    await waitFor(() => expect(updateWorkspaceLabel).toHaveBeenCalledWith('l1', { color: '#26b5ce' }))
  })

  it('opens a label with a custom colour on the custom panel', async () => {
    const user = userEvent.setup()
    page('issue', { labels: [{ id: 'l2', name: 'Feature', color: '#bb87fc', resourceType: 'issue' }] } as never)
    await user.click(screen.getByRole('button', { name: 'Choose Feature color' }))
    expect(screen.getByRole('textbox', { name: 'HEX color' })).toHaveValue('#bb87fc')
    expect(screen.queryByRole('radio')).not.toBeInTheDocument()
    await user.click(screen.getByRole('button', { name: 'Select default color' }))
    expect(screen.getAllByRole('radio').filter(swatch => swatch.getAttribute('aria-checked') === 'true')).toHaveLength(0)
    expect(updateWorkspaceLabel).not.toHaveBeenCalled()
  })
})

describe('label settings structure', () => {
  it('keeps the desktop created-date track compact without changing compact tables', () => {
    expect(labelGridTemplate(['title', 'createdAt'], 'issue', true)).toContain('[createdAt] 82px [menu] 28px [end-padding] 32px')
    expect(labelGridTemplate(['title', 'createdAt'], 'issue')).toContain('[createdAt] 102px [menu] 28px [end-padding] 32px')
  })
  it('shows the reference app\'s toolbar and empty state on initiative labels without a scope selector', () => {
    page('initiative')
    expect(screen.getByRole('heading', { name: 'Initiative labels' })).toBeVisible()
    expect(screen.getByRole('button', { name: 'New group' })).toBeVisible()
    expect(screen.getByRole('button', { name: 'New label' })).toBeVisible()
    expect(screen.getByRole('textbox', { name: 'Filter by name…' })).toBeVisible()
    expect(screen.getByRole('button', { name: 'Add filter' })).toBeVisible()
    expect(screen.getByRole('button', { name: 'Display options' })).toBeVisible()
    expect(screen.queryByRole('combobox', { name: /workspace/i })).not.toBeInTheDocument()
    expect(screen.queryByText('Workspace')).not.toBeInTheDocument()
    expect(screen.getByRole('status')).toHaveTextContent('No labels found')
    expect(screen.queryByRole('button', { name: /^Order by/ })).not.toBeInTheDocument()
  })

  it('offers only ordering and archived options for initiative labels', async () => {
    page('initiative', { labels: [{ id: 'l1', name: 'Strategy', color: '#123456', resourceType: 'initiative' }] } as never)
    await userEvent.setup().click(screen.getByRole('button', { name: 'Display options' }))
    expect(await screen.findByRole('combobox', { name: 'Ordering' })).toHaveTextContent('Name')
    expect(screen.queryByRole('combobox', { name: 'Grouping' })).not.toBeInTheDocument()
    expect(screen.queryByRole('switch', { name: 'Show team labels' })).not.toBeInTheDocument()
    expect(screen.getByRole('switch', { name: 'Show archived' })).toHaveAttribute('aria-checked', 'false')
  })

  it('offers grouping and team labels for project labels', async () => {
    page('project', { labels: [{ id: 'p1', name: 'Platform', color: '#123456', resourceType: 'project' }] } as never)
    expect(screen.getByRole('button', { name: 'Order by Name, sorted ascending' })).toBeVisible()
    expect(screen.getByRole('button', { name: 'Order by Projects' })).toBeVisible()
    expect(screen.getByRole('button', { name: 'Order by Projects' }).querySelector('svg')).toHaveClass('is-unsorted')
    await userEvent.setup().click(screen.getByRole('button', { name: 'Display options' }))
    expect(await screen.findByRole('combobox', { name: 'Grouping' })).toHaveTextContent('No grouping')
    expect(screen.getByRole('switch', { name: 'Show team labels' })).toBeVisible()
  })

  it('shows No matching labels when the name filter hides every label', async () => {
    page('issue', { labels: [{ id: 'b', name: 'Bug', color: '#ff0000', resourceType: 'issue' }] } as never)
    await userEvent.setup().type(screen.getByRole('textbox', { name: 'Filter by name…' }), 'zzz')
    expect(screen.getByRole('status')).toHaveTextContent('No matching labels')
  })

  it('shows archived labels with an Archived column when Show archived is on', async () => {
    const user = userEvent.setup()
    page('project', { labels: [
      { id: 'a', name: 'Active', color: '#123456', resourceType: 'project' },
      { id: 'r', name: 'Retired', color: '#654321', resourceType: 'project', archivedAt: '2026-09-01T00:00:00.000Z' },
    ] } as never)
    expect(screen.queryByDisplayValue('Retired')).not.toBeInTheDocument()
    await user.click(screen.getByRole('button', { name: 'Display options' }))
    await user.click(await screen.findByRole('switch', { name: 'Show archived' }))
    expect(screen.getByDisplayValue('Retired')).toBeInTheDocument()
    expect(screen.getByRole('button', { name: 'Order by Archived' })).toBeInTheDocument()
  })

  it('orders by usage from the column header, most used first', async () => {
    page('issue', { labels: [
      { id: 'a', name: 'Alpha', color: '#111111', resourceType: 'issue', issueCount: 1 },
      { id: 'b', name: 'Beta', color: '#222222', resourceType: 'issue', issueCount: 5 },
    ] } as never)
    const names = () => screen.getAllByRole('textbox').map(input => (input as HTMLInputElement).value).filter(value => value === 'Alpha' || value === 'Beta')
    expect(names()).toEqual(['Alpha', 'Beta'])
    await userEvent.setup().click(screen.getByRole('button', { name: 'Order by Issues' }))
    expect(names()).toEqual(['Beta', 'Alpha'])
    expect(screen.getByRole('button', { name: 'Order by Issues, sorted descending' })).toBeVisible()
  })

  it('shows the Rules column with SLA and triage rule counts', () => {
    page('issue', {
      settings: { sla: { enabled: true } },
      labels: [{ id: 'b', name: 'Bug', color: '#ff0000', resourceType: 'issue' }],
      slaRules: [{ id: 'sla', name: 'Bugs', teamIds: [], filters: { label: 'b' }, targetMinutes: 60, pauseStatuses: [], businessHours: false, enabled: true }],
      triageRoutingRules: [{ id: 'tr', teamId: 'team-1', name: 'Route bugs', position: 0, enabled: true, conditions: { labelId: 'b' }, responsibilityId: 'x', labelIds: [] }],
    } as never)
    expect(screen.getByRole('button', { name: 'Order by Used in' })).toBeVisible()
    expect(screen.getByText('2')).toBeVisible()
  })
})

describe('label row menus', () => {
  it.each([
    ['label', 'sign-out'], ['group', 'sign-out'], ['label', 'workspace switch'], ['group', 'workspace switch'],
  ])('checks conversion of a %s after a %s', async (source, change) => {
    const original = location.href
    const item = { id: 'entry', name: 'Strategy', color: '#123456', resourceType: 'initiative', issueCount: 0 }
    const label = source === 'label'
    const create = label ? conversions.createLabelGroup : conversions.createWorkspaceLabel
    create.mockImplementationOnce(async () => {
      if (change === 'sign-out') clearSessionCaches()
      else history.replaceState(null, '', '/other/inbox')
      return { ...item, id: 'new' }
    })
    page('initiative', (label ? { labels: [item] } : { labelGroups: [item] }) as never)
    const user = userEvent.setup()
    await user.click(screen.getByRole('button', { name: 'Open Strategy menu' }))
    await user.click(await screen.findByRole('menuitem', { name: label ? 'Convert to label group' : 'Convert to label' }))
    history.replaceState(null, '', original)
    expect(create).toHaveBeenCalledOnce()
    expect(label ? conversions.deleteWorkspaceLabel : conversions.deleteLabelGroup).not.toHaveBeenCalled()
    expect(toast.success).not.toHaveBeenCalled()
    if (change === 'sign-out') expect(toast.error).not.toHaveBeenCalled()
    else expect(toast.error).toHaveBeenCalledWith(label
      ? 'Group created. The original label was kept.'
      : 'Label created. The original group was kept.')
  })

  it('offers Convert to label group for an unused label and hides View labeled', async () => {
    page('initiative', { labels: [{ id: 'l1', name: 'Strategy', color: '#123456', resourceType: 'initiative', issueCount: 0 }] } as never)
    await userEvent.setup().click(screen.getByRole('button', { name: 'Open Strategy menu' }))
    expect(await screen.findByRole('menuitem', { name: 'Convert to label group' })).toBeVisible()
    expect(screen.queryByRole('menuitem', { name: 'View labeled initiatives' })).not.toBeInTheDocument()
  })

  it('links a used initiative label to its initiative label page', async () => {
    page('initiative', { labels: [{ id: 'l1', name: 'Strategy', color: '#123456', resourceType: 'initiative', issueCount: 2 }] } as never)
    await userEvent.setup().click(screen.getByRole('button', { name: 'Open Strategy menu' }))
    const item = await screen.findByRole('menuitem', { name: 'View labeled initiatives' })
    expect(item).toHaveAttribute('href', '/workspace/initiative-label/Strategy')
    expect(screen.queryByRole('menuitem', { name: 'Convert to label group' })).not.toBeInTheDocument()
  })

  it('archives an unused label without a confirmation dialog', async () => {
    vi.mocked(updateWorkspaceLabel).mockResolvedValue({ id: 'l1', name: 'Strategy', color: '#123456' })
    page('project', { labels: [{ id: 'l1', name: 'Strategy', color: '#123456', resourceType: 'project', issueCount: 0 }] } as never)
    const user = userEvent.setup()
    await user.click(screen.getByRole('button', { name: 'Open Strategy menu' }))
    await user.click(await screen.findByRole('menuitem', { name: 'Archive…' }))
    await waitFor(() => expect(updateWorkspaceLabel).toHaveBeenCalledWith('l1', expect.objectContaining({ archivedAt: expect.any(String) })))
    expect(screen.queryByRole('dialog')).not.toBeInTheDocument()
  })

  it('merges selected labels into the most used one', async () => {
    vi.mocked(mergeLabels).mockResolvedValue({ id: 'b', name: 'Bug', color: '#ff0000' })
    page('issue', { labels: [
      { id: 'b', name: 'Bug', color: '#ff0000', resourceType: 'issue', issueCount: 4 },
      { id: 'd', name: 'Defect', color: '#00ff00', resourceType: 'issue', issueCount: 1 },
    ] } as never)
    const user = userEvent.setup()
    for (const checkbox of screen.getAllByRole('checkbox', { name: 'Select label' })) await user.click(checkbox)
    await user.click(screen.getByRole('button', { name: /Actions/ }))
    await user.click(await screen.findByRole('menuitem', { name: 'Merge labels…' }))
    const dialog = await screen.findByRole('dialog')
    expect(within(dialog).getByRole('heading', { name: 'Merge 2 labels?' })).toBeVisible()
    expect(dialog).toHaveTextContent('These labels will be merged into Bug')
    await user.click(within(dialog).getByRole('button', { name: 'Merge' }))
    await waitFor(() => expect(mergeLabels).toHaveBeenCalledWith('b', ['d']))
  })
})

describe('label settings model', () => {
  it('drops columns like the reference app on narrow screens', () => {
    expect(visibleLabelColumns({ resourceType: 'issue', rulesVisible: true, showTeamColumn: true, showArchived: true, width: 1440 })).toEqual(['title', 'description', 'team', 'rules', 'usage', 'lastAppliedAt', 'createdAt', 'archivedAt'])
    expect(visibleLabelColumns({ resourceType: 'initiative', rulesVisible: true, showTeamColumn: false, showArchived: false, width: 1440 })).toEqual(['title', 'description', 'usage', 'lastAppliedAt', 'createdAt'])
    expect(visibleLabelColumns({ resourceType: 'issue', rulesVisible: true, showTeamColumn: false, showArchived: false, width: 600 })).toEqual(['title'])
  })

  it('filters by Never applied and relative last-applied dates', () => {
    const now = new Date('2026-10-07T12:00:00Z')
    const recent = { id: 'r', name: 'Recent', color: '#000', lastAppliedAt: '2026-10-05T12:00:00Z' }
    const unused = { id: 'u', name: 'Unused', color: '#000' }
    const base = { teams: [], teamOperator: 'is' as const, lastAppliedOperator: 'after' as const }
    const context = (usage: number) => ({ usage, teamUsage: () => new Map<string, number>(), now })
    expect(matchesLabelFilters(unused, { ...base, lastApplied: 'never' }, context(0))).toBe(true)
    expect(matchesLabelFilters(recent, { ...base, lastApplied: 'never' }, context(1))).toBe(false)
    expect(matchesLabelFilters(recent, { ...base, lastApplied: '7' }, context(1))).toBe(true)
    expect(matchesLabelFilters(recent, { ...base, lastApplied: '1' }, context(1))).toBe(false)
    expect(matchesLabelFilters(recent, { ...base, lastApplied: '1', lastAppliedOperator: 'before' }, context(1))).toBe(true)
  })

  it('merges into the workspace label, then the most used one, and only within one group', () => {
    const team = { id: 't', name: 'Team copy', color: '#000', scope: 'team-1', issueCount: 9 }
    const workspace = { id: 'w', name: 'Workspace', color: '#000', issueCount: 1 }
    expect(mergeTarget([team, workspace], label => label.issueCount ?? 0).id).toBe('w')
    expect(canMergeLabels([team, workspace])).toBe(true)
    expect(canMergeLabels([workspace, { ...team, groupId: 'g' }])).toBe(false)
    expect(canMergeLabels([workspace])).toBe(false)
  })
})

it('opens the selected project label group with all its labels', async () => {
  const group = { id: 'g', createdAt: '', resourceType: 'project' as const, name: 'Phase', color: '#123456' }
  const labels = ['Alpha', 'Beta'].map(name => ({ ...group, id: name, name, groupId: group.id, issueCount: 1 }))
  const projects = labels.map(({ id }) => ({ ...project, id, name: id + ' project', labelIds: [id] }))
  const overrides = { labelGroups: [group], labels, projects }
  const settings = page('project', overrides)
  await userEvent.setup().click(screen.getByRole('button', { name: 'Open Phase menu' }))
  const link = await screen.findByRole('menuitem', { name: 'View labeled projects' })
  const route = parseAppRoute(new URL((link as HTMLAnchorElement).href).pathname)
  settings.unmount()
  expect(route).toMatchObject({ kind: 'label', resourceType: 'project', groupId: group.id })
  if (route.kind !== 'label') throw Error(route.kind)
  render(<I18nProvider><WorkspaceSecondaryPage {...route} data={makeBootstrap(overrides)} onNavigate={vi.fn()} onReload={vi.fn()} /></I18nProvider>)
  for (const item of projects) expect(screen.getByText(item.name)).toBeInTheDocument()
})

it('skips retained label menus during search and a neighboring edit', async () => {
  const user = userEvent.setup()
  const labels = ['Label 1', 'Label 10', 'Other'].map(name => ({ id: name, name, color: '#333' }))
  const menus = vi.spyOn(await import('@/components/ui/dropdown-menu'), 'DropdownMenuContent')
  const calls = () => menus.mock.calls.filter(([props]) => props.className?.includes('is-label-menu')).length
  try {
    const data = makeBootstrap({ labels, labelGroups: [] })
    const list = (items: typeof labels) => <I18nProvider><DomainLabelsSettings resourceType="issue" data={{ ...data, labels: items }} onReload={vi.fn().mockResolvedValue(undefined)}/></I18nProvider>
    const view = render(list(labels))
    expect(calls()).toBeGreaterThanOrEqual(3)
    menus.mockClear()
    await user.type(screen.getByLabelText('Filter by name…'), 'Label 1')
    expect(screen.getAllByTestId('domain-label-row')).toHaveLength(2)
    expect.soft(calls()).toBe(0)
    menus.mockClear()
    await user.click(screen.getByLabelText('Label 1'))
    await user.clear(screen.getByLabelText('Edit Name'))
    await user.keyboard('Revised label{Enter}')
    await waitFor(() => expect(updateWorkspaceLabel).toHaveBeenCalledWith('Label 1', { name: 'Revised label' }))
    view.rerender(list(labels.map(item => ({ ...item, name: item.id === 'Label 1' ? 'Revised label' : item.name }))))
    expect(screen.getAllByTestId('domain-label-row')).toHaveLength(1)
    expect(calls()).toBeLessThanOrEqual(2)
  } finally { menus.mockRestore() }
})

it('keeps the inline draft and uses refreshed usage and actions on the first menu opening', async () => {
  const user = userEvent.setup()
  const data = makeBootstrap({ labelGroups: [] })
  const label = { id: 'one', name: 'Bug', color: '#333', issueCount: 0 }
  const list = (item: typeof label, reload = vi.fn()) => <I18nProvider><DomainLabelsSettings resourceType="issue" data={{ ...data, labels: [item] }} onReload={reload}/></I18nProvider>
  const view = render(list(label))
  await user.click(screen.getByLabelText('Bug'))
  await user.keyboard('Draft')
  view.rerender(list({ ...label, color: '#ff8800', issueCount: 7 }))
  expect(screen.getByLabelText('Edit Name')).toHaveFocus()
  expect(screen.getByLabelText('Edit Name')).toHaveValue('Draft')
  await user.keyboard('{Escape}')
  view.rerender(list({ ...label, name: 'Regression', issueCount: 7 }))
  const reload = vi.fn().mockResolvedValue(undefined)
  view.rerender(list({ ...label, name: 'Regression', issueCount: 7 }, reload))
  expect(screen.getByLabelText('View 7 labeled issues')).toBeVisible()
  await user.click(screen.getByLabelText('Open Regression menu'))
  expect(await screen.findByText('View labeled issues')).toBeVisible()
  expect(screen.queryByText('Convert to label group')).toBeNull()
  await user.click(screen.getByText('Edit label name'))
  expect(await screen.findByLabelText('Edit Name')).toHaveValue('Regression')
  expect(screen.getByLabelText('Edit Name')).toHaveFocus()
  await user.keyboard('Follow-up{Enter}')
  await waitFor(() => expect(reload).toHaveBeenCalledOnce())
  expect(updateWorkspaceLabel).toHaveBeenCalledWith('one', { name: 'Follow-up' })
})

it('selects Shift ranges in the current filtered order', async () => {
  const user = userEvent.setup()
  page('issue', { labels: ['Red A', 'Red B', 'Red C', 'Red D'].map(name => ({ id: name, name, color: '#333', description: name === 'Red B' ? '' : 'match' })) })
  await user.click(screen.getAllByLabelText('Select label')[0])
  const search = screen.getByLabelText('Filter by name…')
  await user.type(search, 'match')
  await user.keyboard('{Shift>}')
  await user.click(screen.getAllByLabelText('Select label')[2])
  await user.keyboard('{/Shift}')
  await user.clear(search)
  expect(screen.getAllByLabelText('Select label').map(box => (box as HTMLInputElement).checked)).toEqual([true, false, true, true])
})

it('refreshes the relative last-applied date on the next minute tick', () => {
  vi.useFakeTimers()
  try {
    vi.setSystemTime(new Date('2026-10-02T11:59:30Z'))
    page('issue', { labels: [{ id: 'one', name: 'Bug', color: '#333', lastAppliedAt: '2026-10-02T00:00:00Z' }] })
    expect(screen.getByText('Today')).toBeVisible()
    act(() => { vi.advanceTimersByTime(60_000) })
    expect(screen.getByText('1 day ago')).toBeVisible()
  } finally { vi.useRealTimers() }
})

it.each(['cancel', 'editor removed', 'menu removed', 'blur'])('returns keyboard focus after label edits (%s)', async action => {
  const user = userEvent.setup()
  const data = makeBootstrap({ labelGroups: [] })
  const label = { id: 'one', name: 'Bug', color: '#333', issueCount: 0 }
  const list = (labels: typeof label[]) => <I18nProvider><DomainLabelsSettings resourceType="issue" data={{ ...data, labels }} onReload={vi.fn()}/></I18nProvider>
  const view = render(list([label]))
  const trigger = screen.getByLabelText('Open Bug menu')
  trigger.focus()
  await user.keyboard('{Enter}')
  const edit = await screen.findByText('Edit label name')
  if (action !== 'menu removed') {
    await user.click(edit)
    expect(await screen.findByLabelText('Edit Name')).toHaveFocus()
    if (action !== 'blur') await user.keyboard('Draft')
  }
  const filter = screen.getByLabelText('Filter by name…')
  if (action === 'cancel') await user.keyboard('{Escape}')
  else if (action === 'blur') await user.click(filter)
  else view.rerender(list([]))
  await waitFor(() => expect(action === 'cancel' ? trigger : filter).toHaveFocus())
  if (action === 'cancel') expect(screen.getByLabelText('Bug')).toHaveValue('Bug')
  expect(updateWorkspaceLabel).not.toHaveBeenCalled()
})

it('returns to the filter if the label disappears during the rename handoff', async () => {
  const styles = simulateMenuExit()
  try {
    const user = userEvent.setup()
    const menu = (removed: boolean) => <I18nProvider><DomainLabelsSettings resourceType="issue" onReload={vi.fn()}
      data={makeBootstrap({ labels: removed ? [] : [{ id: 'one', name: 'Red', color: '#333' }], labelGroups: [] })}/></I18nProvider>
    const view = render(menu(false))
    const trigger = screen.getByLabelText('Open Red menu')
    await user.click(trigger)
    const edit = await screen.findByText('Edit label name')
    await user.click(edit)
    expect(edit.closest('[role=menu]')).toHaveAttribute('data-state', 'closed')
    expect(trigger).toHaveAttribute('aria-expanded', 'false')
    view.rerender(menu(true))
    await waitFor(() => expect(screen.getByLabelText('Filter by name…')).toHaveFocus())
  } finally { styles.mockRestore() }
})

testLocalizedStyle('team label sorting and filter visibility', t => {
  const data = makeBootstrap()
  render(<I18nProvider><div className="settings-app"><main className="settings-main" data-settings-page="team">
    <DomainLabelsSettings resourceType="issue" data={data} team={data.teams[0]} onReload={vi.fn()}/>
  </main></div></I18nProvider>)
  loadStyleRules('components/settings/team-subpages', '[data-settings-page="team"]')
  const filter = screen.getByLabelText(t('Add filter'))
  expect(getComputedStyle(filter).display).toBe('none')
  const name = screen.getByLabelText(t('Order by Name, sorted ascending'))
  expect(getComputedStyle(name.querySelector('span')!).color).toBe('var(--set-group-desc)')
})

it('names the label filter in Chinese', ({ onTestFinished }) => {
  localStorage.setItem('flow:locale', 'zh-CN')
  onTestFinished(() => localStorage.removeItem('flow:locale'))
  render(<I18nProvider><div className="settings-app"><div className="settings-main" data-settings-page="team">
    <DomainLabelsSettings resourceType="issue" onReload={vi.fn()} data={makeBootstrap()}/>
  </div></div></I18nProvider>)
  const filter = screen.getByRole('button', { name: '添加筛选条件' })
  expect(filter).toBeVisible()
  expect(filter.matches(visibilitySelectors('settings/team-subpages', '.domain-labels-page'))).toBe(true)
})
