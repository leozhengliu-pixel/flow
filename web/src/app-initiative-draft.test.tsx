import { act, render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { Link, MemoryRouter } from 'react-router-dom'
import { afterEach, expect, it, vi } from 'vitest'
import type { BootstrapData } from '@/types/flow'
import { ProjectsPage } from '@/components/projects-page/projects-page'
import { InitiativesPage } from '@/components/initiatives/initiatives-page'
import App from './App'
import { I18nProvider } from '@/i18n/i18n'
import { mentionFixture } from '@/components/editor/mentions/mention-fixtures'
import { InitiativeDetailPage } from '@/components/initiatives/initiative-detail-page'
import { stubEditorEnvironment } from '@/test/mention-host-harness'
import { clearStoredNavigation } from '@/lib/navigation-cache'
import { makeBootstrap, project, viewer } from '@/test/fixtures'

vi.mock('@/hooks/use-workspace-realtime', () => ({ useWorkspaceRealtime: () => ({ connected: false, presence: [] }) }))
vi.mock('@/components/layout/sidebar', async original => ({
  ...await original<typeof import('@/components/layout/sidebar')>(),
  Sidebar: () => <><Link to="/workspace/initiative/second/activity">Second initiative</Link>
    {['pulse/all', 'initiative/roadmap/projects', 'initiatives', 'projects/all'].map(path => <Link key={path} to={'/workspace/' + path}>{path}</Link>)}</>,
}))
let detail: Parameters<typeof InitiativeDetailPage>[0]
vi.mock('@/lib/route-pages', () => {
  const page = Object.assign(() => null, { preload: async () => {} })
  return {
    InitiativeDetailPage: Object.assign((props: Parameters<typeof InitiativeDetailPage>[0]) => { detail = props; return <InitiativeDetailPage {...props}/> }, { preload: page.preload }),
    PulsePage: Object.assign(({ data, onReactProject }: { data: BootstrapData; onReactProject: (id: string, update: string, emoji: string) => Promise<unknown> }) =>
      <button onClick={() => void onReactProject('p0', 'u', 'heart')}>{data.projectUpdates?.p0 ? 'Loaded' : 'React'}</button>, { preload: page.preload }),
    InitiativesPage: Object.assign((props: Parameters<typeof InitiativesPage>[0]) => <InitiativesPage {...props}/>, { preload: page.preload }),
    ProjectsPage: Object.assign((props: Parameters<typeof ProjectsPage>[0]) => <ProjectsPage {...props}/>, { preload: page.preload }),
    DetailPane: page, CreateIssueDialog: page, ProjectDetailPage: page, CommandMenu: page, BulkActionBar: page,
  }
})

afterEach(() => {
  vi.unstubAllGlobals()
  clearStoredNavigation()
  localStorage.clear()
})

it('leaves typed text with its initiative when switching activity pages from the sidebar', async () => {
  stubEditorEnvironment()
  const first = mentionFixture().initiatives[0]
  const second = { ...first, id: 'initiative-2', slugId: 'second', name: 'Second' }
  const data = makeBootstrap({ initiatives: [first, second], projectTemplates: [], drafts: [], userSettings: {} })
  const saved = vi.fn()
  vi.stubGlobal('fetch', async (url: string, init: RequestInit) => {
    if (url === '/api/auth/session') return Response.json({ user: viewer })
    if (url === '/api/account/bootstrap') return Response.json({ viewer, workspaces: [{ workspace: data.workspace }] })
    if (url === '/api/issue-records/bootstrap') return Response.json(data)
    if (url === '/api/drafts' && init.method === 'POST') {
      const draft = JSON.parse(String(init.body))
      saved(draft.resourceId, draft.body)
      return Response.json({ ...draft, id: 'draft', userId: viewer.id })
    }
    return Response.json([])
  })
  const user = userEvent.setup()
  await act(async () => {
    render(<MemoryRouter initialEntries={['/workspace/initiative/roadmap/activity']}><I18nProvider><App/></I18nProvider></MemoryRouter>)
  })
  await user.click(screen.getByLabelText('Initiative update'))
  await user.keyboard('First only')
  await user.click(screen.getByRole('link', { name: 'Second initiative' }))
  expect(screen.getByLabelText('Initiative update')).not.toHaveTextContent('First only')
  expect(saved).toHaveBeenCalledExactlyOnceWith(first.id, 'First only')
})

it.each([5, 60, 300])('reads indicators together and loads only the opened history among %i projects', async count => {
  stubEditorEnvironment()
  Element.prototype.scrollTo = vi.fn()
  const projects = Array.from({ length: count }, (_, i) => ({ ...project, id: 'p' + i, name: 'Project ' + i }))
  const initiative = { ...mentionFixture().initiatives[0], projectIds: projects.map(p => p.id) }
  const data = makeBootstrap({ projects, initiatives: [initiative], issueCollectionPaged: true, projectTemplates: [], drafts: [], userSettings: {} })
  localStorage.setItem('flow:initiative:' + initiative.id + ':details', 'true')
  const histories: string[] = [], windows: string[][] = []
  const at = '2026-09-01T00:00:00Z'
  vi.stubGlobal('fetch', async (url: string, init: RequestInit) => {
    if (url === '/api/auth/session') return Response.json({ user: viewer })
    if (url === '/api/account/bootstrap') return Response.json({ viewer, workspaces: [{ workspace: data.workspace }] })
    if (url === '/api/issue-records/bootstrap') return Response.json(data)
    if (url.startsWith('/api/sync/records?kind=projects')) {
      const query = JSON.parse(new URL(url, location.origin).searchParams.get('window')!)
      const ids: string[] = query.filters[0].values
      expect(new Headers(init.headers).get('X-Workspace-Key')).toBe(data.workspace.urlKey)
      windows.push(ids)
      const items = ids.filter(id => id !== 'p2').map(id => ({ id }))
      return Response.json({ schema: 1, revision: '1', authzEpoch: 'epoch', items, offset: 0, total: items.length, hasMore: false,
        versions: Object.fromEntries(items.map(({ id }) => [id, '1'])), latestUpdates: { [ids[0]]: at } })
    }
    if (url.endsWith('/updates')) {
      histories.push(url)
      if (url === '/api/projects/p0/updates') return Response.json([{ id: 'u', projectId: 'p0', user: viewer, body: 'Preview text', createdAt: at, health: 'onTrack', comments: [], reactions: {} }])
    }
    return Response.json([])
  })
  await act(async () => {
    render(<MemoryRouter initialEntries={['/workspace/initiative/roadmap/projects']}><I18nProvider><App/></I18nProvider></MemoryRouter>)
  })
  expect(histories).toEqual(['/api/initiatives/initiative-1/updates'])
  expect(windows).toHaveLength(Math.ceil(count / 100))
  expect(windows.flat()).toEqual(initiative.projectIds)
  expect(screen.queryByLabelText('Open updates for Project 1')).toBeNull()
  await userEvent.click(screen.getByLabelText('Open updates for Project 0'))
  expect(await screen.findByText('Preview text')).toBeVisible()
  expect(histories.slice(1)).toEqual(['/api/projects/p0/updates'])
})

async function visitInitiative(history?: () => Promise<Response>, unsupported = false, direct = false, closed = false) {
  stubEditorEnvironment()
  Element.prototype.scrollTo = vi.fn()
  const initiative = { ...mentionFixture().initiatives[0], projectIds: ['p0', 'p1', 'p2'] }
  const projects = initiative.projectIds.map((id, i) => ({ ...project, id, name: 'Project ' + i, slugId: id,
    initiatives: [initiative.id], updatedAt: i ? '2026-11-01T00:00:00Z' : new Date().toISOString() }))
  const data = makeBootstrap({ favorites: [], projects, initiatives: [initiative], issueCollectionPaged: true, projectTemplates: [], drafts: [], userSettings: {} })
  const report = { id: 'u', projectId: 'p0', body: 'September report', user: viewer, health: 'onTrack', createdAt: '2026-09-01T00:00:00Z', reactions: {}, comments: [] }
  localStorage.setItem('flow:initiative:' + initiative.id + ':details', String(!closed))
  vi.stubGlobal('fetch', async (url: string, init: RequestInit) => {
    if (url === '/api/auth/session') return Response.json({ user: viewer })
    if (url === '/api/account/bootstrap') return Response.json({ viewer, workspaces: [{ workspace: data.workspace }] })
    if (url === '/api/issue-records/bootstrap') return Response.json(data)
    if (url.startsWith('/api/sync/records?kind=projects')) return unsupported ? Response.json({}, { status: 501 }) : Response.json({
      schema: 1, revision: '1', authzEpoch: 'epoch', items: projects, offset: 0, total: 3, hasMore: false,
      versions: { p0: '1', p1: '1', p2: '1' }, latestUpdates: { p0: report.createdAt },
    })
    if (url.startsWith('/api/projects?')) return Response.json({ items: projects, total: 3, hasMore: false })
    if (url.startsWith('/api/projects/p0/updates') && ['POST', 'PATCH'].includes(init.method ?? '')) {
      return Response.json({ ...freshReport, ...JSON.parse(String(init.body)) })
    }
    if (url === '/api/projects/p0/updates') return history?.() ?? Response.json([report])
    if (url.includes('/updates/u/')) return Response.json(report)
    return Response.json([])
  })
  await act(async () => {
    render(<MemoryRouter initialEntries={[direct ? '/workspace/projects/all' : closed ? '/workspace/initiative/roadmap/activity' : '/workspace/initiative/roadmap/projects']}><I18nProvider><App/></I18nProvider></MemoryRouter>)
  })
  if (!direct && !closed) expect(document.querySelector('.li-progress-summary strong')).toHaveTextContent('2')
}

it('keeps the posted count when reacting in Pulse before any live echo', async () => {
  await visitInitiative()
  await userEvent.click(screen.getByText('pulse/all'))
  await userEvent.click(screen.getByText('React'))
  await userEvent.click(screen.getByText('initiative/roadmap/projects'))
  expect(document.querySelector('.li-progress-summary strong')).toHaveTextContent('2')
})

it('preserves the missing count in the initiative list without an aggregate', async () => {
  await visitInitiative()
  await userEvent.click(screen.getByText('initiatives'))
  expect(document.querySelector('.li-active-projects')).toHaveTextContent('2')
})

it.each([false, true])('uses the latest report date after preview and posting (direct visit: %s)', async direct => {
  localStorage.setItem('flow:projects:view:workspace:workspace:all', JSON.stringify({ ordering: 'Updated', orderingDirection: 'desc', properties: ['Health', 'Lead'] }))
  await visitInitiative(undefined, false, direct)
  if (!direct) await userEvent.click(screen.getByText('projects/all'))
  const rows = () => Array.from(document.querySelectorAll('.lp-project-row'), row =>
    [row.querySelector('strong')?.textContent, row.querySelector('.lp-project-row__health')?.textContent])
  await screen.findByText('Project 0')
  const before = rows()
  await userEvent.click(screen.getByText('Project 0').closest('.lp-project-row')!.querySelector('.lp-project-row__health')!)
  expect(await screen.findByText('September report')).toBeVisible()
  expect(before.at(direct ? 0 : -1)?.[0]).toBe('Project 0')
  if (!direct) expect(rows()).toEqual(before)
  expect(rows().at(-1)?.[0]).toBe('Project 0')
  await postReport()
  expect(rows()[0][0]).toBe('Project 0')
  expect(rows()[0][1]).toContain('now')
})

it('checks histories instead of editable health when grouped reads are unavailable', async () => {
  await visitInitiative(undefined, true)
  expect(screen.getByLabelText('Open updates for Project 0')).toBeVisible()
  expect(screen.queryByLabelText('Open updates for Project 1')).toBeNull()
})

const previewReports = ['September', 'August'].map((month, i) => ({
  id: month, projectId: 'p0', body: month + ' report', user: viewer, health: 'onTrack',
  createdAt: '2026-0' + (9 - i) + '-01T00:00:00Z', reactions: {}, comments: [],
}))

it('keeps Shift+Down while waiting for the first history without showing an empty prompt', async () => {
  let release!: (response: Response) => void
  await visitInitiative(() => new Promise(resolve => { release = resolve }))
  await userEvent.click(screen.getByLabelText('Open updates for Project 0'))
  await userEvent.keyboard('{Shift>}{ArrowDown}{/Shift}')
  const panel = screen.getByRole('dialog', { name: 'Project 0 project updates' })
  expect(panel).toHaveFocus()
  expect(panel.querySelector('.lp-project-updates-preview__empty')).toBeNull()
  expect(panel.querySelector('[role=status]')).toBeVisible()
  await act(async () => release(Response.json(previewReports)))
  expect(panel.querySelector('article.is-active')).toHaveTextContent('August report')
})

it.each(['online', 'click'])('recovers a failed first preview on %s', async action => {
  const load = vi.fn().mockResolvedValueOnce(Response.json({}, { status: 500 })).mockResolvedValueOnce(Response.json(previewReports))
  await visitInitiative(load)
  await userEvent.click(screen.getByLabelText('Open updates for Project 0'))
  const retry = await screen.findByRole('button', { name: 'Retry' })
  expect(document.querySelector('.lp-project-updates-preview__empty')).toBeNull()
  if (action === 'click') await userEvent.click(retry)
  else await act(async () => { window.dispatchEvent(new Event('online')) })
  expect(await screen.findByText('August report')).toBeVisible()
  expect(load).toHaveBeenCalledTimes(2)
})

it('resolves linked project marks on Activity with details closed before visiting Initiatives', async () => {
  await visitInitiative(undefined, false, false, true)
  expect(document.querySelector('.li-progress-summary')).toBeNull()
  await userEvent.click(screen.getByText('initiatives'))
  expect(document.querySelector('.li-active-projects')).toHaveTextContent('2')
})

it('keeps keyboard navigation inside the preview while Retry loads', async () => {
  let release!: (response: Response) => void
  const load = vi.fn().mockResolvedValueOnce(Response.json({}, { status: 500 }))
    .mockImplementationOnce(() => new Promise(resolve => { release = resolve }))
  await visitInitiative(load)
  await userEvent.click(screen.getByLabelText('Open updates for Project 0'))
  const retry = await screen.findByRole('button', { name: 'Retry' })
  retry.focus()
  await userEvent.keyboard('{Enter}{Shift>}{ArrowUp}{/Shift}')
  const panel = screen.getByRole('dialog', { name: 'Project 0 project updates' })
  expect(panel).toHaveFocus()
  await act(async () => release(Response.json(previewReports)))
  expect(panel.querySelector('article.is-active')).toHaveTextContent('August report')
  await userEvent.keyboard('{Shift>}{ArrowUp}{/Shift}')
  expect(panel.querySelector('article.is-active')).toHaveTextContent('September report')
})

const freshReport = { ...previewReports[0], id: 'new', body: 'Fresh report', createdAt: new Date().toISOString() }

async function postReport() {
  const user = userEvent.setup()
  await user.click(screen.getByRole('button', { name: 'Write project update' }))
  await user.click(screen.getByRole('textbox', { name: 'Project update' }))
  await user.keyboard(freshReport.body)
  await user.click(screen.getByRole('button', { name: 'Post update' }))
  expect(await screen.findByText(freshReport.body)).toBeVisible()
}

it('shows the confirmed post while recovering the full history after a failed preview', async () => {
  let release!: (response: Response) => void
  const load = vi.fn().mockResolvedValueOnce(Response.json({}, { status: 500 }))
    .mockImplementationOnce(() => new Promise(resolve => { release = resolve }))
  await visitInitiative(load)
  await userEvent.click(screen.getByLabelText('Open updates for Project 0'))
  expect(await screen.findByRole('button', { name: 'Retry' })).toBeVisible()
  await postReport()
  expect(detail.data.projectUpdates.p0).toBeUndefined()
  expect(load).toHaveBeenCalledTimes(2)
  await act(async () => release(Response.json([freshReport, ...previewReports])))
  expect(screen.getAllByText(freshReport.body)).toHaveLength(1)
  expect(screen.getByText('September report')).toBeVisible()
  expect(screen.getByText('August report')).toBeVisible()
  await act(async () => detail.onDeleteProjectUpdate('p0', 'new'))
  expect(detail.data.projectUpdates.p0).toEqual(previewReports)
  expect(document.querySelector('.li-progress-summary strong')).toHaveTextContent('2')
})

it.each(['edit', 'delete'])('requests full history on %s of an unloaded report', async action => {
  let release!: (response: Response) => void
  const load = vi.fn(() => new Promise<Response>(resolve => { release = resolve }))
  await visitInitiative(load)
  await act(async () => {
    if (action === 'edit') await detail.onUpdateProjectUpdate('p0', 'new', { body: 'Edited' })
    else await detail.onDeleteProjectUpdate('p0', 'new')
  })
  expect(detail.data.projectUpdates.p0).toBeUndefined()
  expect(load).toHaveBeenCalledTimes(1)
  const reports = action === 'edit' ? [{ ...freshReport, body: 'Edited' }, ...previewReports] : previewReports
  await act(async () => release(Response.json(reports)))
  expect(detail.data.projectUpdates.p0).toEqual(reports)
})
