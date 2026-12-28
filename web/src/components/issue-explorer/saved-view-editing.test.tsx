import { readFileSync } from 'node:fs'
import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { Link, MemoryRouter, useLocation, useNavigate } from 'react-router-dom'
import { VirtuosoMockContext } from 'react-virtuoso'
import { afterEach, beforeEach, describe, expect, it, onTestFinished, vi } from 'vitest'
import * as dialogs from '@/components/ui/action-dialog-service'
import { toast } from '@/lib/toast'
import { ProjectsPage } from '@/components/projects-page/projects-page'
import { I18nProvider } from '@/i18n/i18n'
import { DESKTOP_LAYOUT_QUERY } from '@/lib/layout-breakpoints'
import { parseAppRoute, projectsSavedViewPath, workspaceSavedViewPath, workspaceViewsNewPath } from '@/lib/app-routes'
import { makeBootstrap, makeIssue, project, teammate } from '@/test/fixtures'
import type { BootstrapData, SavedView, SavedViewMutationInput } from '@/types/flow'
import { IssueExplorerPage, type IssueExplorerPageProps } from './issue-explorer-page'
import { displayEdits } from './saved-view-edits'
import { decodeFiltersParam, encodeFiltersParam } from './advanced-filter'

class TestResizeObserver { observe() {} unobserve() {} disconnect() {} }
Object.defineProperty(globalThis, 'ResizeObserver', { configurable: true, value: TestResizeObserver })
vi.mock('@nivo/bar', () => ({ ResponsiveBar: () => <svg/> }))

const urgent = { id: 'urgent-chip', field: 'priority', fieldLabel: 'Priority', operator: 'is', value: '1', valueLabel: 'Urgent', values: [{ value: '1', valueLabel: 'Urgent' }] }
const high = { id: 'high-chip', field: 'priority', fieldLabel: 'Priority', operator: 'is', value: '2', valueLabel: 'High', values: [{ value: '2', valueLabel: 'High' }] }

function setup(overrides: Partial<SavedView> = {}) {
  const data = makeBootstrap({ favorites: [], issues: [
    makeIssue({ id: 'a', identifier: 'TST-1', title: 'High one', priority: 2 }),
    makeIssue({ id: 'b', identifier: 'TST-2', title: 'Low one', priority: 4 }),
    makeIssue({ id: 'c', identifier: 'TST-3', title: 'Urgent one', priority: 1 }),
  ] })
  const savedView = { id: 'view-1', slugId: 'mine-view-1', name: 'Mine', description: '', resource: 'issues', scope: 'personal', teamId: '', ownerId: teammate.id, view: 'all', filters: [], display: {}, createdAt: '', updatedAt: '', ...overrides } as SavedView
  return { data, savedView }
}

function page(data: BootstrapData, props: Partial<IssueExplorerPageProps>) {
  return <I18nProvider><VirtuosoMockContext.Provider value={{ viewportHeight: 440, itemHeight: 44 }}><IssueExplorerPage data={data} scope={{ kind: 'workspace' }} view="all" viewHref={view => `#${view}`} onNavigateView={vi.fn()} onOpenIssue={vi.fn()} onUpdateIssue={vi.fn()} onUpdateIssues={vi.fn()} onDeleteIssues={vi.fn()} {...props}/></VirtuosoMockContext.Provider></I18nProvider>
}

async function addPriorityFilter(user: ReturnType<typeof userEvent.setup>, value: RegExp, trigger = 'Add filter') {
  await user.click(screen.getAllByRole('button', { name: trigger })[0])
  fireEvent.mouseMove(screen.getByRole('option', { name: 'Priority' }))
  await user.click(await screen.findByRole('option', { name: value }))
}

beforeEach(() => { localStorage.clear(); localStorage.setItem('flow:locale', 'en-US'); history.replaceState(null, '', '/workspace/view/mine-view-1') })
afterEach(() => history.replaceState(null, '', '/'))

describe('editing a saved view', () => {
  function projectList(ordering: string, orderingDirection = 'asc') {
    const display = { ordering, orderingDirection, properties: ['Priority', 'Target date'] }
    const { data, savedView } = setup({ resource: 'projects', display })
    const projects = [
      { ...project, id: 'a', name: 'Alpha', priority: 1, startDate: '2026-03-02', targetDate: '2026-05-01', updatedAt: '2026-01-02' },
      { ...project, id: 'b', name: 'Beta', priority: 3, startDate: '2026-02-01', targetDate: '2026-10-02', updatedAt: '2026-01-01' },
    ]
    const css = readFileSync('src/components/projects-page/projects-page.css', 'utf8')
    render(<I18nProvider>
      <style>{css.split('\n').filter(line => line.includes('.lp-project-table__sort-icon')).join('\n')}</style>
      <ProjectsPage projects={projects} users={data.users} teams={data.teams} workspaceKey="" savedView={savedView}/>
    </I18nProvider>)
    return () => screen.getAllByRole('row', { name: /^(Alpha|Beta)$/ }).map(row => row.getAttribute('aria-label'))
  }

  describe.each(['en-US', 'zh-CN'])('project headers in %s', locale => {
    it.each(['Manual', 'Priority'])('rotates the priority arrow after opening a %s view', async ordering => {
      localStorage.setItem('flow:locale', locale)
      const zh = locale === 'zh-CN'
      const user = userEvent.setup()
      const order = projectList(ordering, 'desc')
      const header = screen.getByRole('button', { name: zh ? /优先级(排序|降序排列)$/ : /Priority$/ })
      const arrow = () => getComputedStyle(header.querySelector('svg')!).transform
      if (ordering === 'Manual') {
        header.focus()
        await user.keyboard('{Enter}')
        expect(order()).toEqual(['Alpha', 'Beta'])
        expect(header).toHaveAccessibleName(zh ? '按优先级升序排列' : 'A–Z Priority')
        expect(arrow()).toBe('rotate(0)')
        await user.keyboard(' ')
      }
      expect(order()).toEqual(['Beta', 'Alpha'])
      expect(header).toHaveAccessibleName(zh ? '按优先级降序排列' : 'Z–A Priority')
      expect(arrow()).toBe('rotate(180deg)')
    })
  })

  it.each([['Start date', 'Target date'], ['Updated', 'Priority']])('clears the active project header for %s', async (ordering, column) => {
    const user = userEvent.setup()
    const order = projectList('Priority')
    expect(order()).toEqual(['Alpha', 'Beta'])
    await user.click(screen.getByRole('button', { name: 'Display options' }))
    await user.click(screen.getAllByRole('combobox').find(button => button.textContent === 'Priority')!)
    await user.click(screen.getByRole('option', { name: ordering }))
    await user.keyboard('{Escape}')
    expect(order()).toEqual(['Beta', 'Alpha'])
    const grid = screen.getByRole('grid')
    expect.soft(grid.querySelector('.is-sorted')).toBeNull()
    const header = within(grid).getByRole('columnheader', { name: new RegExp(column + '$') }).querySelector('button')!
    expect.soft(header).toHaveAccessibleName('Order by ' + column)
    await user.click(header)
    expect(order()).toEqual(['Alpha', 'Beta'])
    expect(header).toHaveAccessibleName('A–Z ' + column)
  })

  describe.each(['en-US', 'zh-CN'])('project filters in %s', locale => {
    it.each(['create', 'edit', 'toolbar', 'saved'])('adds another project filter at the active trigger in %s', async mode => {
      localStorage.setItem('flow:locale', locale)
      const zh = locale === 'zh-CN'
      const user = userEvent.setup()
      const { data, savedView } = setup({ resource: 'projects' })
      render(<I18nProvider>
        <ProjectsPage projects={[]} users={data.users} teams={data.teams} workspaceKey={data.workspace.urlKey} customerData={data}
          creatingView={mode === 'create'} editingView={mode === 'edit'} savedView={mode === 'edit' || mode === 'saved' ? savedView : undefined}/>
      </I18nProvider>)
      const trigger = screen.getByRole('button', { name: zh ? '添加筛选条件' : 'Add filter' })
      const menu = () => screen.getByRole('dialog', { name: zh ? '项目筛选' : 'Project filters' })
      const choose = async (field: string, value: string) => {
        await user.click(within(menu()).getByRole('option', { name: field }))
        await user.click(within(menu()).getByRole('option', { name: value }))
      }
      await user.click(trigger)
      const anchor = menu().parentElement
      await choose(zh ? '优先级' : 'Priority', zh ? '紧急' : 'Urgent')
      await user.click(screen.getByRole('button', { name: zh ? '添加另一个筛选条件' : 'Add another filter' }))
      expect(trigger).toHaveAttribute('aria-pressed', 'true')
      expect(menu().parentElement).toBe(anchor)
      await choose(zh ? '健康度' : 'Health', zh ? '进展正常' : 'On track')
      expect(screen.getByRole('button', { name: zh ? '优先级 值' : 'Priority values' })).toBeVisible()
      expect(screen.getByRole('button', { name: zh ? '健康度 值' : 'Health values' })).toBeVisible()
    })
  })

  it('follows the saved project label group ahead of the workspace default without a personal copy', async () => {
    const { data, savedView } = setup({ resource: 'projects' })
    const groups = ['Stage', 'Type'].map(name => ({ name, id: name, color: '#123456', createdAt: '', resourceType: 'project' as const }))
    const key = 'flow:projects:view:workspace:workspace:view-1'
    const view = (labelGroupId: string) => <I18nProvider>
      <ProjectsPage projects={[]} users={data.users} teams={data.teams} workspaceKey={data.workspace.urlKey}
        labelGroups={groups} projectDisplayDefault={{ grouping: 'Status', properties: [] }}
        savedView={{ ...savedView, display: { grouping: 'Label group', labelGroupId, properties: [] } }}/>
    </I18nProvider>
    const { rerender } = render(view('Stage'))
    await userEvent.click(screen.getByRole('button', { name: 'Display options' }))
    expect.soft(screen.queryByText('Stage')?.closest('[role=combobox]')).toBeVisible()
    expect.soft(localStorage.getItem(key)).toBeNull()
    rerender(view('Type'))
    expect.soft(screen.queryByText('Type')?.closest('[role=combobox]')).toBeVisible()
    expect(localStorage.getItem(key)).toBeNull()
  })

  it.each(['saved', 'display'])('reverses descending project names on the first click after %s ordering', async source => {
    const zh = source === 'display'
    if (zh) localStorage.setItem('flow:locale', 'zh-CN')
    const user = userEvent.setup()
    const display = { ordering: 'Name', orderingDirection: source === 'saved' ? 'desc' : 'asc', properties: [] }
    const { data, savedView } = setup({ resource: 'projects', display })
    const projects = ['A', 'Z'].map(name => ({ ...project, id: name, name }))
    render(<I18nProvider>
      <ProjectsPage projects={projects} users={data.users} teams={data.teams} workspaceKey="" savedView={savedView}/>
    </I18nProvider>)
    if (source === 'display') {
      await user.click(screen.getByRole('button', { name: '显示选项' }))
      await user.click(screen.getByRole('button', { name: '方向' }))
      await user.keyboard('{Escape}')
    }
    const order = () => screen.getAllByRole('row', { name: /^(A|Z)$/ }).map(row => row.getAttribute('aria-label'))
    const header = screen.getByRole('button', { name: zh ? /名称$/ : /Name$/ })
    expect(order()).toEqual(['Z', 'A'])
    expect.soft(header).toHaveAccessibleName(zh ? 'Z–A 名称' : 'Z–A Name')
    await user.click(header)
    expect(order()).toEqual(['A', 'Z'])
    expect(header).toHaveAccessibleName(zh ? 'A–Z 名称' : 'A–Z Name')
  })

  it.each([true, false])('names the project view editor in Chinese (editing %s)', editing => {
    localStorage.setItem('flow:locale', 'zh-CN')
    const { data, savedView } = setup({ resource: 'projects', name: 'Today' })
    render(<I18nProvider>
      <ProjectsPage projects={[]} users={data.users} teams={data.teams} workspaceKey={data.workspace.urlKey} customerData={data}
        creatingView={!editing} editingView={editing} savedView={editing ? savedView : undefined}/>
    </I18nProvider>)
    const region = screen.getByRole('region', { name: editing ? '编辑项目视图' : '新建项目视图' })
    expect(within(region).getByLabelText('视图名称')).toHaveValue(editing ? 'Today' : '')
  })

  describe.each(['issues', 'projects'] as const)('%s list', resource => {
    function editor(overrides: Partial<SavedView> = {}, labelGroups?: BootstrapData['labelGroups']) {
      const { data, savedView } = setup({ resource, description: 'Old', ...overrides })
      if (labelGroups) data.labelGroups = labelGroups
      const update = vi.fn().mockResolvedValue(savedView)
      const view = (name: string, description: string, changes?: Partial<SavedView>) => {
        const props = { savedView: { ...savedView, name, description, ...changes }, editingView: true, onUpdateSavedView: update }
        return resource === 'issues' ? page(data, props) : <I18nProvider>
          <ProjectsPage projects={[]} users={data.users} teams={data.teams} workspaceKey={data.workspace.urlKey} customerData={data} labelGroups={data.labelGroups} {...props}/>
        </I18nProvider>
      }
      const { rerender, unmount } = render(view(savedView.name, savedView.description))
      return { update, unmount, receive: (changes: Partial<SavedView>) => rerender(view(savedView.name, savedView.description, changes)), refresh: (text: string) => rerender(view(text, text)),
        name: screen.getByLabelText('View name'), description: screen.getByLabelText('Description (optional)') }
    }

    it.each(['grouping', 'subGrouping'])('saves the selected label group and its kind for %s', async level => {
      const user = userEvent.setup()
      const issues = resource === 'issues'
      const key = issues ? 'workspace:issue-explorer:view:view-1:display' : 'flow:projects:view:workspace:workspace:view-1'
      const id = level === 'grouping' ? 'labelGroupId' : 'subLabelGroupId'
      const kind = issues ? 'labelGroup' : 'Label group'
      const groups = ['Stage', 'Type'].map(name => ({ name, id: name, color: '#123456', createdAt: '', resourceType: issues ? 'issue' as const : 'project' as const }))
      const display = { grouping: issues ? 'priority' : 'Priority', [level]: issues ? 'status' : 'Status', properties: [], showEmptyGroups: true }
      localStorage.setItem(key, JSON.stringify({ ...display, [level]: kind, [id]: 'Stage', showEmptyGroups: false }))
      const open = async (display: SavedView['display']) => {
        const card = editor({ display }, groups)
        await user.click(within(card.name.closest('section')!).getByRole('button', { name: 'Display options' }))
        return card
      }
      const { update, unmount } = await open(display)
      await user.click(screen.getByText('Stage').closest<HTMLElement>('[role="combobox"]')!)
      await user.click(screen.getByRole('option', { name: 'Type' }))
      await user.keyboard('{Escape}')
      await user.click(screen.getByRole('button', { name: 'Save' }))
      expect(update).toHaveBeenCalledExactlyOnceWith('view-1', { display: { ...display, [level]: kind, [id]: 'Type' } })
      unmount()
      localStorage.removeItem(key)
      await open(update.mock.calls[0][1].display)
      expect(screen.getByText('Type').closest('[role="combobox"]')).toBeVisible()
    })

    it.each([['grouping', true], ['grouping', false], ['subGrouping', true], ['subGrouping', false]] as const)('keeps a personal %s private after discarding a label group, rename %s', async (level, rename) => {
      const user = userEvent.setup()
      const issues = resource === 'issues'
      const key = issues ? 'workspace:issue-explorer:view:view-1:display' : 'flow:projects:view:workspace:workspace:view-1'
      const display = { grouping: issues ? 'team' : 'Team', [level]: issues ? 'status' : 'Status', properties: [] }
      localStorage.setItem(key, JSON.stringify({ ...display, [level]: issues ? 'priority' : 'Priority' }))
      const open = async (changes: Partial<SavedView> = {}) => {
        const card = editor({ display, ...changes }, [{ name: 'Stage', id: 'stage', color: '#123456', createdAt: '', resourceType: issues ? 'issue' : 'project' }])
        await user.click(within(card.name.closest('section')!).getByRole('button', { name: 'Display options' }))
        return card
      }
      const control = () => within(screen.getByText(level === 'grouping' ? 'Grouping' : 'Sub-grouping').parentElement!).getByRole('combobox')
      const { name, update, unmount } = await open()
      expect(control()).toHaveTextContent('Priority')
      for (const option of ['Label group', 'Priority']) {
        await user.click(control())
        await user.click(screen.getByRole('option', { name: option }))
      }
      await user.keyboard('{Escape}')
      if (!rename) {
        await user.click(screen.getByRole('button', { name: 'Save' }))
        expect(update).not.toHaveBeenCalled()
        expect(name).not.toBeInTheDocument()
        return
      }
      fireEvent.change(name, { target: { value: 'Renamed' } })
      await user.click(screen.getByRole('button', { name: 'Save' }))
      expect(update).toHaveBeenCalledExactlyOnceWith('view-1', { name: 'Renamed' })
      unmount()
      localStorage.removeItem(key)
      await open(update.mock.calls[0][1])
      expect(control()).toHaveTextContent('Status')
    })

    it.each(['Renamed', ''])('keeps restored personal columns when saving "%s" after a shared change', async value => {
      const user = userEvent.setup()
      const issues = resource === 'issues'
      const key = issues ? 'workspace:issue-explorer:view:view-1:display' : 'flow:projects:view:workspace:workspace:view-1'
      const properties = issues ? ['priority', 'assignee'] : ['Priority', 'Lead']
      localStorage.setItem(key, JSON.stringify({ properties }))
      const { name, update, receive } = editor({ display: { properties: [issues ? 'status' : 'Status'] } })
      await user.click(within(name.closest('section')!).getByRole('button', { name: 'Display options' }))
      for (const pressed of [true, false]) await user.click(screen.getByRole('button', { name: 'Priority', pressed }))
      await user.keyboard('{Escape}')
      fireEvent.change(name, { target: { value } })
      receive({ display: { properties: [issues ? 'labels' : 'Labels'] } })
      await user.click(screen.getByRole('button', { name: 'Save' }))
      if (value) expect(update).toHaveBeenCalledExactlyOnceWith('view-1', { name: value })
      else expect(update).not.toHaveBeenCalled()
      expect(name).not.toBeInTheDocument()
      expect(new Set(JSON.parse(localStorage.getItem(key)!).properties)).toEqual(new Set(properties))
    })

    it('saves the personal sort field when reversing its direction', async () => {
      const user = userEvent.setup()
      const issues = resource === 'issues'
      const key = issues ? 'workspace:issue-explorer:view:view-1:display' : 'flow:projects:view:workspace:workspace:view-1'
      const direction = issues ? 'orderDirection' : 'orderingDirection'
      const ordering = issues ? 'title' : 'Name'
      const properties = [issues ? 'priority' : 'Priority']
      localStorage.setItem(key, JSON.stringify({ ordering, [direction]: 'asc', properties: [] }))
      const { update, name } = editor({ display: {
        ordering: issues ? 'priority' : 'Manual', [direction]: 'asc', properties, showEmptyGroups: true,
      } })
      await user.click(within(name.closest('section')!).getByRole('button', { name: 'Display options' }))
      await user.click(screen.getByRole('button', { name: issues ? 'View ordering' : 'Direction' }))
      await user.keyboard('{Escape}')
      await user.click(screen.getByRole('button', { name: 'Save' }))
      expect(update).toHaveBeenCalledExactlyOnceWith('view-1', {
        display: { ordering, [direction]: 'desc', properties, showEmptyGroups: true },
      })
    })

    it('keeps the next draft on the same route after a late create', async ({ onTestFinished }) => {
      const user = userEvent.setup()
      const { data, savedView } = setup({ resource })
      const path = workspaceViewsNewPath(data.workspace.urlKey, resource)
      const key = 'flow:projects:draft-filters:workspace:workspace'
      const filters = JSON.stringify([{ ...urgent, values: [{ id: 'urgent', label: 'Urgent' }] }])
      onTestFinished(() => sessionStorage.removeItem(key))
      let finish!: () => void
      const create = vi.fn(() => new Promise<SavedView>(resolve => { finish = () => resolve(savedView) }))
      const navigate = vi.fn(() => history.pushState(null, '', '/saved'))
      const props = { creatingView: true, onCreateSavedView: create, onNavigateSavedView: navigate }
      const start = () => {
        history.pushState(null, '', path)
        return render(resource === 'issues' ? page(data, props) : <I18nProvider>
          <ProjectsPage projects={[]} users={data.users} teams={data.teams} workspaceKey={data.workspace.urlKey} customerData={data} {...props}/>
        </I18nProvider>)
      }
      const first = start()
      await user.type(screen.getByLabelText('View name'), 'First{Enter}')
      expect(create).toHaveBeenCalledOnce()
      first.unmount()
      history.pushState(null, '', '/workspace/views')
      if (resource === 'projects') sessionStorage.setItem(key, filters)
      start()
      const name = screen.getByLabelText('View name')
      await user.type(name, 'Latest')
      await act(async () => finish())
      expect(name).toHaveFocus()
      expect(name).toHaveValue('Latest')
      if (resource === 'projects') {
        expect(screen.getByRole('button', { name: 'Priority values' })).toBeVisible()
        expect.soft(sessionStorage.getItem(key)).toBe(filters)
      }
      expect.soft(location.pathname).toBe(path)
      expect(navigate).not.toHaveBeenCalled()
    })

    it.each([false, true])('opens the created view only in the submitting editor visit, left %s', async left => {
      const user = userEvent.setup()
      const { data, savedView } = setup({ resource })
      const projects = resource === 'projects'
      const path = projects ? projectsSavedViewPath : workspaceSavedViewPath
      const newView = workspaceViewsNewPath(data.workspace.urlKey, resource)
      const next = projects ? path(data.workspace.urlKey, savedView.id) + '/edit' : newView
      const created = { ...savedView, id: 'created', name: 'First' }
      const key = 'flow:projects:draft-filters:workspace:workspace'
      onTestFinished(() => sessionStorage.removeItem(key))
      let release!: (view: SavedView) => void
      const create = vi.fn(() => new Promise<SavedView>(resolve => { release = resolve }))
      function RoutedView() {
        const { pathname } = useLocation()
        const navigate = useNavigate()
        if (pathname === '/') return <Link to={next}>Next draft</Link>
        if (pathname === path(data.workspace.urlKey, created.id)) return <h1>Created view</h1>
        const props = {
          creatingView: pathname === newView, editingView: pathname !== newView, savedView: pathname === newView ? undefined : savedView,
          onCreateSavedView: create, onNavigateSavedView: (view: SavedView) => void navigate(path(data.workspace.urlKey, view.id)),
        }
        return <><Link to="/">Leave editor</Link>{projects ? <I18nProvider>
          <ProjectsPage projects={[]} users={data.users} teams={data.teams} workspaceKey={data.workspace.urlKey} customerData={data}
            onNavigateAllViews={() => void navigate('/')} {...props}/>
        </I18nProvider> : page(data, props)}</>
      }
      render(<MemoryRouter initialEntries={[newView]}><RoutedView/></MemoryRouter>)
      await user.type(screen.getByLabelText('View name'), 'First')
      await user.click(screen.getByRole('button', { name: 'Create view' }))
      expect(create).toHaveBeenCalledOnce()
      if (left) {
        await user.click(projects ? screen.getByRole('button', { name: 'Cancel' }) : screen.getByText('Leave editor'))
        await user.click(screen.getByText('Next draft'))
        const name = screen.getByLabelText('View name')
        await user.clear(name)
        await user.type(name, 'Second')
        if (projects) sessionStorage.setItem(key, '[]')
      }
      await act(async () => release(created))
      if (!left) expect(await screen.findByRole('heading', { name: 'Created view' })).toBeVisible()
      else {
        expect(screen.getByLabelText('View name')).toHaveValue('Second')
        expect(screen.getByLabelText('View name')).toHaveFocus()
        if (projects) expect(sessionStorage.getItem(key)).toBe('[]')
      }
    })

    it.each(['view-2', 'view-1'])('keeps the new editor on %s focused when a previous save completes', async next => {
      const user = userEvent.setup()
      const { data, savedView } = setup({ resource })
      const path = resource === 'issues' ? workspaceSavedViewPath : projectsSavedViewPath
      const url = (id: string) => path(data.workspace.urlKey, id)
      let release!: (view: SavedView) => void
      const update = vi.fn(() => new Promise<SavedView>(resolve => { release = resolve }))
      function RoutedView() {
        const { pathname } = useLocation()
        const navigate = useNavigate()
        const route = parseAppRoute(pathname)
        if (route.kind !== 'workspace-saved-view' && route.kind !== 'projects-saved-view') throw new Error(pathname)
        const props = {
          savedView: { ...savedView, id: route.viewId, slugId: route.viewId }, editingView: route.editing, onUpdateSavedView: update,
          onFinishEditSavedView: () => void navigate(url(route.viewId)),
        }
        return <>
          <output data-testid="route">{pathname}</output>
          <Link to={url(next)}>Leave editor</Link>
          <Link to={url(next) + '/edit'}>Open editor</Link>
          <div key={pathname}>{resource === 'issues' ? page(data, props) : <I18nProvider>
            <ProjectsPage projects={[]} users={data.users} teams={data.teams} workspaceKey={data.workspace.urlKey} customerData={data} {...props}/>
          </I18nProvider>}</div>
        </>
      }
      render(<MemoryRouter initialEntries={[url(savedView.id) + '/edit']}><RoutedView/></MemoryRouter>)
      await user.type(screen.getByLabelText('View name'), ' saved{Enter}')
      expect(update).toHaveBeenCalledOnce()
      await user.click(screen.getByText('Leave editor'))
      await user.click(screen.getByText('Open editor'))
      const name = screen.getByLabelText('View name')
      await user.type(name, ' draft')
      await act(async () => release({ ...savedView, name: 'Mine saved' }))
      expect(screen.getByTestId('route')).toHaveTextContent(url(next) + '/edit')
      expect(name).toHaveValue('Mine draft')
      expect(name).toHaveFocus()
      expect(update).toHaveBeenCalledOnce()
    })

    it('sends only a rename after a teammate changes filters and display', async () => {
      const { name, description, receive, update } = editor({ filters: [urgent], description: '' })
      fireEvent.change(name, { target: { value: 'Local' } })
      receive({ filters: [high], display: { grouping: 'priority' }, scope: 'workspace' })
      expect.soft(description).toHaveValue('')
      await userEvent.click(screen.getByRole('button', { name: 'Save' }))
      expect(update).toHaveBeenCalledExactlyOnceWith('view-1', { name: 'Local' })
    })

    it.each([false, true])('closes an unchanged list view without saving, peer refresh %s', async peer => {
      const { name, refresh, update } = editor()
      if (peer) refresh('Updated')
      fireEvent.change(name, { target: { value: peer ? ' Updated ' : ' Mine ' } })
      await userEvent.click(screen.getByRole('button', { name: 'Save' }))
      expect(update).not.toHaveBeenCalled()
      expect(name).not.toBeInTheDocument()
    })

    it('keeps focus and both fields read-only until a save is refused', async () => {
      const user = userEvent.setup()
      const { name, description, update } = editor()
      let refuse!: () => void
      update.mockReturnValueOnce(new Promise((_, reject) => { refuse = () => reject(new Error('Refused')) }))
      await user.type(description, ' notes')
      await user.type(name, ' title{Enter}x{Enter}')
      expect(name).toHaveFocus()
      expect(name).toHaveAttribute('readonly')
      expect(description).toHaveAttribute('readonly')
      expect(update).toHaveBeenCalledOnce()
      const icon = name.closest('section')!.querySelector('[aria-label="Choose icon"]')
      expect(icon).toBeDisabled()
      await act(async () => refuse())
      expect(icon).toBeEnabled()
      expect(name).toHaveFocus()
      await user.keyboard('!')
      await user.type(description, '!')
      expect(name).toHaveValue('Mine title!')
      expect(description).toHaveValue('Old notes!')
      expect(update).toHaveBeenCalledOnce()
    })

    it.each([true, false])('keeps edits through a matching refresh, description edited %s', async edited => {
      const { name, description, refresh, update } = editor()
      fireEvent.change(name, { target: { value: 'Same' } })
      if (edited) fireEvent.change(description, { target: { value: 'Same' } })
      refresh('Same')
      refresh('Third')
      expect(update).not.toHaveBeenCalled()
      await act(async () => { fireEvent.keyDown(name, { key: 'Enter' }) })
      expect(update).toHaveBeenCalledExactlyOnceWith('view-1', edited ? { name: 'Same', description: 'Same' } : { name: 'Same' })
      expect({ description: 'Third', ...update.mock.calls[0][1] }).toMatchObject({ name: 'Same', description: edited ? 'Same' : 'Third' })
    })
  })

  it.each(['icon', 'color'])('keeps a chosen %s when a teammate changes the other setting', async choice => {
    const user = userEvent.setup()
    const { data, savedView } = setup({ icon: 'Star', color: '#95a2b3' })
    const update = vi.fn().mockResolvedValue(savedView)
    const view = (savedView: SavedView) => page(data, { savedView, editingView: true, onUpdateSavedView: update })
    const { rerender } = render(view(savedView))
    await user.click(screen.getByLabelText('Choose icon'))
    if (choice === 'icon') await user.click(screen.getByRole('button', { name: 'Rocket' }))
    else {
      await user.click(screen.getByRole('radio', { name: 'Yellow' }))
      await user.keyboard('{Escape}')
    }
    const remote = { ...savedView, ...(choice === 'icon' ? { color: '#654321' } : { icon: 'Automation' }) }
    rerender(view(remote))
    await user.click(screen.getByRole('button', { name: 'Save' }))
    expect(update).toHaveBeenCalledOnce()
    expect({ ...remote, ...update.mock.calls[0][1] }).toMatchObject(choice === 'icon'
      ? { icon: 'Rocket', color: '#654321' } : { icon: 'Automation', color: '#f2c94c' })
  })

  it.each(['Clear all filters', 'Remove Lead filter', 'Lead operator'])('locks project filters during Save and releases %s after refusal', async action => {
    const user = userEvent.setup()
    const lead = { id: 'lead', field: 'lead', fieldLabel: 'Lead', operator: 'is', values: [{ id: teammate.id, label: teammate.displayName }] }
    const { data, savedView } = setup({ resource: 'projects', filters: [lead] })
    let refuse!: () => void
    const update = vi.fn().mockReturnValueOnce(new Promise((_, reject) => { refuse = () => reject(new Error('Refused')) }))
      .mockRejectedValue(new Error('Refused'))
    render(<I18nProvider><ProjectsPage projects={[]} users={data.users} teams={data.teams} workspaceKey={data.workspace.urlKey}
      customerData={data} savedView={savedView} editingView onUpdateSavedView={update}/></I18nProvider>)
    fireEvent.change(screen.getByLabelText('View name'), { target: { value: 'Renamed' } })
    const save = () => user.click(screen.getByRole('button', { name: 'Save' }))
    const bar = () => screen.getByLabelText('Applied project filters')
    const change = async () => {
      fireEvent.click(within(bar()).getByRole('button', { name: action }))
      if (action === 'Lead operator') fireEvent.click(await screen.findByRole('menuitemradio', { name: 'is not' }))
    }
    await save()
    expect(update).toHaveBeenCalledExactlyOnceWith(savedView.id, { name: 'Renamed' })
    expect.soft(bar().closest('[inert]')).not.toBeNull()
    await change()
    await act(async () => refuse())
    await save()
    expect(update).toHaveBeenCalledTimes(2)
    expect(update.mock.calls[1]).toEqual(update.mock.calls[0])
    expect(bar().closest('[inert]')).toBeNull()
    await change()
    await save()
    expect(update.mock.calls[2][1].filters).toEqual(action === 'Lead operator' ? [{ ...lead, operator: 'isNot' }] : [])
  })

  it.each(['pending', 'confirming'])('keeps a personal insight until Create succeeds (%s)', async mode => {
    const user = userEvent.setup()
    const { data, savedView } = setup()
    const key = 'flow:saved-view:__new-view:insights'
    localStorage.setItem(key + '-intro', 'dismissed')
    let refuse!: () => void, complete!: (view: SavedView) => void, confirm!: (value: boolean) => void
    const create = vi.fn().mockReturnValueOnce(new Promise((_, reject) => { refuse = () => reject(new Error('Refused')) }))
      .mockReturnValueOnce(new Promise<SavedView>(resolve => { complete = resolve }))
    const ask = vi.spyOn(dialogs, 'confirmAction').mockResolvedValue(true)
    const success = vi.spyOn(toast, 'success').mockReturnValue('success')
    onTestFinished(() => { ask.mockRestore(); success.mockRestore() })
    render(<MemoryRouter>{page(data, { creatingView: true, onCreateSavedView: create })}</MemoryRouter>)
    const submit = () => user.click(screen.getByRole('button', { name: 'Create view' }))
    const publish = () => screen.getByRole('button', { name: 'Save current insight' })
    if (mode === 'pending') await submit()
    await user.click(screen.getByRole('button', { name: /^Open insights$/i }))
    await user.click(screen.getByRole('button', { name: 'Slice' }))
    await user.click(await screen.findByRole('menuitem', { name: 'Assignee' }))
    const personal = localStorage.getItem(key)
    expect(JSON.parse(personal!)).toMatchObject({ slice: 'assignee' })
    if (mode === 'confirming') {
      ask.mockReturnValueOnce(new Promise<boolean>(resolve => { confirm = resolve }))
      await user.click(publish())
      await submit()
      await act(async () => confirm(true))
    } else {
      expect.soft(publish()).toBeDisabled()
      await user.click(publish())
      expect.soft(ask).not.toHaveBeenCalled()
    }
    expect.soft(success).not.toHaveBeenCalled()
    expect(localStorage.getItem(key)).toBe(personal)
    await act(async () => refuse())
    expect(publish()).toBeEnabled()
    await user.click(publish())
    expect(localStorage.getItem(key)).toBe(personal)
    expect(success).not.toHaveBeenCalled()
    await submit()
    expect(create.mock.calls[1][0].insights).toMatchObject({ slice: 'assignee' })
    await act(async () => complete({ ...savedView, ...create.mock.calls[1][0] }))
    expect(localStorage.getItem(key)).toBeNull()
  })

  it.each(['bucket', 'bucket wide', 'clear', 'F', 'Shift+V'])('locks %s outside the draft until a refused save releases it', async action => {
    const media = window.matchMedia.bind(window)
    const desktop = vi.spyOn(window, 'matchMedia').mockImplementation(query => ({ ...media(query), matches: query === DESKTOP_LAYOUT_QUERY || (action === 'bucket wide' && query === '(min-width: 801px)') }))
    onTestFinished(() => { desktop.mockRestore() })
    const { data, savedView } = setup({ filters: [urgent] })
    if (action === 'clear') data.issues = data.issues.filter(issue => issue.priority !== 1)
    let refuse!: () => void
    const update = vi.fn().mockReturnValueOnce(new Promise((_, reject) => { refuse = () => reject(new Error('Refused')) }))
      .mockRejectedValue(new Error('Refused'))
    render(page(data, { savedView, editingView: true, onUpdateSavedView: update }))
    fireEvent.change(screen.getByLabelText('View name'), { target: { value: 'Renamed' } })
    const save = () => fireEvent.click(screen.getByRole('button', { name: 'Save' }))
    const button = () => action.startsWith('bucket') ? within(screen.getByRole('tabpanel', { name: 'Assignees' })).getByRole('button')
      : screen.getByRole('button', { name: 'Clear Filters' })
    const key = () => fireEvent.keyDown(document.body, action === 'F' ? { key: 'f' } : { key: 'V', shiftKey: true })
    const shortcut = action === 'F' || action === 'Shift+V'
    save()
    expect(update).toHaveBeenCalledExactlyOnceWith(savedView.id, { name: 'Renamed' })
    if (shortcut) expect(key()).toBe(true)
    else {
      const control = button()
      fireEvent.click(control)
      expect.soft(control).toBeDisabled()
    }
    await act(async () => refuse())
    await userEvent.click(screen.getByRole('button', { name: 'Save' }))
    expect(update).toHaveBeenCalledTimes(2)
    expect(update.mock.calls[1]).toEqual(update.mock.calls[0])
    if (shortcut) {
      expect(key()).toBe(false)
      if (action === 'F') expect(await screen.findByRole('option', { name: 'Priority' })).toBeVisible()
      else expect(await screen.findByRole('combobox', { name: 'Grouping' })).toBeVisible()
    } else {
      expect(button()).toBeEnabled()
      fireEvent.click(button())
      if (action.startsWith('bucket')) expect(screen.getByRole('button', { name: 'Assignee values' })).toBeVisible()
      else expect(screen.getByText('High one')).toBeVisible()
    }
  })

  it('locks the clear filters shortcut until a refused save releases the draft', async () => {
    const { data, savedView } = setup({ filters: [urgent] })
    let refuse!: () => void
    const update = vi.fn().mockReturnValueOnce(new Promise((_, reject) => { refuse = () => reject(new Error('Refused')) }))
      .mockResolvedValue(savedView)
    render(page(data, { savedView, editingView: true, onUpdateSavedView: update }))
    const name = screen.getByLabelText('View name')
    fireEvent.change(name, { target: { value: 'Renamed' } })
    fireEvent.click(screen.getByRole('button', { name: 'Save' }))
    expect(name).toHaveAttribute('readonly')
    fireEvent.keyDown(document.body, { altKey: true, shiftKey: true, code: 'KeyF' })
    await act(async () => refuse())
    await userEvent.click(screen.getByRole('button', { name: 'Save' }))
    expect(update).toHaveBeenCalledTimes(2)
    expect(update.mock.calls[1]).toEqual(update.mock.calls[0])
  })

  it('hides the page toolbar, keeps the count row, and saves without resetting scope or owner', async () => {
    const user = userEvent.setup()
    const { data, savedView } = setup({ filters: [urgent] })
    const update = vi.fn(async (_id: string, input: SavedViewMutationInput) => ({ ...savedView, ...input }) as SavedView)
    const finish = vi.fn()
    render(page(data, { savedView, editingView: true, onUpdateSavedView: update, onFinishEditSavedView: finish }))
    const card = screen.getByRole('region', { name: 'Edit view' })
    expect(card.closest('[data-issue-explorer]')).not.toHaveAttribute('data-creating-view')
    expect(screen.queryByRole('button', { name: /view details/ })).not.toBeInTheDocument()
    expect(screen.getByText('1 issue')).toBeInTheDocument()
    // The card has its own filter / display buttons and the view's chips.
    expect(within(card).getByRole('button', { name: 'Add filter' })).toBeInTheDocument()
    expect(within(card).getByRole('button', { name: 'Display options' })).toBeInTheDocument()
    expect(within(card).getByRole('button', { name: 'Priority values' })).toHaveTextContent('Urgent')
    expect(within(card).getByRole('textbox', { name: 'View name' })).not.toHaveFocus()
    // "Save to" is available while editing and starts at the view's own scope.
    expect(within(card).getByRole('button', { name: 'Save to Personal' })).toBeInTheDocument()
    fireEvent.change(within(card).getByRole('textbox', { name: 'View name' }), { target: { value: 'Renamed' } })
    // The header follows the draft name.
    expect(screen.getAllByText('Renamed').length).toBeGreaterThan(0)
    await user.click(within(card).getByRole('button', { name: /^Save$/ }))
    await waitFor(() => expect(update).toHaveBeenCalledOnce())
    const input = update.mock.calls[0][1]
    expect(input).toEqual({ name: 'Renamed' })
    expect({ ...savedView, ...input }).toMatchObject({ name: 'Renamed', scope: 'personal', teamId: '', filters: [urgent] })
    expect(input).not.toHaveProperty('ownerId')
    expect(input).not.toHaveProperty('resource')
    expect(finish).toHaveBeenCalled()
  })

  it('closes without sending stale settings when the saved filters and display change during editing', async () => {
    const { data, savedView } = setup({ filters: [urgent] })
    const update = vi.fn(), finish = vi.fn()
    const view = (savedView: SavedView) => page(data, { savedView, editingView: true, onUpdateSavedView: update, onFinishEditSavedView: finish })
    const { rerender } = render(view(savedView))
    rerender(view({ ...savedView, filters: [high], display: { grouping: 'priority' }, icon: 'Rocket', color: '#654321' }))
    await userEvent.click(screen.getByRole('button', { name: 'Save' }))
    expect(update).not.toHaveBeenCalled()
    expect(finish).toHaveBeenCalledOnce()
  })

  it.each([
    ['orderDirection', ['orderCompletedByRecency', 'showSubIssues', 'showEmptyGroups', 'showEmptyRows', 'nestedSubIssues', 'showTriageIssues', 'showArchived', 'showSubTeamIssues']],
    ['orderingDirection', ['showEmptyGroups', 'showEmptyRows', 'onlyLeadTeamProjects']],
  ] as const)('compares every display switch for %s with an unset switch', (direction, switches) => {
    for (const key of switches) {
      expect(displayEdits({}, { [key]: false }, direction)).toEqual({})
      expect(displayEdits({ [key]: false }, {}, direction)).toEqual({})
      expect(displayEdits({}, { [key]: true }, direction)).toEqual({ [key]: true })
      expect(displayEdits({ [key]: true }, { [key]: false }, direction)).toEqual({ [key]: false })
    }
  })

  it.each([false, true])('keeps shared empty project rows after undoing the personal toggle, rename %s', async rename => {
    const user = userEvent.setup()
    const display = { layout: 'board', grouping: 'Status', subGrouping: 'Team', properties: [] }
    localStorage.setItem('flow:projects:view:workspace:workspace:view-1', JSON.stringify(display))
    const { data, savedView } = setup({ resource: 'projects', display: { ...display, showEmptyRows: true } })
    const update = vi.fn().mockResolvedValue(savedView)
    render(<I18nProvider><ProjectsPage projects={[]} users={data.users} teams={data.teams} workspaceKey={data.workspace.urlKey}
      customerData={data} savedView={savedView} editingView onUpdateSavedView={update}/></I18nProvider>)
    const name = screen.getByLabelText('View name')
    await user.click(within(name.closest('section')!).getByRole('button', { name: 'Display options' }))
    const rows = screen.getByRole('checkbox', { name: 'Show empty rows' })
    expect(rows).not.toBeChecked()
    await user.click(rows)
    expect(rows).toBeChecked()
    await user.click(rows)
    expect(rows).not.toBeChecked()
    await user.keyboard('{Escape}')
    if (rename) fireEvent.change(name, { target: { value: 'Renamed' } })
    await user.click(screen.getByRole('button', { name: 'Save' }))
    if (rename) expect(update).toHaveBeenCalledExactlyOnceWith(savedView.id, { name: 'Renamed' })
    else expect(update).not.toHaveBeenCalled()
    expect(name).not.toBeInTheDocument()
  })

  it.each(['unchanged', 'rename', 'property'])('keeps restored hidden board columns personal on %s', async edit => {
    const user = userEvent.setup()
    const key = 'workspace:issue-explorer:view:view-1:display'
    const display = { layout: 'board', grouping: 'priority', properties: [], hiddenGroupIds: [] }
    const { data, savedView } = setup({ display })
    const hiddenGroupIds = ['priority-2', 'priority-4']
    localStorage.setItem(key, JSON.stringify({ hiddenGroupIds }))
    const update = vi.fn().mockResolvedValue(savedView)
    render(page(data, { savedView, editingView: true, onUpdateSavedView: update }))
    const hidden = screen.getByRole('region', { name: 'Hidden columns' })
    await user.click(within(hidden).getByRole('button', { name: /High/ }))
    const column = screen.getByRole('listitem', { name: 'High' })
    await user.click(within(column).getByRole('button', { name: 'Open menu' }))
    await user.click(await screen.findByRole('menuitem', { name: 'Hide column' }))
    expect(JSON.parse(localStorage.getItem(key)!).hiddenGroupIds).toEqual([...hiddenGroupIds].reverse())
    if (edit === 'rename') fireEvent.change(screen.getByLabelText('View name'), { target: { value: 'New' } })
    if (edit === 'property') {
      await user.click(screen.getByRole('button', { name: 'Display options' }))
      await user.click(screen.getByRole('button', { name: 'Priority', pressed: false }))
      await user.keyboard('{Escape}')
    }
    await user.click(screen.getByRole('button', { name: 'Save' }))
    if (edit === 'unchanged') expect(update).not.toHaveBeenCalled()
    else expect(update).toHaveBeenCalledExactlyOnceWith(savedView.id, edit === 'rename' ? { name: 'New' } : { display: { ...display, properties: ['priority'] } })
    expect(screen.queryByLabelText('View name')).toBeNull()
    expect(new Set(JSON.parse(localStorage.getItem(key)!).hiddenGroupIds)).toEqual(new Set(hiddenGroupIds))
  })

  it.each([true, false])('keeps only untouched personal display settings after saving Priority, personal board %s', async board => {
    const user = userEvent.setup()
    const key = 'workspace:issue-explorer:view:view-1:display'
    const display = { layout: 'list', properties: [], showEmptyGroups: false }
    const { data, savedView } = setup({ display })
    localStorage.setItem(key, JSON.stringify({ ...display, layout: board ? 'board' : 'list' }))
    const update = vi.fn().mockResolvedValue(savedView)
    const edit = (view: SavedView) => page(data, { savedView: view, editingView: true, onUpdateSavedView: update })
    const { rerender, unmount } = render(edit(savedView))
    const open = () => user.click(screen.getByRole('button', { name: 'Display options' }))
    await open()
    await user.click(screen.getByRole('button', { name: 'Priority', pressed: false }))
    await user.keyboard('{Escape}')
    rerender(edit({ ...savedView, display: { ...display, showEmptyGroups: true } }))
    await user.click(screen.getByRole('button', { name: 'Save' }))
    expect(update).toHaveBeenCalledExactlyOnceWith(savedView.id, {
      display: { ...display, properties: ['priority'], showEmptyGroups: true },
    })
    unmount()
    const reopen = async (layout: 'Board' | 'List') => {
      const viewer = render(page(data, { savedView: { ...savedView, ...update.mock.calls[0][1] } }))
      await open()
      expect(screen.getByRole('tab', { name: layout })).toHaveAttribute('aria-selected', 'true')
      expect(screen.getByRole('button', { name: 'Priority', pressed: true })).toBeVisible()
      expect(screen.getByRole('checkbox', { name: layout === 'Board' ? 'Show empty columns' : 'Show empty groups' })).toBeChecked()
      viewer.unmount()
    }
    await reopen(board ? 'Board' : 'List')
    expect(JSON.parse(localStorage.getItem(key) ?? 'null')).toEqual(board ? { layout: 'board' } : null)
    localStorage.removeItem(key)
    await reopen('List')
  })

  it.each([true, false])('keeps personal Assignee separate when saving shared Priority visibility (%s)', async visible => {
    const user = userEvent.setup()
    const key = 'workspace:issue-explorer:view:view-1:display'
    const properties = visible ? [] : ['priority', 'assignee']
    const { data, savedView } = setup({ scope: 'workspace', display: { properties } })
    localStorage.setItem(key, JSON.stringify({ properties: visible ? ['assignee'] : ['priority'] }))
    const update = vi.fn().mockResolvedValue(savedView)
    const edit = (view: SavedView) => page(data, { savedView: view, editingView: true, onUpdateSavedView: update })
    const { rerender, unmount } = render(edit(savedView))
    const open = () => user.click(screen.getByRole('button', { name: 'Display options' }))
    await open()
    await user.click(screen.getByRole('button', { name: 'Priority', pressed: !visible }))
    await user.keyboard('{Escape}')
    rerender(edit({ ...savedView, display: { properties: [...properties, 'status'] } }))
    await user.click(screen.getByRole('button', { name: 'Save' }))
    expect(update).toHaveBeenCalledExactlyOnceWith(savedView.id, {
      display: { properties: visible ? ['status', 'priority'] : ['assignee', 'status'] },
    })
    unmount()
    for (const personal of [true, false]) {
      if (!personal) localStorage.removeItem(key)
      const viewer = render(page(data, { savedView: { ...savedView, ...update.mock.calls[0][1] } }))
      await open()
      for (const [name, pressed] of [['Assignee', personal === visible], ['Priority', visible], ['Status', true]] as const) {
        expect(screen.getByRole('button', { name, pressed })).toBeVisible()
      }
      viewer.unmount()
    }
  })

  it.each([true, false].flatMap(visible => [true, false].map(rename => ({ visible, rename }))))(
    'reconciles Priority already shared as $visible on save with rename $rename', async ({ visible, rename }) => {
      const user = userEvent.setup()
      const key = 'workspace:issue-explorer:view:view-1:display'
      const properties = visible ? ['priority'] : []
      const { data, savedView } = setup({ scope: 'workspace', display: { layout: 'list', properties } })
      const personal = [...(visible ? [] : ['priority']), ...(rename ? ['assignee'] : [])]
      localStorage.setItem(key, JSON.stringify({ properties: personal }))
      const update = vi.fn().mockResolvedValue(savedView)
      const finish = vi.fn()
      const edit = (view: SavedView) => page(data, { savedView: view, editingView: true, onUpdateSavedView: update, onFinishEditSavedView: finish })
      const { rerender, unmount } = render(edit(savedView))
      const open = () => user.click(screen.getByRole('button', { name: 'Display options' }))
      await open()
      await user.click(screen.getByRole('button', { name: 'Priority', pressed: !visible }))
      await user.keyboard('{Escape}')
      if (rename) fireEvent.change(screen.getByLabelText('View name'), { target: { value: 'Renamed' } })
      const latest = { ...savedView, display: { layout: 'board', properties: [...properties, 'status'] } }
      rerender(edit(latest))
      await user.click(screen.getByRole('button', { name: 'Save' }))
      if (rename) expect(update).toHaveBeenCalledExactlyOnceWith(savedView.id, { name: 'Renamed' })
      else expect.soft(update).not.toHaveBeenCalled()
      expect(finish).toHaveBeenCalledOnce()
      unmount()
      expect.soft(JSON.parse(localStorage.getItem(key) ?? 'null')).toEqual(rename ? { properties: [...properties, 'status', 'assignee'] } : null)
      for (const local of [true, false]) {
        if (!local) localStorage.removeItem(key)
        const viewer = render(page(data, { savedView: latest }))
        await open()
        expect(screen.getByRole('tab', { name: 'Board' })).toHaveAttribute('aria-selected', 'true')
        for (const [name, pressed] of [['Assignee', local && rename], ['Priority', visible], ['Status', true]] as const) {
          expect(screen.getByRole('button', { name, pressed })).toBeVisible()
        }
        viewer.unmount()
      }
    })

  it.each([false, true])('keeps a reopened draft during a column save, another tab changed the display %s', async replaced => {
    const user = userEvent.setup()
    const key = 'workspace:issue-explorer:view:view-1:display'
    const { data, savedView } = setup({ scope: 'workspace', display: { properties: [] } })
    localStorage.setItem(key, JSON.stringify({ properties: ['assignee'] }))
    let release!: (view: SavedView) => void
    const update = vi.fn(() => new Promise<SavedView>(resolve => { release = resolve }))
    const finish = vi.fn()
    const edit = () => render(page(data, { savedView, editingView: true, onUpdateSavedView: update, onFinishEditSavedView: finish }))
    const first = edit()
    await user.click(screen.getByRole('button', { name: 'Display options' }))
    await user.click(screen.getByRole('button', { name: 'Priority', pressed: false }))
    await user.keyboard('{Escape}')
    await user.click(screen.getByRole('button', { name: 'Save' }))
    const display = { properties: ['priority'] }
    expect(update).toHaveBeenCalledExactlyOnceWith(savedView.id, { display })
    first.unmount()
    edit()
    const name = screen.getByLabelText('View name')
    await user.type(name, ' draft')
    const replacement = JSON.stringify({ grouping: 'team', properties: ['status'] })
    if (replaced) localStorage.setItem(key, replacement)
    await act(async () => release({ ...savedView, display }))
    expect(finish).not.toHaveBeenCalled()
    expect(name).toHaveValue('Mine draft')
    expect(name).toHaveFocus()
    expect(localStorage.getItem(key)).toBe(replaced ? replacement : JSON.stringify({ properties: ['priority', 'assignee'] }))
  })

  it.each([false, true])('reconciles the personal display after leaving during Save, replaced %s', async replaced => {
    const user = userEvent.setup()
    const key = 'workspace:issue-explorer:view:view-1:display'
    const { data, savedView } = setup({ scope: 'workspace', display: { grouping: 'status', properties: [] } })
    const url = workspaceSavedViewPath(data.workspace.urlKey, savedView.id)
    let release!: (view: SavedView) => void
    const update = vi.fn(() => new Promise<SavedView>(resolve => { release = resolve }))
    const saved = { ...savedView, display: { ...savedView.display, properties: ['priority'] } }
    function RoutedView() {
      const { pathname } = useLocation()
      const navigate = useNavigate()
      if (pathname === '/') return <Link to={url}>Reopen view</Link>
      if (pathname === url) return page(data, { savedView: { ...saved, display: { ...saved.display, grouping: 'assignee' } } })
      return <><Link to="/">Leave editor</Link>{page(data, {
        savedView, editingView: true, onUpdateSavedView: update, onFinishEditSavedView: () => void navigate(url),
      })}</>
    }
    render(<MemoryRouter initialEntries={[url + '/edit']}><RoutedView/></MemoryRouter>)
    const open = () => user.click(screen.getByRole('button', { name: 'Display options' }))
    await open()
    await user.click(screen.getByRole('button', { name: 'Priority', pressed: false }))
    await user.keyboard('{Escape}')
    await user.click(screen.getByRole('button', { name: 'Save' }))
    expect(update).toHaveBeenCalledExactlyOnceWith(savedView.id, { display: saved.display })
    await user.click(screen.getByText('Leave editor'))
    const replacement = JSON.stringify({ grouping: 'priority' })
    if (replaced) localStorage.setItem(key, replacement)
    await act(async () => release(saved))
    expect(screen.getByText('Reopen view')).toBeVisible()
    expect(localStorage.getItem(key)).toBe(replaced ? replacement : null)
    await user.click(screen.getByText('Reopen view'))
    await open()
    expect(screen.getByRole('combobox', { name: 'Grouping' })).toHaveTextContent(replaced ? 'Priority' : 'Assignee')
    expect(screen.getByRole('button', { name: 'Priority', pressed: true })).toBeVisible()
  })

  it.each(['reset', 'replacement'])("respects another tab's %s when a display save completes", async change => {
    const user = userEvent.setup()
    const key = 'workspace:issue-explorer:view:view-1:display'
    const { data, savedView } = setup({ scope: 'workspace', display: { layout: 'list', properties: [] } })
    localStorage.setItem(key, JSON.stringify({ layout: 'board' }))
    let release!: (view: SavedView) => void
    const update = vi.fn(() => new Promise<SavedView>(resolve => { release = resolve }))
    const finish = vi.fn()
    const editor = render(page(data, { savedView, editingView: true, onUpdateSavedView: update, onFinishEditSavedView: finish }))
    const open = () => user.click(screen.getByRole('button', { name: 'Display options' }))
    await open()
    await user.click(screen.getByRole('button', { name: 'Priority', pressed: false }))
    await user.keyboard('{Escape}')
    await user.click(screen.getByRole('button', { name: 'Save' }))
    const display = { ...savedView.display, properties: ['priority'] }
    expect(update).toHaveBeenCalledExactlyOnceWith(savedView.id, { display })
    const other = render(page(data, { savedView }))
    await user.click(within(other.container).getByRole('button', { name: 'Display options' }))
    await user.click(screen.getByRole('button', { name: /^Reset/ }))
    other.unmount()
    if (change === 'replacement') localStorage.setItem(key, JSON.stringify({ grouping: 'assignee' }))
    const expected = localStorage.getItem(key)
    if (change === 'reset') expect(expected).toBeNull()
    await act(async () => release({ ...savedView, display }))
    expect(finish).toHaveBeenCalledOnce()
    expect(localStorage.getItem(key)).toBe(expected)
    editor.unmount()
    render(page(data, { savedView: { ...savedView, display } }))
    await open()
    expect(screen.getByRole('tab', { name: 'List' })).toHaveAttribute('aria-selected', 'true')
    expect(screen.getByRole('button', { name: 'Priority', pressed: true })).toBeVisible()
    if (change === 'replacement') expect(screen.getByRole('combobox', { name: 'Grouping' })).toHaveTextContent('Assignee')
  })

  it.each([true, false])('checks the submitted personal display when a default finishes, later edit %s', async edited => {
    const user = userEvent.setup()
    const key = 'workspace:issue-explorer:view:view-1:display'
    const { data, savedView } = setup({ scope: 'workspace', display: { grouping: 'status', properties: [] } })
    let release!: (view: SavedView) => void
    const update = vi.fn().mockReturnValueOnce(new Promise<SavedView>(resolve => { release = resolve })).mockResolvedValue(savedView)
    const open = () => user.click(screen.getByRole('button', { name: 'Display options' }))
    const first = render(page(data, { savedView, onUpdateSavedView: update }))
    await open()
    await user.click(screen.getByRole('button', { name: 'Priority', pressed: false }))
    await user.click(screen.getByRole('button', { name: 'Save as default for view' }))
    const submitted = { ...savedView, ...update.mock.calls[0][1] }
    expect(JSON.parse(localStorage.getItem(key)!)).toEqual(submitted.display)
    first.unmount()
    if (edited) {
      const other = render(page(data, { savedView: submitted }))
      await open()
      await user.click(screen.getByRole('combobox', { name: 'Grouping' }))
      await user.click(screen.getByRole('option', { name: 'Assignee' }))
      other.unmount()
      const editor = render(page(data, { savedView: submitted, editingView: true, onUpdateSavedView: update }))
      await open()
      await user.click(screen.getByRole('button', { name: 'Status', pressed: false }))
      await user.keyboard('{Escape}')
      await user.click(screen.getByRole('button', { name: 'Save' }))
      expect(update).toHaveBeenCalledTimes(2)
      expect(JSON.parse(localStorage.getItem(key)!)).toEqual({ grouping: 'assignee' })
      editor.unmount()
    }
    await act(async () => release(submitted))
    expect(JSON.parse(localStorage.getItem(key) ?? 'null')).toEqual(edited ? { grouping: 'assignee' } : null)
    render(page(data, { savedView: { ...savedView, ...update.mock.lastCall![1] } }))
    await open()
    expect(screen.getByRole('combobox', { name: 'Grouping' })).toHaveTextContent(edited ? 'Assignee' : 'Status')
    expect(screen.getByRole('button', { name: 'Priority', pressed: true })).toBeVisible()
    expect(screen.getByRole('button', { name: 'Status', pressed: edited })).toBeVisible()
  })

  it('keeps newer display options while changing layout', async () => {
    const user = userEvent.setup()
    const { data, savedView } = setup({ display: { layout: 'list', showEmptyGroups: false } })
    const update = vi.fn().mockResolvedValue(savedView)
    const view = (savedView: SavedView) => page(data, { savedView, editingView: true, onUpdateSavedView: update })
    const { rerender } = render(view(savedView))
    await user.click(screen.getByRole('button', { name: 'Display options' }))
    await user.click(screen.getByRole('tab', { name: 'Board' }))
    await user.keyboard('{Escape}')
    rerender(view({ ...savedView, display: { layout: 'list', showEmptyGroups: true } }))
    await user.click(screen.getByRole('button', { name: 'Save' }))
    expect(update.mock.calls[0][1].display).toMatchObject({ layout: 'board', showEmptyGroups: true })
  })

  it.each(['icon', 'color'])('saves only the chosen %s when the picker shows a suggested icon', async choice => {
    const user = userEvent.setup()
    const { data, savedView } = setup({ icon: 'CustomView' })
    const update = vi.fn().mockResolvedValue(savedView)
    render(page(data, { savedView, editingView: true, onUpdateSavedView: update }))
    await addPriorityFilter(user, /Urgent/)
    await user.click(screen.getByLabelText('Choose icon'))
    const alert = screen.getByRole('button', { name: 'Alert' })
    expect(alert).toHaveAttribute('data-selected', 'true')
    if (choice === 'icon') await user.click(alert)
    else {
      await user.click(screen.getByRole('radio', { name: 'Yellow' }))
      await user.keyboard('{Escape}')
    }
    await user.click(screen.getByRole('button', { name: 'Save' }))
    expect(update).toHaveBeenCalledExactlyOnceWith(savedView.id, {
      filters: [expect.objectContaining({ field: 'priority' })],
      ...(choice === 'icon' ? { icon: 'Alert' } : { color: '#f2c94c' }),
    })
  })

  it('saves an edit to just the filters', async () => {
    const user = userEvent.setup()
    const { data, savedView } = setup()
    const update = vi.fn().mockResolvedValue(savedView)
    render(page(data, { savedView, editingView: true, onUpdateSavedView: update }))
    await addPriorityFilter(user, /Urgent/)
    expect(screen.getByLabelText('Description (optional)')).toHaveValue('Issues with urgent priority')
    await user.click(screen.getByRole('button', { name: 'Save' }))
    expect(Object.keys(update.mock.calls[0][1])).toEqual(['filters'])
    expect(update).toHaveBeenCalledWith(savedView.id, expect.objectContaining({ filters: [expect.objectContaining({ field: 'priority' })] }))
  })

  it('moves the view through "Save to" while editing', async () => {
    const user = userEvent.setup()
    const { data, savedView } = setup()
    const update = vi.fn(async (_id: string, input: SavedViewMutationInput) => ({ ...savedView, ...input }) as SavedView)
    render(page(data, { savedView, editingView: true, onUpdateSavedView: update }))
    await user.click(screen.getByRole('button', { name: 'Save to Personal' }))
    await user.click(screen.getByRole('menuitemradio', { name: 'Workspace' }))
    await user.click(screen.getByRole('button', { name: /^Save$/ }))
    await waitFor(() => expect(update).toHaveBeenCalledOnce())
    expect(update.mock.calls[0][1]).toMatchObject({ scope: 'workspace', teamId: '' })
  })

  it('Escape leaves edit mode and discards the draft', async () => {
    const user = userEvent.setup()
    const { data, savedView } = setup()
    const update = vi.fn(), finish = vi.fn()
    render(page(data, { savedView, editingView: true, onUpdateSavedView: update, onFinishEditSavedView: finish }))
    fireEvent.change(screen.getByRole('textbox', { name: 'View name' }), { target: { value: 'Draft' } })
    await user.keyboard('{Escape}')
    expect(finish).toHaveBeenCalledOnce()
    expect(update).not.toHaveBeenCalled()
    expect(screen.queryByRole('region', { name: 'Edit view' })).not.toBeInTheDocument()
  })
})

describe('temporary filters on a saved view (the reference app band)', () => {
  it('clears only temporary filters from the empty-state recovery card', async () => {
    const user = userEvent.setup()
    const { data, savedView } = setup({ filters: [high] })
    history.replaceState(null, '', `/workspace/view/mine-view-1?filter=${encodeFiltersParam([urgent as never])}`)
    render(page(data, { savedView }))
    expect(screen.getAllByText('1 issue').length).toBeGreaterThan(0)
    await user.click(screen.getAllByRole('button', { name: 'Clear Filters' })[0])
    await screen.findByText('High one')
    expect(screen.queryByText('Urgent one')).not.toBeInTheDocument()
    expect(savedView.filters).toEqual([high])
    expect(new URLSearchParams(location.search).has('filter')).toBe(false)
  })
  it('shows the band with Clear and Save ⌄, the hidden-by-filters footer and a shareable ?filter=', async () => {
    const user = userEvent.setup()
    const { data, savedView } = setup()
    render(page(data, { savedView, onUpdateSavedView: vi.fn() }))
    expect(screen.queryByRole('button', { name: 'Clear all filters' })).not.toBeInTheDocument()
    await addPriorityFilter(user, /^High/)
    await waitFor(() => expect(screen.queryByText('Low one')).not.toBeInTheDocument())
    expect(screen.getAllByRole('button', { name: 'Add another filter' })).toHaveLength(2)
    expect(screen.getByRole('status')).toHaveTextContent('2 issues hidden by filters')
    const param = new URLSearchParams(location.search).get('filter')
    expect(decodeFiltersParam(param).map(filter => filter.values?.[0].value)).toEqual(['2'])
    await user.click(screen.getAllByRole('button', { name: 'Clear all filters' })[0])
    await waitFor(() => expect(screen.getByText('Low one')).toBeInTheDocument())
    expect(new URLSearchParams(location.search).has('filter')).toBe(false)
    expect(screen.queryByRole('status')).not.toBeInTheDocument()
  })

  it('"Save to this view" merges only the filters into the view', async () => {
    const user = userEvent.setup()
    const { data, savedView } = setup({ filters: [high] })
    const update = vi.fn(async (_id: string, input: SavedViewMutationInput) => ({ ...savedView, ...input }) as SavedView)
    history.replaceState(null, '', `/workspace/view/mine-view-1?filter=${encodeFiltersParam([urgent as never])}`)
    render(page(data, { savedView, onUpdateSavedView: update }))
    // The ?filter= parameter is read on load: High (view) AND Urgent (temporary) match nothing.
    expect(screen.getAllByRole('button', { name: 'Priority values' }).at(-1)).toHaveTextContent('Urgent')
    expect(screen.queryByText('High one')).not.toBeInTheDocument()
    await user.click(screen.getByRole('button', { name: 'Save view options' }))
    await user.click(screen.getByRole('menuitem', { name: /Save to this view/ }))
    await waitFor(() => expect(update).toHaveBeenCalledOnce())
    expect(update.mock.calls[0][1]).toEqual({ filters: [high, expect.objectContaining({ field: 'priority', value: '1' })] })
    await waitFor(() => expect(screen.queryByRole('button', { name: 'Save view options' })).not.toBeInTheDocument())
  })

  it('"Create new view…" opens the new-view card with the view and temporary filters', async () => {
    const user = userEvent.setup()
    const { data, savedView } = setup({ filters: [high] })
    const create = vi.fn(async (input: SavedViewMutationInput) => ({ ...savedView, ...input, id: 'new' }) as SavedView)
    render(page(data, { savedView, onUpdateSavedView: vi.fn(), onCreateSavedView: create, onNavigateSavedView: vi.fn() }))
    await addPriorityFilter(user, /^Urgent/)
    await user.click(screen.getByRole('button', { name: 'Save view options' }))
    await user.click(screen.getByRole('menuitem', { name: /Create new view/ }))
    const card = await screen.findByRole('region', { name: 'New view' })
    expect(card.closest('[data-issue-explorer]')).toHaveAttribute('data-creating-view', 'true')
    expect(within(card).getAllByRole('button', { name: 'Priority values' }).map(button => button.textContent)).toEqual(['High', 'Urgent'])
    expect(within(card).getByRole('button', { name: 'Save to Personal' })).toBeInTheDocument()
    await user.click(within(card).getByRole('button', { name: 'Create view' }))
    await waitFor(() => expect(create).toHaveBeenCalledOnce())
    expect(create.mock.calls[0][0].filters).toHaveLength(2)
    expect(create.mock.calls[0][0]).toMatchObject({ scope: 'personal' })
  })
})
