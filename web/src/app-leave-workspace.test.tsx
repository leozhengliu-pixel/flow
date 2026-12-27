import { act, fireEvent, render, screen } from '@testing-library/react'
import { MemoryRouter, useLocation } from 'react-router-dom'
import { afterEach, expect, it, vi } from 'vitest'
import App from './App'
import { I18nProvider } from '@/i18n/i18n'
import { makeBootstrap, viewer } from '@/test/fixtures'
vi.mock('@/components/layout/sidebar', async original => ({ ...await original<typeof import('@/components/layout/sidebar')>(), Sidebar: () => null }))

vi.mock('@/hooks/use-workspace-realtime', () => ({ useWorkspaceRealtime: () => ({ connected: false, presence: [] }) }))
vi.mock('@/lib/route-pages', async () => {
  const { lazy } = await import('react')
  const SettingsPage = lazy(async () => ({ default: (await import('@/components/settings/settings-page')).SettingsPage }))
  const page = Object.assign(() => null, { preload: async () => {} })
  return {
    SettingsPage, CreateIssueDialog: page, DetailPane: page, ProjectDetailPage: page, MyIssuesPage: page,
    CommandMenu: page, BulkActionBar: page,
    WorkspaceOnboarding: () => <h1>Create workspace</h1>,
  }
})

afterEach(() => {
  vi.unstubAllGlobals()
  localStorage.clear()
})

function Location() {
  return <output>{useLocation().pathname}</output>
}

it('shows workspace setup after leaving the last workspace from Profile', async () => {
  const { preloadSettingsPage } = await import('@/components/settings/settings-page')
  await preloadSettingsPage('profile')
  const data = makeBootstrap({ userSettings: {}, members: [], teamMembers: [] })
  let left = false
  vi.stubGlobal('fetch', async (url: string, init: RequestInit) => {
    if (url === '/api/auth/session') return Response.json({ user: viewer })
    if (url === '/api/account/bootstrap') return Response.json({ viewer, workspaces: left ? [] : [{ workspace: data.workspace }] })
    if (url === '/api/issue-records/bootstrap') return left ? Response.json({}, { status: 403 }) : Response.json(data)
    if (url === '/api/workspaces/workspace/members/' + viewer.id && init.method === 'DELETE') {
      left = true
      return new Response(null, { status: 204 })
    }
    return Response.json([])
  })
  await act(async () => {
    render(<MemoryRouter initialEntries={['/workspace/settings/account/profile']}><I18nProvider><Location/><App/></I18nProvider></MemoryRouter>)
  })
  const leave = async () => { const button = await screen.findByRole('button', { name: 'Leave workspace' }); await act(async () => { fireEvent.click(button) }) }
  await leave()
  await leave()
  expect(left).toBe(true)
  expect(screen.getByRole('status')).toHaveTextContent('/join')
  expect(screen.getByRole('heading', { name: 'Create workspace' })).toBeVisible()
})
