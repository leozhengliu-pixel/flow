import * as filterMenus from '@/components/my-issues/my-issues-filter-menu'
import { loadStyleRules, testLocalizedStyle } from '@/test/localized-styles'
import explorerStyles from './issue-explorer.module.css'
import { fireEvent, render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { beforeEach, expect, it, onTestFinished, vi } from 'vitest'
import { I18nProvider, useAccountLanguage } from '@/i18n/i18n'
import * as tooltips from '@/components/ui/tooltip'
import { makeBootstrap } from '@/test/fixtures'
import { TooltipProvider } from '@/components/ui/tooltip'
import { IssueExplorerSurface } from './issue-explorer-surface'
import { setWorkspaceRuntimePreferences } from '@/lib/runtime-preferences'
import styles from './issue-explorer.module.css'

class TestResizeObserver { observe() {} unobserve() {} disconnect() {} }
Object.defineProperty(globalThis, 'ResizeObserver', { configurable: true, value: TestResizeObserver })

const display = { layout: 'list', grouping: 'status', subGrouping: 'none', properties: new Set(), hiddenGroupIds: [] } as never
beforeEach(() => localStorage.setItem('flow:locale', 'en-US'))
it('waits to mount team action hints and opens the latest controls on first use', async () => {
  const team = makeBootstrap().teams[0]
  const hints = vi.spyOn(tooltips, 'FlowTooltip')
  const user = userEvent.setup(), favorite = vi.fn(), toggle = vi.fn()
  const page = (updated: boolean) => <I18nProvider><TooltipProvider delayDuration={0}>
    <IssueExplorerSurface scopeName={updated ? 'New name' : team.name} scopeTeam={team} activeView="all" viewHref={() => '#'}
      teamFavorite={updated} onToggleTeamFavorite={updated ? favorite : vi.fn()} onCreateIssue={vi.fn()}
      filters={[]} displayOptions={display} detailsOpen={false} onFilterToggle={updated ? toggle : vi.fn()}
      onDisplayOptionsChange={vi.fn()} onDetailsOpenChange={vi.fn()} onNavigateView={vi.fn()}
      filterOptions={field => field === 'priority' ? [{ id: '2', label: 'High' }] : undefined}>Content</IssueExplorerSurface>
  </TooltipProvider></I18nProvider>
  try {
    const view = render(page(false))
    view.rerender(page(true))
    expect.soft(hints.mock.calls.filter(([props]) => ['Favorite page', 'Remove from favorites', 'Create new issue', 'Create new view', 'Open details'].includes(String(props.label)))).toHaveLength(0)
    expect(screen.getByText('New name')).toBeVisible()
    const star = screen.getByRole('switch', { name: 'Remove from favorites' })
    await user.hover(star)
    expect(await screen.findByRole('tooltip')).toHaveTextContent('Remove from favorites')
    await user.click(star)
    expect(favorite).toHaveBeenCalledOnce()
    await user.click(screen.getByRole('button', { name: 'Add filter' }))
    fireEvent.mouseMove(await screen.findByRole('option', { name: 'Priority' }))
    await user.click(await screen.findByRole('option', { name: /^High/ }))
    expect(toggle).toHaveBeenCalledWith('priority', { id: '2', label: 'High' })
  } finally { hints.mockRestore() }
})

it('opens the filter shortcut while its tooltip is visible', async () => {
  const user = userEvent.setup()
  render(<I18nProvider><TooltipProvider delayDuration={0}><IssueExplorerSurface scopeName="Workspace" activeView="all" viewHref={() => '#'} filters={[]} displayOptions={display} detailsOpen={false} onFilterToggle={vi.fn()} onDisplayOptionsChange={vi.fn()} onDetailsOpenChange={vi.fn()} onNavigateView={vi.fn()} filterOptions={() => []}>Content</IssueExplorerSurface></TooltipProvider></I18nProvider>)
  await user.hover(screen.getByRole('button', { name: 'Add filter' }))
  expect(await screen.findByRole('tooltip')).toBeVisible()
  await user.keyboard('f')
  expect(await screen.findByRole('combobox', { name: 'Add Filter…' })).toBeVisible()
})

it('keeps the create-view filter menu clickable outside the fixed editor panel', async () => {
  const user = userEvent.setup()
  render(<I18nProvider><IssueExplorerSurface creatingView scopeName="Workspace" activeView="all" viewHref={() => '#'} filters={[]} displayOptions={display} detailsOpen={false} onFilterToggle={vi.fn()} onDisplayOptionsChange={vi.fn()} onDetailsOpenChange={vi.fn()} onNavigateView={vi.fn()} filterOptions={() => [{ id: 'open', label: 'Open' }] as never} viewEditor={controls => <div aria-label="New issue view">Editor{controls.filterButton}</div>} onNewViewResourceChange={vi.fn()} onOpenSidebar={vi.fn()}>Content</IssueExplorerSurface></I18nProvider>)
  expect(screen.getByRole('main')).toHaveAttribute('data-inset', 'tall')
  await user.click(screen.getByRole('button', { name: 'Add filter' }))
  expect(document.querySelector('.rootSearch input, input[placeholder="Add Filter…"]')).toBeTruthy()
})

it.each(['mouse', 'keyboard'])('applies a filter from its portaled submenu using %s', async mode => {
  const user = userEvent.setup(), toggle = vi.fn()
  render(<I18nProvider><IssueExplorerSurface creatingView scopeName="Workspace" activeView="all" viewHref={() => '#'} filters={[]} displayOptions={display} detailsOpen={false} onFilterToggle={toggle} onDisplayOptionsChange={vi.fn()} onDetailsOpenChange={vi.fn()} onNavigateView={vi.fn()} filterOptions={field => field === 'priority' ? [{ id: '2', label: 'High' }] : undefined} viewEditor={controls => <div>Editor{controls.filterButton}</div>}>Content</IssueExplorerSurface></I18nProvider>)
  const trigger = screen.getByRole('button', { name: 'Add filter' })
  if (mode === 'mouse') {
    await user.click(trigger)
    fireEvent.mouseMove(screen.getByRole('option', { name: 'Priority' }))
    const option = await screen.findByRole('option', { name: /^High/ })
    const panel = document.querySelector(`.${styles.createPanel}`)
    expect(panel).not.toBeNull()
    expect(panel?.contains(option)).toBe(false)
    await user.click(option)
  } else {
    trigger.focus()
    await user.keyboard('{Enter}')
    await user.type(await screen.findByRole('combobox', { name: 'Add Filter…' }), 'Priority')
    // The first match is active; the search always ends with `AI filter "<query>"`.
    expect(screen.getByRole('option', { name: /AI filter/ })).toBeInTheDocument()
    await user.keyboard('{Enter}')
    const search = await screen.findByRole('searchbox', { name: 'Filter Priority' })
    search.focus()
    await user.keyboard('{ArrowDown}{Enter}')
  }
  expect(toggle).toHaveBeenCalledWith('priority', { id: '2', label: 'High' })
})

it('keeps project milestone off the team issue filter menu', async () => {
  const user = userEvent.setup()
  render(<I18nProvider><IssueExplorerSurface creatingView scopeName="Workspace" activeView="all" viewHref={() => '#'} filters={[]} displayOptions={display} detailsOpen={false} onFilterToggle={vi.fn()} onDisplayOptionsChange={vi.fn()} onDetailsOpenChange={vi.fn()} onNavigateView={vi.fn()} filterOptions={() => []} viewEditor={controls => <div>Editor{controls.filterButton}</div>}>Content</IssueExplorerSurface></I18nProvider>)
  await user.click(screen.getByRole('button', { name: 'Add filter' }))
  expect(screen.getByRole('option', { name: 'Project' })).toBeInTheDocument()
  expect(screen.getByRole('option', { name: 'Customers' })).toBeInTheDocument()
  expect(screen.queryByRole('option', { name: 'Project milestone' })).not.toBeInTheDocument()
})

it('renders the team header favorite, notifications, and New issue action', async () => {
  const user = userEvent.setup(), onCreateIssue = vi.fn(), onToggleTeamFavorite = vi.fn()
  render(<I18nProvider><TooltipProvider><IssueExplorerSurface scopeName="Verify" scopeTeam={{ id: 'team-1', key: 'VER', name: 'Verify', color: '#fff', icon: 'Team' } as never} activeView="all" viewHref={() => '#'} filters={[]} displayOptions={display} detailsOpen={false} favorite={false} teamFavorite={false} onToggleTeamFavorite={onToggleTeamFavorite} teamNotificationsHref="/verify/settings/team/VER/notifications" onToggleFavorite={vi.fn()} onFilterToggle={vi.fn()} onDisplayOptionsChange={vi.fn()} onDetailsOpenChange={vi.fn()} onNavigateView={vi.fn()} filterOptions={() => []} onCreateIssue={onCreateIssue}>Content</IssueExplorerSurface></TooltipProvider></I18nProvider>)
  await user.click(screen.getByRole('switch', { name: 'Add to favorites' }))
  expect(onToggleTeamFavorite).toHaveBeenCalledOnce()
  expect(screen.getByRole('link', { name: 'Setup team notifications' })).toHaveAttribute('href', '/verify/settings/team/VER/notifications')
  const newIssue = screen.getAllByRole('button', { name: 'New issue' }).at(-1)!
  await user.click(newIssue)
  expect(onCreateIssue).toHaveBeenCalledOnce()
})

it('visibly fills a selected team favorite and restores the outline when deselected', () => {
  const page = (selected: boolean) => <I18nProvider><TooltipProvider><IssueExplorerSurface scopeName="Test team" scopeTeam={{ id: 'team-1', key: 'TST', name: 'Test team' } as never} activeView="all" viewHref={() => '#'} filters={[]} filterOptions={() => []} displayOptions={display} detailsOpen={false} teamFavorite={selected} onToggleTeamFavorite={vi.fn()} onFilterToggle={vi.fn()} onDisplayOptionsChange={vi.fn()} onDetailsOpenChange={vi.fn()} onNavigateView={vi.fn()}>Content</IssueExplorerSurface></TooltipProvider></I18nProvider>
  const { rerender } = render(page(false))
  const outline = screen.getByRole('switch').querySelector('path')?.getAttribute('d')
  rerender(page(true))
  expect(screen.getByRole('switch', { name: 'Remove from favorites' })).toHaveAttribute('aria-checked', 'true')
  expect(screen.getByRole('switch').querySelector('path')?.getAttribute('d')).not.toBe(outline)
  rerender(page(false))
  expect(screen.getByRole('switch').querySelector('path')?.getAttribute('d')).toBe(outline)
})

it.each([
  ['HIPAA mode', { hipaaCompliance: true, featureFlags: {} }],
  ['the AI switch off', { featureFlags: { 'ai-agent': false } }],
])('hides the AI filter under %s', async (_, settings) => {
  const user = userEvent.setup()
  setWorkspaceRuntimePreferences(settings)
  try {
    render(<I18nProvider><IssueExplorerSurface creatingView scopeName="Workspace" activeView="all" viewHref={() => '#'} filters={[]} displayOptions={display} detailsOpen={false} onFilterToggle={vi.fn()} onDisplayOptionsChange={vi.fn()} onDetailsOpenChange={vi.fn()} onNavigateView={vi.fn()} filterOptions={field => field === 'priority' ? [{ id: '2', label: 'High' }] : undefined} viewEditor={controls => <div>Editor{controls.filterButton}</div>}>Content</IssueExplorerSurface></I18nProvider>)
    await user.click(screen.getByRole('button', { name: 'Add filter' }))
    expect(screen.getByRole('option', { name: 'Priority' })).toBeInTheDocument()
    expect(screen.queryByRole('option', { name: 'AI filter' })).toBeNull()
    await user.type(screen.getByRole('combobox', { name: 'Add Filter…' }), 'urgent bugs')
    expect(screen.queryByRole('option', { name: /AI filter/ })).toBeNull()
  } finally {
    setWorkspaceRuntimePreferences({})
  }
})

it('offers the AI filter when the workspace allows AI', async () => {
  const user = userEvent.setup()
  render(<I18nProvider><IssueExplorerSurface creatingView scopeName="Workspace" activeView="all" viewHref={() => '#'} filters={[]} displayOptions={display} detailsOpen={false} onFilterToggle={vi.fn()} onDisplayOptionsChange={vi.fn()} onDetailsOpenChange={vi.fn()} onNavigateView={vi.fn()} filterOptions={() => undefined} viewEditor={controls => <div>Editor{controls.filterButton}</div>}>Content</IssueExplorerSurface></I18nProvider>)
  await user.click(screen.getByRole('button', { name: 'Add filter' }))
  expect(screen.getByRole('option', { name: 'AI filter' })).toBeInTheDocument()
})

testLocalizedStyle('team notification bell', t => {
  render(<I18nProvider><TooltipProvider><IssueExplorerSurface scopeName="Verify" scopeTeam={{ id: 'team-1', key: 'VER', name: 'Verify' } as never}
    activeView="all" viewHref={() => '#'} filters={[]} displayOptions={display} detailsOpen={false} teamNotificationsHref="/verify/notifications"
    onFilterToggle={vi.fn()} onDisplayOptionsChange={vi.fn()} onDetailsOpenChange={vi.fn()} onNavigateView={vi.fn()} filterOptions={() => []}>
    Content
  </IssueExplorerSurface></TooltipProvider></I18nProvider>)
  loadStyleRules('components/issue-explorer/issue-explorer.module', '[data-content-view-header] a', explorerStyles)
  const bell = screen.getByLabelText(t('Setup team notifications')).querySelector('svg')!
  expect(getComputedStyle(bell).fill).toBe('var(--issue-muted)')
})

it.each([false, true])('keeps first team toolbar actions separate across successive inputs (phone %s)', async phone => {
  const media = window.matchMedia
  vi.stubGlobal('matchMedia', (query: string) => ({ ...media.call(window, query), matches: phone && query === '(max-width: 767px)' }))
  onTestFinished(() => { vi.unstubAllGlobals() })
  const team = makeBootstrap().teams[0]
  const favorite = vi.fn(), create = vi.fn(), add = vi.fn()
  render(<I18nProvider><TooltipProvider>
    <IssueExplorerSurface scopeName={team.name} scopeHref="#overview" scopeTeam={team} teamNotificationsHref="#settings"
      activeView="all" viewHref={() => '#'} teamFavorite={false} onToggleTeamFavorite={favorite} onCreateIssue={create}
      onAddView={add} filters={[]} displayOptions={display} detailsOpen={false} onFilterToggle={vi.fn()}
      onDisplayOptionsChange={vi.fn()} onDetailsOpenChange={vi.fn()} onNavigateView={vi.fn()} filterOptions={() => []}>
      Content
    </IssueExplorerSurface>
  </TooltipProvider></I18nProvider>, { reactStrictMode: true })
  const star = screen.getByRole('switch', { name: 'Add to favorites' })
  expect(star).toHaveAttribute('aria-checked', 'false')
  fireEvent.click(star, { detail: 0 })
  const notifications = screen.getByLabelText('Setup team notifications')
  expect(notifications).toHaveAttribute('href', '#settings')
  notifications.focus()
  expect(await screen.findByRole('tooltip')).toHaveTextContent('Notification settings')
  const user = userEvent.setup()
  await user.keyboard('{Escape}')
  expect(notifications).toHaveFocus()
  const crumb = document.querySelector<HTMLAnchorElement>('a[href="#overview"]')!
  crumb.focus()
  expect(await screen.findByRole('tooltip')).toHaveTextContent('Team overview')
  const issue = screen.getAllByRole('button', { name: 'New issue' }).at(-1)!
  issue.focus()
  await user.keyboard(' ')
  const view = screen.getByLabelText('Add new view')
  fireEvent.pointerDown(view, { pointerType: 'pen' })
  fireEvent.pointerUp(view, { pointerType: 'pen' })
  fireEvent.click(view)
  expect(favorite).toHaveBeenCalledOnce()
  expect(create).toHaveBeenCalledOnce()
  expect(add).toHaveBeenCalledOnce()
})

it('reuses the closed toolbar filter and follows live labels, counts, focus and language', async () => {
  const draws = vi.spyOn(filterMenus, 'MyIssuesFilterMenu')
  onTestFinished(() => { draws.mockRestore(); localStorage.removeItem('flow:locale') })
  const user = userEvent.setup()
  function Locale({ language }: { language: string }) {
    useAccountLanguage(language)
    return null
  }
  const toggle = vi.fn()
  const page = (label: string, count: number, active = false, language = 'en-US') => <I18nProvider>
    <Locale language={language}/>
    <TooltipProvider><IssueExplorerSurface scopeName="Workspace" activeView="all" viewHref={() => '#'}
      filters={[]} filterActive={active} displayOptions={display} detailsOpen={false}
      onFilterToggle={active ? toggle : vi.fn()} onDisplayOptionsChange={vi.fn()} onDetailsOpenChange={vi.fn()} onNavigateView={vi.fn()}
      filterOptions={field => field === 'project' ? [{ id: 'p', label, count }] : undefined}>Content</IssueExplorerSurface></TooltipProvider>
  </I18nProvider>
  const view = render(page('Original', 1))
  const trigger = screen.getByLabelText('Add filter')
  expect(draws).toHaveBeenCalled()
  draws.mockClear()
  view.rerender(page('Launch', 3))
  expect.soft(draws.mock.calls.length).toBe(0)
  await user.keyboard('f')
  const query = await screen.findByRole('combobox', { name: 'Add Filter…' })
  await user.type(query, 'Launch')
  expect(screen.getByRole('option', { name: /Project.*Launch/ })).toHaveTextContent('3 issues')
  view.rerender(page('Launch plan', 7))
  expect(query).toHaveFocus()
  expect(query).toHaveValue('Launch')
  expect(screen.getByRole('option', { name: /Project.*Launch plan/ })).toHaveTextContent('7 issues')
  await user.keyboard('{Escape}')
  await waitFor(() => expect(trigger).toHaveFocus())
  view.rerender(page('Launch plan', 7, true))
  expect(screen.getByLabelText('Add another filter')).toBe(trigger)
  expect(trigger).toHaveAttribute('aria-pressed', 'true')
  view.rerender(page('Revised', 8, true))
  await user.click(trigger)
  fireEvent.mouseMove(screen.getByRole('option', { name: 'Project' }))
  await user.click(await screen.findByRole('option', { name: /Revised/ }))
  expect(toggle).toHaveBeenCalledWith('project', expect.objectContaining({ id: 'p', label: 'Revised', count: 8 }))
  view.rerender(page('Revised', 8, true, 'zh-CN'))
  expect(await screen.findByLabelText('添加另一个筛选条件')).toBe(trigger)
})

it('keeps a text condition live after closing the filter and clears it on refresh', async () => {
  const user = userEvent.setup()
  const page = (toggle: () => void, refreshing = false) => <I18nProvider><TooltipProvider>
    <IssueExplorerSurface scopeName="Workspace" activeView="all" viewHref={() => '#'} filters={[]} refreshing={refreshing}
      displayOptions={display} detailsOpen={false} onFilterToggle={toggle} onDisplayOptionsChange={vi.fn()}
      onDetailsOpenChange={vi.fn()} onNavigateView={vi.fn()}
      filterOptions={field => field === 'links' ? [{ id: 'url', label: 'URL contains', textConditionPrefix: 'url:' }] : undefined}>
      Content
    </IssueExplorerSurface>
  </TooltipProvider></I18nProvider>
  const open = async () => {
    await user.click(screen.getByLabelText('Add filter'))
    fireEvent.mouseMove(screen.getByRole('option', { name: 'Links' }))
    await user.click(await screen.findByRole('option', { name: /URL contains/ }))
    return screen.findByRole('textbox', { name: 'URL contains' })
  }
  const view = render(page(vi.fn()))
  const input = await open()
  await user.type(input, 'draft')
  const toggle = vi.fn()
  view.rerender(page(toggle))
  expect(input).toHaveValue('draft')
  await user.click(screen.getByRole('button', { name: 'Apply' }))
  expect(toggle).toHaveBeenCalledWith('links', expect.objectContaining({ id: 'url:draft' }))
  const again = await open()
  view.rerender(page(toggle, true))
  expect(again).not.toBeInTheDocument()
})
