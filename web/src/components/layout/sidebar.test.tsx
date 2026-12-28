import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { MemoryRouter } from 'react-router-dom'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { ISSUE_QUERY_INVALIDATED } from '@/components/issue-explorer/paged-issue-invalidation'
import { TriagePage } from '@/components/triage/triage-page'
import { pulseUnread } from '@/components/pulse/pulse-unread'
import { inboxUnread } from '@/lib/inbox-unread'
import { useI18n, I18nProvider } from '@/i18n/i18n'
import { TooltipProvider } from '@/components/ui/tooltip'
import { asksPath, customersPath, loopsPath } from '@/lib/app-routes'
import { applyRealtimePatch } from '@/store/apply-realtime-patch'
import { backlog, makeBootstrap, teammate, viewer } from '@/test/fixtures'
import type { AccountBootstrap, BootstrapData, WorkspaceSettings } from '@/types/flow'
import { sidebarEntryAvailable, workspaceFeatureEnabled, type SidebarOrder, type SidebarPreferences } from './sidebar-customization-state'
import { teamIndentPx } from '@/lib/team-hierarchy'
import { Sidebar, SidebarCustomization, type PageId } from './sidebar'
import * as layout from './use-sidebar-layout'
import { listDrafts, listIssueRecordGroups, listIssueRecords, updateFavorite } from '@/lib/api'
import { loadViewerDrafts } from '@/lib/viewer-drafts'

vi.mock('@/lib/api', async importOriginal => ({ ...await importOriginal<typeof import('@/lib/api')>(), listDrafts: vi.fn(), listIssueRecordGroups: vi.fn(), listIssueRecords: vi.fn(), updateFavorite: vi.fn() }))

const order: SidebarOrder = {
  personal: ['inbox', 'reviews', 'myIssues', 'pulse', 'drafts', 'agent'],
  workspace: ['members', 'initiatives', 'projects', 'teams', 'views', 'releases', 'loops', 'customers'],
}
const preferences = Object.fromEntries([...order.personal, ...order.workspace].map(id => [id, id === 'customers' ? 'never' : 'always'])) as SidebarPreferences

it('matches sidebar customization controls and visibility rules', async () => {
  const user = userEvent.setup()
  const onChange = vi.fn()
  render(<I18nProvider><SidebarCustomization open onOpenChange={vi.fn()} preferences={preferences} order={order} badgeStyle="count" onBadgeStyleChange={vi.fn()} onChange={onChange} onReorder={vi.fn()}/></I18nProvider>)

  expect(screen.getByRole('dialog')).toHaveClass('sidebar-customize-dialog')
  expect(screen.getByRole('combobox', { name: 'Default badge style' })).toHaveTextContent('1Count')
  expect(screen.getByRole('button', { name: 'Inbox' }).querySelector('svg')).toHaveAttribute('viewBox', '0 0 6 10')

  const inboxSelect = within(screen.getByRole('button', { name: 'Inbox' })).getByRole('combobox')
  await user.click(inboxSelect)
  expect(screen.getAllByRole('option').map(option => option.textContent)).toEqual(['Always show', 'Show when badged'])
  await user.keyboard('{Escape}')

  const reviewsSelect = within(screen.getByRole('button', { name: 'Reviews' })).getByRole('combobox')
  await user.click(reviewsSelect)
  expect(screen.getAllByRole('option').map(option => option.textContent)).toEqual(['Always show', 'Show when badged', "Don't show"])
  await user.click(screen.getByRole('option', { name: "Don't show" }))
  expect(onChange).toHaveBeenCalledWith(expect.objectContaining({ reviews: 'never' }))
})

const defaultVisibility: SidebarPreferences = {
  inbox: 'always', reviews: 'always', myIssues: 'always', pulse: 'always',
  drafts: 'always', agent: 'always', initiatives: 'always',
  projects: 'always', views: 'always',
  members: 'always', customers: 'never', teams: 'always',
  releases: 'always', loops: 'always',
}

function workspaceSettings(flags: Record<string, boolean>): WorkspaceSettings {
  return { featureFlags: flags, featureSettings: {} } as WorkspaceSettings
}

function sidebarData(flags: Record<string, boolean>): BootstrapData {
  return makeBootstrap({
    viewerRole: 'member',
    favorites: [],
    favoriteFolders: [],
    notifications: [],
    reviews: [],
    drafts: [],
    cycles: [],
    subscriptions: [],
    teamMembers: [{ teamId: 'team-1', userId: viewer.id, role: 'member', joinedAt: '2026-08-01T00:00:00Z' }],
    teamSettings: {},
    cycleSettings: {},
    userSettings: {},
    workspaceSettings: workspaceSettings(flags),
  })
}

function accountFor(data: BootstrapData): AccountBootstrap {
  return {
    viewer: data.viewer,
    workspaces: [{ workspace: data.workspace, role: 'Admin', joinedAt: '2026-01-01T00:00:00Z', issueCount: 0 }],
    workspaceRegionSelectorEnabled: false,
    workspaceDefaultRegion: 'us',
  }
}

function sidebarTree(data: BootstrapData, page: PageId = 'inbox') {
  return (
    <MemoryRouter>
      <TooltipProvider>
        <I18nProvider>
          <Sidebar
            account={accountFor(data)}
            data={data}
            page={page}
            onSearch={vi.fn()}
            onCreate={vi.fn()}
            onOpenSettings={vi.fn()}
            onSwitchWorkspace={vi.fn()}
            onCreateWorkspace={vi.fn()}
            onLogout={vi.fn(async () => undefined)}
          />
        </I18nProvider>
      </TooltipProvider>
    </MemoryRouter>
  )
}

describe('Drafts row on a cold document route', () => {
  // A document opened by URL loads from its sync surface, which carries no drafts.
  const surfaceData = () => ({ ...sidebarData({}), drafts: [] })

  it('shows the viewer drafts read beside the surface', async () => {
    const data = surfaceData()
    vi.mocked(listDrafts).mockResolvedValueOnce([{
      id: 'draft-1', userId: data.viewer.id, type: 'issue', title: 'Unsent issue', body: 'Body',
      createdAt: '2026-12-16T00:00:00Z', updatedAt: '2026-12-16T00:00:00Z',
    }])
    const loaded = await loadViewerDrafts(data.workspace.urlKey)(data)
    // The local issue store finds the page's checkpoint by this object, so a copy would lose it.
    expect(loaded).toBe(data)
    expect(listDrafts).toHaveBeenCalledWith(data.workspace.urlKey, undefined, expect.any(Function))
    render(sidebarTree(loaded, 'document-detail'))
    expect(screen.getByRole('link', { name: /Drafts/ })).toHaveTextContent(/Drafts\s*1/)
  })

  it('keeps the surface data when the drafts read fails', async () => {
    const data = surfaceData()
    vi.mocked(listDrafts).mockRejectedValueOnce(new Error('offline'))
    expect(await loadViewerDrafts(data.workspace.urlKey)(data)).toBe(data)
  })
})

describe('sidebar without joined teams', () => {
  it('offers joining or creating beneath Your teams when both are allowed', () => {
    const data = sidebarData({})
    render(sidebarTree({ ...data, teamMembers: [], workspaceSettings: { ...data.workspaceSettings, teamCreatePermission: 'members' } as WorkspaceSettings }))
    const link = screen.getByRole('link', { name: 'Join or create a team' })
    expect(link).toHaveAttribute('href', `/${data.workspace.urlKey}/teams`)
    expect(link.closest('.sidebar-section-teams')).toHaveTextContent('Your teams')
  })

  it('offers only joining when team creation is restricted', () => {
    const data = sidebarData({})
    render(sidebarTree({ ...data, teamMembers: [], workspaceSettings: { ...data.workspaceSettings, teamCreatePermission: 'admins' } as WorkspaceSettings }))
    expect(screen.getAllByRole('link', { name: 'Join a team' })).toHaveLength(2)
    expect(screen.queryByText('Join or create a team')).not.toBeInTheDocument()
  })

  it('hides an empty team section when neither action is permitted', () => {
    const data = sidebarData({})
    const { container } = render(sidebarTree({ ...data, viewerRole: 'guest', teamMembers: [] }))
    expect(container.querySelector('.sidebar-section-teams')).toBeNull()
  })
})

function renderSidebar(flags: Record<string, boolean>, locale: 'en-US' | 'zh-CN' = 'en-US') {
  localStorage.setItem('flow:locale', locale)
  return render(sidebarTree(sidebarData(flags)))
}

it('keeps help without a paid-plan pill', () => {
  renderSidebar({})
  expect(screen.queryByRole('button', { name: 'Free plan' })).not.toBeInTheDocument()
  expect(screen.getByRole('button', { name: 'Open Help menu' })).toBeInTheDocument()
})

async function openMore() {
  const existing = document.querySelector('.sidebar-more-menu')
  if (existing) return existing as HTMLElement
  const user = userEvent.setup()
  await user.click(screen.getByRole('button', { name: /Show more links|显示更多链接/ }))
  return waitFor(() => {
    const node = document.querySelector('.sidebar-more-menu')
    if (!node) throw new Error('More menu did not open')
    return node as HTMLElement
  })
}

function moreLink(menu: HTMLElement, href: string) {
  return menu.querySelector(`a[href="${href}"]`)
}

describe('sidebar feature flags', () => {
  beforeEach(() => {
    localStorage.clear()
    localStorage.setItem('flow.sidebar.preferences', JSON.stringify({ ...defaultVisibility, loops: 'never', customers: 'never' }))
    const media = Object.assign(new EventTarget(), { matches: false, media: '(max-width: 1024px)' })
    vi.stubGlobal('matchMedia', () => media)
  })
  afterEach(() => { vi.unstubAllGlobals() })

  it('uses filled team navigation and the standalone help glyph on phones', () => {
    const media = Object.assign(new EventTarget(), { matches: true, media: '(max-width: 767px)' })
    vi.stubGlobal('matchMedia', () => media)
    const { container } = renderSidebar({})
    const home = container.querySelector('.team-links a[href$="/overview"] .nav-icon svg')
    const issues = container.querySelector('.team-links a[href$="/all"] .nav-icon svg')
    expect(home?.querySelector('path')).toHaveAttribute('d', expect.stringContaining('M6.56055 1.52061'))
    expect(issues?.querySelectorAll('path')).toHaveLength(2)
    expect(issues?.querySelector('rect')).toBeNull()
    expect(container.querySelector('.team-disclosure path')).toHaveAttribute('d', expect.stringContaining('M6.75194 10.6239'))
    expect(container.querySelector('.sidebar-help use')).toHaveAttribute('href', '#QuestionMark')
  })

  it('offers a dismissible import entry on desktop and phone', async () => {
    const desktop = renderSidebar({})
    expect(desktop.container.querySelector('.sidebar-section-try a[href$="/settings/import-export"]')).toHaveTextContent('Import issues')
    desktop.unmount()
    const media = Object.assign(new EventTarget(), { matches: true, media: '(max-width: 767px)' })
    vi.stubGlobal('matchMedia', () => media)
    const phone = renderSidebar({})
    const entry = phone.container.querySelector('.sidebar-section-try a[href$="/settings/import-export"]')
    expect(entry).toHaveTextContent('Import issues')
    expect(entry?.querySelector('path')).toHaveAttribute('d', expect.stringContaining('M13.25 5.25'))
    await userEvent.setup().click(phone.container.querySelector('[aria-label="Dismiss Import issues"]')!)
    expect(phone.container.querySelector('.sidebar-section-try a[href$="/settings/import-export"]')).toBeNull()
    expect(JSON.parse(localStorage.getItem('flow.sidebar.dismissed-try')!)).toContain('import')
  })

  it.each([[false, false], [false, true], [true, false], [true, true]])('shows Asks=%s and Customers=%s independently after a settings refresh', async (asks, customers) => {
    const view = renderSidebar({ asks: !asks, 'customer-requests': !customers })
    await openMore()
    view.rerender(sidebarTree(sidebarData({ asks, 'customer-requests': customers })))
    const menu = await openMore()
    expect(Boolean(moreLink(menu, asksPath('workspace')))).toBe(asks)
    expect(Boolean(moreLink(menu, customersPath('workspace')))).toBe(customers)
  })

  it('maps Loops, Customers, and Asks to distinct flags', () => {
    const off = { loops: false, 'customer-requests': false, asks: false }
    expect(sidebarEntryAvailable('loops', off)).toBe(false)
    expect(sidebarEntryAvailable('customers', off)).toBe(false)
    expect(sidebarEntryAvailable('customers', { asks: false })).toBe(true)
    expect(sidebarEntryAvailable('loops', { 'customer-requests': false })).toBe(true)
    expect(workspaceFeatureEnabled({ asks: false }, 'asks')).toBe(false)
    expect(workspaceFeatureEnabled({ 'customer-requests': false }, 'asks')).toBe(true)
    expect(workspaceFeatureEnabled({ loops: false }, 'loops')).toBe(false)
  })

  it('gives sidebar links a tooltip beside the row with the go-to text and its key sequence', () => {
    renderSidebar({ loops: true })
    const inbox = document.querySelector('a.nav-item[href$="/inbox"]')!
    expect(inbox).toHaveAttribute('title', 'Go to inbox (G then I)')
    expect(inbox).toHaveAttribute('data-tooltip-side', 'right')
    expect(document.querySelector('a.nav-item[href$="/pulse/all"], a.nav-item[href*="/pulse"]')).toHaveAttribute('title', 'Go to pulse (G then F)')
    expect(screen.getByRole('link', { name: 'Home' })).toHaveAttribute('title', expect.stringMatching(/ \(Ctrl ⇧ 1\)$/))
    expect(screen.getByRole('button', { name: 'Open Help menu' })).not.toHaveAttribute('title')
  })

  it('hides Loops and Customers from More after flags are off, including after bootstrap refresh', async () => {
    const enabled = { loops: true, 'customer-requests': true, asks: true }
    const view = renderSidebar(enabled)
    let menu = await openMore()
    expect(moreLink(menu, loopsPath('workspace'))).toBeTruthy()
    expect(moreLink(menu, customersPath('workspace'))).toBeTruthy()
    expect(moreLink(menu, asksPath('workspace'))).toBeTruthy()

    view.rerender(sidebarTree(sidebarData({ loops: false, 'customer-requests': false, asks: true })))

    expect(screen.queryByRole('link', { name: 'Loops' })).not.toBeInTheDocument()
    menu = await openMore()
    expect(moreLink(menu, loopsPath('workspace'))).toBeNull()
    expect(moreLink(menu, customersPath('workspace'))).toBeNull()
    expect(moreLink(menu, asksPath('workspace'))).toBeTruthy()
    expect(menu).toHaveTextContent('Asks')
    expect(menu).not.toHaveTextContent('Customers')
    expect(menu).not.toHaveTextContent('Loops')
  })

  it('keeps Asks independent of Customer requests in English and Chinese', async () => {
    for (const [locale, asks, customers] of [
      ['en-US', 'Asks', 'Customers'],
      ['zh-CN', '请求', '客户'],
    ] as const) {
      localStorage.setItem('flow.sidebar.preferences', JSON.stringify({ ...defaultVisibility, loops: 'never', customers: 'never' }))
      const hidden = renderSidebar({ loops: false, 'customer-requests': false, asks: true }, locale)
      let menu = await openMore()
      expect(moreLink(menu, loopsPath('workspace'))).toBeNull()
      expect(moreLink(menu, customersPath('workspace'))).toBeNull()
      expect(moreLink(menu, asksPath('workspace'))).toHaveTextContent(asks)
      expect(menu).not.toHaveTextContent(customers)
      hidden.unmount()

      const shown = renderSidebar({ loops: true, 'customer-requests': true, asks: false }, locale)
      menu = await openMore()
      expect(moreLink(menu, customersPath('workspace'))).toHaveTextContent(customers)
      expect(moreLink(menu, asksPath('workspace'))).toBeNull()
      expect(menu).not.toHaveTextContent(asks)
      shown.unmount()
    }
  })

  it('lists the hidden entries then Customize sidebar, all drawn with filled glyphs', async () => {
    localStorage.setItem('flow.sidebar.preferences', JSON.stringify({ ...defaultVisibility, members: 'never', customers: 'never', teams: 'never', releases: 'never' }))
    renderSidebar({ 'customer-requests': true, asks: true, releases: true })
    const menu = await openMore()
    const rows = [...menu.querySelectorAll('[role="menuitem"]')]
    expect(rows.map(row => row.textContent)).toEqual(['Customers', 'Members', 'Releases', 'Teams', 'Asks', 'Customize sidebar'])
    // One glyph family: no stroked icon libraries, every glyph is a 16px viewBox that fills with the row colour.
    for (const row of rows) {
      const glyph = row.querySelector(':scope > svg')!
      expect(glyph, row.textContent ?? '').not.toHaveClass('lucide')
      expect(glyph.getAttribute('viewBox')).toBe('0 0 16 16')
      expect(glyph.querySelector('[stroke]')).toBeNull()
    }
    expect(menu.querySelectorAll('[role="separator"]')).toHaveLength(1)
    expect(rows.at(-1)!.querySelector('svg')).toHaveClass('sidebar-more-customize-icon')
  })

  it('does not keep Loops in primary nav or More when the flag is off', async () => {
    localStorage.setItem('flow.sidebar.preferences', JSON.stringify(defaultVisibility))
    renderSidebar({ loops: false, 'customer-requests': true, asks: true })
    expect(screen.queryByRole('link', { name: 'Loops' })).not.toBeInTheDocument()
    const menu = await openMore()
    expect(moreLink(menu, loopsPath('workspace'))).toBeNull()
  })
})

describe('sidebar team hierarchy', () => {
  it('nests a sub-team below its parent links, keeps it visible when the parent collapses, and collapses independently', async () => {
    const user = userEvent.setup()
    const data = sidebarData({})
    const parent = data.teams[0]
    const sub = { ...parent, id: 'team-sub', key: 'SUB', name: 'Sub team' }
    render(sidebarTree({
      ...data,
      teams: [...data.teams, sub],
      teamMembers: [...data.teamMembers, { teamId: sub.id, userId: data.viewer.id, role: 'member', joinedAt: '2026-08-01T00:00:00Z' }],
      teamSettings: { [sub.id]: { teamId: sub.id, parentTeamId: parent.id } as unknown as BootstrapData['teamSettings'][string] },
    }))
    const list = document.querySelector('.sidebar-team-list')!
    const subItem = list.querySelector('li.sidebar-subteam')!
    expect(subItem).toHaveTextContent('Sub team')
    expect(subItem.closest('.team-body')).toBe(list.querySelector('.sidebar-team > .team-body'))
    expect(subItem.querySelector('.team-connector')).not.toBeNull()
    expect(subItem.querySelector('.team-elbow svg')).not.toBeNull()
    expect(list.querySelector('.sidebar-team > .team-body > .team-links')!.compareDocumentPosition(subItem) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy()
    await user.click(screen.getByRole('button', { name: parent.name }))
    expect(list.querySelector('li.sidebar-subteam')).toHaveTextContent('Sub team')
    expect(within(list.querySelector('li.sidebar-subteam')!).getByRole('button', { name: 'Sub team' })).toHaveAttribute('aria-expanded', 'true')
    await user.click(within(list.querySelector('li.sidebar-subteam')!).getByRole('button', { name: 'Sub team' }))
    expect(within(list.querySelector('li.sidebar-subteam')!).getByRole('button', { name: 'Sub team' })).toHaveAttribute('aria-expanded', 'false')
  })

  it('hangs sibling sub-teams from one guide: each connector rises past its earlier siblings to the parent, the last ends in its elbow', () => {
    const data = sidebarData({})
    const parent = data.teams[0]
    // Created oldest to newest: the sidebar lists a team's sub-teams newest first.
    const subs = ['Last', 'Middle', 'First'].map((name, i) => ({ ...parent, id: `team-s${i}`, key: `S${i}`, name, createdAt: `2026-08-0${i + 1}T00:00:00Z` }))
    const nested = { ...parent, id: 'team-n', key: 'N', name: 'Nested' }
    render(sidebarTree({
      ...data,
      teams: [...data.teams, ...subs, nested],
      teamMembers: [...data.teamMembers, ...[...subs, nested].map(team => ({ teamId: team.id, userId: data.viewer.id, role: 'member', joinedAt: '2026-08-01T00:00:00Z' }))] as BootstrapData['teamMembers'],
      teamSettings: Object.fromEntries([...subs.map(team => [team.id, { teamId: team.id, parentTeamId: parent.id }]), [nested.id, { teamId: nested.id, parentTeamId: subs[2].id }]]) as unknown as BootstrapData['teamSettings'],
    }))
    const parentBody = document.querySelector('.sidebar-team-list .sidebar-team > .team-body')!
    const siblings = [...parentBody.querySelectorAll<HTMLElement>(':scope > .team-subteams > li.sidebar-subteam')]
    expect(siblings.map(li => li.querySelector('.team-title strong')?.textContent)).toEqual(['First', 'Middle', 'Last'])
    // Every sibling, first to last, sits in the parent's clipping body with its own full-height connector and elbow at the same x,
    // so a later sibling's connector is the guide that runs past the earlier ones (and past the first one's own sub-team).
    for (const li of siblings) {
      expect(li.querySelector(':scope > .team-connector')).not.toBeNull()
      expect(li.querySelector(':scope > .team-elbow svg')).not.toBeNull()
      expect(li.style.getPropertyValue('--team-indent')).toBe('19px')
    }
    const nestedItem = siblings[0].querySelector<HTMLElement>('li.sidebar-subteam')!
    expect(nestedItem).toHaveTextContent('Nested')
    expect(nestedItem.style.getPropertyValue('--team-indent')).toBe('35px')
    expect(nestedItem.closest('.team-body')).toBe(siblings[0].querySelector('.sidebar-team > .team-body'))
  })

  it('indents every level by its own step so each elbow hangs from its parent guide line', () => {
    const data = sidebarData({})
    const root = data.teams[0]
    const chain = [root, ...['Deep', 'Deeper', 'Deepest'].map((name, i) => ({ ...root, id: `team-l${i + 1}`, key: `L${i + 1}`, name }))]
    const parentOf = (i: number) => chain[i - 1].id
    render(sidebarTree({
      ...data,
      teams: chain,
      teamMembers: [...data.teamMembers, ...chain.slice(1).map(team => ({ teamId: team.id, userId: data.viewer.id, role: 'member', joinedAt: '2026-08-01T00:00:00Z' }))] as BootstrapData['teamMembers'],
      teamSettings: Object.fromEntries(chain.slice(1).map((team, i) => [team.id, { teamId: team.id, parentTeamId: parentOf(i + 1) }])) as unknown as BootstrapData['teamSettings'],
    }))
    const indents = [0, 19, 35, 51]
    expect([0, 1, 2, 3].map(depth => teamIndentPx(depth))).toEqual(indents)
    expect(teamIndentPx(5)).toBe(83)
    const teams = [...document.querySelectorAll<HTMLElement>('.sidebar-team')]
    expect(teams.map(team => team.style.getPropertyValue('--team-indent'))).toEqual(indents.map(px => `${px}px`))
    const subs = [...document.querySelectorAll<HTMLElement>('li.sidebar-subteam')]
    expect(subs.map(li => li.style.getPropertyValue('--team-indent'))).toEqual(['19px', '35px', '51px'])
    expect(subs.map(li => li.getAttribute('data-team-depth'))).toEqual(['1', '2', '3'])
  })
})

describe('mounted sidebar updates', () => {
  beforeEach(() => {
    localStorage.clear()
    vi.spyOn(pulseUnread, 'refresh').mockResolvedValue()
    vi.spyOn(inboxUnread, 'refresh').mockResolvedValue()
    pulseUnread.set({ count: 0 }, '')
    inboxUnread.set(0, '')
  })
  afterEach(() => { vi.restoreAllMocks() })

  const base = sidebarData({})
  const second = { ...base.teams[0], id: 'team-2', key: 'OPS', name: 'Operations' }
  const favorite = { id: 'star', userId: viewer.id, resourceType: 'issue', resourceId: base.issues[0].id, position: 0, createdAt: '' }
  const data = {
    ...base, favorites: [favorite], teams: [...base.teams, second],
    teamMembers: [...base.teamMembers, { ...base.teamMembers[0], teamId: second.id }],
    teamSettings: { 'team-1': { ...base.teamSettings['team-1'], triageEnabled: true } },
  }
  function Language() {
    const { setLocale } = useI18n()
    return <button onClick={() => setLocale('zh-CN')}>Translate</button>
  }
  function mount(initial: BootstrapData = data, localIssues = false) {
    const props = {
      account: accountFor(initial), onSearch: vi.fn(), onCreate: vi.fn(), onOpenSettings: vi.fn(),
      onSwitchWorkspace: vi.fn(), onCreateWorkspace: vi.fn(), onLogout: vi.fn(async () => undefined),
    }
    const tree = (patch: Partial<BootstrapData>, page: PageId) => (
      <MemoryRouter><TooltipProvider><I18nProvider>
        <Language />
        <Sidebar {...props} localIssues={localIssues} data={Object.keys(patch).length ? { ...initial, ...patch } : initial} page={page} />
      </I18nProvider></TooltipProvider></MemoryRouter>
    )
    const view = render(tree({}, 'inbox'))
    return (patch: Partial<BootstrapData>, page: PageId = 'inbox') => view.rerender(tree(patch, page))
  }

  const cases: [string, Partial<BootstrapData>, string, string, string][] = [
    ['workspace name', { workspace: { ...data.workspace, name: 'New name' } }, '.workspace-menu-trigger strong', 'Workspace', 'New name'],
    ['workspace icon', { workspace: { ...data.workspace, icon: 'Z' } }, '.workspace-avatar', 'WO', 'Z'],
    ['team order', { teams: [...data.teams].reverse() }, '.team-title', 'Test team', 'Operations'],
    ['team name', { teams: [{ ...data.teams[0], name: 'Support' }, second] }, '.team-title', 'Test team', 'Support'],
    ['membership', { teamMembers: data.teamMembers.slice(1) }, '.team-title', 'Test team', 'Operations'],
    ['favorite removal', { favorites: [] }, '.sidebar-favorite-title', 'Test issue', ''],
    ['favorite title', { issues: [{ ...data.issues[0], title: 'Edited' }] }, '.sidebar-favorite-title', 'Test issue', 'Edited'],
    ['triage count', { issues: [{ ...data.issues[0], state: backlog }] }, '.team-links .nav-count', '', '1'],
    ['review count', { reviewCount: 4 }, 'a[href*="/reviews"] .nav-unread', '', '4'],
    ['review preference', { userSettings: { [viewer.id]: { codeReviewsEnabled: false } } as BootstrapData['userSettings'] }, 'a[href*="/reviews"]', 'Reviews', ''],
    ['permission', { viewerRole: 'guest' }, 'a[href*="/pulse"]', 'Pulse', ''],
    ['feature', { workspaceSettings: workspaceSettings({ ai: false }) }, 'a[href*="/agent"]', 'Agent', ''],
    ['inbox count', { inboxUnreadCount: 3 }, 'a[href*="/inbox"] .nav-unread', '', '3'],
  ]
  it.each(cases)('shows a change to %s on the same render', (_, patch, selector, before, after) => {
    const update = mount()
    const value = () => document.querySelector(selector)?.textContent?.trim() ?? ''
    expect(value()).toBe(before)
    update(patch)
    expect(value()).toBe(after)
  })

  it('refreshes triage counts without redrawing navigation for equal results', async () => {
    vi.useFakeTimers()
    const read = vi.mocked(listIssueRecordGroups).mockResolvedValue({ groups: [{ value: 'team-1', count: 3 }] })
    const renders = vi.spyOn(layout, 'useSidebarLayout')
    try {
      const update = mount({ ...data, favorites: [], issueCollectionPaged: true, issues: [] })
      await act(async () => { await vi.advanceTimersByTimeAsync(160) })
      expect(document.querySelector('.team-links .nav-count')).toHaveTextContent('3')
      renders.mockClear()
      read.mockClear()
      update({ issues: [{ ...data.issues[0], title: 'Changed elsewhere', state: backlog }] })
      await act(async () => { await vi.advanceTimersByTimeAsync(160) })
      expect(read).toHaveBeenCalledOnce()
      expect(renders).not.toHaveBeenCalled()
    } finally { read.mockReset(); vi.useRealTimers() }
  })

  it('shows a renamed team and its new favorite on first menu use', async () => {
    const update = mount()
    update({ teams: [{ ...data.teams[0], name: 'Dispatch' }, second], favorites: [{ ...favorite, resourceType: 'team', resourceId: data.teams[0].id }] })
    expect(screen.getByRole('button', { name: 'Dispatch' })).toBeVisible()
    await userEvent.click(screen.getAllByRole('button', { name: 'Team menu' })[0])
    expect(await screen.findByRole('menuitem', { name: /^Unfavorite/ })).toBeVisible()
  })

  it('ignores a list reset without triage or favorites', () => {
    const renders = vi.spyOn(layout, 'useSidebarLayout')
    mount({ ...base, issueCollectionPaged: true })
    renders.mockClear()
    act(() => { window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: { workspaceKey: 'workspace', force: true } })) })
    expect(renders).toHaveBeenCalledTimes(0)
  })

  it('ignores an off-page revision when no team displays triage', () => {
    const renders = vi.spyOn(layout, 'useSidebarLayout')
    const update = mount({ ...base, issueCollectionPaged: true, issueCollectionRevision: 1 })
    renders.mockClear()
    update({ issueCollectionRevision: 2 })
    expect(renders).toHaveBeenCalledTimes(0)
  })

  it.each([[false, false], [true, false], [true, true]])('wakes a rescheduled snooze without another edit (paged %s, server only %s)', async (paged, serverOnly) => {
    vi.useFakeTimers()
    const read = vi.mocked(listIssueRecordGroups).mockResolvedValueOnce({ groups: [] })
      .mockResolvedValue({ groups: [{ value: 'team-1', count: 1 }] })
    const snoozed = (ms: number) => ({ ...base.issues[0], state: backlog, snoozedUntil: new Date(Date.now() + ms).toISOString() })
    try {
      const update = mount({ ...data, favorites: [], issueCollectionPaged: paged, issues: [snoozed(120_000)] })
      const issue = snoozed(30_000), issues = serverOnly ? [] : [issue]
      vi.mocked(listIssueRecords).mockResolvedValue({ items: [issue], total: 1, hasMore: false })
      update({ issues })
      render(<MemoryRouter><I18nProvider><TooltipProvider><TriagePage team={data.teams[0]} data={{ ...data, issues, issueCollectionPaged: paged }}/></TooltipProvider></I18nProvider></MemoryRouter>)
      await act(async () => { await vi.advanceTimersByTimeAsync(500) })
      expect(document.querySelector('.team-links .nav-count')).toBeNull()
      expect(screen.queryByText(issue.title)).toBeNull()
      await act(async () => { await vi.advanceTimersByTimeAsync(29_500) })
      await act(async () => { await vi.advanceTimersByTimeAsync(150) })
      expect(document.querySelector('.team-links .nav-count')).toHaveTextContent('1')
      expect(screen.getByText(issue.title)).toBeVisible()
      expect(screen.getByText('1 issue to triage')).toBeVisible()
      expect(document.title).toContain('(1)')
      expect(read).toHaveBeenCalledTimes(paged ? 2 : 0)
    } finally { read.mockReset(); vi.useRealTimers() }
  })

  it('keeps the teammate read window across a local title edit and promptly counts my state change', async () => {
    vi.useFakeTimers()
    const read = vi.mocked(listIssueRecordGroups).mockResolvedValue({ groups: [] })
    const advance = () => act(async () => { await vi.advanceTimersByTimeAsync(160) })
    let current: BootstrapData = { ...data, favorites: [], issueCollectionPaged: true, issues: [] }
    const update = mount(current)
    const edit = (actorId: string, id: string, version: number, state = backlog) => {
      const issue = { ...base.issues[0], id, identifier: id, version, title: 'Edit ' + version, state }
      const patch = applyRealtimePatch(current, { type: 'issue.updated', actorId, id, aggregateId: id,
        createdAt: issue.updatedAt, payload: { issue } })
      if (!patch.handled) throw Error('Missing issue edit')
      current = { ...current, issues: patch.data.issues }
      update({ issues: current.issues })
    }
    try {
      await advance()
      read.mockClear()
      edit(teammate.id, 'first', 1)
      await advance()
      expect(read).toHaveBeenCalledOnce()
      edit(viewer.id, 'first', 2)
      edit(teammate.id, 'second', 1)
      await advance()
      expect(read).toHaveBeenCalledOnce()
      edit(viewer.id, 'first', 3, base.issues[0].state)
      await advance()
      expect(read).toHaveBeenCalledTimes(2)
    } finally { read.mockReset(); vi.useRealTimers() }
  })

  it('counts a local issue when its snooze ends before the next issue update', () => {
    const until = Date.now() + 60_000
    const issue = { ...base.issues[0], state: backlog, snoozedUntil: new Date(until).toISOString() }
    const update = mount({ ...data, favorites: [], issues: [issue] })
    expect(document.querySelector('.team-links .nav-count')).toBeNull()
    vi.spyOn(Date, 'now').mockReturnValue(until + 1)
    update({ issues: [{ ...issue, snoozedUntil: undefined }] })
    expect(document.querySelector('.team-links .nav-count')).toHaveTextContent('1')
  })

  it('keeps favorites and triage still when another title changes', () => {
    const other = { ...data.issues[0], id: 'other', identifier: 'TST-2', state: backlog }
    const renders = vi.spyOn(layout, 'useSidebarLayout')
    const update = mount({ ...data, issues: [...data.issues, other] })
    renders.mockClear()
    update({ issues: [...data.issues, { ...other, title: 'Revised' }] })
    expect.soft(renders).toHaveBeenCalledTimes(0)
    expect(document.querySelector('.team-links .nav-count')).toHaveTextContent('1')
    update({ issues: data.issues })
    expect(document.querySelector('.team-links .nav-count')).toBeNull()
  })

  it('counts renders for parent, badge and route changes and keeps collapsed teams and language live', () => {
    const renders = vi.spyOn(layout, 'useSidebarLayout')
    const update = mount(data, true)
    const team = screen.getByRole('button', { name: 'Test team' })
    fireEvent.click(team)
    expect(team).toHaveAttribute('aria-expanded', 'false')
    renders.mockClear()
    update({})
    act(() => inboxUnread.set(0, 'workspace'))
    act(() => pulseUnread.set({ count: 0 }, 'workspace'))
    expect.soft(renders).toHaveBeenCalledTimes(0)
    act(() => inboxUnread.set(7, 'workspace'))
    expect(screen.getByLabelText('7 unread')).toBeVisible()
    act(() => pulseUnread.set({ count: 2 }, 'workspace'))
    expect(screen.getByLabelText('2 new pulse items')).toBeVisible()
    update({}, 'reviews')
    expect(screen.getByRole('link', { name: 'Reviews' })).toHaveClass('active')
    expect(team).toHaveAttribute('aria-expanded', 'false')
    fireEvent.click(screen.getByText('Translate'))
    expect(screen.getByRole('button', { name: '搜索' })).toBeVisible()
  })

  it('uses the current folder and favorite when dropping after a parent render', () => {
    const update = mount()
    const folder = { id: 'new', userId: viewer.id, name: 'Later', position: 0, createdAt: '', updatedAt: '' }
    update({ favoriteFolders: [folder] })
    vi.mocked(updateFavorite).mockResolvedValueOnce({ ...favorite, folderId: folder.id })
    const transfer = new Map<string, string>()
    const dataTransfer = { setData: transfer.set.bind(transfer), getData: transfer.get.bind(transfer) }
    fireEvent.dragStart(document.querySelector('.sidebar-favorite-link')!, { dataTransfer })
    fireEvent.drop(screen.getByText('Later').closest('.sidebar-favorite-folder')!, { dataTransfer })
    expect(updateFavorite).toHaveBeenCalledWith('issue', favorite.resourceId, { folderId: folder.id, position: 0 })
  })
})

it('names the unread badge and community link in Chinese', async ({ onTestFinished }) => {
  localStorage.setItem('flow:locale', 'zh-CN')
  onTestFinished(() => localStorage.removeItem('flow:locale'))
  const data = sidebarData({})
  render(sidebarTree({ ...data, teams: [{ ...data.teams[0], name: 'Community' }], inboxUnreadCount: 4 }))
  expect.soft(screen.queryByRole('button', { name: 'Community' })).toBeInTheDocument()
  expect.soft(screen.queryByLabelText('4 条未读')).toBeInTheDocument()
  await userEvent.setup().click(screen.getByRole('button', { name: '打开帮助菜单' }))
  expect(screen.getByText('社区')).toBeVisible()
})

it.for(['zh-CN', 'en-US'])('distinguishes inbox, review and draft badges in %s', (locale, { onTestFinished }) => {
  localStorage.setItem('flow:locale', locale)
  onTestFinished(() => localStorage.removeItem('flow:locale'))
  const draft = { id: 'draft', userId: viewer.id, type: 'issue', title: '草稿', body: '', createdAt: '', updatedAt: '' }
  render(sidebarTree({ ...sidebarData({}), reviewCount: 4, inboxUnreadCount: 2, drafts: [draft] }))
  const names = locale === 'zh-CN' ? ['2 条未读', '4 个评审', '1 份草稿'] : ['2 unread', '4 reviews', '1 draft']
  expect([...document.querySelectorAll('.nav-unread')].map(badge => badge.getAttribute('aria-label'))).toEqual(names)
})

it('keeps the active team name in Chinese navigation', ({ onTestFinished }) => {
  localStorage.setItem('flow:locale', 'zh-CN')
  onTestFinished(() => localStorage.removeItem('flow:locale'))
  const data = sidebarData({})
  const { container } = render(sidebarTree({ ...data, teams: [{ ...data.teams[0], name: 'Retired' }] }))
  expect(container.querySelector('.team-title')).toHaveAccessibleName('Retired')
})
