import { fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { MemoryRouter } from 'react-router-dom'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { I18nProvider } from '@/i18n/i18n'
import { makeBootstrap, teammate, viewer } from '@/test/fixtures'
import { toast } from '@/lib/toast'
import type { BootstrapData, User } from '@/types/flow'
import { WorkspaceDirectoryPage } from './workspace-directory-page'
import { memberDirectoryStorageKey } from './use-member-directory-preferences'

const agent = { id: 'app-1', name: 'flow-agent', displayName: 'Flow Agent', username: 'flow-agent', email: 'agent@apps.example.test', active: true, app: true } as User

function membersData(overrides: Partial<BootstrapData> = {}) {
  return makeBootstrap({
    viewerRole: 'admin',
    users: [viewer, teammate, agent],
    members: [
      { user: viewer, role: 'owner', status: 'active', joinedAt: '2026-01-02T10:00:00.000Z', lastSeenAt: '2026-09-01T10:00:00.000Z' },
      { user: teammate, role: 'member', status: 'active', joinedAt: '2026-02-03T10:00:00.000Z', lastSeenAt: '2026-03-04T10:00:00.000Z' },
      { user: agent, role: 'app', status: 'active', joinedAt: '2026-03-05T10:00:00.000Z', lastSeenAt: '2026-04-06T10:00:00.000Z' },
    ],
    invitations: [],
    teamMembers: [{ teamId: 'team-1', userId: viewer.id, role: 'owner', joinedAt: '2026-01-02T10:00:00.000Z' }],
    customers: [], customerRequests: [], favorites: [],
    ...overrides,
  } as Partial<BootstrapData>)
}

function renderMembers(data = membersData()) {
  const noop = vi.fn()
  return render(<I18nProvider><MemoryRouter><WorkspaceDirectoryPage
    kind="members" data={data} onOpenSidebar={noop} onNavigateTeamMembers={noop} onNavigateMember={noop} onNavigateTeam={noop}
    onNavigateTeamProjects={noop} onNavigateTeamCycles={noop} onNavigateTeamsSettings={noop} onNewTeam={noop}
    onCreateCustomer={vi.fn()} onUpdateCustomer={vi.fn()} onDeleteCustomer={vi.fn()} onOpenCustomer={noop} onReload={vi.fn().mockResolvedValue(undefined)}
  /></MemoryRouter></I18nProvider>)
}

const rowFor = (name: string) => screen.getByText(name, { selector: 'strong' }).closest('.workspace-directory-member-row') as HTMLElement

beforeEach(() => localStorage.clear())

describe('workspace members directory', () => {
  it('shows a plain Members title and lists applications inline with members', () => {
    renderMembers()
    const header = screen.getByRole('banner')
    expect(within(header).getByRole('heading', { name: 'Members' })).toBeInTheDocument()
    expect(header.querySelector('small')).toBeNull()
    expect(screen.queryByRole('button', { name: 'Applications' })).toBeNull()
    expect(within(header).getByRole('button', { name: 'Invite members' })).toHaveClass('is-ghost')

    const app = rowFor('Flow Agent')
    expect(app).toHaveTextContent('flow-agent')
    expect(within(app).getByText('Application')).toBeInTheDocument()
    expect(within(app).getByTitle('Last seen Apr 6, 2026')).toHaveTextContent('Apr 6')

    const owner = rowFor('Viewer')
    expect(within(owner).getByText('Owner')).toHaveClass('workspace-member-role')
    expect(within(owner).getByText('Online')).toBeInTheDocument()
    expect(within(owner).getByRole('button', { name: 'Open team Test team' })).toHaveTextContent('TST')
    expect(owner.querySelector('time[title^="Joined Jan 2, "]')).toHaveTextContent('Jan 2')
    expect(within(rowFor('Teammate')).getByText('Member')).not.toHaveClass('workspace-member-role')
  })

  it('shows full name over username and the reference app status badges', () => {
    const skyler = { id: 'user-3', name: 'Skyler Anderson', displayName: 'Skyler Anderson', username: 'bcgroupdev', email: 'bcgroupdev@gmail.com', active: true } as User
    const guest = { id: 'user-4', name: 'Gia Guest', displayName: 'Gia Guest', email: 'Gia.Guest@example.test', active: true } as User
    const gone = { id: 'user-5', name: 'Sam Suspended', displayName: 'Sam Suspended', email: 'sam@example.test', active: true } as User
    renderMembers(membersData({
      users: [viewer, teammate, agent, skyler, guest, gone],
      members: [
        { user: viewer, role: 'owner', status: 'active', joinedAt: '2026-01-02T10:00:00.000Z' },
        { user: teammate, role: 'admin', status: 'active', joinedAt: '2026-01-02T10:00:00.000Z' },
        { user: agent, role: 'app', status: 'active', joinedAt: '2026-01-02T10:00:00.000Z' },
        { user: skyler, role: 'member', status: 'active', joinedAt: '2026-01-02T10:00:00.000Z' },
        { user: guest, role: 'guest', status: 'active', joinedAt: '2026-01-02T10:00:00.000Z' },
        { user: gone, role: 'member', status: 'suspended', joinedAt: '2026-01-02T10:00:00.000Z' },
      ],
      invitations: [{ id: 'invite-1', workspaceId: 'workspace-1', email: 'new@example.test', role: 'member', teamIds: [], status: 'pending', inviterId: viewer.id, expiresAt: '', createdAt: '2026-01-02T10:00:00.000Z' }],
    } as Partial<BootstrapData>))
    const identity = (name: string) => rowFor(name).querySelector('.workspace-member-identity small')
    expect(identity('Skyler Anderson')).toHaveTextContent(/^bcgroupdev$/)
    expect(identity('Gia Guest')).toHaveTextContent(/^gia.guest$/)
    const badge = (name: string, label: string) => within(rowFor(name)).getByText(label)
    expect(badge('Viewer', 'Owner')).toHaveClass('workspace-member-role')
    expect(badge('Teammate', 'Admin')).toHaveClass('workspace-member-role')
    expect(badge('Flow Agent', 'Application')).toHaveClass('workspace-member-role')
    expect(badge('Gia Guest', 'Guest')).toHaveClass('workspace-member-role')
    expect(within(rowFor('Sam Suspended')).getAllByText('Suspended')[0]).toHaveClass('workspace-member-role')
    expect(within(rowFor('new@example.test')).getByText('Invited')).toHaveClass('workspace-member-role')
    expect(within(rowFor('new@example.test')).getAllByText('new@example.test')).toHaveLength(1)
    expect(within(rowFor('Skyler Anderson')).getByText('Member')).not.toHaveClass('workspace-member-role')
  })

  it('shows team keys with a +N chip and sizes the Teams column to the longest key', () => {
    const teams = [
      { ...makeBootstrap().teams[0], id: 'team-1', key: 'DESIGN', name: 'Design' },
      { ...makeBootstrap().teams[0], id: 'team-2', key: 'FLO', name: 'Flow' },
      { ...makeBootstrap().teams[0], id: 'team-3', key: 'OPS', name: 'Operations' },
    ]
    renderMembers(membersData({
      teams,
      teamMembers: teams.map(team => ({ teamId: team.id, userId: viewer.id, role: 'member' as const, joinedAt: '' })),
    } as Partial<BootstrapData>))
    const teamsCell = rowFor('Viewer').querySelector('.workspace-member-teams') as HTMLElement
    expect(within(teamsCell).getByRole('button', { name: 'Open team Design' })).toHaveTextContent(/^DESIGN$/)
    const more = within(teamsCell).getByText('+2')
    expect(more).toHaveClass('workspace-member-teams__more')
    expect(more).toHaveAttribute('title', 'DESIGN · Design, FLO · Flow, OPS · Operations')
    const table = document.querySelector('.workspace-members-table') as HTMLElement
    expect(table.style.getPropertyValue('--member-columns')).toContain('max(71px, calc(6ch + 76px))')
  })

  it('keeps the Teams column at the reference app\'s 71px when nobody needs a +N chip', () => {
    const teams = [{ ...makeBootstrap().teams[0], id: 'team-1', key: 'OPS', name: 'Operations' }]
    renderMembers(membersData({
      teams,
      teamMembers: [{ teamId: 'team-1', userId: viewer.id, role: 'member' as const, joinedAt: '' }],
    } as Partial<BootstrapData>))
    const table = document.querySelector('.workspace-members-table') as HTMLElement
    expect(table.style.getPropertyValue('--member-columns')).toContain('max(71px, calc(3ch + 34px))')
  })

  it('persists display options that reorder rows and hide columns', async () => {
    const user = userEvent.setup()
    const first = renderMembers()
    const columns = () => document.querySelector('.workspace-members-columns') as HTMLElement
    expect(within(columns()).getByRole('button', { name: 'Order by Name, sorted ascending' })).toBeInTheDocument()
    await user.click(screen.getByRole('button', { name: 'Display options' }))
    await user.click(screen.getByRole('button', { name: 'Choose ordering' }))
    await user.click(screen.getByRole('menuitem', { name: 'Joined' }))
    await user.click(screen.getByRole('button', { name: 'Teams' }))
    expect(screen.getByRole('button', { name: 'Teams' })).toHaveAttribute('aria-pressed', 'false')
    expect(within(columns()).getByRole('button', { name: 'Order by Joined, sorted ascending' })).toBeInTheDocument()
    expect(within(columns()).queryByText('Teams')).toBeNull()
    expect(screen.queryByRole('button', { name: 'Open team Test team' })).toBeNull()
    expect([...document.querySelectorAll('.workspace-member-identity strong')].map(node => node.textContent)).toEqual(['Viewer', 'Teammate', 'Flow Agent'])
    expect(JSON.parse(localStorage.getItem(memberDirectoryStorageKey('workspace-1', viewer.id))!)).toEqual({ ordering: 'joined', descending: false, columns: ['status', 'joined'] })

    first.unmount()
    renderMembers()
    expect(within(columns()).getByRole('button', { name: 'Order by Joined, sorted ascending' })).toBeInTheDocument()
    await user.click(within(columns()).getByRole('button', { name: 'Order by Joined, sorted ascending' }))
    expect([...document.querySelectorAll('.workspace-member-identity strong')].map(node => node.textContent)).toEqual(['Flow Agent', 'Teammate', 'Viewer'])
  })

  it('filters by status from the Status submenu with per-status counts', async () => {
    const user = userEvent.setup()
    renderMembers()
    await user.click(screen.getByRole('button', { name: 'Add filter' }))
    expect(screen.getByRole('menuitem', { name: 'Advanced filter' })).toBeInTheDocument()
    await user.hover(screen.getByRole('menuitem', { name: 'Status' }))
    const admin = await screen.findByRole('menuitemcheckbox', { name: /Admin/ })
    expect(admin).toHaveTextContent('1 member')
    expect(screen.getByRole('menuitemcheckbox', { name: /Member/ })).toHaveTextContent('1 member')
    expect(screen.getByRole('menuitemcheckbox', { name: /Guest/ })).not.toHaveTextContent(/member/)
    // jsdom has no submenu geometry for Radix's pointer grace polygon, so choose with the keyboard.
    admin.focus()
    await user.keyboard('{Enter}')
    await waitFor(() => expect(document.querySelectorAll('.workspace-directory-member-row')).toHaveLength(1))
    expect(rowFor('Viewer')).toBeInTheDocument()
  })

  it('opens the shared invite dialog from Invite members', async () => {
    const user = userEvent.setup()
    renderMembers()
    await user.click(screen.getByRole('button', { name: 'Invite members' }))
    expect(await screen.findByRole('dialog', { name: 'Invite to your workspace' })).toBeInTheDocument()
  })
})

describe('workspace teams directory', () => {
  const teamsData = () => {
    const base = makeBootstrap()
    const teams = [
      { ...base.teams[0], id: 'team-1', key: 'ENG', name: 'Engineering' },
      { ...base.teams[0], id: 'team-2', key: 'DES', name: 'Design' },
    ]
    return makeBootstrap({
      viewerRole: 'admin',
      teams,
      teamMembers: [{ teamId: 'team-1', userId: viewer.id, role: 'owner', joinedAt: '2026-01-02T10:00:00.000Z' }],
      teamSettings: { 'team-1': { teamId: 'team-1', description: 'Builds the product' } },
      customers: [], customerRequests: [], favorites: [], invitations: [], members: [],
    } as unknown as Partial<BootstrapData>)
  }
  const teamsPage = (data: BootstrapData, onNavigateTeam = vi.fn()) => {
    const noop = vi.fn()
    return <I18nProvider><MemoryRouter><WorkspaceDirectoryPage
      kind="teams" data={data} onOpenSidebar={noop} onNavigateTeamMembers={noop} onNavigateMember={noop} onNavigateTeam={onNavigateTeam}
      onNavigateTeamProjects={noop} onNavigateTeamCycles={noop} onNavigateTeamsSettings={noop} onNewTeam={noop}
      onCreateCustomer={vi.fn()} onUpdateCustomer={vi.fn()} onDeleteCustomer={vi.fn()} onOpenCustomer={noop} onReload={vi.fn().mockResolvedValue(undefined)}
    /></MemoryRouter></I18nProvider>
  }
  const renderTeams = (data = teamsData()) => render(teamsPage(data))

  it('keeps the directory team name and title in Chinese', () => {
    localStorage.setItem('flow:locale', 'zh-CN')
    const data = teamsData()
    const { container } = renderTeams({ ...data, teams: [{ ...data.teams[0], name: 'Retired' }] })
    const identity = container.querySelector('.workspace-team-identity')
    expect.soft(identity).toHaveTextContent('Retired')
    expect(identity).toHaveAttribute('title', 'Retired')
  })

  it('skips retained team glyphs during directory search and uses the refreshed first menu', async () => {
    const user = userEvent.setup()
    const data = teamsData()
    const glyph = vi.spyOn(await import('@/components/views/view-icon-picker'), 'ViewGlyph')
    const toggle = vi.spyOn(await import('@/lib/favorites'), 'toggleFavoriteFor').mockResolvedValue(undefined)
    try {
      const view = renderTeams(data)
      expect(glyph).toHaveBeenCalled()
      glyph.mockClear()
      await user.type(screen.getByRole('searchbox', { name: 'Find teams' }), 'Eng')
      expect(screen.queryByText('Design')).toBeNull()
      expect(glyph).toHaveBeenCalledTimes(0)
      const team = { ...data.teams[0], name: 'Engine', key: 'NEW', color: '#ff8800' }
      const favorite = { id: 'fav', userId: viewer.id, resourceType: 'team', resourceId: team.id, position: 0, createdAt: '' }
      const current = { ...data, teams: [team], teamMembers: [], projects: [], favorites: [favorite] }
      view.rerender(teamsPage(current))
      expect(screen.getByText('Engine')).toBeVisible()
      expect(screen.getByRole('button', { name: 'Join' })).toBeEnabled()
      expect(screen.getByLabelText('Open team projects page')).toHaveTextContent('0')
      await user.click(screen.getByLabelText('Open menu'))
      expect(await screen.findByText('Team settings')).toHaveAttribute('href', '/workspace/settings/teams/NEW')
      await user.click(screen.getByText('Unfavorite'))
      expect(toggle).toHaveBeenCalledWith(current, 'team', team.id, undefined, true)
    } finally { glyph.mockRestore(); toggle.mockRestore() }
  })

  it('opens the team row menu on a standalone click without navigating to the team', () => {
    const navigate = vi.fn()
    render(teamsPage(teamsData(), navigate))
    fireEvent.click(screen.getAllByLabelText('Open menu')[0])
    expect(within(screen.getByRole('menu')).getByRole('menuitem', { name: 'Favorite' })).toHaveFocus()
    expect(navigate).not.toHaveBeenCalled()
  })

  it('uses the reference app\'s header, search and default columns', () => {
    renderTeams()
    // Like the reference app, the visible "New team" button is announced as "Create new team".
    expect(screen.getByRole('button', { name: 'Create new team' })).toHaveClass('is-ghost')
    expect(screen.getByRole('button', { name: 'Create new team' })).toHaveTextContent('New team')
    expect(screen.getByRole('searchbox', { name: 'Find teams' })).toHaveAttribute('placeholder', 'Find teams…')
    expect(screen.queryByText(/^\d+ teams?$/)).not.toBeInTheDocument()
    const header = document.querySelector('.workspace-team-columns') as HTMLElement
    expect(within(header).getByRole('button', { name: 'Order by Name' })).toBeInTheDocument()
    expect([...header.querySelectorAll('span')].map(span => span.textContent).filter(Boolean)).toEqual(['Description', 'Membership', 'Members', 'Active projects'])
    expect(screen.getByText('Builds the product')).toHaveClass('workspace-team-description')
    expect(screen.getByText('ENG')).toBeInTheDocument()
    // The membership chip: a filled check glyph, then the label in its own block (it sets the label's baseline).
    const joined = document.querySelector('span.workspace-team-joined') as HTMLElement
    expect(joined.firstElementChild?.tagName.toLowerCase()).toBe('svg')
    expect(joined.firstElementChild?.getAttribute('fill')).toBe('currentColor')
    expect(joined.lastElementChild).toHaveTextContent('Joined')
    // The search field draws the filled search glyph, not a stroked one.
    expect(screen.getByRole('searchbox', { name: 'Find teams' }).previousElementSibling?.getAttribute('stroke')).toBeNull()
  })

  it('offers joining only where neither the team nor a parent team requires an invitation', () => {
    const base = teamsData()
    renderTeams({
      ...base, viewerRole: 'member', teamMembers: [],
      teams: [...base.teams, { ...base.teams[1], id: 'team-3', key: 'OPS', name: 'Operations' }],
      teamSettings: {
        'team-1': { teamId: 'team-1', membershipRestriction: 'owners' },
        'team-2': { teamId: 'team-2', membershipRestriction: 'open' },
        'team-3': { teamId: 'team-3', membershipRestriction: 'open', parentTeamId: 'team-1' },
      },
    } as unknown as BootstrapData)
    const join = (name: string) => within(screen.getByText(name, { selector: 'strong' }).closest('.workspace-team-row') as HTMLElement).getByRole('button', { name: 'Join' })
    expect(join('Design')).toBeEnabled()
    expect(join('Engineering')).toBeDisabled()
    expect(join('Operations')).toBeDisabled()
    expect(join('Operations')).toHaveAttribute('title', 'This team requires an invitation')
  })

  it('leaves the answer to the server where a parent team is not shown', () => {
    const base = teamsData()
    renderTeams({
      ...base, viewerRole: 'member', teamMembers: [],
      teamSettings: { 'team-2': { teamId: 'team-2', membershipRestriction: 'open', parentTeamId: 'team-hidden' } },
    } as unknown as BootstrapData)
    expect(within(screen.getByText('Design', { selector: 'strong' }).closest('.workspace-team-row') as HTMLElement).getByRole('button', { name: 'Join' })).toBeEnabled()
  })

  it('shows the server’s answer when joining is refused', async () => {
    vi.spyOn(globalThis, 'fetch').mockImplementation(async () => new Response(JSON.stringify({ error: 'This team requires an invitation' }), { status: 403, headers: { 'Content-Type': 'application/json' } }))
    const error = vi.spyOn(toast, 'error')
    renderTeams({ ...teamsData(), viewerRole: 'member' } as BootstrapData)
    await userEvent.click(screen.getByRole('button', { name: 'Join' }))
    await waitFor(() => expect(error).toHaveBeenCalledWith('This team requires an invitation'))
    vi.restoreAllMocks()
  })

  it('hides the default Name sort arrow until hover; the first click chooses A–Z, the next flips it', async () => {
    const user = userEvent.setup()
    renderTeams()
    const header = document.querySelector('.workspace-team-columns') as HTMLElement
    const name = within(header).getByRole('button', { name: 'Order by Name' })
    expect(name).not.toHaveClass('is-sorted')
    const order = () => [...document.querySelectorAll('.workspace-team-row strong')].map(node => node.textContent)
    expect(order()).toEqual(['Design', 'Engineering'])
    await user.click(name)
    expect(within(header).getByRole('button', { name: 'Order by Name, sorted ascending' })).toHaveClass('is-sorted')
    expect(order()).toEqual(['Design', 'Engineering'])
    await user.click(within(header).getByRole('button', { name: 'Order by Name, sorted ascending' }))
    expect(within(header).getByRole('button', { name: 'Order by Name, sorted descending' })).toHaveClass('is-sorted')
    expect(order()).toEqual(['Engineering', 'Design'])
    await user.click(within(header).getByRole('button', { name: 'Order by Name, sorted descending' }))
    expect(within(header).getByRole('button', { name: 'Order by Name, sorted ascending' })).toHaveClass('is-sorted')
  })

  it('filters teams by name or key from the search field', async () => {
    const user = userEvent.setup()
    renderTeams()
    await user.type(screen.getByRole('searchbox', { name: 'Find teams' }), 'des')
    expect(screen.getByText('Design', { selector: 'strong' })).toBeInTheDocument()
    expect(screen.queryByText('Engineering', { selector: 'strong' })).not.toBeInTheDocument()
    await user.clear(screen.getByRole('searchbox', { name: 'Find teams' }))
    await user.type(screen.getByRole('searchbox', { name: 'Find teams' }), 'eng')
    expect(screen.getByText('Engineering', { selector: 'strong' })).toBeInTheDocument()
    expect(screen.queryByText('Design', { selector: 'strong' })).not.toBeInTheDocument()
  })

  const treeData = () => {
    const data = teamsData()
    const base = data.teams[0]
    return { ...data,
      teams: [...data.teams, { ...base, id: 'team-3', key: 'WEB', name: 'Web' }, { ...base, id: 'team-4', key: 'API', name: 'Api' }],
      teamSettings: { ...data.teamSettings, 'team-3': { teamId: 'team-3', parentTeamId: 'team-1' }, 'team-4': { teamId: 'team-4', parentTeamId: 'team-1' } },
    } as unknown as BootstrapData
  }
  const rowOf = (name: string) => screen.getByText(name, { selector: 'strong' }).closest('.workspace-team-row') as HTMLElement
  const names = () => [...document.querySelectorAll('.workspace-team-row strong')].map(node => node.textContent)

  it('draws sub-teams as a tree under their parent, collapsing it after the key and remembering it', async () => {
    const user = userEvent.setup()
    const view = renderTeams(treeData())
    expect(names()).toEqual(['Design', 'Engineering', 'Api', 'Web'])
    const parent = rowOf('Engineering')
    // The parent's guide drops from under its icon; the first child's level runs on, the last child's ends in the curve.
    expect(parent.querySelector('.workspace-team-tree-line[data-branch]')).not.toBeNull()
    expect(rowOf('Api').querySelector('.workspace-team-tree-line[data-continues]')).not.toBeNull()
    expect(rowOf('Web').querySelector('.workspace-team-tree-line:not([data-continues])')).not.toBeNull()
    expect(rowOf('Web').querySelector('.workspace-team-tree-elbow')).not.toBeNull()
    expect(rowOf('Design').querySelector('.workspace-team-tree-line, .workspace-team-expand')).toBeNull()
    const toggle = within(parent).getByRole('button', { name: 'Collapse team' })
    expect(toggle.previousElementSibling).toHaveTextContent('ENG')
    await user.click(toggle)
    expect(names()).toEqual(['Design', 'Engineering'])
    expect(rowOf('Engineering').querySelector('.workspace-team-tree-line')).toBeNull()
    view.unmount()
    renderTeams(treeData())
    expect(names()).toEqual(['Design', 'Engineering'])
    await user.click(within(rowOf('Engineering')).getByRole('button', { name: 'Expand team' }))
    expect(names()).toEqual(['Design', 'Engineering', 'Api', 'Web'])
  })

  it('reverses sub-teams with a descending order and keeps a matching sub-team under its dimmed parent', async () => {
    const user = userEvent.setup()
    renderTeams(treeData())
    const header = document.querySelector('.workspace-team-columns') as HTMLElement
    await user.click(within(header).getByRole('button', { name: 'Order by Name' }))
    await user.click(within(header).getByRole('button', { name: 'Order by Name, sorted ascending' }))
    expect(names()).toEqual(['Engineering', 'Web', 'Api', 'Design'])
    await user.type(screen.getByRole('searchbox', { name: 'Find teams' }), 'web')
    expect(names()).toEqual(['Engineering', 'Web'])
    expect(rowOf('Engineering')).toHaveAttribute('data-context')
    expect(rowOf('Web')).not.toHaveAttribute('data-context')
    expect(screen.queryByRole('button', { name: /^(Collapse|Expand) team$/ })).toBeNull()
    // A matching parent keeps all of its sub-teams.
    await user.clear(screen.getByRole('searchbox', { name: 'Find teams' }))
    await user.type(screen.getByRole('searchbox', { name: 'Find teams' }), 'eng')
    expect(names()).toEqual(['Engineering', 'Web', 'Api'])
    expect(rowOf('Engineering')).not.toHaveAttribute('data-context')
  })

  it('migrates saved v1 column preferences to show the ID and drop the Cycle default', () => {
    localStorage.setItem('flow:team-directory:workspace-1:' + viewer.id, JSON.stringify({ ordering: 'name', descending: false, columns: ['membership', 'members', 'cycle', 'projects'] }))
    renderTeams()
    const header = document.querySelector('.workspace-team-columns') as HTMLElement
    expect(within(header).queryByText('Cycle')).not.toBeInTheDocument()
    expect(screen.getByText('ENG')).toBeInTheDocument()
  })
})

it('localizes the member team action while keeping the team name', ({ onTestFinished }) => {
  localStorage.setItem('flow:locale', 'zh-CN')
  onTestFinished(() => localStorage.removeItem('flow:locale'))
  const { container } = renderMembers(membersData({ teams: [{ ...makeBootstrap().teams[0], id: 'team-1', name: 'Retired' }] }))
  const button = container.querySelector('button[title="Retired"]')
  expect(button).toHaveAccessibleName('打开团队 Retired')
})
