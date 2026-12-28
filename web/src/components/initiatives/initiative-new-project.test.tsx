import * as menus from './initiative-header-menus'
import { setViewerCanEditInitiatives } from '@/lib/initiative-permission'
import { loadStyleRules, testLocalizedStyle } from '@/test/localized-styles'
import * as shared from './initiative-shared'
import { fireEvent, render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { MemoryRouter } from 'react-router-dom'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { I18nProvider } from '@/i18n/i18n'
import * as icons from '@/components/issue/issue-icons'
import * as pickers from '@/components/projects-page/project-property-picker'
import * as dialog from '@/components/projects-page/new-project-dialog'
import { parseAppRoute } from '@/lib/app-routes'
import { savedViewLink } from '@/lib/search-result-link'
import { createProject } from '@/lib/api'
import { makeBootstrap, project, viewer } from '@/test/fixtures'
import { stubEditorEnvironment } from '@/test/mention-host-harness'
import type { Initiative, ProjectTemplate, ProjectUpdate, SavedView } from '@/types/flow'
import { InitiativeDetailPage } from './initiative-detail-page'

const initiative = {
  id: 'initiative-1', slugId: 'ini-1', name: 'Roadmap', summary: '', description: '', icon: 'Initiative', color: '#d6a526', status: 'active', priority: 2, priorityLabel: 'High',
  health: 'noUpdate', contributingTeamIds: [], labelIds: [], projectIds: [], resources: [], comments: [], favorite: false, subscribed: false,
  notificationRules: { descriptionChanges: true, newUpdate: true, allProjectUpdates: false }, updateSchedule: { cadence: 'none', weekday: 1, timeRange: '09:00-12:00' },
  descriptionHistory: [], createdAt: '', updatedAt: '',
} as unknown as Initiative
const other = { ...initiative, id: 'initiative-2', name: 'Platform' }
const template = { id: 'template-1', name: 'Launch', description: '', summary: '', priority: 0, initiativeIds: ['initiative-2', 'initiative-gone'] } as unknown as ProjectTemplate

function mount(users = makeBootstrap().users, projects: typeof project[] = [], current = initiative, savedViews: SavedView[] = []) {
  const data = makeBootstrap({ users, initiatives: [current, other] })
  const onUpdate = vi.fn()
  const props = {
    ...data, data, initiative: current, initiativeUpdates: [], documents: [], projects, projectTemplates: [template], savedViews, tab: 'projects', onCreateProject: createProject, onUpdate,
  } as unknown as Parameters<typeof InitiativeDetailPage>[0]
  render(<MemoryRouter><I18nProvider><InitiativeDetailPage {...props}/></I18nProvider></MemoryRouter>)
  return onUpdate
}

describe('a new project of an initiative', () => {
  function linkedDetail(tab: 'projects' | 'overview') {
    const current = { ...initiative, projectIds: [project.id] }
    const data = makeBootstrap({ initiatives: [current], projects: [project] })
    type Detail = Parameters<typeof InitiativeDetailPage>[0]
    const props = { ...data, data, initiative: current, initiativeUpdates: [], documents: [], projectTemplates: [], savedViews: [], tab } as unknown as Detail
    return (changes: Partial<Detail> = {}) => <MemoryRouter><I18nProvider><InitiativeDetailPage {...props} {...changes}/></I18nProvider></MemoryRouter>
  }

  it('keeps initiative menus idle and uses the current hierarchy, directory and shortcuts', async ({ onTestFinished }) => {
    const actions = vi.spyOn(menus, 'InitiativeActionsMenu')
    const bell = vi.spyOn(menus, 'InitiativeNotificationMenu')
    onTestFinished(() => { actions.mockRestore(); bell.mockRestore() })
    const page = linkedDetail('projects')
    const user = userEvent.setup()
    const view = render(page())
    const changes: Parameters<typeof page>[0] = {}
    const refresh = (patch: Parameters<typeof page>[0]) => {
      Object.assign(changes, patch)
      view.rerender(page(changes))
    }
    expect(actions).toHaveBeenCalled()
    expect(bell).toHaveBeenCalled()
    actions.mockClear()
    bell.mockClear()
    const initialUpdate = vi.fn()
    refresh({ data: makeBootstrap(), onUpdate: initialUpdate, onCreateReminder: vi.fn() })
    expect.soft(actions.mock.calls.length).toBe(0)
    expect.soft(bell.mock.calls.length).toBe(0)
    for (const patch of [{ users: [viewer] }, { teams: [] }, { labels: [] }, { viewer: { ...viewer } }]) {
      actions.mockClear()
      refresh(patch)
      expect(actions.mock.lastCall?.[0]).toMatchObject(patch)
    }
    refresh({ projects: [] })
    expect(actions.mock.lastCall?.[0].pulseSubscribed).toBe(false)
    expect(bell.mock.lastCall?.[0].pulseSubscribed).toBe(false)
    const current = { ...initiative, name: 'Renamed', favorite: true, subscribed: true }
    refresh({ initiative: current })
    expect(screen.getByLabelText('Setup initiative notifications')).toHaveClass('is-active')
    const favorite = () => fireEvent.keyDown(document.body, { code: 'KeyF', key: 'ƒ', altKey: true })
    favorite()
    expect(initialUpdate).toHaveBeenCalledExactlyOnceWith(current.id, { favorite: false })
    const update = vi.fn()
    refresh({ onUpdate: update })
    favorite()
    expect(update).toHaveBeenCalledExactlyOnceWith(current.id, { favorite: false })
    expect(initialUpdate).toHaveBeenCalledOnce()
    refresh({ initiatives: [current, other] })
    fireEvent.keyDown(document.body, { code: 'KeyP', key: 'P', ctrlKey: true, shiftKey: true })
    await screen.findByRole('menuitemcheckbox', { name: /Platform/ })
    refresh({ initiatives: [current, { ...other, name: 'New parent' }] })
    await user.click(screen.getByRole('menuitemcheckbox', { name: /New parent/ }))
    expect(update).toHaveBeenCalledWith(current.id, { parentInitiativeIds: [other.id] })
  })

  it('keeps the reminder search and roadmap offset and applies live project permissions', async ({ onTestFinished }) => {
    const user = userEvent.setup()
    const page = linkedDetail('projects')
    const view = render(page())
    const roadmap = view.container.querySelector('.li-roadmap')!
    roadmap.scrollLeft = 246
    fireEvent.keyDown(document.body, { code: 'KeyH', key: 'H', shiftKey: true })
    const query = await screen.findByPlaceholderText(/Try: 4 pm/)
    await user.type(query, '2 days')
    view.rerender(page({ data: makeBootstrap() }))
    expect(query).toHaveFocus()
    expect(query).toHaveValue('2 days')
    await user.keyboard('{Escape}{Escape}')
    onTestFinished(() => setViewerCanEditInitiatives(true))
    await user.click(screen.getByLabelText('Add project'))
    expect(screen.getByText('Create new project…')).toBeVisible()
    setViewerCanEditInitiatives(false)
    view.rerender(page({ data: makeBootstrap() }))
    expect(screen.queryByText('Create new project…')).toBeNull()
    expect(screen.getByText('Add existing projects…')).toBeVisible()
    expect(view.container.querySelector('.li-roadmap')?.scrollLeft).toBe(246)
  })

  it('creates a child from Projects using the current tab handler', async () => {
    const page = linkedDetail('projects')
    const view = render(page({ onTabChange: vi.fn() }))
    const user = userEvent.setup()
    await user.click(screen.getByLabelText('Initiative actions'))
    const change = vi.fn()
    view.rerender(page({ onTabChange: change }))
    await user.click(screen.getByRole('menuitem', { name: /Sub-initiatives/ }))
    await user.click(await screen.findByRole('menuitem', { name: /Create new…/ }))
    expect(change).toHaveBeenCalledWith('overview')
  })

  it('keeps initiative properties idle and uses a renamed owner and latest status action on first open', async () => {
    const draws = vi.spyOn(shared, 'InitiativeProperties')
    const key = 'flow:initiative:initiative-1:details'
    localStorage.setItem(key, 'true')
    try {
      const page = linkedDetail('projects')
      const current = { ...initiative, owner: viewer }
      const view = render(page({ initiative: current, onUpdate: vi.fn() }))
      expect(draws).toHaveBeenCalled()
      draws.mockClear()
      view.rerender(page({ initiative: current, data: makeBootstrap(), onUpdate: vi.fn() }))
      expect.soft(draws).not.toHaveBeenCalled()
      const users = [{ ...viewer, displayName: 'New owner name' }]
      const update = vi.fn().mockResolvedValue(undefined)
      view.rerender(page({ initiative: current, users, onUpdate: vi.fn() }))
      view.rerender(page({ initiative: current, users, onUpdate: update }))
      const sidebar = view.container.querySelector('.li-detail-sidebar')!
      expect(sidebar).toHaveTextContent('New owner name')
      await userEvent.click(sidebar.querySelector<HTMLElement>('[aria-label="Active"]')!)
      await userEvent.click(await screen.findByText('Planned'))
      expect(update).toHaveBeenCalledWith(current.id, { status: 'planned' })
    } finally { draws.mockRestore(); localStorage.removeItem(key) }
  })

  it.each(['projects', 'overview'] as const)('%s follows the user directory for the project lead', tab => {
    const detail = linkedDetail(tab)
    const view = render(detail())
    const data = makeBootstrap({ users: [{ ...viewer, displayName: 'New lead', avatarUrl: '/new.png' }] })
    view.rerender(detail({ data, users: data.users }))
    const avatar = view.container.querySelector('.li-roadmap-metadata .avatar, .li-detail-project-row .avatar')!
    expect(avatar).toHaveAttribute('aria-label', 'New lead')
    expect(avatar.querySelector('img')).toHaveAttribute('src', '/new.png')
    view.rerender(detail({ users: [] }))
    expect(avatar).toHaveAttribute('aria-label', viewer.displayName)
  })

  it('matches project status headings and counts to the overview rows', async ({ onTestFinished }) => {
    localStorage.setItem('flow:locale', 'zh-CN')
    onTestFinished(() => localStorage.removeItem('flow:locale'))
    const detail = linkedDetail('overview')
    const view = render(detail({ projectStatuses: [{ ...project.status, name: 'Review' }] }))
    expect.soft(view.container.querySelector('.li-project-group > button')).toHaveTextContent('Review')
    view.rerender(detail())
    const toggle = screen.queryByRole('button', { name: '打开目标详情' })
    if (toggle) await userEvent.click(toggle)
    await userEvent.click(screen.getByRole('tab', { name: '状态' }))
    expect(view.container.querySelector('.li-progress-rows')).toHaveTextContent('进行中')
  })

  it('shows the current status in the overview and falls back to the project status', () => {
    const detail = linkedDetail('overview')
    const view = render(detail({ projectStatuses: [{ ...project.status, name: 'Ongoing' }] }))
    const row = () => view.container.querySelector('.li-detail-project-row')
    expect(row()).toHaveTextContent('Ongoing')
    view.rerender(detail({ projectStatuses: [] }))
    expect(row()).toHaveTextContent(project.status.name)
  })

  it('keeps roadmap status selected after a directory rename', async () => {
    const detail = linkedDetail('projects')
    const view = render(detail())
    const projectStatuses = [{ ...project.status, name: 'Ongoing', color: '#abc123' }]
    view.rerender(detail({ data: makeBootstrap({ projectStatuses }), projectStatuses }))
    await userEvent.click(screen.getByRole('combobox', { name: 'Change Project one status' }))
    expect(screen.getByRole('option', { name: /Ongoing/ })).toHaveAttribute('aria-checked', 'true')
  })

  it.each(['{Enter}', ' ', '{ArrowDown}'])('first status combobox %s opens, Escape returns focus', async key => {
    render(linkedDetail('projects')())
    const trigger = screen.getByRole('combobox', { name: 'Change Project one status' })
    trigger.focus()
    await userEvent.keyboard(key)
    expect(trigger).toHaveAttribute('aria-expanded', 'true')
    await userEvent.keyboard('{Escape}')
    await waitFor(() => expect(trigger).toHaveFocus())
  })

  it('does not repeat fixed project pickers on viewport, focus or callback changes', () => {
    const renders = vi.spyOn(pickers, 'ProjectPropertyPicker')
    try {
      const detail = linkedDetail('projects')
      const view = render(detail())
      expect(renders).toHaveBeenCalledTimes(3)
      renders.mockClear()
      const roadmap = view.container.querySelector('.li-roadmap')!
      Object.defineProperties(roadmap, { clientWidth: { value: 800 }, clientHeight: { value: 500 } })
      fireEvent.scroll(roadmap, { target: { scrollLeft: 800 } })
      fireEvent.focus(screen.getByRole('button', { name: 'Open Project one' }))
      view.rerender(detail({ onUpdateProject: vi.fn(), onOpenProject: vi.fn() }))
      view.rerender(detail({ projects: [structuredClone(project)], projectStatuses: [structuredClone(project.status)], users: structuredClone(makeBootstrap().users) }))
      expect(renders).not.toHaveBeenCalled()
    } finally { renders.mockRestore() }
  })

  it('moves both dates from the latest position and follows restored dates', () => {
    const detail = linkedDetail('projects')
    const original = { ...project, startDate: '2027-01-03', targetDate: '2027-01-27' }
    const moved = { ...project, startDate: '2027-01-04', targetDate: '2027-01-28' }
    const onUpdateProject = vi.fn()
    const show = (item: typeof original) => detail({ projects: [item], onUpdateProject })
    const view = render(show(original))
    const bar = screen.getByRole('button', { name: 'Project one timeline bar' })
    fireEvent.keyDown(bar, { key: 'ArrowRight' })
    expect(onUpdateProject).toHaveBeenLastCalledWith(project.id, { startDate: moved.startDate, targetDate: moved.targetDate })
    view.rerender(show(moved))
    fireEvent.keyDown(bar, { key: 'ArrowLeft' })
    expect(onUpdateProject).toHaveBeenLastCalledWith(project.id, { startDate: original.startDate, targetDate: original.targetDate })
    view.rerender(show(original))
    fireEvent.keyDown(bar, { key: 'ArrowRight' })
    expect(onUpdateProject).toHaveBeenLastCalledWith(project.id, { startDate: moved.startDate, targetDate: moved.targetDate })
  })

  it('uses refreshed project and status names on the first roadmap edit', async () => {
    const detail = linkedDetail('projects')
    const view = render(detail())
    const projects = [{ ...project, name: 'Updated plan' }]
    const projectStatuses = [project.status, { ...project.status, id: 'later', name: 'Later' }]
    view.rerender(detail({ projects, projectStatuses, onUpdateProject: vi.fn() }))
    const onUpdateProject = vi.fn()
    view.rerender(detail({ projects, projectStatuses, onUpdateProject }))
    await userEvent.click(screen.getByRole('combobox', { name: 'Change Updated plan status' }))
    await userEvent.click(screen.getByRole('option', { name: /Later/ }))
    expect(onUpdateProject).toHaveBeenCalledWith(project.id, { statusId: 'later' })
  })

  it('keeps unchanged overview rows and opens the current inherited project after a rename', () => {
    const renders = vi.spyOn(icons, 'PriorityIcon')
    try {
      const detail = linkedDetail('overview')
      const view = render(detail())
      const rows = () => renders.mock.calls.filter(([props]) => props.size === 13)
      expect(rows()).toHaveLength(1)
      renders.mockClear()
      view.rerender(detail({ projects: [structuredClone(project)], onOpenProject: vi.fn() }))
      expect(rows()).toHaveLength(0)
      const renamed = { ...project, name: 'New name', lead: { ...viewer, displayName: 'New lead' } }
      const child = { ...other, parentInitiativeIds: [initiative.id], projectIds: [project.id] }
      const changes = { projects: [renamed], users: [renamed.lead], initiative, initiatives: [initiative, child] }
      view.rerender(detail(changes))
      const onOpenProject = vi.fn()
      view.rerender(detail({ ...changes, onOpenProject }))
      const row = screen.getByText('New name').closest('button')!
      expect(row).toHaveTextContent('Inherited')
      expect(row.querySelector('.avatar')).toHaveAttribute('aria-label', 'New lead')
      fireEvent.click(row)
      expect(onOpenProject).toHaveBeenCalledWith(renamed)
    } finally { renders.mockRestore() }
  })

  it.each(['projects', 'overview'] as const)('shows late health indicators and then the loaded history on %s', async tab => {
    const data = makeBootstrap({ issueCollectionPaged: true })
    vi.stubGlobal('fetch', vi.fn().mockResolvedValue(Response.json({
      schema: 1, revision: '1', authzEpoch: 'epoch', items: [{ id: project.id }], offset: 0, total: 1,
      hasMore: false, versions: { [project.id]: '1' },
    })))
    const detail = linkedDetail(tab)
    const view = render(detail({ data }))
    const health = () => tab === 'projects'
      ? view.container.querySelector('.li-roadmap-metadata button')?.getAttribute('aria-label')
      : view.container.querySelector('.li-detail-project-row .li-health')?.textContent
    await waitFor(() => expect(health()).toMatch(/no updates/i))
    view.rerender(detail({ data, projectUpdates: { [project.id]: [{ id: 'report' } as ProjectUpdate] } }))
    expect(health()).toMatch(/Open updates|On track/)
  })

  it('counts project leads once in first appearance order', async () => {
    let reads = 0
    const projects = Array.from({ length: 24 }, (_, index) => {
      const lead = index === 1 ? undefined : { ...viewer, id: String(index % 12), displayName: 'Lead ' + index }
      return { ...project, id: String(index), get lead() { reads++; return lead } }
    })
    mount([viewer], projects, { ...initiative, projectIds: projects.map(item => item.id) })
    const toggle = screen.queryByRole('button', { name: 'Open Initiative details' })
    if (toggle) await userEvent.click(toggle)
    reads = 0
    await userEvent.click(screen.getByRole('tab', { name: 'Leads' }))
    const rows = document.querySelectorAll('.li-progress-rows > div')
    expect(rows[0]).toHaveTextContent('Lead 02')
    expect(rows[1]).toHaveTextContent('No lead1')
    expect(rows[1].querySelector('i')).toHaveStyle({ width: '50%' })
    expect(reads).toBeLessThanOrEqual(projects.length * 2)
  })

  it('applies the query and health of the linked initiative view', () => {
    const projects = ['Launch', 'Other', 'Launch late'].map((name, i) => ({
      ...project, id: String(i), name, health: i === 2 ? 'offTrack' as const : 'onTrack' as const,
    }))
    const owner = { ...initiative, projectIds: projects.map(item => item.id) }
    const view: SavedView = {
      id: 'view_123', slugId: 'launch-server', name: 'Launch', description: '', scope: 'workspace',
      resource: 'initiativeProjects', view: 'all', createdAt: '', updatedAt: '',
      filters: [{ field: 'initiative', operator: 'is', values: [owner.id] }],
      display: { slugId: 'launch-display', query: 'Launch', health: 'onTrack' },
    }
    const data = makeBootstrap({ initiatives: [owner], projects, savedViews: [view] })
    const route = parseAppRoute(savedViewLink(data, view))
    if (route.kind !== 'initiative') throw Error('Expected initiative')
    const props = { ...data, data, initiative: owner, projectTemplates: [], initiativeUpdates: [], ...route } as unknown as Parameters<typeof InitiativeDetailPage>[0]
    render(<MemoryRouter><I18nProvider><InitiativeDetailPage {...props}/></I18nProvider></MemoryRouter>)
    expect(screen.getByRole('button', { name: 'Open Launch' })).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: 'Open Other' })).toBeNull()
    expect(screen.queryByRole('button', { name: 'Open Launch late' })).toBeNull()
  })

  it('opens the projects tab alongside views without filter lists', () => {
    mount([], [], initiative, ['null', '{}'].map(filters => ({ resource: 'initiativeProjects', filters: JSON.parse(filters) } as SavedView)))
    expect(screen.getAllByRole('button', { name: 'Add project' })[0]).toBeInTheDocument()
  })
  it('indexes initiative preview members once', () => {
    const users = [viewer], scans = vi.spyOn(users, 'find')
    mount(users, [{ ...project, memberIds: [viewer.id] }])
    expect(scans).not.toHaveBeenCalled()
  })
  it('leaves preview fields empty for removed members', () => {
    const modal = vi.spyOn(dialog, 'NewProjectDialog')
    mount([], [{ ...project, memberIds: [viewer.id] }])
    const preview = modal.mock.lastCall?.[0].dependencies?.[0].previewData
    modal.mockRestore()
    expect(preview).toMatchObject({ member: undefined, memberId: undefined, memberAvatarUrl: undefined })
  })
  const stored = new Map<string, unknown>()
  const requests: string[] = []
  let failures = 0
  beforeEach(() => {
    stored.clear()
    requests.length = 0
    failures = 0
    stubEditorEnvironment()
    Element.prototype.scrollTo = vi.fn()
    vi.stubGlobal('fetch', vi.fn(async (url: string, init?: RequestInit) => {
      if (init?.method === 'POST' && url === '/api/projects') {
        requests.push(String(init.body))
        // The server keeps one result for a key, whatever the answers were.
        const key = new Headers(init.headers).get('Idempotency-Key') ?? crypto.randomUUID()
        if (!stored.has(key)) stored.set(key, JSON.parse(String(init.body)))
        if (failures-- > 0) return new Response('{"error":"busy"}', { status: 503, headers: { 'Retry-After': '0.01' } })
        return new Response('{"id":"project-new"}', { status: 201 })
      }
      return new Response('{}')
    }))
  })
  afterEach(() => { vi.unstubAllGlobals() })

  const create = async (user: ReturnType<typeof userEvent.setup>) => {
    await user.click(screen.getAllByRole('button', { name: 'Add project' })[0])
    await user.click(screen.getByRole('button', { name: /Create new project…/ }))
    await user.type(await screen.findByRole('textbox', { name: 'Project name' }), 'Launch pad')
  }
  const finish = async (user: ReturnType<typeof userEvent.setup>) => {
    await user.click(screen.getByRole('button', { name: 'Create project' }))
    await waitFor(() => expect(screen.queryByRole('textbox', { name: 'Project name' })).toBeNull())
  }

  it.each([[0, 1], [1, 2]])('is stored once, with its link, after %i answers of 503', async (busy, sent) => {
    failures = busy
    const user = userEvent.setup()
    const onUpdate = mount()
    await create(user)
    await finish(user)
    expect(requests).toHaveLength(sent)
    expect([...stored.values()]).toEqual([expect.objectContaining({ name: 'Launch pad', initiatives: ['initiative-1'] })])
    expect(onUpdate).not.toHaveBeenCalled()
  })

  it('keeps the initiatives of its template', async () => {
    const user = userEvent.setup()
    mount()
    await create(user)
    await user.click(screen.getByRole('combobox', { name: 'Apply project template' }))
    await user.click(screen.getByRole('option', { name: 'Launch' }))
    await finish(user)
    expect([...stored.values()]).toEqual([expect.objectContaining({ templateId: 'template-1', initiatives: ['initiative-1', 'initiative-2'] })])
  })
})

testLocalizedStyle('initiative copy and new view actions', t => {
  mount()
  loadStyleRules('components/initiatives/initiative-detail-mobile', '.li-detail-header > button')
  loadStyleRules('components/initiatives/initiative-desktop-parity', '.li-detail-toolbar nav > button')
  expect(getComputedStyle(screen.getByLabelText(t('Copy page URL'))).marginLeft).toBe('-2px')
  const add = screen.getByLabelText(t('Add new view'))
  expect(getComputedStyle(add.querySelector('.li-detail-desktop-icon')!).fill).toBe('var(--issue-dim)')
})
