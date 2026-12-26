import { act, fireEvent, render, screen } from '@testing-library/react'
import { Link, MemoryRouter, useLocation } from 'react-router-dom'
import { afterEach, expect, it, vi } from 'vitest'
import App from './App'
import { createIssueInline } from '@/components/editor/selection-issue'
import { I18nProvider } from '@/i18n/i18n'
import { toastIssueCreatedInPlace } from '@/lib/created-toasts'
import { clearStoredNavigation } from '@/lib/navigation-cache'
import { makeBootstrap, makeIssue, teammate, viewer } from '@/test/fixtures'
import type { BootstrapData, Issue } from '@/types/flow'

vi.mock('@/lib/created-toasts', () => ({ toastIssueCreatedInPlace: vi.fn() }))
vi.mock('@/hooks/use-workspace-realtime', () => ({ useWorkspaceRealtime: () => ({ connected: false, presence: [] }) }))
vi.mock('@/components/layout/sidebar', async original => ({
  ...await original<typeof import('@/components/layout/sidebar')>(),
  Sidebar: ({ data }: { data: BootstrapData }) => <aside>
    <Link to="/other/my-issues">Switch workspace</Link>
    <Link to="/auth/token">Switch account</Link>
    <output>{useLocation().pathname} {data.workspace.id} {data.viewer.id}</output>
    <div data-testid="records">{JSON.stringify([data.issues, data.activities, data.labels, data.customers])}</div>
  </aside>,
}))

const input = { title: 'Created', description: '', stateId: 'started', priority: 1, labelIds: [], attachments: [] }
type CreateChild = (fields: typeof input) => Promise<void>
type Page = { data: BootstrapData }
vi.mock('@/lib/route-pages', () => {
  const page = Object.assign(() => null, { preload: async () => {} })
  return {
    CreateIssueDialog: page, ProjectDetailPage: page, CommandMenu: page, BulkActionBar: page, SettingsPage: page,
    AuthTokenPage: ({ onAuthenticated }: { onAuthenticated: (session: { user: typeof viewer }, path: string) => void }) =>
      <button onClick={() => onAuthenticated({ user: teammate }, '/workspace/my-issues')}>Sign in</button>,
    DetailPane: Object.assign(({ onCreateSubIssue, onCreateLabel }: { onCreateSubIssue: CreateChild; onCreateLabel: (name: string) => Promise<unknown> }) => <>
      <button onClick={() => onCreateSubIssue(input)}>Child</button>
      <button onClick={() => onCreateLabel(input.title)}>Label</button>
    </>, { preload: page.preload }),
    MyIssuesPage: ({ data, renderIssuePreview }: Page & { renderIssuePreview: (issue: Issue, close: () => void) => React.ReactNode }) => <>
      <button onClick={() => createIssueInline({ ...input, teamId: data.teams[0].id })}>Inline</button>
      {renderIssuePreview(data.issues[0], vi.fn())}
    </>,
    InboxAppPage: ({ data, onCreateSubIssue }: Page & { onCreateSubIssue: (issue: Issue, fields: typeof input) => Promise<void> }) =>
      <button onClick={() => onCreateSubIssue(data.issues[0], input)}>Child</button>,
    WorkspaceDirectoryPage: ({ onCreateCustomer }: { onCreateCustomer: (fields: { name: string }) => Promise<void> }) =>
      <button onClick={() => onCreateCustomer({ name: input.title })}>Customer</button>,
  }
})

afterEach(() => {
  vi.unstubAllGlobals()
  vi.clearAllMocks()
  clearStoredNavigation()
  localStorage.clear()
})

const cases = [
  ['issue/TST-1/test-issue', 'Child', 'issue-records'],
  ['my-issues', 'Inline', 'issue-records'],
  ['issue/TST-1/test-issue', 'Label', 'labels'],
  ['my-issues', 'Child', 'issue-records'],
  ['inbox', 'Child', 'issue-records'],
  ['customers', 'Customer', 'customers'],
] as const

it.each(cases.flatMap(([path, action, api]) => ['workspace', 'account', 'none'].map(change => ({ path, action, api, change }))))(
  'applies $action from $path in its original workspace and account (switch $change)', async ({ path, action, api, change }) => {
    const first = makeBootstrap({ issueCollectionPaged: true, userSettings: {}, customers: [], comments: {} })
    const other = { ...first.workspace, id: 'workspace-2', urlKey: 'other' }
    let user = viewer
    let finish!: () => void
    const pending = new Promise<void>(resolve => { finish = resolve })
    const create = vi.fn(async () => {
      await pending
      return Response.json(api === 'issue-records' ? makeIssue({ id: 'new-record', title: input.title }) : { id: 'new-record', name: input.title })
    })
    vi.stubGlobal('fetch', async (url: string, init: RequestInit) => {
      if (url === '/api/auth/session') return Response.json({ user })
      if (url === '/api/account/bootstrap') return Response.json({ viewer: user, workspaces: [first.workspace, other].map(workspace => ({ workspace })) })
      if (url === '/api/issue-records/bootstrap') {
        const workspace = new Headers(init.headers).get('X-Workspace-Key') === 'other' ? other : first.workspace
        return Response.json({ ...first, workspace, viewer: user })
      }
      if (url === '/api/issue-records/TST-1' || url === '/api/issue-records/issue-1') return Response.json(first.issues[0])
      if (url === '/api/' + api && init.method === 'POST') return create()
      return Response.json([])
    })
    const click = (name: string) => act(async () => { fireEvent.click(screen.getByText(name)) })
    await act(async () => { render(<MemoryRouter initialEntries={['/workspace/' + path]}><I18nProvider><App/></I18nProvider></MemoryRouter>) })
    await click(action)
    expect(create).toHaveBeenCalledOnce()
    if (change !== 'none') await click('Switch ' + change)
    if (change === 'account') {
      user = teammate
      await click('Sign in')
    }
    const scope = screen.getByRole('status').textContent
    expect(scope).toContain((change === 'workspace' ? other : first.workspace).id + ' ' + user.id)
    const records = () => screen.getByTestId('records').textContent
    const before = records()
    await act(async () => { finish() })
    expect(screen.getByRole('status').textContent).toBe(scope)
    expect.soft(toastIssueCreatedInPlace).toHaveBeenCalledTimes(action === 'Inline' && change === 'none' ? 1 : 0)
    if (change === 'none') expect(records()).toContain('new-record')
    else expect(records()).toBe(before)
  },
)
