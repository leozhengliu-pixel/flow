import { act, render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { Link, MemoryRouter } from 'react-router-dom'
import { afterEach, expect, it, vi } from 'vitest'
import App from './App'
import { I18nProvider } from '@/i18n/i18n'
import { mentionFixture } from '@/components/editor/mentions/mention-fixtures'
import { InitiativeDetailPage } from '@/components/initiatives/initiative-detail-page'
import { stubEditorEnvironment } from '@/test/mention-host-harness'
import { clearStoredNavigation } from '@/lib/navigation-cache'
import { makeBootstrap, viewer } from '@/test/fixtures'

vi.mock('@/hooks/use-workspace-realtime', () => ({ useWorkspaceRealtime: () => ({ connected: false, presence: [] }) }))
vi.mock('@/components/layout/sidebar', async original => ({
  ...await original<typeof import('@/components/layout/sidebar')>(),
  Sidebar: () => <Link to="/workspace/initiative/second/activity">Second initiative</Link>,
}))
vi.mock('@/lib/route-pages', () => {
  const page = Object.assign(() => null, { preload: async () => {} })
  return {
    InitiativeDetailPage: Object.assign((props: Parameters<typeof InitiativeDetailPage>[0]) => <InitiativeDetailPage {...props}/>, { preload: page.preload }),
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
