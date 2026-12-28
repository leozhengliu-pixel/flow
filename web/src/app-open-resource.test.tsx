import { act, cleanup, fireEvent, render, screen } from '@testing-library/react'
import { MemoryRouter, useLocation, useNavigate } from 'react-router-dom'
import { afterEach, expect, it, vi } from 'vitest'
import App from './App'
import type { ProjectDetailProps } from '@/components/project-detail/project-detail-types'
import type { ProjectsPageProps } from '@/components/projects-page/projects-page'
import { I18nProvider } from '@/i18n/i18n'
import { issuePath, newReleasePipelinePath, projectPath, projectsPath } from '@/lib/app-routes'
import { clearNavigationCache } from '@/lib/navigation-cache'
import type { IssueOptionsActions } from '@/components/issue/issue-options-menu'
import type { BootstrapData, FlowDocument, ReleasePipeline } from '@/types/flow'
import { makeBootstrap, makeIssue, project, viewer } from '@/test/fixtures'

const sourceRender = vi.fn()
const second = { ...project, id: 'project-2', slugId: 'project-two', name: 'Second project', description: '', descriptionOmitted: true }

vi.mock('@/hooks/use-workspace-realtime', () => ({ useWorkspaceRealtime: () => ({ connected: false, presence: [] }) }))
vi.mock('@/lib/route-pages', async original => ({
  ...await original<typeof import('@/lib/route-pages')>(),
  ProjectsPage: ({ onOpenProject, onOpenProjectIssues, onUpdateProject }: ProjectsPageProps) => {
    sourceRender()
    return <>
      <button onClick={() => void onUpdateProject?.(project.id, { name: 'Saved project' })}>Rename project</button>
      <button onClick={() => onOpenProject?.(second)}>Second overview</button>
      <button onClick={() => onOpenProjectIssues?.(second)}>Second issues</button>
      <button onClick={() => onOpenProject?.(project)}>Open overview</button>
    </>
  },
  ProjectDetailPage: Object.assign(({ project }: ProjectDetailProps) =>
    <output data-testid="detail">{project.name} / {project.description}</output>, { preload: async () => {} }),
  DetailPane: Object.assign(({ issueOptionsActions }: { issueOptionsActions: IssueOptionsActions }) => {
    sourceRender()
    return <button onClick={() => void issueOptionsActions.addDocument()}>Add document</button>
  }, { preload: async () => {} }),
  DocumentPage: Object.assign(({ document }: { document: FlowDocument }) =>
    <output>{document.title}</output>, { preload: async () => {} }),
  SettingsPage: Object.assign(({ data, releasePipelineMode, onOpenReleasePipeline }: {
    data: BootstrapData; releasePipelineMode: string; onOpenReleasePipeline: (pipeline: ReleasePipeline) => void
  }) => {
    if (releasePipelineMode === 'edit') return <output>{data.releasePipelines[0]?.name}</output>
    sourceRender()
    return <button onClick={() => onOpenReleasePipeline({ id: 'pipeline', slugId: 'pipeline', name: 'New pipeline' } as ReleasePipeline)}>Open pipeline</button>
  }, { preload: async () => {} }),
}))

afterEach(() => {
  cleanup()
  clearNavigationCache()
  vi.unstubAllGlobals()
  localStorage.clear()
  sessionStorage.clear()
})

const projectData = () => makeBootstrap({
  viewerRole: 'admin',
  teamMembers: [], teamSettings: {}, cycleSettings: {}, favorites: [], documents: [], reviews: [], savedViews: [], drafts: [],
  integrationConnections: [], userSettings: {}, comments: {}, notifications: [], customers: [], customerRequests: [],
})

function History() {
  const navigate = useNavigate()
  return <button onClick={() => navigate(-1)}>{useLocation().pathname}</button>
}

async function openPage(path = projectsPath('workspace')) {
  const data = projectData()
  let respond!: (response: Response) => void
  const pending = new Promise<Response>(resolve => { respond = resolve })
  const requests: string[] = []
  const created: FlowDocument = {
    id: 'doc', slugId: 'doc', title: 'New document', content: '', teamIds: [], projectIds: [], issueId: 'issue-1',
    creator: viewer, subscriberIds: [], favorite: false, revisions: [], createdAt: '', updatedAt: '',
  }
  let initial = true
  vi.stubGlobal('fetch', async (url: string, init: RequestInit) => {
    if (url === '/api/auth/session') return Response.json({ user: viewer })
    if (url === '/api/account/bootstrap') return Response.json({ viewer, workspaces: [{ workspace: data.workspace }] })
    if (url.startsWith('/api/issue-records/bootstrap')) {
      if (initial || path !== projectsPath('workspace') || requests[0]?.startsWith('PATCH')) {
        initial = false
        return Response.json(data)
      }
      // Hold the full directory until the project read answers.
      return Response.json((await pending).ok ? { ...data, projects: [project, second] } : data)
    }
    if (url.startsWith('/api/issue-records/')) return Response.json(data.issues[0])
    if (url === '/api/documents' && init.method === 'POST') {
      data.documents.push(created)
      return Response.json(created)
    }
    if (url.startsWith('/api/projects/')) {
      requests.push(`${init.method ?? 'GET'} ${url}`)
      return pending
    }
    return Response.json([])
  })
  await act(async () => {
    render(<MemoryRouter initialEntries={[path]}><History/><I18nProvider><App /></I18nProvider></MemoryRouter>)
  })
  sourceRender.mockClear()
  return { requests, respond }
}

it.each(['overview', 'issues'] as const)('opens the project %s without rendering the departing list', async tab => {
  const { requests, respond } = await openPage()
  fireEvent.click(screen.getByText(`Second ${tab}`))
  const back = await screen.findByText(projectPath('workspace', second, tab))
  expect(requests).toEqual(['GET /api/projects/project-2'])
  expect(screen.queryByText('Project not found')).toBeNull()
  if (tab === 'issues') expect(screen.getByTestId('detail')).toHaveTextContent(second.name)
  await act(async () => respond(Response.json({ ...second, description: 'Full body' })))
  expect(screen.getByTestId('detail')).toHaveTextContent('Second project / Full body')
  expect(sourceRender).toHaveBeenCalledTimes(0)
  fireEvent.click(back)
  await screen.findByText('Open overview')
  expect(screen.getByText(projectsPath('workspace'))).toBeVisible()
})

it('keeps the second project when two rows are clicked together', async () => {
  const { respond } = await openPage()
  act(() => {
    fireEvent.click(screen.getByText('Open overview'))
    fireEvent.click(screen.getByText('Second issues'))
  })
  expect(await screen.findByTestId('detail')).toHaveTextContent(second.name)
  await act(async () => respond(Response.json({ ...second, description: 'Second body' })))
  expect(screen.getByTestId('detail')).toHaveTextContent('Second body')
  expect(screen.getByText(projectPath('workspace', second, 'issues'))).toBeVisible()
})

it('keeps the overview body hidden when the project read is refused', async () => {
  const { requests, respond } = await openPage()
  fireEvent.click(screen.getByText('Second overview'))
  const back = await screen.findByText(projectPath('workspace', second))
  expect(requests).toEqual(['GET /api/projects/project-2'])
  await act(async () => respond(Response.json({ error: 'Forbidden' }, { status: 403 })))
  expect(screen.queryByTestId('detail')).toBeNull()
  expect(screen.getByText('Project not found')).toBeVisible()
  fireEvent.click(back)
  await screen.findByText('Open overview')
})

it('applies a project save that finishes after opening the overview', async () => {
  const { requests, respond } = await openPage()
  await act(async () => { fireEvent.click(screen.getByText('Rename project')) })
  expect(requests).toEqual(['PATCH /api/projects/project-1'])
  fireEvent.click(screen.getByText('Open overview'))
  expect(await screen.findByTestId('detail')).toHaveTextContent(project.name)
  await act(async () => respond(Response.json({ ...project, name: 'Saved project' })))
  expect(screen.getByTestId('detail')).toHaveTextContent('Saved project')
})

it.each([
  [issuePath('workspace', makeIssue()), 'Add document', 'New document'],
  [newReleasePipelinePath('workspace'), 'Open pipeline', 'New pipeline'],
])('opens the created record without rendering the departing page at %s', async (path, action, name) => {
  await openPage(path)
  const button = await screen.findByText(action)
  sourceRender.mockClear()
  await act(async () => { fireEvent.click(button) })
  expect(await screen.findByText(name, { selector: 'output' })).toBeVisible()
  expect(sourceRender).toHaveBeenCalledTimes(0)
})
