import { act, cleanup, fireEvent, render, screen } from '@testing-library/react'
import { Link, MemoryRouter } from 'react-router-dom'
import { afterEach, expect, it, vi } from 'vitest'
import App from './App'
import type { ProjectsPageProps } from '@/components/projects-page/projects-page'
import { I18nProvider } from '@/i18n/i18n'
import { projectsPath, searchPath } from '@/lib/app-routes'
import { clearNavigationCache } from '@/lib/navigation-cache'
import type { SearchResult } from '@/types/flow'
import { makeBootstrap, project, viewer } from '@/test/fixtures'

vi.mock('@/hooks/use-workspace-realtime', () => ({ useWorkspaceRealtime: () => ({ connected: false, presence: [] }) }))
vi.mock('@/lib/route-pages', async original => ({
  ...await original<typeof import('@/lib/route-pages')>(),
  ProjectsPage: ({ onOpenProject, onOpenProjectIssues }: ProjectsPageProps) => <>
    <button onClick={() => onOpenProject?.(project)}>Open overview</button>
    <button onClick={() => onOpenProjectIssues?.(project)}>Open issues</button>
  </>,
  WorkspaceSearchPage: ({ onOpenResult }: { onOpenResult: (result: SearchResult) => void }) =>
    <button onClick={() => onOpenResult({ type: 'project', id: project.id, title: project.name, score: 1 })}>Open result</button>,
  ProjectDetailPage: Object.assign(() => <>
    <Link to={projectsPath('workspace')}>Back to projects</Link>
    <Link to={searchPath('workspace')}>Search projects</Link>
  </>, { preload: async () => {} }),
}))

afterEach(() => {
  cleanup()
  clearNavigationCache()
  vi.unstubAllGlobals()
  localStorage.clear()
  sessionStorage.clear()
})

it.each([false, true])('records each project visit once, including a return through the issues link (delayed first write %s)', async delayed => {
  const data = makeBootstrap({
    teamMembers: [], teamSettings: {}, cycleSettings: {}, favorites: [], documents: [], reviews: [], savedViews: [], drafts: [],
    integrationConnections: [], userSettings: {}, comments: {}, notifications: [], customers: [], customerRequests: [],
  })
  const recent: unknown[] = []
  let finish!: () => void
  const first = new Promise<void>(resolve => { finish = resolve })
  vi.stubGlobal('fetch', async (url: string, init: RequestInit) => {
    if (url === '/api/auth/session') return Response.json({ user: viewer })
    if (url === '/api/account/bootstrap') return Response.json({ viewer, workspaces: [{ workspace: data.workspace }] })
    if (url.startsWith('/api/issue-records/bootstrap')) return Response.json(data)
    if (url === '/api/recent' && init.method === 'POST') {
      recent.push(JSON.parse(String(init.body)))
      if (delayed && recent.length === 1) await first
    }
    return Response.json([])
  })
  await act(async () => {
    render(<MemoryRouter initialEntries={[projectsPath(data.workspace.urlKey)]}><I18nProvider><App /></I18nProvider></MemoryRouter>)
  })
  const visit = { type: 'project', id: project.id }
  fireEvent.click(await screen.findByText('Open overview'))
  const back = await screen.findByText('Back to projects')
  expect(recent).toEqual([visit])
  fireEvent.click(back)
  fireEvent.click(await screen.findByText('Open issues'))
  await screen.findByText('Back to projects')
  expect(recent).toEqual(delayed ? [visit] : [visit, visit])
  fireEvent.click(screen.getByText('Search projects'))
  fireEvent.click(await screen.findByText('Open result'))
  await screen.findByText('Back to projects')
  if (delayed) {
    expect(recent).toEqual([visit])
    await act(async () => finish())
    expect(recent).toEqual([visit, visit])
  } else expect(recent).toEqual([visit, visit, visit])
})
